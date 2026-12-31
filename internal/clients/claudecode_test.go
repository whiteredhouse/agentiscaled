package clients

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/clients/clientstest"
)

// Claude Code is an agent client like the others: connecting it installs
// the agentiscale plugin, client list shows it, and disconnecting
// uninstalls it.
func TestClaudeCodeClient(t *testing.T) {
	const installed = `[{"id":"agentiscale@whiteredhouse","version":"0.33.0","scope":"user","enabled":true}]`
	const exe = "/usr/local/bin/agentiscale"
	ctx := context.Background()
	t.Run("connect installs the plugin", func(t *testing.T) {
		clientstest.Home(t, "agentiscale")
		calls := clientstest.Claude(t, "", "have '"+installed+"'", "")
		var out bytes.Buffer
		connect(ctx, &out, nil, selected("claude"), exe, true)
		if got := clientstest.Calls(t, calls); !strings.Contains(got, "plugin marketplace add whiteredhouse/agent-plugins\nplugin install agentiscale@whiteredhouse --scope user\n") {
			t.Errorf("claude calls:\n%s", got)
		}
		if !strings.Contains(out.String(), "Claude Code: installed the agentiscale plugin") {
			t.Errorf("output %q", &out)
		}
		if got := state(ctx, newClaudeCode()); got != `connected as "agentiscale@whiteredhouse"` {
			t.Errorf("client list: %s", got)
		}
	})
	t.Run("install fails", func(t *testing.T) {
		clientstest.Home(t, "agentiscale")
		clientstest.Claude(t, "", "printf 'no network\\n' >&2; exit 1", "")
		var out bytes.Buffer
		connect(ctx, &out, nil, selected("claude"), exe, true)
		if !strings.Contains(out.String(), "no network") || !strings.Contains(out.String(), "claude plugin install agentiscale@whiteredhouse --scope user") {
			t.Errorf("did not say why, and how to connect by hand: %q", &out)
		}
	})
	t.Run("installed but not listed", func(t *testing.T) {
		clientstest.Home(t, "agentiscale")
		clientstest.Claude(t, "", ":", "")
		var out bytes.Buffer
		connect(ctx, &out, nil, selected("claude"), exe, true)
		if !strings.Contains(out.String(), "does not show it after the install") {
			t.Errorf("output %q", &out)
		}
	})
	t.Run("already connected", func(t *testing.T) {
		clientstest.Home(t, "agentiscale")
		calls := clientstest.Claude(t, installed, "", "")
		var out bytes.Buffer
		connect(ctx, &out, nil, selected("claude"), exe, true)
		if got := clientstest.Calls(t, calls); strings.Contains(got, "install") || !strings.Contains(out.String(), `already connected as "agentiscale@whiteredhouse"`) {
			t.Errorf("calls:\n%s\noutput %q", got, &out)
		}
	})
	t.Run("disconnect uninstalls", func(t *testing.T) {
		clientstest.Home(t, "agentiscale")
		calls := clientstest.Claude(t, installed, "", "")
		var out bytes.Buffer
		disconnect(ctx, &out, selected("claude"))
		if got := clientstest.Calls(t, calls); !strings.Contains(got, "plugin uninstall agentiscale@whiteredhouse --scope user\n") {
			t.Errorf("claude calls:\n%s", got)
		}
		if !strings.Contains(out.String(), "uninstalled the agentiscale plugin") {
			t.Errorf("output %q", &out)
		}
		if got := state(ctx, newClaudeCode()); got != "not connected" {
			t.Errorf("client list after disconnect: %s", got)
		}
	})
	t.Run("synced plugin left to claude.ai", func(t *testing.T) {
		clientstest.Home(t, "agentiscale")
		calls := clientstest.Claude(t, `[{"id":"agentiscale@synced","version":"","scope":"user","enabled":true}]`, "", "")
		var out bytes.Buffer
		disconnect(ctx, &out, selected("claude"))
		if got := clientstest.Calls(t, calls); strings.Contains(got, "uninstall") || !strings.Contains(out.String(), "claude.ai plugins page") {
			t.Errorf("calls:\n%s\noutput %q", got, &out)
		}
	})
	for enabled, want := range map[string]string{
		"true":  "only /mcp turns the server on again. Or uninstall the plugin:\n    claude plugin uninstall agentiscale@mine --scope user\n",
		"false": "left the plugin agentiscale@mine as it is; it is turned off.",
	} {
		t.Run("another marketplace's plugin left to its owner, enabled "+enabled, func(t *testing.T) {
			clientstest.Home(t, "agentiscale")
			calls := clientstest.Claude(t, `[{"id":"agentiscale@mine","version":"0.33.0","scope":"user","enabled":`+enabled+`}]`, "", "")
			var out bytes.Buffer
			disconnect(ctx, &out, selected("claude"))
			if got := clientstest.Calls(t, calls); strings.Contains(got, "uninstall") || !strings.Contains(out.String(), want) || strings.Contains(out.String(), "yourself") {
				t.Errorf("calls:\n%s\noutput %q", got, &out)
			}
		})
	}
	t.Run("turned off", func(t *testing.T) {
		clientstest.Home(t, "agentiscale")
		clientstest.Claude(t, `[{"id":"agentiscale@whiteredhouse","version":"0.33.0","scope":"user","enabled":false}]`, "", "")
		if got := state(ctx, newClaudeCode()); got != `connected as "agentiscale@whiteredhouse", but turned off` {
			t.Errorf("client list: %s", got)
		}
	})
	t.Run("project scope does not count", func(t *testing.T) {
		clientstest.Home(t, "agentiscale")
		clientstest.Claude(t, `[{"id":"agentiscale@whiteredhouse","version":"0.33.0","scope":"project","enabled":true}]`, "", "")
		if got := state(ctx, newClaudeCode()); got != "not connected" {
			t.Errorf("client list: %s", got)
		}
	})
	t.Run("not installed", func(t *testing.T) {
		clientstest.Home(t, "agentiscale")
		var out bytes.Buffer
		connect(ctx, &out, nil, selected("claude"), exe, true)
		if !strings.Contains(out.String(), "Claude Code: not installed") || !strings.Contains(out.String(), "claude plugin marketplace add whiteredhouse/agent-plugins") {
			t.Errorf("output %q", &out)
		}
	})
	t.Run("agentiscale not on PATH", func(t *testing.T) {
		// The plugin's server starts agentiscale by name.
		clientstest.Home(t)
		calls := clientstest.Claude(t, "", "have '"+installed+"'", "")
		var out bytes.Buffer
		connect(ctx, &out, nil, selected("claude"), exe, true)
		if got := clientstest.Calls(t, calls); strings.Contains(got, "install") || !strings.Contains(out.String(), "starts agentiscale from PATH") {
			t.Errorf("calls:\n%s\noutput %q", got, &out)
		}
		clientstest.Claude(t, installed, "", "")
		if got := state(ctx, newClaudeCode()); !strings.Contains(got, "agentiscale is not on PATH") {
			t.Errorf("client list: %s", got)
		}
		// up, finding the plugin there already, says so too.
		out.Reset()
		connect(ctx, &out, nil, selected("claude"), exe, true)
		if !strings.Contains(out.String(), "already connected as \"agentiscale@whiteredhouse\", but agentiscale is not on PATH") {
			t.Errorf("up's output: %q", &out)
		}
	})
	t.Run("disconnect stopped", func(t *testing.T) {
		// Ctrl-C while one client is disconnected leaves the next as it is.
		clientstest.Home(t, "agentiscale")
		stopped, cancel := context.WithCancel(ctx)
		defer cancel()
		e := newEntry(exe)
		first := &stubClient{entry: e, onRemove: cancel}
		next := &stubClient{entry: e}
		var out bytes.Buffer
		disconnect(stopped, &out, []client{first, next})
		if first.removed != 1 || next.removed != 0 || strings.Contains(out.String(), "yourself") {
			t.Errorf("removed %d then %d; output %q", first.removed, next.removed, &out)
		}
	})
}

// stubClient is an agent client that has one server, entry.
type stubClient struct {
	entry    mcpEntry
	removed  int
	onRemove func()
}

func (c *stubClient) id() string      { return "stub" }
func (c *stubClient) name() string    { return "Stub" }
func (c *stubClient) installed() bool { return true }
func (c *stubClient) entries(context.Context) (map[string]mcpEntry, error) {
	return map[string]mcpEntry{"agentiscale": c.entry}, nil
}
func (c *stubClient) add(context.Context, mcpEntry) (string, error) { return "added", nil }
func (c *stubClient) remove(ctx context.Context, _ string, _ mcpEntry) (string, error) {
	c.removed++
	if c.onRemove != nil {
		c.onRemove()
	}
	return "", ctx.Err()
}
func (c *stubClient) step(mcpEntry) string { return "" }

// TestClaudeCodeDisconnectWithTheRealCLI disconnects a real Claude Code,
// AGENTISCALE_TEST_CLAUDE, that has the agentiscale plugin of a marketplace of
// the owner's, with servers for two nodes: both stay, until the owner runs the
// command it prints.
//
//	AGENTISCALE_TEST_CLAUDE=$(command -v claude) go test ./internal/clients -run TestClaudeCodeDisconnectWithTheRealCLI -v
func TestClaudeCodeDisconnectWithTheRealCLI(t *testing.T) {
	command := os.Getenv("AGENTISCALE_TEST_CLAUDE")
	if command == "" {
		t.Skip("set AGENTISCALE_TEST_CLAUDE to a Claude Code CLI to run")
	}
	path := os.Getenv("PATH")
	clientstest.Home(t)
	t.Setenv("PATH", path)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	ctx, dir, c := context.Background(), t.TempDir(), &claudeCode{command: command}
	clientstest.Write(t, filepath.Join(dir, ".claude-plugin", "marketplace.json"),
		`{"name":"mine","owner":{"name":"x"},"plugins":[{"name":"agentiscale","source":"./agentiscale"}]}`)
	clientstest.Write(t, filepath.Join(dir, "agentiscale", ".claude-plugin", "plugin.json"), `{"name":"agentiscale","description":"x","mcpServers":{
		"agentiscale":{"command":"agentiscale","args":["mcp"]},"other":{"command":"agentiscale","args":["mcp","-data-dir","/srv/other"]}}}`)
	run := func(args ...string) string {
		t.Helper()
		b, err := claudeCommand(ctx, command, time.Minute, args...)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	run("plugin", "marketplace", "add", dir)
	run("plugin", "install", "agentiscale@mine", "--scope", "user")
	const other = "plugin:agentiscale:other"
	if servers := run("mcp", "list"); !strings.Contains(servers, other) {
		t.Fatalf("Claude Code does not have the plugin's servers:\n%s", servers)
	}
	var out bytes.Buffer
	disconnect(ctx, &out, []client{c})
	if servers := run("mcp", "list"); !strings.Contains(servers, other) {
		t.Errorf("disconnecting removed the other node's server:\n%s\n%s", servers, &out)
	}
	_, step, ok := strings.Cut(out.String(), "    claude ")
	if !ok {
		t.Fatalf("no step to uninstall the plugin:\n%s", &out)
	}
	run(strings.Fields(step)...)
	if got := state(ctx, c); got != "not connected" {
		t.Errorf("after %q, client list: %s", step, got)
	}
}

// up brings a marketplace plugin older than this agentiscaled up to date
// when Claude Code is connected already.
func TestClaudeCodeRefresh(t *testing.T) {
	plugin := func(id, version string) string {
		return `[{"id":"` + id + `","version":"` + version + `","scope":"user","enabled":true}]`
	}
	old := Release
	t.Cleanup(func() { Release = old })
	for _, tc := range []struct {
		name, release, id, list, update string
		wantCalls, wantOut              string
	}{
		{"older", "0.34.0", "agentiscale@whiteredhouse", plugin("agentiscale@whiteredhouse", "0.33.0"), "have '" + plugin("agentiscale@whiteredhouse", "0.34.0") + "'",
			"plugin marketplace update whiteredhouse\nplugin update agentiscale@whiteredhouse --scope user\n", "updated the agentiscale plugin to 0.34.0"},
		{"not in the marketplace yet", "0.34.0", "agentiscale@whiteredhouse", plugin("agentiscale@whiteredhouse", "0.33.0"), ":",
			"plugin update", "does not offer a newer one yet"},
		{"update fails", "0.34.0", "agentiscale@whiteredhouse", plugin("agentiscale@whiteredhouse", "0.33.0"), "exit 1",
			"plugin update", "did not update"},
		{"gone after the update", "0.34.0", "agentiscale@whiteredhouse", plugin("agentiscale@whiteredhouse", "0.33.0"), "have '[]'",
			"plugin update", "no longer shows it turned on"},
		{"current", "0.33.0", "agentiscale@whiteredhouse", plugin("agentiscale@whiteredhouse", "0.33.0"), "", "", ""},
		{"newer", "0.32.0", "agentiscale@whiteredhouse", plugin("agentiscale@whiteredhouse", "0.33.0"), "", "", ""},
		{"dev build", "dev", "agentiscale@whiteredhouse", plugin("agentiscale@whiteredhouse", "0.33.0"), "", "", ""},
		{"synced", "0.34.0", "agentiscale@synced", plugin("agentiscale@synced", "0.33.0"), "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientstest.Home(t, "agentiscale")
			calls := clientstest.Claude(t, tc.list, "", tc.update)
			Release = tc.release
			var out bytes.Buffer
			connect(context.Background(), &out, nil, selected("claude"), "/usr/local/bin/agentiscale", true)
			got := clientstest.Calls(t, calls)
			if tc.wantCalls == "" && strings.Contains(got, "update") || !strings.Contains(got, tc.wantCalls) {
				t.Errorf("claude calls:\n%s\nwant %q", got, tc.wantCalls)
			}
			if !strings.Contains(out.String(), tc.wantOut) || tc.wantOut == "" && strings.Contains(out.String(), "plugin is at") {
				t.Errorf("output %q, want %q", &out, tc.wantOut)
			}
		})
	}
}
