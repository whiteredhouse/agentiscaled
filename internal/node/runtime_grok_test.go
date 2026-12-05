package node

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fakeGrok writes a grok script that records its arguments, its
// environment, its working directory, the prompt file and the agent file it
// is given, and the ticket file the agent file names, then prints events,
// and stderr to stderr. --version prints FAKE_GROK_VERSION and records its
// environment. A run asked whether the last answer asks a question
// (grokAsksPrompt) records its arguments apart and prints the events in
// record.asks.events (fakeGrokAsks).
func fakeGrok(t *testing.T, dir, events, stderr string) (command, record string) {
	t.Helper()
	record = filepath.Join(dir, "rec")
	command = filepath.Join(dir, "grok")
	fakeGrokAsks(t, record, `{"type":"text","data":"{\"question\":false}"}`)
	script := `#!/bin/sh
if [ "$1" = --version ]; then env > ` + record + `.version.env; echo "${FAKE_GROK_VERSION:-grok 1.0.104 (c886b8920efa) [stable]}"; exit 0; fi
if [ "$1" = --prompt-file ] && grep -q 'not in the form the task asked for' "$2"; then
  printf '%s\0' "$@" > ` + record + `.asks.args
  cat ` + record + `.asks.events
  exit 0
fi
printf '%s\0' "$@" > ` + record + `.args
env > ` + record + `.env
pwd > ` + record + `.pwd
rm -f ` + record + `.agent ` + record + `.ticket ` + record + `.ticketfile ` + record + `.asks.args
while [ $# -gt 0 ]; do
  case "$1" in
    --prompt-file) cat "$2" > ` + record + `.prompt; printf '%s' "$2" > ` + record + `.promptfile; shift ;;
    --agent)
      cat "$2" > ` + record + `.agent
      ticket=$(sed -n 's/.*"-ticket-file","\([^"]*\)".*/\1/p' "$2")
      cat "$ticket" > ` + record + `.ticket
      printf '%s' "$ticket" > ` + record + `.ticketfile
      shift ;;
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

// fakeGrokAsks sets what fakeGrok answers when asked whether the last
// answer asks a question.
func fakeGrokAsks(t *testing.T, record, events string) {
	t.Helper()
	if err := os.WriteFile(record+".asks.events", []byte(events+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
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
	r := &grokRuntime{command: command, bridge: "/bin/agentiscaled"}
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
	if p := readRecord(t, record+".prompt"); p != r.prompt(taskRequest{Sender: testSender, Text: "Review main.go"}) {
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
			if _, err := os.Stat(record + ".asks.args"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("grok was asked about an answer in the schema: %v", err)
			}
		})
	}
}

// The prompt names the JSON object the answer is, as grok takes no schema
// for a run whose events stream.
func TestGrokRuntimePromptNamesTheAnswer(t *testing.T) {
	r := &grokRuntime{}
	for _, req := range []taskRequest{{Sender: testSender, Text: "Merge it"}, {Sender: testSender, Text: "main", Session: "s"}} {
		if p := r.prompt(req); !strings.Contains(p, "Answer with only a JSON object of this schema: "+turnSchema) {
			t.Errorf("prompt %q does not name the answer's JSON object", p)
		}
	}
}

// An answer that is not in turnSchema is a question only when grok, asked
// once more in the task's session, says so; its text stays as grok wrote
// it.
func TestGrokRuntimePlainAnswer(t *testing.T) {
	dir := t.TempDir()
	plain := func(text string) string {
		return `{"type":"text","data":"` + text + `"}
{"type":"end","stopReason":"end_turn","sessionId":"x"}`
	}
	for name, tc := range map[string]struct {
		answer, asks string
		question     bool
	}{
		"question": {"Which branch?", `{"type":"text","data":"{\"question\":true}"}` + "\n" + `{"type":"end","stopReason":"end_turn"}`, true},
		"fenced":   {"Which branch?", `{"type":"text","data":"` + "```json\\n{\\\"question\\\": true}\\n```" + `"}`, true},
		"result":   {"No findings.", `{"type":"text","data":"{\"question\":false}"}`, false},
		// grok could not say: the answer is the result, as before.
		"error":     {"Which branch?", `{"type":"error","message":"rate limited"}`, false},
		"not json":  {"Which branch?", `{"type":"text","data":"Yes, it does."}`, false},
		"no answer": {"Which branch?", `{"type":"text","data":"{\"status\":\"done\"}"}`, false},
		"tool call": {"Which branch?", `{"type":"tool_call","kind":"read","toolName":"read_file","rawInput":{}}` + "\n" + `{"type":"end","stopReason":"max_turn_requests"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			command, record := fakeGrok(t, t.TempDir(), plain(tc.answer), "")
			fakeGrokAsks(t, record, tc.asks)
			var steps []string
			out, err := (&grokRuntime{command: command}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "Merge it",
				Progress: func(s string) { steps = append(steps, s) }})
			if err != nil || out.Question != tc.question || out.Text != tc.answer {
				t.Fatalf("run: %+v, %v; want question %v with %q", out, err, tc.question, tc.answer)
			}
			if len(steps) > 0 {
				t.Errorf("the question about the answer reported steps %q", steps)
			}
			asks := strings.Split(strings.TrimSuffix(readRecord(t, record+".asks.args"), "\x00"), "\x00")
			if got, _ := argAfter(asks, "-r"); got != out.Session {
				t.Errorf("asked in session %q, want the task's %s", got, out.Session)
			}
			if got, _ := argAfter(asks, "--max-turns"); got != "1" {
				t.Errorf("--max-turns %q, want 1", got)
			}
			if slices.Contains(asks, "--agent") || slices.Contains(asks, "-s") {
				t.Errorf("asked with %q", asks)
			}
		})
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
	if p := r.prompt(taskRequest{Text: "Review main.go"}); !strings.HasPrefix(p, "<role>\nYou review Go code.\n</role>\n\n") {
		t.Errorf("new task prompt %q", p)
	}
	if p := r.prompt(taskRequest{Text: "main", Session: "s"}); strings.Contains(p, "<role>") {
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
// refuses the agent file that gives a turn the network: an agent with the
// network is refused when it is added or started, and a network turn when
// grok was updated since, before grok runs.
func TestGrokRuntimeNetworkOnBackgroundService(t *testing.T) {
	dir := t.TempDir()
	all := agentPolicy{DirInstructions: true, DirSkills: true, OwnerConfig: true}
	command, record := fakeGrok(t, t.TempDir(), grokTurnEvents, "")
	wantErr := func(t *testing.T, err error) {
		t.Helper()
		for _, want := range []string{"grok 2.0.9 runs headless turns through Grok's background service", "grok update --channel legacy-stable", "-network=false"} {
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

	// A network turn after an update to grok 2 fails before grok runs, and
	// mints no ticket.
	minted := false
	access := &networkAccess{URL: "http://127.0.0.1:1", ticket: func() (string, func(), error) { minted = true; return "t", func() {}, nil }}
	r := &grokRuntime{command: command, bridge: "/opt/agentiscaled"}
	_, err = r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Network: access})
	wantErr(t, err)
	if _, err := os.Stat(record + ".args"); !errors.Is(err, os.ErrNotExist) || minted {
		t.Errorf("grok ran (%v) or a ticket was minted (%v)", err, minted)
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

// With the network, the run's agent file names the bridge and a one-time
// ticket in a file outside the agent's directory, never the run's bearer,
// and the run may use the server's tools without asking.
func TestGrokRuntimeNetwork(t *testing.T) {
	dir := t.TempDir()
	command, record := fakeGrok(t, t.TempDir(), grokTurnEvents, "")
	network, _ := fakeNodeNetworkServer(t)
	g, err := network.grantFor("caller", "t-grok")
	if err != nil {
		t.Fatal(err)
	}
	defer g.begin(context.Background(), "turn-token", time.Now().Add(time.Minute))()
	access := &networkAccess{URL: network.url, Token: g.bearer, ticket: func() (string, func(), error) { return network.ticket(g) }}
	r := &grokRuntime{command: command, bridge: "/opt/agentiscaled"}
	if _, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Network: access}); err != nil {
		t.Fatal(err)
	}
	args := grokArgs(t, record)
	agentFile, _ := argAfter(args, "--agent")
	allow, _ := argAfter(args, "--allow")
	m := regexp.MustCompile(`^MCPTool\((agentiscale-network-[0-9a-f]{8})__\*\)$`).FindStringSubmatch(allow)
	if m == nil {
		t.Fatalf("--allow %q, want MCPTool(agentiscale-network-<8 hex digits>__*)", allow)
	}
	name := m[1]
	ticketFile := readRecord(t, record+".ticketfile")
	agent := readRecord(t, record+".agent")
	wantAgent := "---\nname: agentiscale\ndescription: The agentiscale network's run of grok\npromptMode: extend\nmcpServers:\n" +
		`  - {"` + name + `":{"args":["network-bridge","-url","` + access.URL + `","-ticket-file","` + ticketFile + `"],"command":"/opt/agentiscaled","type":"stdio"}}` + "\n---\n"
	if agent != wantAgent {
		t.Errorf("agent file\n%s\nwant\n%s", agent, wantAgent)
	}
	for _, f := range []string{agentFile, ticketFile} {
		if strings.HasPrefix(f, dir) {
			t.Errorf("%s is in the agent's directory", f)
		}
	}
	if _, err := os.Stat(filepath.Dir(ticketFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the turn's folder outlived the turn: %v", err)
	}
	ticket := readRecord(t, record+".ticket")
	if len(ticket) != 64 || strings.Contains(agent, ticket) || slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, ticket) }) {
		t.Errorf("ticket %q: in a file of its own, not in the agent file or any argument", ticket)
	}
	if env := readRecord(t, record+".env"); strings.Contains(env, access.Token) {
		t.Error("the run's bearer reached grok's environment")
	}
	// The fake grok never started the bridge: the turn's end revoked the
	// ticket.
	if _, err := redeemTicket(context.Background(), http.DefaultClient, ticketURL(access.URL), ticket); err == nil {
		t.Error("an unspent ticket outlived its turn")
	}

	// Each turn's server has a fresh name.
	if _, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Network: access}); err != nil {
		t.Fatal(err)
	}
	if again, _ := argAfter(grokArgs(t, record), "--allow"); again == allow {
		t.Errorf("the next turn's server is %s again", name)
	}

	// Without the network, the run has no agent file of the node's.
	if _, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if args := grokArgs(t, record); slices.Contains(args, "--agent") || slices.Contains(args, "--allow") {
		t.Errorf("a run without the network got %q", args)
	}
}
