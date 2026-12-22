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

// applyAgents applies a change of a node's agents (agentsChange). A running
// node that serves the agents of its settings applies it itself, in place:
// it keeps the agents the change leaves, their tasks included
// (agentHost.reload). Only when no node can, because none runs, it serves
// no agent before or after the change, or it is from before reloads, does
// the command apply it and restart the node, which stops every agent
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
// applies in place (withRestart). live says that a node serves it: one that
// runs without the background service takes it when it is next started.
func saveAndRestart(ctx context.Context, e agentEdit, out io.Writer) (live bool, err error) {
	by := &withRestart{ctx: ctx, dataDir: e.dataDir, force: e.force, out: out}
	c := agentsChange{dataDir: e.dataDir, base: agentsRevision(e.saved.Agents), agents: e.agents, definitions: e.definitions,
		warn: func(format string, args ...any) { fmt.Fprintf(out, format+"\n", args...) }}
	if err := c.apply(ctx, by, out); err != nil {
		return false, err
	}
	return by.installed, nil
}

// withRestart serves a change of a node's agents by restarting the node's
// background service, which stops every agent and serves those of its
// settings. A node that runs without the service serves the change once it is
// restarted by hand.
type withRestart struct {
	ctx     context.Context
	dataDir string
	force   bool
	out     io.Writer

	svc                service
	exe                string
	installed, running bool
}

// busyCheck refuses to stop an agent that has work, unless force. A restart
// stops every agent, also one done by hand. A service that runs agents must
// say that none is busy.
func (r *withRestart) busyCheck(c *agentsChange) error {
	if r.force {
		return nil
	}
	return busyAgentsError(r.ctx, r.dataDir, r.running && len(c.before.Agents) > 0)
}

// prepare checks the change and stops the service, so that no node runs
// while the settings change.
func (r *withRestart) prepare(c *agentsChange) error {
	r.svc = newService(r.dataDir)
	r.installed = r.svc != nil && !c.before.Foreground && r.svc.installed()
	if r.installed {
		_, r.running = r.svc.state(context.Background())
		// A restart starts every agent again, so out says which of those the
		// change leaves as they are can't start. They are checked as copies,
		// so that what the check resolves is not saved. A node restarted by
		// hand says so itself.
		for _, a := range c.agents {
			if !c.leaves(a) {
				continue
			}
			if err := checkKeptAgent(r.ctx, &a, r.dataDir, true, r.out); err != nil {
				return err
			}
		}
	} else {
		if err := r.busyCheck(c); err != nil {
			return err
		}
		// A node that runs but cannot reload, such as one run with -agent,
		// serves its agents until it restarts: a new agent must not take the
		// name, and the state, of one it still serves.
		activity, answer := askNodeActivity(r.ctx, r.dataDir)
		c.stillServed = func(name string) bool {
			switch answer {
			case nodeAnswered:
				_, served := activity[name]
				return served
			case nodeSilent:
				return false
			}
			return true // a node runs and does not say what it serves
		}
		for _, a := range c.agents {
			if _, served := activity[a.effectiveName()]; served && !hasAgent(c.before.Agents, a) {
				return fmt.Errorf("the running node still offers an agent named %s until it restarts: restart it first, or pick another name", caller.QuotedAgentName(a.effectiveName()))
			}
		}
	}
	// The node may start while this command still holds the settings lock,
	// and so give no agent an ID (saveAgentUIDs): every agent saved before
	// IDs gets one here, not only the changed one.
	giveAgentUIDs(c.agents)
	if !r.installed {
		return r.ctx.Err()
	}
	var err error
	if r.exe, err = stableExecutable(); err != nil {
		return err
	}
	// The last step before the stop, so that no agent checked before it can
	// have begun a task since.
	if err := r.busyCheck(c); err != nil {
		return err
	}
	// A command cancelled by now, -force or not, stops nothing.
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if err := r.svc.stop(); err != nil {
		err = fmt.Errorf("stop the background service: %w", err)
		// It may have stopped all the same: the settings are as they were.
		if r.running {
			err = errors.Join(err, r.start(c))
		}
		return err
	}
	return nil
}

func (r *withRestart) start(c *agentsChange) error {
	return r.svc.start(serviceSpec{exe: r.exe, dataDir: r.dataDir, path: c.before.Path})
}

func (r *withRestart) serve(c *agentsChange) error {
	if !r.installed {
		fmt.Fprintf(r.out, "Restart the node to apply it: agentiscaled run -data-dir %s\n", shellQuote(r.dataDir))
		return nil
	}
	if err := r.start(c); err != nil {
		// The service may run all the same, or the system may try its start
		// again: not while the settings are put back.
		err = fmt.Errorf("restart the background service: %w", err)
		if serr := r.svc.stop(); serr != nil {
			return &standsError{errors.Join(err, fmt.Errorf("stop it again: %w", serr))}
		}
		return err
	}
	fmt.Fprintf(r.out, "Restarted %s.\n", r.svc.name())
	return nil
}

// takeBack starts the service again, if it ran, with the settings as they
// were. With settings that still have the change it stays stopped.
func (r *withRestart) takeBack(c *agentsChange, err, stuck error) error {
	if stuck != nil {
		err = errors.Join(err, stuck)
		if r.installed {
			err = errors.Join(err, errors.New("the previous background service was not restarted, since its settings still have the change"))
		}
		return err
	}
	if r.installed && r.running {
		if serr := r.start(c); serr != nil {
			err = errors.Join(err, fmt.Errorf("start the previous background service: %w", serr))
		} else {
			fmt.Fprintln(r.out, "Restored the previous background service and settings.")
		}
	}
	return fmt.Errorf("%w\nThe agents' settings are as they were.", err)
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
