package caller

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// fakeNodeIn answers on both sockets of a node in dir: its own MCP tools
// return name and the arguments they got, and it hosts one agent, name. The
// function it returns stops it.
func fakeNodeIn(t *testing.T, dir, name string) (stop func()) {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "node", Version: "test"}, nil)
	for _, tool := range NodeTools() {
		server.AddTool(tool, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name + " " + string(req.Params.Arguments)}}}, nil
		})
	}
	mesh := http.NewServeMux()
	mesh.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	agents := http.NewServeMux()
	agents.HandleFunc("/info", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"peer_id":%q,"services":[%q]}`, testPeer, name)
	})
	agents.HandleFunc("/a2a/"+testPeer+"/"+name, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"task":{"id":"task-of-%s","contextId":"c","status":{"state":"TASK_STATE_SUBMITTED"}}}}`, req.ID, name)
	})
	var servers []*http.Server
	for socket, handler := range map[string]http.Handler{nodeclient.MeshSocketName: mesh, nodeclient.AgentSocketName: agents} {
		ln, err := net.Listen("unix", filepath.Join(dir, socket))
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: handler}
		go srv.Serve(ln)
		servers = append(servers, srv)
	}
	stop = func() {
		for _, srv := range servers {
			srv.Close()
		}
	}
	t.Cleanup(stop)
	return stop
}

// twoNodes gives the client a home of its own with the contexts "one" and
// "two", whose nodes' directories it returns, and "default", which has no
// node.
func twoNodes(t *testing.T) (one, two string) {
	t.Helper()
	// Unix socket paths are short; t.TempDir can be too long on macOS.
	home, err := os.MkdirTemp("", "ais")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv(nodestate.DataDirEnv, "")
	t.Setenv(nodestate.ContextEnv, "")
	one, two = filepath.Join(home, "one"), filepath.Join(home, "two")
	for _, dir := range []string{one, two} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := nodestate.AddNode(dir); err != nil {
			t.Fatal(err)
		}
	}
	return one, two
}

// bridgeClient connects to a bridge whose default node is in dataDir and
// that does not wait for it to start.
func bridgeClient(t *testing.T, dataDir string) *mcp.ClientSession {
	t.Helper()
	server, err := newBridge(dataDir, 0).server()
	if err != nil {
		t.Fatal(err)
	}
	ct, st := mcp.NewInMemoryTransports()
	if _, err := server.Connect(t.Context(), st, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "client"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func callBridge(t *testing.T, session *mcp.ClientSession, tool string, args map[string]any) (text string, isError bool) {
	t.Helper()
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s %v: %v", tool, args, err)
	}
	return resultText(res), res.IsError
}

func TestBridgeReachesEachContext(t *testing.T) {
	one, two := twoNodes(t)
	fakeNodeIn(t, one, "alpha")
	fakeNodeIn(t, two, "beta")
	session := bridgeClient(t, one)

	tools, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		var schema jsonschema.Schema
		b, _ := json.Marshal(tool.InputSchema)
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatal(err)
		}
		if has := schema.Properties["context"] != nil; has == (tool.Name == "list_contexts") {
			t.Errorf("%s takes context: %t", tool.Name, has)
		}
	}

	// The node gets the arguments as the client wrote them, without context.
	big := map[string]any{"peer_id": "p", "tool_name": "t", "arguments": map[string]any{"context": "the tool's own", "n": json.Number("9007199254740993")}}
	wantArgs := `{"arguments":{"context":"the tool's own","n":9007199254740993},"peer_id":"p","tool_name":"t"}`
	for contextName, node := range map[string]string{"": "alpha", "one": "alpha", "two": "beta"} {
		big["context"] = contextName
		if text, isError := callBridge(t, session, "call_remote_tool", big); isError || text != node+" "+wantArgs {
			t.Errorf("call_remote_tool with context %q: %q", contextName, text)
		}
		text, isError := callBridge(t, session, "send_task", map[string]any{"context": contextName, "service": node, "text": "work"})
		var task ContextTask
		if err := json.Unmarshal([]byte(text), &task); err != nil || isError {
			t.Fatalf("send_task with context %q: %q, %v", contextName, text, err)
		}
		// The answer names the context even when the call did not.
		want := contextName
		if want == "" {
			want = "one"
		}
		if task.TaskID != "task-of-"+node || task.Context != want {
			t.Errorf("send_task with context %q: %+v", contextName, task)
		}
	}
	if text, isError := callBridge(t, session, "send_task", map[string]any{"service": "beta", "text": "work"}); !isError {
		t.Errorf("the default node took a task for the other's agent: %q", text)
	}
	if text, isError := callBridge(t, session, "get_mesh_info", map[string]any{"context": "three"}); !isError || !strings.Contains(text, "have default, one, two") {
		t.Errorf("unknown context: %q", text)
	}

	// Switching the current context leaves a running server on its node.
	if _, err := nodestate.UseContext("two"); err != nil {
		t.Fatal(err)
	}
	if text, _ := callBridge(t, session, "get_mesh_info", nil); text != "alpha {}" {
		t.Errorf("after context use: %q", text)
	}
}

// The server starts and offers its tools with no node running, reaches those
// that run, and finds a node again after a restart.
func TestBridgeWithNodesDown(t *testing.T) {
	one, two := twoNodes(t)
	fakeNodeIn(t, two, "beta")
	session := bridgeClient(t, one)

	start := time.Now()
	if text, isError := callBridge(t, session, "get_mesh_info", nil); !isError || !strings.Contains(text, "no running agentiscaled at "+one) {
		t.Errorf("default node down: %q", text)
	}
	if text, isError := callBridge(t, session, "get_mesh_info", map[string]any{"context": "two"}); isError || text != "beta {}" {
		t.Errorf("other node: %q", text)
	}
	list := func() map[string]ContextRow {
		t.Helper()
		text, _ := callBridge(t, session, "list_contexts", nil)
		var out ContextList
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("%v: %s", err, text)
		}
		rows := map[string]ContextRow{}
		for _, row := range out.Contexts {
			rows[row.Name] = row
		}
		return rows
	}
	rows := list()
	if len(rows) != 3 || rows["one"].Running || !rows["one"].Default || rows["one"].Problem == "" ||
		!rows["two"].Running || rows["two"].Default || rows["two"].Problem != "" || rows["default"].Running {
		t.Errorf("contexts: %+v", rows)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("calls to a node that is down took %v", took)
	}

	stop := fakeNodeIn(t, one, "alpha")
	if text, isError := callBridge(t, session, "get_mesh_info", nil); isError || text != "alpha {}" {
		t.Errorf("default node started: %q", text)
	}
	stop()
	fakeNodeIn(t, one, "alpha-2")
	if text, isError := callBridge(t, session, "get_mesh_info", nil); isError || text != "alpha-2 {}" {
		t.Errorf("default node restarted: %q", text)
	}

	// A halted node says why; the others stay in reach.
	if err := os.WriteFile(filepath.Join(one, nodestate.HaltFile), []byte(`{"message":"removed from the network"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if row := list()["one"]; row.Running || row.Problem != "removed from the network" {
		t.Errorf("halted node: %+v", row)
	}
}

// A node that -data-dir names and that has no context is reached by leaving
// context out.
func TestBridgeDefaultWithoutAContext(t *testing.T) {
	one, _ := twoNodes(t)
	dir := filepath.Join(filepath.Dir(one), "n")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeNodeIn(t, dir, "gamma")
	session := bridgeClient(t, dir)
	text, _ := callBridge(t, session, "list_contexts", nil)
	var out ContextList
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Contexts) != 4 || out.Contexts[0] != (ContextRow{DataDir: dir, Default: true, Running: true}) {
		t.Errorf("contexts: %+v", out.Contexts)
	}
	for _, row := range out.Contexts[1:] {
		if row.Default {
			t.Errorf("a second default: %+v", row)
		}
	}
	if text, isError := callBridge(t, session, "get_mesh_info", nil); isError || text != "gamma {}" {
		t.Errorf("default node: %q", text)
	}
}

// At login the client may start before its node's service: a call waits for
// the node for a while after the server started.
func TestBridgeWaitsForItsNodeToStart(t *testing.T) {
	one, _ := twoNodes(t)
	b := newBridge(one, 20*time.Second)
	done := make(chan error, 1)
	go func() {
		_, _, err := b.node(t.Context(), "")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the call did not wait: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	fakeNodeIn(t, one, "alpha")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
