package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// fakeClaude writes a claude script, the one fake of Claude Code that unit
// tests and the conformance suite share. --version, --help and auth answer
// as Claude Code does, --help with the text in record.help when a test
// writes one. A run adds a line to record.runs; records its arguments one
// per line, its environment, its working directory, its stdin prompt and
// the --mcp-config file (content, mode and path) next to itself; prints
// events; and exits with exit.
func fakeClaude(t *testing.T, dir, events string, exit int) (command, record string) {
	t.Helper()
	record = filepath.Join(dir, "rec")
	q := func(suffix string) string { return shellQuote(record + suffix) }
	command = filepath.Join(dir, "claude")
	// The events are printed from a file, so they can hold any text.
	if err := os.WriteFile(record+".out", []byte(events+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
case "$1" in
--version) echo '9.9.9 (Claude Code)'; exit 0;;
--help) cat ` + q(".help") + ` 2>/dev/null; exit 0;;
auth) echo '{"loggedIn":true}'; exit 0;;
esac
echo run >> ` + q(".runs") + `
printf '%s\n' "$@" > ` + q(".args") + `
env > ` + q(".env") + `
pwd > ` + q(".pwd") + `
cat > ` + q(".prompt") + `
while [ $# -gt 0 ]; do
  if [ "$1" = --mcp-config ]; then cat "$2" > ` + q(".mcp") + `; ls -l "$2" > ` + q(".mode") + `; echo "$2" > ` + q(".path") + `; fi
  shift
done
cat ` + q(".out") + `
exit ` + strconv.Itoa(exit) + `
`
	if err := os.WriteFile(command, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return command, record
}

// claudeTurn is the stream-json of a Claude Code turn: init, one tool call,
// and a result event with result.
func claudeTurn(result string, isError bool) string {
	event, _ := json.Marshal(map[string]any{"type": "result", "is_error": isError, "result": result})
	return `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"main.go"}}]}}
` + string(event)
}

func readRecord(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestClaudeRuntimeIsolatedIsRestrictedReadOnly(t *testing.T) {
	dir := t.TempDir()
	command, record := fakeClaude(t, dir, claudeTurn("No findings", false), 0)
	t.Setenv("ANTHROPIC_API_KEY", "owner-key")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "owner-token")
	config := filepath.Join(dir, "agent-claude")
	var steps []string
	out, err := (&claudeRuntime{command: command, config: config}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "Review main.go",
		Progress: func(step string) { steps = append(steps, step) }})
	if err != nil || out.Text != "No findings" {
		t.Fatalf("run: %q, %v", out.Text, err)
	}
	if !slices.Equal(steps, []string{"Reading main.go"}) {
		t.Errorf("steps: %q", steps)
	}
	args := " " + strings.ReplaceAll(readRecord(t, record+".args"), "\n", " ")
	for _, want := range []string{" -p ", " --output-format stream-json --verbose ", " --json-schema " + turnSchema + " ", " --session-id ", " --permission-prompts none ",
		" --restricted ", " --strict-mcp-config ", " --tools Read,Grep,Glob ", " --permission-mode dontAsk ", " --disable-slash-commands "} {
		if !strings.Contains(args, want) {
			t.Errorf("claude arguments %q lack %q", args, want)
		}
	}
	env := readRecord(t, record+".env")
	for _, want := range []string{"CLAUDE_CONFIG_DIR=" + config + "\n", "CLAUDE_CODE_DISABLE_CLAUDE_MDS=1\n", "CLAUDE_CODE_DISABLE_BUNDLED_SKILLS=1\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("environment lacks %q", want)
		}
	}
	for _, avoid := range []string{"owner-key", "owner-token"} {
		if strings.Contains(env, avoid) {
			t.Errorf("the owner's credential %q reached the isolated run", avoid)
		}
	}
	if pwd := strings.TrimSpace(readRecord(t, record+".pwd")); pwd != dir {
		if real, _ := filepath.EvalSymlinks(dir); pwd != real {
			t.Errorf("ran in %s, want %s", pwd, dir)
		}
	}
	p := readRecord(t, record+".prompt")
	for _, want := range []string{"from node " + testSender, "<request>\nReview main.go\n</request>"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt on stdin %q lacks %q", p, want)
		}
	}
}

// With the owner's configuration, Claude Code runs as theirs would, with
// their environment, and the directory's guidance loads by default.
func TestClaudeRuntimeOwnerConfig(t *testing.T) {
	dir := t.TempDir()
	command, record := fakeClaude(t, dir, claudeTurn("done", false), 0)
	t.Setenv("ANTHROPIC_API_KEY", "owner-key")
	rt := &claudeRuntime{command: command, policy: agentPolicy{OwnerConfig: true, DirInstructions: true, DirSkills: true}}
	if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	args := " " + strings.ReplaceAll(readRecord(t, record+".args"), "\n", " ")
	for _, avoid := range []string{" --restricted ", " --tools ", " --disable-slash-commands "} {
		if strings.Contains(args, avoid) {
			t.Errorf("claude arguments %q have %q", args, avoid)
		}
	}
	env := readRecord(t, record+".env")
	if !strings.Contains(env, "ANTHROPIC_API_KEY=owner-key") {
		t.Error("the owner's environment did not reach the run")
	}
	if strings.Contains(env, "CLAUDE_CODE_DISABLE_CLAUDE_MDS") || strings.Contains(env, "CLAUDE_CONFIG_DIR=") {
		t.Errorf("owner run environment changed: %s", env)
	}
}

func TestClaudeRuntimeFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	command, _ := fakeClaude(t, dir, claudeTurn("something broke", true), 1)
	_, err := (&claudeRuntime{command: command, config: filepath.Join(dir, "c")}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"})
	if err == nil || !strings.Contains(err.Error(), "something broke") {
		t.Fatalf("err = %v, want the result's failure", err)
	}
}

// fakeClaudeCLI is fakeClaude in a folder of its own, with help as the
// text of --help.
func fakeClaudeCLI(t *testing.T, help string) (command, record string) {
	t.Helper()
	command, record = fakeClaude(t, t.TempDir(), claudeTurn("ok", false), 0)
	if err := os.WriteFile(record+".help", []byte(help+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return command, record
}

// A Claude Code without --permission-prompts runs without it; the
// isolated configuration needs --restricted.
func TestClaudeRuntimeOlderCLI(t *testing.T) {
	t.Parallel()
	owner := agentPolicy{OwnerConfig: true, DirInstructions: true, DirSkills: true}
	command, record := fakeClaudeCLI(t, "  --restricted  --tools")
	rt, err := newClaudeRuntime(command, t.TempDir(), owner, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Run(context.Background(), t.TempDir(), taskRequest{Sender: testSender, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if args := readRecord(t, record+".args"); strings.Contains(args, "--permission-prompts") || !strings.Contains(args, "-p\n") {
		t.Errorf("arguments for a CLI without --permission-prompts: %q", args)
	}

	command, record = fakeClaudeCLI(t, "  --restricted  --permission-prompts <target>")
	if rt, err = newClaudeRuntime(command, t.TempDir(), owner, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Run(context.Background(), t.TempDir(), taskRequest{Sender: testSender, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if args := readRecord(t, record+".args"); !strings.Contains(args, "--permission-prompts\nnone\n") {
		t.Errorf("arguments for a current CLI: %q", args)
	}

	command, _ = fakeClaudeCLI(t, "  --permission-prompts <target>")
	if _, err := newClaudeRuntime(command, t.TempDir(), agentPolicy{}, nil); err == nil || !strings.Contains(err.Error(), "update") {
		t.Errorf("isolated runtime without --restricted: %v", err)
	}
}

// A turn that asks a question names its session, and the answer resumes it.
func TestClaudeRuntimeAsksAndResumes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	command, record := fakeClaude(t, dir, `{"type":"result","is_error":false,"result":"","structured_output":{"status":"needs_input","text":"Which file?"}}`, 0)
	rt := &claudeRuntime{command: command, policy: agentPolicy{OwnerConfig: true}}
	first, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "Review a file"})
	if err != nil || !first.Question || first.Text != "Which file?" {
		t.Fatalf("first turn: %+v %v", first, err)
	}
	if args := readRecord(t, record+".args"); !strings.Contains(args, "--session-id\n"+first.Session+"\n") || strings.Contains(args, "--resume") {
		t.Fatalf("first turn arguments: %q", args)
	}
	if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "main.go", Session: first.Session}); err != nil {
		t.Fatal(err)
	}
	if args := readRecord(t, record+".args"); !strings.Contains(args, "--resume\n"+first.Session+"\n") || strings.Contains(args, "--session-id") {
		t.Fatalf("answer's arguments: %q", args)
	}
	if p := readRecord(t, record+".prompt"); !strings.Contains(p, "<answer>\nmain.go\n</answer>") || !strings.Contains(p, "node "+testSender) {
		t.Fatalf("answer's prompt: %q", p)
	}
	// A session the node did not make is not passed on.
	if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Session: "--dangerously-skip-permissions"}); err == nil {
		t.Fatal("ran with a session that is not a session ID")
	}
}
