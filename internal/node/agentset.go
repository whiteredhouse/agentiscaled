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
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// agentSetFlags are the flags of `agent set` that change a setting, as
// opposed to those that say how (-data-dir, -force, -y).
var agentSetFlags = []string{"name", "runtime", "acp", "dir", "description", "command", "definition", "model", "dir-instructions", "dir-skills", "owner-config", "network", "isolation"}

// runAgentSet is `agent set`: it changes the settings of an agent this
// machine offers that it is given, and keeps the rest, the agent's state
// (its ID, private sign-in, drain and delivery history) too. `agent add`
// only adds, so that a mistyped name never changes another agent.
func runAgentSet(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("agent set", flag.ContinueOnError)
	dataDir := nodestate.DataDirFlags(fs, "Data directory of the node that offers the agent")
	name := fs.String("name", "", "New name of the agent in your network; callers that use the old name must use this one")
	runtimeFlag := fs.String("runtime", "", "Runtime that runs the agent's tasks ("+strings.Join(runtimeNames(), ", ")+"); a new runtime takes its own default command unless -command is given")
	dir := fs.String("dir", "", "Directory the agent works in")
	description := fs.String("description", "", "What the agent does, as other agents see it on its card; -description= takes the runtime's")
	command := fs.String("command", "", "Command of the agent CLI; for acp, the command line that starts the agent on stdio, split into words as in a shell, so a part with a space or a backslash is quoted; -command= takes the runtime's")
	acp := fs.Bool("acp", false, acpFlagUsage+"; -acp=false goes back to headless runs, and either takes the mode's default command unless -command is given")
	model := fs.String("model", "", modelFlagUsage+"; -model= takes the default")
	definition := fs.String("definition", "", "Subagent definition that gives the agent its role (.claude/agents/NAME.md or .codex/agents/NAME.toml), copied as 'agent add' copies it, also to take a changed file; -definition= takes the role away")
	var policy agentPolicy
	fs.BoolVar(&policy.DirInstructions, "dir-instructions", true, "Let the agent load the instruction files (AGENTS.md, CLAUDE.md) of its directory; =false ignores them")
	fs.BoolVar(&policy.DirSkills, "dir-skills", true, "Let the agent load the skills of its directory; =false turns them off")
	fs.BoolVar(&policy.OwnerConfig, "owner-config", true, "Run the agent with your own configuration of its runtime, as this shell finds it (such as CODEX_HOME); =false uses an isolated configuration in the node's data directory")
	network := fs.Bool("network", true, networkFlagUsage("-owner-config"))
	isolation := fs.String("isolation", "", isolationFlagUsage("-owner-config"))
	force := fs.Bool("force", false, "Change the agent even while it has a task running or waiting for an answer, which the change cancels")
	assumeYes := fs.Bool("y", false, "Ask nothing, such as to sign a new runtime in")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), "usage: agentiscaled agent set [NAME] -FLAG VALUE ...\n\nChanges the settings it is given of an agent this machine offers and keeps the rest,\nand the agent's state: its private sign-in, drain and delivery history. NAME may be\nleft out when this machine offers one agent. A running node applies the change in place;\nits other agents keep their tasks.\n\n")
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
	if !dataDirGiven(fs) {
		noteCurrentNode(out, dataAbs)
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

	// The change stops the agent, which cancels its tasks. Asked now, so
	// that the command stops before any question; the node asks again as
	// it stops the agent (agentHost.reload), and a restart, which stops
	// every agent, asks about all of them (saveAndRestart).
	if !*force {
		if err := busyAgentsError(ctx, dataAbs, false, old.Name); err != nil {
			return err
		}
	}

	runtimeChanged := false
	if set["runtime"] {
		rt := *runtimeFlag
		if _, ok := runtimes[rt]; !ok {
			return fmt.Errorf("-runtime %q: unknown (have %s)", *runtimeFlag, strings.Join(runtimeNames(), ", "))
		}
		runtimeChanged = rt != old.Runtime
		a.Runtime = rt
	}
	// Another runtime runs headless unless -acp says otherwise; -acp
	// alone changes how this one runs.
	if runtimeChanged {
		a.ACP = false
	}
	if set["acp"] {
		a.ACP = *acp
	}
	// -acp, either way, is only for a runtime whose CLI has an ACP agent,
	// so that -acp=false never resets another runtime's command.
	acpLine := ""
	if a.ACP || set["acp"] {
		if acpLine, err = runtimeACPCommand(a.Runtime); err != nil {
			return err
		}
	}
	// Another runtime's command is not this one's, nor is a headless
	// run's an ACP agent's; -acp or -acp=false, given at all, takes the
	// mode's default command, as its usage says.
	if (runtimeChanged || set["acp"]) && !set["command"] {
		a.Command, a.Args = "", nil
		if a.ACP {
			if a.Command, a.Args, err = splitACPCommand(acpLine); err != nil {
				return err
			}
		}
	}
	if set["model"] {
		a.Model = *model
	}
	if err := checkModel(a.modelRuntime(), a.Model); err != nil {
		if !set["model"] {
			return fmt.Errorf("%w, or take the agent's model away with -model=", err)
		}
		return err
	}
	if runtimeChanged && a.Model != "" && !set["model"] {
		fmt.Fprintf(out, "The agent keeps its model %s on %s; -model sets another, -model= takes it away.\n", a.Model, a.Runtime)
	}
	if set["command"] {
		a.Command, a.Args = *command, nil
		line := *command
		// -command= takes the runtime's, which for -acp is its ACP line.
		if line == "" && a.ACP {
			line = acpLine
		}
		if a.runsACP() {
			if a.Command, a.Args, err = splitACPCommand(line); err != nil {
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
	if set["network"] {
		a.NoNetwork = !*network
	}
	if set["isolation"] {
		if err := checkIsolationLevel("-isolation", *isolation); err != nil {
			return err
		}
		a.Isolation = *isolation
	}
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
	unlock = once(unlock)
	defer unlock()
	if now, err := loadSettings(dataAbs); err != nil || !reflect.DeepEqual(now.Agents, s.Agents) {
		return errors.New("this machine's agents changed while this command ran: see 'agentiscaled agent list' and run it again")
	}
	// A new runtime, the agent's own configuration in place of the
	// owner's, or a new level (an os agent may sign in another way) may
	// need a sign-in, which a terminal can take now.
	isolationChanged := a.isolation() != old.isolation()
	if !*assumeYes && interactive() && (runtimeChanged || ownerConfigChanged || isolationChanged) {
		ask := &wizard{in: bufio.NewReader(os.Stdin), out: out}
		offer := &agentOffer{runtime: a.Runtime, acp: a.ACP, name: a.Name, command: a.Command, args: a.Args, agentDir: a.Dir, dataDir: dataAbs, policy: a.policy(), isolation: a.Isolation, id: key}
		if err := ask.prepareAgent(ctx, offer); err != nil {
			return err
		}
	}

	// The agent takes the place of the one with its ID, checked as the
	// node starts it; a new definition is copied into its state only as
	// the change is applied, and checked now from its file.
	next := config{dataDir: dataAbs, agents: slices.Clone(s.Agents)}
	var definitions map[string]string
	checked := a
	if defPath != "" {
		checked.Definition = ""
		definitions = map[string]string{key: defPath}
	}
	if err := addAgent(ctx, &next, checked, !s.Foreground, !shellEnv, agentUpdate); err != nil {
		return err
	}
	if defPath != "" {
		i := slices.IndexFunc(next.agents, func(o agentConfig) bool { return o.stateKey() == key })
		if next.agents[i].Definition, err = definitionCopyOf(dataAbs, key, defPath); err != nil {
			return err
		}
	}
	if err := agentsTogether(next.agents, dataAbs); err != nil {
		return err
	}
	live, err := applyAgents(ctx, agentEdit{dataDir: dataAbs, saved: s, agents: next.agents, definitions: definitions, force: *force, unlock: unlock}, out)
	if err != nil {
		return err
	}
	if note := agentLayerNote(a); note != "" && (a.Runtime != old.Runtime || a.isolation() != old.isolation()) {
		fmt.Fprintf(out, "\n%s\n", note)
	}
	// A node that serves its agents until it is restarted by hand does
	// not serve the change yet.
	switch {
	case !live && a.Name != old.Name:
		fmt.Fprintf(out, "\nAgent %s becomes %s in your network when the node next starts. Whatever calls it as %s, such as a script, prompt, workflow or task reference from before, then needs the new name.\n", old.Name, a.Name, old.Name)
	case !live:
		fmt.Fprintf(out, "\nThe change of agent %q is saved; the node serves it when it next starts.\n", a.Name)
	case a.Name != old.Name:
		fmt.Fprintf(out, "\nAgent %s is now %s in your network. Whatever calls it as %s, such as a script, prompt, workflow or task reference from before, needs the new name.\n", old.Name, a.Name, old.Name)
	default:
		fmt.Fprintf(out, "\nYour network has the changed agent %q from this machine.\n", a.Name)
	}
	if loadDrain(drainPath(dataAbs, key)) != nil {
		fmt.Fprintf(out, "It is still drained; 'agentiscaled agent undrain %s' lets it take new tasks.\n", a.Name)
	}
	// The console's channel rules name the agent by its ID, which the
	// change keeps; they send it nothing for a channel it no longer takes,
	// from when the node serves the change.
	if note := lostTriggersNote(a.Name, triggersOf(old), triggersOf(a), live); note != "" {
		fmt.Fprintln(out, note)
	}
	return nil
}

// triggerSourceNames are the trigger sources as the console names them.
var triggerSourceNames = map[string]string{
	triggerGitHub:  "GitHub",
	triggerSlack:   "Slack",
	triggerWebhook: "webhook",
}

// lostTriggersNote says which trigger sources agent name took before a
// change (before) and takes no longer (after), as triggersOf gives them,
// or "" when it lost none. When the node does not serve the change yet
// (live false), the note says the agent stops taking them when the node
// next starts. It names no runtime: which runtimes take which channel is the
// standard's (channelRules, runtimeRules).
func lostTriggersNote(name string, before, after []string, live bool) string {
	var lost []string
	for _, source := range before {
		if !slices.Contains(after, source) {
			lost = append(lost, triggerSourceNames[source])
		}
	}
	if len(lost) == 0 {
		return ""
	}
	channels, rules := joinWords(lost, "or"), joinWords(lost, "and")
	const why = "an agent takes them only with -owner-config=false -network=false, on a runtime that takes them (CHANNELS in 'agentiscaled runtime list')."
	if !live {
		return fmt.Sprintf("Agent %q will no longer take %s events when the node next starts: %s From then on its %s rules on the console's Channels page send it nothing until it takes them again or the rules name another agent.", name, channels, why, rules)
	}
	return fmt.Sprintf("Agent %q no longer takes %s events: %s Its %s rules on the console's Channels page send it nothing until it takes them again or the rules name another agent.", name, channels, why, rules)
}

// joinWords joins words as a sentence lists them: "a", "a or b",
// "a, b or c".
func joinWords(words []string, conj string) string {
	if len(words) <= 1 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " " + conj + " " + words[len(words)-1]
}

// busyAgentsError says which agents of the node running from dataDir, of
// only when given, have a task running or waiting for an answer, which a
// restart of the node would cancel, or nil when none has. A node that
// does not answer is idle only when no node runs: nodeRuns says a node
// with agents runs, such as its background service, and then it must say
// what its agents do.
func busyAgentsError(ctx context.Context, dataDir string, nodeRuns bool, only ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	activity, answer := askNodeActivity(ctx, dataDir)
	switch answer {
	case nodeAnswered:
	case nodeSilent, nodeNoActivity:
		// No node runs, or one from before activity reports, which
		// cannot say: nothing stops the change, unless the node's
		// service says it runs agents, which may be busy.
		if !nodeRuns {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("the node's background service runs, but the node did not say what its agents are doing, and restarting it may cancel their tasks: run the command again once it answers, or restart it anyway with -force")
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

// runAgentRename is `agent rename OLD NEW`, which is `agent set OLD -name NEW`.
func runAgentRename(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("agent rename", flag.ContinueOnError)
	dataDir := nodestate.DataDirFlags(fs, "Data directory of the node that offers the agent")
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
	// agent set is given the directory, and so would not say it.
	if !dataDirGiven(fs) {
		noteCurrentNode(out, *dataDir)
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
