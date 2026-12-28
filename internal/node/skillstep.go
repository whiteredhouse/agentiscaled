package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/skills"
	"golang.org/x/mod/semver"
)

// skillTarget is a runtime's user skills directory that `up` may keep the
// agentiscale skill in.
type skillTarget struct {
	runtime   string // claude or codex
	dir       string
	installed bool
	// cli is whether the runtime's command is on PATH.
	cli bool
	// command is the runtime's CLI, when cli.
	command string
	// plugin is whether the runtime has the agentiscale plugin, which
	// brings the skill: up then neither offers nor installs a copy.
	plugin bool
}

// skillRuntimeNames name the skill's runtimes as the owner knows them.
var skillRuntimeNames = map[string]string{"claude": "Claude Code", "codex": "Codex"}

// skillTargets finds the skill's targets; tests replace it.
var skillTargets = findSkillTargets

// findSkillTargets are the user skills directories of the skill's runtimes
// that already hold the skill or whose CLI is installed.
func findSkillTargets(ctx context.Context) []skillTarget {
	var targets []skillTarget
	for _, rt := range caller.SkillRuntimes() {
		dir, err := caller.UserSkillDir(rt)
		if err != nil {
			continue
		}
		command, err := exec.LookPath(runtimes[rt].defaultCommand)
		if rt == "claude" {
			command = claudeCLI()
			err = nil
			if command == "" {
				err = exec.ErrNotFound
			}
		}
		t := skillTarget{runtime: rt, dir: dir, installed: caller.SkillInstalled(dir), cli: err == nil, command: command}
		t.plugin = t.hasPlugin(ctx)
		if t.installed || t.cli {
			targets = append(targets, t)
		}
	}
	return targets
}

// hasPlugin tells whether the runtime has the agentiscale plugin now.
func (t skillTarget) hasPlugin(ctx context.Context) bool {
	switch {
	case !t.cli:
		return false
	case t.runtime == "claude":
		_, ok := claudeAgentiscalePlugin(ctx, t.command)
		return ok
	case t.runtime == "codex":
		return newCodexClient().hasPlugin(ctx)
	}
	return false
}

// claudePlugin is a plugin as `claude plugin list --json` lists it.
type claudePlugin struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Scope   string `json:"scope"`
	Enabled bool   `json:"enabled"`
}

// The marketplace that serves the agentiscale plugin, and the plugin's id
// in it.
const (
	pluginMarketplaceRepo = "whiteredhouse/agent-plugins"
	pluginMarketplace     = "whiteredhouse"
	agentiscalePluginID   = skills.AgentiscaleName + "@" + pluginMarketplace
)

// claudeCommand runs Claude Code's command with args and returns what it
// printed, with what it said on standard error in the error.
func claudeCommand(ctx context.Context, command string, timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
		return nil, fmt.Errorf("claude %s: %w", strings.Join(args, " "), err)
	}
	return b, nil
}

// claudePlugins are the plugins Claude Code, run as command, lists.
func claudePlugins(ctx context.Context, command string) ([]claudePlugin, error) {
	b, err := claudeCommand(ctx, command, 15*time.Second, "plugin", "list", "--json")
	if err != nil {
		return nil, err
	}
	var plugins []claudePlugin
	if err := json.Unmarshal(b, &plugins); err != nil {
		return nil, fmt.Errorf("claude plugin list --json: %w", err)
	}
	return plugins, nil
}

// agentiscalePlugin tells whether p is an agentiscale plugin everywhere the
// user runs Claude Code: installed from whichever marketplace at user
// scope, or synced from their claude.ai account (id agentiscale@synced,
// with no install record). A plugin at project or local scope reaches one
// directory only.
func agentiscalePlugin(p claudePlugin) bool {
	return strings.HasPrefix(p.ID, skills.AgentiscaleName+"@") && p.Scope != "project" && p.Scope != "local"
}

// claudeAgentiscalePlugin is the agentiscale plugin of Claude Code, run as
// command, when one is turned on (agentiscalePlugin). A CLI that cannot
// say counts as no plugin, so up goes on as before.
func claudeAgentiscalePlugin(ctx context.Context, command string) (claudePlugin, bool) {
	plugins, err := claudePlugins(ctx, command)
	if err != nil {
		return claudePlugin{}, false
	}
	i := slices.IndexFunc(plugins, func(p claudePlugin) bool { return agentiscalePlugin(p) && p.Enabled })
	if i < 0 {
		return claudePlugin{}, false
	}
	return plugins[i], true
}

// installClaudePlugin installs the agentiscale plugin for the user's
// Claude Code, run as command, from the whiteredhouse marketplace, which it
// adds first. Both steps leave what is there already as it is. Its MCP
// server reaches the current node, as every agentiscale client does.
func installClaudePlugin(ctx context.Context, command string) error {
	if _, err := claudeCommand(ctx, command, 2*time.Minute, "plugin", "marketplace", "add", pluginMarketplaceRepo); err != nil {
		return err
	}
	if _, err := claudeCommand(ctx, command, 2*time.Minute, "plugin", "install", agentiscalePluginID, "--scope", "user"); err != nil {
		return err
	}
	if _, ok := claudeAgentiscalePlugin(ctx, command); !ok {
		return fmt.Errorf("claude plugin list does not show it after the install")
	}
	return nil
}

// olderVersion tells whether release version v is older than than.
// Anything that is not a release version, such as dev, is not older.
func olderVersion(v, than string) bool {
	v, than = "v"+strings.TrimPrefix(v, "v"), "v"+strings.TrimPrefix(than, "v")
	return semver.IsValid(v) && semver.IsValid(than) && semver.Compare(v, than) < 0
}

// skillStep is what `up` does with the agentiscale skill: install it into
// every target when the owner asked for it this time, and otherwise keep
// the copies already installed current with this agentiscaled.
type skillStep struct {
	targets []skillTarget
	install bool
	// leave is -skill=false: install nothing and update nothing.
	leave bool
	// connecting are the runtimes that up connects as agent clients
	// through the agentiscale plugin, which brings the skill: they then get
	// no copy, unless they have no plugin when the step runs.
	connecting map[string]bool
}

// newSkillStep is up's skill step for the -clients choice and the node in
// dataDir.
func newSkillStep(ctx context.Context, clients, dataDir string) *skillStep {
	s := &skillStep{targets: skillTargets(ctx)}
	s.expect(ctx, clients, dataDir)
	return s
}

// expect sets the runtimes that connecting the -clients choice to the node
// in dataDir is about to bring the plugin (connecting). What it finds
// changes when the node becomes the current one, so up asks again just
// before it connects them.
func (s *skillStep) expect(ctx context.Context, clients, dataDir string) {
	s.connecting = map[string]bool{}
	for _, c := range selectClients(clients) {
		switch c := c.(type) {
		case *claudeCode:
			s.connecting["claude"] = c.installed()
		case *codexClient:
			s.connecting["codex"] = c.bringsPlugin(ctx, dataDir)
		}
	}
}

// covered tells whether t has the skill another way than a copy: the
// agentiscale plugin, which it has or which connecting it brings.
func (s *skillStep) covered(t skillTarget) bool {
	return t.plugin || s.connecting[t.runtime] && t.cli
}

// missing are the runtimes of the targets without the skill.
func (s *skillStep) missing() []string {
	var names []string
	for _, t := range s.targets {
		if !t.installed && !s.covered(t) {
			names = append(names, skillRuntimeNames[t.runtime])
		}
	}
	return names
}

// offer asks whether to install the skill for the runtimes without it,
// yes by default.
func (s *skillStep) offer(w *wizard) (bool, error) {
	runtimes := s.missing()
	they := "they know"
	if len(runtimes) == 1 {
		they = "it knows"
	}
	question := "\nInstall the agentiscale skill for " + strings.Join(runtimes, " and ") + ", so that " + they + " when and how to call your other agents?"
	yes, err := w.yesNo(question, true)
	return yes, ignoreEOF(err)
}

// run installs or updates the skill and prints what it did. A failure
// leaves the node as it is and says how to install the skill by hand. It
// answers ctx's error when it was stopped, as with Ctrl-C.
func (s *skillStep) run(ctx context.Context, out io.Writer) error {
	if s.leave {
		return nil
	}
	targets := slices.Clone(s.targets)
	if s.install && !slices.ContainsFunc(targets, func(t skillTarget) bool { return t.cli }) {
		// Asked for with neither CLI found: install for both, as
		// `skill install` does, whichever already has a copy.
		for _, rt := range caller.SkillRuntimes() {
			if slices.ContainsFunc(targets, func(t skillTarget) bool { return t.runtime == rt }) {
				continue
			}
			if dir, err := caller.UserSkillDir(rt); err == nil {
				targets = append(targets, skillTarget{runtime: rt, dir: dir})
			}
		}
	}
	printed, have := false, false
	say := func(format string, args ...any) {
		if !printed {
			fmt.Fprintln(out, "\nThe agentiscale skill:")
			printed = true
		}
		fmt.Fprintf(out, format, args...)
	}
	var twice []skillTarget
	for i := range targets {
		t := &targets[i]
		if t.cli {
			// Look again: connecting the client installs, updates or may
			// have failed to install the plugin since.
			t.plugin = t.hasPlugin(ctx)
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		// Look again now: the sign-in and setup since the targets were
		// found take time, in which another installer may have written
		// a copy.
		installed := caller.SkillInstalled(t.dir)
		if !installed && (!s.install && !s.connecting[t.runtime] || t.plugin) {
			continue
		}
		name, shown := skillRuntimeNames[t.runtime], cli.HomeRelative(t.dir)
		if !installed && s.connecting[t.runtime] && t.cli {
			// Connecting the client was to bring the skill in the plugin.
			say("  %s: has no agentiscale plugin (see above); installing the skill alone instead.\n", name)
		}
		if t.plugin {
			// The plugin brings the skill too. The copy is kept as up
			// keeps any other, current if it is agentiscaled's, since
			// something that does not load the owner's plugins may read
			// it; the owner is told it loads twice.
			twice = append(twice, *t)
		}
		if link := skillLink(t.dir); link != "" {
			// Something else manages the skill there, such as a skill
			// installer or the owner's dotfiles: writing would follow
			// the link, or replace it with a file.
			have = true
			say("  %s: %s is a link to %s, which something else manages; left it as it is.\n", name, cli.HomeRelative(link), cli.HomeRelative(skillLinkTarget(link)))
			continue
		}
		if installed && !caller.SkillManaged(t.dir) {
			// A copy agentiscaled did not install, such as one a skill
			// installer keeps, is left to whoever installed it.
			have = true
			say("  %s: %s was not installed by agentiscaled; left it as it is. 'agentiscale skill install %s' replaces it with this version, which up then keeps current.\n", name, shown, t.runtime)
			continue
		}
		did, err := caller.InstallSkillDir(t.dir)
		if err != nil {
			say("  %s: %v. Install it yourself with 'agentiscale skill install %s'.\n", name, err, t.runtime)
			continue
		}
		have = true
		say("  %s: %s %s\n", name, did, cli.HomeRelative(filepath.Join(t.dir, "SKILL.md")))
	}
	for _, t := range twice {
		say("  %s also has the agentiscale plugin, which brings the skill, so it loads the skill twice. Remove %s unless something that does not load your plugins reads it.\n", skillRuntimeNames[t.runtime], cli.HomeRelative(t.dir))
	}
	var names, runtimes []string
	for _, t := range targets {
		if !t.plugin && !caller.SkillInstalled(t.dir) && (t.installed || t.cli) {
			names, runtimes = append(names, skillRuntimeNames[t.runtime]), append(runtimes, t.runtime)
		}
	}
	if !have && len(names) > 0 {
		fmt.Fprintln(out, "\nTeach "+strings.Join(names, " and ")+" to call your other agents with 'agentiscale skill install "+strings.Join(runtimes, " ")+"'.")
	}
	return nil
}

// skillLink is the first symbolic link among the skill's directory and the
// skill's files in it, or "" when there is none. Links above the directory,
// such as a skills directory in the owner's dotfiles, do not matter: the
// marker in the directory says who installed the copy, wherever it is.
func skillLink(dir string) string {
	paths := []string{dir}
	_ = iofs.WalkDir(skills.AgentiscaleFiles, ".", func(name string, d iofs.DirEntry, err error) error {
		if err == nil && name != "." {
			paths = append(paths, filepath.Join(dir, filepath.FromSlash(name)))
		}
		return err
	})
	for _, p := range paths {
		if fi, err := os.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return p
		}
	}
	return ""
}

// skillLinkTarget is where a link leads, or the link itself when that
// cannot be read.
func skillLinkTarget(link string) string {
	if target, err := filepath.EvalSymlinks(link); err == nil {
		return target
	}
	return link
}
