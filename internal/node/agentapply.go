package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
)

// agentEdit is a change of a node's agents, which `agent add`, `set`,
// `rename` and `remove` make under the settings lock (applyAgents).
type agentEdit struct {
	dataDir string
	// saved are the node's settings as the command read them under the
	// lock.
	saved settings
	// agents are all of the node's agents after the change, as saved.
	agents []agentConfig
	// definitions are, by agent ID, the definition files copied into
	// those agents' state, as 'agent add -definition' does.
	definitions map[string]string
	// force stops agents that have a task running or waiting for an
	// answer, which the change cancels.
	force bool
	// unlock gives back the settings lock the command took to read saved
	// and check the change: applyAgents gives it up before it asks the
	// node, whose reload takes it, and saveAndRestart takes it again.
	// Calling it more than once does nothing.
	unlock func()
}

// applyAgents applies a change of a node's agents. A running node that
// serves the agents of its settings applies it itself, in place: it keeps
// the agents the change leaves, their tasks included, and saves the
// settings once it serves the change (agentHost.reload). Only when no
// node can, because none runs, it serves no agent before or after the
// change, or it is from before reloads, does the command save the
// settings and restart the node, which stops every agent
// (saveAndRestart).
func applyAgents(ctx context.Context, e agentEdit, out io.Writer) error {
	// Every writer of the settings holds their lock: the node takes it
	// for its reload, which refuses a change made from settings that
	// changed meanwhile (reloadRequest.Base), and saveAndRestart takes it
	// again and checks the same.
	if e.unlock != nil {
		e.unlock()
	}
	if len(e.agents) > 0 {
		answer, err := askNodeReload(ctx, e.dataDir, reloadRequest{Agents: e.agents, Definitions: e.definitions, Base: agentsRevision(e.saved.Agents), Force: e.force})
		var rerr *reloadError
		switch {
		case err == nil && answer.Revision != agentsRevision(e.agents):
			// Only a node that knows every setting of the change gets
			// it (askNodeReload), so this one saved something else.
			return fmt.Errorf("the running node applied the change, but not as it was sent: see 'agentiscaled agent list', and restart the node with '%s'", upCommand(e.dataDir))
		case err == nil:
			fmt.Fprintln(out, "The running node applied the change without a restart; its other agents kept their tasks.")
			return nil
		case errors.Is(err, errReloadUnavailable):
		case errors.As(err, &rerr) && rerr.Kind == reloadUnknown:
			return fmt.Errorf("the running node's answer was lost (%v), so the change may or may not be applied; the node's settings say which, as 'agentiscaled agent list' shows", err)
		case errors.As(err, &rerr) && rerr.Kind == reloadPartial:
			return fmt.Errorf("the running node could not apply the change, nor take it all back: %w\nIts settings are as they were; '%s' restarts it with them", err, upCommand(e.dataDir))
		default:
			// Refused: the node serves what it served, and its settings
			// and the agents' state are as they were.
			return fmt.Errorf("%w\nThe node serves its agents as it did; their settings are as they were.", err)
		}
	}
	// A command cancelled meanwhile restarts nothing.
	if err := ctx.Err(); err != nil {
		return err
	}
	return saveAndRestart(ctx, e, out)
}

// saveAndRestart applies a change of a node's agents that no running node
// applies in place: it saves the settings and the definitions and
// restarts the node's background service, after the busy check of every
// agent, which the restart stops, unless force: the last step before the
// stop, so that no agent checked before it can have begun a task since.
// If the restart fails, it
// puts the settings and definitions back as they were before the previous
// service starts again, which reads them. A node that runs without the
// background service takes the change when it is next started.
func saveAndRestart(ctx context.Context, e agentEdit, out io.Writer) error {
	dir := e.dataDir
	unlock, err := lockSettings(ctx, dir, out, false)
	if err != nil {
		return err
	}
	defer unlock()
	// The change was made from the agents the command read; the rest of
	// the settings, such as the connected clients, are as they are now,
	// and are what a failed restart puts back.
	now, err := loadSettings(dir)
	if err != nil {
		return fmt.Errorf("load settings: %w", err)
	}
	if agentsRevision(now.Agents) != agentsRevision(e.saved.Agents) {
		return errors.New("this machine's agents changed while this command ran: see 'agentiscaled agent list' and run it again")
	}
	e.saved = now
	svc := newService(dir)
	installed := svc != nil && !e.saved.Foreground && svc.installed()
	running := false
	if installed {
		_, running = svc.state(context.Background())
	}
	// A restart stops every agent, also one done by hand. A service that
	// runs agents must say that none is busy (busyCheck).
	busyCheck := func() error {
		if e.force {
			return nil
		}
		return busyAgentsError(ctx, dir, running && len(e.saved.Agents) > 0)
	}
	if !installed {
		if err := busyCheck(); err != nil {
			return err
		}
	}
	keyOf := func(a agentConfig) string {
		a.Name = a.effectiveName()
		return a.stateKey()
	}
	has := func(agents []agentConfig, key string) bool {
		return slices.ContainsFunc(agents, func(a agentConfig) bool { return keyOf(a) == key })
	}
	// A restart starts every agent again, so the ones the change leaves
	// must pass their checks too; checked as copies, so that what the
	// check resolves is not saved. A node restarted by hand checks them
	// when it starts.
	for _, a := range e.agents {
		if !installed {
			break
		}
		i := slices.IndexFunc(e.saved.Agents, func(o agentConfig) bool { return keyOf(o) == keyOf(a) })
		if i < 0 || !reflect.DeepEqual(e.saved.Agents[i], a) {
			continue
		}
		if err := checkSavedAgent(ctx, &a, dir, true); err != nil {
			return err
		}
	}
	// A node that runs but cannot reload, such as one run with -agent,
	// serves its agents until it restarts: a new agent must not take the
	// name, and the state, of one it still serves.
	served := map[string]bool{}
	if !installed {
		if activity, answer := askNodeActivity(ctx, dir); answer == nodeAnswered {
			for name := range activity {
				served[name] = true
			}
		}
		for _, a := range e.agents {
			if !has(e.saved.Agents, keyOf(a)) && served[a.effectiveName()] {
				return fmt.Errorf("the running node still offers an agent named %s until it restarts: restart it first, or pick another name", caller.QuotedAgentName(a.effectiveName()))
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	var restores []func() error
	undoDefinitions := func() error {
		var errs []error
		for _, restore := range restores {
			errs = append(errs, restore())
		}
		return errors.Join(errs...)
	}
	for _, key := range slices.Sorted(maps.Keys(e.definitions)) {
		restores = append(restores, keepDefinitionCopies(dir, key))
		if _, err := copyDefinition(dir, key, e.definitions[key]); err != nil {
			return errors.Join(err, undoDefinitions())
		}
	}
	next := e.saved
	next.Agents = e.agents
	if err := saveSettings(dir, next); err != nil {
		return errors.Join(fmt.Errorf("save settings: %w", err), undoDefinitions())
	}
	// What the change leaves behind, once no node serves it: the state of
	// a removed agent, which an agent added later under its ID must not
	// take over, and the copy of a definition taken away. A new agent
	// starts out taking tasks, whatever an agent of its ID left before.
	tidy := func() {
		for _, a := range e.saved.Agents {
			if key := keyOf(a); !has(e.agents, key) && !served[a.effectiveName()] {
				removeDefinitionCopies(dir, key)
				if _, err := removeDrain(dir, key); err != nil {
					fmt.Fprintf(out, "Could not lift the drain of %s: %v\n", caller.ShownAgentName(a.Name), err)
				}
			}
		}
		for _, a := range e.agents {
			key := keyOf(a)
			if a.Definition == "" {
				removeDefinitionCopies(dir, key)
			}
			if !has(e.saved.Agents, key) {
				_, _ = removeDrain(dir, key)
			}
		}
	}

	if !installed {
		// A node run in the foreground serves its agents until it is
		// restarted by hand, and reads their state until then.
		tidy()
		fmt.Fprintf(out, "Restart the node to apply it: agentiscaled run -data-dir %s\n", shellQuote(dir))
		return nil
	}
	exe, err := stableExecutable()
	if err != nil {
		return errors.Join(err, putBack(dir, e.saved, undoDefinitions))
	}
	if err := busyCheck(); err != nil {
		return errors.Join(err, putBack(dir, e.saved, undoDefinitions))
	}
	// A command cancelled by now, -force or not, stops nothing.
	if err := ctx.Err(); err != nil {
		return errors.Join(err, putBack(dir, e.saved, undoDefinitions))
	}
	if err := svc.stop(); err != nil {
		return errors.Join(err, putBack(dir, e.saved, undoDefinitions))
	}
	if err := svc.start(serviceSpec{exe: exe, dataDir: dir, path: next.Path}); err != nil {
		errs := []error{fmt.Errorf("restart the background service: %w", err)}
		if perr := putBack(dir, e.saved, undoDefinitions); perr != nil {
			errs = append(errs, perr, errors.New("the previous background service was not restarted, since it would not find its agents' definitions"))
			return errors.Join(errs...)
		}
		if running {
			if serr := svc.start(serviceSpec{exe: exe, dataDir: dir, path: e.saved.Path}); serr != nil {
				errs = append(errs, fmt.Errorf("start the previous background service: %w", serr))
			} else {
				fmt.Fprintln(out, "Restored the previous background service and settings.")
			}
		}
		return fmt.Errorf("%w\nThe agents' settings are as they were.", errors.Join(errs...))
	}
	tidy()
	fmt.Fprintf(out, "Restarted %s.\n", svc.name())
	return nil
}

// putBack saves the settings as they were and puts the definitions back,
// after a change that failed.
func putBack(dataDir string, saved settings, undoDefinitions func() error) error {
	if err := saveSettings(dataDir, saved); err != nil {
		return fmt.Errorf("put back the previous settings: %w", err)
	}
	return undoDefinitions()
}

// errReloadUnavailable says no node running from dataDir changes its
// agents in place: none runs, it serves no agent (no local agent API), it
// serves agents given on its command line, or it is from before reloads.
// The command saves the settings and restarts it instead.
var errReloadUnavailable = errors.New("the node cannot change its agents in place")

// reloadTimeout bounds a reload, which may wait for the settings lock
// (settingsLockWait) while another command holds it, checks each changed
// agent's runtime and offers it to the network, which waits for a router.
// A reload the command stops waiting for may still be applied; the
// revision it carries keeps a later change from undoing it unseen.
var reloadTimeout = 5 * time.Minute

// nodeKnowsSettings asks the node whether it knows every setting of
// agents (reloadSupport), before anything is sent: errReloadUnavailable
// when it does not, or predates the question, so that the command restarts
// it from the settings, with this version, rather than have it save the
// change without what it does not know.
func nodeKnowsSettings(ctx context.Context, client *http.Client, agents []agentConfig) error {
	used, err := settingsUsed(agents)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://agentiscaled/agents/reload", nil)
	if err != nil {
		return errReloadUnavailable
	}
	resp, err := client.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" || noNodeListens(err) || errors.Is(err, os.ErrPermission) {
			return errReloadUnavailable
		}
		// Nothing was sent: the node changed nothing.
		return &reloadError{Kind: reloadRefused, Err: "no answer from the node: " + err.Error()}
	}
	defer resp.Body.Close()
	var support reloadSupport
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&support) != nil {
		return errReloadUnavailable
	}
	for _, name := range used {
		if !slices.Contains(support.Settings, name) {
			return errReloadUnavailable
		}
	}
	return nil
}

// askNodeReload asks the node running from dataDir to serve the agents of
// req and save them in its settings (agentHost.reload). Its error is a
// *reloadError when the node answered why not or its answer was lost
// (reloadUnknown), and errReloadUnavailable when it cannot reload.
func askNodeReload(ctx context.Context, dataDir string, r reloadRequest) (reloadAnswer, error) {
	// A reload asked is seen through: the node goes on with it whatever
	// the command does, so the command waits for what it did.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reloadTimeout)
	defer cancel()
	client := nodeclient.SocketClient(filepath.Join(dataDir, localAgentSocketName))
	defer client.CloseIdleConnections()
	if err := nodeKnowsSettings(ctx, client, r.Agents); err != nil {
		return reloadAnswer{}, err
	}
	body, err := json.Marshal(r)
	if err != nil {
		return reloadAnswer{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://agentiscaled/agents/reload", bytes.NewReader(body))
	if err != nil {
		return reloadAnswer{}, errReloadUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		// A dial that failed sent nothing: no node took the request, as
		// when none listens, this user may not use its socket, or the
		// socket's path is too long for one (EINVAL, as a long temporary
		// directory on macOS gives).
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" || noNodeListens(err) || errors.Is(err, os.ErrPermission) {
			return reloadAnswer{}, errReloadUnavailable
		}
		return reloadAnswer{}, &reloadError{Kind: reloadUnknown, Err: "no answer from the node: " + err.Error()}
	}
	defer resp.Body.Close()
	limited := io.LimitReader(resp.Body, 1<<20)
	switch resp.StatusCode {
	case http.StatusOK:
		var answer reloadAnswer
		if err := json.NewDecoder(limited).Decode(&answer); err != nil {
			return reloadAnswer{}, &reloadError{Kind: reloadUnknown, Err: "the node's answer cannot be read"}
		}
		return answer, nil
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return reloadAnswer{}, errReloadUnavailable
	}
	var rerr reloadError
	if err := json.NewDecoder(limited).Decode(&rerr); err != nil || rerr.Kind == "" {
		return reloadAnswer{}, &reloadError{Kind: reloadUnknown, Err: fmt.Sprintf("the node answered %s", resp.Status)}
	}
	return reloadAnswer{}, &rerr
}
