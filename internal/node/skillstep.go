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
	// pluginID and pluginVersion are the plugin's, when plugin.
	pluginID, pluginVersion string
}

// skillRuntimeNames name the skill's runtimes as the owner knows them.
var skillRuntimeNames = map[string]string{"claude": "Claude Code", "codex": "Codex"}

// skillTargets finds the skill's targets; tests replace it.
var skillTargets = findSkillTargets

// findSkillTargets are the user skills directories of the skill's runtimes
// that already hold the skill or whose CLI is installed.
func findSkillTargets() []skillTarget {
	var targets []skillTarget
	for _, rt := range caller.SkillRuntimes() {
		dir, err := caller.UserSkillDir(rt)
		if err != nil {
			continue
		}
		command, err := exec.LookPath(runtimes[rt].defaultCommand)
		t := skillTarget{runtime: rt, dir: dir, installed: caller.SkillInstalled(dir), cli: err == nil, command: command}
		if rt == "claude" && t.cli {
			if p, ok := claudeAgentiscalePlugin(command); ok {
				t.plugin, t.pluginID, t.pluginVersion = true, p.ID, p.Version
			}
		}
		if t.installed || t.cli {
			targets = append(targets, t)
		}
	}
	return targets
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
func claudeCommand(command string, timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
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

// claudeAgentiscalePlugin is the agentiscale plugin of Claude Code, run as
// command, when it is turned on everywhere the user runs Claude Code:
// installed from whichever marketplace at user scope, or synced from their
// claude.ai account (id agentiscale@synced, with no install record). A
// plugin at project or local scope reaches one directory only. A CLI that
// cannot say counts as no plugin, so up goes on as before.
func claudeAgentiscalePlugin(command string) (claudePlugin, bool) {
	b, err := claudeCommand(command, 15*time.Second, "plugin", "list", "--json")
	if err != nil {
		return claudePlugin{}, false
	}
	var plugins []claudePlugin
	if json.Unmarshal(b, &plugins) != nil {
		return claudePlugin{}, false
	}
	i := slices.IndexFunc(plugins, func(p claudePlugin) bool {
		return strings.HasPrefix(p.ID, skills.AgentiscaleName+"@") && p.Enabled && p.Scope != "project" && p.Scope != "local"
	})
	if i < 0 {
		return claudePlugin{}, false
	}
	return plugins[i], true
}

// installClaudePlugin installs the agentiscale plugin for the user's
// Claude Code, run as command, from the whiteredhouse marketplace, which it
// adds first. Both steps leave what is there already as it is. For a node
// outside the default data directory the plugin's data_dir setting names
// dataDir, which its MCP server then reaches; a plugin version without the
// setting would reach the default node instead, so it is uninstalled again.
func installClaudePlugin(command, dataDir string) error {
	if _, err := claudeCommand(command, 2*time.Minute, "plugin", "marketplace", "add", pluginMarketplaceRepo); err != nil {
		return err
	}
	args := []string{"plugin", "install", agentiscalePluginID, "--scope", "user"}
	other := filepath.Clean(dataDir) != filepath.Clean(defaultDataDir())
	if other {
		args = append(args, "--config", "data_dir="+dataDir)
	}
	if _, err := claudeCommand(command, 2*time.Minute, args...); err != nil {
		return err
	}
	if _, ok := claudeAgentiscalePlugin(command); !ok {
		return fmt.Errorf("claude plugin list does not show it after the install")
	}
	if other && claudePluginDataDir(command) != dataDir {
		_, _ = claudeCommand(command, 2*time.Minute, "plugin", "uninstall", agentiscalePluginID, "--scope", "user")
		return fmt.Errorf("this version of the plugin cannot reach a node outside the default data directory")
	}
	return nil
}

// claudePluginDataDir is the data_dir setting of the agentiscale plugin
// installed from the whiteredhouse marketplace, or "" when it has none.
func claudePluginDataDir(command string) string {
	b, err := claudeCommand(command, 15*time.Second, "plugin", "configure", agentiscalePluginID, "--json")
	if err != nil {
		return ""
	}
	var config struct {
		Inputs map[string]any `json:"inputs"`
	}
	if json.Unmarshal(b, &config) != nil {
		return ""
	}
	dir, _ := config.Inputs["data_dir"].(string)
	return dir
}

// updateClaudePlugin brings t's agentiscale plugin up to this agentiscaled's
// version when it is older and came from a marketplace, and says what it
// did. A plugin synced from claude.ai or loaded from a directory is the
// owner's to update.
func updateClaudePlugin(t skillTarget, say func(format string, args ...any)) {
	marketplace := t.pluginID[strings.IndexByte(t.pluginID, '@')+1:]
	if slices.Contains([]string{"synced", "inline", "skills-dir"}, marketplace) || !olderVersion(t.pluginVersion, ReleaseVersion) {
		return
	}
	_, err := claudeCommand(t.command, 2*time.Minute, "plugin", "marketplace", "update", marketplace)
	if err == nil {
		_, err = claudeCommand(t.command, 2*time.Minute, "plugin", "update", t.pluginID, "--scope", "user")
	}
	if err != nil {
		say("  Claude Code: the agentiscale plugin is at %s, older than this agentiscaled (%s), and did not update: %v. Run 'claude plugin update %s' later.\n", t.pluginVersion, ReleaseVersion, err, t.pluginID)
		return
	}
	p, ok := claudeAgentiscalePlugin(t.command)
	if !ok {
		say("  Claude Code: updated the agentiscale plugin, but claude plugin list no longer shows it enabled. Check it with 'claude plugin list'.\n")
		return
	}
	if olderVersion(p.Version, ReleaseVersion) {
		// The marketplace may not have this release yet.
		say("  Claude Code: the agentiscale plugin is at %s, older than this agentiscaled (%s); %s does not offer a newer one yet. Run 'claude plugin update %s' later.\n", p.Version, ReleaseVersion, marketplace, t.pluginID)
		return
	}
	say("  Claude Code: updated the agentiscale plugin to %s; new Claude Code sessions load it.\n", p.Version)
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
	// dataDir is the node's data directory, whose node the plugin's MCP
	// server is to reach. Without one Claude Code gets a copy of the
	// skill, as the other runtimes do.
	dataDir string
}

// newSkillStep is up's skill step for the -clients choice and the node's
// data directory. The plugin adds an MCP server, which -clients none keeps
// out: then Claude Code gets a copy of the skill alone.
func newSkillStep(clients, dataDir string) *skillStep {
	s := &skillStep{targets: skillTargets()}
	if clients != "none" {
		s.dataDir = dataDir
	}
	return s
}

// pluginFor tells whether t gets the agentiscale plugin in place of a
// copy of the skill.
func (s *skillStep) pluginFor(t skillTarget) bool {
	return s.dataDir != "" && t.runtime == "claude" && t.cli && !t.plugin
}

// missing are the runtimes of the targets without the skill.
func (s *skillStep) missing() []string {
	var names []string
	for _, t := range s.targets {
		if !t.installed && !t.plugin {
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
	if slices.ContainsFunc(s.targets, func(t skillTarget) bool { return !t.installed && s.pluginFor(t) }) {
		fmt.Fprintf(w.out, "\nClaude Code gets the skill in the agentiscale plugin from the %s plugin marketplace, which also adds the agentiscale MCP server.", pluginMarketplaceRepo)
	}
	yes, err := w.yesNo(question, true)
	return yes, ignoreEOF(err)
}

// run installs or updates the skill and prints what it did. A failure
// leaves the node as it is and says how to install the skill by hand.
func (s *skillStep) run(out io.Writer) {
	if s.leave {
		return
	}
	targets := s.targets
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
	for _, t := range targets {
		if t.plugin {
			updateClaudePlugin(t, say)
		}
		// Look again now: the sign-in and setup since the targets were
		// found take time, in which another installer may have written
		// a copy.
		installed := caller.SkillInstalled(t.dir)
		if !installed && (!s.install || t.plugin) {
			continue
		}
		name, shown := skillRuntimeNames[t.runtime], cli.HomeRelative(t.dir)
		if !installed && s.pluginFor(t) {
			err := installClaudePlugin(t.command, s.dataDir)
			if err == nil {
				have = true
				say("  %s: installed the agentiscale plugin, with the skill and the agentiscale MCP server; new Claude Code sessions load it.\n", name)
				continue
			}
			say("  %s: the agentiscale plugin did not install (%v); installing the skill alone instead.\n", name, err)
		}
		if t.plugin {
			// The plugin brings the skill too. The copy is kept as up
			// keeps any other, current if it is agentiscaled's, since
			// something that does not load the owner's plugins may read
			// it; the owner is told it loads twice.
			twice = append(twice, t)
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
	if !have && len(s.missing()) > 0 {
		var runtimes []string
		for _, t := range s.targets {
			if !t.installed && !t.plugin {
				runtimes = append(runtimes, t.runtime)
			}
		}
		fmt.Fprintln(out, "\nTeach "+strings.Join(s.missing(), " and ")+" to call your other agents with 'agentiscale skill install "+strings.Join(runtimes, " ")+"'.")
	}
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
