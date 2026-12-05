package caller

import (
	"strings"
	"testing"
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
