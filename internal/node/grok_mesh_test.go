package node

import (
	"context"
	"encoding/json"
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
// Codex that answers "helped". B's owner sends A's grok a task over the
// mesh; grok sends helper a task with agentiscaled task send, as the turn's
// network lets it, and answers with what came back. So the task crosses
// the mesh twice, and grok's network commands reach a real node, a real
// peer and a real agent, with no key and no quota.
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
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	// A runs a built agentiscaled, so that the command grok's prompt names
	// is agentiscaled itself.
	cli := filepath.Join(t.TempDir(), "agentiscaled")
	if out, err := exec.Command("go", "build", "-o", cli, "../../cmd/agentiscaled").CombinedOutput(); err != nil {
		t.Fatalf("build agentiscaled: %v\n%s", err, out)
	}
	mesh, err := standalone.New(standalone.Options{BindAddress: "127.0.0.1:0", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := mesh.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	joinToken := filepath.Join(t.TempDir(), "join-token")
	if err := os.WriteFile(joinToken, []byte(mesh.JoinToken()), 0o600); err != nil {
		t.Fatal(err)
	}

	// B's helper is Codex as far as the node knows: a script that records
	// each run's arguments and answers.
	runs := t.TempDir()
	helper := filepath.Join(t.TempDir(), "codex")
	script := "#!/bin/sh\ncase \"$1\" in --version) echo 'codex-cli 0.169.0'; exit 0;; login) exit 0;; esac\n" +
		"n=$(date +%s%N); printf '%s\\n' \"$@\" > " + runs + "/$n.args; cat > /dev/null\n" +
		"while [ $# -gt 0 ]; do if [ \"$1\" = --output-last-message ]; then echo '{\"status\":\"done\",\"text\":\"helped\"}' > \"$2\"; fi; shift; done\n" +
		"echo '{\"type\":\"thread.started\",\"thread_id\":\"0199a7e0-0000-7000-8000-000000000001\"}'\n"
	if err := os.WriteFile(helper, []byte(script), 0o755); err != nil {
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
	b, _, _ := node("node-b", []agentConfig{{Runtime: "codex", Name: "helper", Dir: t.TempDir(), Command: helper, Env: []string{"CODEX_HOME=" + codexHome}}},
		func(dir string) *nodeProcess { return startNode(t, dir) })
	a, peerA, procA := node("node-a", []agentConfig{{Runtime: "grok", Name: "grok", Dir: t.TempDir(), Command: command, Env: []string{"GROK_HOME=" + grokHome["GROK_HOME"]}}},
		func(dir string) *nodeProcess { return startNodeProgram(t, dir, cli, "HOME="+grokHome["HOME"]) })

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
			t.Fatalf("A never listed B's helper: %s", out.String())
		}
		time.Sleep(200 * time.Millisecond)
	}
	socketB := filepath.Join(b, "agentmesh.sock")
	for {
		resp, err := nodeclient.SocketClient(socketB).Get("http://agentiscaled/mesh/" + peerA + "/a2a/grok/.well-known/agent-card.json")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if ctx.Err() != nil {
			t.Fatalf("B never reached A's grok: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}

	owner := &caller.Client{Mesh: nodeclient.SocketClient(socketB), BaseURL: "http://agentiscaled", Local: nodeclient.SocketClient(filepath.Join(b, localAgentSocketName))}
	target := caller.Target{PeerID: peerA, Service: "grok"}
	_, sent, err := owner.SendTool(ctx, nil, caller.SendInput{Target: target, Text: "Follow script SCRIPT:mesh."})
	if err != nil {
		t.Fatal(err)
	}
	var done caller.Task
	for done.Terminal == "" {
		if _, done, err = owner.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: target, TaskID: sent.TaskID}, WaitSeconds: 20}); err != nil {
			t.Fatalf("%v\nnode A:\n%s", err, procA.output())
		}
		if ctx.Err() != nil {
			t.Fatalf("grok's task never ended: %+v\nnode A:\n%s", done, procA.output())
		}
	}
	if done.Terminal != "completed" || !strings.Contains(done.Result, "helped") {
		t.Fatalf("grok's task: %+v\nnode A:\n%s", done, procA.output())
	}
	// helper ran the task grok sent it, at the depth grok's token gave it:
	// without the network.
	args, _ := filepath.Glob(filepath.Join(runs, "*.args"))
	if len(args) != 1 {
		t.Fatalf("helper ran %d times", len(args))
	}
	if b, _ := os.ReadFile(args[0]); strings.Contains(string(b), "mcp_servers") {
		t.Errorf("helper ran grok's task with the network: %s", b)
	}
}
