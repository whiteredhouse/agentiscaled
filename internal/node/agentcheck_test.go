package node

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// checkStub is a node that answers checks with answer and keeps the agents
// it was asked to check.
type checkStub struct {
	mu     sync.Mutex
	answer agentCheck
	asked  []agentConfig
}

func serveCheckStub(t *testing.T, dataDir string) *checkStub {
	t.Helper()
	stub := &checkStub{}
	listener, err := listenAgentSocket(filepath.Join(dataDir, localAgentSocketName))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+checkPath, func(w http.ResponseWriter, r *http.Request) {
		serveCheck(w, r, func(_ context.Context, a agentConfig) agentCheck {
			stub.mu.Lock()
			defer stub.mu.Unlock()
			stub.asked = append(stub.asked, a)
			return stub.answer
		})
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(listener)
	t.Cleanup(func() { srv.Close() })
	return stub
}

// osClaudeAgent is an os Claude Code agent whose CLI is a fake that
// records whether it ran.
func osClaudeAgent(t *testing.T) (a agentConfig, record string) {
	t.Helper()
	acceptAnyIsolation(t)
	command, record := writeFakeCLI(t, fakeDir(t), fakeCLI{name: "claude", version: "9.9.9 (Claude Code)"}, fakeOutput{})
	return agentConfig{Runtime: "claude", Name: "helper", OwnConfig: true, Isolation: isolationOS, Dir: t.TempDir(), Command: command}, record
}

func cliRan(record string) bool {
	_, version := os.Stat(record + ".version.env")
	_, runs := os.Stat(record + ".runs")
	return version == nil || runs == nil
}

// A command checks an os agent's CLI through the running node, which runs
// it in its sandbox, and never runs that CLI itself.
func TestCommandAsksTheNodeToCheck(t *testing.T) {
	data := shortTempDir(t)
	a, record := osClaudeAgent(t)
	stub := serveCheckStub(t, data)

	stub.answer = agentCheck{Err: "the CLI is too old"}
	check := a
	if err := checkAgent(context.Background(), &check, data, true, nil); err == nil || err.Error() != "the CLI is too old" {
		t.Fatalf("the node's answer: %v", err)
	}
	stub.answer = agentCheck{SignedIn: false}
	check = a
	if err := checkAgent(context.Background(), &check, data, true, nil); err == nil || !strings.Contains(err.Error(), "signed in") {
		t.Fatalf("not signed in: %v", err)
	}
	stub.answer = agentCheck{SignedIn: true}
	check = a
	if err := checkAgent(context.Background(), &check, data, true, nil); err != nil {
		t.Fatal(err)
	}
	if len(stub.asked) != 3 || stub.asked[0].Command != a.Command || stub.asked[0].Runtime != "claude" {
		t.Errorf("the node was asked %+v", stub.asked)
	}
	if cliRan(record) {
		t.Error("the command ran the agent's CLI")
	}

	// The wizard asks the node whether the agent is signed in too.
	o := &agentOffer{runtime: "claude", name: "helper", dataDir: data, command: a.Command, policy: agentPolicy{}, isolation: isolationOS}
	w := &wizard{out: &strings.Builder{}}
	if !w.signedIn(context.Background(), o, a.Command, agentProfileDir(data, o.config().stateKey()), nil) {
		t.Error("the node's answer, signed in, wasn't taken")
	}
	if cliRan(record) {
		t.Error("the wizard ran the agent's CLI")
	}
}

// With no node running, a command leaves an os agent's checks to the node,
// which runs them as it starts the agent, and runs none of them itself.
func TestNoNodeLeavesTheCheckToTheNode(t *testing.T) {
	data := shortTempDir(t)
	a, record := osClaudeAgent(t)
	if err := checkAgent(context.Background(), &a, data, true, nil); err != nil {
		t.Fatal(err)
	}
	if cliRan(record) {
		t.Error("the command ran the agent's CLI")
	}
}

// Only the node, which owns the sandbox, runs an os agent's CLI to check
// it: in any other process the check is refused, not run outside the
// sandbox.
func TestOnlyTheNodeRunsSandboxedChecks(t *testing.T) {
	data := t.TempDir()
	a, record := osClaudeAgent(t)
	registerProbes(a, data, nil)
	t.Cleanup(func() { probeSandboxes.Delete(agentProfileDir(data, a.stateKey())) })
	if _, err := probe(nil, agentProfileDir(data, a.stateKey()), a.Command, "--version"); !errors.Is(err, errChecksInNode) {
		t.Fatalf("a check outside the node: %v", err)
	}
	if cliRan(record) {
		t.Error("the CLI ran outside the node's sandbox")
	}
	if _, err := a.newRuntime(context.Background(), data, nil); !errors.Is(err, errChecksInNode) {
		t.Fatalf("the runtime outside the node: %v", err)
	}
	if cliRan(record) {
		t.Error("the CLI ran outside the node's sandbox")
	}
}
