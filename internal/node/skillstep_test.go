package node

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
	old, oldCLI := skillTargets, claudeCLI
	skillTargets = findSkillTargets
	claudeCLI = func() string {
		path, _ := exec.LookPath("claude")
		return path
	}
	t.Cleanup(func() { skillTargets, claudeCLI = old, oldCLI })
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
	got := findSkillTargets(context.Background())
	if len(got) != 1 || got[0].runtime != "claude" || got[0].dir != claudeDir || got[0].installed {
		t.Fatalf("only claude on PATH: %+v", got)
	}
	// An installed copy is a target whether or not its CLI is found.
	write(t, skillFile(codexDir), "old")
	got = findSkillTargets(context.Background())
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
			s.targets = skillTargets(context.Background())
			var out bytes.Buffer
			s.run(context.Background(), &out)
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
		s := skillStep{targets: skillTargets(context.Background())}
		var out bytes.Buffer
		s.run(context.Background(), &out)
		if !strings.Contains(out.String(), "Teach Codex to call your other agents with 'agentiscale skill install codex'") {
			t.Errorf("no hint to install the skill: %q", &out)
		}
	})
	t.Run("no CLI found", func(t *testing.T) {
		claudeDir, codexDir := withSkillHome(t)
		s := skillStep{targets: skillTargets(context.Background()), install: true}
		s.run(context.Background(), io.Discard)
		if !currentSkill(t, claudeDir) || !currentSkill(t, codexDir) {
			t.Error("-skill with no CLI found should install for both, as skill install does")
		}
	})
	t.Run("no CLI found, one copy", func(t *testing.T) {
		claudeDir, codexDir := withSkillHome(t)
		staleSkill(t, codexDir)
		s := skillStep{targets: skillTargets(context.Background()), install: true}
		s.run(context.Background(), io.Discard)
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
				s := skillStep{targets: skillTargets(context.Background()), install: install}
				var out bytes.Buffer
				s.run(context.Background(), &out)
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
		s.run(context.Background(), &out)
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
			out := untouched(t, skillStep{targets: skillTargets(context.Background()), install: install}, skillFile(codexDir))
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
			untouched(t, skillStep{targets: skillTargets(context.Background()), install: install}, skillFile(filepath.Join(managed, "agentiscale")))
		}
		staleSkill(t, filepath.Join(managed, "agentiscale"))
		(&skillStep{targets: skillTargets(context.Background())}).run(context.Background(), io.Discard)
		if !currentSkill(t, filepath.Join(managed, "agentiscale")) {
			t.Error("a marked copy behind a linked skills directory was not updated")
		}
	})
	t.Run("copy written after the targets were found", func(t *testing.T) {
		_, codexDir := withSkillHome(t, "codex")
		s := skillStep{targets: skillTargets(context.Background()), install: true}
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
			untouched(t, skillStep{targets: skillTargets(context.Background()), install: install}, skillFile(codexDir))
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
		s := skillStep{targets: skillTargets(context.Background())}
		if got := s.missing(); !slices.Equal(got, []string{"Codex"}) {
			t.Errorf("missing %v, want only Codex", got)
		}
		var out bytes.Buffer
		s.run(context.Background(), &out)
		if !strings.Contains(out.String(), "'agentiscale skill install codex'") || strings.Contains(out.String(), "Claude Code") {
			t.Errorf("hint should name Codex only: %q", &out)
		}
		s.install = true
		out.Reset()
		s.run(context.Background(), &out)
		if currentSkill(t, claudeDir) || !currentSkill(t, codexDir) {
			t.Errorf("-skill with the plugin: claude current %v, codex current %v\n%s", currentSkill(t, claudeDir), currentSkill(t, codexDir), &out)
		}
	})
	t.Run("plugin only", func(t *testing.T) {
		withSkillHome(t)
		withClaudePlugins(t, enabled)
		s := skillStep{targets: skillTargets(context.Background())}
		var out bytes.Buffer
		s.run(context.Background(), &out)
		if len(s.missing()) != 0 || out.Len() != 0 {
			t.Errorf("missing %v, output %q; want nothing to do", s.missing(), &out)
		}
	})
	t.Run("synced from claude.ai", func(t *testing.T) {
		// A plugin turned on for the claude.ai account loads in Claude
		// Code as agentiscale@synced, with no install record.
		withSkillHome(t)
		withClaudePlugins(t, `[{"id":"agentiscale@synced","enabled":true}]`)
		if s := (skillStep{targets: skillTargets(context.Background())}); len(s.missing()) != 0 {
			t.Errorf("missing %v; a synced plugin brings the skill", s.missing())
		}
	})
	t.Run("copy kept current, owner told", func(t *testing.T) {
		claudeDir, _ := withSkillHome(t)
		withClaudePlugins(t, enabled)
		staleSkill(t, claudeDir)
		s := skillStep{targets: skillTargets(context.Background())}
		var out bytes.Buffer
		s.run(context.Background(), &out)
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
			s := skillStep{targets: skillTargets(context.Background()), install: true}
			if got := s.missing(); !slices.Equal(got, []string{"Claude Code"}) {
				t.Errorf("missing %v, want Claude Code", got)
			}
			s.run(context.Background(), io.Discard)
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
	state, calls := filepath.Join(dir, "plugins"), filepath.Join(dir, "calls")
	if list != "" {
		write(t, state, list+"\n")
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

// Claude Code is an agent client like the others: connecting it installs
// the agentiscale plugin, client list shows it, and disconnecting
// uninstalls it.
func TestClaudeCodeClient(t *testing.T) {
	const installed = `[{"id":"agentiscale@whiteredhouse","version":"0.33.0","scope":"user","enabled":true}]`
	const exe = "/usr/local/bin/agentiscale"
	ctx := context.Background()
	t.Run("connect installs the plugin", func(t *testing.T) {
		withSkillHome(t, "agentiscale")
		calls := claudeWithPlugins(t, "", "have '"+installed+"'", "")
		var out bytes.Buffer
		connectClients(ctx, &out, nil, selectClients("claude"), exe, currentDataDir())
		if got := claudeCalls(t, calls); !strings.Contains(got, "plugin marketplace add whiteredhouse/agent-plugins\nplugin install agentiscale@whiteredhouse --scope user\n") {
			t.Errorf("claude calls:\n%s", got)
		}
		if !strings.Contains(out.String(), "Claude Code: installed the agentiscale plugin") {
			t.Errorf("output %q", &out)
		}
		if got := clientState(ctx, newClaudeCode(), currentDataDir()); got != `connected as "agentiscale@whiteredhouse"` {
			t.Errorf("client list: %s", got)
		}
	})
	t.Run("install fails", func(t *testing.T) {
		withSkillHome(t, "agentiscale")
		claudeWithPlugins(t, "", "printf 'no network\\n' >&2; exit 1", "")
		var out bytes.Buffer
		connectClients(ctx, &out, nil, selectClients("claude"), exe, currentDataDir())
		if !strings.Contains(out.String(), "no network") || !strings.Contains(out.String(), "claude plugin install agentiscale@whiteredhouse --scope user") {
			t.Errorf("did not say why, and how to connect by hand: %q", &out)
		}
	})
	t.Run("installed but not listed", func(t *testing.T) {
		withSkillHome(t, "agentiscale")
		claudeWithPlugins(t, "", ":", "")
		var out bytes.Buffer
		connectClients(ctx, &out, nil, selectClients("claude"), exe, currentDataDir())
		if !strings.Contains(out.String(), "does not show it after the install") {
			t.Errorf("output %q", &out)
		}
	})
	t.Run("node that is not current", func(t *testing.T) {
		// The plugin is the current node's.
		withSkillHome(t, "agentiscale")
		calls := claudeWithPlugins(t, "", "have '"+installed+"'", "")
		var out bytes.Buffer
		connectClients(ctx, &out, nil, selectClients("claude"), exe, filepath.Join(t.TempDir(), "node two"))
		if got := claudeCalls(t, calls); strings.Contains(got, "install") {
			t.Errorf("plugin installed for a node that is not current:\n%s", got)
		}
		if !strings.Contains(out.String(), "once installed for the current node, reaches this one too") {
			t.Errorf("output %q", &out)
		}
	})
	t.Run("already connected", func(t *testing.T) {
		withSkillHome(t, "agentiscale")
		calls := claudeWithPlugins(t, installed, "", "")
		var out bytes.Buffer
		connectClients(ctx, &out, nil, selectClients("claude"), exe, currentDataDir())
		if got := claudeCalls(t, calls); strings.Contains(got, "install") || !strings.Contains(out.String(), `already connected to this node as "agentiscale@whiteredhouse"`) {
			t.Errorf("calls:\n%s\noutput %q", got, &out)
		}
	})
	t.Run("disconnect uninstalls", func(t *testing.T) {
		withSkillHome(t, "agentiscale")
		calls := claudeWithPlugins(t, installed, "", "")
		var out bytes.Buffer
		disconnectClients(ctx, &out, selectClients("claude"), currentDataDir())
		if got := claudeCalls(t, calls); !strings.Contains(got, "plugin uninstall agentiscale@whiteredhouse --scope user\n") {
			t.Errorf("claude calls:\n%s", got)
		}
		if !strings.Contains(out.String(), "uninstalled the agentiscale plugin") {
			t.Errorf("output %q", &out)
		}
		if got := clientState(ctx, newClaudeCode(), currentDataDir()); got != "not connected" {
			t.Errorf("client list after disconnect: %s", got)
		}
	})
	t.Run("synced plugin left to claude.ai", func(t *testing.T) {
		withSkillHome(t, "agentiscale")
		calls := claudeWithPlugins(t, `[{"id":"agentiscale@synced","version":"","scope":"user","enabled":true}]`, "", "")
		var out bytes.Buffer
		disconnectClients(ctx, &out, selectClients("claude"), currentDataDir())
		if got := claudeCalls(t, calls); strings.Contains(got, "uninstall") || !strings.Contains(out.String(), "claude.ai plugins page") {
			t.Errorf("calls:\n%s\noutput %q", got, &out)
		}
	})
	for enabled, want := range map[string]string{
		"true":  "only /mcp turns the server on again. Or uninstall the plugin:\n    claude plugin uninstall agentiscale@mine --scope user\n",
		"false": "left the plugin agentiscale@mine as it is; it is turned off.",
	} {
		t.Run("another marketplace's plugin left to its owner, enabled "+enabled, func(t *testing.T) {
			withSkillHome(t, "agentiscale")
			calls := claudeWithPlugins(t, `[{"id":"agentiscale@mine","version":"0.33.0","scope":"user","enabled":`+enabled+`}]`, "", "")
			var out bytes.Buffer
			disconnectClients(ctx, &out, selectClients("claude"), currentDataDir())
			if got := claudeCalls(t, calls); strings.Contains(got, "uninstall") || !strings.Contains(out.String(), want) || strings.Contains(out.String(), "yourself") {
				t.Errorf("calls:\n%s\noutput %q", got, &out)
			}
		})
	}
	t.Run("turned off", func(t *testing.T) {
		withSkillHome(t, "agentiscale")
		claudeWithPlugins(t, `[{"id":"agentiscale@whiteredhouse","version":"0.33.0","scope":"user","enabled":false}]`, "", "")
		if got := clientState(ctx, newClaudeCode(), currentDataDir()); got != `connected as "agentiscale@whiteredhouse", but turned off` {
			t.Errorf("client list: %s", got)
		}
	})
	t.Run("project scope does not count", func(t *testing.T) {
		withSkillHome(t, "agentiscale")
		claudeWithPlugins(t, `[{"id":"agentiscale@whiteredhouse","version":"0.33.0","scope":"project","enabled":true}]`, "", "")
		if got := clientState(ctx, newClaudeCode(), currentDataDir()); got != "not connected" {
			t.Errorf("client list: %s", got)
		}
	})
	t.Run("not installed", func(t *testing.T) {
		withSkillHome(t, "agentiscale")
		var out bytes.Buffer
		connectClients(ctx, &out, nil, selectClients("claude"), exe, currentDataDir())
		if !strings.Contains(out.String(), "Claude Code: not installed") || !strings.Contains(out.String(), "claude plugin marketplace add whiteredhouse/agent-plugins") {
			t.Errorf("output %q", &out)
		}
	})
	t.Run("agentiscale not on PATH", func(t *testing.T) {
		// The plugin's server starts agentiscale by name.
		withSkillHome(t)
		calls := claudeWithPlugins(t, "", "have '"+installed+"'", "")
		var out bytes.Buffer
		connectClients(ctx, &out, nil, selectClients("claude"), exe, currentDataDir())
		if got := claudeCalls(t, calls); strings.Contains(got, "install") || !strings.Contains(out.String(), "starts agentiscale from PATH") {
			t.Errorf("calls:\n%s\noutput %q", got, &out)
		}
		claudeWithPlugins(t, installed, "", "")
		if got := clientState(ctx, newClaudeCode(), currentDataDir()); !strings.Contains(got, "agentiscale is not on PATH") {
			t.Errorf("client list: %s", got)
		}
		// up, finding the plugin there already, says so too.
		out.Reset()
		connectClients(ctx, &out, nil, selectClients("claude"), exe, currentDataDir())
		if !strings.Contains(out.String(), "already connected to this node as \"agentiscale@whiteredhouse\", but agentiscale is not on PATH") {
			t.Errorf("up's output: %q", &out)
		}
	})
	t.Run("manual steps for a node that is not current", func(t *testing.T) {
		withSkillHome(t, "agentiscale")
		dir := filepath.Join(t.TempDir(), "node2")
		step := newClaudeCode().step("", mcpEntryFor(exe, dir))
		if !strings.Contains(step, upCommand(dir)+" -use\n") || !strings.Contains(step, "claude plugin install") {
			t.Errorf("steps do not make the node current first:\n%s", step)
		}
		if step := newClaudeCode().step("", mcpEntryFor(exe, currentDataDir())); strings.Contains(step, "-use") || strings.Contains(step, "context use") {
			t.Errorf("steps for the current node:\n%s", step)
		}
	})
	t.Run("disconnect stopped", func(t *testing.T) {
		// Ctrl-C while one client is disconnected leaves the next as it is.
		withSkillHome(t, "agentiscale")
		stopped, cancel := context.WithCancel(ctx)
		defer cancel()
		e := mcpEntryFor(exe, currentDataDir())
		first := &stubClient{entry: e, onRemove: cancel}
		next := &stubClient{entry: e}
		var out bytes.Buffer
		disconnectClients(stopped, &out, []agentClient{first, next}, currentDataDir())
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

func (c *stubClient) name() string    { return "Stub" }
func (c *stubClient) installed() bool { return true }
func (c *stubClient) entries(context.Context) (map[string]mcpEntry, error) {
	return map[string]mcpEntry{"agentiscale": c.entry}, nil
}
func (c *stubClient) add(context.Context, string, mcpEntry) (string, error) { return "added", nil }
func (c *stubClient) remove(ctx context.Context, _ string, _ mcpEntry) (string, error) {
	c.removed++
	if c.onRemove != nil {
		c.onRemove()
	}
	return "", ctx.Err()
}
func (c *stubClient) replace(context.Context, string, mcpEntry, mcpEntry) (string, error) {
	return "", errors.New("no")
}
func (c *stubClient) step(string, mcpEntry) string { return "" }

// The skill step leaves Claude Code to its client when up connects it, and
// installs a copy when it does not, or when connecting brought no plugin.
func TestSkillStepWithClaudeCodeClient(t *testing.T) {
	const installed = `[{"id":"agentiscale@whiteredhouse","version":"0.33.0","scope":"user","enabled":true}]`
	ctx := context.Background()
	t.Run("connected with the plugin", func(t *testing.T) {
		claudeDir, codexDir := withSkillHome(t, "codex")
		claudeWithPlugins(t, "", "", "")
		s := newSkillStep(ctx, clientsAuto, currentDataDir())
		if got := s.missing(); !slices.Equal(got, []string{"Codex"}) {
			t.Errorf("missing %v; connecting Claude Code brings the skill", got)
		}
		// The client step installed the plugin meanwhile.
		claudeWithPlugins(t, installed, "", "")
		s.install = true
		var out bytes.Buffer
		if err := s.run(ctx, &out); err != nil {
			t.Fatal(err)
		}
		if currentSkill(t, claudeDir) || !currentSkill(t, codexDir) {
			t.Errorf("claude copy %v, codex copy %v; want the plugin for Claude Code and a copy for Codex\n%s", currentSkill(t, claudeDir), currentSkill(t, codexDir), &out)
		}
	})
	t.Run("connecting brought no plugin", func(t *testing.T) {
		claudeDir, _ := withSkillHome(t)
		claudeWithPlugins(t, "", "", "")
		s := newSkillStep(ctx, "claude", currentDataDir())
		var out bytes.Buffer
		if err := s.run(ctx, &out); err != nil {
			t.Fatal(err)
		}
		if !currentSkill(t, claudeDir) || !strings.Contains(out.String(), "has no agentiscale plugin") {
			t.Errorf("copy %v; output %q", currentSkill(t, claudeDir), &out)
		}
	})
	for _, clients := range []string{"none", "codex"} {
		t.Run("-clients "+clients, func(t *testing.T) {
			// Claude Code is not connected: -skill gives it a copy, and
			// nothing installs the plugin.
			claudeDir, _ := withSkillHome(t)
			calls := claudeWithPlugins(t, "", "have '"+installed+"'", "")
			s := newSkillStep(ctx, clients, currentDataDir())
			if got := s.missing(); !slices.Equal(got, []string{"Claude Code"}) {
				t.Errorf("missing %v, want Claude Code", got)
			}
			s.install = true
			if err := s.run(ctx, io.Discard); err != nil {
				t.Fatal(err)
			}
			if !currentSkill(t, claudeDir) || strings.Contains(claudeCalls(t, calls), "install") {
				t.Errorf("copy %v; calls:\n%s", currentSkill(t, claudeDir), claudeCalls(t, calls))
			}
		})
	}
	t.Run("plugin gone after an update", func(t *testing.T) {
		// up found the plugin, which then went: -skill falls back to a
		// copy.
		claudeDir, _ := withSkillHome(t)
		claudeWithPlugins(t, installed, "", "")
		s := newSkillStep(ctx, "none", currentDataDir())
		claudeWithPlugins(t, "[]", "", "")
		s.install = true
		if err := s.run(ctx, io.Discard); err != nil {
			t.Fatal(err)
		}
		if !currentSkill(t, claudeDir) {
			t.Error("no copy once the plugin was gone")
		}
	})
	t.Run("stopped", func(t *testing.T) {
		withSkillHome(t)
		claudeWithPlugins(t, "", "", "")
		s := newSkillStep(ctx, "claude", currentDataDir())
		stopped, cancel := context.WithCancel(ctx)
		cancel()
		if err := s.run(stopped, io.Discard); !errors.Is(err, context.Canceled) {
			t.Errorf("run after Ctrl-C: %v", err)
		}
	})
}

// TestClaudeCodeDisconnectWithTheRealCLI disconnects a real Claude Code,
// AGENTISCALE_TEST_CLAUDE, that has the agentiscale plugin of a marketplace of
// the owner's, with servers for two nodes: both stay, until the owner runs the
// command it prints.
//
//	AGENTISCALE_TEST_CLAUDE=$(command -v claude) go test ./internal/node -run TestClaudeCodeDisconnectWithTheRealCLI -v
func TestClaudeCodeDisconnectWithTheRealCLI(t *testing.T) {
	command := os.Getenv("AGENTISCALE_TEST_CLAUDE")
	if command == "" {
		t.Skip("set AGENTISCALE_TEST_CLAUDE to a Claude Code CLI to run")
	}
	withDefaultDataDir(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	ctx, dir, c := context.Background(), t.TempDir(), &claudeCode{command: command}
	write(t, filepath.Join(dir, ".claude-plugin", "marketplace.json"),
		`{"name":"mine","owner":{"name":"x"},"plugins":[{"name":"agentiscale","source":"./agentiscale"}]}`)
	write(t, filepath.Join(dir, "agentiscale", ".claude-plugin", "plugin.json"), `{"name":"agentiscale","description":"x","mcpServers":{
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
	disconnectClients(ctx, &out, []agentClient{c}, currentDataDir())
	if servers := run("mcp", "list"); !strings.Contains(servers, other) {
		t.Errorf("disconnecting removed the other node's server:\n%s\n%s", servers, &out)
	}
	_, step, ok := strings.Cut(out.String(), "    claude ")
	if !ok {
		t.Fatalf("no step to uninstall the plugin:\n%s", &out)
	}
	run(strings.Fields(step)...)
	if got := clientState(ctx, c, currentDataDir()); got != "not connected" {
		t.Errorf("after %q, client list: %s", step, got)
	}
}

// up brings a marketplace plugin older than this agentiscaled up to date
// when Claude Code is connected already.
func TestClaudeCodeRefresh(t *testing.T) {
	plugin := func(id, version string) string {
		return `[{"id":"` + id + `","version":"` + version + `","scope":"user","enabled":true}]`
	}
	old := ReleaseVersion
	t.Cleanup(func() { ReleaseVersion = old })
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
			withSkillHome(t, "agentiscale")
			calls := claudeWithPlugins(t, tc.list, "", tc.update)
			ReleaseVersion = tc.release
			var out bytes.Buffer
			connectClients(context.Background(), &out, nil, selectClients("claude"), "/usr/local/bin/agentiscale", currentDataDir())
			got := claudeCalls(t, calls)
			if tc.wantCalls == "" && strings.Contains(got, "update") || !strings.Contains(got, tc.wantCalls) {
				t.Errorf("claude calls:\n%s\nwant %q", got, tc.wantCalls)
			}
			if !strings.Contains(out.String(), tc.wantOut) || tc.wantOut == "" && strings.Contains(out.String(), "plugin is at") {
				t.Errorf("output %q, want %q", &out, tc.wantOut)
			}
		})
	}
}
