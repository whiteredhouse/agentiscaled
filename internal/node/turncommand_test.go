package node

import (
	"strings"
	"testing"
)

// In a hosted agent's turn, agentiscaled runs only the network bridge its
// runtime starts, version and help: the turn calls the network with
// agentiscale, and every other agentiscaled command acts as the node's
// owner.
func TestTurnCommand(t *testing.T) {
	for _, args := range [][]string{
		{"version"},
		{"help"},
		{"network-bridge", "-url", "http://127.0.0.1:1/mcp"},
	} {
		if err := TurnCommand(args); err != nil {
			t.Errorf("%q: %v", args, err)
		}
	}
	for _, args := range [][]string{
		nil,
		{"-data-dir", "/tmp/x"},
		{"agent", "remove", "helper"},
		{"agent", "add", "codex"},
		{"client", "connect", "codex"},
		{"up"},
		{"down"},
		{"reset"},
		{"run"},
		{"status"},
		{"runtime", "list"},
		{"task", "send", "helper", "hi"},
		{"network", "agent", "list"},
		{"mcp"},
	} {
		err := TurnCommand(args)
		if err == nil || !strings.Contains(err.Error(), "not open to an agent's task") || !strings.Contains(err.Error(), "agentiscale network agent list") {
			t.Errorf("%q: %v", args, err)
		}
	}
}
