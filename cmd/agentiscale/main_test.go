package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	if os.Getenv("AGENTISCALE_TEST_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// agentiscale reaches a running node through its socket, so it is built
// without the node: neither agentiscaled's node package nor the mesh node
// it embeds.
func TestClientDoesNotLinkTheNode(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for _, pkg := range strings.Fields(string(out)) {
		if pkg == "github.com/whiteredhouse/agentiscaled/internal/node" || strings.HasPrefix(pkg, "github.com/google/agentmesh/") && pkg != "github.com/google/agentmesh/api" {
			t.Errorf("agentiscale depends on %s", pkg)
		}
	}
}

func run(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(append(os.Environ(), "AGENTISCALE_TEST_MAIN=1", "AGENTISCALE_NETWORK_URL=", "AGENTISCALE_NETWORK_TOKEN="), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestCommands(t *testing.T) {
	if out, err := run(t, nil, "version"); err != nil || !strings.HasPrefix(out, "agentiscale ") {
		t.Errorf("version: %v\n%s", err, out)
	}
	if out, err := run(t, nil, "help"); err != nil || !strings.Contains(out, "task     send a task") {
		t.Errorf("help: %v\n%s", err, out)
	}
	if out, err := run(t, nil, "skill"); err != nil || !strings.Contains(out, "name: agentiscale") {
		t.Errorf("skill: %v\n%s", err, out)
	}
	// The node's commands are agentiscaled's.
	for _, cmd := range []string{"up", "agent", "run", "status"} {
		if out, err := run(t, nil, cmd); err == nil || !strings.Contains(out, `unknown command "`+cmd+`"`) {
			t.Errorf("%s: %v\n%s", cmd, err, out)
		}
	}
	if _, err := run(t, nil); err == nil {
		t.Error("agentiscale without a command succeeded")
	}
}

// In a hosted agent's turn, agentiscale refuses what acts as the node's
// owner before it reads any flag.
func TestTurnRefusesOwnerCommands(t *testing.T) {
	turn := []string{"AGENTISCALE_NETWORK_URL=http://127.0.0.1:1/mcp", "AGENTISCALE_NETWORK_TOKEN=t"}
	for _, args := range [][]string{{"mcp"}, {"client", "connect"}, {"skill", "install"}, {"network", "tool", "find"}} {
		out, err := run(t, turn, args...)
		if err == nil || !strings.Contains(out, "is not open to an agent's task") {
			t.Errorf("%q in a turn: %v\n%s", args, err, out)
		}
	}
	if out, err := run(t, turn, "version"); err != nil {
		t.Errorf("version in a turn: %v\n%s", err, out)
	}
}

// A command given no -data-dir or -context stops when the node it would
// reach cannot be told, here from an unknown AGENTISCALE_CONTEXT, rather
// than reach another node.
func TestCommandsStopWithoutAKnownNode(t *testing.T) {
	home := t.TempDir()
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + home + "/.config", "AGENTISCALE_DATA_DIR=", "AGENTISCALE_CONTEXT=nope"}
	for _, args := range [][]string{
		{"mcp"}, {"network", "agent", "list"}, {"network", "agent", "card", "x"}, {"network", "tool", "find", "x"},
		{"task", "send", "x", "y"}, {"task", "wait", "x"}, {"task", "cancel", "x"},
	} {
		out, err := run(t, env, args...)
		if err == nil || !strings.Contains(out, "AGENTISCALE_CONTEXT=nope") {
			t.Errorf("%q: %v\n%s", args, err, out)
		}
	}
}
