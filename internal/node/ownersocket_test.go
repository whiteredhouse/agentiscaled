package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/agentmesh/export/standalone"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
)

// callSockets asks each socket of the node of dir for something only its
// owner gets, and says how it answered, on one line without quotes.
func callSockets(dir string) string {
	var said []string
	for _, call := range []struct{ socket, path string }{
		{nodeclient.MeshSocketName, "/mesh/service/discover?type=a2a"},
		{localAgentSocketName, "/agents"},
	} {
		client := nodeclient.SocketClient(filepath.Join(dir, call.socket))
		client.Timeout = 10 * time.Second
		answer := ""
		if resp, err := client.Get("http://agentiscaled" + call.path); err != nil {
			answer = strings.ReplaceAll(err.Error(), `"`, "")
		} else {
			answer = fmt.Sprint(resp.StatusCode)
			if resp.StatusCode != http.StatusOK {
				b, _ := io.ReadAll(resp.Body)
				answer += " " + strings.TrimSpace(string(b))
			}
			resp.Body.Close()
		}
		said = append(said, call.socket+": "+answer)
	}
	return strings.Join(said, "; ")
}

// A process of an agent's run gets no answer from either of the node's
// sockets, also with nothing in its environment that names the run, and in
// the sandbox Codex makes for a command, which on Linux hides the
// processes it descends from. The owner's own calls are answered while
// that run is under way.
func TestNodeRefusesItsRunsOnItsSockets(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("starts a mesh and nodes")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	mesh, err := standalone.New(standalone.Options{BindAddress: "127.0.0.1:0", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	startMesh(t, ctx, mesh)
	defer mesh.Close()
	joinToken := filepath.Join(t.TempDir(), "join-token")
	if err := os.WriteFile(joinToken, []byte(mesh.JoinToken()), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("command", func(t *testing.T) { runCallsSockets(t, ctx, mesh.PublicURL(), joinToken, exe, "") })
	t.Run("command in Codex's sandbox", func(t *testing.T) {
		codex := os.Getenv("AGENTISCALE_TEST_CODEX")
		if codex == "" {
			t.Skip("set AGENTISCALE_TEST_CODEX to a Codex CLI to run")
		}
		// With the network on, the sandbox lets a command open Unix
		// sockets.
		sandbox := shellQuote(codex) + ` sandbox -c 'sandbox_mode="workspace-write"' -c sandbox_workspace_write.network_access=true --`
		runCallsSockets(t, ctx, mesh.PublicURL(), joinToken, exe, sandbox)
	})
}

// codexCallsSockets writes helper, Codex as far as the node knows: a run of
// it makes the file started, waits for the file proceed, runs exe through
// the shell words in within with an environment of its own, and answers with
// what callSockets says there of the node of dir.
func codexCallsSockets(t *testing.T, dir, exe, within string) (helper, started, proceed string) {
	t.Helper()
	notes := t.TempDir()
	started, proceed = filepath.Join(notes, "started"), filepath.Join(notes, "proceed")
	helper = filepath.Join(t.TempDir(), "codex")
	script := "#!/bin/sh\ncase \"$1\" in --version) echo 'codex-cli 0.169.0'; exit 0;; login) exit 0;; esac\n" +
		"cat > /dev/null; : > " + shellQuote(started) + "\n" +
		"while [ ! -e " + shellQuote(proceed) + " ]; do sleep 0.05; done\n" +
		"said=$(" + within + " env -i AGENTISCALED_TEST_SOCKETS=" + shellQuote(dir) + " " + shellQuote(exe) + " 2>&1 | tail -n 1)\n" +
		"while [ $# -gt 0 ]; do if [ \"$1\" = --output-last-message ]; then printf '{\"status\":\"done\",\"text\":\"%s\"}' \"$said\" > \"$2\"; fi; shift; done\n" +
		"echo '{\"type\":\"thread.started\",\"thread_id\":\"0199a7e0-0000-7000-8000-000000000001\"}'\n"
	if err := writeExecutable(helper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return helper, started, proceed
}

// runCallsSockets starts a node whose agent is codexCallsSockets's, sends it
// a task, and checks what callSockets says in the run and in this process.
func runCallsSockets(t *testing.T, ctx context.Context, meshURL, joinToken, exe, within string) {
	dir, home := shortTempDir(t), codexTempDir(t)
	helper, started, proceed := codexCallsSockets(t, dir, exe, within)
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"OPENAI_API_KEY": "unused"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := config{dataDir: dir, controlPlane: meshURL, bootstrapTokenPath: joinToken, listen: "/ip4/127.0.0.1/tcp/0", logLevel: "info", machineName: "sockets"}
	if _, err := enrollOnly(ctx, c); err != nil {
		t.Fatal(err)
	}
	writeSettings(t, dir, settings{Listen: c.listen, LogLevel: "info", Clients: "none", Foreground: true, MeshURL: meshURL,
		Agents: []agentConfig{{Runtime: "codex", Name: "helper", Dir: t.TempDir(), Command: helper, Env: []string{"CODEX_HOME=" + home}}}})
	p := startNode(t, dir)
	p.waitLog(t, "agentiscaled running", 30*time.Second)

	local := nodeclient.SocketClient(filepath.Join(dir, localAgentSocketName))
	owner := &caller.Client{Mesh: nodeclient.SocketClient(filepath.Join(dir, nodeclient.MeshSocketName)), BaseURL: "http://agentiscaled", Local: local}
	resp, err := local.Get("http://agentiscaled/info")
	if err != nil {
		t.Fatal(err)
	}
	var info localAgentInfo
	err = json.NewDecoder(resp.Body).Decode(&info)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	target := caller.Target{PeerID: info.PeerID, Service: "helper"}
	_, sent, err := owner.SendTool(ctx, nil, caller.SendInput{Target: target, Text: "call the sockets"})
	if err != nil {
		t.Fatal(err)
	}
	for !exists(started) {
		if ctx.Err() != nil {
			t.Fatalf("the run never started\n%s", p.output())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got, want := callSockets(dir), "mesh.sock: 200; agent.sock: 200"; got != want {
		t.Errorf("the owner's calls during the run: %q, want %q", got, want)
	}
	if err := os.WriteFile(proceed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, done, err := owner.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: target, TaskID: sent.TaskID}, WaitSeconds: 30})
	if err != nil {
		t.Fatal(err)
	}
	if want := "mesh.sock: 403 " + errAgentRun.Error() + "; agent.sock: 403 " + errAgentRun.Error(); done.Terminal != "completed" || done.Result != want {
		t.Errorf("the run's calls: %+v\nwant the result %q\n%s", done, want, p.output())
	}
}

// The same holds for the sockets of an executor, whose mesh.sock leads over
// its link to the node that holds the key.
func TestExecRefusesItsRunsOnItsSockets(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var started, proceed string
	dataDir, _ := execFixture(t)
	s, err := loadSettings(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	s.Agents[0].Command, started, proceed = codexCallsSockets(t, dataDir, exe, "")
	if err := saveSettings(dataDir, s); err != nil {
		t.Fatal(err)
	}
	f := newFarEnd(t, "helper")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	run, stop := context.WithCancel(ctx)
	defer stop()
	done := startExec(t, run, execConfig{dataDir: dataDir, idleExit: time.Hour}, f)

	type answer struct {
		task *a2a.Task
		err  error
	}
	answered := make(chan answer, 1)
	client := a2aClient(t, "http://agent", f.agent(testSender).Transport)
	go func() {
		for {
			res, err := client.SendMessage(ctx, &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("call the sockets"))})
			// The agent may not be served yet.
			if err != nil && ctx.Err() == nil && !exists(started) {
				time.Sleep(50 * time.Millisecond)
				continue
			}
			task, _ := res.(*a2a.Task)
			answered <- answer{task, err}
			return
		}
	}()
	for !exists(started) {
		if ctx.Err() != nil {
			t.Fatal("the run never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got, want := callSockets(dataDir), "mesh.sock: 200; agent.sock: 200"; got != want {
		t.Errorf("the owner's calls during the run: %q, want %q", got, want)
	}
	if err := os.WriteFile(proceed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a := <-answered
	if a.err != nil || a.task == nil {
		t.Fatalf("the task: %v, %v", a.task, a.err)
	}
	if got, want := caller.DescribeTask(a.task).Result, "mesh.sock: 403 "+errAgentRun.Error()+"; agent.sock: 403 "+errAgentRun.Error(); got != want {
		t.Errorf("the run's calls: %q, want %q", got, want)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("exec = %v", err)
	}
}
