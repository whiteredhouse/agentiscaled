package node

import (
	"context"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/clients"
	"github.com/whiteredhouse/agentiscaled/skills"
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
			command = clients.ClaudeCLI()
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
		return clients.ClaudeHasPlugin(ctx, t.command)
	case t.runtime == "codex":
		return clients.CodexHasPlugin(ctx)
	}
	return false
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
	// no copy, unless they have no plugin when the step runs. nextSteps
	// sets it again to those that up did try to connect.
	connecting map[string]bool
}

// newSkillStep is up's skill step for a choice of agent clients to connect.
func newSkillStep(ctx context.Context, choice string) *skillStep {
	return &skillStep{targets: skillTargets(ctx), connecting: clients.BringsPlugin(ctx, choice)}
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
