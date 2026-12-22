package caller

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

const ancestorHelperEnv = "AGENTISCALE_TEST_ANCESTOR_HELPER"

// A process whose runtime left the run's marker out of its environment, as
// Codex does for the MCP servers it starts, still finds the run in the
// processes it descends from; one outside any run does not.
func TestAgentRunFromAncestor(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("ancestors' environments are read on Linux and macOS only")
	}
	for _, tc := range []struct {
		name   string
		marked bool
	}{{"marked run", true}, {"no run", false}} {
		t.Run(tc.name, func(t *testing.T) {
			// This process starts the "runtime", with the marker or
			// without, which starts the "server" without it.
			cmd := exec.Command(os.Args[0], "-test.run=^TestAgentRunAncestorHelper$")
			cmd.Env = append(withoutAncestorEnv(os.Environ()), ancestorHelperEnv+"=runtime")
			if tc.marked {
				cmd.Env = append(cmd.Env, AgentRunEnv+"=1")
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("helper: %v\n%s", err, out)
			}
			want := "agent run: false, in turn: false"
			if tc.marked {
				want = "agent run: true, in turn: true"
			}
			if !strings.Contains(string(out), want) {
				t.Errorf("server says %q, want %q", out, want)
			}
		})
	}
}

func TestAgentRunAncestorHelper(t *testing.T) {
	switch os.Getenv(ancestorHelperEnv) {
	case "runtime":
		cmd := exec.Command(os.Args[0], "-test.run=^TestAgentRunAncestorHelper$")
		cmd.Env = append(withoutAncestorEnv(os.Environ()), ancestorHelperEnv+"=server")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	case "server":
		if os.Getenv(AgentRunEnv) != "" {
			t.Fatal("the server has the marker itself")
		}
		os.Stdout.WriteString("agent run: " + boolString(agentRun()) + ", in turn: " + boolString(InTurn()) + "\n")
	default:
		t.Skip("helper for TestAgentRunFromAncestor")
	}
}

func withoutAncestorEnv(env []string) []string {
	var kept []string
	for _, kv := range env {
		if strings.HasPrefix(kv, AgentRunEnv+"=") || strings.HasPrefix(kv, ancestorHelperEnv+"=") ||
			strings.HasPrefix(kv, NetworkURLEnv+"=") || strings.HasPrefix(kv, NetworkTokenEnv+"=") {
			continue
		}
		kept = append(kept, kv)
	}
	return kept
}

func boolString(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func TestMarkedRun(t *testing.T) {
	for env, want := range map[string]bool{
		"":                                   false,
		"PATH=/bin":                          false,
		AgentRunEnv + "=":                    false,
		AgentRunEnv + "=1":                   true,
		"X" + AgentRunEnv + "=1":             false,
		"PATH=/bin\x00" + AgentRunEnv + "=1": true,
	} {
		if got := markedRun(strings.Split(env, "\x00")); got != want {
			t.Errorf("markedRun(%q) = %v", env, got)
		}
	}
}
