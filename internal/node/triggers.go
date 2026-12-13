package node

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// Triggers start tasks from events outside the network, the Agentiscale
// GitHub App first. The control service queues each event for the
// network; a node that hosts an agent set to take the event's source
// (agent add/set -triggers github) takes it from the control service's
// inbox, signed with its own key as for node status, runs a task with that
// agent and posts the answer back to the source. For GitHub the node gets
// a short-lived token of the App for the event's repository and keeps it
// to itself: the agent reads the pull request in its task and never holds
// the token, and the node posts its answer as a review comment, never an
// approval.

// Trigger sources an agent can take.
const triggerGitHub = "github"

var triggerSources = []string{triggerGitHub}

// The inbox's timings.
var (
	// inboxWait is how long one pull waits for an event; the control
	// service waits at most 25 seconds.
	inboxWait = 25 * time.Second
	// inboxExtendEvery is how often a node extends the leases it holds:
	// well within the control service's 5 minute lease.
	inboxExtendEvery = 2 * time.Minute
	// inboxIdleCheck is how often a node with no agent that takes a
	// trigger looks again, since a reload can add one.
	inboxIdleCheck = 30 * time.Second
	// inboxMaxBackoff bounds the wait after a failed pull.
	inboxMaxBackoff = time.Minute
	// triggerWorkers bounds the events a node handles at once.
	triggerWorkers = 2
	// triggerTaskWait bounds an event's task.
	triggerTaskWait = taskDeadline + time.Minute
	// maxDiffBytes bounds the diff a task gets; a larger one is cut.
	maxDiffBytes = 200 << 10
	// maxGitHubText bounds a pull request's or comment's text.
	maxGitHubText = 32 << 10
	// maxGitHubComment is GitHub's limit on a comment's body.
	maxGitHubComment = 65536
)

// inboxHTTPClient outlasts a pull's wait; githubHTTPClient a diff's
// download.
var (
	inboxHTTPClient  = &http.Client{Timeout: 45 * time.Second}
	githubHTTPClient = &http.Client{Timeout: time.Minute}
)

// defaultGitHubAPI is GitHub's REST API.
const defaultGitHubAPI = "https://api.github.com"

// triggerAgent is an agent the node hosts that takes a trigger source.
type triggerAgent struct {
	// ID is the node's ID for the agent (agentConfig.stateKey), which an
	// event may name and the inbox pull lists.
	ID string
	// Name is the agent's name in the network, which tasks are sent to.
	Name    string
	Sources []string
}

// validTriggers checks the list flag gives and returns it sorted, without
// repeats; "" is none.
func validTriggers(flag, list string) ([]string, error) {
	var out []string
	for s := range strings.SplitSeq(list, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !slices.Contains(triggerSources, s) {
			return nil, fmt.Errorf("-%s: %q is not a trigger source (%s)", flag, s, strings.Join(triggerSources, ", "))
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out, nil
}

// triggersFlagUsage is -triggers' usage in agent add and agent set.
const triggersFlagUsage = "Trigger sources whose events start tasks for the agent, comma-separated: github takes pull requests and @mentions from the repositories your network linked to the Agentiscale GitHub App, and posts the agent's answer as a review comment"

// --- The control service's inbox ---

// inboxClient calls the control service's node inbox, signed with the
// node's key.
type inboxClient struct {
	control string
	network string
	priv    crypto.PrivKey
	http    *http.Client
}

// inboxLease names one lease of an event: the event and the attempt the
// node got it as.
type inboxLease struct {
	ID      int64 `json:"id"`
	Attempt int   `json:"attempt"`
}

// inboxEvent is a queued event as the inbox gives it.
type inboxEvent struct {
	ID      int64           `json:"id"`
	Source  string          `json:"source"`
	Event   string          `json:"event"`
	Action  string          `json:"action"`
	Subject string          `json:"subject"`
	Data    json.RawMessage `json:"data"`
	Agent   string          `json:"agent,omitempty"`
	Attempt int             `json:"attempt"`
}

func (e inboxEvent) lease() inboxLease { return inboxLease{ID: e.ID, Attempt: e.Attempt} }

// inboxError is the control service's refusal of an inbox request.
type inboxError struct {
	Status     int
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (e *inboxError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("control service: status %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("control service: status %d", e.Status)
}

// gone reports whether the network no longer admits the node.
func (e *inboxError) gone() bool {
	return e.Status == http.StatusGone || e.Status == http.StatusNotFound && e.Code == "unknown_network"
}

func inboxPayload(network, peerID string, unixMs int64, agents []string) []byte {
	return fmt.Appendf(nil, "agentiscale-node-inbox\n%s\n%s\n%d\n%s", network, peerID, unixMs, strings.Join(agents, ","))
}

func inboxLeasesPayload(kind, network, peerID string, unixMs int64, leases []inboxLease) []byte {
	s := make([]string, len(leases))
	for i, l := range leases {
		s[i] = strconv.FormatInt(l.ID, 10) + ":" + strconv.Itoa(l.Attempt)
	}
	return fmt.Appendf(nil, "%s\n%s\n%s\n%d\n%s", kind, network, peerID, unixMs, strings.Join(s, ","))
}

// call signs payload for the node and posts body, with the signature's
// fields, to path, decoding a 200 answer into out.
func (c inboxClient) call(ctx context.Context, path string, payload func(peerID string, unixMs int64) []byte, body map[string]any, out any) error {
	pid, err := peer.IDFromPrivateKey(c.priv)
	if err != nil {
		return err
	}
	ts := time.Now().UnixMilli()
	sig, err := c.priv.Sign(payload(pid.String(), ts))
	if err != nil {
		return err
	}
	req := map[string]any{"network_id": c.network, "peer_id": pid.String(), "timestamp_ms": ts, "signature": base64.RawURLEncoding.EncodeToString(sig)}
	for k, v := range body {
		req[k] = v
	}
	b, _ := json.Marshal(req)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.control, "/")+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var answer struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&answer)
		e := &inboxError{Status: resp.StatusCode, Code: answer.Code, Message: answer.Error}
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
			e.RetryAfter = time.Duration(secs) * time.Second
		}
		return e
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

// pull leases the network's events for agents, waiting up to wait for one.
func (c inboxClient) pull(ctx context.Context, agents []string, wait time.Duration) ([]inboxEvent, error) {
	var out struct {
		Events []inboxEvent `json:"events"`
	}
	err := c.call(ctx, "/v1/node-inbox", func(pid string, ts int64) []byte { return inboxPayload(c.network, pid, ts, agents) },
		map[string]any{"agents": agents, "wait_ms": wait.Milliseconds()}, &out)
	return out.Events, err
}

// ack acknowledges the events of leases, as handled.
func (c inboxClient) ack(ctx context.Context, leases []inboxLease) error {
	var out struct {
		Acked []inboxLease `json:"acked"`
	}
	return c.call(ctx, "/v1/node-inbox/ack", func(pid string, ts int64) []byte {
		return inboxLeasesPayload("agentiscale-node-inbox-ack", c.network, pid, ts, leases)
	}, map[string]any{"leases": leases}, &out)
}

// extend extends leases and returns those that were.
func (c inboxClient) extend(ctx context.Context, leases []inboxLease) ([]inboxLease, error) {
	var out struct {
		Extended []inboxLease `json:"extended"`
	}
	err := c.call(ctx, "/v1/node-inbox/extend", func(pid string, ts int64) []byte {
		return inboxLeasesPayload("agentiscale-node-inbox-extend", c.network, pid, ts, leases)
	}, map[string]any{"leases": leases}, &out)
	return out.Extended, err
}

// githubToken is an installation token for one event.
type githubToken struct {
	Token      string    `json:"token"`
	ExpiresAt  time.Time `json:"expires_at"`
	Repository string    `json:"repository"`
}

// token gets a token for the event of lease.
func (c inboxClient) token(ctx context.Context, lease inboxLease) (githubToken, error) {
	var out githubToken
	leases := []inboxLease{lease}
	err := c.call(ctx, "/v1/node-inbox/token", func(pid string, ts int64) []byte {
		return inboxLeasesPayload("agentiscale-node-inbox-token", c.network, pid, ts, leases)
	}, map[string]any{"leases": leases}, &out)
	if err == nil && (out.Token == "" || out.Repository == "") {
		err = errors.New("control service: token answer without a token")
	}
	return out, err
}

// --- The loop ---

// taskRunner runs a task with one of the node's agents and returns its
// answer: done is false when the task ended without one (it failed, timed
// out, was cancelled or asked a question no one answers).
type taskRunner interface {
	runTask(ctx context.Context, agent, text string) (answer string, done bool, err error)
}

// triggerInbox takes the node's events and hands each to its agent.
type triggerInbox struct {
	inbox  inboxClient
	agents func() []triggerAgent
	runner taskRunner
	github githubAPI

	mu sync.Mutex
	// held are the leases the node holds, each with the cancel of its
	// event's handling.
	held map[inboxLease]context.CancelFunc
}

// run pulls events and handles them until ctx ends or the network no
// longer admits the node.
func (t *triggerInbox) run(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		agents := t.agents()
		if len(agents) == 0 {
			if !sleepCtx(ctx, inboxIdleCheck) {
				return
			}
			continue
		}
		ids := make([]string, len(agents))
		for i, a := range agents {
			ids[i] = a.ID
		}
		events, err := t.inbox.pull(ctx, ids, inboxWait)
		var refused *inboxError
		switch {
		case ctx.Err() != nil:
			return
		case errors.As(err, &refused) && refused.gone():
			// The node's own watch halts it; no event is for it now.
			log.Printf("triggers: %v; taking no more events", err)
			return
		case err != nil:
			log.Printf("triggers: inbox: %v; trying again in %s", err, backoff)
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(2*backoff, inboxMaxBackoff)
			continue
		}
		backoff = time.Second
		t.handleAll(ctx, events, agents)
	}
}

// handleAll handles a batch of events, a few at a time, extending every
// lease it holds until its event is handled.
func (t *triggerInbox) handleAll(ctx context.Context, events []inboxEvent, agents []triggerAgent) {
	if len(events) == 0 {
		return
	}
	contexts := make(map[inboxLease]context.Context, len(events))
	t.mu.Lock()
	t.held = make(map[inboxLease]context.CancelFunc, len(events))
	for _, ev := range events {
		evCtx, cancel := context.WithCancel(ctx)
		contexts[ev.lease()] = evCtx
		t.held[ev.lease()] = cancel
	}
	t.mu.Unlock()

	extending, stopExtending := context.WithCancel(ctx)
	defer stopExtending()
	go func() {
		tick := time.NewTicker(inboxExtendEvery)
		defer tick.Stop()
		for {
			select {
			case <-extending.Done():
				return
			case <-tick.C:
				t.extendHeld(extending)
			}
		}
	}()

	work := make(chan inboxEvent)
	var wg sync.WaitGroup
	for range min(triggerWorkers, len(events)) {
		wg.Go(func() {
			for ev := range work {
				t.handle(contexts[ev.lease()], ev, agents)
				t.release(ev.lease())
			}
		})
	}
	for _, ev := range events {
		work <- ev
	}
	close(work)
	wg.Wait()
}

// release stops extending l, its event handled or left.
func (t *triggerInbox) release(l inboxLease) {
	t.mu.Lock()
	if cancel, ok := t.held[l]; ok {
		cancel()
		delete(t.held, l)
	}
	t.mu.Unlock()
}

// extendHeld extends the leases the node holds, and cancels the handling
// of each that no longer extends: another node may have it by now.
func (t *triggerInbox) extendHeld(ctx context.Context) {
	t.mu.Lock()
	leases := make([]inboxLease, 0, len(t.held))
	for l := range t.held {
		leases = append(leases, l)
	}
	t.mu.Unlock()
	if len(leases) == 0 {
		return
	}
	slices.SortFunc(leases, func(a, b inboxLease) int { return int(a.ID - b.ID) })
	extended, err := t.inbox.extend(ctx, leases)
	if err != nil {
		var refused *inboxError
		if !errors.As(err, &refused) || !refused.gone() {
			// An outage: the leases may still run, so try again next tick.
			log.Printf("triggers: extend: %v", err)
			return
		}
		extended = nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range leases {
		if slices.Contains(extended, l) {
			continue
		}
		if cancel, ok := t.held[l]; ok {
			log.Printf("triggers: event %d: lease lost; leaving the event", l.ID)
			cancel()
			delete(t.held, l)
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// triggerAgents are the agents h serves that take a trigger source, as its
// latest reload left them.
func (h *agentHost) triggerAgents() []triggerAgent {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []triggerAgent
	for _, r := range h.running {
		if len(r.saved.Triggers) > 0 {
			out = append(out, triggerAgent{ID: r.saved.stateKey(), Name: r.Name, Sources: slices.Clone(r.saved.Triggers)})
		}
	}
	return out
}

// callerRunner runs an event's task as the node's owner would with
// `agentiscaled task send`, through the node's own API, so it counts and
// shows like any other task of the agent.
type callerRunner struct{ client *caller.Client }

func (r callerRunner) runTask(ctx context.Context, agent, text string) (string, bool, error) {
	name, err := caller.ParseAgentName(agent)
	if err != nil {
		return "", false, err
	}
	target := caller.Target{Service: name}
	task, err := r.client.Send(ctx, target, text, "")
	if err != nil {
		return "", false, err
	}
	task, err = r.client.Watch(ctx, target, a2a.TaskID(task.TaskID), triggerTaskWait, nil)
	if err == nil && task.State == caller.StateName(a2a.TaskStateInputRequired) {
		// A question no one is there to answer: the task ends without one.
		r.cancel(ctx, target, task.TaskID)
		return "", false, nil
	}
	if err != nil || task.Terminal == "" {
		// The lease was lost, the node is stopping, or the task outran its
		// wait: it would answer no one.
		r.cancel(ctx, target, task.TaskID)
		if err == nil {
			err = errors.New("the task did not end in time")
		}
		return "", false, err
	}
	return task.Result, task.Terminal == "completed", nil
}

// cancel cancels a task, also once ctx ended.
func (r callerRunner) cancel(ctx context.Context, target caller.Target, id string) {
	if id == "" {
		return
	}
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	_, _ = r.client.Cancel(ctx, target, id)
}
