package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/agentmesh/export/standalone"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
)

// TestGrokAcrossNodes runs a grok agent the way an owner hosts one, end to
// end on a mesh of the test's own: node A, a built agentiscaled, hosts the
// real Grok Build CLI (AGENTISCALE_TEST_GROK) from its saved settings, with
// the scripted model (scriptedGrokModel); node B hosts helper, a stand-in
// Codex. B's owner sends A's grok tasks over the mesh, and grok calls
// helper with agentiscale task send, as the turn's network lets it: so
// grok's network commands reach a real node, a real peer and a real agent,
// with no key and no quota. The subtests check that helper's answer comes
// back to the sender (send); that grok reads helper's card (card); that
// grok answers a question helper asks (question back); that the sender's
// answer to grok's own question resumes grok's session (resume); and that cancelling the task midway
// ends it and stops grok and the command it is running (cancel).
//
//	AGENTISCALE_TEST_GROK=$(command -v grok) go test ./internal/node -run TestGrokAcrossNodes -v
func TestGrokAcrossNodes(t *testing.T) {
	command := os.Getenv("AGENTISCALE_TEST_GROK")
	if command == "" {
		t.Skip("set AGENTISCALE_TEST_GROK to a Grok Build CLI to run")
	}
	if testing.Short() {
		t.Skip("starts a mesh and two nodes")
	}
	// A runs a built agentiscaled, with the agentiscale built next to it
	// as the packages install it, so that the command grok's prompt names
	// is agentiscale itself.
	bin := t.TempDir()
	nodeExe := filepath.Join(bin, "agentiscaled")
	for _, name := range []string{"agentiscaled", "agentiscale"} {
		if out, err := exec.Command("go", "build", "-o", filepath.Join(bin, name), "../../cmd/"+name).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", name, err, out)
		}
	}
	// The limit starts after the builds, which alone can take minutes on a
	// slow machine.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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

	// B's helper is Codex as far as the node knows: a script that records
	// each run's arguments and answers. A task that says STUB-ASK asks a
	// question first, and its answer (codex exec resume) ends it; one that
	// says STUB-HANG never ends.
	runs := t.TempDir()
	helper := filepath.Join(t.TempDir(), "codex")
	script := `#!/bin/sh
case "$1" in --version) echo 'codex-cli 0.169.0'; exit 0;; login) exit 0;; esac
n=$$; printf '%s\n' "$@" > ` + runs + `/$n.args
in=$(cat); printf '%s' "$in" > ` + runs + `/$n.in
case "$in" in *STUB-HANG*) exec sleep 120;; esac
answer='{"status":"done","text":"helped"}'
case "$in" in *STUB-ASK*) answer='{"status":"needs_input","text":"Which colour?"}';; esac
for a in "$@"; do if [ "$a" = resume ]; then answer='{"status":"done","text":"helped after an answer"}'; fi; done
while [ $# -gt 0 ]; do if [ "$1" = --output-last-message ]; then echo "$answer" > "$2"; fi; shift; done
echo '{"type":"thread.started","thread_id":"0199a7e0-0000-7000-8000-000000000001"}'
`
	if err := writeExecutable(helper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	codexHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{"OPENAI_API_KEY": "unused"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	model := scriptedGrokModel(t)
	grokHome := grokModelHome(t, "scripted", model.url, `api_key = "scripted"`, "chat_completions")

	node := func(name string, agents []agentConfig, start func(dir string) *nodeProcess) (dir, peerID string, p *nodeProcess) {
		t.Helper()
		dir = shortTempDir(t)
		c := config{dataDir: dir, controlPlane: mesh.PublicURL(), bootstrapTokenPath: joinToken, listen: "/ip4/127.0.0.1/tcp/0", logLevel: "info", machineName: name}
		if _, err := enrollOnly(ctx, c); err != nil {
			t.Fatalf("enroll %s: %v", name, err)
		}
		writeSettings(t, dir, settings{Listen: c.listen, LogLevel: "info", Clients: "none", Foreground: true, Agents: agents, MeshURL: mesh.PublicURL()})
		p = start(dir)
		p.waitLog(t, "agentiscaled running", 30*time.Second)
		var info localAgentInfo
		for {
			resp, err := nodeclient.SocketClient(filepath.Join(dir, localAgentSocketName)).Get("http://agentiscaled/info")
			if err == nil {
				err = json.NewDecoder(resp.Body).Decode(&info)
				resp.Body.Close()
			}
			if err == nil && info.PeerID != "" {
				return dir, info.PeerID, p
			}
			if ctx.Err() != nil {
				t.Fatalf("node %s: %v\n%s", name, err, p.output())
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	b, _, procB := node("node-b", []agentConfig{{Runtime: "codex", Name: "helper", Dir: t.TempDir(), Command: helper, Env: []string{"CODEX_HOME=" + codexHome}}},
		func(dir string) *nodeProcess { return startNode(t, dir) })
	a, peerA, procA := node("node-a", []agentConfig{{Runtime: "grok", Name: "grok", Dir: t.TempDir(), Command: command, Env: []string{"GROK_HOME=" + grokHome["GROK_HOME"]}}},
		func(dir string) *nodeProcess { return startNodeProgram(t, dir, nodeExe, "HOME="+grokHome["HOME"]) })

	// Each node learns of the other as it joins: wait until A lists B's
	// helper and B reaches A's grok.
	for {
		var out strings.Builder
		if err := caller.RunNetwork(ctx, []string{"agent", "list", "-data-dir", a, "-json"}, nil, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		var list caller.AgentList
		if err := json.Unmarshal([]byte(out.String()), &list); err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(list.Agents, func(r caller.AgentRow) bool { return r.Service == "helper" }) {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("A never listed B's helper: %s\nnode A:\n%s\nnode B:\n%s", out.String(), procA.output(), procB.output())
		}
		time.Sleep(200 * time.Millisecond)
	}
	socketB := filepath.Join(b, nodeclient.MeshSocketName)
	for {
		resp, err := nodeclient.SocketClient(socketB).Get("http://agentiscaled/mesh/" + peerA + "/a2a/grok/.well-known/agent-card.json")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if ctx.Err() != nil {
			t.Fatalf("B never reached A's grok: %v\nnode A:\n%s\nnode B:\n%s", err, procA.output(), procB.output())
		}
		time.Sleep(200 * time.Millisecond)
	}

	owner := &caller.Client{Mesh: nodeclient.SocketClient(socketB), BaseURL: "http://agentiscaled", Local: nodeclient.SocketClient(filepath.Join(b, localAgentSocketName))}
	target := caller.Target{PeerID: peerA, Service: "grok"}
	send := func(t *testing.T, id, text string) string {
		t.Helper()
		_, sent, err := owner.SendTool(ctx, nil, caller.SendInput{Target: target, TaskID: id, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		return sent.TaskID
	}
	// wait waits for the task to end or ask a question.
	wait := func(t *testing.T, id string) caller.Task {
		t.Helper()
		for {
			_, task, err := owner.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: target, TaskID: id}, WaitSeconds: 20})
			if err != nil {
				t.Fatalf("%v\nnode A:\n%s", err, procA.output())
			}
			if task.Terminal != "" || task.State == "input_required" {
				return task
			}
			if ctx.Err() != nil {
				t.Fatalf("grok's task never ended: %+v\nnode A:\n%s", task, procA.output())
			}
		}
	}

	t.Run("send", func(t *testing.T) {
		done := wait(t, send(t, "", "Follow script SCRIPT:mesh."))
		if done.Terminal != "completed" || !strings.Contains(done.Result, "helped") {
			t.Fatalf("grok's task: %+v\nnode A:\n%s", done, procA.output())
		}
	})

	t.Run("card", func(t *testing.T) {
		// The answer is what the command printed: helper's card.
		done := wait(t, send(t, "", "Follow script SCRIPT:card."))
		if done.Terminal != "completed" || !strings.Contains(done.Result, `"name"`) || !strings.Contains(done.Result, "helper") {
			t.Fatalf("grok's task: %+v\nnode A:\n%s", done, procA.output())
		}
	})

	t.Run("question back", func(t *testing.T) {
		done := wait(t, send(t, "", "Follow script SCRIPT:relay."))
		if done.Terminal != "completed" || !strings.Contains(done.Result, "helped after an answer") {
			t.Fatalf("grok's task: %+v\nnode A:\n%s", done, procA.output())
		}
		// The answer helper got is the one grok gave.
		answered := false
		ins, _ := filepath.Glob(filepath.Join(runs, "*.in"))
		for _, f := range ins {
			b, _ := os.ReadFile(f)
			answered = answered || strings.Contains(string(b), "<answer>\nblue\n</answer>")
		}
		if !answered {
			t.Error("helper never got grok's answer")
		}
	})

	t.Run("resume", func(t *testing.T) {
		id := send(t, "", "Follow script SCRIPT:ask.")
		asked := wait(t, id)
		if asked.State != "input_required" || !strings.Contains(asked.Message, "Which colour?") {
			t.Fatalf("grok's question: %+v\nnode A:\n%s", asked, procA.output())
		}
		// The answer is the next turn of grok's session: the model sees
		// the first turn's request with it.
		done := wait(t, send(t, id, "ANSWER:blue"))
		if done.Terminal != "completed" || done.Result != "resumed: blue" {
			t.Fatalf("grok's task after the answer: %+v\nnode A:\n%s", done, procA.output())
		}
	})

	t.Run("cancel", func(t *testing.T) {
		// grok runs each tool command in a process group of its own: the
		// sleep it runs here must stop with the cancelled turn too. Its
		// length is unique to this run, to find it among the machine's
		// processes.
		sleep := fmt.Sprintf("sleep 600.%06d", time.Now().UnixNano()%1000000)
		id := send(t, "", "Follow script SCRIPT:cancel SLEEP:"+strings.TrimPrefix(sleep, "sleep ")+".")
		for !slices.ContainsFunc(processes(t), func(p string) bool { return strings.HasSuffix(p, sleep) }) {
			if ctx.Err() != nil {
				t.Fatalf("grok never ran %s\nnode A:\n%s", sleep, procA.output())
			}
			time.Sleep(200 * time.Millisecond)
		}
		if _, _, err := owner.CancelTool(ctx, nil, caller.TaskInput{Target: target, TaskID: id}); err != nil {
			t.Fatal(err)
		}
		if done := wait(t, id); done.Terminal != "cancelled" {
			t.Fatalf("grok's task after cancel: %+v", done)
		}
		// grok and the command it was running stop with the turn.
		deadline := time.Now().Add(20 * time.Second)
		for {
			left := slices.DeleteFunc(processes(t), func(p string) bool {
				return !strings.HasSuffix(p, sleep) && !(strings.Contains(p, command) && strings.Contains(p, "--prompt-file"))
			})
			if len(left) == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("still running after the task was cancelled: %q", left)
			}
			time.Sleep(200 * time.Millisecond)
		}
	})

	// helper ran grok's tasks at the depth grok's token gave them: without
	// the network.
	args, _ := filepath.Glob(filepath.Join(runs, "*.args"))
	if len(args) == 0 {
		t.Fatal("helper never ran")
	}
	for _, f := range args {
		if b, _ := os.ReadFile(f); strings.Contains(string(b), "mcp_servers") {
			t.Errorf("helper ran grok's task with the network: %s", b)
		}
	}
}

// processes lists the command lines of this machine's processes.
func processes(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("ps", "-axww", "-o", "command=").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}
