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
