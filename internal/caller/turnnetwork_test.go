package caller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// A hosted agent's turn may run only the commands that call the network
// through the turn: none that acts as the node's owner.
func TestTurnCommand(t *testing.T) {
	for _, args := range [][]string{
		{"network", "agent", "list", "-json"},
		{"network", "agent", "card", "helper"},
		{"task", "send", "-timeout", "2m", "helper", "hi"},
		{"task", "wait", "PEER/helper/1"},
		{"task", "cancel", "PEER/helper/1"},
		{"version"},
		{"help"},
	} {
		if err := TurnCommand(args); err != nil {
			t.Errorf("%q: %v", args, err)
		}
	}
	for _, args := range [][]string{
		nil,
		{"-data-dir", "/tmp/x"},
		{"agent", "remove", "helper"},
		{"agent", "drain", "helper"},
		{"agent", "add", "codex"},
		{"client", "connect", "codex"},
		{"up"},
		{"down"},
		{"reset"},
		{"run"},
		{"mcp"},
		{"skill", "install"},
		{"status"},
		{"runtime", "list"},
		{"network", "tool", "call", "x"},
		{"network-bridge", "-url", "x"},
		{"task", "status", "x"},
		{"task"},
		{"network"},
	} {
		err := TurnCommand(args)
		if err == nil || !strings.Contains(err.Error(), "not open to an agent's task") {
			t.Errorf("%q: %v", args, err)
		}
	}
}

// Outside a turn, the commands that use the node's socket say first that
// its node has halted.
func TestCommandsReportAHaltedNode(t *testing.T) {
	t.Setenv(NetworkURLEnv, "")
	t.Setenv(NetworkTokenEnv, "")
	dir := t.TempDir()
	halt, _ := json.Marshal(nodestate.Halt{Reason: "credential_refused", Message: "this node has halted"})
	if err := os.WriteFile(filepath.Join(dir, nodestate.HaltFile), halt, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for name, run := range map[string]func() error{
		"network agent list": func() error {
			return RunNetwork(ctx, []string{"agent", "list", "-data-dir", dir}, strings.NewReader(""), io.Discard, io.Discard)
		},
		"task send": func() error {
			return RunTaskSend(ctx, []string{"-data-dir", dir, "-timeout", "5s", "helper", "hi"}, strings.NewReader(""), io.Discard, io.Discard)
		},
	} {
		// The line is worded for the node's directory as it is read.
		if err := run(); err == nil || err.Error() != nodestate.HaltMessage("credential_refused", "", dir) {
			t.Errorf("%s on a halted node: %v", name, err)
		}
	}
}

// A hosted agent's run is marked whether or not it may call the network:
// agentiscale keeps to the turn there, so it serves no MCP server of the
// owner's (TurnCommand refuses mcp) and never opens the node's socket.
func TestAgentRunWithoutNetwork(t *testing.T) {
	t.Setenv(NetworkURLEnv, "")
	t.Setenv(NetworkTokenEnv, "")
	t.Setenv(AgentRunEnv, "1")
	if !InTurn() {
		t.Fatal("a marked run is not in a turn")
	}
	err := RunNetwork(context.Background(), []string{"agent", "list", "-data-dir", t.TempDir()}, strings.NewReader(""), io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "no network of its own") {
		t.Errorf("network agent list in a marked run without the network: %v", err)
	}
	if err := RunTaskSend(context.Background(), []string{"-data-dir", t.TempDir(), "helper", "hi"}, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "no network of its own") {
		t.Errorf("task send in a marked run without the network: %v", err)
	}
}

// A node from before every agent's row had a peer ID, which still runs after
// an upgrade until it restarts, lists its own agents without one. They are
// still this node's: preferred, shown as local, and named in a task's
// reference that task wait and task cancel take.
func TestTurnOfANodeWithoutPeerIDsOnItsAgents(t *testing.T) {
	const list = `{"peer_id":"` + peerOne + `","agents":[{"service":"helper","runtime":"codex"},{"service":"helper","peer_id":"` + farOne + `"},{"service":"far","peer_id":"` + farOne + `"}]}`
	const id = "3f2b6c1e-9d4a-4c1b-8f0e-2a7d5b9c1e33"
	server := mcp.NewServer(&mcp.Implementation{Name: "agentiscale-network", Version: "0.1.0"}, nil)
	var calls []string
	for name, answer := range map[string]string{
		"list_agents": list,
		"send_task":   `{"task_id":"` + id + `","state":"submitted"}`,
		"get_task":    `{"task_id":"` + id + `","state":"completed","terminal":"completed","result":"done"}`,
		"cancel_task": `{"task_id":"` + id + `","state":"cancelled","terminal":"cancelled"}`,
	} {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var target Target
			if err := json.Unmarshal(req.Params.Arguments, &target); err != nil {
				return nil, err
			}
			if name != "list_agents" {
				calls = append(calls, name+" "+target.PeerID+"/"+target.Service.String())
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: answer}}, StructuredContent: json.RawMessage(answer)}, nil
		})
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	node := httptest.NewServer(mux)
	defer node.Close()
	t.Setenv(NetworkURLEnv, node.URL+"/mcp")
	t.Setenv(NetworkTokenEnv, "turn-token")
	dir := t.TempDir()

	var out strings.Builder
	if err := RunNetwork(t.Context(), []string{"agent", "list", "-data-dir", dir, "-json"}, nil, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	var got AgentList
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil || len(got.Agents) != 3 || got.Agents[0].PeerID != peerOne || got.Agents[1].PeerID != farOne {
		t.Errorf("network agent list -json: %s", out.String())
	}
	out.Reset()
	if err := RunNetwork(t.Context(), []string{"agent", "list", "-data-dir", dir}, nil, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(out.String(), "\n"); len(lines) < 2 || strings.Join(strings.Fields(lines[1])[:2], " ") != "helper local" {
		t.Errorf("network agent list:\n%s", out.String())
	}

	out.Reset()
	if err := RunTaskSend(t.Context(), []string{"-data-dir", dir, "-no-wait", "helper", "hi"}, nil, &out, io.Discard); err != nil {
		t.Fatalf("task send: %v", err)
	}
	ref := strings.TrimSpace(out.String())
	if ref != peerOne+"/helper/"+id {
		t.Errorf("task send printed the reference %q", ref)
	}
	if err := RunTaskWait(t.Context(), []string{"-data-dir", dir, ref}, io.Discard, io.Discard); err != nil {
		t.Errorf("task wait: %v", err)
	}
	if err := RunTaskCancel(t.Context(), []string{"-data-dir", dir, ref}, io.Discard, io.Discard); err != nil {
		t.Errorf("task cancel: %v", err)
	}
	const here = " " + peerOne + "/helper"
	if want := "send_task" + here + ", get_task" + here + ", cancel_task" + here; strings.Join(calls, ", ") != want {
		t.Errorf("calls %q, want %s", calls, want)
	}
}
