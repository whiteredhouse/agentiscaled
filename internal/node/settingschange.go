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

// settingsChange is one change of a node's settings that a node is to serve:
// of its agents, by `agent add`, `set`, `rename` and `remove` (agentsChange),
// or of all of them, by `up`. Each goes through apply, whoever makes it: the
// running node, which serves it in place (inPlace), or a command, which stops
// the background service for it and starts it again (withRestart, withUp).
// What a change is on disk, and how it is taken back, is only here; they
// differ only in how the node comes to serve what the settings say
// (settingsServer).
type settingsChange struct {
	dataDir string
	// before are the settings as they are, none for a node being set up, and
	// restore puts them back (loadSettingsToChange).
	before  settings
	restore func() error
	// after are the settings after the change.
	after settings
	// definitions are, by agent ID, the definition files the change brings,
	// copied as the copies that the agents' Definition names.
	definitions map[string]string
	// warn says what the change left undone that no agent depends on.
	warn func(format string, args ...any)

	// alsoGone are agents that before does not have, which the node served
	// until the change; a settingsServer adds them.
	alsoGone []agentConfig
	// stillServed says that a node may go on serving an agent after the
	// change, until it is restarted by hand; nil when none does.
	stillServed func(name string) bool
}

// settingsServer is how the node comes to serve the settings of a change.
type settingsServer interface {
	// prepare gets the node ready for the change before its settings are
	// saved, or refuses it, with the node serving what it did. It may
	// complete c.after. The definitions the change brings are in place.
	prepare(c *settingsChange) error
	// serve makes the node serve the settings, which have the change. It
	// gives a *standsError when the change is to stay though it failed, as
	// when it can't tell that no node runs with it.
	serve(c *settingsChange) error
	// takeBack is called when a change that prepare accepted failed for
	// err, and gives the error to report. The settings are as they were, and
	// the node is to serve what it served; or they could not be put back, for
	// stuck, and still have the change: no node may then go on running with
	// other settings than these (rule I7).
	takeBack(c *settingsChange, err, stuck error) error
}

// standsError is a failure to serve a change that stands all the same: its
// settings stay saved, and are what the next node to start serves, and one
// that already runs with them.
type standsError struct{ err error }

func (e *standsError) Error() string { return e.err.Error() }

func (e *standsError) Unwrap() error { return e.err }

// agentsChange is a settingsChange of the node's agents alone.
type agentsChange struct {
	dataDir string
	// base is the revision of the agents the change was made from
	// (agentsRevision).
	base string
	// agents are all of the node's agents after the change, as saved.
	agents      []agentConfig
	definitions map[string]string
	warn        func(format string, args ...any)
}

// apply makes the change (settingsChange.apply), holding the settings lock
// from the check of its base on.
func (a agentsChange) apply(ctx context.Context, by settingsServer, out io.Writer) error {
	unlock, err := lockSettings(ctx, a.dataDir, out, false)
	if err != nil {
		return fmt.Errorf("lock the settings: %w", err)
	}
	defer unlock()
	before, restore, err := loadSettingsToChange(a.dataDir)
	if err != nil {
		return fmt.Errorf("load settings: %w", err)
	}
	// Only a change made from the agents as they are now: one made before
	// another change, as when its command gave up waiting while another
	// went on, would undo that change unseen. The rest of the settings, such
	// as the connected clients, stays as it is now.
	if agentsRevision(before.Agents) != a.base {
		return errors.New("this machine's agents changed while this command ran: see 'agentiscaled agent list' and run it again")
	}
	after := before
	after.Agents = slices.Clone(a.agents)
	c := settingsChange{dataDir: a.dataDir, before: before, restore: restore, after: after, definitions: a.definitions, warn: a.warn}
	return c.apply(by)
}

// apply makes the change. Its caller holds the settings lock from its read of
// before until apply returns, with the change served or taken back, so no
// other writer of the settings comes in between:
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
func (c *settingsChange) apply(by settingsServer) error {
	// What the node would refuse to start with is refused before anything
	// is saved or stopped.
	if err := agentsTogether(c.after.Agents, c.dataDir); err != nil {
		return err
	}

	drop, err := copyDefinitions(c.dataDir, c.after.Agents, c.definitions)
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
		if err = saveSettings(c.dataDir, c.after); err != nil {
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
		if stuck := c.restore(); stuck != nil {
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
func (c *settingsChange) leaves(a agentConfig) bool {
	return c.definitions[a.stateKey()] == "" && slices.ContainsFunc(c.before.Agents, func(o agentConfig) bool { return reflect.DeepEqual(o, a) })
}

// liftDrains lifts the drains left under the IDs of the change's new agents,
// such as by an agent whose node went on serving it once it was removed. An
// agent the settings have keeps its drain, also when the node does not serve
// it. restore puts them back.
func (c *settingsChange) liftDrains() (restore func() error, err error) {
	kept := map[string]drainMark{}
	restore = func() error {
		var errs []error
		for key, d := range kept {
			errs = append(errs, saveDrain(c.dataDir, key, d))
		}
		return errors.Join(errs...)
	}
	for _, a := range c.after.Agents {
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
func (c *settingsChange) tidy() {
	report := func(a agentConfig, what string, err error) {
		if err != nil {
			c.warn("Could not remove %s of %s: %v", what, caller.ShownAgentName(a.effectiveName()), err)
		}
	}
	for _, a := range slices.Concat(c.before.Agents, c.alsoGone) {
		if hasAgent(c.after.Agents, a) || c.stillServed != nil && c.stillServed(a.effectiveName()) {
			continue
		}
		report(a, "the definition", removeDefinitionCopies(c.dataDir, a.stateKey()))
		_, err := removeDrain(c.dataDir, a.stateKey())
		report(a, "the drain", err)
	}
	for _, a := range c.after.Agents {
		report(a, "a previous definition", removeOtherDefinitionCopies(c.dataDir, a.stateKey(), a.Definition))
	}
}
