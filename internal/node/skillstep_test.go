package node

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/whiteredhouse/agentiscaled/skills"
)

// withSkillHome gives the test a home of its own, real skill targets in it,
// and a PATH with only the given agent CLIs on it.
func withSkillHome(t *testing.T, clis ...string) (claudeDir, codexDir string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	bin := t.TempDir()
	for _, name := range clis {
		write(t, filepath.Join(bin, name), "#!/bin/sh\n")
		if err := os.Chmod(filepath.Join(bin, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	old := skillTargets
	skillTargets = findSkillTargets
	t.Cleanup(func() { skillTargets = old })
	return filepath.Join(home, ".claude", "skills", "agentiscale"), filepath.Join(home, ".agents", "skills", "agentiscale")
}

func skillFile(dir string) string { return filepath.Join(dir, "SKILL.md") }

// staleSkill puts an old copy of the skill in dir, as an earlier
// agentiscaled installed it.
func staleSkill(t *testing.T, dir string) {
	t.Helper()
	staleSkillAs(t, dir, "old")
}

func currentSkill(t *testing.T, dir string) bool {
	t.Helper()
	b, err := os.ReadFile(skillFile(dir))
	return err == nil && bytes.Equal(b, skills.Agentiscale)
}

func TestSkillTargets(t *testing.T) {
	claudeDir, codexDir := withSkillHome(t, "claude")
	got := findSkillTargets()
	if len(got) != 1 || got[0].runtime != "claude" || got[0].dir != claudeDir || got[0].installed {
		t.Fatalf("only claude on PATH: %+v", got)
	}
	// An installed copy is a target whether or not its CLI is found.
	write(t, skillFile(codexDir), "old")
	got = findSkillTargets()
	if len(got) != 2 || got[1].runtime != "codex" || !got[1].installed {
		t.Fatalf("codex skill installed: %+v", got)
	}
}

func TestSkillStep(t *testing.T) {
	for _, tc := range []struct {
		name                string
		step                skillStep
		wantClaude, wantCdx bool // the skill current there after the step
		wantOut             string
	}{
		// Without an answer, only the installed copy is updated.
		{"update", skillStep{}, false, true, "Codex: updated"},
		{"install", skillStep{install: true}, true, true, "Claude Code: installed"},
		{"leave", skillStep{leave: true}, false, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claudeDir, codexDir := withSkillHome(t, "claude")
			staleSkill(t, codexDir)
			s := tc.step
			s.targets = skillTargets()
			var out bytes.Buffer
			s.run(&out)
			if currentSkill(t, claudeDir) != tc.wantClaude || currentSkill(t, codexDir) != tc.wantCdx {
				t.Errorf("claude current %v, codex current %v; want %v, %v\n%s", currentSkill(t, claudeDir), currentSkill(t, codexDir), tc.wantClaude, tc.wantCdx, &out)
			}
			if !strings.Contains(out.String(), tc.wantOut) || tc.wantOut == "" && out.Len() != 0 {
				t.Errorf("output %q, want %q", &out, tc.wantOut)
			}
		})
	}
	t.Run("hint", func(t *testing.T) {
		withSkillHome(t, "codex")
		s := skillStep{targets: skillTargets()}
		var out bytes.Buffer
		s.run(&out)
		if !strings.Contains(out.String(), "Teach Codex to call your other agents with 'agentiscale skill install codex'") {
			t.Errorf("no hint to install the skill: %q", &out)
		}
	})
	t.Run("no CLI found", func(t *testing.T) {
		claudeDir, codexDir := withSkillHome(t)
		s := skillStep{targets: skillTargets(), install: true}
		s.run(io.Discard)
		if !currentSkill(t, claudeDir) || !currentSkill(t, codexDir) {
			t.Error("-skill with no CLI found should install for both, as skill install does")
		}
	})
	t.Run("no CLI found, one copy", func(t *testing.T) {
		claudeDir, codexDir := withSkillHome(t)
		staleSkill(t, codexDir)
		s := skillStep{targets: skillTargets(), install: true}
		s.run(io.Discard)
		if !currentSkill(t, claudeDir) || !currentSkill(t, codexDir) {
			t.Error("an existing copy must not keep -skill from installing for both")
		}
	})
}

// up never writes through a link: a linked skill is managed elsewhere.
func TestSkillStepLeavesLinks(t *testing.T) {
	for _, tc := range []struct {
		name string
		link func(t *testing.T, codexDir, managed string)
	}{
		{"directory", func(t *testing.T, codexDir, managed string) {
			if err := os.MkdirAll(filepath.Dir(codexDir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(managed, codexDir); err != nil {
				t.Fatal(err)
			}
		}},
		{"file", func(t *testing.T, codexDir, managed string) {
			if err := os.MkdirAll(codexDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(skillFile(managed), skillFile(codexDir)); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, codexDir := withSkillHome(t, "codex")
			managed := t.TempDir()
			write(t, skillFile(managed), "managed")
			tc.link(t, codexDir, managed)
			for _, install := range []bool{false, true} {
				s := skillStep{targets: skillTargets(), install: install}
				var out bytes.Buffer
				s.run(&out)
				if b, _ := os.ReadFile(skillFile(managed)); string(b) != "managed" {
					t.Fatalf("install=%v wrote through the link:\n%s", install, &out)
				}
				if fi, err := os.Lstat(skillFile(codexDir)); tc.name == "file" && (err != nil || fi.Mode()&os.ModeSymlink == 0) {
					t.Fatalf("install=%v replaced the linked file", install)
				}
				if !strings.Contains(out.String(), "left it as it is") {
					t.Errorf("install=%v did not say it left the link: %q", install, &out)
				}
			}
		})
	}
}

// upWithInput runs `up` on a node that has joined, as if in a terminal
// that answers input, and returns what it printed.
func upWithInput(t *testing.T, dir, input string, args ...string) string {
	t.Helper()
	stdin, err := os.CreateTemp(t.TempDir(), "wizard-input")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdin.Close() })
	if _, err := stdin.WriteString(input); err != nil {
		t.Fatal(err)
	}
	if _, err := stdin.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	oldStdin, oldInteractive := os.Stdin, interactive
	os.Stdin, interactive = stdin, func() bool { return input != "" }
	t.Cleanup(func() { os.Stdin, interactive = oldStdin, oldInteractive })
	var out bytes.Buffer
	if err := RunUp(context.Background(), append([]string{"-foreground", "-clients", "none"}, args...), &out); err != nil {
		t.Fatalf("up %v: %v\n%s", args, err, &out)
	}
	return out.String()
}

func TestUpInstallsSkill(t *testing.T) {
	joined := func(t *testing.T) string {
		dir := defaultDataDir()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		mesh := newStandInMesh(t, "fine")
		pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
		writeSettings(t, dir, settings{Control: "https://control.test", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", PeerID: pid, NetworkID: "saved-network", MeshURL: mesh.srv.URL})
		return dir
	}
	t.Run("yes by default", func(t *testing.T) {
		claudeDir, codexDir := withSkillHome(t, "claude", "codex")
		dir := joined(t)
		// Enter at the skill, then no agent offered.
		out := upWithInput(t, dir, "\nn\n")
		if !strings.Contains(out, "Install the agentiscale skill for Claude Code and Codex") {
			t.Errorf("did not ask:\n%s", out)
		}
		if !currentSkill(t, claudeDir) || !currentSkill(t, codexDir) {
			t.Errorf("skill not installed:\n%s", out)
		}
		// Installed everywhere, a later up asks nothing about it.
		if out := upWithInput(t, dir, "n\n"); strings.Contains(out, "Install the agentiscale skill") {
			t.Errorf("asked again with the skill installed:\n%s", out)
		}
	})
	t.Run("no is kept", func(t *testing.T) {
		claudeDir, _ := withSkillHome(t, "claude")
		dir := joined(t)
		upWithInput(t, dir, "n\nn\n")
		if s, _ := loadSettings(dir); !s.NoSkill || currentSkill(t, claudeDir) {
			t.Fatalf("no to the skill: saved no_skill=%v, installed %v", s.NoSkill, currentSkill(t, claudeDir))
		}
		if out := upWithInput(t, dir, "n\n"); strings.Contains(out, "Install the agentiscale skill") {
			t.Errorf("asked again after a no:\n%s", out)
		}
		// -skill installs it and forgets the no.
		upWithInput(t, dir, "", "-skill")
		if s, _ := loadSettings(dir); s.NoSkill || !currentSkill(t, claudeDir) {
			t.Fatalf("-skill: saved no_skill=%v, installed %v", s.NoSkill, currentSkill(t, claudeDir))
		}
	})
	t.Run("without a terminal", func(t *testing.T) {
		claudeDir, codexDir := withSkillHome(t, "claude", "codex")
		dir := joined(t)
		staleSkill(t, codexDir)
		out := upWithInput(t, dir, "")
		if currentSkill(t, claudeDir) || !currentSkill(t, codexDir) {
			t.Errorf("without a terminal up should only update the installed copy:\n%s", out)
		}
		staleSkill(t, codexDir)
		upWithInput(t, dir, "", "-skill=false")
		if b, _ := os.ReadFile(skillFile(codexDir)); string(b) != "old" {
			t.Error("-skill=false changed the installed copy")
		}
		// -skill=false is for that run only: a later up in a terminal
		// still asks.
		if s, _ := loadSettings(dir); s.NoSkill {
			t.Error("-skill=false saved a no")
		}
		if out := upWithInput(t, dir, "n\nn\n"); !strings.Contains(out, "Install the agentiscale skill for Claude Code, so that it knows") {
			t.Errorf("no question after -skill=false:\n%s", out)
		}
	})
}

// up updates only copies agentiscaled installed, and never writes through a
// link anywhere on the way to them.
func TestSkillStepLeavesWhatItDidNotInstall(t *testing.T) {
	untouched := func(t *testing.T, s skillStep, files ...string) string {
		t.Helper()
		var out bytes.Buffer
		s.run(&out)
		for _, f := range files {
			if b, _ := os.ReadFile(f); string(b) != "managed" {
				t.Errorf("install=%v changed %s:\n%s", s.install, f, &out)
			}
		}
		return out.String()
	}
	t.Run("copy without the marker", func(t *testing.T) {
		_, codexDir := withSkillHome(t, "codex")
		write(t, skillFile(codexDir), "managed")
		for _, install := range []bool{false, true} {
			out := untouched(t, skillStep{targets: skillTargets(), install: install}, skillFile(codexDir))
			if !strings.Contains(out, "was not installed by agentiscaled; left it as it is") {
				t.Errorf("did not say it left the copy: %q", out)
			}
		}
	})
	t.Run("linked skills directory", func(t *testing.T) {
		// A copy someone else installed is left alone wherever it is;
		// one agentiscaled installed is its to update, also through a
		// link above it, such as to the owner's dotfiles.
		_, codexDir := withSkillHome(t, "codex")
		managed := t.TempDir()
		write(t, skillFile(filepath.Join(managed, "agentiscale")), "managed")
		if err := os.MkdirAll(filepath.Dir(filepath.Dir(codexDir)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(managed, filepath.Dir(codexDir)); err != nil {
			t.Fatal(err)
		}
		for _, install := range []bool{false, true} {
			untouched(t, skillStep{targets: skillTargets(), install: install}, skillFile(filepath.Join(managed, "agentiscale")))
		}
		staleSkill(t, filepath.Join(managed, "agentiscale"))
		(&skillStep{targets: skillTargets()}).run(io.Discard)
		if !currentSkill(t, filepath.Join(managed, "agentiscale")) {
			t.Error("a marked copy behind a linked skills directory was not updated")
		}
	})
	t.Run("copy written after the targets were found", func(t *testing.T) {
		_, codexDir := withSkillHome(t, "codex")
		s := skillStep{targets: skillTargets(), install: true}
		write(t, skillFile(codexDir), "managed")
		out := untouched(t, s, skillFile(codexDir))
		if !strings.Contains(out, "was not installed by agentiscaled") {
			t.Errorf("did not say it left the copy: %q", out)
		}
		if _, err := os.Stat(filepath.Join(codexDir, ".agentiscaled")); err == nil {
			t.Error("marked another installer's copy as its own")
		}
	})
	t.Run("one copy shared by a link", func(t *testing.T) {
		// As skill installers lay it out: the copy in ~/.agents/skills,
		// linked from ~/.claude/skills.
		claudeDir, codexDir := withSkillHome(t, "claude", "codex")
		write(t, skillFile(codexDir), "managed")
		if err := os.MkdirAll(filepath.Dir(claudeDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(codexDir, claudeDir); err != nil {
			t.Fatal(err)
		}
		for _, install := range []bool{false, true} {
			untouched(t, skillStep{targets: skillTargets(), install: install}, skillFile(codexDir))
		}
	})
}

// staleSkillAs puts a copy that agentiscaled installed in dir, with the
// given SKILL.md.
func staleSkillAs(t *testing.T, dir, text string) {
	t.Helper()
	write(t, skillFile(dir), text)
	write(t, filepath.Join(dir, ".agentiscaled"), "")
}

// withClaudePlugins puts a claude on PATH whose `plugin list --json`
// prints plugins.
func withClaudePlugins(t *testing.T, plugins string) {
	t.Helper()
	bin := filepath.SplitList(os.Getenv("PATH"))[0]
	// Builtins only: PATH holds nothing else.
	script := "#!/bin/sh\nif [ \"$*\" = 'plugin list --json' ]; then printf '%s\\n' '" + plugins + "'; fi\n"
	write(t, filepath.Join(bin, "claude"), script)
	if err := os.Chmod(filepath.Join(bin, "claude"), 0o700); err != nil {
		t.Fatal(err)
	}
}

// Where Claude Code has the agentiscale plugin, the plugin brings the
// skill: up neither offers nor installs a copy for it.
func TestSkillStepWithPlugin(t *testing.T) {
	const enabled = `[{"id":"agentiscale@whiteredhouse","version":"0.33.0","scope":"user","enabled":true}]`
	t.Run("no copy offered or installed", func(t *testing.T) {
		claudeDir, codexDir := withSkillHome(t, "codex")
		withClaudePlugins(t, enabled)
		s := skillStep{targets: skillTargets()}
		if got := s.missing(); !slices.Equal(got, []string{"Codex"}) {
			t.Errorf("missing %v, want only Codex", got)
		}
		var out bytes.Buffer
		s.run(&out)
		if !strings.Contains(out.String(), "'agentiscale skill install codex'") || strings.Contains(out.String(), "Claude Code") {
			t.Errorf("hint should name Codex only: %q", &out)
		}
		s.install = true
		out.Reset()
		s.run(&out)
		if currentSkill(t, claudeDir) || !currentSkill(t, codexDir) {
			t.Errorf("-skill with the plugin: claude current %v, codex current %v\n%s", currentSkill(t, claudeDir), currentSkill(t, codexDir), &out)
		}
	})
	t.Run("plugin only", func(t *testing.T) {
		withSkillHome(t)
		withClaudePlugins(t, enabled)
		s := skillStep{targets: skillTargets()}
		var out bytes.Buffer
		s.run(&out)
		if len(s.missing()) != 0 || out.Len() != 0 {
			t.Errorf("missing %v, output %q; want nothing to do", s.missing(), &out)
		}
	})
	t.Run("synced from claude.ai", func(t *testing.T) {
		// A plugin turned on for the claude.ai account loads in Claude
		// Code as agentiscale@synced, with no install record.
		withSkillHome(t)
		withClaudePlugins(t, `[{"id":"agentiscale@synced","enabled":true}]`)
		if s := (skillStep{targets: skillTargets()}); len(s.missing()) != 0 {
			t.Errorf("missing %v; a synced plugin brings the skill", s.missing())
		}
	})
	t.Run("copy kept current, owner told", func(t *testing.T) {
		claudeDir, _ := withSkillHome(t)
		withClaudePlugins(t, enabled)
		staleSkill(t, claudeDir)
		s := skillStep{targets: skillTargets()}
		var out bytes.Buffer
		s.run(&out)
		if !currentSkill(t, claudeDir) {
			t.Errorf("the copy agentiscaled installed was not updated:\n%s", &out)
		}
		if !strings.Contains(out.String(), "Claude Code also has the agentiscale plugin") || !strings.Contains(out.String(), "Remove ~/.claude/skills/agentiscale") {
			t.Errorf("did not say the skill loads twice: %q", &out)
		}
	})
	for _, tc := range []struct{ name, plugins string }{
		{"turned off", `[{"id":"agentiscale@whiteredhouse","scope":"user","enabled":false}]`},
		{"project scope", `[{"id":"agentiscale@whiteredhouse","scope":"project","enabled":true}]`},
		{"local scope", `[{"id":"agentiscale@whiteredhouse","scope":"local","enabled":true}]`},
		{"another plugin", `[{"id":"agentiscale-extra@other","scope":"user","enabled":true}]`},
		{"not JSON", `Unknown command: plugin`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claudeDir, _ := withSkillHome(t)
			withClaudePlugins(t, tc.plugins)
			s := skillStep{targets: skillTargets(), install: true}
			if got := s.missing(); !slices.Equal(got, []string{"Claude Code"}) {
				t.Errorf("missing %v, want Claude Code", got)
			}
			s.run(io.Discard)
			if !currentSkill(t, claudeDir) {
				t.Error("-skill did not install the copy")
			}
		})
	}
}

// claudeWithPlugins puts a claude on PATH whose plugin list prints the plugins it
// has, list at first. Its plugin install and plugin update run install and
// update, shell lines that may write the new list with have '<json>' or
// fail. It returns the file each call's arguments are written to.
func claudeWithPlugins(t *testing.T, list, install, update string) string {
	t.Helper()
	dir := t.TempDir()
	state, calls, config := filepath.Join(dir, "plugins"), filepath.Join(dir, "calls"), filepath.Join(dir, "config")
	if list != "" {
		write(t, state, list+"\n")
	}
	// Builtins only: PATH holds nothing else.
	script := "#!/bin/sh\n" +
		"have() { printf '%s\\n' \"$1\" > '" + state + "'; }\n" +
		// Join the arguments first: bash applies ${*#...} to each one.
		"configured() { a=\"$*\"; printf '{\"inputs\":{\"data_dir\":\"%s\"}}\\n' \"${a#*--config data_dir=}\" > '" + config + "'; }\n" +
		"printf '%s\\n' \"$*\" >> '" + calls + "'\n" +
		"case \"$*\" in\n" +
		"'plugin list --json') if [ -f '" + state + "' ]; then read -r l < '" + state + "'; printf '%s\\n' \"$l\"; else printf '[]\\n'; fi ;;\n" +
		"'plugin install agentiscale@whiteredhouse --scope user'*) " + install + " ;;\n" +
		"'plugin configure agentiscale@whiteredhouse --json') if [ -f '" + config + "' ]; then read -r l < '" + config + "'; printf '%s\\n' \"$l\"; else printf '{\"inputs\":{}}\\n'; fi ;;\n" +
		"'plugin update agentiscale@whiteredhouse --scope user') " + update + " ;;\n" +
		"esac\n"
	bin := filepath.SplitList(os.Getenv("PATH"))[0]
	write(t, filepath.Join(bin, "claude"), script)
	if err := os.Chmod(filepath.Join(bin, "claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	return calls
}

func claudeCalls(t *testing.T, calls string) string {
	t.Helper()
	b, _ := os.ReadFile(calls)
	return string(b)
}

// With the node in the default data directory, up installs the plugin for
// Claude Code in place of a copy of the skill.
func TestSkillStepInstallsPlugin(t *testing.T) {
	const installed = `[{"id":"agentiscale@whiteredhouse","version":"0.33.0","scope":"user","enabled":true}]`
	t.Run("plugin", func(t *testing.T) {
		claudeDir, codexDir := withSkillHome(t, "codex")
		calls := claudeWithPlugins(t, "", "have '"+installed+"'", "")
		s := skillStep{targets: skillTargets(), install: true, dataDir: defaultDataDir()}
		var out bytes.Buffer
		s.run(&out)
		if currentSkill(t, claudeDir) || !currentSkill(t, codexDir) {
			t.Errorf("claude copy %v, codex copy %v; want the plugin for Claude Code and a copy for Codex\n%s", currentSkill(t, claudeDir), currentSkill(t, codexDir), &out)
		}
		if got := claudeCalls(t, calls); !strings.Contains(got, "plugin marketplace add whiteredhouse/agent-plugins\nplugin install agentiscale@whiteredhouse --scope user\n") {
			t.Errorf("claude calls:\n%s", got)
		}
		if !strings.Contains(out.String(), "Claude Code: installed the agentiscale plugin") {
			t.Errorf("output %q", &out)
		}
	})
	t.Run("clients none", func(t *testing.T) {
		// -clients none keeps MCP servers out, the plugin's too.
		claudeDir, _ := withSkillHome(t)
		calls := claudeWithPlugins(t, "", "have '"+installed+"'", "")
		s := newSkillStep("none", defaultDataDir())
		s.install = true
		var out bytes.Buffer
		s.run(&out)
		if !currentSkill(t, claudeDir) {
			t.Errorf("no copy of the skill with -clients none:\n%s", &out)
		}
		if got := claudeCalls(t, calls); strings.Contains(got, "plugin install") {
			t.Errorf("plugin installed with -clients none:\n%s", got)
		}
		if s := newSkillStep(clientsAuto, defaultDataDir()); s.dataDir == "" {
			t.Error("no plugin with the default clients")
		}
	})
	t.Run("install fails", func(t *testing.T) {
		claudeDir, _ := withSkillHome(t)
		claudeWithPlugins(t, "", "printf 'no network\\n' >&2; exit 1", "")
		s := skillStep{targets: skillTargets(), install: true, dataDir: defaultDataDir()}
		var out bytes.Buffer
		s.run(&out)
		if !currentSkill(t, claudeDir) {
			t.Errorf("no copy after the plugin failed:\n%s", &out)
		}
		if !strings.Contains(out.String(), "did not install") || !strings.Contains(out.String(), "no network") {
			t.Errorf("did not say why the plugin did not install: %q", &out)
		}
	})
	t.Run("installed but not listed", func(t *testing.T) {
		claudeDir, _ := withSkillHome(t)
		claudeWithPlugins(t, "", ":", "")
		s := skillStep{targets: skillTargets(), install: true, dataDir: defaultDataDir()}
		s.run(io.Discard)
		if !currentSkill(t, claudeDir) {
			t.Error("no copy when the plugin does not show up")
		}
	})
	t.Run("node in another data directory", func(t *testing.T) {
		// The plugin's data_dir setting names the node for its server.
		claudeDir, _ := withSkillHome(t)
		calls := claudeWithPlugins(t, "", "have '"+installed+"'; configured \"$@\"", "")
		dir := filepath.Join(t.TempDir(), "node two")
		s := skillStep{targets: skillTargets(), install: true, dataDir: dir}
		var out bytes.Buffer
		s.run(&out)
		if currentSkill(t, claudeDir) || !strings.Contains(claudeCalls(t, calls), "plugin install agentiscale@whiteredhouse --scope user --config data_dir="+dir+"\n") {
			t.Errorf("copy %v; calls:\n%s\n%s", currentSkill(t, claudeDir), claudeCalls(t, calls), &out)
		}
	})
	t.Run("plugin without the data_dir setting", func(t *testing.T) {
		// A plugin version from before the setting would reach the
		// default node: up takes it out again and installs a copy.
		claudeDir, _ := withSkillHome(t)
		calls := claudeWithPlugins(t, "", "have '"+installed+"'", "")
		s := skillStep{targets: skillTargets(), install: true, dataDir: filepath.Join(t.TempDir(), "node two")}
		var out bytes.Buffer
		s.run(&out)
		if !currentSkill(t, claudeDir) || !strings.Contains(claudeCalls(t, calls), "plugin uninstall agentiscale@whiteredhouse --scope user\n") {
			t.Errorf("copy %v; calls:\n%s\n%s", currentSkill(t, claudeDir), claudeCalls(t, calls), &out)
		}
		if !strings.Contains(out.String(), "cannot reach a node outside the default data directory") {
			t.Errorf("did not say why: %q", &out)
		}
	})
	t.Run("node in the default data directory", func(t *testing.T) {
		withSkillHome(t)
		calls := claudeWithPlugins(t, "", "have '"+installed+"'", "")
		s := skillStep{targets: skillTargets(), install: true, dataDir: defaultDataDir()}
		s.run(io.Discard)
		if got := claudeCalls(t, calls); strings.Contains(got, "--config") || strings.Contains(got, "uninstall") {
			t.Errorf("the default node needs no setting; calls:\n%s", got)
		}
	})
	t.Run("no data directory", func(t *testing.T) {
		claudeDir, _ := withSkillHome(t)
		calls := claudeWithPlugins(t, "", "have '"+installed+"'", "")
		s := skillStep{targets: skillTargets(), install: true}
		s.run(io.Discard)
		if !currentSkill(t, claudeDir) || strings.Contains(claudeCalls(t, calls), "install") {
			t.Errorf("calls:\n%s", claudeCalls(t, calls))
		}
	})
	t.Run("copy already there", func(t *testing.T) {
		claudeDir, _ := withSkillHome(t)
		calls := claudeWithPlugins(t, "", "have '"+installed+"'", "")
		staleSkill(t, claudeDir)
		s := skillStep{targets: skillTargets(), install: true, dataDir: defaultDataDir()}
		s.run(io.Discard)
		if !currentSkill(t, claudeDir) || strings.Contains(claudeCalls(t, calls), "install") {
			t.Errorf("an owner with a copy keeps it, current; calls:\n%s", claudeCalls(t, calls))
		}
	})
	t.Run("offer", func(t *testing.T) {
		withSkillHome(t, "codex")
		claudeWithPlugins(t, "", "", "")
		for _, plugin := range []bool{false, true} {
			s := skillStep{targets: skillTargets(), dataDir: map[bool]string{true: defaultDataDir()}[plugin]}
			var out bytes.Buffer
			yes, err := s.offer(&wizard{in: bufio.NewReader(strings.NewReader("\n")), out: &out})
			if err != nil || !yes {
				t.Fatalf("offer: %v, %v", yes, err)
			}
			if !strings.Contains(out.String(), "Install the agentiscale skill for Claude Code and Codex") {
				t.Errorf("plugin=%v: %q", plugin, &out)
			}
			if strings.Contains(out.String(), "agentiscale MCP server") != plugin {
				t.Errorf("plugin=%v: the offer should name the plugin's MCP server only when it installs the plugin: %q", plugin, &out)
			}
		}
	})
}

// up keeps the plugin at its own version, as it keeps its copies of the
// skill.
func TestSkillStepUpdatesPlugin(t *testing.T) {
	plugin := func(id, version string) string {
		return `[{"id":"` + id + `","version":"` + version + `","scope":"user","enabled":true}]`
	}
	old := ReleaseVersion
	t.Cleanup(func() { ReleaseVersion = old })
	for _, tc := range []struct {
		name, release, list, update string
		wantCalls, wantOut          string
	}{
		{"older", "0.34.0", plugin("agentiscale@whiteredhouse", "0.33.0"), "have '" + plugin("agentiscale@whiteredhouse", "0.34.0") + "'",
			"plugin marketplace update whiteredhouse\nplugin update agentiscale@whiteredhouse --scope user\n", "updated the agentiscale plugin to 0.34.0"},
		{"not in the marketplace yet", "0.34.0", plugin("agentiscale@whiteredhouse", "0.33.0"), ":",
			"plugin update", "does not offer a newer one yet"},
		{"update fails", "0.34.0", plugin("agentiscale@whiteredhouse", "0.33.0"), "exit 1",
			"plugin update", "did not update"},
		{"gone after the update", "0.34.0", plugin("agentiscale@whiteredhouse", "0.33.0"), "have '[]'",
			"plugin update", "no longer shows it enabled"},
		{"current", "0.33.0", plugin("agentiscale@whiteredhouse", "0.33.0"), "", "", ""},
		{"newer", "0.32.0", plugin("agentiscale@whiteredhouse", "0.33.0"), "", "", ""},
		{"dev build", "dev", plugin("agentiscale@whiteredhouse", "0.33.0"), "", "", ""},
		{"synced", "0.34.0", plugin("agentiscale@synced", "0.33.0"), "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withSkillHome(t)
			calls := claudeWithPlugins(t, tc.list, "", tc.update)
			ReleaseVersion = tc.release
			s := skillStep{targets: skillTargets(), dataDir: defaultDataDir()}
			var out bytes.Buffer
			s.run(&out)
			got := strings.TrimPrefix(claudeCalls(t, calls), "plugin list --json\n")
			if tc.wantCalls == "" && strings.Contains(got, "update") || !strings.Contains(got, tc.wantCalls) {
				t.Errorf("claude calls:\n%s\nwant %q", got, tc.wantCalls)
			}
			if !strings.Contains(out.String(), tc.wantOut) || tc.wantOut == "" && out.Len() != 0 {
				t.Errorf("output %q, want %q", &out, tc.wantOut)
			}
		})
	}
}
