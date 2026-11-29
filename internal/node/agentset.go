package node

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// agentSetFlags are the flags of `agent set` that change a setting, as
// opposed to those that say how (-data-dir, -force, -y).
var agentSetFlags = []string{"name", "runtime", "dir", "description", "command", "definition", "dir-instructions", "dir-skills", "owner-config"}

// runAgentSet is `agent set`: it changes the settings of an agent this
// machine offers that it is given, and keeps the rest, the agent's state
// (its ID, private sign-in, drain and delivery history) too. `agent add`
// only adds, so that a mistyped name never changes another agent.
func runAgentSet(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("agent set", flag.ContinueOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "Data directory of the node that offers the agent")
	name := fs.String("name", "", "New name of the agent in your network; callers that use the old name must use this one")
	runtimeFlag := fs.String("runtime", "", "Runtime that runs the agent's tasks ("+strings.Join(runtimeNames(), ", ")+"); a new runtime takes its own default command unless -command is given")
	dir := fs.String("dir", "", "Directory the agent works in")
	description := fs.String("description", "", "What the agent does, as other agents see it on its card; -description= takes the runtime's")
	command := fs.String("command", "", "Command of the agent CLI; for acp, the command line that starts the agent on stdio, split at spaces; -command= takes the runtime's")
	definition := fs.String("definition", "", "Subagent definition that gives the agent its role (.claude/agents/NAME.md or .codex/agents/NAME.toml), copied as 'agent add' copies it, also to take a changed file; -definition= takes the role away")
	var policy agentPolicy
	fs.BoolVar(&policy.DirInstructions, "dir-instructions", true, "Let the agent load the instruction files (AGENTS.md, CLAUDE.md) of its directory; =false ignores them")
	fs.BoolVar(&policy.DirSkills, "dir-skills", true, "Let the agent load the skills of its directory; =false turns them off")
	fs.BoolVar(&policy.OwnerConfig, "owner-config", true, "Run the agent with your own configuration of its runtime, as this shell finds it (such as CODEX_HOME); =false uses an isolated configuration in the node's data directory")
	force := fs.Bool("force", false, "Change the agent even while it has a task running or waiting for an answer, which the change cancels")
	assumeYes := fs.Bool("y", false, "Ask nothing, such as to sign a new runtime in")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), "usage: agentiscaled agent set [NAME] -FLAG VALUE ...\n\nChanges the settings it is given of an agent this machine offers and keeps the rest,\nand the agent's state: its private sign-in, drain and delivery history. NAME may be\nleft out when this machine offers one agent. The node restarts to apply the change.\n\n")
		fs.PrintDefaults()
	}
	rest, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 1 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(rest[1:], " "))
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if !slices.ContainsFunc(agentSetFlags, func(f string) bool { return set[f] }) {
		return errors.New("nothing to change: give the settings to change, such as -name NEW or -runtime claude; see 'agentiscaled agent set -h'")
	}
	dataAbs, err := filepath.Abs(*dataDir)
	if err != nil {
		return err
	}
	s, err := loadSettings(dataAbs)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("this machine offers no agent")
	} else if err != nil {
		return fmt.Errorf("load settings: %w", err)
	}
	i, err := pickSavedAgent(s, dataAbs, rest, "change")
	if err != nil {
		return err
	}
	old := s.Agents[i]
	a := old
	a.Args = slices.Clone(old.Args)
	a.Env = slices.Clone(old.Env)
	// An agent saved before IDs keeps the key its name gave its state,
	// now as its ID, so that a new name leaves the state where it is.
	a.ID = old.stateKey()

	// The change stops the agent, which cancels its tasks, and a restart
	// of the node every agent's. Asked now, so that the command stops
	// before any question; the node asks again as it stops the agent
	// (agentHost.reload), or bringUp before a restart (refuseBusy).
	if !*force {
		var only []string
		if inPlacePossible(dataAbs, s) {
			only = []string{old.Name}
		}
		if err := busyAgentsError(ctx, dataAbs, only...); err != nil {
			return err
		}
	}

	runtimeChanged := false
	if set["runtime"] {
		if _, ok := runtimes[*runtimeFlag]; !ok {
			return fmt.Errorf("-runtime %q: unknown (have %s)", *runtimeFlag, strings.Join(runtimeNames(), ", "))
		}
		runtimeChanged = *runtimeFlag != old.Runtime
		a.Runtime = *runtimeFlag
	}
	// Another runtime's command is not this one's.
	if runtimeChanged && !set["command"] {
		a.Command, a.Args = "", nil
	}
	if set["command"] {
		a.Command, a.Args = *command, nil
		if a.Runtime == "acp" {
			if a.Command, a.Args, err = splitACPCommand(*command); err != nil {
				return err
			}
		}
	}
	if a.Runtime == "acp" && a.Command == "" {
		return fmt.Errorf("the acp runtime needs the agent's command: agentiscaled agent set %s -runtime acp -command \"my-agent acp\"", old.Name)
	}
	if set["name"] {
		if !validAgentName(*name) {
			return fmt.Errorf("-name %q: use up to 63 lowercase letters, digits and dashes", *name)
		}
		if *name != old.Name && slices.ContainsFunc(s.Agents, func(o agentConfig) bool { return o.Name == *name }) {
			return fmt.Errorf("-name %s: this machine already offers an agent of that name", caller.QuotedAgentName(*name))
		}
		a.Name = *name
	}
	if set["dir"] {
		d, err := filepath.Abs(expandHome(*dir))
		if err != nil {
			return err
		}
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			return fmt.Errorf("-dir %s is not a directory", d)
		}
		a.Dir = d
	}
	if set["description"] {
		a.Description = *description
	}
	p := a.policy()
	if set["dir-instructions"] {
		p.DirInstructions = policy.DirInstructions
	}
	if set["dir-skills"] {
		p.DirSkills = policy.DirSkills
	}
	if set["owner-config"] {
		p.OwnerConfig = policy.OwnerConfig
	}
	a.setPolicy(p)
	ownerConfigChanged := p.OwnerConfig != old.policy().OwnerConfig
	// -owner-config, given at all, takes the owner's configuration as this
	// shell finds it, as `agent add` does; otherwise the saved one stays.
	shellEnv := runtimeChanged || set["owner-config"]

	key := a.stateKey()
	// The new definition is read and checked now, and copied into the
	// agent's state only under the settings lock, below.
	defPath := ""
	switch {
	case set["definition"] && *definition != "":
		if defPath, err = filepath.Abs(expandHome(*definition)); err != nil {
			return err
		}
		def, err := loadDefinition(defPath)
		if err != nil {
			return err
		}
		warnIgnoredDefinition(out, def, defPath, a.Runtime)
	case set["definition"]:
		a.Definition = ""
	case runtimeChanged && a.Definition != "":
		// The copy stays; say what the new runtime ignores of it.
		if def, err := loadDefinition(definitionCopy(dataAbs, key, a.Definition)); err == nil {
			warnIgnoredDefinition(out, def, definitionCopy(dataAbs, key, a.Definition), a.Runtime)
		}
	}

	// From here on no other command changes this node's settings until
	// this one has written them and restarted the node, and nothing is
	// written before, a sign-in into the agent's profile included. One
	// that changed the agents since this one read them makes it start
	// again.
	unlock, err := lockSettings(ctx, dataAbs, out, false)
	if err != nil {
		return err
	}
	defer unlock()
	if now, err := loadSettings(dataAbs); err != nil || !reflect.DeepEqual(now.Agents, s.Agents) {
		return errors.New("this machine's agents changed while this command ran: see 'agentiscaled agent list' and run it again")
	}
	// A new runtime, or the agent's own configuration in place of the
	// owner's, may need a sign-in, which a terminal can take now.
	if !*assumeYes && interactive() && (runtimeChanged || ownerConfigChanged) {
		ask := &wizard{in: bufio.NewReader(os.Stdin), out: out}
		offer := &agentOffer{runtime: a.Runtime, name: a.Name, command: a.Command, args: a.Args, agentDir: a.Dir, dataDir: dataAbs, policy: a.policy(), id: key}
		if err := ask.prepareAgent(ctx, offer); err != nil {
			return err
		}
	}

	// A change that fails leaves the agent as it was: its settings and its
	// definition's copy together, whatever bringUp saved before it failed.
	restoreSettings := keepSettingsFile(dataAbs)
	var restoreDefinition func() error
	if defPath != "" {
		restoreDefinition = keepDefinitionCopies(dataAbs, key)
		if a.Definition, err = copyDefinition(dataAbs, key, defPath); err != nil {
			return errors.Join(err, restoreDefinition())
		}
	}

	opts := upOptions{addAgent: &a, noEnroll: true, savedEnv: !shellEnv, change: agentUpdate, locked: true, inPlace: true, refuseBusy: !*force, restoreState: restoreDefinition}
	if err := bringUp(ctx, []string{"-data-dir", dataAbs, "-y"}, out, opts); err != nil {
		return rollBack(err, restoreSettings, restoreDefinition)
	}
	if set["definition"] && *definition == "" {
		removeDefinitionCopies(dataAbs, key)
	}
	if a.Name != old.Name {
		fmt.Fprintf(out, "\nAgent %s is now %s in your network. Whatever calls it as %s, such as a script, prompt, workflow or task reference from before, needs the new name.\n", old.Name, a.Name, old.Name)
	} else {
		fmt.Fprintf(out, "\nYour network has the changed agent %q from this machine.\n", a.Name)
	}
	if loadDrain(drainPath(dataAbs, key)) != nil {
		fmt.Fprintf(out, "It is still drained; 'agentiscaled agent undrain %s' lets it take new tasks.\n", a.Name)
	}
	return nil
}

// busyAgentsError says which agents of the node running from dataDir, of
// only when given, have a task running or waiting for an answer, which a
// restart of the node would cancel, or nil when none has or no node
// answers.
func busyAgentsError(ctx context.Context, dataDir string, only ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	activity, answer := askNodeActivity(ctx, dataDir)
	switch answer {
	case nodeAnswered:
	case nodeSilent, nodeNoActivity:
		// No node runs, or one from before activity reports, which
		// cannot say: as before, nothing stops the change.
		return nil
	default:
		// A node that runs but did not answer may have work: only
		// -force changes it without knowing.
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("the running node did not say what its agents are doing, and applying the change may cancel their tasks: run the command again, or change it anyway with -force")
	}
	var busy []string
	for name, act := range activity {
		if len(only) > 0 && !slices.Contains(only, name) {
			continue
		}
		if act.State == activityBusy || act.Waiting > 0 {
			busy = append(busy, caller.ShownAgentName(name))
		}
	}
	if len(busy) == 0 {
		return nil
	}
	slices.Sort(busy)
	return fmt.Errorf("applying the change would cancel the tasks running or waiting for an answer of %s: let them finish first, such as with 'agentiscaled agent drain %s -wait', or change it anyway with -force", strings.Join(busy, ", "), busy[0])
}

// rollBack puts back the settings and definition copy that a failed change
// replaced, and says so with its error.
func rollBack(err error, restoreSettings func() error, restoreDefinition func() error) error {
	if errors.Is(err, errReloadOutcomeUnknown) {
		return err
	}
	if rerr := restoreSettings(); rerr != nil {
		return errors.Join(err, fmt.Errorf("put back the previous settings: %w", rerr))
	}
	if restoreDefinition != nil {
		if rerr := restoreDefinition(); rerr != nil {
			if errors.Is(err, rerr) { // bringUp's recovery reported it
				return err
			}
			return errors.Join(err, rerr)
		}
	}
	return fmt.Errorf("%w\nThe agent's settings are as they were.", err)
}

// runAgentRename is `agent rename OLD NEW`, which is `agent set OLD -name NEW`.
func runAgentRename(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("agent rename", flag.ContinueOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "Data directory of the node that offers the agent")
	force := fs.Bool("force", false, "Rename the agent even while it has a task running or waiting for an answer, which the change cancels")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), "usage: agentiscaled agent rename OLD NEW\n\nGives an agent this machine offers a new name in your network, as 'agentiscaled agent set OLD -name NEW' does.\nIt keeps its state; whatever calls it by its old name needs the new one.\n\n")
		fs.PrintDefaults()
	}
	rest, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(rest) != 2 {
		return errors.New("usage: agentiscaled agent rename OLD NEW")
	}
	return runAgentSet(ctx, []string{rest[0], "-name", rest[1], "-data-dir", *dataDir, "-force=" + strconv.FormatBool(*force)}, out)
}

// pickSavedAgent is the index of the saved agent that a command for one
// agent names in rest, or of the only one when it names none. verb says
// what the command does, for its errors.
func pickSavedAgent(s settings, dataDir string, rest []string, verb string) (int, error) {
	var i int
	switch {
	case len(rest) == 1:
		// The exact saved name picks the agent; the check below then says
		// where a refused one is fixed.
		i = slices.IndexFunc(s.Agents, func(a agentConfig) bool { return a.Name == rest[0] })
		if i < 0 {
			return 0, fmt.Errorf("this machine offers no agent named %s; see 'agentiscaled agent list'", caller.QuotedAgentName(rest[0]))
		}
	case len(s.Agents) == 0:
		return 0, errors.New("this machine offers no agent")
	case len(s.Agents) > 1:
		shown := make([]string, len(s.Agents))
		for i, a := range s.Agents {
			shown[i] = caller.ShownAgentName(a.Name)
		}
		return 0, fmt.Errorf("name the agent to %s: %s", verb, strings.Join(shown, ", "))
	}
	// However the agent was picked, a refused name is fixed or deleted in
	// the settings file, as agent list says.
	if name := s.Agents[i].Name; !caller.ValidAgentName(name) {
		return 0, fmt.Errorf("agent %s has an invalid name; %s", caller.ShownAgentName(name), fixInSettings(dataDir))
	}
	return i, nil
}

// warnIgnoredDefinition says which settings of the definition at path the
// runtime rt ignores, as `agent add` does.
func warnIgnoredDefinition(out io.Writer, def *agentDefinition, path, rt string) {
	if ignored := def.ignoredOn(rt); len(ignored) > 0 {
		fmt.Fprintf(out, "%s is a %s agent file: %s ignores its %s, and runs with its own default model and the agent's permissions.\n",
			filepath.Base(path), runtimeTitle(def.WrittenFor), rt, strings.Join(ignored, ", "))
	}
}
