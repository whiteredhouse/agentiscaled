package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// agentsChange is one change of a node's saved agents. Every change of them
// by `agent add`, `set`, `rename` and `remove` goes through apply, whoever
// makes it: the running node, which serves it in place (inPlace), or the
// command, which restarts the node with it (withRestart). What a change is
// on disk, and how it is taken back, is only here; the two differ only in
// how the node comes to serve what the settings say (agentServer).
type agentsChange struct {
	dataDir string
	// base is the revision of the agents the change was made from
	// (agentsRevision).
	base string
	// agents are all of the node's agents after the change, as saved.
	agents []agentConfig
	// definitions are, by agent ID, the definition files the change brings,
	// copied as the copies that the agents' Definition names.
	definitions map[string]string
	// warn says what the change left undone that no agent depends on.
	warn func(format string, args ...any)

	// before are the settings as they are when the change is applied, whose
	// agents are those of base.
	before settings
	// alsoGone are agents that before does not have, which the node served
	// until the change; an agentServer adds them.
	alsoGone []agentConfig
	// stillServed says that a node may go on serving an agent after the
	// change, until it is restarted by hand; nil when none does.
	stillServed func(name string) bool
}

// agentServer is how the node comes to serve the agents of a change.
type agentServer interface {
	// prepare gets the node ready for the change before its settings are
	// saved, or refuses it, having changed nothing. The definitions it
	// brings are in place.
	prepare(c *agentsChange) error
	// serve makes the node serve the agents of the settings, which have
	// the change. It gives a *standsError when it can't tell that no node
	// runs with the change.
	serve(c *agentsChange) error
	// takeBack is called when a change that prepare accepted failed for
	// err, and gives the error to report. The settings are as they were, and
	// the node is to serve what it served; or they could not be put back, for
	// stuck, and still have the change: no node may then go on running with
	// other agents than they have (rule I7).
	takeBack(c *agentsChange, err, stuck error) error
}

// standsError is a failure to serve a change after which a node may be
// running with it all the same. The change then stands: its settings are what
// such a node runs with, and what the next one to start serves.
type standsError struct{ err error }

func (e *standsError) Error() string {
	return e.err.Error() + "\nThe change is saved, since the node may already run with it: 'agentiscaled status' says whether it runs"
}

func (e *standsError) Unwrap() error { return e.err }

// apply makes the change, holding the settings lock from the check of its
// base until it is served or taken back, so no other writer of the settings
// comes in between:
//
//  1. The definitions it brings go beside those the settings name
//     (copyDefinitions), and a drain left under the ID of a new agent goes,
//     so that it starts out taking tasks.
//  2. Saving the settings makes the change: a node that starts from here on,
//     as after a crash, serves all of it, and one that starts before, none.
//  3. by makes the node serve it. If that fails, the settings, and what step
//     1 did, are put back. If the settings can't be, no node goes on running
//     with others: the next one to start serves the change. If a node may
//     run with the change all the same, it stands (standsError).
//  4. What no agent of the settings uses any more goes: the definitions, and
//     the drains of the agents removed. What a crash leaves of it is never
//     read, except a drain, which step 1 of a later change removes.
func (c *agentsChange) apply(ctx context.Context, by agentServer, out io.Writer) error {
	unlock, err := lockSettings(ctx, c.dataDir, out, false)
	if err != nil {
		return fmt.Errorf("lock the settings: %w", err)
	}
	defer unlock()
	var restoreSettings func() error
	if c.before, restoreSettings, err = loadSettingsToChange(c.dataDir); err != nil {
		return fmt.Errorf("load settings: %w", err)
	}
	// Only a change made from the agents as they are now: one made before
	// another change, as when its command gave up waiting while another
	// went on, would undo that change unseen. The rest of the settings, such
	// as the connected clients, stays as it is now.
	if agentsRevision(c.before.Agents) != c.base {
		return errors.New("this machine's agents changed while this command ran: see 'agentiscaled agent list' and run it again")
	}
	c.agents = slices.Clone(c.agents)
	if err := agentsTogether(c.agents, c.dataDir); err != nil {
		return err
	}

	drop, err := copyDefinitions(c.dataDir, c.agents, c.definitions)
	if err != nil {
		return err
	}
	dropDefinitions := func() {
		if err := drop(); err != nil {
			c.warn("Could not remove the new definition, which no agent uses: %v", err)
		}
	}
	if err := by.prepare(c); err != nil {
		dropDefinitions()
		return err
	}

	restoreDrains, err := c.liftDrains()
	if err == nil {
		after := c.before
		after.Agents = c.agents
		if err = saveSettings(c.dataDir, after); err != nil {
			err = fmt.Errorf("save settings: %w", err)
		} else {
			err = by.serve(c)
		}
	}
	var stands *standsError
	if errors.As(err, &stands) {
		c.tidy()
		return err
	}
	if err != nil {
		if stuck := restoreSettings(); stuck != nil {
			// What the settings name, which still have the change, stays.
			return by.takeBack(c, err, fmt.Errorf("put back the previous settings: %w", stuck))
		}
		dropDefinitions()
		if derr := restoreDrains(); derr != nil {
			c.warn("Could not put back the drain of an agent the settings don't have: %v", derr)
		}
		return by.takeBack(c, err, nil)
	}
	c.tidy()
	return nil
}

// hasAgent says that agents have the one with a's ID.
func hasAgent(agents []agentConfig, a agentConfig) bool {
	return slices.ContainsFunc(agents, func(o agentConfig) bool { return o.stateKey() == a.stateKey() })
}

// leaves says that the change leaves a, one of its agents, as it was, its
// definition included. Such an agent that can't start doesn't stop the
// change of another: the node serves it as unavailable.
func (c *agentsChange) leaves(a agentConfig) bool {
	return c.definitions[a.stateKey()] == "" && slices.ContainsFunc(c.before.Agents, func(o agentConfig) bool { return reflect.DeepEqual(o, a) })
}

// liftDrains lifts the drains left under the IDs of the change's new agents,
// such as by an agent whose node went on serving it once it was removed. An
// agent the settings have keeps its drain, also when the node does not serve
// it. restore puts them back.
func (c *agentsChange) liftDrains() (restore func() error, err error) {
	kept := map[string]drainMark{}
	restore = func() error {
		var errs []error
		for key, d := range kept {
			errs = append(errs, saveDrain(c.dataDir, key, d))
		}
		return errors.Join(errs...)
	}
	for _, a := range c.agents {
		key := a.stateKey()
		if hasAgent(c.before.Agents, a) {
			continue
		}
		d := loadDrain(drainPath(c.dataDir, key))
		if d == nil {
			continue
		}
		if _, err := removeDrain(c.dataDir, key); err != nil {
			return restore, fmt.Errorf("lift the drain of %s: %w", caller.ShownAgentName(a.effectiveName()), err)
		}
		kept[key] = *d
	}
	return restore, nil
}

// tidy removes what the change, once served, leaves behind: the state of a
// removed agent, which an agent added later under its ID must not take over,
// and the copy of a definition taken away or replaced. An agent a node goes
// on serving keeps its state.
func (c *agentsChange) tidy() {
	report := func(a agentConfig, what string, err error) {
		if err != nil {
			c.warn("Could not remove %s of %s: %v", what, caller.ShownAgentName(a.effectiveName()), err)
		}
	}
	for _, a := range slices.Concat(c.before.Agents, c.alsoGone) {
		if hasAgent(c.agents, a) || c.stillServed != nil && c.stillServed(a.effectiveName()) {
			continue
		}
		report(a, "the definition", removeDefinitionCopies(c.dataDir, a.stateKey()))
		_, err := removeDrain(c.dataDir, a.stateKey())
		report(a, "the drain", err)
	}
	for _, a := range c.agents {
		report(a, "a previous definition", removeOtherDefinitionCopies(c.dataDir, a.stateKey(), a.Definition))
	}
}
