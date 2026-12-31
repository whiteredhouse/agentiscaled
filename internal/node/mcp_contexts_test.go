package node

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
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

// One `agentiscale mcp`, as the plugin starts it, reaches the agents of two
// networks: two meshes that know nothing of each other, with a node of this
// machine on each, and stays with the other network once one node stops.
func TestOneMCPServerReachesTwoNetworks(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("starts two meshes and two nodes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	codexHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{"OPENAI_API_KEY": "unused"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Each network has one node, with an agent named after the network that
	// answers with that name: Codex as far as the node knows.
	network := func(name string) (dir string, p *nodeProcess) {
		t.Helper()
		mesh, err := standalone.New(standalone.Options{BindAddress: "127.0.0.1:0", DataDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		startMesh(t, ctx, mesh)
		t.Cleanup(func() { mesh.Close() })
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
	homeDir, homeNode := network("home")
	workDir, _ := network("work")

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
	cmd := exec.Command(os.Args[0], "mcp")
	cmd.Env = append(os.Environ(), "AGENTISCALED_TEST_MCP=1", "HOME="+userHome, "XDG_CONFIG_HOME=", nodestate.DataDirEnv+"=", nodestate.ContextEnv+"=")
	cmd.Stderr = os.Stderr
	session, err := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "test"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(tool string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s %v: %v", tool, args, err)
		}
		return res.Content[0].(*mcp.TextContent).Text, res.IsError
	}
	contexts := func() map[string]caller.ContextRow {
		t.Helper()
		text, _ := call("list_contexts", nil)
		var list caller.ContextList
		if err := json.Unmarshal([]byte(text), &list); err != nil {
			t.Fatalf("%v: %s", err, text)
		}
		rows := map[string]caller.ContextRow{}
		for _, row := range list.Contexts {
			rows[row.Name] = row
		}
		return rows
	}

	if rows := contexts(); !rows["home"].Running || !rows["home"].Default || !rows["work"].Running || rows["work"].Default {
		t.Fatalf("contexts: %+v", rows)
	}
	for contextName, agent := range map[string]string{"": "home", "work": "work"} {
		if text, isError := call("list_local_services", map[string]any{"type": "a2a", "context": contextName}); isError || !strings.Contains(text, `"`+agent+`"`) {
			t.Errorf("agents with context %q: %s", contextName, text)
		}
		text, isError := call("send_task", map[string]any{"service": agent, "text": "hello", "context": contextName})
		var task caller.ContextTask
		if err := json.Unmarshal([]byte(text), &task); err != nil || isError || task.Context != agent {
			t.Fatalf("send_task with context %q: %s", contextName, text)
		}
		text, isError = call("get_task", map[string]any{"service": agent, "task_id": task.TaskID, "wait_seconds": 30, "context": task.Context})
		var done caller.ContextTask
		if err := json.Unmarshal([]byte(text), &done); err != nil || isError || done.Terminal != "completed" || done.Result != "from "+agent {
			t.Fatalf("get_task with context %q: %s", contextName, text)
		}
		if contextName == "work" {
			if text, isError := call("get_task", map[string]any{"service": agent, "task_id": task.TaskID}); !isError {
				t.Errorf("the default network has the other's task: %s", text)
			}
		}
	}

	homeNode.stop()
	if rows := contexts(); rows["home"].Running || !rows["work"].Running {
		t.Errorf("contexts once a node stopped: %+v", rows)
	}
	if text, isError := call("get_agent_card", map[string]any{"service": "work", "context": "work"}); isError {
		t.Errorf("the other network once a node stopped: %s", text)
	}
}
