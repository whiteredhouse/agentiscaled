package caller

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		// A runtime starts it in the run with the run's ticket: it
		// holds no credential of the owner's.
		{"network-bridge", "-url", "x"},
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
// agentiscaled keeps to the turn there, so it serves no MCP server of the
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
