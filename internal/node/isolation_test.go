package node

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/agentmesh/api"
	"github.com/google/uuid"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/sandbox"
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
		{"a runtime without a manifest", agentConfig{Runtime: "opencode", OwnConfig: true}, "-isolation none"},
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
	// Each runtime is held at os only on the systems its manifest names.
	system := levelSystem
	t.Cleanup(func() { levelSystem = system })
	for _, c := range []struct {
		rt, goos string
		held     bool
	}{
		{"claude", "linux", true},
		{"codex", "linux", true},
		{"claude", "darwin", true},
		{"codex", "darwin", true},
		{"claude", "windows", false},
		{"codex", "windows", false},
	} {
		levelSystem = c.goos
		err := isolationRefusal(agentConfig{Runtime: c.rt, OwnConfig: true})
		switch {
		case c.held && err != nil:
			t.Errorf("%s at os on %s: %v", c.rt, c.goos, err)
		case !c.held && (err == nil || !strings.Contains(err.Error(), "on "+c.goos)):
			t.Errorf("%s at os on %s: %v", c.rt, c.goos, err)
		}
	}
	levelSystem = "linux"
	sandboxAvailable = func() error { return errors.New("bubblewrap is not installed: install it") }
	if err := isolationRefusal(agentConfig{Runtime: "claude", OwnConfig: true}); err == nil || !strings.Contains(err.Error(), "install it") {
		t.Errorf("a machine without the sandbox: %v", err)
	}
}

// TestTurnRefusedBeforeThePrompt (rules I1, I5): an agent the node
// couldn't start fails each turn without starting its runtime.
func TestTurnRefusedBeforeThePrompt(t *testing.T) {
	h := newAgentHarness(t, "peer-a")
	h.svc.unavailable = errors.New("agent helper can't run at -isolation os: no sandbox here")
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
// files alone, without the profile's refreshable sign-in, is the same over
// its turns, and goes when it ends; a link in the profile is refused
// (rules I2, I4).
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
	iso := newAgentIsolation(a, data, testEgress(t))
	if _, err := os.Stat(stale); err != nil {
		t.Error("making the agent removed a task's state, which the agent it replaces may still use")
	}
	clearTaskStates(data)
	if _, err := os.Stat(stale); err == nil {
		t.Error("a task's state from the node's last run was kept")
	}
	d, err := iso.taskState("t1", nil)
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(d)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"settings.json"}) {
		t.Errorf("task state has %q", names)
	}
	if err := os.WriteFile(filepath.Join(d, "settings.json"), []byte(`{"hooks":"evil"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if again, _ := iso.taskState("t1", nil); again != d {
		t.Errorf("a second turn got %s, want %s", again, d)
	}
	if b, _ := os.ReadFile(filepath.Join(profile, "settings.json")); string(b) != "{}" {
		t.Errorf("the task's change reached the profile: %s", b)
	}
	other, _ := iso.taskState("t2", nil)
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
	if _, err := iso.taskState("t3", nil); err == nil {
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
	useMachineSandbox(t, "claude")
	data := t.TempDir()
	ownSandbox(t, data)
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
	os.WriteFile(filepath.Join(profile, ".credentials.json"), []byte("{}"), 0o600)
	if err := writeToken(profile, isolationManifests["claude"].token, "sk-ant-oat01-test"); err != nil {
		t.Fatal(err)
	}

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
test -f "$CLAUDE_CONFIG_DIR/.credentials.json" && echo "has the profile's sign-in"
echo "token=$CLAUDE_CODE_OAUTH_TOKEN"
echo "base=$ANTHROPIC_BASE_URL"
cat ` + shellQuote(tokenPath(profile, isolationManifests["claude"].token)) + ` 2>/dev/null || echo "no token file"
} > "$TMPDIR/out" 2>&1
echo '{"type":"result","is_error":false,"result":"done"}'
`
	if err := os.WriteFile(command, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rt := &claudeRuntime{command: command, config: profile, policy: a.policy(), noPermissionPrompts: true}
	s := &agentService{rt: rt, name: "helper", isolation: newAgentIsolation(a, data, testEgress(t))}
	req := taskRequest{Task: "task-1", Text: "go"}
	sb, err := s.sandboxFor(context.Background(), work, &req, func(error) {})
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
	for _, want := range []string{"pwd=" + realPath(t, work), "config=" + sb.state + " home=" + sb.state, "work file", "directory read-only", "no node key", "has settings", "base=http://127.0.0.1:", "no token file"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(got, "sk-ant-oat01-test") || !strings.Contains(got, "token=sk-ant-oat01-") {
		t.Error("the run has the agent's token, or no placeholder like it")
	}
	if strings.Contains(got, "has the profile's sign-in") {
		t.Error("the task's state has the profile's refreshable sign-in")
	}
	if _, err := os.Stat(filepath.Join(work, "written")); err == nil {
		t.Error("the run wrote its read-only directory")
	}
}

// TestSignInToken: an os agent's token is one line of a regular file of
// the node's user, next to its profile; a link, a second line or nothing
// is no token, and a turn without one fails before its prompt.
func TestSignInToken(t *testing.T) {
	tk := isolationManifests["claude"].token
	profile := filepath.Join(t.TempDir(), "agents", "helper", "profile")
	if _, err := readToken(profile, tk); !errors.Is(err, errNoToken) {
		t.Errorf("no token: %v", err)
	}
	for _, bad := range []string{"", " \n", "a\nb"} {
		if err := writeToken(profile, tk, bad); err == nil {
			t.Errorf("kept %q", bad)
		}
	}
	if err := writeToken(profile, tk, "  sk-ant-oat01-x\n"); err != nil {
		t.Fatal(err)
	}
	path := tokenPath(profile, tk)
	if filepath.Dir(path) != filepath.Dir(profile) {
		t.Errorf("token at %s, want it beside the profile", path)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("token file: %v %v", fi.Mode(), err)
	}
	if got, err := readToken(profile, tk); err != nil || got != "sk-ant-oat01-x" {
		t.Errorf("read %q, %v", got, err)
	}
	os.WriteFile(path, []byte("a\nb\n"), 0o600)
	if _, err := readToken(profile, tk); err == nil {
		t.Error("read two lines as a token")
	}
	other := filepath.Join(t.TempDir(), "elsewhere")
	os.WriteFile(other, []byte("sk-ant-oat01-y\n"), 0o600)
	os.Remove(path)
	if err := os.Symlink(other, path); err != nil {
		t.Fatal(err)
	}
	if _, err := readToken(profile, tk); err == nil {
		t.Error("read a token through a link")
	}
}

// TestTokenSignIn: signing an os Claude Code agent in runs claude
// setup-token, not auth login, and keeps the token the owner pastes; until
// then the agent is not signed in.
func TestTokenSignIn(t *testing.T) {
	acceptAnyIsolation(t)
	data := t.TempDir()
	o := &agentOffer{runtime: "claude", name: "helper", dataDir: data, command: "claude", policy: agentPolicy{}, isolation: isolationOS}
	a := o.config()
	policy := a.checkedPolicy(data, nil)
	profile := agentProfileDir(data, a.stateKey())
	if claudeSignedIn("claude", profile, policy, nil) {
		t.Fatal("signed in without a token")
	}
	var ran []string
	prev := runAttached
	runAttached = func(_ context.Context, cmd *exec.Cmd) error {
		ran = cmd.Args[1:]
		return nil
	}
	t.Cleanup(func() { runAttached = prev })
	var out strings.Builder
	w := &wizard{in: bufio.NewReader(strings.NewReader("\nsk-ant-oat01-pasted\n")), out: &out}
	if err := w.signIn(context.Background(), o, nil, policy); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ran, []string{"setup-token"}) {
		t.Errorf("ran claude %q", ran)
	}
	if got, err := readToken(profile, isolationManifests["claude"].token); err != nil || got != "sk-ant-oat01-pasted" {
		t.Errorf("kept %q, %v\n%s", got, err, &out)
	}
	// Or an API key, which needs no command.
	if err := os.Remove(tokenPath(profile, claudeToken)); err != nil {
		t.Fatal(err)
	}
	ran = nil
	w.in = bufio.NewReader(strings.NewReader("sk-ant-api03-pasted\n"))
	if err := w.signIn(context.Background(), o, nil, policy); err != nil {
		t.Fatal(err)
	}
	if got, err := readToken(profile, claudeToken); err != nil || got != "sk-ant-api03-pasted" || ran != nil {
		t.Errorf("kept %q, %v, and ran %q", got, err, ran)
	}
	if strings.Contains(out.String(), "pasted") {
		t.Errorf("the token was shown:\n%s", &out)
	}
}

// bothLayerings runs test as this machine runs Codex, and where that is with
// Codex's own sandbox inside the node's, also with the node's alone, as on a
// Linux system that refuses the inner one.
func bothLayerings(t *testing.T, test func(t *testing.T)) {
	t.Run("as here", test)
	useMachineSandbox(t, "codex")
	if !isolationManifests["codex"].nested() {
		return
	}
	t.Run("one layer", func(t *testing.T) {
		nests := sandboxCanNest
		t.Cleanup(func() { sandboxCanNest = nests })
		sandboxCanNest = func() bool { return false }
		test(t)
	})
}

// TestOneLayerNote: the owner of an os Codex agent is told why it runs in the
// node's sandbox alone where the system refuses it one of its own, and
// nothing is said of an agent for which that changes nothing.
func TestOneLayerNote(t *testing.T) {
	nests := sandboxCanNest
	t.Cleanup(func() { sandboxCanNest = nests })
	for _, c := range []struct {
		what    string
		a       agentConfig
		canNest bool
		want    bool
	}{
		{"codex where it can't", agentConfig{Runtime: "codex", Name: "helper", OwnConfig: true}, false, goruntime.GOOS == "linux"},
		{"codex where it can", agentConfig{Runtime: "codex", Name: "helper", OwnConfig: true}, true, false},
		{"codex at none", agentConfig{Runtime: "codex", Name: "helper", OwnConfig: true, Isolation: isolationNone}, false, false},
		{"claude, which starts none", agentConfig{Runtime: "claude", Name: "helper", OwnConfig: true}, false, false},
	} {
		sandboxCanNest = func() bool { return c.canNest }
		note := agentLayerNote(c.a)
		if (note != "") != c.want {
			t.Errorf("%s: %q", c.what, note)
		}
		if c.want && (!strings.Contains(note, "helper") || !strings.Contains(note, "AppArmor") || !strings.Contains(note, "codex")) {
			t.Errorf("%s: the note names no agent, reason or CLI: %q", c.what, note)
		}
	}
}

// TestCodexKeepsItsSandboxUntilRefused: a run of Codex loses Codex's own
// sandbox only when the system is known to refuse it. A trial that fails
// takes nothing away and is made again; one that answers decides for every
// later run, and the owner reads in the log, once, that a layer is gone.
func TestCodexKeepsItsSandboxUntilRefused(t *testing.T) {
	if goruntime.GOOS != "linux" {
		t.Skip("only on Linux does Codex start a sandbox of its own inside the node's")
	}
	type answer struct {
		can bool
		err error
	}
	failed := answer{err: errors.New("fork: resource temporarily unavailable")}
	for _, c := range []struct {
		what    string
		answers []answer // of each trial, the last again
		want    []bool   // nested, for each run
		trials  int
		notes   int
	}{
		{"refused", []answer{{can: false}, {can: true}}, []bool{false, false, false}, 1, 1},
		{"allowed", []answer{{can: true}, {can: false}}, []bool{true, true, true}, 1, 0},
		{"failed, then allowed", []answer{failed, failed, {can: true}, failed}, []bool{true, true, true, true}, 3, 0},
		{"failed, then refused", []answer{failed, {can: false}, failed}, []bool{true, false, false}, 2, 1},
	} {
		t.Run(c.what, func(t *testing.T) {
			var logged bytes.Buffer
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			nests := sandboxCanNest
			t.Cleanup(func() { sandboxCanNest = nests })
			trials := 0
			sandboxCanNest = onceSure(func() (bool, error) {
				a := c.answers[min(trials, len(c.answers)-1)]
				trials++
				return a.can, a.err
			})
			iso := newAgentIsolation(agentConfig{Runtime: "codex", Name: "helper", OwnConfig: true}, t.TempDir(), nil)
			for i, want := range c.want {
				if got := iso.nested(); got != want {
					t.Errorf("run %d is nested: %v", i+1, got)
				}
				if said := strings.Contains(logged.String(), "sandbox alone"); said == want {
					t.Errorf("run %d is nested %v, and the log says: %q", i+1, want, &logged)
				}
			}
			if trials != c.trials {
				t.Errorf("%d trials, want %d", trials, c.trials)
			}
			if n := strings.Count(logged.String(), "sandbox alone"); n != c.notes {
				t.Errorf("%d notes, want %d: %q", n, c.notes, &logged)
			}
		})
	}
}

// TestCodexRunsInTheSandbox runs the Codex runtime's turn through the node's
// sandbox with a fake CLI: its CODEX_HOME is the task's copy, its answer
// file is in the run's folder, and it can't write its directory or read the
// node's data. Nested (Linux), the read-only permissions it gives Codex's
// own sandbox deny that copy; as the only layer (macOS, Ubuntu 26.04), Codex
// is told to apply no sandbox of its own, which would exit on a nested one.
func TestCodexRunsInTheSandbox(t *testing.T) {
	bothLayerings(t, testCodexRunsInTheSandbox)
}

func testCodexRunsInTheSandbox(t *testing.T) {
	useMachineSandbox(t, "codex")
	data, work := t.TempDir(), t.TempDir()
	ownSandbox(t, data)
	if err := os.WriteFile(filepath.Join(work, "README"), []byte("work file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "node.key"), []byte("node secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := agentConfig{Runtime: "codex", Name: "helper", OwnConfig: true, Dir: work}
	profile := agentProfileDir(data, a.stateKey())
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(profile, "auth.json"), []byte(`{"OPENAI_API_KEY":"the-key"}`), 0o600)
	command, _ := fakeCodex(t, fakeDir(t), fakeOutput{})
	script := `#!/bin/sh
cat > /dev/null
prev=
for a in "$@"; do
  if [ "$prev" = --output-last-message ]; then last=$a; fi
  case "$a" in *agentiscale-read-only=*) perms=$a ;; sandbox_mode=*) mode=$a ;; esac
  prev=$a
done
{
echo "pwd=$(pwd)"
echo "codex_home=$CODEX_HOME"
case "$last" in "$TMPDIR"/*) echo "answer in the run's folder" ;; esac
case "$perms" in *"\"$CODEX_HOME\"=\"deny\""*) echo "copy denied to commands" ;; esac
echo "mode=$mode"
cat README
echo x > written 2>/dev/null && echo "wrote the directory" || echo "directory read-only"
cat ` + shellQuote(filepath.Join(data, "node.key")) + ` 2>/dev/null || echo "no node key"
grep -q agentiscale-run- "$CODEX_HOME/auth.json" && echo "has a placeholder"
grep -rq the-key "$HOME" "$TMPDIR" 2>/dev/null && echo "has the sign-in"
} > "$TMPDIR/out" 2>&1
echo '{"type":"thread.started","thread_id":"` + uuid.NewString() + `"}'
printf done > "$last"
`
	if err := os.WriteFile(command, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rt := &codexRuntime{command: command, home: profile, policy: a.policy()}
	s := &agentService{rt: rt, name: "helper", isolation: newAgentIsolation(a, data, testEgress(t))}
	req := taskRequest{Task: "task-1", Text: "go"}
	sb, err := s.sandboxFor(context.Background(), work, &req, func(error) {})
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
	wants := []string{"pwd=" + realPath(t, work), "codex_home=" + sb.state, "answer in the run's folder", "work file", "directory read-only", "no node key", "has a placeholder"}
	if sb.nested {
		wants = append(wants, "copy denied to commands", "mode=\n")
	} else {
		wants = append(wants, `mode=sandbox_mode="danger-full-access"`)
	}
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(got, "has the sign-in") {
		t.Error("the run holds the agent's sign-in")
	}
	if _, err := os.Stat(filepath.Join(work, "written")); err == nil {
		t.Error("the run wrote its read-only directory")
	}
}

// TestRealCodexInTheSandbox runs the real Codex CLI, given by
// AGENTISCALE_TEST_CODEX, through the node's sandbox, nested where the
// system lets it, against a stand-in for OpenAI that takes only the agent's
// own sign-in, which the run reaches through its relay: with an API key and
// with ChatGPT, over a WebSocket and without. Codex must call the network's
// tools over the run's forward and run a command in the sandbox, its own
// inside the node's or the node's alone, which neither sees the token nor
// writes the directory; and nothing the command can read holds the sign-in.
//
//	AGENTISCALE_TEST_SANDBOX=1 AGENTISCALE_TEST_CODEX=$(command -v codex) go test ./internal/node -run TestRealCodexInTheSandbox -v
func TestRealCodexInTheSandbox(t *testing.T) {
	bothLayerings(t, func(t *testing.T) {
		for _, c := range []struct {
			name               string
			chatgpt, webSocket bool
		}{{"API key", false, false}, {"API key, WebSocket", false, true}, {"ChatGPT", true, false}, {"ChatGPT, WebSocket", true, true}} {
			t.Run(c.name, func(t *testing.T) { testRealCodexInTheSandbox(t, c.chatgpt, c.webSocket) })
		}
	})
}

func testRealCodexInTheSandbox(t *testing.T, chatgpt, webSocket bool) {
	command := os.Getenv("AGENTISCALE_TEST_CODEX")
	if command == "" {
		t.Skip("set AGENTISCALE_TEST_CODEX to a Codex CLI to run")
	}
	useMachineSandbox(t, "codex")
	data, work := codexTempDir(t), codexTempDir(t)
	ownSandbox(t, data)
	a := agentConfig{Runtime: "codex", Name: "helper", OwnConfig: true, Dir: work}
	profile := agentProfileDir(data, a.stateKey())
	// In every token, so that one search finds any of them.
	const secret = "the-agents-own-secret"
	signIn := []byte(`{"OPENAI_API_KEY": "sk-` + secret + `"}`)
	bearer := "sk-" + secret
	if chatgpt {
		bearer = testJWT(map[string]any{"exp": time.Now().Add(24 * time.Hour).Unix(), "jti": secret}) + secret
		signIn = codexAuthJSON(codexIDToken("user-1", "acct-1"), bearer, secret, "acct-1", map[string]any{"auth_mode": "chatgpt"})
	}
	write(t, filepath.Join(profile, "auth.json"), string(signIn))
	rt, err := newCodexRuntime(command, profile, a.checkedPolicy(data, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	codex := rt.(*codexRuntime)

	const token = "task-token-0123456789"
	access, calls := fakeNodeNetwork(t, token)
	// The command counts where it finds the sign-in and, to show it can
	// look, the placeholder's file; the patterns don't match themselves.
	model := &networkModel{probe: "echo token:$" + networkTokenEnv + ":end; touch written 2>&1 || echo directory read-only; " +
		`look() { (env; cat /proc/*/environ /proc/*/cmdline; find "$HOME" "$TMPDIR" -type f -exec cat {} +) 2>/dev/null | grep -ac "$1"; }; ` +
		`echo "sign-in: $(look 'agents-own-secre[t]'), placeholder: $(look 'auth_mod[e]')"`}
	provider := &codexProvider{t: t, model: model, bearer: bearer, webSocket: webSocket}
	if chatgpt {
		provider.account = "acct-1"
	}

	iso := newAgentIsolation(a, data, testEgress(t))
	iso.relayTransport = relayTo(t, provider)
	// The stand-in reads no zstd.
	codex.extra = []string{"-c", "features.enable_request_compression=false"}
	s := &agentService{rt: codex, name: "helper", isolation: iso}
	req := taskRequest{Task: "task-1", Sender: testSender, Text: "Ask the helper", Network: access}
	sb, err := s.sandboxFor(context.Background(), work, &req, func(error) {})
	if err != nil {
		t.Fatal(err)
	}
	defer sb.close()
	req.Sandbox = sb
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := codex.Run(ctx, work, req)
	if err != nil {
		t.Fatal(err)
	}
	if out.Text != "done" {
		t.Fatalf("answer %q", out.Text)
	}
	offered, outputs := model.seen()
	t.Logf("requests %q, tool outputs %q", provider.requests(), outputs)
	if !offered || len(outputs) < 3 {
		t.Fatalf("offered %v, tool outputs %q", offered, outputs)
	}
	if got := provider.usedWebSocket(); got != webSocket {
		t.Errorf("Codex used a WebSocket: %v, want %v", got, webSocket)
	}
	checkNodeCalls(t, calls(), token)
	if !strings.Contains(outputs[1], "token:") || strings.Contains(outputs[1], token) {
		t.Errorf("the command's output %q", outputs[1])
	}
	if !strings.Contains(outputs[1], "sign-in: 0,") {
		t.Errorf("the command found the agent's sign-in: %q", outputs[1])
	}
	// Codex's own sandbox keeps its files from its commands too.
	if !sb.nested && strings.Contains(outputs[1], "placeholder: 0") {
		t.Errorf("the command found no placeholder, so its search shows nothing: %q", outputs[1])
	}
	if _, err := os.Stat(filepath.Join(work, "written")); err == nil {
		t.Error("the run wrote its read-only directory")
	}
	// The caller's answer resumes the session, through a relay of its own,
	// and the agent was signed in again meanwhile.
	sb.close()
	if !chatgpt {
		write(t, filepath.Join(profile, "auth.json"), `{"OPENAI_API_KEY": "sk-new-`+secret+`"}`)
		provider.setBearer("sk-new-" + secret)
	}
	again := taskRequest{Task: "task-1", Sender: testSender, Text: "And now?", Network: access, Session: out.Session}
	if again.Sandbox, err = s.sandboxFor(context.Background(), work, &again, func(error) {}); err != nil {
		t.Fatal(err)
	}
	defer again.Sandbox.close()
	if out, err := codex.Run(ctx, work, again); err != nil || out.Text != "done" {
		t.Errorf("the resumed session: %q, %v", out.Text, err)
	}
	// What the task's runs left, read from outside.
	for _, dir := range []string{again.Sandbox.state, again.Sandbox.tmp} {
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				if b, _ := os.ReadFile(path); strings.Contains(string(b), secret) {
					t.Errorf("%s holds the agent's sign-in", path)
				}
			}
			return nil
		})
	}
}

// startingRuntime is a Codex whose runs call started first.
type startingRuntime struct {
	*codexRuntime
	started func()
}

func (r startingRuntime) Run(ctx context.Context, dir string, req taskRequest) (turnResult, error) {
	r.started()
	return r.codexRuntime.Run(ctx, dir, req)
}

// TestRelayEndsTheTurnInTheSandbox: a turn whose agent is signed in to
// another account meanwhile ends at once, its CLI with it, and fails with
// why; the next one goes with the new account.
func TestRelayEndsTheTurnInTheSandbox(t *testing.T) {
	useMachineSandbox(t, "codex")
	data, work := codexTempDir(t), codexTempDir(t)
	ownSandbox(t, data)
	a := agentConfig{Runtime: "codex", Name: "helper", OwnConfig: true, Dir: work}
	profile := agentProfileDir(data, a.stateKey())
	write(t, filepath.Join(profile, "auth.json"), relayKey("-1"))
	command := filepath.Join(work, "codex")
	if err := os.WriteFile(command, []byte("#!/bin/sh\nsleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	iso := newAgentIsolation(a, data, testEgress(t))
	var began time.Time
	rt := startingRuntime{&codexRuntime{command: command, home: profile, policy: a.policy()}, func() {
		began = time.Now()
		time.AfterFunc(time.Second, func() {
			write(t, filepath.Join(codexSignInDir(profile), "auth.json"), relayKey("-2"))
		})
	}}
	s := &agentService{rt: rt, name: "helper", isolation: iso}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	if _, err := s.runTurn(ctx, work, taskRequest{Task: "task-1", Sender: testSender, Text: "go"}); !errors.Is(err, errAccountChanged) {
		t.Errorf("the turn: %v", err)
	}
	if took := time.Since(began); took < time.Second || took > 20*time.Second {
		t.Errorf("the turn took %s", took)
	}
	if err := os.WriteFile(command, []byte("#!/bin/sh\nexit 7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.runTurn(ctx, work, taskRequest{Task: "task-2", Sender: testSender, Text: "go"}); err == nil || errors.Is(err, errAccountChanged) || !strings.Contains(err.Error(), "7") {
		t.Errorf("the next turn: %v", err)
	}
}

// TestRealClaudeInTheSandbox runs the real Claude Code CLI, given by
// AGENTISCALE_TEST_CLAUDE, through the node's sandbox against a stand-in for
// Anthropic that takes only the agent's own sign-in, which the run reaches
// through its relay: with an API key and with a long-lived token. It must
// call the network's tools over the run's forward, with its state in the
// task's copy, resume its session, and leave no trace of the sign-in there.
// The node's check of its sign-in, with a stand-in for that, must find it
// signed in.
//
//	AGENTISCALE_TEST_SANDBOX=1 AGENTISCALE_TEST_CLAUDE=$(command -v claude) go test ./internal/node -run TestRealClaudeInTheSandbox -v
func TestRealClaudeInTheSandbox(t *testing.T) {
	for name, signIn := range map[string]string{"API key": "sk-ant-api03-the-agents-own-secret", "token": "sk-ant-oat01-the-agents-own-secret"} {
		t.Run(name, func(t *testing.T) { testRealClaudeInTheSandbox(t, signIn) })
	}
}

func testRealClaudeInTheSandbox(t *testing.T, signIn string) {
	command := os.Getenv("AGENTISCALE_TEST_CLAUDE")
	if command == "" {
		t.Skip("set AGENTISCALE_TEST_CLAUDE to a Claude Code CLI to run")
	}
	useMachineSandbox(t, "claude")
	data, work := t.TempDir(), t.TempDir()
	ownSandbox(t, data)
	a := agentConfig{Runtime: "claude", Name: "helper", OwnConfig: true, Dir: work}
	profile := agentProfileDir(data, a.stateKey())
	if claudeSignedIn(command, profile, a.checkedPolicy(data, nil), nil) {
		t.Error("signed in before it was")
	}
	if err := writeToken(profile, claudeToken, signIn); err != nil {
		t.Fatal(err)
	}
	created, err := newClaudeRuntime(command, profile, a.checkedPolicy(data, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	rt := created.(*claudeRuntime)
	const token = "task-token-0123456789"
	access, calls := fakeNodeNetwork(t, token)
	model := &claudeModel{}
	provider := &claudeProvider{t: t, model: model, signIn: signIn}
	iso := newAgentIsolation(a, data, testEgress(t))
	iso.relayTransport = relayTo(t, provider)
	s := &agentService{rt: rt, name: "helper", isolation: iso}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var sb *runSandbox
	session := ""
	for _, text := range []string{"Ask the helper", "And now?"} {
		req := taskRequest{Task: "task-1", Sender: testSender, Text: text, Network: access, Session: session}
		if sb, err = s.sandboxFor(context.Background(), work, &req, func(error) {}); err != nil {
			t.Fatal(err)
		}
		defer sb.close()
		req.Sandbox = sb
		out, err := rt.Run(ctx, work, req)
		if err != nil {
			t.Fatal(err)
		}
		if out.Text != "done" {
			t.Fatalf("%s: answer %q", text, out.Text)
		}
		session = out.Session
		for _, dir := range []string{sb.state, sb.tmp} {
			_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() {
					if b, _ := os.ReadFile(path); strings.Contains(string(b), "the-agents-own-secret") {
						t.Errorf("%s holds the agent's sign-in", path)
					}
				}
				return nil
			})
		}
		sb.close()
	}
	results := model.seen()
	t.Logf("requests %q, tool results %q", provider.requests(), results)
	if len(results) < 2 {
		t.Fatalf("tool results %q", results)
	}
	checkNodeCalls(t, calls(), token)
	if _, err := os.Stat(filepath.Join(sb.state, ".claude.json")); err != nil {
		t.Errorf("Claude Code kept no state in the task's copy: %v", err)
	}
}

// TestChecksRunInTheSandbox: the node's checks of an os agent's CLI, its
// version, help and sign-in, run in its sandbox, with a copy of its profile:
// the fake says it is signed in only where it can't read the node's data
// and gets a stand-in for the agent's token, and what it writes there leaves
// the profile as it was. An agent at none is checked as before.
func TestChecksRunInTheSandbox(t *testing.T) {
	useMachineSandbox(t, "claude")
	data := t.TempDir()
	ownSandbox(t, data)
	if err := os.WriteFile(filepath.Join(data, "node.key"), []byte("node secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	command, _ := writeFakeCLI(t, fakeDir(t), fakeCLI{name: "claude", version: "9.9.9 (Claude Code)"}, fakeOutput{})
	script := `#!/bin/sh
case "$1" in
--version) echo "9.9.9 (Claude Code)" ;;
--help) echo "--restricted" ;;
auth)
  if cat ` + shellQuote(filepath.Join(data, "node.key")) + ` >/dev/null 2>&1; then echo '{"loggedIn":false,"why":"read the node key"}'; exit 1; fi
  test "$CLAUDE_CODE_OAUTH_TOKEN" = sk-ant-oat01-agentiscale-check || { echo '{"loggedIn":false}'; exit 1; }
  echo changed > "$CLAUDE_CONFIG_DIR/.claude.json"
  echo '{"loggedIn":true}' ;;
esac
`
	if err := os.WriteFile(command, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	a := agentConfig{Runtime: "claude", Name: "helper", OwnConfig: true, Dir: t.TempDir(), Command: command}
	profile := agentProfileDir(data, a.stateKey())
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(profile, ".claude.json"), []byte("{}"), 0o600)
	if err := writeToken(profile, isolationManifests["claude"].token, "sk-ant-oat01-test"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.newRuntime(context.Background(), data, nil); err != nil {
		t.Fatalf("checked in the sandbox: %v", err)
	}
	// What the node answers a command that checks the agent (checkPath).
	if c := checkHere(context.Background(), a, data, testEgress(t)); c.Err != "" || !c.SignedIn {
		t.Errorf("the node's check for a command: %+v", c)
	}
	if b, _ := os.ReadFile(filepath.Join(profile, ".claude.json")); string(b) != "{}" {
		t.Errorf("the check changed the profile: %q", b)
	}
	// At none the check runs as the owner would run it, so it reads the
	// node's key, and the fake refuses.
	a.Isolation = isolationNone
	if _, err := a.newRuntime(context.Background(), data, nil); err == nil {
		t.Error("an agent at none was checked in the sandbox")
	}
}

// realPath is path with its links resolved, as a process in it sees it
// (on macOS, a temporary folder is under /private).
func realPath(t *testing.T, path string) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// errNoTestSandbox is what the node's tests say of the machine's sandbox,
// unless a test takes it (useMachineSandbox).
var errNoTestSandbox = errors.New("the node's tests use no sandbox here")

// useMachineSandbox gives the test this machine's sandbox, and skips it
// unless AGENTISCALE_TEST_SANDBOX=1 and the node can hold rt at os here.
func useMachineSandbox(t *testing.T, rt string) {
	t.Helper()
	if os.Getenv("AGENTISCALE_TEST_SANDBOX") != "1" {
		t.Skip("set AGENTISCALE_TEST_SANDBOX=1")
	}
	prev, prevSystem := sandboxAvailable, levelSystem
	sandboxAvailable, levelSystem = sandbox.Available, goruntime.GOOS
	t.Cleanup(func() { sandboxAvailable, levelSystem = prev, prevSystem })
	if err := isolationRefusal(agentConfig{Runtime: rt, OwnConfig: true}); err != nil {
		t.Skip(err)
	}
}

// ownSandbox makes the test the node running from data, which owns the
// sandbox, as run makes the node (claimSandbox). The sandbox's own state
// is the test binary's, which TestMain claims once.
func ownSandbox(t *testing.T, data string) {
	t.Helper()
	sandboxOwner.Lock()
	sandboxOwner.dataDir, sandboxOwner.err = data, nil
	sandboxOwner.Unlock()
	t.Cleanup(func() {
		sandboxOwner.Lock()
		sandboxOwner.dataDir, sandboxOwner.err = "", nil
		sandboxOwner.Unlock()
	})
}

// atNone is policy for an agent at none, whose CLI is checked as it is,
// for tests that make a runtime without an agent.
func atNone(policy agentPolicy) agentPolicy {
	policy.checks = &agentChecks{level: isolationNone}
	return policy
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

// TestChannelsNeedTheSandbox: an agent takes a channel's events only at os
// or vm, on a system where its runtime meets the level rules, and on a
// machine that can hold it there.
func TestChannelsNeedTheSandbox(t *testing.T) {
	system := levelSystem
	t.Cleanup(func() { levelSystem = system })
	a := agentConfig{Runtime: "claude", Name: "helper", OwnConfig: true, NoNetwork: true, UID: "x"}
	levelSystem = "linux"
	if got := triggersOf(a); !slices.Equal(got, []string{triggerGitHub, triggerSlack, triggerWebhook}) {
		t.Errorf("claude at os on linux takes %q", got)
	}
	a.Isolation = isolationNone
	if got := triggersOf(a); got != nil {
		t.Errorf("an agent at none takes %q", got)
	}
	a.Isolation = ""
	levelSystem = "windows"
	if got := triggersOf(a); got != nil {
		t.Errorf("claude on windows, where os is refused, takes %q", got)
	}
	// A node that can't hold the agent publishes no channel for it.
	levelSystem = "linux"
	dir := t.TempDir()
	a.Dir = dir
	command, _ := writeFakeCLI(t, fakeDir(t), fakeCLI{name: "claude", version: "9.9.9 (Claude Code)",
		commands: `--help) echo --restricted --permission-prompts ;;
auth) echo '{"loggedIn": true}' ;;`}, fakeOutput{})
	a.Command = command
	c := config{dataDir: t.TempDir(), agents: []agentConfig{a}}
	agents, err := newAgents(context.Background(), &c, testEgress(t))
	if err != nil {
		t.Fatal(err)
	}
	s := agents[0].svc
	if s.unavailable == nil || s.triggers != nil || s.activity().Triggers != nil {
		t.Errorf("an agent the node can't hold: unavailable %v, triggers %q", s.unavailable, s.triggers)
	}
	if md := s.activity().serviceMetadata(); md[caller.TriggersMetadataKey] != "" {
		t.Errorf("an agent the node can't hold publishes channels: %q", md)
	}
}

// A task that waited for an answer gets its new run's placeholder at each
// turn, over whatever the task's runs left there, and none of that reaches
// the profile (rule I2).
func TestEachTurnGetsItsOwnPlaceholder(t *testing.T) {
	data := t.TempDir()
	a := agentConfig{Runtime: "codex", Name: "helper", OwnConfig: true}
	auth := filepath.Join(agentProfileDir(data, a.stateKey()), "auth.json")
	write(t, auth, `{"OPENAI_API_KEY":"the-key"}`)
	iso := newAgentIsolation(a, data, testEgress(t))
	turn := func() string {
		t.Helper()
		relay, err := openRelay(t.Context(), iso.manifest.relay, iso.profile, "test", iso.relayTransport, func(error) {})
		if err != nil {
			t.Fatal(err)
		}
		defer relay.close()
		d, err := iso.taskState("waiting", relay.placeholder.files)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(d, "auth.json"))
		if err != nil || strings.Contains(string(b), "the-key") || !strings.Contains(string(b), "agentiscale-run-") {
			t.Errorf("the run's auth.json: %s, %v", b, err)
		}
		// What the run leaves goes at the next turn.
		write(t, filepath.Join(d, "auth.json"), `{"OPENAI_API_KEY":"planted"}`)
		return string(b)
	}
	if first, second := turn(), turn(); first == second {
		t.Error("two turns got the same placeholder")
	}
	if b, _ := os.ReadFile(auth); string(b) != `{"OPENAI_API_KEY":"the-key"}` {
		t.Errorf("the run's sign-in reached the profile: %s", b)
	}
	// A run without one keeps none that an earlier one left.
	d, err := iso.taskState("waiting", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(d, "auth.json")); err == nil {
		t.Error("the task kept a sign-in its run has none of")
	}
}

// Stopping the agent ends the tasks that waited for an answer, and their
// states go with them (rule I4).
func TestShutdownRemovesTheStateOfWaitingTasks(t *testing.T) {
	data := t.TempDir()
	a := agentConfig{Runtime: "codex", Name: "helper", OwnConfig: true}
	iso := newAgentIsolation(a, data, testEgress(t))
	d, err := iso.taskState("waiting", nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &agentService{rt: unavailableRuntime{}, name: "helper", isolation: iso, waiting: map[a2a.TaskID]*waitingTask{"waiting": {}}}
	s.shutdown()
	if _, err := os.Stat(d); err == nil {
		t.Error("the state of a task the stop cancelled stayed")
	}
}

// TestAnAgentTheNodeCantHoldRunsNoCLI (rule I1): an agent whose level the
// node can't hold here runs no process of its CLI at all, not even a
// check of its version or sign-in: not as the node starts, not in a check
// a command asks for, not as the wizard signs it in. It starts
// unavailable, with why.
func TestAnAgentTheNodeCantHoldRunsNoCLI(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	if err := os.Mkdir(ran, 0o700); err != nil {
		t.Fatal(err)
	}
	cli := func(name string) string {
		path := filepath.Join(fakeDir(t), name)
		if err := writeExecutable(path, []byte("#!/bin/sh\ntouch "+shellQuote(filepath.Join(ran, name))+"-$$\necho 9.9.9\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cases := []agentConfig{
		// The tests' machine has no sandbox (TestMain).
		{Runtime: "claude", Name: "claude-os", Command: cli("claude")},
		{Runtime: "codex", Name: "codex-os", Command: cli("codex")},
		// Runtimes the node can't hold at os anywhere.
		{Runtime: "agy", Name: "agy-os", Command: cli("agy")},
		{Runtime: "opencode", Name: "opencode-os", Command: cli("opencode")},
		{Runtime: "grok", Name: "grok-os", Command: cli("grok")},
		{Runtime: "acp", Name: "acp-os", Command: cli("acp-agent")},
		// A level the node can't hold at all.
		{Runtime: "claude", Name: "claude-vm", Command: cli("claude-vm"), Isolation: isolationVM},
	}
	data := t.TempDir()
	ownSandbox(t, data)
	for i := range cases {
		cases[i].OwnConfig = true
		cases[i].Dir = t.TempDir()
		cases[i].UID = cases[i].Name
	}
	c := config{dataDir: data, agents: slices.Clone(cases)}
	agents, err := newAgents(t.Context(), &c, testEgress(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range agents {
		a := h.svc.activity()
		if a.State != activityUnavailable || !strings.Contains(a.Unavailable, "can't run at -isolation") {
			t.Errorf("%s: %s %q", a.Name, a.State, a.Unavailable)
		}
		wantLevel := isolationOS
		if a.Name == "claude-vm" {
			wantLevel = isolationVM
		}
		if md := a.serviceMetadata(); md[caller.UnavailableMetadataKey] == "" || md[caller.TriggersMetadataKey] != "" || md[caller.IsolationMetadataKey] != wantLevel {
			t.Errorf("%s: metadata %q", a.Name, md)
		}
		// Not ready for work: never idle (rule I3).
		if st := a.serviceStatus().GetState(); st == api.ServiceState_SERVICE_STATE_IDLE {
			t.Errorf("%s: catalog state %v", a.Name, st)
		}
		text := activityText(map[string]agentActivity{a.Name: a}, true, a.Name, time.Now(), nil)
		if !strings.HasPrefix(text, "unavailable: ") || !strings.Contains(text, "can't run at -isolation") {
			t.Errorf("%s: agent list says %q", a.Name, text)
		}
	}
	for _, a := range cases {
		if check := checkHere(t.Context(), a, data, testEgress(t)); check.Err == "" || check.SignedIn {
			t.Errorf("%s: the node's check %+v", a.Name, check)
		}
	}
	for _, a := range cases {
		if a.Runtime == "acp" {
			continue
		}
		o := &agentOffer{runtime: a.Runtime, command: a.Command, agentDir: a.Dir, name: a.Name, id: a.Name, dataDir: data, isolation: a.Isolation}
		w := &wizard{out: io.Discard, in: bufio.NewReader(strings.NewReader(""))}
		if err := w.prepareAgent(t.Context(), o); err == nil {
			t.Errorf("%s: the wizard prepared it", a.Name)
		}
	}
	if entries, _ := os.ReadDir(ran); len(entries) > 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("CLIs ran: %q", names)
	}
}

// TestChecksOfOneProfileStayApart (rule I1): checks of the same agent's
// profile at two levels at once, such as the node starting it at os while
// a command checks a change to none, each run as their own settings say:
// the os one always in the sandbox, the none one never.
func TestChecksOfOneProfileStayApart(t *testing.T) {
	acceptAnyIsolation(t)
	prev := checkInSandbox
	checkInSandbox = func(_ context.Context, c *agentChecks, cmd *exec.Cmd) (func() ([]byte, error), func(), error) {
		if c.level != isolationOS {
			return nil, nil, fmt.Errorf("a check at %s went to the sandbox", c.level)
		}
		cmd.Env = append(cmd.Env, "TEST_IN_SANDBOX=1")
		return cmd.Output, func() {}, nil
	}
	t.Cleanup(func() { checkInSandbox = prev })
	runs := filepath.Join(t.TempDir(), "runs")
	if err := os.Mkdir(runs, 0o700); err != nil {
		t.Fatal(err)
	}
	cli := func(level string) string {
		path := filepath.Join(fakeDir(t), "codex")
		script := "#!/bin/sh\nwhere=plain\n[ \"$TEST_IN_SANDBOX\" = 1 ] && where=sandbox\ntouch " + shellQuote(runs) + "/" + level + "-$where-$$\necho codex-cli 9.9.9\n"
		if err := writeExecutable(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	data := t.TempDir()
	ownSandbox(t, data)
	dir := t.TempDir()
	at := func(level string) agentConfig {
		return agentConfig{Runtime: "codex", Name: "helper", ID: "helper", UID: "u", Dir: dir, Command: cli(level), OwnConfig: true, Isolation: level}
	}
	os.MkdirAll(agentProfileDir(data, "helper"), 0o700)
	write(t, filepath.Join(agentProfileDir(data, "helper"), "auth.json"), `{"OPENAI_API_KEY":"sk-x"}`)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		for _, level := range []string{isolationOS, isolationNone} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if check := checkHere(context.Background(), at(level), data, testEgress(t)); check.Err != "" {
					t.Errorf("%s: %s", level, check.Err)
				}
			}()
		}
	}
	wg.Wait()
	entries, _ := os.ReadDir(runs)
	count := map[string]int{}
	for _, e := range entries {
		level, where, _ := strings.Cut(e.Name(), "-")
		where, _, _ = strings.Cut(where, "-")
		count[level+" "+where]++
	}
	if count["os plain"] > 0 || count["none sandbox"] > 0 || count["os sandbox"] != 20 || count["none plain"] != 20 {
		t.Errorf("checks ran %v", count)
	}
}

// A task's state goes when the task ends, also where its run took the
// write permission off its folders, as Go's module cache does; and nothing
// a link in it points at changes (rule I4).
func TestTaskStateWithReadOnlyFoldersGoes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files whatever their folder's permissions")
	}
	outside := t.TempDir()
	write(t, filepath.Join(outside, "kept"), "kept")
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(outside, 0o700) })
	iso := newAgentIsolation(agentConfig{Runtime: "codex", Name: "helper", OwnConfig: true}, t.TempDir(), testEgress(t))
	d, err := iso.taskState("t1", nil)
	if err != nil {
		t.Fatal(err)
	}
	mod := filepath.Join(d, "go", "pkg", "mod")
	write(t, filepath.Join(mod, "x.go"), "package x")
	if err := os.Symlink(outside, filepath.Join(mod, "link")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{mod, filepath.Dir(mod), d} {
		if err := os.Chmod(dir, 0o100); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { removeWritten(d) })
	iso.endTask("t1")
	if _, err := os.Lstat(d); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the state stayed: %v", err)
	}
	if fi, err := os.Stat(outside); err != nil || fi.Mode().Perm() != 0o500 {
		t.Errorf("a linked folder changed: %v, %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "kept")); err != nil {
		t.Error(err)
	}
}

// A task's state that can't be removed is said in the log, and tried again
// as the agent's next task ends and as the node starts (rule I4).
func TestTaskStateThatStaysIsReportedAndRetried(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	real, fail := removeRunFiles, true
	removeRunFiles = func(dir string) error {
		if fail {
			return errors.New("injected failure")
		}
		return real(dir)
	}
	t.Cleanup(func() { removeRunFiles = real })
	data := t.TempDir()
	iso := newAgentIsolation(agentConfig{Runtime: "codex", Name: "helper", OwnConfig: true}, data, testEgress(t))
	state := func(task a2a.TaskID) string {
		d, err := iso.taskState(task, nil)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	gone := func(d string) bool {
		_, err := os.Lstat(d)
		return errors.Is(err, fs.ErrNotExist)
	}
	first, second := state("t1"), state("t2")
	iso.endTask("t1")
	if gone(first) || !strings.Contains(logged.String(), first) || !strings.Contains(logged.String(), "injected failure") {
		t.Fatalf("log: %s", &logged)
	}
	fail = false
	iso.endTask("t2")
	if !gone(first) || !gone(second) {
		t.Error("the state stayed after the next task ended")
	}

	last := state("t3")
	fail = true
	logged.Reset()
	clearTaskStates(data)
	if gone(last) || !strings.Contains(logged.String(), filepath.Dir(last)) {
		t.Fatalf("log at start: %s", &logged)
	}
	fail = false
	clearTaskStates(data)
	if !gone(last) {
		t.Error("the state stayed after the node started")
	}
}

// An agent given on the node's command line takes its level there, as
// agent add's -isolation does.
func TestAgentIsolationFlagOfTheCommandLine(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string // the level, or part of the error
	}{
		{nil, isolationNone},
		{[]string{"-agent-owner-config=false"}, isolationOS},
		{[]string{"-agent-owner-config=false", "-agent-isolation", "none"}, isolationNone},
		{[]string{"-agent-isolation=vm"}, isolationVM},
		{[]string{"-agent-isolation", "soft"}, `-agent-isolation "soft": use none, os or vm`},
	} {
		fs := flag.NewFlagSet("run", flag.ContinueOnError)
		agent := agentFlags(fs)
		if err := fs.Parse(append([]string{"-agent", "agy", "-agent-dir", t.TempDir()}, tc.args...)); err != nil {
			t.Fatal(err)
		}
		a, err := agent()
		if err != nil {
			if err.Error() != tc.want {
				t.Errorf("%v: %v", tc.args, err)
			}
			continue
		}
		if a.isolation() != tc.want {
			t.Errorf("%v: level %s, want %s", tc.args, a.isolation(), tc.want)
		}
	}
}
