package clients

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/clients/clientstest"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

func TestServesAll(t *testing.T) {
	entry := func(command string, args ...string) mcpEntry { return mcpEntry{Command: command, Args: args} }
	with := func(env map[string]string, forwarded ...string) mcpEntry {
		return mcpEntry{Command: "/x/agentiscale", Args: []string{"mcp"}, Env: env, Forwarded: forwarded}
	}
	for _, tc := range []struct {
		e         mcpEntry
		ours, all bool
	}{
		{entry("/opt/homebrew/bin/agentiscale", "mcp"), true, true},
		{entry("agentiscale", "mcp"), true, true},
		{entry("/x/agentiscale", "mcp", "-data-dir", "/srv/b"), true, false},
		{entry("/x/agentiscale", "mcp", "--context=b"), true, false},
		{entry("/x/agentiscaled", "mcp"), true, false},
		{entry("/x/agentiscale", "network"), false, false},
		{entry("/x/agentiscale"), false, false},
		{entry("/x/node", "mcp"), false, false},
		{mcpEntry{}, false, false},
		{with(map[string]string{"LOG": "1"}), true, true},
		{with(nil, "PATH"), true, true},
		// Each of these can name a node, or another home's settings.
		{with(map[string]string{nodestate.DataDirEnv: "/srv/b"}), true, false},
		{with(map[string]string{nodestate.ContextEnv: "b"}), true, false},
		{with(map[string]string{"HOME": "/Users/b"}), true, false},
		{with(map[string]string{"XDG_CONFIG_HOME": "/b"}), true, false},
		{with(nil, nodestate.DataDirEnv), true, false},
		{with(nil, nodestate.ContextEnv), true, false},
	} {
		if got := ours(tc.e); got != tc.ours {
			t.Errorf("ours(%+v) = %v", tc.e, got)
		}
		if got := servesAll(tc.e); got != tc.all {
			t.Errorf("servesAll(%+v) = %v", tc.e, got)
		}
	}
}

// A server for one node that its owner turned off keeps the client as it is.
// One that a plugin brings does not when they name the client to connect:
// disconnect cannot remove it and says to turn it off instead.
func TestLimitedByATurnedOffServer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		plugin    string
		on, named bool
		want      string
	}{
		{"", false, false, "b"}, {"", false, true, "b"},
		{"custom@mine", false, false, "b"}, {"custom@mine", false, true, ""},
		{"custom@mine", true, false, "b"}, {"custom@mine", true, true, "b"},
	} {
		e := mcpEntry{Command: Command, Args: []string{"mcp", "-data-dir", "/srv/b"}, Plugin: tc.plugin, Disabled: !tc.on}
		if got := limited(map[string]mcpEntry{"b": e}, tc.named); got != tc.want {
			t.Errorf("%+v: %q", tc, got)
		}
	}
}

func TestChoice(t *testing.T) {
	t.Parallel()
	if got := selected("codex"); len(got) != 1 || got[0].name() != "Codex CLI" {
		t.Errorf("codex = %v", got)
	}
	if len(selected(Auto)) != len(systemClients()) || len(selected(None)) != 0 {
		t.Errorf("auto has %d clients, none %d", len(selected(Auto)), len(selected(None)))
	}
	for _, choice := range []string{Auto, None, "claude-desktop, codex"} {
		if err := Check(choice); err != nil {
			t.Error(err)
		}
	}
	if err := Check("cursor"); err == nil {
		t.Error("an unknown client is accepted")
	}
	for _, tc := range []struct{ saved, more, want string }{
		{"", Auto, Auto}, {"", None, None}, {"", "codex", "codex"},
		{Auto, None, Auto}, {Auto, "codex", Auto}, {None, None, None}, {None, "codex", "codex"}, {"codex", Auto, Auto},
		{"codex", "claude", "claude,codex"}, {"codex", None, "codex"}, {"claude, codex", "codex", "claude,codex"},
	} {
		if got := Add(tc.saved, tc.more); got != tc.want {
			t.Errorf("Add(%q, %q) = %q, want %q", tc.saved, tc.more, got, tc.want)
		}
	}
	all := systemClients()
	for _, tc := range []struct {
		saved string
		gone  []string
		want  string
	}{
		{"claude,codex", []string{"codex"}, "claude"}, {"codex", []string{"codex"}, None}, {None, []string{"codex"}, None},
		{Auto, all, None}, {"", all, None}, {"", []string{"codex"}, None}, {Auto, all[1:], "claude"},
	} {
		if got := without(tc.saved, tc.gone); got != tc.want {
			t.Errorf("without(%q, %v) = %q, want %q", tc.saved, tc.gone, got, tc.want)
		}
	}
}

func testClaudeDesktop(t *testing.T) *claudeDesktop {
	dir := filepath.Join(t.TempDir(), "Claude")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return &claudeDesktop{path: filepath.Join(dir, "claude_desktop_config.json")}
}

func connectOne(t *testing.T, c client) string {
	t.Helper()
	var out bytes.Buffer
	connect(t.Context(), &out, nil, []client{c}, "/opt/homebrew/bin/agentiscale", true)
	return out.String()
}

func TestClaudeDesktopKeepsTheOwnersConfig(t *testing.T) {
	c := testClaudeDesktop(t)
	before := `{
    "preferences": {"theme": "dark"},
    "mcpServers": {
        "zed": {"command": "zed", "args": ["--mcp"], "env": {"A": "1"}},
        "files": {"command": "npx", "args": ["files"]}
    },
    "globalShortcut": ""
}
`
	if err := os.WriteFile(c.path, []byte(before), 0o640); err != nil {
		t.Fatal(err)
	}
	// The fixture's initial permissions also reflect the test runner's umask.
	original, err := os.Stat(c.path)
	if err != nil {
		t.Fatal(err)
	}
	out := connectOne(t, c)
	if !strings.Contains(out, `added "agentiscale"`) || !strings.Contains(out, "Open Claude Desktop, then check") {
		t.Fatalf("output:\n%s", out)
	}
	after, err := os.ReadFile(c.path)
	if err != nil {
		t.Fatal(err)
	}
	top, err := parseObject(after)
	if err != nil {
		t.Fatalf("%v\n%s", err, after)
	}
	var keys []string
	for _, f := range top {
		keys = append(keys, f.key)
	}
	if strings.Join(keys, ",") != "preferences,mcpServers,globalShortcut" {
		t.Errorf("top-level keys %v", keys)
	}
	raw, _ := lookup(top, "mcpServers")
	servers, _ := parseObject(raw)
	keys = nil
	for _, f := range servers {
		keys = append(keys, f.key)
	}
	if strings.Join(keys, ",") != "zed,files,agentiscale" {
		t.Errorf("servers %v", keys)
	}
	zed, _ := lookup(servers, "zed")
	if compact(t, zed) != `{"command":"zed","args":["--mcp"],"env":{"A":"1"}}` {
		t.Errorf("zed entry changed: %s", zed)
	}
	ours, _ := lookup(servers, "agentiscale")
	if compact(t, ours) != `{"command":"/opt/homebrew/bin/agentiscale","args":["mcp"]}` {
		t.Errorf("our entry: %s", ours)
	}
	if fi, _ := os.Stat(c.path); fi.Mode().Perm() != original.Mode().Perm() {
		t.Errorf("mode %v, want %v", fi.Mode().Perm(), original.Mode().Perm())
	}
	backups, _ := filepath.Glob(c.path + ".agentiscale-*.bak")
	if len(backups) != 1 {
		t.Fatalf("backups %v", backups)
	}
	if b, _ := os.ReadFile(backups[0]); string(b) != before {
		t.Errorf("backup holds %q", b)
	}

	// A second `up` finds the entry and writes nothing.
	out = connectOne(t, c)
	if !strings.Contains(out, `already connected as "agentiscale"`) {
		t.Errorf("second run:\n%s", out)
	}
	if again, _ := os.ReadFile(c.path); !bytes.Equal(again, after) {
		t.Error("second run changed the file")
	}
}

func compact(t *testing.T, raw json.RawMessage) string {
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestClaudeDesktopNeverReplacesAnEntry(t *testing.T) {
	for name, tc := range map[string]struct{ before, want string }{
		"name taken by a server for one node": {`{"mcpServers":{"agentiscale":{"command":"/x/agentiscale","args":["mcp","-data-dir","/srv/other"]}}}`,
			`its server "agentiscale" is set up for one node only; left it as it is. To connect it to all your nodes, run 'agentiscale client disconnect claude-desktop', then 'agentiscale client connect claude-desktop'.`},
		"a server for one node, by another name": {`{"mcpServers":{"mesh":{"command":"/x/agentiscale","args":["mcp","-context","work"]}}}`, `its server "mesh" is set up for one node only`},
		"a server that starts agentiscaled":      {`{"mcpServers":{"agentiscale":{"command":"/x/agentiscaled","args":["mcp"]}}}`, `starts agentiscaled, which has no MCP server any more`},
		"a server with its own HOME":             {`{"mcpServers":{"agentiscale":{"command":"/x/agentiscale","args":["mcp"],"env":{"HOME":"/Users/b"}}}}`, `is set up for one node only`},
		"name taken by another tool":             {`{"mcpServers":{"agentiscale":{"url":"http://127.0.0.1:8080/mcp"}}}`, `has another server named "agentiscale"; left it as it is. Rename or remove that one`},
		"connected under another name":           {`{"mcpServers":{"mesh":{"command":"/dev/build/agentiscale","args":["mcp"]}}}`, `already connected as "mesh"`},
		"not JSON":                               {`{"mcpServers": {`, `"mcpServers"`},
		"servers not an object":                  {`{"mcpServers": []}`, `"mcpServers"`},
	} {
		t.Run(name, func(t *testing.T) {
			c := testClaudeDesktop(t)
			if err := os.WriteFile(c.path, []byte(tc.before), 0o600); err != nil {
				t.Fatal(err)
			}
			out := connectOne(t, c)
			if b, _ := os.ReadFile(c.path); string(b) != tc.before {
				t.Errorf("file changed to %s", b)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("output lacks %q:\n%s", tc.want, out)
			}
			if backups, _ := filepath.Glob(c.path + ".*.bak"); len(backups) != 0 {
				t.Errorf("backups %v", backups)
			}
		})
	}
}

func TestClaudeDesktopFirstConfig(t *testing.T) {
	c := testClaudeDesktop(t)
	out := connectOne(t, c)
	if strings.Contains(out, "the file before") {
		t.Errorf("backup of a missing file:\n%s", out)
	}
	b, err := os.ReadFile(c.path)
	if err != nil {
		t.Fatal(err)
	}
	want := `{
  "mcpServers": {
    "agentiscale": {
      "command": "/opt/homebrew/bin/agentiscale",
      "args": [
        "mcp"
      ]
    }
  }
}
`
	if string(b) != want {
		t.Errorf("got\n%s\nwant\n%s", b, want)
	}

	missing := &claudeDesktop{path: filepath.Join(t.TempDir(), "Claude", "claude_desktop_config.json")}
	if out := connectOne(t, missing); !strings.Contains(out, "not installed") {
		t.Errorf("no Claude Desktop:\n%s", out)
	}
}

func TestClaudeDesktopDisconnectKeepsOtherServers(t *testing.T) {
	c := testClaudeDesktop(t)
	before := `{"preferences": {"theme": "dark"}, "mcpServers": {"files": {"command": "npx", "args": ["files"]}}}`
	if err := os.WriteFile(c.path, []byte(before), 0o640); err != nil {
		t.Fatal(err)
	}
	connectOne(t, c)
	if got := state(context.Background(), c); got != `connected as "agentiscale"` {
		t.Fatalf("after connect: %s", got)
	}
	var out bytes.Buffer
	disconnect(context.Background(), &out, []client{c})
	if !strings.Contains(out.String(), `removed "agentiscale"`) {
		t.Fatalf("output:\n%s", &out)
	}
	if got := state(context.Background(), c); got != "not connected" {
		t.Fatalf("after disconnect: %s", got)
	}
	have, err := c.entries(context.Background())
	if err != nil || len(have) != 1 || have["files"].Command != "npx" {
		t.Fatalf("other servers: %v, %v", have, err)
	}
	b, _ := os.ReadFile(c.path)
	if !strings.Contains(string(b), `"theme": "dark"`) {
		t.Fatalf("lost the owner's settings:\n%s", b)
	}
	out.Reset()
	disconnect(context.Background(), &out, []client{c})
	if !strings.Contains(out.String(), "not connected") {
		t.Fatalf("second disconnect:\n%s", &out)
	}
}

// Disconnecting an app that has a server for each node, as releases up to
// 0.35 connected them, keeps a copy of the file from before the first change.
func TestDisconnectKeepsEveryBackup(t *testing.T) {
	c := testClaudeDesktop(t)
	before := `{"mcpServers":{"agentiscale":{"command":"/x/agentiscale","args":["mcp"]},"agentiscale-reviewer":{"command":"/x/agentiscale","args":["mcp","-data-dir","/srv/b"]}}}`
	if err := os.WriteFile(c.path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	disconnect(t.Context(), io.Discard, []client{c})
	if have, err := c.entries(t.Context()); err != nil || len(have) != 0 {
		t.Errorf("servers left: %v, %v", have, err)
	}
	backups, _ := filepath.Glob(c.path + ".agentiscale-*.bak")
	kept := false
	for _, f := range backups {
		b, _ := os.ReadFile(f)
		kept = kept || string(b) == before
	}
	if len(backups) != 2 || !kept {
		t.Errorf("%d backups, the first file among them: %t", len(backups), kept)
	}
}

// fakeCodex is a stand-in codex that answers `mcp list --json` from a file and
// appends each `mcp add` to another. It is from before plugins.
func fakeCodexClient(t *testing.T, list string) (*codexClient, string) {
	dir := t.TempDir()
	listFile, log := filepath.Join(dir, "list.json"), filepath.Join(dir, "added")
	if err := os.WriteFile(listFile, []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n[ \"$1\" = plugin ] && { echo \"error: unrecognized subcommand 'plugin'\" >&2; exit 2; }\ncase \"$2\" in\nlist) cat " + cli.ShellQuote(listFile) + ";;\nadd) shift 2; echo \"$*\" >> " + cli.ShellQuote(log) + ";;\nremove) shift 2; echo \"remove $*\" >> " + cli.ShellQuote(log) + ";;\nesac\n"
	cmd := filepath.Join(dir, "codex")
	clientstest.WriteExecutable(t, cmd, script)
	home := filepath.Join(dir, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	return &codexClient{command: cmd, home: home}, log
}

func TestCodexAddsOnlyAMissingEntry(t *testing.T) {
	c, log := fakeCodexClient(t, `[{"name":"other","transport":{"type":"stdio","command":"foo","args":[]}}]`)
	if err := os.WriteFile(filepath.Join(c.home, "config.toml"), []byte("# mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := connectOne(t, c)
	if b, _ := os.ReadFile(log); string(b) != "agentiscale -- /opt/homebrew/bin/agentiscale mcp\n" {
		t.Errorf("codex mcp add got %q\n%s", b, out)
	}
	if backups, _ := filepath.Glob(filepath.Join(c.home, "config.toml.agentiscale-*.bak")); len(backups) != 1 {
		t.Errorf("backups %v", backups)
	}

	const (
		all      = `{"name":"agentiscale","transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp"]}}`
		off      = `{"name":"agentiscale","enabled":false,"transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp"],"env":null}}`
		mesh     = `{"name":"mesh","enabled":true,"transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp"]}}`
		reviewer = `{"name":"agentiscale-reviewer","transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp","-data-dir","/srv/b"]}}`
		forwards = `{"name":"mesh","transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp"],"env_vars":["LOG",{"name":"AGENTISCALE_CONTEXT","source":"local"}]}}`
		oldOff   = `{"name":"agentiscale","enabled":false,"transport":{"type":"stdio","command":"/x/agentiscaled","args":["mcp"]}}`
		stopped  = `{"name":"agentiscale-reviewer","enabled":false,"transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp","-data-dir","/srv/b"]}}`
	)
	const added = "agentiscale -- /opt/homebrew/bin/agentiscale mcp\n"
	for _, tc := range []struct{ list, state, connect, ran, removed string }{
		{"[" + all + "]", `connected as "agentiscale"`, `already connected as "agentiscale".`, "", "remove agentiscale\n"},
		{"[" + off + "]", `connected as "agentiscale", but turned off`, `has "agentiscale", but it is turned off`, "", "remove agentiscale\n"},
		{"[" + off + "," + mesh + "]", `connected as "mesh"`, `already connected as "mesh".`, "", "remove agentiscale\nremove mesh\n"},
		{"[" + all + "," + stopped + "]", `connected as "agentiscale"`, `already connected as "agentiscale".`, "", "remove agentiscale\nremove agentiscale-reviewer\n"},
		// The layout of releases that connected each node by itself.
		{"[" + all + "," + reviewer + "]", `connected as "agentiscale"`, `also has "agentiscale-reviewer", which it does not need`, "", "remove agentiscale\nremove agentiscale-reviewer\n"},
		// An app that its owner kept to one node gets no other.
		{"[" + reviewer + "]", `not connected to all your nodes: its server "agentiscale-reviewer" is set up for one node only`, `its server "agentiscale-reviewer" is set up for one node only; left it as it is`, "", "remove agentiscale-reviewer\n"},
		{"[" + forwards + "]", `not connected to all your nodes: its server "mesh"`, `its server "mesh" is set up for one node only`, "", "remove mesh\n"},
		// Turned off, it is no less its owner's choice.
		{"[" + stopped + "]", `not connected to all your nodes: its server "agentiscale-reviewer" is set up for one node only, and is turned off`, `is set up for one node only, and is turned off; left it as it is`, "", "remove agentiscale-reviewer\n"},
		{"[" + stopped + "," + forwards + "]", `not connected to all your nodes: its server "mesh"`, `its server "mesh" is set up for one node only; left it as it is`, "", "remove agentiscale-reviewer\nremove mesh\n"},
		{"[" + oldOff + "]", `not connected to all your nodes: its server "agentiscale" starts agentiscaled, which has no MCP server any more, and is turned off`, `and is turned off; left it as it is`, "", "remove agentiscale\n"},
		{"[]", "not connected", `added "agentiscale"`, added, ""},
		{"not json", "could not read its configuration", "could not read its configuration", "", ""},
	} {
		c, log := fakeCodexClient(t, tc.list)
		if got := state(t.Context(), c); got != tc.state && !strings.HasPrefix(got, tc.state+" ") {
			t.Errorf("list %s: state %s", tc.list, got)
		}
		out := connectOne(t, c)
		if b, _ := os.ReadFile(log); string(b) != tc.ran || !strings.Contains(out, tc.connect) {
			t.Errorf("list %s: connect ran %q:\n%s", tc.list, b, out)
		}
		os.Remove(log)
		// The stand-in keeps its list, so each server is tried once.
		var gone bytes.Buffer
		disconnect(t.Context(), &gone, []client{c})
		if b, _ := os.ReadFile(log); string(b) != tc.removed {
			t.Errorf("list %s: disconnect ran %q:\n%s", tc.list, b, &gone)
		}
	}
}

// TestCodexWithTheRealCLI connects a real Codex CLI, from before its owner's
// PATH had agentiscale and so without the plugin, in a scratch CODEX_HOME:
// AGENTISCALE_TEST_CODEX=$(command -v codex) go test ./internal/clients -run TestCodexWithTheRealCLI -v
func TestCodexWithTheRealCLI(t *testing.T) {
	codex := os.Getenv("AGENTISCALE_TEST_CODEX")
	if codex == "" {
		t.Skip("set AGENTISCALE_TEST_CODEX to a codex binary")
	}
	path := os.Getenv("PATH")
	clientstest.Home(t)
	t.Setenv("PATH", path)
	if found, err := exec.LookPath(Command); err == nil {
		t.Skipf("agentiscale is on PATH (%s), so connecting installs the plugin", found)
	}
	home := filepath.Join(os.Getenv("HOME"), ".codex")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	before := "# my settings\nmodel = \"gpt-5\"\n\n[mcp_servers.other]\ncommand = \"foo\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", home)
	c := &codexClient{command: codex, home: home}
	if out := connectOne(t, c); !strings.Contains(out, `added "agentiscale"`) {
		t.Fatalf("output:\n%s", out)
	}
	have, err := c.entries(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if e := have["agentiscale"]; !servesAll(e) || e.Command != "/opt/homebrew/bin/agentiscale" {
		t.Errorf("entry %+v", e)
	}
	b, _ := os.ReadFile(filepath.Join(home, "config.toml"))
	if !strings.HasPrefix(string(b), before) {
		t.Errorf("config.toml lost the owner's settings:\n%s", b)
	}
	if _, err := c.run(t.Context(), "mcp", "add", "agentiscale-old", "--", "/x/agentiscale", "mcp", "-data-dir", "/srv/old"); err != nil {
		t.Fatal(err)
	}
	if out := connectOne(t, c); !strings.Contains(out, "already connected") || !strings.Contains(out, `also has "agentiscale-old"`) {
		t.Errorf("second run:\n%s", out)
	}
	var out bytes.Buffer
	disconnect(t.Context(), &out, []client{c})
	if have, err = c.entries(t.Context()); err != nil || len(have) != 1 || have["other"].Command != "foo" {
		t.Errorf("after disconnect: %+v, %v\n%s", have, err, &out)
	}
}

func TestClaudeDesktopOpenIsLeftUntilQuit(t *testing.T) {
	isOpen := true
	asked := 0
	restore := askToQuit
	t.Cleanup(func() { askToQuit = restore })

	// Without a person to quit it, the open app's file is left as it is.
	askToQuit = func(context.Context, io.Writer, *bufio.Reader, string, openApp) bool { asked++; return false }
	c := testClaudeDesktop(t)
	c.running = func(context.Context) (bool, error) { return isOpen, nil }
	out := connectOne(t, c)
	if _, err := os.Stat(c.path); !os.IsNotExist(err) {
		t.Errorf("wrote the configuration of an open app: %v", err)
	}
	if asked != 1 || !strings.Contains(out, "is open") || !strings.Contains(out, "client connect claude-desktop") {
		t.Errorf("asked %d times:\n%s", asked, out)
	}

	// Once it is quit, the server is added, and the owner is told to check.
	askToQuit = func(context.Context, io.Writer, *bufio.Reader, string, openApp) bool { isOpen = false; return true }
	out = connectOne(t, c)
	if b, _ := os.ReadFile(c.path); !strings.Contains(string(b), `"agentiscale"`) {
		t.Errorf("not added after quitting:\n%s\n%s", b, out)
	}
	if !strings.Contains(out, "client list") {
		t.Errorf("no check to make:\n%s", out)
	}
}

// When it cannot be told whether Claude Desktop is open, nothing is written.
func TestClaudeDesktopUnknownStateIsLeft(t *testing.T) {
	restore := askToQuit
	t.Cleanup(func() { askToQuit = restore })
	askToQuit = func(context.Context, io.Writer, *bufio.Reader, string, openApp) bool {
		t.Error("asked to quit an app whose state is unknown")
		return true
	}
	c := testClaudeDesktop(t)
	c.running = func(context.Context) (bool, error) { return false, errors.New("pgrep: exit status 3") }
	out := connectOne(t, c)
	if _, err := os.Stat(c.path); !os.IsNotExist(err) {
		t.Errorf("wrote the configuration: %v", err)
	}
	if !strings.Contains(out, "could not tell whether it is open (pgrep: exit status 3)") || !strings.Contains(out, "client connect claude-desktop") {
		t.Errorf("output:\n%s", out)
	}
}

// Ctrl-C ends the wait for the owner to quit the app, so that the command
// can return and release its locks.
func TestAskToQuitEndsWithTheContext(t *testing.T) {
	r, w := io.Pipe()
	t.Cleanup(func() { w.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	app := &claudeDesktop{running: func(context.Context) (bool, error) { return true, nil }}
	done := make(chan bool)
	go func() { done <- askToQuit(ctx, io.Discard, bufio.NewReader(r), "Claude Desktop", app) }()
	cancel()
	select {
	case closed := <-done:
		if closed {
			t.Error("answered that the app is closed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting for Enter after the context ended")
	}
}

// The step by hand quits the app before the file is edited, in an editor.
func TestClaudeDesktopStepOrder(t *testing.T) {
	c := testClaudeDesktop(t)
	step := c.step(newEntry("/x/agentiscale"))
	quit, file := strings.Index(step, "Quit Claude Desktop"), strings.Index(step, "claude_desktop_config.json")
	if quit < 0 || file < quit || strings.Contains(step, "Settings") {
		t.Errorf("step:\n%s", step)
	}
}

// The choice is one for the user: connecting adds to it, disconnecting takes
// from it, and a settings file that cannot be read leaves the clients alone.
func TestRunSavesTheChoice(t *testing.T) {
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := Run(t.Context(), args, &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}
	saved := func(want string) {
		t.Helper()
		if s, err := nodestate.LoadClientSettings(); err != nil || s.AgentClients != want {
			t.Errorf("saved %q, %v; want %q", s.AgentClients, err, want)
		}
	}
	clientstest.Home(t, Command)
	if _, err := nodestate.AddNode("/srv/agentiscale-work"); err != nil {
		t.Fatal(err)
	}
	calls := clientstest.Codex(t, "[]", clientstest.CodexNoPlugin, "have '"+clientstest.CodexPluginOn+"'", "")
	if out := run("list"); !strings.Contains(out, "Codex CLI       (codex): not connected\n") || !strings.Contains(out, "Claude Code     (claude): not installed\n") {
		t.Errorf("list:\n%s", out)
	}
	saved("")
	run("connect", "codex")
	saved("codex")
	if got := clientstest.Calls(t, calls); !strings.Contains(got, "plugin add agentiscale@whiteredhouse") {
		t.Errorf("codex calls:\n%s", got)
	}
	if out := run("list"); !strings.Contains(out, `(codex): connected as "agentiscale" (plugin agentiscale@whiteredhouse)`) {
		t.Errorf("list:\n%s", out)
	}
	run("disconnect", "codex")
	saved(None)
	run("connect")
	saved(Auto)
	run("disconnect")
	saved(None)
	if s, _ := nodestate.LoadClientSettings(); len(s.Contexts) == 0 {
		t.Error("saving the choice lost the contexts")
	}

	for _, args := range [][]string{nil, {"add"}, {"connect", "cursor"}, {"list", "codex"}, {"connect", "-data-dir", "/srv/b"}} {
		if err := Run(t.Context(), args, io.Discard); err == nil {
			t.Errorf("client %v is accepted", args)
		}
	}
	if err := os.WriteFile(nodestate.ClientFilePath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Remove(calls)
	for _, cmd := range []string{"connect", "disconnect"} {
		if err := Run(t.Context(), []string{cmd, "codex"}, io.Discard); err == nil || clientstest.Calls(t, calls) != "" {
			t.Errorf("%s with unreadable settings: %v, codex calls:\n%s", cmd, err, clientstest.Calls(t, calls))
		}
	}
}

// Before the owner's first up of a release with one choice for all nodes,
// `agentiscale client` starts from the choices their nodes have saved, so that
// changing one app does not add another they left out.
func TestRunStartsFromTheNodesChoices(t *testing.T) {
	for _, tc := range []struct {
		name string
		// first and second are the choices of the default node and of
		// another, "-" for a node without settings.
		saved, first, second string
		args                 []string
		want                 string
	}{
		{"disconnect the only one", "", "codex", "-", []string{"disconnect", "codex"}, None},
		{"disconnect one", "", "claude,codex", "-", []string{"disconnect", "codex"}, "claude"},
		{"disconnect one of another node's", "", "codex", "claude", []string{"disconnect", "codex"}, "claude"},
		{"disconnect after no to all", "", None, "-", []string{"disconnect", "codex"}, None},
		{"connect after no to all", "", None, "-", []string{"connect", "codex"}, "codex"},
		{"connect one more", "", "claude", None, []string{"connect", "codex"}, "claude,codex"},
		{"connect one of all", "", Auto, "codex", []string{"connect", "codex"}, Auto},
		{"the owner's choice comes first", None, "claude", "claude", []string{"connect", "codex"}, "codex"},
		{"disconnect before any choice", "", "-", "-", []string{"disconnect", "codex"}, None},
		{"a node without a choice", "", "", "-", []string{"connect", "codex"}, "codex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientstest.Home(t, Command)
			clientstest.Codex(t, "[]", clientstest.CodexNoPlugin, "have '"+clientstest.CodexPluginOn+"'", "")
			second := filepath.Join(t.TempDir(), "second")
			if _, err := nodestate.AddNode(second); err != nil {
				t.Fatal(err)
			}
			for dir, choice := range map[string]string{nodestate.DefaultDataDir(): tc.first, second: tc.second} {
				if choice != "-" {
					clientstest.Write(t, filepath.Join(dir, nodestate.SettingsFile), `{"control":"https://control.test","clients":"`+choice+`"}`)
				}
			}
			if tc.saved != "" {
				if err := nodestate.SetAgentClients(tc.saved); err != nil {
					t.Fatal(err)
				}
			}
			if err := Run(t.Context(), tc.args, io.Discard); err != nil {
				t.Fatal(err)
			}
			if s, err := nodestate.LoadClientSettings(); err != nil || s.AgentClients != tc.want {
				t.Errorf("saved %q, %v; want %q", s.AgentClients, err, tc.want)
			}
		})
	}

	// A node's choice that can't be read is not taken for none made.
	for _, settings := range []string{"{", `{"clients":"cursor"}`} {
		clientstest.Home(t, Command)
		calls := clientstest.Codex(t, "[]", clientstest.CodexNoPlugin, "", "")
		file := filepath.Join(nodestate.DefaultDataDir(), nodestate.SettingsFile)
		clientstest.Write(t, file, settings)
		err := Run(t.Context(), []string{"disconnect", "codex"}, io.Discard)
		if err == nil || !strings.Contains(err.Error(), file) || clientstest.Calls(t, calls) != "" {
			t.Errorf("settings %s: %v, codex calls:\n%s", settings, err, clientstest.Calls(t, calls))
		}
		if s, err := nodestate.LoadClientSettings(); err != nil || s.AgentClients != "" {
			t.Errorf("settings %s: saved %q, %v", settings, s.AgentClients, err)
		}
	}
}

// Two commands that change the clients take turns, over the whole of each:
// the second starts from the choice, and the apps, that the first leaves.
func TestClientChangesTakeTurns(t *testing.T) {
	clientstest.Home(t, Command)
	calls := clientstest.Codex(t, "[]", clientstest.CodexNoPlugin, "have '"+clientstest.CodexPluginOn+"'", "")
	if err := nodestate.SetAgentClients("codex"); err != nil {
		t.Fatal(err)
	}
	saved, done, err := Begin(t.Context(), io.Discard)
	if err != nil || saved != "codex" {
		t.Fatalf("Begin: %q, %v", saved, err)
	}
	waiting, said := io.Pipe()
	second := make(chan error, 1)
	go func() { second <- Run(t.Context(), []string{"connect", "codex"}, said) }()
	line, err := bufio.NewReader(waiting).ReadString('\n')
	if err != nil || !strings.Contains(line, "Waiting for another") {
		t.Fatalf("the second command said %q, %v", line, err)
	}
	go io.Copy(io.Discard, waiting)
	if got := clientstest.Calls(t, calls); got != "" {
		t.Errorf("it called codex while it waited:\n%s", got)
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if err := Run(stopped, []string{"disconnect", "codex"}, io.Discard); !errors.Is(err, context.Canceled) {
		t.Errorf("a wait that was stopped: %v", err)
	}
	if err := nodestate.SetAgentClients("claude"); err != nil {
		t.Fatal(err)
	}
	done()
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if s, err := nodestate.LoadClientSettings(); err != nil || s.AgentClients != "claude,codex" {
		t.Errorf("saved %q, %v", s.AgentClients, err)
	}
}
