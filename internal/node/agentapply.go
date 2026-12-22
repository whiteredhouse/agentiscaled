package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
func applyAgents(ctx context.Context, e agentEdit, out io.Writer) (live bool, err error) {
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
			// A node that took the change (reloadPath) knows every
			// setting of it, so this one saved something else.
			return false, fmt.Errorf("the running node applied the change, but not as it was sent: see 'agentiscaled agent list', and restart the node with %s", quoteCommand(upCommand(e.dataDir)))
		case err == nil:
			fmt.Fprintln(out, "The running node applied the change without a restart; its other agents kept their tasks.")
			return true, nil
		case errors.Is(err, errReloadUnavailable):
		case errors.As(err, &rerr) && rerr.Kind == reloadUnknown:
			return false, fmt.Errorf("the running node's answer was lost (%v), so the change may or may not be applied; the node's settings say which, as 'agentiscaled agent list' shows", err)
		case errors.As(err, &rerr) && rerr.Kind == reloadPartial:
			return false, fmt.Errorf("the running node could not apply the change, nor take it all back: %w\nIts settings are as they were; %s restarts it with them", err, quoteCommand(upCommand(e.dataDir)))
		default:
			// Refused: the node serves what it served, and its settings
			// and the agents' state are as they were.
			return false, fmt.Errorf("%w\nThe node serves its agents as it did; their settings are as they were.", err)
		}
	}
	// A command cancelled meanwhile restarts nothing.
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return saveAndRestart(ctx, e, out)
}

// saveAndRestart applies a change of a node's agents that no running node
// applies in place: it saves the settings and the definitions and
// restarts the node's background service, after the busy check of every
// agent, which the restart stops, unless force: the last step before the
// stop, so that no agent checked before it can have begun a task since.
// If the restart fails, it puts the settings back as they were before the
// previous service starts again, which reads them. A node that runs without
// the background service takes the change when it is next started.
func saveAndRestart(ctx context.Context, e agentEdit, out io.Writer) (live bool, err error) {
	dir := e.dataDir
	unlock, err := lockSettings(ctx, dir, out, false)
	if err != nil {
		return false, err
	}
	defer unlock()
	// The change was made from the agents the command read; the rest of
	// the settings, such as the connected clients, are as they are now,
	// and are what a failed restart puts back.
	now, err := loadSettings(dir)
	if err != nil {
		return false, fmt.Errorf("load settings: %w", err)
	}
	if agentsRevision(now.Agents) != agentsRevision(e.saved.Agents) {
		return false, errors.New("this machine's agents changed while this command ran: see 'agentiscaled agent list' and run it again")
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
			return false, err
		}
	}
	keyOf := agentConfig.stateKey
	has := func(agents []agentConfig, key string) bool {
		return slices.ContainsFunc(agents, func(a agentConfig) bool { return keyOf(a) == key })
	}
	// A restart starts every agent again. One the change leaves as it is
	// that can't start does not stop the change of another: out says why,
	// and the node serves it as unavailable. They are checked as copies, so
	// that what the check resolves is not saved. A node restarted by hand
	// checks them when it starts.
	for _, a := range e.agents {
		if !installed {
			break
		}
		i := slices.IndexFunc(e.saved.Agents, func(o agentConfig) bool { return keyOf(o) == keyOf(a) })
		if i < 0 || !reflect.DeepEqual(e.saved.Agents[i], a) {
			continue
		}
		if err := checkKeptAgent(ctx, &a, dir, true, out); err != nil {
			return false, err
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
				return false, fmt.Errorf("the running node still offers an agent named %s until it restarts: restart it first, or pick another name", caller.QuotedAgentName(a.effectiveName()))
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return false, err
	}
	dropDefinitions, err := copyDefinitions(dir, e.agents, e.definitions)
	if err != nil {
		return false, err
	}
	next := e.saved
	// The node this restarts may start while this command still holds the
	// settings lock, and so give no agent an ID (saveAgentUIDs): every
	// agent saved before IDs gets one here, not only the changed one.
	next.Agents = slices.Clone(e.agents)
	giveAgentUIDs(next.Agents)
	if err := saveSettings(dir, next); err != nil {
		return false, errors.Join(fmt.Errorf("save settings: %w", err), dropDefinitions())
	}
	// What the change leaves behind, once no node serves it: the state of
	// a removed agent, which an agent added later under its ID must not
	// take over, and the copy of a definition taken away or replaced. A new
	// agent starts out taking tasks, whatever an agent of its ID left
	// before.
	tidy := func() {
		report := func(a agentConfig, err error) {
			if err != nil {
				fmt.Fprintf(out, "Could not remove a definition %s no longer uses: %v\n", caller.ShownAgentName(a.effectiveName()), err)
			}
		}
		for _, a := range e.saved.Agents {
			if key := keyOf(a); !has(e.agents, key) && !served[a.effectiveName()] {
				report(a, removeDefinitionCopies(dir, key))
				if _, err := removeDrain(dir, key); err != nil {
					fmt.Fprintf(out, "Could not lift the drain of %s: %v\n", caller.ShownAgentName(a.Name), err)
				}
			}
		}
		for _, a := range e.agents {
			key := keyOf(a)
			report(a, removeOtherDefinitionCopies(dir, key, a.Definition))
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
		return false, nil
	}
	exe, err := stableExecutable()
	if err != nil {
		return false, errors.Join(err, putBack(dir, e.saved, dropDefinitions, out))
	}
	if err := busyCheck(); err != nil {
		return false, errors.Join(err, putBack(dir, e.saved, dropDefinitions, out))
	}
	// A command cancelled by now, -force or not, stops nothing.
	if err := ctx.Err(); err != nil {
		return false, errors.Join(err, putBack(dir, e.saved, dropDefinitions, out))
	}
	if err := svc.stop(); err != nil {
		return false, errors.Join(err, putBack(dir, e.saved, dropDefinitions, out))
	}
	if err := svc.start(serviceSpec{exe: exe, dataDir: dir, path: next.Path}); err != nil {
		errs := []error{fmt.Errorf("restart the background service: %w", err)}
		if perr := putBack(dir, e.saved, dropDefinitions, out); perr != nil {
			errs = append(errs, perr, errors.New("the previous background service was not restarted, since its settings still have the change"))
			return false, errors.Join(errs...)
		}
		if running {
			if serr := svc.start(serviceSpec{exe: exe, dataDir: dir, path: e.saved.Path}); serr != nil {
				errs = append(errs, fmt.Errorf("start the previous background service: %w", serr))
			} else {
				fmt.Fprintln(out, "Restored the previous background service and settings.")
			}
		}
		return false, fmt.Errorf("%w\nThe agents' settings are as they were.", errors.Join(errs...))
	}
	tidy()
	fmt.Fprintf(out, "Restarted %s.\n", svc.name())
	return true, nil
}

// putBack saves the settings as they were after a change that failed, and
// then drops the definitions it brought, which no settings name any more:
// one that stays is no reason to call the change half undone.
func putBack(dataDir string, saved settings, dropDefinitions func() error, out io.Writer) error {
	if err := saveSettings(dataDir, saved); err != nil {
		return fmt.Errorf("put back the previous settings: %w", err)
	}
	if err := dropDefinitions(); err != nil {
		fmt.Fprintf(out, "Could not remove the new definition, which no agent uses: %v\n", err)
	}
	return nil
}

// errReloadUnavailable says no node running from dataDir changes its
// agents in place: none runs, it serves no agent (no local agent API), it
// serves agents given on its command line, it is from before reloads (or
// before reloadPath), or the change has a setting it does not know.
// The command saves the settings and restarts it instead.
var errReloadUnavailable = errors.New("the node cannot change its agents in place")

// reloadTimeout bounds a reload, which may wait for the settings lock
// (settingsLockWait) while another command holds it, checks each changed
// agent's runtime and offers it to the network, which waits for a router.
// A reload the command stops waiting for may still be applied; the
// revision it carries keeps a later change from undoing it unseen.
var reloadTimeout = 5 * time.Minute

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
	body, err := json.Marshal(r)
	if err != nil {
		return reloadAnswer{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://agentiscaled"+reloadPath, bytes.NewReader(body))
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
	if rerr.Kind == reloadUnsupported {
		// Older than this command: it changed nothing.
		return reloadAnswer{}, errReloadUnavailable
	}
	return reloadAnswer{}, &rerr
}
