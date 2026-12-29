package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// config.toml, in one line, of a Codex with whiteredhouse's plugin, with it
// turned off, and without it.
const (
	codexPluginOn  = `plugins."agentiscale@whiteredhouse".enabled = true`
	codexPluginOff = `plugins."agentiscale@whiteredhouse".enabled = false`
	codexNoPlugin  = `# no plugins`
)

// codexWithPlugins puts a codex on PATH with servers, as `codex mcp list
// --json` lists them, in its configuration, and config as its config.toml,
// which says its plugins. Like Codex, it lists the plugin's server too, unless
// servers has one of the name; its mcp remove succeeds for a server that is
// not in the configuration; and it cannot list the plugins of all
// marketplaces, as when one is broken. Its plugin add and plugin marketplace
// upgrade run add and upgrade, shell lines that may write a new config.toml
// with have '<line>', set the marketplace's release, 0.34.0 at first, with
// release <version>, or fail. It returns the file each call that changes
// something is written to.
func codexWithPlugins(t *testing.T, servers, config, add, upgrade string) string {
	t.Helper()
	dir, home := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	state, own, ref, calls := filepath.Join(home, "config.toml"), filepath.Join(dir, "servers"), filepath.Join(dir, "release"), filepath.Join(dir, "calls")
	write(t, state, config+"\n")
	write(t, own, strings.TrimSuffix(strings.TrimPrefix(servers, "["), "]")+"\n")
	write(t, ref, "0.34.0\n")
	write(t, filepath.Join(home, "plugins", "cache", "whiteredhouse", "agentiscale", "1.0.0", "plugin.json"), "{}")
	// Builtins only: PATH holds nothing else.
	script := `#!/bin/sh
have() { printf '%s\n' "$1" > 'STATE'; }
release() { printf '%s\n' "$1" > 'REF'; }
read -r config < 'STATE'
read -r own < 'OWN'
read -r ref < 'REF'
case "$*" in
'mcp list --json')
	case "$config" in *mine*true) from=mine ;; *true) from=whiteredhouse ;; *) from= ;; esac
	case "$own" in *'"name":"agentiscale"'*) from= ;; esac
	[ -n "$own" ] && [ -n "$from" ] && own="$own,"
	[ -n "$from" ] && own="$own{\"name\":\"agentiscale\",\"enabled\":true,\"transport\":{\"type\":\"stdio\",\"command\":\"agentiscale\",\"args\":[\"mcp\"],\"env\":{\"PLUGIN_ROOT\":\"HOME/plugins/cache/$from/agentiscale/1.0.0\"}}}"
	printf '[%s]\n' "$own"
	exit ;;
'plugin list --marketplace whiteredhouse --json')
	printf '{"installed":[{"pluginId":"agentiscale@whiteredhouse","version":"1.0.0","source":{"source":"git","ref":"v%s"}}]}\n' "$ref"
	exit ;;
'plugin list '*) printf 'Error: failed to load configured marketplace snapshot(s)\n' >&2; exit 1 ;;
esac
printf '%s\n' "$*" >> 'CALLS'
case "$*" in
'plugin add agentiscale@whiteredhouse') ADD ;;
'plugin marketplace upgrade whiteredhouse') UPGRADE ;;
'plugin remove agentiscale@whiteredhouse') have '# no plugins' ;;
'mcp remove '*) printf '\n' > 'OWN' ;;
esac
`
	script = strings.NewReplacer("STATE", state, "OWN", own, "REF", ref, "CALLS", calls, "HOME", home, "ADD", add, "UPGRADE", upgrade).Replace(script)
	command := filepath.Join(filepath.SplitList(os.Getenv("PATH"))[0], "codex")
	write(t, command, script)
	if err := os.Chmod(command, 0o700); err != nil {
		t.Fatal(err)
	}
	return calls
}

// Codex connects to the current node through the agentiscale plugin, and
// through an entry in config.toml where the plugin cannot serve.
func TestCodexPluginClient(t *testing.T) {
	const (
		exe       = "/opt/agentiscale/bin/agentiscale"
		install   = "plugin marketplace add whiteredhouse/agent-plugins\nplugin marketplace upgrade whiteredhouse\nplugin add agentiscale@whiteredhouse\n"
		ownEntry  = "mcp add agentiscale -- " + exe + " mcp\n"
		installed = `connected as "agentiscale" (plugin agentiscale@whiteredhouse)`
	)
	ctx := context.Background()
	have := "have '" + codexPluginOn + "'"
	second := "/srv/agentiscale-second"
	for _, tc := range []struct {
		name string
		// noClient leaves agentiscale off PATH.
		noClient                       bool
		servers, plugins, add, dataDir string
		wantCalls, wantOut             string
	}{
		{name: "current node", add: have, wantCalls: install, wantOut: "Codex CLI: installed the agentiscale plugin"},
		{name: "another node", add: have, dataDir: second,
			wantCalls: "mcp add agentiscale-second -- " + exe + " mcp -data-dir " + second + "\n", wantOut: `added "agentiscale-second"`},
		{name: "install fails", add: "printf 'Error: not found in marketplace.\\nmore\\n' >&2; exit 1",
			wantCalls: install + ownEntry, wantOut: "The agentiscale plugin did not install: codex plugin add: exit status 1: Error: not found in marketplace."},
		{name: "installed but not listed", add: ":", wantCalls: install + ownEntry, wantOut: "Codex does not start its server after the install"},
		{name: "agentiscale not on PATH", noClient: true, add: have, wantCalls: ownEntry, wantOut: "starts agentiscale from PATH"},
		{name: "has the plugin", plugins: codexPluginOn,
			wantOut: `already connected to this node as "agentiscale" (plugin agentiscale@whiteredhouse).`},
		{name: "has the plugin, agentiscale not on PATH", noClient: true, plugins: codexPluginOn,
			wantOut: "but agentiscale is not on PATH, so Codex cannot start"},
		{name: "plugin turned off", plugins: codexPluginOff, wantOut: `has "agentiscale@whiteredhouse" for this node, but it is turned off`},
		{name: "has an entry from before", servers: `[{"name":"agentiscale","transport":{"command":"/x/agentiscale","args":["mcp"]}}]`, add: have,
			wantOut: `already connected to this node as "agentiscale".`},
		{name: "entry in place of the plugin's server", servers: `[{"name":"agentiscale","transport":{"command":"/x/agentiscale","args":["mcp"]}}]`,
			plugins: codexPluginOn, wantOut: `already connected to this node as "agentiscale".`},
		{name: "another entry beside the plugin", servers: `[{"name":"mesh","transport":{"command":"/x/agentiscale","args":["mcp"]}}]`,
			plugins: codexPluginOn, wantOut: `has "mesh" for this node too`},
		{name: "another node's server in place of the plugin's", servers: `[{"name":"agentiscale","transport":{"command":"/x/agentiscale","args":["mcp","-data-dir","/srv/other"]}}]`,
			plugins: codexPluginOn, wantOut: `has another server named "agentiscale"; left it as it is. Connect this node under another name:` + "\n    codex mcp add agentiscale-2 -- " + exe + " mcp"},
		{name: "another server in place of a plugin turned off", servers: `[{"name":"agentiscale","transport":{"command":"/x/other","args":[]}}]`,
			plugins: codexPluginOff, wantOut: "codex mcp add agentiscale-2 -- " + exe + " mcp"},
		{name: "connected beside a server in place of the plugin's", servers: `[{"name":"agentiscale","transport":{"command":"/x/other","args":[]}},{"name":"agentiscale-2","transport":{"command":"/x/agentiscale","args":["mcp"]}}]`,
			plugins: codexPluginOn, wantOut: `already connected to this node as "agentiscale-2".`},
		{name: "name taken", servers: `[{"name":"agentiscale","transport":{"command":"/x/other","args":[]}}]`, add: have,
			wantOut: "codex mcp add agentiscale-2 -- " + exe + " mcp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clis := []string{"agentiscale"}
			if tc.noClient {
				clis = nil
			}
			withSkillHome(t, clis...)
			if tc.servers == "" {
				tc.servers = "[]"
			}
			if tc.plugins == "" {
				tc.plugins = codexNoPlugin
			}
			if tc.dataDir == "" {
				tc.dataDir = currentDataDir()
			}
			calls := codexWithPlugins(t, tc.servers, tc.plugins, tc.add, "")
			var out bytes.Buffer
			connectClients(ctx, &out, nil, selectClients("codex"), exe, tc.dataDir)
			if got := claudeCalls(t, calls); got != tc.wantCalls {
				t.Errorf("codex calls:\n%swant:\n%s", got, tc.wantCalls)
			}
			if !strings.Contains(out.String(), tc.wantOut) {
				t.Errorf("output %q, want %q", &out, tc.wantOut)
			}
			if strings.Contains(tc.name, "in place of") && (strings.Contains(out.String(), "more than once") || strings.Contains(out.String(), "turned off")) {
				t.Errorf("Codex does not start the plugin's server, which is on, but: %q", &out)
			}
			if tc.wantCalls == install {
				if got := clientState(ctx, newCodexClient(), tc.dataDir); got != installed {
					t.Errorf("client list: %s", got)
				}
			}
		})
	}
	t.Run("disconnect", func(t *testing.T) {
		// The entry goes with the plugin, whose server would otherwise
		// take its place.
		withSkillHome(t, "agentiscale")
		calls := codexWithPlugins(t, `[{"name":"agentiscale","transport":{"command":"/x/agentiscale","args":["mcp"]}}]`, codexPluginOn, "", "")
		var out bytes.Buffer
		disconnectClients(ctx, &out, selectClients("codex"), currentDataDir())
		if got := claudeCalls(t, calls); got != "mcp remove agentiscale\nplugin remove agentiscale@whiteredhouse\n" {
			t.Errorf("codex calls:\n%s", got)
		}
		if !strings.Contains(out.String(), "uninstalled the agentiscale plugin agentiscale@whiteredhouse") {
			t.Errorf("output %q", &out)
		}
	})
	server := func(root string) string {
		return `[{"name":"agentiscale","transport":{"command":"agentiscale","args":["mcp"],"env":{"PLUGIN_ROOT":"` + root + `"}}}]`
	}
	t.Run("another plugin's server for another node", func(t *testing.T) {
		// The agentiscale plugin's server would take its place.
		withSkillHome(t, "agentiscale")
		servers := `[{"name":"agentiscale","transport":{"command":"agentiscale","args":["mcp","-data-dir","/srv/other"],"env":{"PLUGIN_ROOT":"/c/plugins/cache/alternate/custom/1.0.0"}}}]`
		calls := codexWithPlugins(t, servers, codexNoPlugin, have, "")
		if newCodexClient().bringsPlugin(ctx, currentDataDir()) {
			t.Error("connecting is expected to bring the plugin")
		}
		var out bytes.Buffer
		connectClients(ctx, &out, nil, selectClients("codex"), exe, currentDataDir())
		if got := claudeCalls(t, calls); got != "" || !strings.Contains(out.String(), "codex mcp add agentiscale-2 -- "+exe+" mcp") {
			t.Errorf("output %q, codex calls:\n%s", &out, got)
		}
	})
	t.Run("several servers of one plugin", func(t *testing.T) {
		// Each keeps its name: all are taken, and the one for this node
		// connects it.
		withSkillHome(t, "agentiscale")
		of := func(name, args string) string {
			return `{"name":"` + name + `","transport":{"command":"agentiscale","args":["mcp"` + args + `],"env":{"PLUGIN_ROOT":"/c/plugins/cache/mine/custom/1.0.0"}}}`
		}
		others := of("agentiscale", `,"-data-dir","/srv/1"`) + "," + of("agentiscale-2", `,"-data-dir","/srv/2"`)
		calls := codexWithPlugins(t, "["+others+"]", codexNoPlugin, have, "")
		var out bytes.Buffer
		connectClients(ctx, &out, nil, selectClients("codex"), exe, currentDataDir())
		if got := claudeCalls(t, calls); got != "" || !strings.Contains(out.String(), "codex mcp add agentiscale-3 -- "+exe+" mcp") {
			t.Errorf("output %q, codex calls:\n%s", &out, got)
		}
		codexWithPlugins(t, "["+others+","+of("mine", "")+"]", codexNoPlugin, "", "")
		if got := clientState(ctx, newCodexClient(), currentDataDir()); got != `connected as "mine" (plugin custom@mine)` {
			t.Errorf("client list: %s", got)
		}
	})
	for name, tc := range map[string]struct{ servers, want string }{
		"disconnect another plugin's server": {server("/c/plugins/cache/alternate/other/1.0.0"), "[plugins.\"other@alternate\".mcp_servers.agentiscale]\n    enabled = false\n"},
		"disconnect another marketplace's":   {server("/c/plugins/cache/mine/agentiscale/1.0.0"), "[plugins.\"agentiscale@mine\".mcp_servers.agentiscale]\n    enabled = false\n"},
		"disconnect an unknown plugin's":     {server("/somewhere"), "its directory, /somewhere, does not say which"},
	} {
		t.Run(name, func(t *testing.T) {
			withSkillHome(t, "agentiscale")
			calls := codexWithPlugins(t, tc.servers, codexNoPlugin, "", "")
			var out bytes.Buffer
			disconnectClients(ctx, &out, selectClients("codex"), currentDataDir())
			if got := claudeCalls(t, calls); got != "" || !strings.Contains(out.String(), tc.want) {
				t.Errorf("output %q, codex calls:\n%s", &out, got)
			}
		})
	}
	t.Run("marketplace not upgraded", func(t *testing.T) {
		// The reason is the upgrade's failure, not what the old copy lacks.
		withSkillHome(t, "agentiscale")
		codexWithPlugins(t, "[]", codexNoPlugin, "printf 'not found\\n' >&2; exit 1", "printf 'no network\\n' >&2; exit 1")
		var out bytes.Buffer
		connectClients(ctx, &out, nil, selectClients("codex"), exe, currentDataDir())
		if !strings.Contains(out.String(), "did not install: codex plugin marketplace: exit status 1: no network. To try it again") {
			t.Errorf("output %q", &out)
		}
	})
	t.Run("steps by hand", func(t *testing.T) {
		withSkillHome(t)
		if step := newCodexClient().step("agentiscale", mcpEntryFor(exe, currentDataDir())); !strings.Contains(step, "codex plugin add agentiscale@whiteredhouse") {
			t.Errorf("current node:\n%s", step)
		}
		if step := newCodexClient().step("agentiscale-second", mcpEntryFor(exe, second)); strings.Contains(step, "plugin") {
			t.Errorf("another node:\n%s", step)
		}
	})
}

// up brings whiteredhouse's plugin to its own release when Codex has it
// already.
func TestCodexPluginRefresh(t *testing.T) {
	old := ReleaseVersion
	t.Cleanup(func() { ReleaseVersion = old })
	const upgrade = "plugin marketplace upgrade whiteredhouse\n"
	for _, tc := range []struct{ name, release, servers, config, upgrade, wantCalls, wantOut string }{
		{"older", "0.35.0", "[]", codexPluginOn, "release 0.35.0", upgrade, "updated the agentiscale plugin to 0.35.0"},
		{"older, behind an entry", "0.35.0", `[{"name":"agentiscale","transport":{"command":"/x/agentiscale","args":["mcp"]}}]`, codexPluginOn, "release 0.35.0", upgrade, "updated the agentiscale plugin to 0.35.0"},
		{"older, behind another server", "0.35.0", `[{"name":"agentiscale","transport":{"command":"/x/other","args":[]}}]`, codexPluginOn, "release 0.35.0", upgrade, "updated the agentiscale plugin to 0.35.0"},
		{"not in the marketplace yet", "0.35.0", "[]", codexPluginOn, ":", upgrade, "does not offer a newer one yet"},
		{"upgrade fails", "0.35.0", "[]", codexPluginOn, "printf 'no network\\n' >&2; exit 1", upgrade, "did not update: codex plugin marketplace: exit status 1: no network"},
		{"turned off", "0.35.0", "[]", codexPluginOff, "", "", ""},
		{"current", "0.34.0", "[]", codexPluginOn, "", "", ""},
		{"dev build", "dev", "[]", codexPluginOn, "", "", ""},
		{"another marketplace", "0.35.0", "[]", strings.ReplaceAll(codexPluginOn, "whiteredhouse", "mine"), "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ReleaseVersion = tc.release
			withSkillHome(t, "agentiscale")
			calls := codexWithPlugins(t, tc.servers, tc.config, "", tc.upgrade)
			var out bytes.Buffer
			connectClients(context.Background(), &out, nil, selectClients("codex"), "/x/agentiscale", currentDataDir())
			if got := claudeCalls(t, calls); got != tc.wantCalls {
				t.Errorf("codex calls:\n%swant:\n%s", got, tc.wantCalls)
			}
			if !strings.Contains(out.String(), tc.wantOut) || tc.wantOut == "" && strings.Contains(out.String(), "update") {
				t.Errorf("output %q, want %q", &out, tc.wantOut)
			}
		})
	}
}

// The skill step leaves Codex to the plugin that connecting it installs,
// and gives it a copy when there is no plugin.
func TestSkillStepWithCodexPlugin(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, clients, servers, plugins string
		noClient                        bool
		// after is Codex's plugins once up connected the clients.
		after       string
		wantMissing []string
		wantCopy    bool
	}{
		{name: "connecting brings the plugin", clients: "codex", after: codexPluginOn},
		{name: "the plugin did not install", clients: "codex", after: codexNoPlugin, wantCopy: true},
		{name: "has the plugin", clients: "none", plugins: codexPluginOn, after: codexPluginOn},
		// Another server in the plugin's place leaves unknown whether Codex
		// loads the skill, so up asks.
		{name: "another server in the plugin's place", clients: "none", servers: `[{"name":"agentiscale","transport":{"command":"/x/other","args":[]}}]`,
			plugins: codexPluginOn, after: codexPluginOn, wantMissing: []string{"Codex"}},
		// None of these brings the plugin: a copy only when asked for.
		{name: "not connected by up", clients: "none", after: codexNoPlugin, wantMissing: []string{"Codex"}},
		{name: "connected by an entry", clients: "codex", servers: `[{"name":"agentiscale","transport":{"command":"/x/agentiscale","args":["mcp"]}}]`,
			after: codexNoPlugin, wantMissing: []string{"Codex"}},
		{name: "agentiscale not on PATH", clients: "codex", noClient: true, after: codexNoPlugin, wantMissing: []string{"Codex"}},
		// Connecting adds the plugin beside an entry that names the node's
		// directory, which would not follow the current node.
		{name: "pinned entry, the plugin did not install", clients: "codex", servers: "PINNED", after: codexNoPlugin, wantCopy: true},
		{name: "pinned entry, connecting brings the plugin", clients: "codex", servers: "PINNED", after: codexPluginOn},
		{name: "plugin turned off", clients: "codex", plugins: codexPluginOff, after: codexPluginOff, wantMissing: []string{"Codex"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clis := []string{"agentiscale"}
			if tc.noClient {
				clis = nil
			}
			_, codexDir := withSkillHome(t, clis...)
			if tc.servers == "" {
				tc.servers = "[]"
			}
			if tc.plugins == "" {
				tc.plugins = codexNoPlugin
			}
			if tc.servers == "PINNED" {
				tc.servers = `[{"name":"agentiscale-second","transport":{"command":"/x/agentiscale","args":["mcp","-data-dir","` + currentDataDir() + `"]}}]`
			}
			codexWithPlugins(t, tc.servers, tc.plugins, "", "")
			s := newSkillStep(ctx, tc.clients, currentDataDir())
			if got := s.missing(); !slices.Equal(got, tc.wantMissing) {
				t.Errorf("missing %v, want %v", got, tc.wantMissing)
			}
			codexWithPlugins(t, tc.servers, tc.after, "", "")
			if err := s.run(ctx, io.Discard); err != nil {
				t.Fatal(err)
			}
			if got := currentSkill(t, codexDir); got != tc.wantCopy {
				t.Errorf("copy %v, want %v", got, tc.wantCopy)
			}
		})
	}
}

// up decides on the skill before it makes the node current, and connects
// Codex after: when the plugin then does not install, Codex still gets the
// skill.
func TestSkillStepOnceTheNodeIsCurrent(t *testing.T) {
	ctx := context.Background()
	_, codexDir := withSkillHome(t, "agentiscale")
	calls := codexWithPlugins(t, "[]", codexNoPlugin, "exit 1", "")
	dataDir := filepath.Join(t.TempDir(), "node2")
	s := newSkillStep(ctx, "codex", dataDir)
	if got := s.missing(); !slices.Equal(got, []string{"Codex"}) {
		t.Errorf("missing %v for a node that is not current, want Codex", got)
	}
	if _, _, err := nodestate.UseNode(dataDir); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := nextSteps(ctx, &out, nil, "codex", config{dataDir: dataDir}, s); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(claudeCalls(t, calls), "plugin add") || !currentSkill(t, codexDir) {
		t.Errorf("copy %v; codex calls:\n%s\noutput:\n%s", currentSkill(t, codexDir), claudeCalls(t, calls), &out)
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
	withDefaultDataDir(t)
	root := t.TempDir()
	home = os.Getenv("HOME")
	bin := filepath.Join(root, "bin")
	write(t, filepath.Join(bin, "agentiscale"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(bin, "agentiscale"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	run := func(dir, name string, args ...string) string { t.Helper(); return runIn(t, dir, name, args...) }
	product := filepath.Join(root, "agentiscaled")
	catalog = filepath.Join(root, "agent-plugins")
	write(t, filepath.Join(home, ".gitconfig"), "[user]\n\tname = test\n\temail = test@example.com\n"+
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
		write(t, filepath.Join(product, f), string(b))
	}
	run(root, "git", "init", "-q", product)
	run(root, "git", "init", "-q", catalog)
	release = func(version string) {
		t.Helper()
		write(t, filepath.Join(product, "VERSION"), version)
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
		write(t, filepath.Join(catalog, ".claude-plugin", "marketplace.json"), entry)
		run(catalog, "git", "add", "-A")
		run(catalog, "git", "commit", "-q", "-m", version)
	}
	return home, catalog, release
}

// TestCodexPluginWithTheRealCLI installs, updates and uninstalls the
// plugin with a real Codex CLI, from a local marketplace (localMarketplace):
// AGENTISCALE_TEST_CODEX=$(command -v codex) go test ./internal/node -run TestCodexPluginWithTheRealCLI -v
func TestCodexPluginWithTheRealCLI(t *testing.T) {
	codex := os.Getenv("AGENTISCALE_TEST_CODEX")
	if codex == "" {
		t.Skip("set AGENTISCALE_TEST_CODEX to a codex binary")
	}
	home, catalog, release := localMarketplace(t)
	run := func(dir, name string, args ...string) { t.Helper(); runIn(t, dir, name, args...) }

	codexHome := filepath.Join(home, ".codex")
	before := "# my settings\nmodel = \"gpt-5\"\n"
	write(t, filepath.Join(codexHome, "config.toml"), before)
	t.Setenv("CODEX_HOME", codexHome)
	c := &codexClient{command: codex, home: codexHome}
	ctx, dir := context.Background(), currentDataDir()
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
	write(t, filepath.Join(catalog, ".claude-plugin", "marketplace.json"),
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
	if !c.bringsPlugin(ctx, dir) {
		t.Error("connecting is not expected to bring the plugin")
	}
	if out := connect(t, c, dir); !strings.Contains(out, "installed the agentiscale plugin") {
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
	if have, err := c.entries(ctx); err != nil || len(have) != 1 || have["agentiscale"].Plugin != agentiscalePluginID || have["agentiscale"].Disabled || !servesNode(have["agentiscale"], dir) {
		t.Errorf("entries %+v, %v", have, err)
	}

	old := ReleaseVersion
	t.Cleanup(func() { ReleaseVersion = old })
	ReleaseVersion = "0.35.0"
	release("0.35.0")
	if out := connect(t, c, dir); !strings.Contains(out, "updated the agentiscale plugin to 0.35.0") {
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
	ReleaseVersion = "0.36.0"
	release("0.36.0")
	if out := connect(t, c, dir); !strings.Contains(out, `has another server named "agentiscale"`) || !strings.Contains(out, "codex mcp add agentiscale-2 -- ") ||
		strings.Contains(out, "turned off") || !strings.Contains(out, "updated the agentiscale plugin to 0.36.0") {
		t.Errorf("connect with another node's server in the plugin's place:\n%s", out)
	}
	if got := installedVersion(); got != "0.36.0" {
		t.Errorf("behind another server, installed %s", got)
	}
	if _, err := c.run(ctx, "mcp", "add", "agentiscale", "--", "/x/agentiscale", "mcp"); err != nil {
		t.Fatal(err)
	}
	ReleaseVersion = "0.37.0"
	release("0.37.0")
	if out := connect(t, c, dir); !strings.Contains(out, "updated the agentiscale plugin to 0.37.0") || !strings.Contains(out, `as "agentiscale".`) || strings.Contains(out, "more than once") {
		t.Errorf("connect with an entry too:\n%s", out)
	}
	// One broken marketplace, whichever, fails codex plugin list for all.
	b, _ = os.ReadFile(filepath.Join(codexHome, "config.toml"))
	write(t, filepath.Join(codexHome, "config.toml"), string(b)+"\n[marketplaces.broken]\nsource_type = \"local\"\nsource = \"/nonexistent\"\n")
	if _, err := c.run(ctx, "plugin", "list", "--json"); err == nil {
		t.Error("codex plugin list works with a broken marketplace now")
	}
	var out bytes.Buffer
	disconnectClients(ctx, &out, []agentClient{c}, dir)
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
// whole, and compares what agentiscaled says with the servers Codex starts and
// the skills it loads. Another marketplace is broken throughout, which fails
// codex plugin list and must change nothing here:
// AGENTISCALE_TEST_CODEX=$(command -v codex) go test ./internal/node -run TestCodexPluginStatesWithTheRealCLI -v
func TestCodexPluginStatesWithTheRealCLI(t *testing.T) {
	codex := os.Getenv("AGENTISCALE_TEST_CODEX")
	if codex == "" {
		t.Skip("set AGENTISCALE_TEST_CODEX to a codex binary")
	}
	home, _, release := localMarketplace(t)
	release("0.34.0")
	ctx, dir := context.Background(), currentDataDir()
	codexHome := filepath.Join(home, ".codex")
	t.Setenv("CODEX_HOME", codexHome)
	c := &codexClient{command: codex, home: codexHome}
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	// Another marketplace serves the same plugin.
	alternate := filepath.Join(t.TempDir(), "alternate")
	runIn(t, home, "git", "clone", "-q", "https://github.com/whiteredhouse/agentiscaled.git", filepath.Join(alternate, "agentiscale"))
	write(t, filepath.Join(alternate, ".claude-plugin", "marketplace.json"),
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
	write(t, filepath.Join(alternate, "agentiscale", "mcp.json"), mcp(server("agentiscale"), server("alternate", "-data-dir", "/srv/alternate")))
	write(t, filepath.Join(alternate, "custom", "plugin.json"), `{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"custom","description":"x"}`)
	write(t, filepath.Join(alternate, "custom", "mcp.json"), mcp(server("agentiscale", "-data-dir", "/srv/custom"),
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

	// started tells whether Codex starts an agentiscale server for the node,
	// by its own account, and which other servers it has.
	started := func() (node bool, others []string) {
		t.Helper()
		b, err := c.run(ctx, "mcp", "list", "--json")
		if err != nil {
			t.Fatal(err)
		}
		var list []struct {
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
			if filepath.Base(s.Transport.Command) != "agentiscale" || !slices.Equal(s.Transport.Args, []string{"mcp"}) {
				others = append(others, fmt.Sprint(s))
			} else if s.Enabled {
				node = true
			}
		}
		return node, others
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
		"none":         "",
		"this node":    "command = \"/x/agentiscale\"\nargs = [\"mcp\"]\n",
		"turned off":   "command = \"/x/agentiscale\"\nargs = [\"mcp\"]\nenabled = false\n",
		"another node": "command = \"/x/agentiscale\"\nargs = [\"mcp\", \"-data-dir\", \"/srv/other\"]\n",
		"unrelated":    "command = \"/x/other\"\nargs = []\n",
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
			write(t, filepath.Join(codexHome, "config.toml"), config)
			if err := os.RemoveAll(cache); err != nil {
				t.Fatal(err)
			}
			runIn(t, home, "cp", "-R", saved, cache)

			was, others := started()
			state := clientState(ctx, c, dir)
			if says := strings.HasPrefix(state, "connected as") && !strings.Contains(state, "turned off"); says != was {
				t.Errorf("Codex starts the node's server: %t, but client list: %s", was, state)
			}
			// The skill may load twice, behind another server, but is never
			// taken for loaded when it is not.
			if has, loads := c.hasPlugin(ctx), loadsSkill(); has && !loads || loads && !has && serverName == "none" {
				t.Errorf("hasPlugin %t, but Codex loads its skill: %t", has, loads)
			}
			// Connecting connects, or says what is in the way, and never
			// takes the place of another server.
			out := connect(t, c, dir)
			byHand := regexp.MustCompile(`codex (mcp add agentiscale-\d+ -- .*)`).FindStringSubmatch(out)
			inTheWay := strings.Contains(out, "it is turned off") || byHand != nil
			now, othersNow := started()
			if now == inTheWay || strings.Contains(out, "could not") || was && !strings.Contains(out, "already connected") {
				t.Errorf("Codex starts the node's server before: %t, after: %t, but connect:\n%s", was, now, out)
			}
			if !slices.Equal(others, othersNow) {
				t.Errorf("connecting changed other servers from %v to %v:\n%s", others, othersNow, out)
			}
			if c.hasPlugin(ctx) && !loadsSkill() {
				t.Errorf("connected, hasPlugin, but Codex does not load its skill:\n%s", out)
			}
			if byHand != nil {
				// The step it prints connects, beside the other servers.
				if _, err := c.run(ctx, strings.Fields(byHand[1])...); err != nil {
					t.Fatal(err)
				}
				if now, othersNow := started(); !now || !slices.Equal(others, othersNow) {
					t.Errorf("after %q, Codex starts the node's server: %t, and others %v, before %v", byHand[0], now, othersNow, others)
				}
			}
			// Disconnecting stops the node's server, or says how to turn off
			// one that the owner's plugin brings, and leaves every other.
			var gone bytes.Buffer
			disconnectClients(ctx, &gone, []agentClient{c}, dir)
			still, othersNow := started()
			if step := regexp.MustCompile(`\[plugins\..*\]\n +enabled = false\n`).FindString(gone.String()); still != (step != "") {
				t.Errorf("Codex still starts the node's server: %t, after disconnect:\n%s", still, &gone)
			} else if still {
				config := runIn(t, home, "cat", filepath.Join(codexHome, "config.toml"))
				write(t, filepath.Join(codexHome, "config.toml"), config+"\n"+step)
				still, othersNow = started()
			}
			state = clientState(ctx, c, dir)
			if still || state != "not connected" && !strings.HasSuffix(state, "but turned off") || strings.Contains(gone.String(), "yourself") {
				t.Errorf("Codex still starts the node's server: %t, client list: %s, after disconnect:\n%s", still, state, &gone)
			}
			for _, o := range others {
				if !slices.Contains(othersNow, o) {
					t.Errorf("disconnecting stopped %s:\n%s", o, &gone)
				}
			}
			left := runIn(t, home, "cat", filepath.Join(codexHome, "config.toml"))
			if kept := strings.Contains(left, "[mcp_servers.agentiscale]"); kept != (serverName == "another node" || serverName == "unrelated") {
				t.Errorf("server %s kept: %t\n%s", serverName, kept, &gone)
			}
			if kept := strings.Contains(left, "@alternate"); kept != (otherName != "absent") {
				t.Errorf("the owner's plugin kept: %t\n%s", kept, &gone)
			}
			if strings.Contains(left, "agentiscale@whiteredhouse") {
				t.Errorf("the plugin agentiscaled installs is still there:\n%s", &gone)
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
