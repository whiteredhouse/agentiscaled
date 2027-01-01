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
	"sync"
	"testing"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/clients"
	"github.com/whiteredhouse/agentiscaled/internal/clients/clientstest"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
	"github.com/whiteredhouse/agentiscaled/skills"
)

// withSkillHome gives the test a home of its own, real skill targets in it,
// and a PATH with only the given agent CLIs on it.
func withSkillHome(t *testing.T, clis ...string) (claudeDir, codexDir string) {
	t.Helper()
	clientstest.Home(t, clis...)
	old, oldCLI := skillTargets, clients.ClaudeCLI
	skillTargets = findSkillTargets
	clients.ClaudeCLI = func() string {
		path, _ := exec.LookPath("claude")
		return path
	}
	t.Cleanup(func() { skillTargets, clients.ClaudeCLI = old, oldCLI })
	home := os.Getenv("HOME")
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
func upWithInput(t *testing.T, input string, args ...string) string {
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
	if err := RunUp(context.Background(), args, &out); err != nil {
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
		joined(t)
		// Enter at the skill, then no agent offered.
		out := upWithInput(t, "\nn\n", "-foreground", "-clients", "none")
		if !strings.Contains(out, "Install the agentiscale skill for Claude Code and Codex") {
			t.Errorf("did not ask:\n%s", out)
		}
		if !currentSkill(t, claudeDir) || !currentSkill(t, codexDir) {
			t.Errorf("skill not installed:\n%s", out)
		}
		// Installed everywhere, a later up asks nothing about it.
		if out := upWithInput(t, "n\n", "-foreground", "-clients", "none"); strings.Contains(out, "Install the agentiscale skill") {
			t.Errorf("asked again with the skill installed:\n%s", out)
		}
	})
	t.Run("no is kept", func(t *testing.T) {
		claudeDir, _ := withSkillHome(t, "claude")
		dir := joined(t)
		upWithInput(t, "n\nn\n", "-foreground", "-clients", "none")
		if s, _ := loadSettings(dir); !s.NoSkill || currentSkill(t, claudeDir) {
			t.Fatalf("no to the skill: saved no_skill=%v, installed %v", s.NoSkill, currentSkill(t, claudeDir))
		}
		if out := upWithInput(t, "n\n", "-foreground", "-clients", "none"); strings.Contains(out, "Install the agentiscale skill") {
			t.Errorf("asked again after a no:\n%s", out)
		}
		// -skill installs it and forgets the no.
		upWithInput(t, "", "-skill", "-foreground", "-clients", "none")
		if s, _ := loadSettings(dir); s.NoSkill || !currentSkill(t, claudeDir) {
			t.Fatalf("-skill: saved no_skill=%v, installed %v", s.NoSkill, currentSkill(t, claudeDir))
		}
	})
	t.Run("without a terminal", func(t *testing.T) {
		claudeDir, codexDir := withSkillHome(t, "claude", "codex")
		dir := joined(t)
		staleSkill(t, codexDir)
		out := upWithInput(t, "", "-foreground", "-clients", "none")
		if currentSkill(t, claudeDir) || !currentSkill(t, codexDir) {
			t.Errorf("without a terminal up should only update the installed copy:\n%s", out)
		}
		staleSkill(t, codexDir)
		upWithInput(t, "", "-skill=false", "-foreground", "-clients", "none")
		if b, _ := os.ReadFile(skillFile(codexDir)); string(b) != "old" {
			t.Error("-skill=false changed the installed copy")
		}
		// -skill=false is for that run only: a later up in a terminal
		// still asks.
		if s, _ := loadSettings(dir); s.NoSkill {
			t.Error("-skill=false saved a no")
		}
		if out := upWithInput(t, "n\nn\n", "-foreground", "-clients", "none"); !strings.Contains(out, "Install the agentiscale skill for Claude Code, so that it knows") {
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

// The skill step leaves Claude Code to its client when up connects it, and
// installs a copy when it does not, or when connecting brought no plugin.
func TestSkillStepWithClaudeCodeClient(t *testing.T) {
	const installed = `[{"id":"agentiscale@whiteredhouse","version":"0.33.0","scope":"user","enabled":true}]`
	ctx := context.Background()
	t.Run("connected with the plugin", func(t *testing.T) {
		claudeDir, codexDir := withSkillHome(t, "codex")
		clientstest.Claude(t, "", "", "")
		s := newSkillStep(ctx, clients.Auto)
		if got := s.missing(); !slices.Equal(got, []string{"Codex"}) {
			t.Errorf("missing %v; connecting Claude Code brings the skill", got)
		}
		// The client step installed the plugin meanwhile.
		clientstest.Claude(t, installed, "", "")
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
		clientstest.Claude(t, "", "", "")
		s := newSkillStep(ctx, "claude")
		var out bytes.Buffer
		if err := s.run(ctx, &out); err != nil {
			t.Fatal(err)
		}
		if !currentSkill(t, claudeDir) || !strings.Contains(out.String(), "has no agentiscale plugin") {
			t.Errorf("copy %v; output %q", currentSkill(t, claudeDir), &out)
		}
	})
	for _, choice := range []string{"none", "codex"} {
		t.Run("-clients "+choice, func(t *testing.T) {
			// Claude Code is not connected: -skill gives it a copy, and
			// nothing installs the plugin.
			claudeDir, _ := withSkillHome(t)
			calls := clientstest.Claude(t, "", "have '"+installed+"'", "")
			s := newSkillStep(ctx, choice)
			if got := s.missing(); !slices.Equal(got, []string{"Claude Code"}) {
				t.Errorf("missing %v, want Claude Code", got)
			}
			s.install = true
			if err := s.run(ctx, io.Discard); err != nil {
				t.Fatal(err)
			}
			if !currentSkill(t, claudeDir) || strings.Contains(clientstest.Calls(t, calls), "install") {
				t.Errorf("copy %v; calls:\n%s", currentSkill(t, claudeDir), clientstest.Calls(t, calls))
			}
		})
	}
	t.Run("plugin gone after an update", func(t *testing.T) {
		// up found the plugin, which then went: -skill falls back to a
		// copy.
		claudeDir, _ := withSkillHome(t)
		clientstest.Claude(t, installed, "", "")
		s := newSkillStep(ctx, "none")
		clientstest.Claude(t, "[]", "", "")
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
		clientstest.Claude(t, "", "", "")
		s := newSkillStep(ctx, "claude")
		stopped, cancel := context.WithCancel(ctx)
		cancel()
		if err := s.run(stopped, io.Discard); !errors.Is(err, context.Canceled) {
			t.Errorf("run after Ctrl-C: %v", err)
		}
	})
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
		{name: "connecting brings the plugin", clients: "codex", after: clientstest.CodexPluginOn},
		{name: "the plugin did not install", clients: "codex", after: clientstest.CodexNoPlugin, wantCopy: true},
		{name: "has the plugin", clients: "none", plugins: clientstest.CodexPluginOn, after: clientstest.CodexPluginOn},
		// Another server in the plugin's place leaves unknown whether Codex
		// loads the skill, so up asks.
		{name: "another server in the plugin's place", clients: "none", servers: `[{"name":"agentiscale","transport":{"command":"/x/other","args":[]}}]`,
			plugins: clientstest.CodexPluginOn, after: clientstest.CodexPluginOn, wantMissing: []string{"Codex"}},
		// None of these brings the plugin: a copy only when asked for.
		{name: "not connected by up", clients: "none", after: clientstest.CodexNoPlugin, wantMissing: []string{"Codex"}},
		{name: "connected by an entry", clients: "codex", servers: `[{"name":"agentiscale","transport":{"command":"/x/agentiscale","args":["mcp"]}}]`,
			after: clientstest.CodexNoPlugin, wantMissing: []string{"Codex"}},
		{name: "agentiscale not on PATH", clients: "codex", noClient: true, after: clientstest.CodexNoPlugin, wantMissing: []string{"Codex"}},
		// Connecting adds nothing beside an entry for one node.
		{name: "connected to one node", clients: "codex", servers: `[{"name":"agentiscale-second","transport":{"command":"/x/agentiscale","args":["mcp","-data-dir","/srv/b"]}}]`,
			after: clientstest.CodexNoPlugin, wantMissing: []string{"Codex"}},
		{name: "plugin turned off", clients: "codex", plugins: clientstest.CodexPluginOff, after: clientstest.CodexPluginOff, wantMissing: []string{"Codex"}},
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
				tc.plugins = clientstest.CodexNoPlugin
			}
			clientstest.Codex(t, tc.servers, tc.plugins, "", "")
			s := newSkillStep(ctx, tc.clients)
			if got := s.missing(); !slices.Equal(got, tc.wantMissing) {
				t.Errorf("missing %v, want %v", got, tc.wantMissing)
			}
			clientstest.Codex(t, tc.servers, tc.after, "", "")
			if err := s.run(ctx, io.Discard); err != nil {
				t.Fatal(err)
			}
			if got := currentSkill(t, codexDir); got != tc.wantCopy {
				t.Errorf("copy %v, want %v", got, tc.wantCopy)
			}
		})
	}
}

// The choice of agent clients is one for the owner: the first up asks, and one
// for another node connects them without asking and keeps the choice.
func TestUpAsksOnceForClients(t *testing.T) {
	withSkillHome(t, "agentiscale")
	calls := clientstest.Codex(t, "[]", clientstest.CodexNoPlugin, "have '"+clientstest.CodexPluginOn+"'", "")
	joined := func(dir, clients string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		mesh := newStandInMesh(t, "fine")
		pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
		writeSettings(t, dir, settings{Control: "https://control.test", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", Clients: clients, PeerID: pid, NetworkID: "saved-network", MeshURL: mesh.srv.URL})
	}
	saved := func(want string) {
		t.Helper()
		if s, err := nodestate.LoadClientSettings(); err != nil || s.AgentClients != want {
			t.Errorf("saved %q, %v; want %q", s.AgentClients, err, want)
		}
	}
	first, second, third := defaultDataDir(), filepath.Join(t.TempDir(), "second"), filepath.Join(t.TempDir(), "third")
	joined(first, "")
	// Enter at Codex, then no agent offered.
	out := upWithInput(t, "\nn\n", "-foreground")
	if !strings.Contains(out, "Connect Codex CLI?") || !strings.Contains(out, "Codex CLI: installed the agentiscale plugin") {
		t.Errorf("first up:\n%s", out)
	}
	saved("codex")

	joined(second, "")
	os.Remove(calls)
	out = upWithInput(t, "n\nn\n", "-foreground", "-data-dir", second)
	if strings.Contains(out, "Connect Codex CLI?") || !strings.Contains(out, `Codex CLI: already connected as "agentiscale"`) || clientstest.Calls(t, calls) != "" {
		t.Errorf("up for a second node ran codex %q:\n%s", clientstest.Calls(t, calls), out)
	}
	// none is for that run only.
	upWithInput(t, "", "-foreground", "-data-dir", second, "-clients", "none")
	saved("codex")
	upWithInput(t, "", "-foreground", "-data-dir", second, "-clients", "claude")
	saved("claude,codex")

	// A node from before has a choice of its own, which up makes the owner's
	// when they have none yet. While the owner's settings can't be read, it
	// stays the node's, and the next up takes it.
	if err := nodestate.SetAgentClients(""); err != nil {
		t.Fatal(err)
	}
	joined(third, "none")
	settings, err := os.ReadFile(nodestate.ClientFilePath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nodestate.ClientFilePath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Remove(calls)
	out = upWithInput(t, "", "-foreground", "-y", "-data-dir", third)
	if !strings.Contains(out, "Left every agent client as it is") {
		t.Errorf("unreadable settings:\n%s", out)
	}
	if err := os.WriteFile(nodestate.ClientFilePath(), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	upWithInput(t, "", "-foreground", "-y", "-data-dir", third)
	saved("none")
	if got := clientstest.Calls(t, calls); strings.Contains(got, "add") {
		t.Errorf("the next up connected an app that the owner left out:\n%s", got)
	}
	out = upWithInput(t, "n\nn\n", "-foreground", "-data-dir", third)
	if strings.Contains(out, "Connect Codex CLI?") {
		t.Errorf("asked again:\n%s", out)
	}
	saved("none")

	// With settings that cannot be read, up goes on and leaves the clients.
	if err := os.WriteFile(nodestate.ClientFilePath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Remove(calls)
	out = upWithInput(t, "", "-foreground", "-data-dir", third)
	if !strings.Contains(out, "Left every agent client as it is") || clientstest.Calls(t, calls) != "" {
		t.Errorf("unreadable settings, codex calls %q:\n%s", clientstest.Calls(t, calls), out)
	}
}

// up follows the choice as it is when it gets to the apps, not as it was when
// it started: one disconnected while up stopped the service stays disconnected,
// and the skill goes only to an app that up did try to connect.
func TestUpFollowsAChoiceChangedWhileItRan(t *testing.T) {
	for _, tc := range []struct {
		name, saved, change string
		connects            bool
	}{
		{"disconnected", "codex", "disconnect", false},
		// Its plugin does not install, so it gets the skill alone.
		{"connected", clients.None, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _ := seededUpSettings(t)
			_, codexDir := withSkillHome(t, "agentiscale")
			calls := clientstest.Codex(t, "[]", clientstest.CodexNoPlugin, "fail", "")
			if err := nodestate.SetAgentClients(tc.saved); err != nil {
				t.Fatal(err)
			}
			installTestSupervisor(t, dir, true)
			run := machineServices.command
			var once sync.Once
			machineServices.command = func(ctx context.Context, command string, args ...string) ([]byte, error) {
				once.Do(func() {
					err := nodestate.SetAgentClients("codex")
					if tc.change != "" {
						err = clients.Run(ctx, []string{tc.change, "codex"}, io.Discard)
					}
					if err != nil {
						t.Error(err)
					}
				})
				return run(ctx, command, args...)
			}
			var out bytes.Buffer
			if err := RunUp(t.Context(), []string{"-y", "-foreground", "-data-dir", dir}, &out); err != nil {
				t.Fatalf("%v\n%s", err, &out)
			}
			want := map[bool]string{false: clients.None, true: "codex"}[tc.connects]
			if s, err := nodestate.LoadClientSettings(); err != nil || s.AgentClients != want {
				t.Errorf("saved %q, %v\n%s", s.AgentClients, err, &out)
			}
			if got := clientstest.Calls(t, calls); strings.Contains(got, "plugin add") != tc.connects {
				t.Errorf("up connected codex: %t, want %t:\n%s\n%s", !tc.connects, tc.connects, got, &out)
			}
			if got := caller.SkillInstalled(codexDir); got != tc.connects {
				t.Errorf("up installed the skill alone: %t, want %t:\n%s", got, tc.connects, &out)
			}
		})
	}
}

// A command that changes the clients while up connects them waits until up has
// done its skill step too, which would take a plugin removed meanwhile for one
// that did not install.
func TestUpKeepsOthersFromTheClientsUntilItsSkillStepIsDone(t *testing.T) {
	dir, _ := seededUpSettings(t)
	_, codexDir := withSkillHome(t, "agentiscale")
	clientstest.Codex(t, "[]", clientstest.CodexNoPlugin, "have '"+clientstest.CodexPluginOn+"'", "")
	if err := nodestate.SetAgentClients("codex"); err != nil {
		t.Fatal(err)
	}
	// A copy that up keeps current, so that its skill step says something.
	if _, err := caller.InstallSkillDir(codexDir); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(filepath.Dir(nodestate.ClientFilePath()), "agent-clients.lock")
	disconnected, waits := make(chan error, 1), make(chan struct{})
	var out bytes.Buffer
	tookSkillStep := false
	err := RunUp(t.Context(), []string{"-y", "-foreground", "-data-dir", dir}, writerFunc(func(b []byte) (int, error) {
		s := string(b)
		out.WriteString(s)
		if strings.Contains(s, "installed the agentiscale plugin") {
			go func() {
				var once sync.Once
				disconnected <- clients.Run(t.Context(), []string{"disconnect", "codex"}, writerFunc(func(b []byte) (int, error) {
					once.Do(func() { close(waits) })
					return len(b), nil
				}))
			}()
			<-waits
		}
		if strings.Contains(s, "The agentiscale skill:") {
			tookSkillStep = true
			unlock, ok, err := nodestate.TryLock(lock)
			if ok {
				unlock()
			}
			if ok || err != nil || len(disconnected) > 0 {
				t.Errorf("another command can change the clients during the skill step: %t, %v", ok, err)
			}
		}
		return len(b), nil
	}))
	if err != nil || !tookSkillStep {
		t.Fatalf("skill step %t, %v\n%s", tookSkillStep, err, &out)
	}
	if err := <-disconnected; err != nil {
		t.Fatal(err)
	}
	if s, err := nodestate.LoadClientSettings(); err != nil || s.AgentClients != clients.None {
		t.Errorf("saved %q, %v", s.AgentClients, err)
	}
}

// A server for one node that a plugin of the owner's brings, turned off, keeps
// up from connecting the app to every node. The owner can still ask for that.
func TestUpLeavesAPluginsTurnedOffServer(t *testing.T) {
	dir, _ := seededUpSettings(t)
	withSkillHome(t, "agentiscale")
	calls := clientstest.Codex(t, `[{"name":"reviewer","enabled":false,"transport":{"type":"stdio","command":"agentiscale","args":["mcp","-data-dir","/srv/b"],"env":{"PLUGIN_ROOT":"/x/plugins/cache/mine/custom/1.0.0"}}}]`,
		clientstest.CodexNoPlugin, "have '"+clientstest.CodexPluginOn+"'", "")
	if err := nodestate.SetAgentClients("codex"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunUp(t.Context(), []string{"-y", "-foreground", "-data-dir", dir}, &out); err != nil {
		t.Fatalf("%v\n%s", err, &out)
	}
	if got := clientstest.Calls(t, calls); got != "" || !strings.Contains(out.String(), "and is turned off; left it as it is. To connect it to all your nodes, run 'agentiscale client connect codex'.") {
		t.Errorf("up ran codex %q:\n%s", got, &out)
	}
	out.Reset()
	if err := clients.Run(t.Context(), []string{"connect", "codex"}, &out); err != nil {
		t.Fatal(err)
	}
	if got := clientstest.Calls(t, calls); !strings.Contains(got, "plugin add agentiscale@whiteredhouse") {
		t.Errorf("client connect codex ran codex %q:\n%s", got, &out)
	}
}
