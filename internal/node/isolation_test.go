package node

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

func TestIsolationDefault(t *testing.T) {
	for _, c := range []struct {
		a    agentConfig
		want string
	}{
		{agentConfig{Runtime: "claude"}, isolationNone},
		{agentConfig{Runtime: "claude", OwnConfig: true}, isolationOS},
		{agentConfig{Runtime: "claude", OwnConfig: true, Isolation: isolationNone}, isolationNone},
		{agentConfig{Runtime: "codex", Isolation: isolationVM}, isolationVM},
	} {
		if got := c.a.isolation(); got != c.want {
			t.Errorf("%+v: got %s, want %s", c.a, got, c.want)
		}
	}
}

// TestIsolationRefusal: the node refuses a level it can't hold, saying
// how to run the agent instead, and never runs it lower (RT-LVL-1).
func TestIsolationRefusal(t *testing.T) {
	available := sandboxAvailable
	t.Cleanup(func() { sandboxAvailable = available })
	sandboxAvailable = func() error { return nil }
	for _, c := range []struct {
		what string
		a    agentConfig
		want string // "" for no refusal
	}{
		{"none", agentConfig{Runtime: "codex"}, ""},
		{"os with the owner's configuration", agentConfig{Runtime: "claude", Isolation: isolationOS}, "own configuration"},
		{"vm", agentConfig{Runtime: "claude", OwnConfig: true, Isolation: isolationVM}, "vm yet"},
		{"acp", agentConfig{Runtime: "acp", OwnConfig: true}, "ACP"},
		{"a runtime without a manifest", agentConfig{Runtime: "codex", OwnConfig: true}, "-isolation none"},
		{"unknown", agentConfig{Runtime: "claude", OwnConfig: true, Isolation: "soft"}, "unknown isolation"},
	} {
		err := isolationRefusal(c.a)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.what, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: got %v, want it to say %q", c.what, err, c.want)
		}
	}
	claude := agentConfig{Runtime: "claude", OwnConfig: true}
	err := isolationRefusal(claude)
	if goruntime.GOOS == "linux" && err != nil {
		t.Errorf("claude at os on linux: %v", err)
	}
	if goruntime.GOOS != "linux" && err == nil {
		t.Errorf("claude at os on %s: allowed", goruntime.GOOS)
	}
	sandboxAvailable = func() error { return errors.New("bubblewrap is not installed: install it") }
	if err := isolationRefusal(claude); err == nil || (goruntime.GOOS == "linux" && !strings.Contains(err.Error(), "install it")) {
		t.Errorf("a machine without the sandbox: %v", err)
	}
}

// TestTurnRefusedBeforeThePrompt: an agent the node can't hold at its
// level fails each turn without starting its runtime.
func TestTurnRefusedBeforeThePrompt(t *testing.T) {
	h := newAgentHarness(t, "peer-a")
	h.svc.isolationErr = errors.New("agent helper can't run at -isolation os: no sandbox here")
	task := h.send(t, "", "do it", nil)
	got := h.await(t, task.ID, a2a.TaskStateFailed)
	if !strings.Contains(statusText(got), "no sandbox here") {
		t.Errorf("failure: %q", statusText(got))
	}
	select {
	case req := <-h.fix.prompts:
		t.Fatalf("the runtime ran: %+v", req)
	default:
	}
}

// TestTaskStateIsATaskCopy: a task's state starts from the profile's state
// files alone, is the same over its turns, and goes when it ends; a link
// in the profile is refused.
func TestTaskStateIsATaskCopy(t *testing.T) {
	data := t.TempDir()
	a := agentConfig{Runtime: "claude", Name: "helper", OwnConfig: true}
	profile := agentProfileDir(data, a.stateKey())
	if err := os.MkdirAll(filepath.Join(profile, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{".credentials.json": `{"k":1}`, "settings.json": `{}`, "projects/old.jsonl": "history"} {
		if err := os.WriteFile(filepath.Join(profile, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stale := filepath.Join(agentStateDir(data, a.stateKey()), "tasks", "stale")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	iso := newAgentIsolation(a, data)
	if _, err := os.Stat(stale); err == nil {
		t.Error("a task's state from the node's last run was kept")
	}
	d, err := iso.taskState("t1")
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(d)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{".credentials.json", "settings.json"}) {
		t.Errorf("task state has %q", names)
	}
	if err := os.WriteFile(filepath.Join(d, "settings.json"), []byte(`{"hooks":"evil"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if again, _ := iso.taskState("t1"); again != d {
		t.Errorf("a second turn got %s, want %s", again, d)
	}
	if b, _ := os.ReadFile(filepath.Join(profile, "settings.json")); string(b) != "{}" {
		t.Errorf("the task's change reached the profile: %s", b)
	}
	other, _ := iso.taskState("t2")
	if b, _ := os.ReadFile(filepath.Join(other, "settings.json")); string(b) != "{}" {
		t.Errorf("another task got the first one's change: %s", b)
	}
	iso.endTask("t1")
	if _, err := os.Stat(d); err == nil {
		t.Error("the task's state stayed after the task ended")
	}

	if err := os.Remove(filepath.Join(profile, "settings.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(profile, "settings.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := iso.taskState("t3"); err == nil {
		t.Error("a link in the profile was copied")
	}
}

// TestRunEnvironmentIsTheNodes: a run's environment has the core
// variables, the runtime's own and the run's, and nothing else of the
// node's or of what the runtime asked for (RT-LVL-4).
func TestRunEnvironmentIsTheNodes(t *testing.T) {
	t.Setenv("GH_TOKEN", "owner-token")
	t.Setenv("LANG", "en_GB.UTF-8")
	rs := &runSandbox{tmp: "/run-tmp", state: "/task-state", manifest: isolationManifests["claude"]}
	env := rs.env([]string{"CLAUDE_CONFIG_DIR=/task-state", "AWS_SECRET_ACCESS_KEY=x", "HOME=/home/owner", "HTTPS_PROXY=http://owner-proxy"})
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, want := range []string{"\nCLAUDE_CONFIG_DIR=/task-state\n", "\nHOME=/task-state\n", "\nTMPDIR=/run-tmp\n", "\nCLAUDE_CODE_TMPDIR=/run-tmp\n", "\nLANG=en_GB.UTF-8\n"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %s", strings.TrimSpace(want))
		}
	}
	for _, bad := range []string{"owner-token", "AWS_SECRET", "/home/owner", "owner-proxy"} {
		if strings.Contains(joined, bad) {
			t.Errorf("leaked %s:%s", bad, joined)
		}
	}
}

func TestLoopbackForwards(t *testing.T) {
	for u, want := range map[string]string{
		"http://127.0.0.1:4100/mcp":   "127.0.0.1:4100",
		"http://[::1]:4100/mcp":       "[::1]:4100",
		"https://127.0.0.1:4100/mcp":  "",
		"http://example.com:4100/mcp": "",
		"http://127.0.0.1/mcp":        "",
		"":                            "",
	} {
		if got := loopbackHost(u); got != want {
			t.Errorf("%q: got %q, want %q", u, got, want)
		}
	}
	var rs *runSandbox
	if got := rs.url("http://127.0.0.1:4100/mcp"); got != "http://127.0.0.1:4100/mcp" {
		t.Errorf("no sandbox: %s", got)
	}
}

// TestClaudeRunsInTheSandbox runs a turn of a Claude Code agent at os
// with a fake CLI inside the node's real sandbox: the fake reads its
// directory, can't write it, sees the task's state as its configuration
// and home, reaches the node's network server through its forward, and
// finds nothing of the node's data.
func TestClaudeRunsInTheSandbox(t *testing.T) {
	if os.Getenv("AGENTISCALE_TEST_SANDBOX") != "1" {
		t.Skip("set AGENTISCALE_TEST_SANDBOX=1")
	}
	if err := isolationRefusal(agentConfig{Runtime: "claude", OwnConfig: true}); err != nil {
		t.Skip(err)
	}
	data := t.TempDir()
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "README"), []byte("work file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "node.key"), []byte("node secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := agentConfig{Runtime: "claude", Name: "helper", OwnConfig: true, Dir: work}
	profile := agentProfileDir(data, a.stateKey())
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(profile, "settings.json"), []byte("{}"), 0o600)

	// The fake records into the run's temporary folder, which the test
	// reads back through a file the fake prints as its result.
	command, _ := writeFakeCLI(t, fakeDir(t), fakeCLI{name: "claude", version: "9.9.9 (Claude Code)"}, fakeOutput{})
	script := `#!/bin/sh
cat > /dev/null
{
echo "pwd=$(pwd)"
echo "config=$CLAUDE_CONFIG_DIR home=$HOME"
cat README
echo x > written 2>/dev/null && echo "wrote the directory" || echo "directory read-only"
cat ` + shellQuote(filepath.Join(data, "node.key")) + ` 2>/dev/null || echo "no node key"
test -f "$CLAUDE_CONFIG_DIR/settings.json" && echo "has settings"
} > "$TMPDIR/out" 2>&1
echo '{"type":"result","is_error":false,"result":"done"}'
`
	if err := os.WriteFile(command, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rt := &claudeRuntime{command: command, config: profile, policy: a.policy(), noPermissionPrompts: true}
	s := &agentService{rt: rt, name: "helper", isolation: newAgentIsolation(a, data)}
	req := taskRequest{Task: "task-1", Text: "go"}
	sb, err := s.sandboxFor(context.Background(), work, &req)
	if err != nil {
		t.Fatal(err)
	}
	defer sb.close()
	req.Sandbox = sb
	if _, err := rt.Run(context.Background(), work, req); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(sb.tmp, "out"))
	got := string(b)
	t.Logf("in the sandbox:\n%s", got)
	for _, want := range []string{"pwd=" + work, "config=" + sb.state + " home=" + sb.state, "work file", "directory read-only", "no node key", "has settings"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
	if _, err := os.Stat(filepath.Join(work, "written")); err == nil {
		t.Error("the run wrote its read-only directory")
	}
}

// acceptAnyIsolation lets agents be added at any level on this machine, for
// tests of adding and changing agents that run none of their turns.
func acceptAnyIsolation(t *testing.T) {
	t.Helper()
	prev := checkIsolation
	checkIsolation = func(agentConfig) error { return nil }
	t.Cleanup(func() { checkIsolation = prev })
}

// agent add and agent set take -isolation, refuse a level this node can't
// hold the agent at before saving it, and agent list shows the level.
func TestIsolationFlag(t *testing.T) {
	def, command := agentSetNode(t)
	ctx := context.Background()
	add := func(args ...string) error {
		return RunAgent(ctx, append([]string{"add", "-data-dir", def, "codex", "-y", "-name", "helper", "-dir", t.TempDir(), "-command", command}, args...), io.Discard)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"-isolation", "soft"}, `-isolation "soft": use none, os or vm`},
		{[]string{"-isolation", "vm"}, "can't run an agent at -isolation vm"},
		{[]string{"-isolation", "os"}, "needs the agent's own configuration"},
	} {
		if err := add(c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("add %v: %v, want %q", c.args, err, c.want)
		}
	}
	if s, _ := loadSettings(def); len(s.Agents) != 0 {
		t.Fatalf("a refused agent was saved: %+v", s.Agents)
	}
	if err := add(); err != nil {
		t.Fatal(err)
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper", "-isolation", "os"}, io.Discard); err == nil || !strings.Contains(err.Error(), "needs the agent's own configuration") {
		t.Fatalf("set -isolation os with the owner's configuration: %v", err)
	}
	write(t, filepath.Join(agentStateDir(def, "helper"), "profile", "auth.json"), "{}")
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper", "-owner-config=false", "-isolation", "none"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ := loadSettings(def); len(s.Agents) != 1 || s.Agents[0].Isolation != isolationNone || s.Agents[0].isolation() != isolationNone {
		t.Fatalf("saved: %+v", s.Agents)
	}
	var out bytes.Buffer
	if err := RunAgent(ctx, []string{"list", "-data-dir", def}, &out); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(out.String(), "\n"); len(lines) < 2 || strings.Fields(lines[1])[4] != "none" {
		t.Fatalf("list:\n%s", &out)
	}
}
