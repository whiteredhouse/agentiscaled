package caller

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// Peer IDs of the fake nodes, and of agents on other machines.
const (
	peerOne  = "12D3KooWMWmdTRDC3Q4oZdVLao6apig9nXQdAD6vBSBLQUhfG1Sn"
	peerTwo  = "12D3KooWAbcWMJdXWU66vGhnGo8k82yFuw9UJPTZD47Xrxw31khX"
	farOne   = "12D3KooW9xxzerhNu2n6me2qkfABErd82P3AFhaDJGhqN4w8jM9h"
	farTwo   = "12D3KooWJbAspZpYXJ32TR1FH8bfxMxN1ekKvzMw1rz6QJMjTN86"
	noOnes   = testPeer
	taskHere = "task-of-"
)

// bridgeNode is a node that hosts one agent, "helper", and reaches the agents
// "far" of the peers in far.
type bridgeNode struct {
	name, peerID string
	far          []string
	// service is the service of the far peers that this node may use, an
	// agent and an MCP server: "far" when empty.
	service string
	// agent is the agent it hosts: "helper" when empty.
	agent string
	// taskID is the ID of every task sent through this node: "task-of-" and
	// its name when empty.
	taskID string

	mu    sync.Mutex
	calls []string // the tool calls it got, with their arguments
	stop  func()
}

// got are the calls the node got since the last time, without those that
// only ask who it is.
func (f *bridgeNode) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

// fakeNodeIn answers on both sockets of a node in dir until stop or the
// test's end. An agent has the tasks that were sent to it through this node.
func fakeNodeIn(t *testing.T, dir string, f *bridgeNode) *bridgeNode {
	t.Helper()
	f.service, f.agent = cmp.Or(f.service, "far"), cmp.Or(f.agent, "helper")
	f.taskID = cmp.Or(f.taskID, taskHere+f.name)
	server := mcp.NewServer(&mcp.Implementation{Name: "node", Version: "test"}, nil)
	for _, tool := range NodeTools() {
		server.AddTool(tool, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var in struct {
				PeerID   string `json:"peer_id"`
				ToolName string `json:"tool_name"`
			}
			if err := json.Unmarshal(req.Params.Arguments, &in); err != nil {
				return nil, err
			}
			res := &mcp.CallToolResult{}
			answer := func(v any) {
				b, _ := json.Marshal(v)
				res.Content = append(res.Content, &mcp.TextContent{Text: string(b)})
			}
			if tool.Name != meshInfoTool {
				f.mu.Lock()
				f.calls = append(f.calls, tool.Name+" "+string(req.Params.Arguments))
				f.mu.Unlock()
			}
			if in.PeerID != "" && !slices.Contains(f.far, in.PeerID) {
				res.SetError(fmt.Errorf("%s does not know that peer", f.name))
				return res, nil
			}
			if in.ToolName != "" && in.ToolName != "mcp://"+f.service+"/t" {
				res.SetError(fmt.Errorf("%s may not use %s", f.name, in.ToolName))
				return res, nil
			}
			rows := []map[string]any{}
			switch tool.Name {
			case meshInfoTool:
				answer(map[string]any{"peer_id": f.peerID, "connected_peers": []string{}})
			case "list_local_services":
				answer([]map[string]any{{"type": "a2a", "name": f.agent, "description": f.name + "'s"}})
			case "discover_remote_services":
				for _, p := range f.far {
					rows = append(rows, map[string]any{"peer_id": p, "srv_name": f.service})
				}
				answer(rows)
				res.Content = append(res.Content, &mcp.TextContent{Text: "a hint"})
			case findRemoteTools:
				for _, p := range f.far {
					if in.PeerID == "" || in.PeerID == p {
						rows = append(rows, map[string]any{"peer_id": p, "tool_name": "mcp://" + f.service + "/t"})
					}
				}
				answer(rows)
			default:
				res.Content = []mcp.Content{&mcp.TextContent{Text: f.name + " " + string(req.Params.Arguments)}}
			}
			return res, nil
		})
	}
	sent := false
	agent := func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ID string `json:"id"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, req.Method)
		task := fmt.Sprintf(`{"id":%q,"contextId":"c","status":{"state":"TASK_STATE_COMPLETED"}}`, f.taskID)
		switch {
		case req.Method == "SendMessage":
			sent = true
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"task":%s}}`, req.ID, task)
		case sent && req.Params.ID == f.taskID:
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, task)
		default:
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32001,"message":"task not found"}}`, req.ID)
		}
	}
	card := func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"name":"through %s","supportedInterfaces":[{"url":"http://agent","protocolBinding":"JSONRPC","protocolVersion":"1.0"}]}`, f.name)
	}
	mesh := http.NewServeMux()
	mesh.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	for _, p := range f.far {
		mesh.HandleFunc("/mesh/"+p+"/a2a/"+f.service, agent)
		mesh.HandleFunc("/mesh/"+p+"/a2a/"+f.service+"/.well-known/agent-card.json", card)
	}
	mesh.HandleFunc("/mesh/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, f.name+" does not know that peer", http.StatusBadGateway)
	})
	agents := http.NewServeMux()
	agents.HandleFunc("/info", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"peer_id":%q,"services":[%q]}`, f.peerID, f.agent)
	})
	agents.HandleFunc("/a2a/"+f.peerID+"/"+f.agent, agent)
	agents.HandleFunc("/a2a/"+f.peerID+"/"+f.agent+"/.well-known/agent-card.json", card)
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
	f.stop = func() {
		for _, srv := range servers {
			srv.Close()
		}
	}
	t.Cleanup(f.stop)
	return f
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
	return connectBridge(t, newBridge(dataDir, false, 0))
}

func connectBridge(t *testing.T, b *bridge) *mcp.ClientSession {
	t.Helper()
	server := b.server()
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

// listed reads the rows of a list tool, as "context peer_id name".
func listed(t *testing.T, session *mcp.ClientSession, tool string) (rows []string, notes string) {
	t.Helper()
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool})
	if err != nil || res.IsError {
		t.Fatalf("%s: %v %s", tool, err, resultText(res))
	}
	var got []map[string]any
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &got); err != nil {
		t.Fatalf("%s: %v: %s", tool, err, resultText(res))
	}
	for _, row := range got {
		name := row["name"]
		for _, key := range []string{"srv_name", "tool_name"} {
			if row[key] != nil {
				name = row[key]
			}
		}
		rows = append(rows, fmt.Sprint(row["context"], " ", row["peer_id"], " ", name))
	}
	for _, c := range res.Content[1:] {
		notes += c.(*mcp.TextContent).Text + "\n"
	}
	return rows, notes
}

func wantRows(t *testing.T, session *mcp.ClientSession, tool string, want ...string) (notes string) {
	t.Helper()
	rows, notes := listed(t, session, tool)
	if !slices.Equal(rows, want) {
		t.Errorf("%s:\n%s\nwant:\n%s", tool, strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
	return notes
}

// With nodes on two networks, lists cover both and say which each row is of,
// and a call goes to the node that reaches its peer, listed before or not.
func TestBridgeCoversAllNetworks(t *testing.T) {
	one, two := twoNodes(t)
	fakeNodeIn(t, one, &bridgeNode{name: "alpha", peerID: peerOne, far: []string{farOne}})
	fakeNodeIn(t, two, &bridgeNode{name: "beta", peerID: peerTwo, far: []string{farOne, farTwo}})

	for _, listFirst := range []bool{true, false} {
		session := bridgeClient(t, one)
		if listFirst {
			tools, err := session.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(tools.Tools) != 10 {
				t.Errorf("%d tools", len(tools.Tools))
			}
			for _, tool := range tools.Tools {
				if b, _ := json.Marshal(tool.InputSchema); strings.Contains(string(b), `"context"`) {
					t.Errorf("%s takes a context: %s", tool.Name, b)
				}
			}
			wantRows(t, session, "list_local_services", "one "+peerOne+" helper", "two "+peerTwo+" helper")
			// Both nodes see farOne: it is listed once, through the default.
			if notes := wantRows(t, session, "discover_remote_services", "one "+farOne+" far", "two "+farTwo+" far"); notes != "a hint\n" {
				t.Errorf("notes: %q", notes)
			}
			wantRows(t, session, findRemoteTools, "one "+farOne+" mcp://far/t", "two "+farTwo+" mcp://far/t")
			wantRows(t, session, meshInfoTool, "one "+peerOne+" <nil>", "two "+peerTwo+" <nil>")
		}

		// The node gets the arguments as the client wrote them.
		args := map[string]any{"peer_id": farTwo, "tool_name": "mcp://far/t", "arguments": map[string]any{"context": "the tool's own", "n": json.Number("9007199254740993")}}
		if text, isError := callBridge(t, session, "call_remote_tool", args); isError || text != `beta {"arguments":{"context":"the tool's own","n":9007199254740993},"peer_id":"`+farTwo+`","tool_name":"mcp://far/t"}` {
			t.Errorf("call_remote_tool: %q", text)
		}
		if text, isError := callBridge(t, session, findRemoteTools, map[string]any{"peer_id": farTwo}); isError || !strings.Contains(text, `"context":"two"`) || strings.Contains(text, "Not included") {
			t.Errorf("find_remote_tools of one peer: %q", text)
		}

		for _, c := range []struct{ peerID, service, node string }{
			{peerOne, "helper", "alpha"}, {peerTwo, "helper", "beta"}, {farTwo, "far", "beta"},
		} {
			target := map[string]any{"peer_id": c.peerID, "service": c.service}
			if text, isError := callBridge(t, session, "get_agent_card", target); isError || !strings.Contains(text, "through "+c.node) {
				t.Errorf("card of %s: %q", c.peerID, text)
			}
			target["text"] = "work"
			text, isError := callBridge(t, session, "send_task", target)
			if isError || !strings.Contains(text, taskHere+c.node) {
				t.Errorf("send_task to %s: %q", c.peerID, text)
			}
			delete(target, "text")
			target["task_id"] = taskHere + c.node
			if text, isError := callBridge(t, session, "get_task", target); isError || !strings.Contains(text, "completed") {
				t.Errorf("get_task of %s: %q", c.peerID, text)
			}
		}

		// Agents of one name are not guessed between.
		if text, isError := callBridge(t, session, "send_task", map[string]any{"service": "helper", "text": "work"}); !isError || !strings.Contains(text, peerOne+" (context one) or peer_id "+peerTwo+" (context two)") {
			t.Errorf("an agent on both nodes: %q", text)
		}
		if text, isError := callBridge(t, session, "send_task", map[string]any{"peer_id": noOnes, "service": "far", "text": "work"}); !isError || !strings.Contains(text, "none of your running nodes (one, two) reaches it: ") {
			t.Errorf("a peer on no network: %q", text)
		}
	}
}

// Only the node that sent a task can follow it, also when the default node
// reaches the agent too, and when the bridge started after the send.
func TestBridgeFollowsATaskThroughItsSender(t *testing.T) {
	one, two := twoNodes(t)
	alpha := fakeNodeIn(t, one, &bridgeNode{name: "alpha", peerID: peerOne, far: []string{farOne}})
	beta := fakeNodeIn(t, two, &bridgeNode{name: "beta", peerID: peerTwo, far: []string{farOne}})
	session := bridgeClient(t, two)
	wantRows(t, session, "discover_remote_services", "two "+farOne+" far")
	target := map[string]any{"peer_id": farOne, "service": "far", "text": "work"}
	if text, isError := callBridge(t, session, "send_task", target); isError || !strings.Contains(text, taskHere+"beta") {
		t.Fatalf("send_task: %q", text)
	}

	session = bridgeClient(t, one)
	wantRows(t, session, "discover_remote_services", "one "+farOne+" far")
	alpha.got()
	beta.got()
	target = map[string]any{"peer_id": farOne, "service": "far", "task_id": taskHere + "beta"}
	for i, wantAlpha := range []int{1, 0} {
		if text, isError := callBridge(t, session, "get_task", target); isError || !strings.Contains(text, "completed") {
			t.Errorf("get_task %d: %q", i, text)
		}
		if calls := alpha.got(); len(calls) > wantAlpha {
			t.Errorf("get_task %d asked alpha: %q", i, calls)
		}
	}
	// An answer to the task's question goes the same way.
	target["text"] = "yes"
	beta.got()
	if text, isError := callBridge(t, session, "send_task", target); isError || !slices.Contains(beta.got(), "SendMessage") {
		t.Errorf("answer: %q", text)
	}
	target = map[string]any{"peer_id": farOne, "service": "far", "task_id": "task-9"}
	stopped := bridgeClient(t, one)
	alpha.stop()
	beta.stop()
	fakeNodeIn(t, one, &bridgeNode{name: "alpha", peerID: peerOne, far: []string{farOne}})
	fakeNodeIn(t, two, &bridgeNode{name: "beta", peerID: peerTwo})
	if text, isError := callBridge(t, stopped, "get_task", target); !isError || !strings.Contains(text, "not found") {
		t.Errorf("a task nobody sent: %q", text)
	}
}

// The first node in order that reaches a service is used, unless it takes long
// to say so.
func TestFirstNodeKeepsTheOrder(t *testing.T) {
	nodes := []*clientNode{{name: "one"}, {name: "two"}, {name: "three"}}
	slow := func(d time.Duration, err error) func(context.Context) error {
		return func(ctx context.Context) error {
			select {
			case <-time.After(d):
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	bad := errors.New("no")
	for _, tc := range []struct {
		name   string
		probes []func(context.Context) error
		want   string
	}{
		{"the first answers last", []func(context.Context) error{slow(50*time.Millisecond, nil), slow(0, nil), slow(0, bad)}, "one"},
		{"the first fails last", []func(context.Context) error{slow(50*time.Millisecond, bad), slow(0, nil), slow(0, nil)}, "two"},
		{"the first hangs", []func(context.Context) error{slow(time.Minute, nil), slow(0, bad), slow(0, nil)}, "three"},
		{"none", []func(context.Context) error{slow(0, bad), slow(0, bad), slow(0, bad)}, ""},
	} {
		start := time.Now()
		n, err := firstNode(t.Context(), nodes, func(ctx context.Context, n *clientNode) error { return tc.probes[slices.Index(nodes, n)](ctx) })
		if tc.want == "" && !errors.Is(err, bad) || tc.want != "" && (err != nil || n.name != tc.want) {
			t.Errorf("%s: %v, %v", tc.name, n, err)
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("%s took %v", tc.name, took)
		}
	}
}

// Two nodes on one network can be allowed different services of a peer: each
// is called through the node that may use it, whatever was called before.
func TestBridgeCallsAServiceThroughANodeThatMayUseIt(t *testing.T) {
	one, two := twoNodes(t)
	fakeNodeIn(t, one, &bridgeNode{name: "alpha", peerID: peerOne, far: []string{farOne}, service: "build"})
	beta := fakeNodeIn(t, two, &bridgeNode{name: "beta", peerID: peerTwo, far: []string{farOne}, service: "review"})
	session := bridgeClient(t, one)
	wantRows(t, session, "discover_remote_services", "one "+farOne+" build", "two "+farOne+" review")
	wantRows(t, session, findRemoteTools, "one "+farOne+" mcp://build/t", "two "+farOne+" mcp://review/t")
	if text, isError := callBridge(t, session, findRemoteTools, map[string]any{"peer_id": farOne}); isError || !strings.Contains(text, "build") || !strings.Contains(text, "review") {
		t.Errorf("tools of the peer: %q", text)
	}
	for range 2 {
		for service, node := range map[string]string{"build": "alpha", "review": "beta"} {
			if text, isError := callBridge(t, session, "send_task", map[string]any{"peer_id": farOne, "service": service, "text": "work"}); isError || !strings.Contains(text, taskHere+node) {
				t.Errorf("send_task to %s: %q", service, text)
			}
			for _, tool := range []string{describeRemoteTool, "call_remote_tool"} {
				if text, isError := callBridge(t, session, tool, map[string]any{"peer_id": farOne, "tool_name": "mcp://" + service + "/t"}); isError || !strings.HasPrefix(text, node+" ") {
					t.Errorf("%s of %s: %q", tool, service, text)
				}
			}
		}
	}
	// Access that moves to the other node moves the calls.
	beta.stop()
	fakeNodeIn(t, two, &bridgeNode{name: "beta", peerID: peerTwo, far: []string{farOne}, service: "build"})
	if text, isError := callBridge(t, session, "get_agent_card", map[string]any{"peer_id": farOne, "service": "review"}); !isError || !strings.Contains(text, "none of your running nodes") {
		t.Errorf("a service no node may use now: %q", text)
	}
}

// A task sent without a peer ID, when one node had an agent of that name, is
// still found after the server restarts and another node has one too.
func TestBridgeFindsALocalTaskAfterARestart(t *testing.T) {
	one, two := twoNodes(t)
	alpha := fakeNodeIn(t, one, &bridgeNode{name: "alpha", peerID: peerOne, agent: "other"})
	fakeNodeIn(t, two, &bridgeNode{name: "beta", peerID: peerTwo})
	target := map[string]any{"service": "helper", "text": "work"}
	if text, isError := callBridge(t, bridgeClient(t, one), "send_task", target); isError || !strings.Contains(text, taskHere+"beta") {
		t.Fatalf("send_task: %q", text)
	}
	alpha.stop()
	alpha = fakeNodeIn(t, one, &bridgeNode{name: "alpha", peerID: peerOne})
	delete(target, "text")
	target["task_id"] = taskHere + "beta"
	for _, tool := range []string{"get_task", "cancel_task"} {
		if text, isError := callBridge(t, bridgeClient(t, one), tool, target); isError {
			t.Errorf("%s: %q", tool, text)
		}
	}
	alpha.stop()
	if text, isError := callBridge(t, bridgeClient(t, one), "get_task", target); isError {
		t.Errorf("with the default node down: %q", text)
	}
	target["task_id"] = "task-9"
	fakeNodeIn(t, one, &bridgeNode{name: "alpha", peerID: peerOne})
	if text, isError := callBridge(t, bridgeClient(t, one), "get_task", target); !isError || !strings.Contains(text, "several of your nodes") {
		t.Errorf("a task nobody sent: %q", text)
	}
}

// Agents choose their tasks' IDs, so two can give the same one. A call about
// a task goes to the agent it names, whichever task was sent last.
func TestBridgeTellsTasksOfOneIDApart(t *testing.T) {
	const id = "task-1"
	one, two := twoNodes(t)
	alpha := fakeNodeIn(t, one, &bridgeNode{name: "alpha", peerID: peerOne, far: []string{farOne}, taskID: id})
	beta := fakeNodeIn(t, two, &bridgeNode{name: "beta", peerID: peerTwo, far: []string{farTwo}, taskID: id})
	calls := []struct{ tool, text, method string }{
		{"get_task", "", "GetTask"},
		{"cancel_task", "", "CancelTask"},
		{"send_task", "yes", "SendMessage"},
	}
	for _, tc := range []struct{ name, service, one, two string }{
		{"remote agents", "far", farOne, farTwo},
		{"local agents", "helper", peerOne, peerTwo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := bridgeClient(t, one)
			for _, peer := range []string{tc.one, tc.two} {
				if text, isError := callBridge(t, session, "send_task", map[string]any{"peer_id": peer, "service": tc.service, "text": "work"}); isError || !strings.Contains(text, id) {
					t.Fatalf("send_task to %s: %q", peer, text)
				}
			}
			// Also with a bridge that did not send them.
			for _, session := range []*mcp.ClientSession{session, bridgeClient(t, one)} {
				for _, call := range calls {
					for _, to := range []struct {
						peer        string
						node, other *bridgeNode
					}{{tc.one, alpha, beta}, {tc.two, beta, alpha}} {
						alpha.got()
						beta.got()
						args := map[string]any{"peer_id": to.peer, "service": tc.service, "task_id": id}
						if call.text != "" {
							args["text"] = call.text
						}
						text, isError := callBridge(t, session, call.tool, args)
						if got, other := to.node.got(), to.other.got(); isError || !slices.Contains(got, call.method) || len(other) > 0 {
							t.Errorf("%s of %s's: %q; it got %q, the other node %q", call.tool, to.node.name, text, got, other)
						}
					}
				}
			}
		})
	}

	// Without a peer ID, nothing says whose task it is.
	target := map[string]any{"service": "helper", "task_id": id}
	alpha.got()
	beta.got()
	if text, isError := callBridge(t, bridgeClient(t, one), "cancel_task", target); !isError || !strings.Contains(text, "several of your nodes") || slices.Contains(append(alpha.got(), beta.got()...), "CancelTask") {
		t.Errorf("cancel_task without a peer ID: %q", text)
	}
}

// With two nodes on one network, each sees the other as a peer. An agent on
// this machine is still called through its own node, but a node does not call
// its own MCP tools as a remote's: the other one does.
func TestBridgeWithTwoNodesOnOneNetwork(t *testing.T) {
	one, two := twoNodes(t)
	fakeNodeIn(t, one, &bridgeNode{name: "alpha", peerID: peerOne, far: []string{peerTwo}})
	fakeNodeIn(t, two, &bridgeNode{name: "beta", peerID: peerTwo, far: []string{peerOne}})
	session := bridgeClient(t, one)
	wantRows(t, session, "discover_remote_services", "one "+peerTwo+" far", "two "+peerOne+" far")
	for peerID, node := range map[string]string{peerOne: "alpha", peerTwo: "beta"} {
		if text, isError := callBridge(t, session, "get_agent_card", map[string]any{"peer_id": peerID, "service": "helper"}); isError || !strings.Contains(text, "through "+node) {
			t.Errorf("card of %s: %q", node, text)
		}
	}
	args := map[string]any{"peer_id": peerTwo}
	if text, isError := callBridge(t, session, findRemoteTools, args); isError || !strings.Contains(text, `"context":"one"`) {
		t.Errorf("tools of the second node: %q", text)
	}
	args["tool_name"] = "mcp://far/t"
	for _, tool := range []string{describeRemoteTool, "call_remote_tool"} {
		if text, isError := callBridge(t, session, tool, args); isError || !strings.HasPrefix(text, "alpha ") {
			t.Errorf("%s of the second node: %q", tool, text)
		}
	}
}

// With one node, lists and calls are the node's own, as they were before the
// bridge knew several.
func TestBridgeWithOneNode(t *testing.T) {
	one, two := twoNodes(t)
	if err := os.Remove(two); err != nil {
		t.Fatal(err)
	}
	alpha := fakeNodeIn(t, one, &bridgeNode{name: "alpha", peerID: peerOne, far: []string{farOne}})
	session := bridgeClient(t, one)
	if text, _ := callBridge(t, session, "list_local_services", nil); text != `[{"description":"alpha's","name":"helper","type":"a2a"}]` {
		t.Errorf("local services: %s", text)
	}
	if text, _ := callBridge(t, session, meshInfoTool, nil); text != `{"connected_peers":[],"peer_id":"`+peerOne+`"}` {
		t.Errorf("mesh info: %s", text)
	}
	alpha.got()
	if text, isError := callBridge(t, session, "send_task", map[string]any{"service": "helper", "text": "work"}); isError || !strings.Contains(text, taskHere+"alpha") {
		t.Errorf("send_task: %q", text)
	}
	if calls := alpha.got(); !slices.Equal(calls, []string{"SendMessage"}) {
		t.Errorf("calls: %q", calls)
	}
}

// The server starts and offers its tools with no node running, uses those
// that run, says which don't, and finds a node again after a restart.
func TestBridgeWithNodesDown(t *testing.T) {
	one, two := twoNodes(t)
	session := bridgeClient(t, one)
	start := time.Now()
	if text, isError := callBridge(t, session, "list_local_services", nil); !isError || !strings.Contains(text, "context one: no running agentiscaled at "+one) || !strings.Contains(text, "context two: ") {
		t.Errorf("no node runs: %q", text)
	}

	fakeNodeIn(t, two, &bridgeNode{name: "beta", peerID: peerTwo})
	if notes := wantRows(t, session, "list_local_services", "two "+peerTwo+" helper"); !strings.Contains(notes, "Not included:\ncontext one: no running agentiscaled") {
		t.Errorf("notes: %q", notes)
	}
	// Another node's agent is not taken for the default node's.
	if text, isError := callBridge(t, session, "get_agent_card", map[string]any{"service": "helper"}); !isError || !strings.Contains(text, "no running agentiscaled at "+one) || !strings.Contains(text, peerTwo) {
		t.Errorf("agent of the default node, which is down: %q", text)
	}
	if text, isError := callBridge(t, session, "get_agent_card", map[string]any{"peer_id": peerTwo, "service": "helper"}); isError {
		t.Errorf("agent of the other node: %q", text)
	}
	if text, isError := callBridge(t, session, "get_agent_card", map[string]any{"peer_id": farOne, "service": "far"}); !isError || !strings.Contains(text, "context one: no running") {
		t.Errorf("peer of a network whose node is down: %q", text)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("calls to a node that is down took %v", took)
	}

	alpha := fakeNodeIn(t, one, &bridgeNode{name: "alpha", peerID: peerOne})
	wantRows(t, session, "list_local_services", "one "+peerOne+" helper", "two "+peerTwo+" helper")
	alpha.stop()
	fakeNodeIn(t, one, &bridgeNode{name: "alpha-2", peerID: peerOne})
	if text, isError := callBridge(t, session, "get_agent_card", map[string]any{"peer_id": peerOne, "service": "helper"}); isError || !strings.Contains(text, "through alpha-2") {
		t.Errorf("default node restarted: %q", text)
	}

	// A halted node says why; the others stay in reach.
	if err := os.WriteFile(filepath.Join(one, nodestate.HaltFile), []byte(`{"message":"removed from the network"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if notes := wantRows(t, session, "list_local_services", "two "+peerTwo+" helper"); !strings.Contains(notes, "context one: removed from the network") {
		t.Errorf("notes: %q", notes)
	}
}

// Switching the current context, or a file of contexts that can't be read,
// leaves a running server on the node it started with.
func TestBridgeKeepsItsDefaultNode(t *testing.T) {
	one, two := twoNodes(t)
	fakeNodeIn(t, one, &bridgeNode{name: "alpha", peerID: peerOne})
	fakeNodeIn(t, two, &bridgeNode{name: "beta", peerID: peerTwo})
	session := bridgeClient(t, one)
	if _, err := nodestate.UseContext("two"); err != nil {
		t.Fatal(err)
	}
	wantRows(t, session, "list_local_services", "one "+peerOne+" helper", "two "+peerTwo+" helper")
	if err := os.WriteFile(nodestate.ClientFilePath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if text, isError := callBridge(t, session, "get_agent_card", map[string]any{"service": "helper"}); isError || !strings.Contains(text, "through alpha") {
		t.Errorf("default node: %q", text)
	}
}

// A flag or a variable that names a node keeps the client on that node's
// network; nothing it calls or lists touches another node.
func TestBridgeOfANamedNodeServesOnlyThatOne(t *testing.T) {
	one, two := twoNodes(t)
	alpha := fakeNodeIn(t, one, &bridgeNode{name: "alpha", peerID: peerOne, far: []string{farOne}})
	beta := fakeNodeIn(t, two, &bridgeNode{name: "beta", peerID: peerTwo, far: []string{farTwo}})
	if _, err := nodestate.UseContext("one"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		env  string
		only bool
	}{
		{"nothing", nil, "", false},
		{"data-dir", []string{"-data-dir", two}, "", true},
		{"context", []string{"-context", "two"}, "", true},
		{"data-dir variable", nil, nodestate.DataDirEnv + "=" + two, true},
		{"context variable", nil, nodestate.ContextEnv + "=two", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if name, value, ok := strings.Cut(tc.env, "="); ok {
				t.Setenv(name, value)
			}
			dir, only, err := mcpNode(tc.args)
			if err != nil || only != tc.only {
				t.Fatalf("only %t, %v", only, err)
			}
			session := connectBridge(t, newBridge(dir, only, 0))
			if !only {
				wantRows(t, session, "discover_remote_services", "one "+farOne+" far", "two "+farTwo+" far")
				return
			}
			alpha.got()
			beta.got()
			if text, _ := callBridge(t, session, meshInfoTool, nil); text != `{"connected_peers":[],"peer_id":"`+peerTwo+`"}` {
				t.Errorf("mesh info: %s", text)
			}
			for _, target := range []map[string]any{{"peer_id": peerOne, "service": "helper"}, {"peer_id": farOne, "service": "far"}} {
				if text, isError := callBridge(t, session, "get_agent_card", target); !isError {
					t.Errorf("another network's agent: %q", text)
				}
			}
			if text, isError := callBridge(t, session, "get_agent_card", map[string]any{"service": "helper"}); isError || !strings.Contains(text, "through beta") {
				t.Errorf("its own agent: %q", text)
			}
			if calls := alpha.got(); len(calls) > 0 {
				t.Errorf("the other node was called: %q", calls)
			}
		})
	}
}

// At login the client may start before its node's service: a call waits for
// the node for a while after the server started.
func TestBridgeWaitsForItsNodeToStart(t *testing.T) {
	one, _ := twoNodes(t)
	b := newBridge(one, false, 20*time.Second)
	done := make(chan error, 1)
	go func() {
		_, err := b.nodes.find(t.Context())
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the call did not wait: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	fakeNodeIn(t, one, &bridgeNode{name: "alpha", peerID: peerOne})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
