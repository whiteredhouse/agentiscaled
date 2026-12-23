package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	if os.Getenv("AGENTISCALED_TEST_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}
func TestSingularCommandGroups(t *testing.T) {
	t.Setenv("AGENTISCALED_TEST_MAIN", "1")
	t.Setenv("PATH", t.TempDir())
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDir, "agentiscaled.json"), []byte(`{"clients":"none"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		singular, plural string
		args             []string
		want             string
	}{
		{"agent", "agents", []string{"list", "-data-dir", dataDir}, "agentiscaled agent add"},
		{"client", "clients", []string{"list", "-data-dir", dataDir}, "codex"},
		{"runtime", "runtimes", []string{"list"}, "RUNTIME"},
	} {
		t.Run(tc.singular, func(t *testing.T) {
			out, err := exec.Command(os.Args[0], append([]string{tc.singular}, tc.args...)...).CombinedOutput()
			if err != nil || !strings.Contains(string(out), tc.want) {
				t.Errorf("%s %v: %v\n%s", tc.singular, tc.args, err, out)
			}
			out, err = exec.Command(os.Args[0], append([]string{tc.plural}, tc.args...)...).CombinedOutput()
			if err == nil || !strings.Contains(string(out), `unknown command "`+tc.plural+`"`) {
				t.Errorf("expected %s to be rejected as an unknown command, got %v\n%s", tc.plural, err, out)
			}
		})
	}
}

// The client's commands are agentiscale's: agentiscaled refuses them and
// names the command to run instead.
func TestClientCommandsAreAgentiscales(t *testing.T) {
	t.Setenv("AGENTISCALED_TEST_MAIN", "1")
	for _, cmd := range []string{"network", "task", "mcp", "skill"} {
		out, err := exec.Command(os.Args[0], cmd, "x").CombinedOutput()
		if err == nil || !strings.Contains(string(out), `unknown command "`+cmd+`": the client, agentiscale, has it (agentiscale `+cmd+`)`) {
			t.Errorf("%s: %v\n%s", cmd, err, out)
		}
	}
}

// In a hosted agent's turn, agentiscaled runs nothing that acts as the
// node's owner.
func TestTurnRefusesNodeCommands(t *testing.T) {
	t.Setenv("AGENTISCALED_TEST_MAIN", "1")
	t.Setenv("AGENTISCALE_NETWORK_URL", "http://127.0.0.1:1/mcp")
	t.Setenv("AGENTISCALE_NETWORK_TOKEN", "t")
	for _, args := range [][]string{{"agent", "list"}, {"up"}, {"task", "send", "x", "y"}} {
		out, err := exec.Command(os.Args[0], args...).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "is not open to an agent's task") {
			t.Errorf("%q in a turn: %v\n%s", args, err, out)
		}
	}
	if out, err := exec.Command(os.Args[0], "version").CombinedOutput(); err != nil || !strings.HasPrefix(string(out), "agentiscaled ") {
		t.Errorf("version in a turn: %v\n%s", err, out)
	}
}

// A command given no -data-dir or -context stops when the node it would
// take cannot be told, here from an unknown AGENTISCALE_CONTEXT, rather
// than act on another node; either flag names the node in its place.
func TestCommandsStopWithoutAKnownNode(t *testing.T) {
	t.Setenv("AGENTISCALED_TEST_MAIN", "1")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("AGENTISCALE_DATA_DIR", "")
	t.Setenv("AGENTISCALE_NETWORK_URL", "")
	t.Setenv("AGENTISCALE_NETWORK_TOKEN", "")
	t.Setenv("AGENTISCALE_CONTEXT", "nope")
	for _, args := range [][]string{
		{"up", "-y"}, {"run"}, {"down"}, {"reset"}, {"status"},
		{"client", "list"}, {"client", "connect"}, {"client", "disconnect"},
		{"agent", "list"}, {"agent", "add", "codex", "-y"}, {"agent", "set", "x"}, {"agent", "rename", "x", "y"},
		{"agent", "remove", "x"}, {"agent", "drain", "x"}, {"agent", "undrain", "x"},
	} {
		out, err := exec.Command(os.Args[0], args...).CombinedOutput()
		if err == nil || !strings.Contains(string(out), "AGENTISCALE_CONTEXT=nope") {
			t.Errorf("%q: %v\n%s", args, err, out)
		}
	}
	dataDir := t.TempDir()
	if out, err := exec.Command(os.Args[0], "status", "-data-dir", dataDir).CombinedOutput(); strings.Contains(string(out), "AGENTISCALE_CONTEXT") {
		t.Errorf("status -data-dir: %v\n%s", err, out)
	}
	if out, err := exec.Command(os.Args[0], "status", "-context", "default").CombinedOutput(); strings.Contains(string(out), "AGENTISCALE_CONTEXT") {
		t.Errorf("status -context default: %v\n%s", err, out)
	}
}
