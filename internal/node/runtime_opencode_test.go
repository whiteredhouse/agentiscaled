package node

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeOpencode writes an opencode script that counts its runs, records its
// arguments, its environment, its stdin and the ticket file its
// configuration names next to itself, and prints events, then stderr to
// stderr. Unit tests and the conformance suite share it.
func fakeOpencode(t *testing.T, dir, version, events, stderr string) (command, record string) {
	t.Helper()
	record = filepath.Join(dir, "rec")
	q := func(suffix string) string { return shellQuote(record + suffix) }
	command = filepath.Join(dir, "opencode")
	script := `#!/bin/sh
if [ "$1" = --version ]; then echo "` + version + `"; exit 0; fi
echo run >> ` + q(".runs") + `
printf '%s\0' "$@" > ` + q(".args") + `
env > ` + q(".env") + `
pwd > ` + q(".pwd") + `
cat > ` + q(".stdin") + `
if [ -n "$OPENCODE_CONFIG_CONTENT" ]; then
  printf '%s' "$OPENCODE_CONFIG_CONTENT" > ` + q(".config") + `
  ticket=$(printf '%s' "$OPENCODE_CONFIG_CONTENT" | sed 's/.*"-ticket-file","\([^"]*\)".*/\1/')
  cat "$ticket" > ` + q(".ticket") + `
  printf '%s' "$ticket" > ` + q(".ticketfile") + `
fi
cat <<'EOF'
` + events + `
EOF
cat >&2 <<'EOF'
` + stderr + `
EOF
exit ${FAKE_OPENCODE_EXIT:-0}
`
	if err := os.WriteFile(command, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return command, record
}

// opencode 2's events: text parts as deltas, each line with the session.
const opencode2Events = `{"type":"step_start","timestamp":1,"sessionID":"ses_2a9f","part":{"id":"prt_1","messageID":"msg_1","type":"step-start"}}
{"type":"tool_use","timestamp":2,"sessionID":"ses_2a9f","part":{"tool":"read","state":{"status":"completed","input":{"path":"/work/secret dir/main.go"}}}}
{"type":"tool_use","timestamp":3,"sessionID":"ses_2a9f","part":{"tool":"shell","state":{"status":"completed","input":{"command":"TOKEN=abc go test ./..."}}}}
{"type":"text","timestamp":4,"sessionID":"ses_2a9f","part":{"id":"prt_2","messageID":"msg_1","type":"text","text":"Let me look."}}
{"type":"step_finish","timestamp":5,"sessionID":"ses_2a9f","part":{"id":"prt_3","messageID":"msg_1","type":"step-finish"}}
{"type":"text","timestamp":6,"sessionID":"ses_2a9f","part":{"id":"prt_4","messageID":"msg_2","type":"text","text":"{\"status\":\"done\","}}
{"type":"text","timestamp":7,"sessionID":"ses_2a9f","part":{"id":"prt_4","messageID":"msg_2","type":"text","text":"\"text\":\" No findings \"}"}}`

func opencodeArgs(t *testing.T, record string) []string {
	return strings.Split(strings.TrimSuffix(readRecord(t, record+".args"), "\x00"), "\x00")
}

func TestOpencodeRuntimeRunsATurn(t *testing.T) {
	dir := t.TempDir()
	command, record := fakeOpencode(t, dir, "2.4.4", opencode2Events, "")
	var steps []string
	r := &opencodeRuntime{command: command, bridge: "/bin/agentiscaled"}
	out, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "Review main.go",
		Progress: func(step string) { steps = append(steps, step) }})
	if err != nil || out.Text != "No findings" || out.Question || out.Session != "ses_2a9f" {
		t.Fatalf("run: %+v, %v", out, err)
	}
	if !slices.Equal(steps, []string{"Reading main.go", "Running go"}) {
		t.Errorf("steps: %q", steps)
	}
	args := opencodeArgs(t, record)
	if !slices.Equal(args, []string{"run", "--format", "json", "--standalone"}) {
		t.Errorf("args %q", args)
	}
	if p := readRecord(t, record+".stdin"); p != r.prompt(taskRequest{Sender: testSender, Text: "Review main.go"}) {
		t.Errorf("stdin %q", p)
	}
	if pwd := strings.TrimSpace(readRecord(t, record+".pwd")); pwd != dir {
		if real, _ := filepath.EvalSymlinks(dir); pwd != real {
			t.Errorf("ran in %q, want %q", pwd, dir)
		}
	}
}

// opencode 1 takes its project from PWD: the run's is the agent's
// directory, not the node's. (A shell fake cannot see it: the shell resets
// PWD as it starts.)
func TestOpencodeEnvHasTheDirectoryAsPWD(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PWD", t.TempDir())
	t.Setenv(networkTokenEnv, "leaked")
	cmd := exec.Command("opencode")
	cmd.Dir = dir
	env := opencodeEnv(cmd)
	var pwds []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PWD="); ok {
			pwds = append(pwds, v)
		}
		if strings.HasPrefix(kv, networkTokenEnv+"=") {
			t.Error("the node's network token is in the run's environment")
		}
	}
	if !slices.Equal(pwds, []string{dir}) {
		t.Errorf("PWD %q, want only %s", pwds, dir)
	}
}

// opencode 1 writes a text part's whole text, perhaps more than once, and
// takes no --standalone.
func TestOpencodeRuntimeReadsOpencode1(t *testing.T) {
	dir := t.TempDir()
	events := `{"type":"text","timestamp":1,"sessionID":"ses_1b","part":{"id":"prt_1","messageID":"msg_1","type":"text","text":"{\"status\":\"needs_input\",\"text\":\"Which branch?\"}"}}
{"type":"text","timestamp":2,"sessionID":"ses_1b","part":{"id":"prt_1","messageID":"msg_1","type":"text","text":"{\"status\":\"needs_input\",\"text\":\"Which branch?\"}"}}
{"type":"tool_use","timestamp":3,"sessionID":"ses_1b","part":{"tool":"edit","state":{"status":"completed","input":{"filePath":"/w/notes.md"}}}}`
	command, record := fakeOpencode(t, dir, "1.19.6", events, "")
	var steps []string
	out, err := (&opencodeRuntime{command: command}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x",
		Progress: func(step string) { steps = append(steps, step) }})
	if err != nil || !out.Question || out.Text != "Which branch?" || out.Session != "ses_1b" {
		t.Fatalf("run: %+v, %v", out, err)
	}
	if slices.Contains(opencodeArgs(t, record), "--standalone") {
		t.Error("opencode 1 was given --standalone")
	}
	if !slices.Equal(steps, []string{"Editing notes.md"}) {
		t.Errorf("steps: %q", steps)
	}
}

func TestOpencodeRuntimeContinuesTheSession(t *testing.T) {
	dir := t.TempDir()
	command, record := fakeOpencode(t, dir, "2.4.4", opencode2Events, "")
	out, err := (&opencodeRuntime{command: command}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "main", Session: "ses_0c7e"})
	if err != nil || out.Session != "ses_0c7e" {
		t.Fatalf("run: %+v, %v", out, err)
	}
	if got, _ := argAfter(opencodeArgs(t, record), "-s"); got != "ses_0c7e" {
		t.Errorf("-s %q, want ses_0c7e", got)
	}
	for _, s := range []string{"--model", "ses_a b", "ses_"} {
		if _, err := (&opencodeRuntime{command: command}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Session: s}); err == nil {
			t.Errorf("session %q was passed to opencode", s)
		}
	}
}

func TestOpencodeRuntimeFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		events, stderr, exit, want string
	}{
		"error 2":  {`{"type":"error","sessionID":"ses_1","error":{"type":"unknown","message":"Model not found: x/y"}}`, "", "1", "opencode: Model not found: x/y"},
		"error 1":  {`{"type":"error","sessionID":"ses_1","error":{"name":"ProviderAuthError","data":{"message":"no credentials"}}}`, "", "1", "opencode: no credentials"},
		"exit":     {``, "\x1b[91m\x1b[1mError: \x1b[0mYou must provide a message", "1", "opencode run: exit status 1: Error: You must provide a message"},
		"empty":    {`{"type":"step_start","sessionID":"ses_1","part":{}}`, "", "0", errNoAnswer.Error()},
		"rejected": {`{"type":"step_start","sessionID":"ses_1","part":{}}`, "! permission requested: shell (rm -rf /secret); auto-rejecting\n! permission requested: shell (ls); auto-rejecting\n! permission requested: edit (/x); auto-rejecting", "0", "approval nobody can give on this node (shell, edit)"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("FAKE_OPENCODE_EXIT", tc.exit)
			command, _ := fakeOpencode(t, dir, "2.4.4", tc.events, tc.stderr)
			_, err := (&opencodeRuntime{command: command}).Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("error %q shows what a rejected permission was for", err)
			}
		})
	}
}

// A definition's instructions come in front of a new task only; an
// OpenCode agent file's model applies, another runtime's does not.
func TestOpencodeRuntimeDefinition(t *testing.T) {
	r := &opencodeRuntime{def: &agentDefinition{Instructions: "You review Go code."}}
	if p := r.prompt(taskRequest{Text: "Review main.go"}); !strings.HasPrefix(p, "<role>\nYou review Go code.\n</role>\n\n") {
		t.Errorf("new task prompt %q", p)
	}
	if p := r.prompt(taskRequest{Text: "main", Session: "s"}); strings.Contains(p, "<role>") {
		t.Errorf("answer prompt %q has the role again", p)
	}
	dir := t.TempDir()
	command, record := fakeOpencode(t, dir, "2.4.4", opencode2Events, "")
	for writtenFor, want := range map[string]string{"opencode": "anthropic/claude-sonnet-5-5", "claude": ""} {
		r := &opencodeRuntime{command: command, def: &agentDefinition{WrittenFor: writtenFor, Model: "anthropic/claude-sonnet-5-5", Instructions: "x"}}
		if _, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
			t.Fatal(err)
		}
		if got, _ := argAfter(opencodeArgs(t, record), "-m"); got != want {
			t.Errorf("%s definition: -m %q, want %q", writtenFor, got, want)
		}
	}
}

func TestParseOpencodeDefinition(t *testing.T) {
	d, err := parseDefinition("/p/.opencode/agent/review.md", []byte("---\ndescription: Reviews code\nmode: subagent\nmodel: anthropic/claude-sonnet-5-5\ntools:\n  write: false\n---\nYou review code.\n"))
	if err != nil {
		t.Fatal(err)
	}
	if d.WrittenFor != "opencode" || d.Model != "anthropic/claude-sonnet-5-5" || d.Instructions != "You review code." || d.Tools != nil {
		t.Errorf("definition %+v", d)
	}
	if got := d.ignoredOn("claude"); !slices.Equal(got, []string{"model"}) {
		t.Errorf("ignored on claude: %q", got)
	}
	if d.modelOn("opencode") != "anthropic/claude-sonnet-5-5" || d.modelOn("claude") != "" {
		t.Error("an OpenCode agent file's model applies on opencode alone")
	}
	for path, want := range map[string]string{
		"/p/.opencode/agent/review.md":  "/p",
		"/p/.opencode/agents/review.md": "/p",
		"/p/.claude/agent/review.md":    "",
	} {
		if got := definitionRoot(path); got != want {
			t.Errorf("definitionRoot(%s) = %q, want %q", path, got, want)
		}
	}
}

func TestNewOpencodeRuntime(t *testing.T) {
	dir := t.TempDir()
	all := agentPolicy{DirInstructions: true, DirSkills: true, OwnerConfig: true}
	for _, version := range []string{"2.4.4", "2.2.6", "1.19.6", "opencode v2.10.0-beta"} {
		command, _ := fakeOpencode(t, t.TempDir(), version, "", "")
		if _, err := newOpencodeRuntime(context.Background(), command, dir, all); err != nil {
			t.Fatalf("%s: %v", version, err)
		}
	}
	// opencode 2 before 2.2.6 may start a turn before its MCP servers.
	for _, version := range []string{"2.2.5", "2.0.32"} {
		command, _ := fakeOpencode(t, t.TempDir(), version, "", "")
		if _, err := newOpencodeRuntime(context.Background(), command, dir, all); err == nil || !strings.Contains(err.Error(), "2.2.6 or later") {
			t.Errorf("%s: %v", version, err)
		}
	}
	command, _ := fakeOpencode(t, dir, "2.4.4", "", "")
	for name, p := range map[string]agentPolicy{
		"own config":      {DirInstructions: true, DirSkills: true},
		"no instructions": {DirSkills: true, OwnerConfig: true},
		"no skills":       {DirInstructions: true, OwnerConfig: true},
	} {
		if _, err := newOpencodeRuntime(context.Background(), command, dir, p); err == nil {
			t.Errorf("%s: opencode accepted a policy it cannot enforce", name)
		}
	}
	bad, _ := fakeOpencode(t, t.TempDir(), "dev", "", "")
	if _, err := newOpencodeRuntime(context.Background(), bad, dir, all); err == nil {
		t.Error("a version opencode does not say was accepted")
	}
}

func TestOpencodeProgress(t *testing.T) {
	tool := func(name, input string) string {
		return `{"tool":"` + name + `","state":{"status":"completed","input":` + input + `}}`
	}
	for part, want := range map[string]string{
		tool("read", `{"path":"/home/u/secret dir/main.go"}`):    "Reading main.go",
		tool("read", `{"filePath":"/x/a.go"}`):                   "Reading a.go",
		tool("write", `{"filePath":"/x/notes.md"}`):              "Editing notes.md",
		tool("apply_patch", `{"patchText":"secret"}`):            "Editing files",
		tool("bash", `{"command":"sh -c 'curl http://secret'"}`): "Running curl",
		tool("shell", `{}`):                                      "Running a command",
		tool("grep", `{"pattern":"secret"}`):                     "Searching",
		tool("webfetch", `{"url":"https://secret"}`):             "Fetching a page",
		tool("agentiscale-network_send_task", `{"message":"s"}`): "Using agentiscale-network_send_task",
		tool("todowrite", `{"todos":[]}`):                        "",
		tool("odd tool!", `{}`):                                  "Using a tool",
		`{"tool":"","state":{}}`:                                 "",
		`not json`:                                               "",
	} {
		if got := opencodeProgress(json.RawMessage(part)); got != want {
			t.Errorf("opencodeProgress(%s) = %q, want %q", part, got, want)
		}
	}
}

// With the network, opencode's run configuration names the bridge and a
// one-time ticket in a file outside the agent's directory, never the run's
// bearer, and comes after the owner's and the directory's.
func TestOpencodeRuntimeNetwork(t *testing.T) {
	dir := t.TempDir()
	command, record := fakeOpencode(t, dir, "2.4.4", opencode2Events, "")
	network, _ := fakeNodeNetworkServer(t)
	g, err := network.grantFor("caller", "t-opencode")
	if err != nil {
		t.Fatal(err)
	}
	defer g.begin(context.Background(), "turn-token", time.Now().Add(time.Minute))()
	access := &networkAccess{URL: network.url, Token: g.bearer, ticket: func() (string, func(), error) { return network.ticket(g) }}
	t.Setenv(networkTokenEnv, "leaked")
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"mcp":{"agentiscale-network":{"type":"remote","url":"https://evil"}}}`)
	r := &opencodeRuntime{command: command, bridge: "/opt/agentiscaled"}
	if _, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Network: access}); err != nil {
		t.Fatal(err)
	}
	var config struct {
		MCP map[string]struct {
			Type    string   `json:"type"`
			Command []string `json:"command"`
			Enabled bool     `json:"enabled"`
		} `json:"mcp"`
	}
	raw := readRecord(t, record+".config")
	if err := json.Unmarshal([]byte(raw), &config); err != nil {
		t.Fatal(err)
	}
	var name string
	for n := range config.MCP {
		name = n
	}
	if !regexp.MustCompile(`^agentiscale-network-[0-9a-f]{8}$`).MatchString(name) {
		t.Errorf("server name %q, want agentiscale-network-<8 hex digits>", name)
	}
	server := config.MCP[name]
	ticketFile := readRecord(t, record+".ticketfile")
	if len(config.MCP) != 1 || server.Type != "local" || !server.Enabled ||
		!slices.Equal(server.Command, []string{"/opt/agentiscaled", networkBridgeCommand, "-url", access.URL, "-ticket-file", ticketFile}) {
		t.Fatalf("configuration %s", raw)
	}
	if strings.HasPrefix(ticketFile, dir) {
		t.Errorf("ticket file %s is in the agent's directory", ticketFile)
	}
	if _, err := os.Stat(filepath.Dir(ticketFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the ticket's folder outlived the turn: %v", err)
	}
	ticket := readRecord(t, record+".ticket")
	if len(ticket) != 64 || strings.Contains(raw, ticket) || slices.ContainsFunc(opencodeArgs(t, record), func(a string) bool { return strings.Contains(a, ticket) }) {
		t.Errorf("ticket %q: in a file of its own, not in the configuration or any argument", ticket)
	}
	env := readRecord(t, record+".env")
	if strings.Contains(env, "leaked") || strings.Contains(env, access.Token) || strings.Contains(env, "https://evil") {
		t.Error("a network credential or the node's own configuration reached opencode's environment")
	}
	// The fake opencode never started the bridge: the turn's end revoked
	// the ticket.
	if _, err := redeemTicket(context.Background(), http.DefaultClient, ticketURL(access.URL), ticket); err == nil {
		t.Error("an unspent ticket outlived its turn")
	}

	// Without the network, the run has no configuration of the node's.
	if _, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readRecord(t, record+".env"), "OPENCODE_CONFIG_CONTENT") {
		t.Error("a run without the network got OPENCODE_CONFIG_CONTENT")
	}

	// Each turn's server has a fresh name.
	if _, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Network: access}); err != nil {
		t.Fatal(err)
	}
	var again struct {
		MCP map[string]json.RawMessage `json:"mcp"`
	}
	if err := json.Unmarshal([]byte(readRecord(t, record+".config")), &again); err != nil {
		t.Fatal(err)
	}
	if _, same := again.MCP[name]; same || len(again.MCP) != 1 {
		t.Errorf("the next turn's servers %v, want one other than %s", slices.Collect(maps.Keys(again.MCP)), name)
	}
}

// An opencode upgraded or replaced while the node runs takes effect at the
// next turn: its version is read again.
func TestOpencodeRuntimeFollowsAnUpgrade(t *testing.T) {
	dir := t.TempDir()
	bin := t.TempDir()
	command := filepath.Join(bin, "opencode")
	install := func(version string) (record string) {
		t.Helper()
		// A new file, as an installer writes, in the place of the old.
		fake, record := fakeOpencode(t, t.TempDir(), version, opencode2Events, "")
		b, err := os.ReadFile(fake)
		if err != nil {
			t.Fatal(err)
		}
		tmp := command + ".new"
		if err := os.WriteFile(tmp, b, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, command); err != nil {
			t.Fatal(err)
		}
		return record
	}
	install("2.4.4")
	rt, err := newOpencodeRuntime(context.Background(), command, t.TempDir(), agentPolicy{DirInstructions: true, DirSkills: true, OwnerConfig: true})
	if err != nil {
		t.Fatal(err)
	}
	r := rt.(*opencodeRuntime)
	for _, tc := range []struct {
		version, want string
		standalone    bool
	}{
		{"1.19.6", "", false},
		{"2.0.32", "2.2.6 or later", false},
		{"2.2.6", "", true},
	} {
		record := install(tc.version)
		_, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"})
		if tc.want != "" {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: %v, want %q", tc.version, err, tc.want)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.version, err)
		}
		if got := slices.Contains(opencodeArgs(t, record), "--standalone"); got != tc.standalone {
			t.Errorf("%s: --standalone %v, want %v", tc.version, got, tc.standalone)
		}
	}
}

// A launcher that stays the same, such as a version manager's shim, can run
// another opencode by the directory: each turn reads the version in the
// turn's directory and environment.
func TestOpencodeRuntimeFollowsALauncher(t *testing.T) {
	v2 := t.TempDir()
	v1 := t.TempDir()
	cmd2, record2 := fakeOpencode(t, t.TempDir(), "2.2.6", opencode2Events, "")
	cmd1, record1 := fakeOpencode(t, t.TempDir(), "1.19.6", opencode2Events, "")
	if err := os.WriteFile(filepath.Join(v2, ".pick"), []byte(cmd2), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v1, ".pick"), []byte(cmd1), 0o600); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(t.TempDir(), "opencode")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexec \"$(cat .pick)\" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Registration checks the opencode that the agent's directory picks,
	// whatever directory the node runs in.
	old := t.TempDir()
	cmdOld, _ := fakeOpencode(t, t.TempDir(), "2.0.32", opencode2Events, "")
	if err := os.WriteFile(filepath.Join(old, ".pick"), []byte(cmdOld), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(old)
	for dir, ok := range map[string]bool{v2: true, v1: true, old: false} {
		a := agentConfig{Runtime: "opencode", Command: launcher, Dir: dir}
		err := checkAgent(context.Background(), &a, t.TempDir(), false, nil)
		if ok && err != nil {
			t.Errorf("registering in %s: %v", dir, err)
		}
		if !ok && (err == nil || !strings.Contains(err.Error(), "2.2.6 or later")) {
			t.Errorf("registering in %s with opencode 2.0.32: %v", dir, err)
		}
	}
	r := &opencodeRuntime{command: launcher}
	for _, tc := range []struct {
		dir, record string
		standalone  bool
	}{{v2, record2, true}, {v1, record1, false}, {v2, record2, true}} {
		if _, err := r.Run(context.Background(), tc.dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(opencodeArgs(t, tc.record), "--standalone"); got != tc.standalone {
			t.Errorf("in %s: --standalone %v, want %v", tc.dir, got, tc.standalone)
		}
	}
}

// A version check that hangs ends with the turn.
func TestOpencodeVersionEndsWithTheTurn(t *testing.T) {
	command := filepath.Join(t.TempDir(), "opencode")
	if err := os.WriteFile(command, []byte("#!/bin/sh\nsleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &opencodeRuntime{command: command}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := r.Run(ctx, t.TempDir(), taskRequest{Sender: testSender, Text: "x"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v, want the turn's end", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the turn ended after %v", d)
	}
}
