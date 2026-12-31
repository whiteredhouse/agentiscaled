package clients

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/whiteredhouse/agentiscaled/internal/clients/clientstest"
)

// Codex connects through the agentiscale plugin, and through an entry in
// config.toml where the plugin does not install.
func TestCodexPluginClient(t *testing.T) {
	const (
		exe       = "/opt/agentiscale/bin/agentiscale"
		install   = "plugin marketplace add whiteredhouse/agent-plugins\nplugin marketplace upgrade whiteredhouse\nplugin add agentiscale@whiteredhouse\n"
		ownEntry  = "mcp add agentiscale -- " + exe + " mcp\n"
		installed = `connected as "agentiscale" (plugin agentiscale@whiteredhouse)`
	)
	ctx := context.Background()
	have := "have '" + clientstest.CodexPluginOn + "'"
	for _, tc := range []struct {
		name string
		// noClient leaves agentiscale off PATH.
		noClient              bool
		servers, plugins, add string
		wantCalls, wantOut    string
	}{
		{name: "connect", add: have, wantCalls: install, wantOut: "Codex CLI: installed the agentiscale plugin"},
		{name: "install fails", add: "printf 'Error: not found in marketplace.\\nmore\\n' >&2; exit 1",
			wantCalls: install + ownEntry, wantOut: "The agentiscale plugin did not install: codex plugin add: exit status 1: Error: not found in marketplace."},
		{name: "installed but not listed", add: ":", wantCalls: install + ownEntry, wantOut: "Codex does not start its server after the install"},
		{name: "agentiscale not on PATH", noClient: true, add: have, wantCalls: ownEntry, wantOut: "starts agentiscale from PATH"},
		{name: "has the plugin", plugins: clientstest.CodexPluginOn,
			wantOut: `already connected as "agentiscale" (plugin agentiscale@whiteredhouse).`},
		{name: "has the plugin, agentiscale not on PATH", noClient: true, plugins: clientstest.CodexPluginOn,
			wantOut: "but agentiscale is not on PATH, so Codex cannot start"},
		{name: "plugin turned off", plugins: clientstest.CodexPluginOff, wantOut: `has "agentiscale@whiteredhouse", but it is turned off`},
		{name: "has an entry from before", servers: `[{"name":"agentiscale","transport":{"command":"/x/agentiscale","args":["mcp"]}}]`, add: have,
			wantOut: `already connected as "agentiscale".`},
		{name: "entry in place of the plugin's server", servers: `[{"name":"agentiscale","transport":{"command":"/x/agentiscale","args":["mcp"]}}]`,
			plugins: clientstest.CodexPluginOn, wantOut: `already connected as "agentiscale".`},
		{name: "another entry beside the plugin", servers: `[{"name":"mesh","transport":{"command":"/x/agentiscale","args":["mcp"]}}]`,
			plugins: clientstest.CodexPluginOn, wantOut: `also has "mesh", which it does not need`},
		{name: "another node's server in place of the plugin's", servers: `[{"name":"agentiscale","transport":{"command":"/x/agentiscale","args":["mcp","-data-dir","/srv/other"]}}]`,
			plugins: clientstest.CodexPluginOn, wantOut: `its server "agentiscale" is set up for one node only; left it as it is`},
		{name: "another server in place of a plugin turned off", servers: `[{"name":"agentiscale","transport":{"command":"/x/other","args":[]}}]`,
			plugins: clientstest.CodexPluginOff, wantOut: `has another server named "agentiscale"; left it as it is`},
		{name: "connected beside a server in place of the plugin's", servers: `[{"name":"agentiscale","transport":{"command":"/x/other","args":[]}},{"name":"agentiscale-2","transport":{"command":"/x/agentiscale","args":["mcp"]}}]`,
			plugins: clientstest.CodexPluginOn, wantOut: `already connected as "agentiscale-2".`},
		{name: "name taken", servers: `[{"name":"agentiscale","transport":{"command":"/x/other","args":[]}}]`, add: have,
			wantOut: `has another server named "agentiscale"; left it as it is`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clis := []string{"agentiscale"}
			if tc.noClient {
				clis = nil
			}
			clientstest.Home(t, clis...)
			if tc.servers == "" {
				tc.servers = "[]"
			}
			if tc.plugins == "" {
				tc.plugins = clientstest.CodexNoPlugin
			}
			calls := clientstest.Codex(t, tc.servers, tc.plugins, tc.add, "")
			var out bytes.Buffer
			connect(ctx, &out, nil, selected("codex"), exe, true)
			if got := clientstest.Calls(t, calls); got != tc.wantCalls {
				t.Errorf("codex calls:\n%swant:\n%s", got, tc.wantCalls)
			}
			if !strings.Contains(out.String(), tc.wantOut) {
				t.Errorf("output %q, want %q", &out, tc.wantOut)
			}
			if strings.Contains(tc.name, "in place of") && (strings.Contains(out.String(), "more than once") || strings.Contains(out.String(), "turned off")) {
				t.Errorf("Codex does not start the plugin's server, which is on, but: %q", &out)
			}
			if tc.wantCalls == install {
				if got := state(ctx, newCodexClient()); got != installed {
					t.Errorf("client list: %s", got)
				}
			}
		})
	}
	t.Run("disconnect", func(t *testing.T) {
		// The entry goes with the plugin, whose server would otherwise
		// take its place.
		clientstest.Home(t, "agentiscale")
		calls := clientstest.Codex(t, `[{"name":"agentiscale","transport":{"command":"/x/agentiscale","args":["mcp"]}}]`, clientstest.CodexPluginOn, "", "")
		var out bytes.Buffer
		disconnect(ctx, &out, selected("codex"))
		if got := clientstest.Calls(t, calls); got != "mcp remove agentiscale\nplugin remove agentiscale@whiteredhouse\n" {
			t.Errorf("codex calls:\n%s", got)
		}
		if !strings.Contains(out.String(), "uninstalled the agentiscale plugin agentiscale@whiteredhouse") {
			t.Errorf("output %q", &out)
		}
	})
	server := func(root string) string {
		return `[{"name":"agentiscale","transport":{"command":"agentiscale","args":["mcp"],"env":{"PLUGIN_ROOT":"` + root + `"}}}]`
	}
	t.Run("servers of the owner's plugin for one node each", func(t *testing.T) {
		// Codex gets no server for all nodes beside them, and disconnecting
		// says how to turn each off.
		clientstest.Home(t, "agentiscale")
		of := func(name, args string) string {
			return `{"name":"` + name + `","transport":{"command":"agentiscale","args":["mcp"` + args + `],"env":{"PLUGIN_ROOT":"/c/plugins/cache/mine/custom/1.0.0"}}}`
		}
		others := of("agentiscale", `,"-data-dir","/srv/1"`) + "," + of("second", `,"-data-dir","/srv/2"`)
		calls := clientstest.Codex(t, "["+others+"]", clientstest.CodexNoPlugin, have, "")
		if newCodexClient().bringsPlugin(ctx) {
			t.Error("connecting is expected to bring the plugin")
		}
		var out bytes.Buffer
		connect(ctx, &out, nil, selected("codex"), exe, true)
		if !strings.Contains(out.String(), `its server "agentiscale" (plugin custom@mine) is set up for one node only`) {
			t.Errorf("connect: %q", &out)
		}
		out.Reset()
		disconnect(ctx, &out, selected("codex"))
		if !strings.Contains(out.String(), "[plugins.\"custom@mine\".mcp_servers.agentiscale]\n    enabled = false\n") || !strings.Contains(out.String(), "[plugins.\"custom@mine\".mcp_servers.second]\n    enabled = false\n") {
			t.Errorf("disconnect: %q", &out)
		}
		if got := clientstest.Calls(t, calls); got != "" {
			t.Errorf("codex calls:\n%s", got)
		}
		clientstest.Codex(t, "["+others+","+of("mine", "")+"]", clientstest.CodexNoPlugin, "", "")
		if got := state(ctx, newCodexClient()); got != `connected as "mine" (plugin custom@mine)` {
			t.Errorf("client list: %s", got)
		}
	})
	for name, tc := range map[string]struct{ servers, want string }{
		"disconnect another plugin's server": {server("/c/plugins/cache/alternate/other/1.0.0"), "[plugins.\"other@alternate\".mcp_servers.agentiscale]\n    enabled = false\n"},
		"disconnect another marketplace's":   {server("/c/plugins/cache/mine/agentiscale/1.0.0"), "[plugins.\"agentiscale@mine\".mcp_servers.agentiscale]\n    enabled = false\n"},
		"disconnect an unknown plugin's":     {server("/somewhere"), "its directory, /somewhere, does not say which"},
	} {
		t.Run(name, func(t *testing.T) {
			clientstest.Home(t, "agentiscale")
			calls := clientstest.Codex(t, tc.servers, clientstest.CodexNoPlugin, "", "")
			var out bytes.Buffer
			disconnect(ctx, &out, selected("codex"))
			if got := clientstest.Calls(t, calls); got != "" || !strings.Contains(out.String(), tc.want) {
				t.Errorf("output %q, codex calls:\n%s", &out, got)
			}
		})
	}
	t.Run("marketplace not upgraded", func(t *testing.T) {
		// The reason is the upgrade's failure, not what the old copy lacks.
		clientstest.Home(t, "agentiscale")
		clientstest.Codex(t, "[]", clientstest.CodexNoPlugin, "printf 'not found\\n' >&2; exit 1", "printf 'no network\\n' >&2; exit 1")
		var out bytes.Buffer
		connect(ctx, &out, nil, selected("codex"), exe, true)
		if !strings.Contains(out.String(), "did not install: codex plugin marketplace: exit status 1: no network. To try it again") {
			t.Errorf("output %q", &out)
		}
	})
	t.Run("steps by hand", func(t *testing.T) {
		clientstest.Home(t)
		c := newCodexClient()
		if step := c.step(newEntry(exe)); !strings.Contains(step, "codex plugin add agentiscale@whiteredhouse") {
			t.Errorf("with the plugin:\n%s", step)
		}
		c.noPlugin = true
		if step := c.step(newEntry(exe)); step != "    codex "+ownEntry {
			t.Errorf("without the plugin:\n%s", step)
		}
	})
}

// up brings whiteredhouse's plugin to its own release when Codex has it
// already.
func TestCodexPluginRefresh(t *testing.T) {
	old := Release
	t.Cleanup(func() { Release = old })
	const upgrade = "plugin marketplace upgrade whiteredhouse\n"
	for _, tc := range []struct{ name, release, servers, config, upgrade, wantCalls, wantOut string }{
		{"older", "0.35.0", "[]", clientstest.CodexPluginOn, "release 0.35.0", upgrade, "updated the agentiscale plugin to 0.35.0"},
		{"older, behind an entry", "0.35.0", `[{"name":"agentiscale","transport":{"command":"/x/agentiscale","args":["mcp"]}}]`, clientstest.CodexPluginOn, "release 0.35.0", upgrade, "updated the agentiscale plugin to 0.35.0"},
		{"older, behind another server", "0.35.0", `[{"name":"agentiscale","transport":{"command":"/x/other","args":[]}}]`, clientstest.CodexPluginOn, "release 0.35.0", upgrade, "updated the agentiscale plugin to 0.35.0"},
		{"not in the marketplace yet", "0.35.0", "[]", clientstest.CodexPluginOn, ":", upgrade, "does not offer a newer one yet"},
		{"upgrade fails", "0.35.0", "[]", clientstest.CodexPluginOn, "printf 'no network\\n' >&2; exit 1", upgrade, "did not update: codex plugin marketplace: exit status 1: no network"},
		{"turned off", "0.35.0", "[]", clientstest.CodexPluginOff, "", "", ""},
		{"current", "0.34.0", "[]", clientstest.CodexPluginOn, "", "", ""},
		{"dev build", "dev", "[]", clientstest.CodexPluginOn, "", "", ""},
		{"another marketplace", "0.35.0", "[]", strings.ReplaceAll(clientstest.CodexPluginOn, "whiteredhouse", "mine"), "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			Release = tc.release
			clientstest.Home(t, "agentiscale")
			calls := clientstest.Codex(t, tc.servers, tc.config, "", tc.upgrade)
			var out bytes.Buffer
			connect(context.Background(), &out, nil, selected("codex"), "/x/agentiscale", true)
			if got := clientstest.Calls(t, calls); got != tc.wantCalls {
				t.Errorf("codex calls:\n%swant:\n%s", got, tc.wantCalls)
			}
			if !strings.Contains(out.String(), tc.wantOut) || tc.wantOut == "" && strings.Contains(out.String(), "update") {
				t.Errorf("output %q, want %q", &out, tc.wantOut)
			}
		})
	}
}

// runIn runs a command in dir and returns what it printed.
func runIn(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, &stderr)
	}
	return strings.TrimSpace(string(b))
}

// localMarketplace makes local repositories stand in for GitHub's
// whiteredhouse/agentiscaled and whiteredhouse/agent-plugins, whose
// marketplace has the entry the release job writes
// (.github/scripts/publish-release.py), and puts an agentiscale on PATH. It
// returns the test's home, the marketplace's repository, and what releases a
// version. It needs python3 and git.
func localMarketplace(t *testing.T) (home, catalog string, release func(version string)) {
	t.Helper()
	path := os.Getenv("PATH")
	clientstest.Home(t)
	root := t.TempDir()
	home = os.Getenv("HOME")
	bin := filepath.Join(root, "bin")
	clientstest.WriteExecutable(t, filepath.Join(bin, "agentiscale"), "#!/bin/sh\n")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+path)
	run := func(dir, name string, args ...string) string { t.Helper(); return runIn(t, dir, name, args...) }
	product := filepath.Join(root, "agentiscaled")
	catalog = filepath.Join(root, "agent-plugins")
	clientstest.Write(t, filepath.Join(home, ".gitconfig"), "[user]\n\tname = test\n\temail = test@example.com\n"+
		"[url \"file://"+product+"\"]\n\tinsteadOf = https://github.com/whiteredhouse/agentiscaled.git\n"+
		"[url \"file://"+catalog+"\"]\n\tinsteadOf = https://github.com/whiteredhouse/agent-plugins.git\n")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"plugin.json", "mcp.json", "skills/agentiscale/SKILL.md"} {
		b, err := os.ReadFile(filepath.Join(repo, f))
		if err != nil {
			t.Fatal(err)
		}
		clientstest.Write(t, filepath.Join(product, f), string(b))
	}
	run(root, "git", "init", "-q", product)
	run(root, "git", "init", "-q", catalog)
	release = func(version string) {
		t.Helper()
		clientstest.Write(t, filepath.Join(product, "VERSION"), version)
		run(product, "git", "add", "-A")
		run(product, "git", "commit", "-q", "-m", version)
		run(product, "git", "tag", "v"+version)
		commit := run(product, "git", "rev-parse", "HEAD")
		entry := run(repo, "python3", "-B", "-c", `
import importlib.util, json, sys
spec = importlib.util.spec_from_file_location("release", ".github/scripts/publish-release.py")
release = importlib.util.module_from_spec(spec)
spec.loader.exec_module(release)
entry = release.marketplace_entry("whiteredhouse/agentiscaled", sys.argv[1], sys.argv[2], json.load(open("plugin.json")))
print(json.dumps({**release.MARKETPLACE, "plugins": [entry]}))
`, "v"+version, commit)
		clientstest.Write(t, filepath.Join(catalog, ".claude-plugin", "marketplace.json"), entry)
		run(catalog, "git", "add", "-A")
		run(catalog, "git", "commit", "-q", "-m", version)
	}
	return home, catalog, release
}

// TestCodexPluginWithTheRealCLI installs, updates and uninstalls the
// plugin with a real Codex CLI, from a local marketplace (localMarketplace):
// AGENTISCALE_TEST_CODEX=$(command -v codex) go test ./internal/clients -run TestCodexPluginWithTheRealCLI -v
func TestCodexPluginWithTheRealCLI(t *testing.T) {
	codex := os.Getenv("AGENTISCALE_TEST_CODEX")
	if codex == "" {
		t.Skip("set AGENTISCALE_TEST_CODEX to a codex binary")
	}
	home, catalog, release := localMarketplace(t)
	run := func(dir, name string, args ...string) { t.Helper(); runIn(t, dir, name, args...) }

	codexHome := filepath.Join(home, ".codex")
	before := "# my settings\nmodel = \"gpt-5\"\n"
	clientstest.Write(t, filepath.Join(codexHome, "config.toml"), before)
	t.Setenv("CODEX_HOME", codexHome)
	c := &codexClient{command: codex, home: codexHome}
	ctx := context.Background()
	// installedVersion is the release Codex has a copy of.
	installedVersion := func() string {
		t.Helper()
		found, err := filepath.Glob(filepath.Join(codexHome, "plugins", "cache", "whiteredhouse", "agentiscale", "*", "VERSION"))
		if err != nil || len(found) != 1 {
			t.Fatalf("installed plugin: %v %v", found, err)
		}
		b, _ := os.ReadFile(found[0])
		return string(b)
	}

	// Codex already has the marketplace from when its entry had a source
	// that Codex does not read, and keeps that copy of it.
	clientstest.Write(t, filepath.Join(catalog, ".claude-plugin", "marketplace.json"),
		`{"name":"whiteredhouse","owner":{"name":"whiteredhouse"},"plugins":[{"name":"agentiscale","source":{"source":"github","repo":"whiteredhouse/agentiscaled"}}]}`)
	run(catalog, "git", "add", "-A")
	run(catalog, "git", "commit", "-q", "-m", "github source")
	if _, err := c.run(ctx, "plugin", "marketplace", "add", pluginMarketplaceRepo); err != nil {
		t.Fatal(err)
	}
	if _, err := c.run(ctx, "plugin", "add", agentiscalePluginID); err == nil {
		t.Error("Codex reads a github source now")
	}

	release("0.34.0")
	if !c.bringsPlugin(ctx) {
		t.Error("connecting is not expected to bring the plugin")
	}
	if out := connectOne(t, c); !strings.Contains(out, "installed the agentiscale plugin") {
		t.Fatalf("connect:\n%s", out)
	}
	if got := installedVersion(); got != "0.34.0" {
		t.Errorf("installed %s", got)
	}
	b, _ := os.ReadFile(filepath.Join(codexHome, "config.toml"))
	if !strings.HasPrefix(string(b), before) {
		t.Errorf("config.toml lost the owner's settings:\n%s", b)
	}
	list, err := c.run(ctx, "mcp", "list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var servers []struct {
		Name      string
		Transport struct {
			Command string
			Args    []string
		}
	}
	if err := json.Unmarshal(list, &servers); err != nil || len(servers) != 1 || servers[0].Name != "agentiscale" ||
		servers[0].Transport.Command != "agentiscale" || !slices.Equal(servers[0].Transport.Args, []string{"mcp"}) {
		t.Errorf("codex mcp list: %v\n%s", err, list)
	}
	if have, err := c.entries(ctx); err != nil || len(have) != 1 || have["agentiscale"].Plugin != agentiscalePluginID || have["agentiscale"].Disabled || !servesAll(have["agentiscale"]) {
		t.Errorf("entries %+v, %v", have, err)
	}

	old := Release
	t.Cleanup(func() { Release = old })
	Release = "0.35.0"
	release("0.35.0")
	if out := connectOne(t, c); !strings.Contains(out, "updated the agentiscale plugin to 0.35.0") {
		t.Errorf("second connect:\n%s", out)
	}
	if got := installedVersion(); got != "0.35.0" {
		t.Errorf("after the update, installed %s", got)
	}

	// A server of the plugin's server's name takes its place. The plugin
	// still brings the skill, so it is kept up to date.
	if _, err := c.run(ctx, "mcp", "add", "agentiscale", "--", "/x/agentiscale", "mcp", "-data-dir", "/srv/other"); err != nil {
		t.Fatal(err)
	}
	Release = "0.36.0"
	release("0.36.0")
	if out := connectOne(t, c); !strings.Contains(out, `its server "agentiscale" is set up for one node only`) ||
		strings.Contains(out, "turned off") || !strings.Contains(out, "updated the agentiscale plugin to 0.36.0") {
		t.Errorf("connect with another node's server in the plugin's place:\n%s", out)
	}
	if got := installedVersion(); got != "0.36.0" {
		t.Errorf("behind another server, installed %s", got)
	}
	if _, err := c.run(ctx, "mcp", "add", "agentiscale", "--", "/x/agentiscale", "mcp"); err != nil {
		t.Fatal(err)
	}
	Release = "0.37.0"
	release("0.37.0")
	if out := connectOne(t, c); !strings.Contains(out, "updated the agentiscale plugin to 0.37.0") || !strings.Contains(out, `as "agentiscale".`) || strings.Contains(out, "more than once") {
		t.Errorf("connect with an entry too:\n%s", out)
	}
	// One broken marketplace, whichever, fails codex plugin list for all.
	b, _ = os.ReadFile(filepath.Join(codexHome, "config.toml"))
	clientstest.Write(t, filepath.Join(codexHome, "config.toml"), string(b)+"\n[marketplaces.broken]\nsource_type = \"local\"\nsource = \"/nonexistent\"\n")
	if _, err := c.run(ctx, "plugin", "list", "--json"); err == nil {
		t.Error("codex plugin list works with a broken marketplace now")
	}
	var out bytes.Buffer
	disconnect(ctx, &out, []client{c})
	if list, err := c.run(ctx, "mcp", "list", "--json"); err != nil || strings.TrimSpace(string(list)) != "[]" {
		t.Errorf("after disconnect, codex mcp list: %v\n%s\n%s", err, list, &out)
	}
	if have, err := c.entries(ctx); err != nil || len(have) != 0 {
		t.Errorf("after disconnect: %+v, %v\n%s", have, err, &out)
	}
}

// TestCodexPluginStatesWithTheRealCLI connects and disconnects a real Codex
// CLI from every mix of the agentiscale plugin of two marketplaces, a server
// of its name in config.toml, with Codex's plugins also turned off as a
// whole, and compares what agentiscale says with the servers Codex starts and
// the skills it loads. Another marketplace is broken throughout, which fails
// codex plugin list and must change nothing here:
// AGENTISCALE_TEST_CODEX=$(command -v codex) go test ./internal/clients -run TestCodexPluginStatesWithTheRealCLI -v
func TestCodexPluginStatesWithTheRealCLI(t *testing.T) {
	codex := os.Getenv("AGENTISCALE_TEST_CODEX")
	if codex == "" {
		t.Skip("set AGENTISCALE_TEST_CODEX to a codex binary")
	}
	home, _, release := localMarketplace(t)
	release("0.34.0")
	ctx := context.Background()
	codexHome := filepath.Join(home, ".codex")
	t.Setenv("CODEX_HOME", codexHome)
	c := &codexClient{command: codex, home: codexHome}
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	// Another marketplace serves the same plugin.
	alternate := filepath.Join(t.TempDir(), "alternate")
	runIn(t, home, "git", "clone", "-q", "https://github.com/whiteredhouse/agentiscaled.git", filepath.Join(alternate, "agentiscale"))
	clientstest.Write(t, filepath.Join(alternate, ".claude-plugin", "marketplace.json"),
		`{"name":"alternate","owner":{"name":"x"},"plugins":[{"name":"agentiscale","source":"./agentiscale"},{"name":"custom","source":"./custom"}]}`)
	// with one more server, for another node, and a plugin of the owner's has
	// several, all for other nodes, one of the name.
	server := func(name string, args ...string) string {
		b, _ := json.Marshal(append([]string{"mcp"}, args...))
		return fmt.Sprintf(`"%s":{"type":"stdio","command":"agentiscale","args":%s}`, name, b)
	}
	mcp := func(servers ...string) string {
		return `{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{` + strings.Join(servers, ",") + `}}`
	}
	clientstest.Write(t, filepath.Join(alternate, "agentiscale", "mcp.json"), mcp(server("agentiscale"), server("alternate", "-data-dir", "/srv/alternate")))
	clientstest.Write(t, filepath.Join(alternate, "custom", "plugin.json"), `{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"custom","description":"x"}`)
	clientstest.Write(t, filepath.Join(alternate, "custom", "mcp.json"), mcp(server("agentiscale", "-data-dir", "/srv/custom"),
		server("agentiscale-2", "-data-dir", "/srv/custom-2"), server("a-custom", "-data-dir", "/srv/custom-3")))
	for _, args := range [][]string{
		{"plugin", "marketplace", "add", pluginMarketplaceRepo}, {"plugin", "add", "agentiscale@whiteredhouse"},
		{"plugin", "marketplace", "add", alternate}, {"plugin", "add", "agentiscale@alternate"}, {"plugin", "add", "custom@alternate"},
	} {
		if _, err := c.run(ctx, args...); err != nil {
			t.Fatal(err)
		}
	}
	marketplaces, _, ok := strings.Cut(runIn(t, home, "cat", filepath.Join(codexHome, "config.toml")), "[plugins.")
	if !ok {
		t.Fatal("no plugins in config.toml")
	}
	cache, saved := filepath.Join(codexHome, "plugins"), filepath.Join(t.TempDir(), "plugins")
	runIn(t, home, "cp", "-R", cache, saved)

	// started tells whether Codex starts an agentiscale server for all nodes,
	// by its own account, which it starts for one node, and which servers of
	// other programs it has.
	started := func() (all bool, one, others []string) {
		t.Helper()
		b, err := c.run(ctx, "mcp", "list", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var list []struct {
			Name      string
			Enabled   bool
			Transport struct {
				Command string
				Args    []string
			}
		}
		if err := json.Unmarshal(b, &list); err != nil {
			t.Fatal(err)
		}
		for _, s := range list {
			switch {
			case filepath.Base(s.Transport.Command) != "agentiscale":
				others = append(others, fmt.Sprint(s))
			case !s.Enabled:
			case slices.Equal(s.Transport.Args, []string{"mcp"}):
				all = true
			default:
				one = append(one, s.Name)
			}
		}
		return all, one, others
	}
	// loadsSkill tells whether Codex tells the model about the plugin's skill.
	loadsSkill := func() bool {
		t.Helper()
		b, err := c.run(ctx, "debug", "prompt-input", "hi")
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Contains(b, []byte("agentiscale:agentiscale"))
	}
	servers := map[string]string{
		"none":       "",
		"all nodes":  "command = \"/x/agentiscale\"\nargs = [\"mcp\"]\n",
		"turned off": "command = \"/x/agentiscale\"\nargs = [\"mcp\"]\nenabled = false\n",
		"one node":   "command = \"/x/agentiscale\"\nargs = [\"mcp\", \"-data-dir\", \"/srv/other\"]\n",
		"unrelated":  "command = \"/x/other\"\nargs = []\n",
	}
	on, off := "enabled = true\n", "enabled = false\n"
	official := map[string]string{"absent": "", "on": "[plugins.\"agentiscale@whiteredhouse\"]\n" + on, "off": "[plugins.\"agentiscale@whiteredhouse\"]\n" + off}
	other := map[string]string{"absent": "", "on": "[plugins.\"agentiscale@alternate\"]\n" + on, "off": "[plugins.\"agentiscale@alternate\"]\n" + off,
		"custom": "[plugins.\"custom@alternate\"]\n" + on}
	check := func(officialName, otherName, serverName string, pluginsOff bool) {
		t.Run(fmt.Sprintf("whiteredhouse %s, alternate %s, server %s, plugins off %t", officialName, otherName, serverName, pluginsOff), func(t *testing.T) {
			config := marketplaces + "\n[marketplaces.broken]\nsource_type = \"local\"\nsource = \"/nonexistent\"\n" + official[officialName] + other[otherName]
			if servers[serverName] != "" {
				config += "[mcp_servers.agentiscale]\n" + servers[serverName]
			}
			if pluginsOff {
				config += "[features]\nplugins = false\n"
			}
			clientstest.Write(t, filepath.Join(codexHome, "config.toml"), config)
			if err := os.RemoveAll(cache); err != nil {
				t.Fatal(err)
			}
			runIn(t, home, "cp", "-R", saved, cache)

			was, one, others := started()
			says := state(ctx, c)
			if connected := strings.HasPrefix(says, "connected as") && !strings.Contains(says, "turned off"); connected != was {
				t.Errorf("Codex starts the server for all nodes: %t, but client list: %s", was, says)
			}
			// The skill may load twice, behind another server, but is never
			// taken for loaded when it is not.
			if has, loads := c.hasPlugin(ctx), loadsSkill(); has && !loads || loads && !has && serverName == "none" {
				t.Errorf("hasPlugin %t, but Codex loads its skill: %t", has, loads)
			}
			// Connecting connects, or says what is in the way, and never
			// takes the place of another server or adds to one for one node.
			out := connectOne(t, c)
			now, oneNow, othersNow := started()
			if inTheWay := strings.Contains(out, "left it as it is"); now == inTheWay || strings.Contains(out, "could not") || was && !strings.Contains(out, "already connected") {
				t.Errorf("Codex starts the server for all nodes before: %t, after: %t, but connect:\n%s", was, now, out)
			}
			if !was && len(one) > 0 && now {
				t.Errorf("Codex had only %v, for one node, and reaches all now:\n%s", one, out)
			}
			if !slices.Equal(one, oneNow) || !slices.Equal(others, othersNow) {
				t.Errorf("connecting changed other servers from %v %v to %v %v:\n%s", one, others, oneNow, othersNow, out)
			}
			if c.hasPlugin(ctx) && !loadsSkill() {
				t.Errorf("connected, hasPlugin, but Codex does not load its skill:\n%s", out)
			}
			// Disconnecting stops every agentiscale server, or says how to
			// turn off one that the owner's plugin brings, and leaves the
			// servers of other programs.
			var gone bytes.Buffer
			disconnect(ctx, &gone, []client{c})
			still, oneNow, _ := started()
			steps := regexp.MustCompile(`\[plugins\..*\]\n +enabled = false\n`).FindAllString(gone.String(), -1)
			if left := still || len(oneNow) > 0; left != (len(steps) > 0) {
				t.Errorf("Codex still starts agentiscale: %t, after disconnect:\n%s", left, &gone)
			} else if left {
				config := runIn(t, home, "cat", filepath.Join(codexHome, "config.toml"))
				clientstest.Write(t, filepath.Join(codexHome, "config.toml"), config+"\n"+strings.Join(steps, "\n"))
			}
			still, oneNow, othersNow = started()
			says = state(ctx, c)
			if still || len(oneNow) > 0 || says != "not connected" && !strings.HasSuffix(says, "turned off") || strings.Contains(gone.String(), "yourself") {
				t.Errorf("Codex still starts agentiscale: %t %v, client list: %s, after disconnect:\n%s", still, oneNow, says, &gone)
			}
			if !slices.Equal(others, othersNow) {
				t.Errorf("disconnecting changed the servers of other programs from %v to %v:\n%s", others, othersNow, &gone)
			}
			left := runIn(t, home, "cat", filepath.Join(codexHome, "config.toml"))
			if kept := strings.Contains(left, "[mcp_servers.agentiscale]"); kept != (serverName == "unrelated") {
				t.Errorf("server %s kept: %t\n%s", serverName, kept, &gone)
			}
			if kept := strings.Contains(left, "@alternate"); kept != (otherName != "absent") {
				t.Errorf("the owner's plugin kept: %t\n%s", kept, &gone)
			}
			if strings.Contains(left, "agentiscale@whiteredhouse") {
				t.Errorf("the plugin agentiscale installs is still there:\n%s", &gone)
			}
		})
	}
	for officialName := range official {
		for otherName := range other {
			for serverName := range servers {
				check(officialName, otherName, serverName, false)
			}
			check(officialName, otherName, "none", true)
		}
	}
}
