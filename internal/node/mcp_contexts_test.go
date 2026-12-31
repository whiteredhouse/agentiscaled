package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/agentmesh/export/standalone"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// One `agentiscale mcp`, as the plugin starts it, lists and reaches the
// agents of two networks by their peer ID alone: two meshes that know nothing
// of each other, with a node of this machine on each, and an agent on another
// node of the second. It stays with that network once the first node stops.
func TestOneMCPServerReachesTwoNetworks(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("starts two meshes and three nodes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	codexHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{"OPENAI_API_KEY": "unused"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	network := func() *standalone.Server {
		t.Helper()
		mesh, err := standalone.New(standalone.Options{BindAddress: "127.0.0.1:0", DataDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		startMesh(t, ctx, mesh)
		t.Cleanup(func() { mesh.Close() })
		return mesh
	}
	// Each node has an agent of its name that answers with that name: Codex
	// as far as the node knows.
	join := func(mesh *standalone.Server, name string) (dir string, p *nodeProcess) {
		t.Helper()
		joinToken := filepath.Join(t.TempDir(), "join-token")
		if err := os.WriteFile(joinToken, []byte(mesh.JoinToken()), 0o600); err != nil {
			t.Fatal(err)
		}
		codex := filepath.Join(t.TempDir(), "codex")
		script := "#!/bin/sh\ncase \"$1\" in --version) echo 'codex-cli 0.169.0'; exit 0;; login) exit 0;; esac\ncat > /dev/null\n" +
			"while [ $# -gt 0 ]; do if [ \"$1\" = --output-last-message ]; then echo '{\"status\":\"done\",\"text\":\"from " + name + "\"}' > \"$2\"; fi; shift; done\n" +
			"echo '{\"type\":\"thread.started\",\"thread_id\":\"0199a7e0-0000-7000-8000-000000000001\"}'\n"
		if err := writeExecutable(codex, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		dir = shortTempDir(t)
		c := config{dataDir: dir, controlPlane: mesh.PublicURL(), bootstrapTokenPath: joinToken, listen: "/ip4/127.0.0.1/tcp/0", logLevel: "info", machineName: name}
		if _, err := enrollOnly(ctx, c); err != nil {
			t.Fatalf("enroll %s: %v", name, err)
		}
		writeSettings(t, dir, settings{Listen: c.listen, LogLevel: "info", Clients: "none", Foreground: true, MeshURL: mesh.PublicURL(),
			Agents: []agentConfig{{Runtime: "codex", Name: name, Dir: t.TempDir(), Command: codex, Env: []string{"CODEX_HOME=" + codexHome}}}})
		p = startNode(t, dir)
		p.waitLog(t, "agentiscaled running", 30*time.Second)
		return dir, p
	}
	work := network()
	homeDir, homeNode := join(network(), "home")
	workDir, _ := join(work, "work")
	join(work, "office")

	// The client's settings, in a home of their own, as `up` leaves them.
	userHome := t.TempDir()
	configDir := filepath.Join(userHome, ".config", "agentiscale")
	if goruntime.GOOS == "darwin" {
		configDir = filepath.Join(userHome, "Library", "Application Support", "agentiscale")
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	saved, err := json.Marshal(nodestate.ClientSettings{Version: nodestate.ClientFileVersion, Current: "home", Contexts: map[string]nodestate.NodeContext{"home": {DataDir: homeDir}, "work": {DataDir: workDir}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, nodestate.ClientFile), saved, 0o600); err != nil {
		t.Fatal(err)
	}
	session, _ := startMCP(t, ctx, userHome)
	call := func(tool string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s %v: %v", tool, args, err)
		}
		return res.Content[0].(*mcp.TextContent).Text, res.IsError
	}
	// agents lists the agents of a list tool, by name.
	type row struct {
		Context string `json:"context"`
		PeerID  string `json:"peer_id"`
	}
	agents := func(tool string) map[string]row {
		t.Helper()
		text, isError := call(tool, map[string]any{"type": "a2a"})
		var list []struct {
			row
			Name    string `json:"name"`
			SrvName string `json:"srv_name"`
		}
		if err := json.Unmarshal([]byte(text), &list); err != nil || isError {
			t.Fatalf("%s: %v: %s", tool, err, text)
		}
		rows := map[string]row{}
		for _, a := range list {
			rows[a.Name+a.SrvName] = a.row
		}
		return rows
	}

	targets := agents("list_local_services")
	if len(targets) != 2 || targets["home"].Context != "home" || targets["work"].Context != "work" || targets["home"].PeerID == targets["work"].PeerID {
		t.Fatalf("agents on this machine: %+v", targets)
	}
	// The other node's agent takes a moment to be known on its network.
	for {
		far := agents("discover_remote_services")
		if office, ok := far["office"]; ok {
			if len(far) != 1 || office.Context != "work" {
				t.Fatalf("agents on other nodes: %+v", far)
			}
			targets["office"] = office
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("the agent on the other node was not found")
		case <-time.After(200 * time.Millisecond):
		}
	}
	for agent, target := range targets {
		text, isError := call("send_task", map[string]any{"service": agent, "peer_id": target.PeerID, "text": "hello"})
		var task caller.Task
		if err := json.Unmarshal([]byte(text), &task); err != nil || isError {
			t.Fatalf("send_task to %s: %s", agent, text)
		}
		text, isError = call("get_task", map[string]any{"service": agent, "peer_id": target.PeerID, "task_id": task.TaskID, "wait_seconds": 30})
		var done caller.Task
		if err := json.Unmarshal([]byte(text), &done); err != nil || isError || done.Terminal != "completed" || done.Result != "from "+agent {
			t.Fatalf("get_task of %s: %s", agent, text)
		}
	}

	homeNode.stop()
	if left := agents("list_local_services"); len(left) != 1 || left["work"] != targets["work"] {
		t.Errorf("agents once a node stopped: %+v", left)
	}
	if text, isError := call("get_agent_card", map[string]any{"service": "office", "peer_id": targets["office"].PeerID}); isError {
		t.Errorf("the other network once a node stopped: %s", text)
	}
	if text, isError := call("get_agent_card", map[string]any{"service": "home", "peer_id": targets["home"].PeerID}); !isError || !strings.Contains(text, "context home: no running agentiscaled") {
		t.Errorf("the stopped node's agent: %s", text)
	}
}
