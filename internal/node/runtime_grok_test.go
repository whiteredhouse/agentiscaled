package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// fakeGrok writes a grok script that records its arguments, its
// environment, its working directory and the prompt file it is given, then
// prints events, and stderr to stderr. --version prints FAKE_GROK_VERSION
// and records its environment. Each run adds a line to record.runs. Unit
// tests and the conformance suite share it.
func fakeGrok(t *testing.T, dir, events, stderr string) (command, record string) {
	t.Helper()
	record = filepath.Join(dir, "rec")
	q := func(suffix string) string { return shellQuote(record + suffix) }
	command = filepath.Join(dir, "grok")
	script := `#!/bin/sh
if [ "$1" = --version ]; then env > ` + q(".version") + `.env; echo "${FAKE_GROK_VERSION:-grok 1.0.104 (c886b8920efa) [stable]}"; exit 0; fi
echo run >> ` + q(".runs") + `
printf '%s\0' "$@" > ` + q(".args") + `
env > ` + q(".env") + `
pwd > ` + q(".pwd") + `
while [ $# -gt 0 ]; do
  case "$1" in
    --prompt-file) cat "$2" > ` + q(".prompt") + `; printf '%s' "$2" > ` + q(".promptfile") + `; shift ;;
  esac
  shift
done
cat <<'EOF'
` + events + `
EOF
cat >&2 <<'EOF'
` + stderr + `
EOF
exit ${FAKE_GROK_EXIT:-0}
`
	if err := os.WriteFile(command, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return command, record
}

func grokArgs(t *testing.T, record string) []string {
	return strings.Split(strings.TrimSuffix(readRecord(t, record+".args"), "\x00"), "\x00")
}

// grokTurnEvents are a turn's streaming-json events: thoughts, text before
// a tool call, tool calls, and the answer over two text chunks.
const grokTurnEvents = `{"type":"available_commands","tools":["read_file"],"commands":[]}
{"type":"thought","data":"Let me read it."}
{"type":"text","data":"I will look at main.go."}
{"type":"tool_call","toolCallId":"call_1","title":"Read","kind":"read","status":"in_progress","toolName":"read_file","rawInput":{"target_file":"/work/secret dir/main.go"},"content":[],"locations":[]}
{"type":"tool_call_update","toolCallId":"call_1","status":"completed","content":[],"rawOutput":{"lines":42},"locations":[]}
{"type":"tool_call","toolCallId":"call_2","title":"Run","kind":"execute","status":"in_progress","toolName":"run_terminal_cmd","rawInput":{"command":"TOKEN=abc go test ./..."},"content":[],"locations":[]}
{"type":"usage","messageId":"resp_1","stopReason":"tool_use","usage":{"input_tokens":812,"output_tokens":45}}
{"type":"text","data":"{\"status\":\"done\","}
{"type":"text","data":"\"text\":\" No findings \"}"}
{"type":"usage","messageId":"resp_2","stopReason":"end_turn","usage":{"input_tokens":900,"output_tokens":20}}
{"type":"end","stopReason":"end_turn","sessionId":"ignored","requestId":"r","num_turns":2}`

func TestGrokRuntimeRunsATurn(t *testing.T) {
	dir := t.TempDir()
	command, record := fakeGrok(t, t.TempDir(), grokTurnEvents, "")
	var steps []string
	r := &grokRuntime{command: command, cli: "/bin/agentiscaled"}
	t.Setenv(networkTokenEnv, "leaked")
	out, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "Review main.go",
		Progress: func(step string) { steps = append(steps, step) }})
	if err != nil || out.Text != "No findings" || out.Question {
		t.Fatalf("run: %+v, %v", out, err)
	}
	if uuid.Validate(out.Session) != nil {
		t.Errorf("session %q is not a UUID", out.Session)
	}
	if !slices.Equal(steps, []string{"Reading main.go", "Running go"}) {
		t.Errorf("steps: %q", steps)
	}
	args := grokArgs(t, record)
	promptFile, _ := argAfter(args, "--prompt-file")
	want := []string{"--prompt-file", promptFile, "--verbatim", "--output-format", "streaming-json",
		"--no-auto-update", "--cwd", dir, "-s", out.Session}
	if !slices.Equal(args, want) {
		t.Errorf("args %q, want %q", args, want)
	}
	if strings.HasPrefix(promptFile, dir) {
		t.Errorf("prompt file %s is in the agent's directory", promptFile)
	}
	if _, err := os.Stat(promptFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the prompt file outlived the turn: %v", err)
	}
	if p := readRecord(t, record+".prompt"); p != r.prompt(taskRequest{Sender: testSender, Text: "Review main.go"}, "") {
		t.Errorf("prompt %q", p)
	}
	if pwd := strings.TrimSpace(readRecord(t, record+".pwd")); pwd != dir {
		if real, _ := filepath.EvalSymlinks(dir); pwd != real {
			t.Errorf("ran in %q, want %q", pwd, dir)
		}
	}
	env := readRecord(t, record+".env")
	if strings.Contains(env, "leaked") {
		t.Error("the node's network token reached grok's environment")
	}
	if !strings.Contains(env, "GROK_DISABLE_AUTOUPDATER=1") {
		t.Error("grok's update check is on")
	}
}

func TestGrokRuntimeResumesTheSession(t *testing.T) {
	dir := t.TempDir()
	command, record := fakeGrok(t, t.TempDir(), grokTurnEvents, "")
	session := "01a2458a-0371-79c3-8b9f-638aeabe28a7"
	out, err := (&grokRuntime{command: command}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "main", Session: session})
	if err != nil || out.Session != session {
		t.Fatalf("run: %+v, %v", out, err)
	}
	args := grokArgs(t, record)
	if got, _ := argAfter(args, "-r"); got != session {
		t.Errorf("-r %q, want %s", got, session)
	}
	if slices.Contains(args, "-s") {
		t.Errorf("a resumed session got a new ID: %q", args)
	}
	for _, s := range []string{"--model", "a b", "ses_1"} {
		if _, err := (&grokRuntime{command: command}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Session: s}); err == nil {
			t.Errorf("session %q was passed to grok", s)
		}
	}
}

func TestGrokRuntimeQuestion(t *testing.T) {
	dir := t.TempDir()
	for name, answer := range map[string]string{
		"json":   `{\"status\":\"needs_input\",\"text\":\"Which branch?\"}`,
		"fenced": "```json\\n{\\\"status\\\":\\\"needs_input\\\",\\\"text\\\":\\\"Which branch?\\\"}\\n```",
	} {
		t.Run(name, func(t *testing.T) {
			events := `{"type":"text","data":"` + answer + `"}
{"type":"end","stopReason":"end_turn","sessionId":"x"}`
			command, record := fakeGrok(t, t.TempDir(), events, "")
			out, err := (&grokRuntime{command: command}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "Merge it"})
			if err != nil || !out.Question || out.Text != "Which branch?" {
				t.Fatalf("run: %+v, %v", out, err)
			}
			if runs := readRecord(t, record+".runs"); runs != "run\n" {
				t.Errorf("grok ran %d times", strings.Count(runs, "run"))
			}
		})
	}
}

// The prompt names the JSON object the answer is, as grok takes no schema
// for a run whose events stream.
func TestGrokRuntimePromptNamesTheAnswer(t *testing.T) {
	r := &grokRuntime{}
	for _, req := range []taskRequest{{Sender: testSender, Text: "Merge it"}, {Sender: testSender, Text: "main", Session: "s"}} {
		if p := r.prompt(req, ""); !strings.Contains(p, "Answer with only a JSON object of this schema: "+turnSchema) {
			t.Errorf("prompt %q does not name the answer's JSON object", p)
		}
	}
}

// An answer that is not in turnSchema is the result as it stands, from the
// turn's one run of grok: nothing runs grok again to ask what it was.
func TestGrokRuntimePlainAnswer(t *testing.T) {
	dir := t.TempDir()
	for _, text := range []string{"No findings.", "Which branch?"} {
		events := `{"type":"text","data":"` + text + `"}
{"type":"end","stopReason":"end_turn","sessionId":"x"}`
		command, record := fakeGrok(t, t.TempDir(), events, "")
		out, err := (&grokRuntime{command: command}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "Merge it"})
		if err != nil || out.Question || out.Text != text {
			t.Fatalf("run: %+v, %v; want the result %q", out, err, text)
		}
		if runs := readRecord(t, record+".runs"); runs != "run\n" {
			t.Errorf("%q: grok ran %d times", text, strings.Count(runs, "run"))
		}
	}
}

func TestGrokRuntimeFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		events, stderr, exit, want string
	}{
		"error":   {`{"type":"error","message":"Couldn't start session: not signed in"}`, "", "1", "grok: Couldn't start session: not signed in"},
		"exit":    {``, "\x1b[31mError:\x1b[0m failed to load agent profile", "1", "grok: exit status 1: Error: failed to load agent profile"},
		"stopped": {`{"type":"text","data":"{\"status\":\"done\",\"text\":\"half\"}"}` + "\n" + `{"type":"end","stopReason":"max_tokens"}`, "", "0", "grok stopped the turn: max_tokens"},
		"empty":   {`{"type":"end","stopReason":"end_turn"}`, "", "0", errNoAnswer.Error()},
		"refused": {`{"type":"end","stopReason":"end_turn"}`, "permission required: Edit secret.py was not run, as a headless run cannot ask for approval\npermission required: Bash rm -rf /secret was not run, as a headless run cannot ask for approval\npermission required: Edit x.py was not run, as a headless run cannot ask for approval", "0", "approval nobody can give on this node (Edit, Bash)"},
		"no grok": {``, "", "127", "exit status 127"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("FAKE_GROK_EXIT", tc.exit)
			command, _ := fakeGrok(t, t.TempDir(), tc.events, tc.stderr)
			_, err := (&grokRuntime{command: command}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("error %q shows what a refused tool call was for", err)
			}
		})
	}
}

// A definition's instructions come in front of a new task only.
func TestGrokRuntimeDefinition(t *testing.T) {
	r := &grokRuntime{def: &agentDefinition{Instructions: "You review Go code.", Model: "grok-4.7", WrittenFor: "claude"}}
	if p := r.prompt(taskRequest{Text: "Review main.go"}, ""); !strings.HasPrefix(p, "<role>\nYou review Go code.\n</role>\n\n") {
		t.Errorf("new task prompt %q", p)
	}
	if p := r.prompt(taskRequest{Text: "main", Session: "s"}, ""); strings.Contains(p, "<role>") {
		t.Errorf("answer prompt %q has the role again", p)
	}
	dir := t.TempDir()
	command, record := fakeGrok(t, t.TempDir(), grokTurnEvents, "")
	r.command = command
	if _, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(grokArgs(t, record), "-m") {
		t.Error("another runtime's model reached grok")
	}
}

func TestNewGrokRuntime(t *testing.T) {
	dir := t.TempDir()
	all := agentPolicy{DirInstructions: true, DirSkills: true, OwnerConfig: true}
	command, _ := fakeGrok(t, t.TempDir(), "", "")
	for _, version := range []string{"grok 1.0.104 (c886b8920efa) [stable]", "grok 2.0.9 (a43f92cc35ed) [unified]"} {
		t.Setenv("FAKE_GROK_VERSION", version)
		if _, err := newGrokRuntime(context.Background(), command, dir, all, false, nil); err != nil {
			t.Fatalf("%s: %v", version, err)
		}
	}
	for name, p := range map[string]agentPolicy{
		"own config":      {DirInstructions: true, DirSkills: true},
		"no instructions": {DirSkills: true, OwnerConfig: true},
		"no skills":       {DirInstructions: true, OwnerConfig: true},
	} {
		if _, err := newGrokRuntime(context.Background(), command, dir, p, false, nil); err == nil {
			t.Errorf("%s: grok accepted a policy it cannot enforce", name)
		}
	}
	// Another program of that name, such as the grok of the JPEG 2000
	// codec, is not taken for Grok Build.
	for _, version := range []string{"1.2.3", "grok version unknown"} {
		t.Setenv("FAKE_GROK_VERSION", version)
		if _, err := newGrokRuntime(context.Background(), command, dir, all, false, nil); err == nil {
			t.Errorf("%q was taken for grok's version", version)
		}
	}
}

// Grok Build 2 runs a headless turn through its background service, which
// runs the turn's commands itself, perhaps without the turn's network: an
// agent with the network is refused when it is added or started, and a
// network turn when grok was updated since, before grok runs.
func TestGrokRuntimeNetworkOnBackgroundService(t *testing.T) {
	dir := t.TempDir()
	all := agentPolicy{DirInstructions: true, DirSkills: true, OwnerConfig: true}
	command, record := fakeGrok(t, t.TempDir(), grokTurnEvents, "")
	wantErr := func(t *testing.T, err error) {
		t.Helper()
		for _, want := range []string{"grok 2.0.9 runs headless turns through Grok's background service", "grok update --channel legacy-stable", "grok-acp", "-network=false"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("error %v, want %q", err, want)
			}
		}
	}

	t.Setenv("FAKE_GROK_VERSION", "grok 1.0.104 (c886b8920efa) [stable]")
	if _, err := newGrokRuntime(context.Background(), command, dir, all, true, nil); err != nil {
		t.Fatalf("grok 1 with the network: %v", err)
	}
	t.Setenv("FAKE_GROK_VERSION", "grok 2.0.9 (a43f92cc35ed) [unified]")
	_, err := newGrokRuntime(context.Background(), command, dir, all, true, nil)
	wantErr(t, err)
	a := agentConfig{Runtime: "grok", Command: command, Dir: dir}
	_, err = a.newRuntime(context.Background(), t.TempDir(), nil)
	wantErr(t, err)
	a.NoNetwork = true
	if _, err := a.newRuntime(context.Background(), t.TempDir(), nil); err != nil {
		t.Fatalf("grok 2 without the network: %v", err)
	}

	// A network turn after an update to grok 2 fails before grok runs.
	access := &networkAccess{URL: "http://127.0.0.1:1/mcp", Token: "task-bearer", turnBearer: func() (string, func(), error) { return "turn-bearer", func() {}, nil }}
	r := &grokRuntime{command: command, cli: "/opt/agentiscaled"}
	_, err = r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Network: access})
	wantErr(t, err)
	if _, err := os.Stat(record + ".args"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("grok ran: %v", err)
	}
	// A turn without the network runs on grok 2.
	if out, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil || out.Text != "No findings" {
		t.Fatalf("grok 2 without the network: %+v, %v", out, err)
	}
}

// The agent's own GROK_HOME, as `agent add` found it, reaches its checks
// and its runs in place of the node's.
func TestGrokRuntimeGrokHome(t *testing.T) {
	dir := t.TempDir()
	all := agentPolicy{DirInstructions: true, DirSkills: true, OwnerConfig: true}
	command, record := fakeGrok(t, t.TempDir(), grokTurnEvents, "")
	t.Setenv("GROK_HOME", "/node/grok")

	if got := agentOwnerEnv("grok", all); !slices.Equal(got, []string{"GROK_HOME=/node/grok"}) {
		t.Errorf("agent add keeps %q", got)
	}
	a := agentConfig{Runtime: "grok", Command: command, Dir: dir, Env: []string{"GROK_HOME=/agent/grok"}}
	env := a.ownerVars(nil)
	if env["GROK_HOME"] != "/agent/grok" {
		t.Fatalf("ownerVars %v", env)
	}
	rt, err := a.newRuntime(context.Background(), t.TempDir(), env)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{".version.env", ".env"} {
		got := readRecord(t, record+f)
		if !strings.Contains(got, "GROK_HOME=/agent/grok\n") || strings.Contains(got, "/node/grok") {
			t.Errorf("%s: GROK_HOME is not the agent's:\n%s", f, got)
		}
	}

	// An agent added without GROK_HOME uses grok's default, ~/.grok, not
	// the node's.
	a.Env = nil
	rt, err = a.newRuntime(context.Background(), t.TempDir(), a.ownerVars(nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if got := readRecord(t, record+".env"); strings.Contains(got, "GROK_HOME=") {
		t.Errorf("GROK_HOME reached a run of an agent added without it:\n%s", got)
	}
}

func TestGrokProgress(t *testing.T) {
	for _, tc := range []struct{ kind, tool, input, want string }{
		{"read", "read_file", `{"target_file":"/home/u/secret dir/main.go"}`, "Reading main.go"},
		{"read", "read_file", `{"path":"/x/a.go"}`, "Reading a.go"},
		{"edit", "search_replace", `{"file_path":"/x/notes.md","old_string":"secret"}`, "Editing notes.md"},
		{"edit", "apply_patch", `{"patch":"secret"}`, "Editing files"},
		{"execute", "run_terminal_cmd", `{"command":"sh -c 'curl http://secret'"}`, "Running curl"},
		{"execute", "run_terminal_cmd", `{}`, "Running a command"},
		{"search", "grep", `{"pattern":"secret"}`, "Searching"},
		{"fetch", "web_fetch", `{"url":"https://secret"}`, "Fetching a page"},
		{"think", "todo_write", `{}`, ""},
		{"other", "agentiscale-network-1a2b3c4d__send_task", `{"message":"s"}`, "Using agentiscale-network-1a2b3c4d__send_task"},
		{"other", "odd tool!", `{}`, "Using a tool"},
		{"", "", `not json`, "Using a tool"},
	} {
		if got := grokProgress(tc.kind, tc.tool, []byte(tc.input)); got != tc.want {
			t.Errorf("grokProgress(%s, %s, %s) = %q, want %q", tc.kind, tc.tool, tc.input, got, tc.want)
		}
	}
}

// With the network, the run may run this agentiscaled's network and task
// commands without asking, and only those by this rule; its environment
// has the turn's network for them, and the prompt names them. Without it,
// none of that, also when the node itself runs in a turn's environment.
func TestGrokRuntimeNetwork(t *testing.T) {
	t.Setenv(caller.NetworkURLEnv, "http://127.0.0.1:2/mcp")
	t.Setenv(caller.NetworkTokenEnv, "outer-bearer")
	dir := t.TempDir()
	command, record := fakeGrok(t, t.TempDir(), grokTurnEvents, "")
	revoked := false
	access := &networkAccess{URL: "http://127.0.0.1:1/mcp", Token: "task-bearer", turnBearer: func() (string, func(), error) {
		return "turn-bearer", func() { revoked = true }, nil
	}}
	r := &grokRuntime{command: command, cli: "/opt/agentiscale/bin/agentiscaled"}
	if _, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Network: access}); err != nil {
		t.Fatal(err)
	}
	if !revoked {
		t.Error("the turn's bearer outlived the turn")
	}
	args := grokArgs(t, record)
	if allow := argsAfter(args, "--allow"); !slices.Equal(allow, []string{"Bash(/opt/agentiscale/bin/agentiscaled network agent list:*)", "Bash(/opt/agentiscale/bin/agentiscaled network agent card:*)", "Bash(/opt/agentiscale/bin/agentiscaled task:*)"}) {
		t.Errorf("--allow %q", allow)
	}
	if slices.Contains(args, "--agent") {
		t.Errorf("a network run got an agent file: %q", args)
	}
	env := readRecord(t, record+".env")
	for _, want := range []string{caller.NetworkURLEnv + "=http://127.0.0.1:1/mcp\n", caller.NetworkTokenEnv + "=turn-bearer\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("the run's environment lacks %q", want)
		}
	}
	if strings.Contains(env, "task-bearer") {
		t.Error("the task's bearer reached grok: a later turn would open the network to it")
	}
	if strings.Contains(env, "outer-bearer") || strings.Contains(env, "127.0.0.1:2") {
		t.Error("the node's own turn reached grok")
	}
	prompt := readRecord(t, record+".prompt")
	for _, want := range []string{"<network>", "/opt/agentiscale/bin/agentiscaled network agent list -json", "/opt/agentiscale/bin/agentiscaled task send -timeout 2m AGENT", "no pipes"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the prompt lacks %q:\n%s", want, prompt)
		}
	}

	// Without the network, none of it.
	if _, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if args := grokArgs(t, record); slices.Contains(args, "--allow") {
		t.Errorf("a run without the network got %q", args)
	}
	if env := readRecord(t, record+".env"); strings.Contains(env, caller.NetworkURLEnv) || strings.Contains(env, caller.NetworkTokenEnv) {
		t.Errorf("a run without the network got a network:\n%s", env)
	}
	if prompt := readRecord(t, record+".prompt"); strings.Contains(prompt, "<network>") {
		t.Error("a run without the network was told of the network")
	}
}

// grok's allow rule matches only a program written without quotes, so a
// network turn of an agentiscaled whose path has a space runs it through a
// link in the turn's own folder.
func TestGrokRuntimeNetworkCLIPath(t *testing.T) {
	dir := t.TempDir()
	command, record := fakeGrok(t, t.TempDir(), grokTurnEvents, "")
	cli := filepath.Join(t.TempDir(), "Application Support", "agentiscaled")
	r := &grokRuntime{command: command, cli: cli}
	access := &networkAccess{URL: "http://127.0.0.1:1/mcp", Token: "task-bearer", turnBearer: func() (string, func(), error) { return "turn-bearer", func() {}, nil }}
	if _, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Network: access}); err != nil {
		t.Fatal(err)
	}
	allow, _ := argAfter(grokArgs(t, record), "--allow")
	link := strings.TrimSuffix(strings.TrimPrefix(allow, "Bash("), " network agent list:*)")
	if link == cli || !grokPlainPath.MatchString(link) || filepath.Base(link) != "agentiscaled" {
		t.Fatalf("--allow %q for agentiscaled at %q", allow, cli)
	}
	if prompt := readRecord(t, record+".prompt"); !strings.Contains(prompt, link+" task send") {
		t.Errorf("the prompt does not name %s:\n%s", link, prompt)
	}
	// The link went with the turn's folder.
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the link outlived the turn: %v", err)
	}
}

// argsAfter is every value of flag in args.
func argsAfter(args []string, flag string) []string {
	var values []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			values = append(values, args[i+1])
		}
	}
	return values
}
