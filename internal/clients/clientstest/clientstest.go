// Package clientstest has stand-ins for the agent clients' own commands, for
// the tests of package clients and of what uses it.
package clientstest

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Home gives the test a home of its own and a PATH with only the named
// commands on it, which do nothing.
func Home(t *testing.T, commands ...string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("PATH", t.TempDir())
	for _, name := range commands {
		command(t, name, "#!/bin/sh\n")
	}
}

// command puts the command name, script, in the directory that PATH starts
// with.
func command(t *testing.T, name, script string) {
	t.Helper()
	WriteExecutable(t, filepath.Join(filepath.SplitList(os.Getenv("PATH"))[0], name), script)
}

// WriteExecutable writes script to path, to be run.
func WriteExecutable(t *testing.T, path, script string) {
	t.Helper()
	Write(t, path, script)
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

// Write writes a file, which may be run next: another test's child process
// must not hold it open for writing then (go.dev/issue/22315).
func Write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Claude puts a claude on PATH whose plugin list prints the plugins it
// has, list at first. Its plugin install and plugin update run install and
// update, shell lines that may write the new list with have '<json>' or
// fail. It returns the file each call's arguments are written to.
func Claude(t *testing.T, list, install, update string) string {
	t.Helper()
	dir := t.TempDir()
	state, calls := filepath.Join(dir, "plugins"), filepath.Join(dir, "calls")
	if list != "" {
		Write(t, state, list+"\n")
	}
	// Builtins only: PATH holds nothing else.
	script := "#!/bin/sh\n" +
		"have() { printf '%s\\n' \"$1\" > '" + state + "'; }\n" +
		"printf '%s\\n' \"$*\" >> '" + calls + "'\n" +
		"case \"$*\" in\n" +
		"'plugin list --json') if [ -f '" + state + "' ]; then read -r l < '" + state + "'; printf '%s\\n' \"$l\"; else printf '[]\\n'; fi ;;\n" +
		"'plugin install agentiscale@whiteredhouse --scope user') " + install + " ;;\n" +
		"'plugin update agentiscale@whiteredhouse --scope user') " + update + " ;;\n" +
		"'plugin uninstall agentiscale@whiteredhouse --scope user') have '[]' ;;\n" +
		"esac\n"
	command(t, "claude", script)
	return calls
}

func Calls(t *testing.T, calls string) string {
	t.Helper()
	b, _ := os.ReadFile(calls)
	return string(b)
}

// config.toml, in one line, of a Codex with whiteredhouse's plugin, with it
// turned off, and without it.
const (
	CodexPluginOn  = `plugins."agentiscale@whiteredhouse".enabled = true`
	CodexPluginOff = `plugins."agentiscale@whiteredhouse".enabled = false`
	CodexNoPlugin  = `# no plugins`
)

// Codex puts a codex on PATH with servers, as `codex mcp list
// --json` lists them, in its configuration, and config as its config.toml,
// which says its plugins. Like Codex, it lists the plugin's server too, unless
// servers has one of the name; its mcp remove succeeds for a server that is
// not in the configuration; and it cannot list the plugins of all
// marketplaces, as when one is broken. Its plugin add and plugin marketplace
// upgrade run add and upgrade, shell lines that may write a new config.toml
// with have '<line>', set the marketplace's release, 0.34.0 at first, with
// release <version>, or fail. It returns the file each call that changes
// something is written to.
func Codex(t *testing.T, servers, config, add, upgrade string) string {
	t.Helper()
	dir, home := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	state, own, ref, calls := filepath.Join(home, "config.toml"), filepath.Join(dir, "servers"), filepath.Join(dir, "release"), filepath.Join(dir, "calls")
	Write(t, state, config+"\n")
	Write(t, own, strings.TrimSuffix(strings.TrimPrefix(servers, "["), "]")+"\n")
	Write(t, ref, "0.34.0\n")
	Write(t, filepath.Join(home, "plugins", "cache", "whiteredhouse", "agentiscale", "1.0.0", "plugin.json"), "{}")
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
	command(t, "codex", script)
	return calls
}
