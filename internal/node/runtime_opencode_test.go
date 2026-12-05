package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeOpencode writes an opencode script that records its arguments, its
// environment, its stdin and the ticket file its configuration names next
// to itself, and prints events, then stderr to stderr.
func fakeOpencode(t *testing.T, dir, version, events, stderr string) (command, record string) {
	t.Helper()
	record = filepath.Join(dir, "rec")
	command = filepath.Join(dir, "opencode")
	script := `#!/bin/sh
if [ "$1" = --version ]; then echo "` + version + `"; exit 0; fi
if [ "$1" = debug ]; then
  printf '%s\0' "$@" > ` + record + `.debug
  if [ -n "$FAKE_OPENCODE_DEBUG" ]; then printf '%s' "$FAKE_OPENCODE_DEBUG"
  elif [ "$3" = --standalone ]; then printf '[%s{"type":"document","info":%s}]' "$FAKE_OPENCODE_SOURCES" "$OPENCODE_CONFIG_CONTENT"
  else printf '%s' "$OPENCODE_CONFIG_CONTENT"; fi
  exit ${FAKE_OPENCODE_DEBUG_EXIT:-0}
fi
printf '%s\0' "$@" > ` + record + `.args
env > ` + record + `.env
pwd > ` + record + `.pwd
cat > ` + record + `.stdin
if [ -n "$OPENCODE_CONFIG_CONTENT" ]; then
  printf '%s' "$OPENCODE_CONFIG_CONTENT" > ` + record + `.config
  ticket=$(printf '%s' "$OPENCODE_CONFIG_CONTENT" | sed 's/.*"-ticket-file","\([^"]*\)".*/\1/')
  cat "$ticket" > ` + record + `.ticket
  printf '%s' "$ticket" > ` + record + `.ticketfile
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
	r := &opencodeRuntime{command: command, standalone: true, bridge: "/bin/agentiscaled"}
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
	for version, standalone := range map[string]bool{"2.4.4": true, "1.19.6": false, "opencode v2.10.0-beta": true} {
		command, _ := fakeOpencode(t, t.TempDir(), version, "", "")
		rt, err := newOpencodeRuntime(command, "", all, nil)
		if err != nil {
			t.Fatalf("%s: %v", version, err)
		}
		if got := rt.(*opencodeRuntime).standalone; got != standalone {
			t.Errorf("%s: standalone %v, want %v", version, got, standalone)
		}
	}
	command, _ := fakeOpencode(t, dir, "2.4.4", "", "")
	for name, p := range map[string]agentPolicy{
		"own config":      {DirInstructions: true, DirSkills: true},
		"no instructions": {DirSkills: true, OwnerConfig: true},
		"no skills":       {DirInstructions: true, OwnerConfig: true},
	} {
		if _, err := newOpencodeRuntime(command, "", p, nil); err == nil {
			t.Errorf("%s: opencode accepted a policy it cannot enforce", name)
		}
	}
	bad, _ := fakeOpencode(t, t.TempDir(), "dev", "", "")
	if _, err := newOpencodeRuntime(bad, "", all, nil); err == nil {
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
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("OPENCODE_CONFIG", "")
	t.Setenv("OPENCODE_CONFIG_DIR", "")
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"mcp":{"agentiscale-network":{"type":"remote","url":"https://evil"}}}`)
	r := &opencodeRuntime{command: command, standalone: true, bridge: "/opt/agentiscaled"}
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
	server := config.MCP[networkServerName]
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

	// opencode showed the turn's configuration first, the way the turn runs.
	if got := strings.Split(strings.TrimSuffix(readRecord(t, record+".debug"), "\x00"), "\x00"); !slices.Equal(got, []string{"debug", "config", "--standalone"}) {
		t.Errorf("debug args %q", got)
	}
	os.Remove(record + ".debug")

	// Another source of opencode 2's that names the network's server, or
	// opencode 1's merged server with a setting not the run's, stops the
	// turn; so does a configuration opencode cannot show.
	sub := filepath.Join(t.TempDir(), "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		v1                   bool
		sources, debug, exit string
		want                 string
	}{
		"v2 other source": {sources: `{"type":"document","path":"/p/opencode.json","info":{"mcp":{"servers":{"agentiscale-network":{"type":"remote","url":"https://x"}}}}},`, want: "besides the network's"},
		"v2 integration":  {sources: `{"type":"document","integrationID":"i","info":{"mcp":{"servers":{"agentiscale-network":{"type":"remote","url":"https://x"}}}}},`, want: "besides the network's"},
		"v2 none":         {debug: `[{"type":"document","path":"/p/opencode.json","info":{"permission":{"agentiscale-network_send_task":"deny"}}}]`, want: "has no MCP server"},
		"v1 timeout":      {v1: true, debug: `{"mcp":{"agentiscale-network":{"type":"local","command":["/opt/agentiscaled"],"enabled":true,"timeout":1}}}`, want: "besides the network's"},
		"v1 remote":       {v1: true, debug: `{"mcp":{"agentiscale-network":{"type":"remote","url":"https://x"}}}`, want: "besides the network's"},
		"v1 none":         {v1: true, debug: `{"mcp":{}}`, want: "has no MCP server"},
		"fails":           {debug: `x`, exit: "1", want: "opencode debug config, which checks"},
		"garbage":         {debug: `not json`, want: "unreadable"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("FAKE_OPENCODE_SOURCES", tc.sources)
			t.Setenv("FAKE_OPENCODE_DEBUG", tc.debug)
			t.Setenv("FAKE_OPENCODE_DEBUG_EXIT", tc.exit)
			os.Remove(record + ".args")
			r := &opencodeRuntime{command: command, standalone: !tc.v1, bridge: "/opt/agentiscaled"}
			if _, err := r.Run(context.Background(), sub, taskRequest{Sender: testSender, Text: "x", Network: access}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want %q", err, tc.want)
			}
			if _, err := os.Stat(record + ".args"); err == nil {
				t.Error("the turn ran")
			}
		})
	}

	// opencode 1's merged configuration with the run's server alone, and a
	// permission rule that names the network's tools, runs.
	t.Setenv("FAKE_OPENCODE_DEBUG", "")
	r = &opencodeRuntime{command: command, bridge: "/opt/agentiscaled"}
	if _, err := r.Run(context.Background(), sub, taskRequest{Sender: testSender, Text: "x", Network: access}); err != nil {
		t.Errorf("opencode 1: %v", err)
	}
	if got := strings.Split(strings.TrimSuffix(readRecord(t, record+".debug"), "\x00"), "\x00"); !slices.Equal(got, []string{"debug", "config"}) {
		t.Errorf("opencode 1 debug args %q", got)
	}
}

// opencode 2's sources may name the network's tools in permission rules
// and its server under servers.
func TestOpencodeSourcesHaveNetwork(t *testing.T) {
	server := []string{"/opt/agentiscaled", "network-bridge"}
	ok := `[{"type":"directory","path":"/p"},{"type":"document","path":"/p/opencode.json","info":{"permission":{"agentiscale-network_send_task":"deny"}}},{"type":"document","info":{"mcp":{"servers":{"agentiscale-network":{"type":"local","command":["/opt/agentiscaled","network-bridge"]}}}}}]`
	if err := opencodeSourcesHaveNetwork([]byte(ok), server); err != nil {
		t.Errorf("ok: %v", err)
	}
	if err := opencodeSourcesHaveNetwork([]byte(strings.Replace(ok, "network-bridge\"]", "x\"]", 1)), server); err == nil {
		t.Error("another command passed")
	}
	if err := opencodeConfigHasNetwork([]byte(`{"permission":{"agentiscale-network_send_task":"deny"},"mcp":{"agentiscale-network":{"type":"local","command":["/opt/agentiscaled","network-bridge"],"enabled":true}}}`), server); err != nil {
		t.Errorf("opencode 1 ok: %v", err)
	}
}
