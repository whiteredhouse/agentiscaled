package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// withDefaultDataDir points the default data directory into a test directory.
func withDefaultDataDir(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	return defaultDataDir()
}

func TestClientEntryName(t *testing.T) {
	def := withDefaultDataDir(t)
	for dir, want := range map[string]string{
		def:                                   "agentiscale",
		"/Users/a/Library/agentiscale-review": "agentiscale-review",
		"/Users/a/agentiscale-trial":          "agentiscale-trial",
		"/srv/My Node":                        "agentiscale-my-node",
		"/srv/agentiscale":                    "agentiscale-node",
		"/srv/...":                            "agentiscale-node",
	} {
		if got := clientEntryName(dir); got != want {
			t.Errorf("clientEntryName(%q) = %q, want %q", dir, got, want)
		}
	}
}

func TestServesNode(t *testing.T) {
	def := withDefaultDataDir(t)
	other := "/srv/agentiscale-review"
	for _, tc := range []struct {
		e    mcpEntry
		dir  string
		want bool
	}{
		{mcpEntry{Command: "/opt/homebrew/bin/agentiscaled", Args: []string{"mcp"}}, def, true},
		{mcpEntry{Command: "/opt/homebrew/bin/agentiscaled", Args: []string{"mcp"}}, other, false},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp", "-data-dir", other}}, other, true},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp", "--data-dir=" + other}}, other, true},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp", "-data-dir", other}}, def, false},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"run"}}, def, false},
		{mcpEntry{Command: "/x/node", Args: []string{"mcp"}}, def, false},
		// An entry with its own HOME or XDG_CONFIG_HOME has its own default.
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp"}, Env: map[string]string{"HOME": "/Users/b"}}, def, false},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp"}, Env: map[string]string{"XDG_CONFIG_HOME": "/b"}}, def, false},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp", "-data-dir", other}, Env: map[string]string{"HOME": "/Users/b"}}, other, true},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp"}, Env: map[string]string{"LOG": "1"}}, def, true},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp"}, Env: map[string]string{"AGENTISCALE_DATA_DIR": other, "HOME": "/Users/b"}}, other, true},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp"}, Env: map[string]string{"AGENTISCALE_DATA_DIR": other}}, def, false},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp", "-data-dir", def}, Env: map[string]string{"AGENTISCALE_DATA_DIR": other}}, def, true},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp", "--data-dir="}, Env: map[string]string{"AGENTISCALE_DATA_DIR": other}}, other, false},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp"}, Env: map[string]string{"AGENTISCALE_DATA_DIR": ""}}, def, true},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp"}, Forwarded: []string{"AGENTISCALE_DATA_DIR"}}, def, false},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp"}, Forwarded: []string{"AGENTISCALE_DATA_DIR"}, Env: map[string]string{"AGENTISCALE_DATA_DIR": other}}, other, false},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp", "-data-dir", other}, Forwarded: []string{"AGENTISCALE_DATA_DIR"}}, other, true},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp"}, Forwarded: []string{"HOME"}}, def, false},
		{mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp"}, Forwarded: []string{"PATH"}}, def, true},
	} {
		if got := servesNode(tc.e, tc.dir); got != tc.want {
			t.Errorf("servesNode(%v, %q) = %v, want %v", tc.e, tc.dir, got, tc.want)
		}
	}
}

func TestSelectClientsIncludesAServingNode(t *testing.T) {
	t.Parallel()
	if got := selectClients(clientsAuto); len(got) == 0 {
		t.Errorf("auto on a node serving an agent connects %d clients", len(got))
	}
	if got := selectClients("codex"); len(got) != 1 || got[0].name() != "Codex CLI" {
		t.Errorf("-clients codex = %v", got)
	}
	if got := selectClients("none"); len(got) != 0 {
		t.Errorf("none connects %d clients", len(got))
	}
	if err := checkClients("claude-desktop, codex"); err != nil {
		t.Error(err)
	}
	if err := checkClients("cursor"); err == nil {
		t.Error("an unknown client is accepted")
	}
}

func testClaudeDesktop(t *testing.T) *claudeDesktop {
	dir := filepath.Join(t.TempDir(), "Claude")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return &claudeDesktop{path: filepath.Join(dir, "claude_desktop_config.json")}
}

func connect(t *testing.T, c agentClient, dataDir string) string {
	t.Helper()
	var out bytes.Buffer
	connectClients(context.Background(), &out, nil, []agentClient{c}, "/opt/homebrew/bin/agentiscale", dataDir)
	return out.String()
}

func TestClaudeDesktopKeepsTheOwnersConfig(t *testing.T) {
	withDefaultDataDir(t)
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
	dataDir := "/srv/agentiscale-review"
	out := connect(t, c, dataDir)
	if !strings.Contains(out, `added "agentiscale-review"`) || !strings.Contains(out, "Open Claude Desktop, then check") {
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
	if strings.Join(keys, ",") != "zed,files,agentiscale-review" {
		t.Errorf("servers %v", keys)
	}
	zed, _ := lookup(servers, "zed")
	if compact(t, zed) != `{"command":"zed","args":["--mcp"],"env":{"A":"1"}}` {
		t.Errorf("zed entry changed: %s", zed)
	}
	ours, _ := lookup(servers, "agentiscale-review")
	if compact(t, ours) != `{"command":"/opt/homebrew/bin/agentiscale","args":["mcp","-data-dir","/srv/agentiscale-review"]}` {
		t.Errorf("our entry: %s", ours)
	}
	if fi, _ := os.Stat(c.path); fi.Mode().Perm() != original.Mode().Perm() {
		t.Errorf("mode %v, want %v", fi.Mode().Perm(), original.Mode().Perm())
	}
	backups, _ := filepath.Glob(c.path + ".agentiscaled-*.bak")
	if len(backups) != 1 {
		t.Fatalf("backups %v", backups)
	}
	if b, _ := os.ReadFile(backups[0]); string(b) != before {
		t.Errorf("backup holds %q", b)
	}

	// A second `up` finds the entry and writes nothing.
	out = connect(t, c, dataDir)
	if !strings.Contains(out, `already connected to this node as "agentiscale-review"`) {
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
	def := withDefaultDataDir(t)
	for name, before := range map[string]string{
		"name taken by another node":             `{"mcpServers":{"agentiscale":{"command":"/x/agentiscale","args":["mcp","-data-dir","/srv/other"]}}}`,
		"name taken by an old other node":        `{"mcpServers":{"agentiscale":{"command":"/x/agentiscaled","args":["mcp","-data-dir","/srv/other"]}}}`,
		"name taken by a node with its own HOME": `{"mcpServers":{"agentiscale":{"command":"/x/agentiscale","args":["mcp"],"env":{"HOME":"/Users/b"}}}}`,
		"name taken by another tool":             `{"mcpServers":{"agentiscale":{"url":"http://127.0.0.1:8080/mcp"}}}`,
		"node under another name":                `{"mcpServers":{"mesh":{"command":"/dev/build/agentiscale","args":["mcp"]}}}`,
		"not JSON":                               `{"mcpServers": {`,
		"servers not an object":                  `{"mcpServers": []}`,
	} {
		t.Run(name, func(t *testing.T) {
			c := testClaudeDesktop(t)
			if err := os.WriteFile(c.path, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
			out := connect(t, c, def)
			if b, _ := os.ReadFile(c.path); string(b) != before {
				t.Errorf("file changed to %s", b)
			}
			if name != "node under another name" && !strings.Contains(out, `"mcpServers"`) {
				t.Errorf("no step to do by hand:\n%s", out)
			}
			if backups, _ := filepath.Glob(c.path + ".*.bak"); len(backups) != 0 {
				t.Errorf("backups %v", backups)
			}
		})
	}
}

func TestClaudeDesktopFirstConfig(t *testing.T) {
	def := withDefaultDataDir(t)
	c := testClaudeDesktop(t)
	out := connect(t, c, def)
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
	if out := connect(t, missing, def); !strings.Contains(out, "not installed") {
		t.Errorf("no Claude Desktop:\n%s", out)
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
	script := "#!/bin/sh\n[ \"$1\" = plugin ] && { echo \"error: unrecognized subcommand 'plugin'\" >&2; exit 2; }\ncase \"$2\" in\nlist) cat " + shellQuote(listFile) + ";;\nadd) shift 2; echo \"$*\" >> " + shellQuote(log) + ";;\nremove) shift 2; echo \"remove $*\" >> " + shellQuote(log) + ";;\nesac\n"
	cmd := filepath.Join(dir, "codex")
	if err := writeExecutable(cmd, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	return &codexClient{command: cmd, home: home}, log
}

func TestCodexAddsOnlyAMissingEntry(t *testing.T) {
	def := withDefaultDataDir(t)
	c, log := fakeCodexClient(t, `[{"name":"other","transport":{"type":"stdio","command":"foo","args":[]}}]`)
	if err := os.WriteFile(filepath.Join(c.home, "config.toml"), []byte("# mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := connect(t, c, def)
	if b, _ := os.ReadFile(log); string(b) != "agentiscale -- /opt/homebrew/bin/agentiscale mcp\n" {
		t.Errorf("codex mcp add got %q\n%s", b, out)
	}
	if backups, _ := filepath.Glob(filepath.Join(c.home, "config.toml.agentiscaled-*.bak")); len(backups) != 1 {
		t.Errorf("backups %v", backups)
	}

	for list, want := range map[string]string{
		`[{"name":"agentiscale","transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp","-data-dir","/srv/b"]}}]`:                                                                                     `has another server named "agentiscale"`,
		`[{"name":"agentiscale","transport":{"type":"stdio","command":"/x/agentiscaled","args":["mcp","-data-dir","/srv/b"]}}]`:                                                                                    `has another server named "agentiscale"`,
		`[{"name":"mesh","transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp"]}}]`:                                                                                                                 `already connected to this node as "mesh"`,
		`[{"name":"agentiscale","transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp"],"env":{"HOME":"/Users/b"}}}]`:                                                                                `has another server named "agentiscale"`,
		`[{"name":"agentiscale","enabled":false,"transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp"],"env":null}}]`:                                                                               `has "agentiscale" for this node, but it is turned off`,
		`[{"name":"agentiscale","enabled":false,"transport":{"type":"stdio","command":"/x/agentiscaled","args":["mcp"],"env":null}}]`:                                                                              `change its command to /opt/homebrew/bin/agentiscale`,
		`[{"name":"a","enabled":false,"transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp"]}},{"name":"b","enabled":true,"transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp"]}}]`: `already connected to this node as "b"`,
		`[{"name":"mesh","transport":{"type":"stdio","command":"/x/agentiscaled","args":["mcp"],"env_vars":["LOG"]}}]`:                                                                                             `Change the command of "mesh" from /x/agentiscaled to /opt/homebrew/bin/agentiscale yourself`,
		`not json`: "could not read its configuration",
	} {
		c, log := fakeCodexClient(t, list)
		out := connect(t, c, def)
		if _, err := os.Stat(log); err == nil {
			t.Errorf("list %s: codex mcp add ran", list)
		}
		if !strings.Contains(out, want) {
			t.Errorf("list %s:\n%s", list, out)
		}
	}
}

// An entry that `up` wrote before agentiscale, the client, served the
// node's MCP tools starts `agentiscaled mcp`: connecting again gives it
// agentiscale's command and keeps the rest of it.
func TestOldEntriesStartAgentiscale(t *testing.T) {
	def := withDefaultDataDir(t)
	t.Run("Claude Desktop", func(t *testing.T) {
		c := testClaudeDesktop(t)
		before := `{"mcpServers":{"files":{"command":"npx"},"mesh":{"command":"/opt/homebrew/bin/agentiscaled","args":["mcp"],"env":{"LOG":"1"},"x":true}},"theme":"dark"}`
		if err := os.WriteFile(c.path, []byte(before), 0o600); err != nil {
			t.Fatal(err)
		}
		out := connect(t, c, def)
		if !strings.Contains(out, `"mesh" starts /opt/homebrew/bin/agentiscale now`) {
			t.Errorf("output:\n%s", out)
		}
		b, _ := os.ReadFile(c.path)
		if got := compact(t, b); got != `{"mcpServers":{"files":{"command":"npx"},"mesh":{"command":"/opt/homebrew/bin/agentiscale","args":["mcp"],"env":{"LOG":"1"},"x":true}},"theme":"dark"}` {
			t.Errorf("file: %s", got)
		}
		if backups, _ := filepath.Glob(c.path + ".agentiscaled-*.bak"); len(backups) != 1 {
			t.Errorf("backups %v", backups)
		}
		if out := connect(t, c, def); !strings.Contains(out, `already connected to this node as "mesh"`) {
			t.Errorf("second run:\n%s", out)
		}
	})
	t.Run("Codex", func(t *testing.T) {
		// A stand-in codex that lists the server as config.toml has it.
		dir := t.TempDir()
		home := filepath.Join(dir, "home")
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		entry := func(cmd string) string {
			return `[{"name":"agentiscale","enabled":true,"transport":{"type":"stdio","command":"` + cmd + `","args":["mcp","-data-dir",` + strconvQuote(def) + `],"env":{"A":"1"}}}]`
		}
		for name, body := range map[string]string{"old.json": entry("/x/agentiscaled"), "new.json": entry("/opt/homebrew/bin/agentiscale")} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// config.toml is a link to a file kept elsewhere, as in dotfiles.
		dotfiles := filepath.Join(dir, "dotfiles")
		if err := os.Mkdir(dotfiles, 0o700); err != nil {
			t.Fatal(err)
		}
		cfg := filepath.Join(dotfiles, "config.toml")
		if err := os.Symlink(cfg, filepath.Join(home, "config.toml")); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\nif grep -q /opt/homebrew/bin/agentiscale " + shellQuote(cfg) + "; then cat " + shellQuote(filepath.Join(dir, "new.json")) + "; else cat " + shellQuote(filepath.Join(dir, "old.json")) + "; fi\n"
		cmd := filepath.Join(dir, "codex")
		if err := writeExecutable(cmd, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		before := "model = \"gpt-5\"\n\n[mcp_servers.agentiscale] # mine\ncommand = \"/x/agentiscaled\" # old\nargs = [\"mcp\", \"-data-dir\", " + strconvQuote(def) + "]\nstartup_timeout_sec = 30\nenabled_tools = [\"send_task\"]\n\n[mcp_servers.agentiscale.env]\nA = \"1\"\n\n[mcp_servers.other]\ncommand = \"/x/agentiscaled\"\n"
		if err := os.WriteFile(cfg, []byte(before), 0o600); err != nil {
			t.Fatal(err)
		}
		out := connect(t, &codexClient{command: cmd, home: home}, def)
		if !strings.Contains(out, `"agentiscale" starts /opt/homebrew/bin/agentiscale now`) {
			t.Errorf("output:\n%s", out)
		}
		want := strings.Replace(before, `command = "/x/agentiscaled" # old`, `command = "/opt/homebrew/bin/agentiscale" # old`, 1)
		if b, _ := os.ReadFile(cfg); string(b) != want {
			t.Errorf("config.toml:\n%s\nwant\n%s", b, want)
		}
		if fi, err := os.Lstat(filepath.Join(home, "config.toml")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("config.toml is no longer a link: %v", err)
		}
	})
}

// replaceCodexCommand changes one command line, in the server's own table,
// and nothing else; it refuses what it cannot change so.
func TestReplaceCodexCommand(t *testing.T) {
	for _, tc := range []struct{ name, in, want, err string }{
		{"plain", "[mcp_servers.a]\ncommand = \"/x/agentiscaled\"\nargs = [\"mcp\"]\n", "[mcp_servers.a]\ncommand = \"/y/agentiscale\"\nargs = [\"mcp\"]\n", ""},
		{"quoted key, literal string, CRLF", "[ mcp_servers . \"a\" ]\r\ncommand='/x/agentiscaled'\r\nargs=['mcp']\r\n", "[ mcp_servers . \"a\" ]\r\ncommand=\"/y/agentiscale\"\r\nargs=['mcp']\r\n", ""},
		{"other server first", "[mcp_servers.b]\ncommand = \"/x/agentiscaled\"\nargs = [\"mcp\"]\n[mcp_servers.a]\ncommand = \"/x/agentiscaled\"\nargs = [\"mcp\"]\n", "[mcp_servers.b]\ncommand = \"/x/agentiscaled\"\nargs = [\"mcp\"]\n[mcp_servers.a]\ncommand = \"/y/agentiscale\"\nargs = [\"mcp\"]\n", ""},
		{"inline table", "mcp_servers.a = { command = \"/x/agentiscaled\", args = [\"mcp\"] }\n", "", "no [mcp_servers.a] table"},
		{"another command", "[mcp_servers.a]\ncommand = \"/z/agentiscaled\"\nargs = [\"mcp\"]\n", "", "not the one read before"},
		// The entry now serves another node: its arguments, variables or
		// forwarded variables changed since Codex listed it.
		{"other data directory", "[mcp_servers.a]\ncommand = \"/x/agentiscaled\"\nargs = [\"mcp\", \"-data-dir\", \"/srv/b\"]\n", "", "not the one read before"},
		{"variable added", "[mcp_servers.a]\ncommand = \"/x/agentiscaled\"\nargs = [\"mcp\"]\nenv = { AGENTISCALE_DATA_DIR = \"/srv/b\" }\n", "", "not the one read before"},
		{"forwarded variable added", "[mcp_servers.a]\ncommand = \"/x/agentiscaled\"\nargs = [\"mcp\"]\nenv_vars = [\"AGENTISCALE_DATA_DIR\"]\n", "", "not the one read before"},
		{"no server", "model = \"x\"\n", "", "not the one read before"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := replaceCodexCommand([]byte(tc.in), "a", mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp"}}, "/y/agentiscale")
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Errorf("err %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil || string(got) != tc.want {
				t.Errorf("got %q, %v\nwant %q", got, err, tc.want)
			}
		})
	}
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestCodexWithTheRealCLI adds a node to a real Codex CLI's configuration in
// a scratch CODEX_HOME:
// AGENTISCALE_TEST_CODEX=$(command -v codex) go test ./internal/node -run TestCodexWithTheRealCLI -v
func TestCodexWithTheRealCLI(t *testing.T) {
	codex := os.Getenv("AGENTISCALE_TEST_CODEX")
	if codex == "" {
		t.Skip("set AGENTISCALE_TEST_CODEX to a codex binary")
	}
	withDefaultDataDir(t)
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
	dataDir := "/srv/agentiscale-review"
	out := connect(t, c, dataDir)
	if !strings.Contains(out, `added "agentiscale-review"`) {
		t.Fatalf("output:\n%s", out)
	}
	have, err := c.entries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if e := have["agentiscale-review"]; !servesNode(e, dataDir) || e.Command != "/opt/homebrew/bin/agentiscale" {
		t.Errorf("entry %+v", e)
	}
	b, _ := os.ReadFile(filepath.Join(home, "config.toml"))
	if !strings.HasPrefix(string(b), before) {
		t.Errorf("config.toml lost the owner's settings:\n%s", b)
	}
	if out := connect(t, c, dataDir); !strings.Contains(out, "already connected") {
		t.Errorf("second run:\n%s", out)
	}

	// An old entry that starts agentiscaled mcp gets agentiscale's command
	// and keeps its arguments and variables.
	oldDir := "/srv/agentiscale-old"
	if _, err := c.run(context.Background(), "mcp", "add", "old", "--env", "LOG=1", "--", "/x/agentiscaled", "mcp", "-data-dir", oldDir); err != nil {
		t.Fatal(err)
	}
	// and a setting codex mcp add cannot give, which must stay.
	cfg := filepath.Join(home, "config.toml")
	b, _ = os.ReadFile(cfg)
	withTimeout := strings.Replace(string(b), "[mcp_servers.old]\n", "[mcp_servers.old]\ntool_timeout_sec = 9\n", 1)
	if withTimeout == string(b) {
		t.Fatalf("no [mcp_servers.old] table in\n%s", b)
	}
	if err := os.WriteFile(cfg, []byte(withTimeout), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := connect(t, c, oldDir); !strings.Contains(out, `"old" starts /opt/homebrew/bin/agentiscale now`) {
		t.Fatalf("old entry:\n%s", out)
	}
	if have, err = c.entries(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e := have["old"]; e.Command != "/opt/homebrew/bin/agentiscale" || !servesNode(e, oldDir) || e.Env["LOG"] != "1" {
		t.Errorf("old entry now %+v", e)
	}
	if got, err := c.run(context.Background(), "mcp", "get", "old", "--json"); err != nil || !regexp.MustCompile(`"tool_timeout_sec":\s*9`).Match(got) {
		t.Errorf("codex mcp get old: %v\n%s", err, got)
	}
}

func TestClaudeDesktopOpenIsLeftUntilQuit(t *testing.T) {
	def := withDefaultDataDir(t)
	isOpen := true
	asked := 0
	restore := askToQuit
	t.Cleanup(func() { askToQuit = restore })

	// Without a person to quit it, the open app's file is left as it is.
	askToQuit = func(context.Context, io.Writer, *bufio.Reader, string, openApp) bool { asked++; return false }
	c := testClaudeDesktop(t)
	c.running = func(context.Context) (bool, error) { return isOpen, nil }
	out := connect(t, c, def)
	if _, err := os.Stat(c.path); !os.IsNotExist(err) {
		t.Errorf("wrote the configuration of an open app: %v", err)
	}
	if asked != 1 || !strings.Contains(out, "is open") || !strings.Contains(out, "client connect claude-desktop") {
		t.Errorf("asked %d times:\n%s", asked, out)
	}

	// Once it is quit, the server is added, and the owner is told to check.
	askToQuit = func(context.Context, io.Writer, *bufio.Reader, string, openApp) bool { isOpen = false; return true }
	out = connect(t, c, def)
	if b, _ := os.ReadFile(c.path); !strings.Contains(string(b), `"agentiscale"`) {
		t.Errorf("not added after quitting:\n%s\n%s", b, out)
	}
	if !strings.Contains(out, "client list") {
		t.Errorf("no check to make:\n%s", out)
	}
}

// When it cannot be told whether Claude Desktop is open, nothing is written.
func TestClaudeDesktopUnknownStateIsLeft(t *testing.T) {
	def := withDefaultDataDir(t)
	restore := askToQuit
	t.Cleanup(func() { askToQuit = restore })
	askToQuit = func(context.Context, io.Writer, *bufio.Reader, string, openApp) bool {
		t.Error("asked to quit an app whose state is unknown")
		return true
	}
	c := testClaudeDesktop(t)
	c.running = func(context.Context) (bool, error) { return false, errors.New("pgrep: exit status 3") }
	out := connect(t, c, def)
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
	step := c.step("agentiscale", mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp"}})
	quit, file := strings.Index(step, "Quit Claude Desktop"), strings.Index(step, "claude_desktop_config.json")
	if quit < 0 || file < quit || strings.Contains(step, "Settings") {
		t.Errorf("step:\n%s", step)
	}
}

// A Claude Desktop configuration that changed since it was read, such as
// while waiting for the app to quit, is not changed: the server of that
// name may be another one now.
func TestClaudeDesktopReplaceOnlyTheEntryRead(t *testing.T) {
	c := testClaudeDesktop(t)
	before := `{"mcpServers":{"mesh":{"command":"/x/other-tool","args":["serve"]}}}`
	if err := os.WriteFile(c.path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	read := mcpEntry{Command: "/x/agentiscaled", Args: []string{"mcp"}}
	if _, err := c.replace(context.Background(), "mesh", read, mcpEntry{Command: "/y/agentiscale", Args: []string{"mcp"}}); err == nil || !strings.Contains(err.Error(), "not the one read before") {
		t.Errorf("err %v", err)
	}
	if b, _ := os.ReadFile(c.path); string(b) != before {
		t.Errorf("file changed to %s", b)
	}
}

// A client entry for the client's current node names no directory, so it
// reaches whichever node is current when the client starts it; a node that
// is not current gets an entry that names its directory, the default one too.
func TestClientEntriesFollowTheCurrentNode(t *testing.T) {
	def := withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, "")
	second := "/srv/agentiscale-second"
	if _, _, err := nodestate.UseNode(second); err != nil {
		t.Fatal(err)
	}
	follows := mcpEntry{Command: "/x/agentiscale", Args: []string{"mcp"}}
	if e := mcpEntryFor("/x/agentiscale", second); !reflect.DeepEqual(e, follows) {
		t.Errorf("entry for the current node: %v", e.Args)
	}
	if got := clientEntryName(second); got != "agentiscale" {
		t.Errorf("entry name for the current node: %q", got)
	}
	if e := mcpEntryFor("/x/agentiscale", def); !slices.Equal(e.Args, []string{"mcp", "-data-dir", def}) {
		t.Errorf("entry for the default node, not current: %v", e.Args)
	}
	if !servesNode(follows, second) || servesNode(follows, def) {
		t.Error("an entry without a directory does not serve the current node alone")
	}
	if got := dataDirFlag(second); got != "" {
		t.Errorf("printed commands for the current node pass %q", got)
	}
	if got := dataDirFlag(def); got == "" {
		t.Error("printed commands for the default node, not current, pass no -data-dir")
	}
	for _, tc := range []struct {
		e    mcpEntry
		dir  string
		want bool
	}{
		{mcpEntry{Command: "/x/agentiscale", Args: []string{"mcp", "-context", "second"}}, second, true},
		{mcpEntry{Command: "/x/agentiscale", Args: []string{"mcp", "-context", "second"}}, def, false},
		{mcpEntry{Command: "/x/agentiscale", Args: []string{"mcp", "-context", "default"}}, def, true},
		{mcpEntry{Command: "/x/agentiscale", Args: []string{"mcp", "-context", "nope"}}, second, false},
		{mcpEntry{Command: "/x/agentiscale", Args: []string{"mcp"}, Env: map[string]string{nodestate.ContextEnv: "default"}}, def, true},
		{mcpEntry{Command: "/x/agentiscale", Args: []string{"mcp"}, Env: map[string]string{nodestate.ContextEnv: "default"}}, second, false},
		{mcpEntry{Command: "/x/agentiscale", Args: []string{"mcp"}, Forwarded: []string{nodestate.ContextEnv}}, second, false},
		// With its own home, it reads other client settings: a context
		// it names may be another node there.
		{mcpEntry{Command: "/x/agentiscale", Args: []string{"mcp", "-context", "second"}, Env: map[string]string{"HOME": "/other"}}, second, false},
		{mcpEntry{Command: "/x/agentiscale", Args: []string{"mcp"}, Env: map[string]string{"HOME": "/other", nodestate.ContextEnv: "second"}}, second, false},
		{mcpEntry{Command: "/x/agentiscale", Args: []string{"mcp", "-context", "second"}, Forwarded: []string{"HOME"}}, second, false},
		{mcpEntry{Command: "/x/agentiscale", Args: []string{"mcp", "-data-dir", second}, Env: map[string]string{"HOME": "/other"}}, second, true},
	} {
		if got := servesNode(tc.e, tc.dir); got != tc.want {
			t.Errorf("servesNode(%v, %q) = %v, want %v", tc.e, tc.dir, got, tc.want)
		}
	}
	t.Setenv(nodestate.ContextEnv, "second")
	if got := dataDirFlag(second); got == "" {
		t.Error("printed commands pass no -data-dir in a shell whose AGENTISCALE_CONTEXT may differ elsewhere")
	}
	t.Setenv(nodestate.ContextEnv, "")

	c := testClaudeDesktop(t)
	if out := connect(t, c, second); !strings.Contains(out, `added "agentiscale"`) {
		t.Fatalf("connect the current node:\n%s", out)
	}
	if out := connect(t, c, second); !strings.Contains(out, `already connected to this node as "agentiscale"`) {
		t.Fatalf("connect the current node again:\n%s", out)
	}
	// After a switch, the same entry reaches the new current node.
	if _, err := nodestate.UseContext(nodestate.DefaultContext); err != nil {
		t.Fatal(err)
	}
	if out := connect(t, c, def); !strings.Contains(out, `already connected to this node as "agentiscale"`) {
		t.Fatalf("connect the default node once current:\n%s", out)
	}
}

// The entry that follows the current node serves the user's other nodes too:
// connecting, listing and disconnecting one of those says so, and adds or
// removes nothing.
func TestTheCurrentNodesEntryServesTheOthers(t *testing.T) {
	def := withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, "")
	other := "/srv/agentiscale-work"
	for _, dir := range []string{def, other} {
		if _, err := nodestate.AddNode(dir); err != nil {
			t.Fatal(err)
		}
	}
	const (
		shared   = `{"name":"agentiscale","transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp"]}}`
		disabled = `{"name":"agentiscale","enabled":false,"transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp"]}}`
		home     = `{"name":"home","transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp","-context","default"]}}`
		own      = `{"name":"agentiscale-work","transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp","-data-dir","/srv/agentiscale-work"]}}`
		ownOff   = `{"name":"agentiscale-work","enabled":false,"transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp","-data-dir","/srv/agentiscale-work"]}}`
		oldOff   = `{"name":"agentiscale-work","enabled":false,"transport":{"type":"stdio","command":"/x/agentiscaled","args":["mcp","-data-dir","/srv/agentiscale-work"]}}`
	)
	const reaches = `through "agentiscale", which serves all your nodes`
	for _, tc := range []struct {
		name, list, dir, connect, added, state, disconnect, removed string
	}{
		{"shared", "[" + shared + "]", other, "already reaches this node " + reaches, "", "reaches this node " + reaches, "still reaches this node " + reaches, ""},
		{"turned off", "[" + disabled + "]", other, "added", "agentiscale-work -- /opt/homebrew/bin/agentiscale mcp -data-dir /srv/agentiscale-work\n", "not connected", "not connected to this node", ""},
		{"kept to the current node", "[" + home + "]", other, "added", "agentiscale-work -- /opt/homebrew/bin/agentiscale mcp -data-dir /srv/agentiscale-work\n", "not connected", "not connected to this node", ""},
		{"shared beside its own turned off", "[" + shared + "," + ownOff + "]", other, "already reaches this node " + reaches, "", "reaches this node " + reaches, "still reaches this node " + reaches, "remove agentiscale-work\n"},
		{"shared beside an old one turned off", "[" + shared + "," + oldOff + "]", other, "already reaches this node " + reaches, "", "reaches this node " + reaches, "still reaches this node " + reaches, "remove agentiscale-work\n"},
		{"shared beside its own", "[" + shared + "," + own + "]", other, "already connected to this node", "", `connected as "agentiscale-work"`, "still reaches this node " + reaches, "remove agentiscale-work\n"},
		{"both turned off", "[" + disabled + "," + ownOff + "]", other, "but it is turned off", "", `connected as "agentiscale-work", but turned off`, "", "remove agentiscale-work\n"},
		{"its own only", "[" + own + "]", other, "already connected to this node", "", `connected as "agentiscale-work"`, "", "remove agentiscale-work\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, log := fakeCodexClient(t, tc.list)
			out := connect(t, c, tc.dir)
			if b, _ := os.ReadFile(log); !strings.Contains(out, tc.connect) || string(b) != tc.added {
				t.Errorf("connect ran %q:\n%s", b, out)
			}
			if got := clientState(t.Context(), c, tc.dir); !strings.HasPrefix(got, tc.state) {
				t.Errorf("state: %s", got)
			}
			os.Remove(log)
			var gone bytes.Buffer
			disconnectClients(t.Context(), &gone, []agentClient{c}, tc.dir)
			if b, _ := os.ReadFile(log); !strings.Contains(gone.String(), tc.disconnect) || string(b) != tc.removed {
				t.Errorf("disconnect ran %q:\n%s", b, &gone)
			}
		})
	}

	// Disconnecting the current node says what else it takes away.
	c := testClaudeDesktop(t)
	connect(t, c, def)
	var gone bytes.Buffer
	disconnectClients(t.Context(), &gone, []agentClient{c}, def)
	if !strings.Contains(gone.String(), "reached your other nodes through it too: work.") || clientState(t.Context(), c, other) != "not connected" {
		t.Errorf("disconnect the current node:\n%s", &gone)
	}
}

// Codex gets the same entry for the current node: no -data-dir, so it
// follows the current node; a second node there from before, which names
// its directory, is reported as a second server for the node.
func TestCodexEntryFollowsTheCurrentNode(t *testing.T) {
	withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, "")
	second := "/srv/agentiscale-second"
	if _, _, err := nodestate.UseNode(second); err != nil {
		t.Fatal(err)
	}
	c, log := fakeCodexClient(t, `[]`)
	out := connect(t, c, second)
	if b, _ := os.ReadFile(log); string(b) != "agentiscale -- /opt/homebrew/bin/agentiscale mcp\n" {
		t.Errorf("codex mcp add got %q\n%s", b, out)
	}

	// Upgraded: the node's own entry from before, and the one that
	// follows the current node, which is it now.
	c, log = fakeCodexClient(t, `[{"name":"agentiscale","transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp"]}},{"name":"agentiscale-second","transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp","-data-dir","/srv/agentiscale-second"]}}]`)
	out = connect(t, c, second)
	if _, err := os.Stat(log); err == nil {
		t.Errorf("codex changed its configuration:\n%s", out)
	}
	if !strings.Contains(out, `already connected to this node as "agentiscale"`) || !strings.Contains(out, `has "agentiscale-second" for this node too`) {
		t.Errorf("the second server for the node is not reported:\n%s", out)
	}

	// Only the entry pinned to the node, from before it was current: it
	// would stay on this node after a switch, so the entry that follows
	// the current node is added beside it, and the pinned one reported.
	c, log = fakeCodexClient(t, `[{"name":"agentiscale-second","transport":{"type":"stdio","command":"/x/agentiscale","args":["mcp","-data-dir","/srv/agentiscale-second"]}}]`)
	out = connect(t, c, second)
	if b, _ := os.ReadFile(log); string(b) != "agentiscale -- /opt/homebrew/bin/agentiscale mcp\n" {
		t.Errorf("codex mcp add got %q\n%s", b, out)
	}
	if strings.Contains(out, "already connected") || !strings.Contains(out, `has "agentiscale-second" for this node too`) {
		t.Errorf("the pinned entry passed for the one that follows, or is not reported:\n%s", out)
	}
}
