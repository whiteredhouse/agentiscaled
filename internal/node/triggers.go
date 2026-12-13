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
	"regexp"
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
	// triggerBusyWait bounds how long an event waits for its agent to
	// finish another task: a task ends within its deadline.
	triggerBusyWait = taskDeadline + time.Minute
	// triggerBusyCheck is how often a waiting event looks at its agent
	// again, a read in the node itself.
	triggerBusyCheck = 5 * time.Second
	// leaseMargin is taken off each lease's end, for the control
	// service's clock read to the second (the Date header) and the
	// answer's trip.
	leaseMargin = 5 * time.Second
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

// triggerAgent is an agent the node hosts that takes trigger events.
type triggerAgent struct {
	// ID is the node's ID for the agent (agentConfig.stateKey), which an
	// event may name and the inbox pull lists.
	ID string
	// Name is the agent's name in the network, which tasks are sent to.
	Name string
	// Triggers are the sources and repositories the agent takes events
	// from, as source:owner/name (agentConfig.Triggers).
	Triggers []string
	// Busy says the agent runs a task, so it would refuse another now.
	Busy bool
}

// githubRepoName is a GitHub repository's full name, owner/name.
var githubRepoName = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)

// validTriggers checks the list flag gives, each a source and the
// repository whose events the agent takes, as github:owner/name, and
// returns it sorted, without repeats (GitHub names differ in case only as
// written); "" is none. An agent can read its directory and its answers
// are posted where the event came from, so it takes events only of the
// repositories it is set to.
func validTriggers(flag, list string) ([]string, error) {
	var out []string
	for s := range strings.SplitSeq(list, ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		source, repo, _ := strings.Cut(s, ":")
		if !slices.Contains(triggerSources, source) {
			return nil, fmt.Errorf("-%s: %q is not a trigger source (%s) and a repository, such as github:owner/name", flag, s, strings.Join(triggerSources, ", "))
		}
		if !githubRepoName.MatchString(repo) {
			return nil, fmt.Errorf("-%s: %q names no repository: give each one the agent takes events of, such as %s:owner/name", flag, s, source)
		}
		if !slices.ContainsFunc(out, func(o string) bool { return strings.EqualFold(o, s) }) {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out, nil
}

// takesTrigger reports whether triggers name source's repository repo.
func takesTrigger(triggers []string, source, repo string) bool {
	return repo != "" && slices.ContainsFunc(triggers, func(t string) bool { return strings.EqualFold(t, source+":"+repo) })
}

// triggersFlagUsage is -triggers' usage in agent add and agent set.
const triggersFlagUsage = "Repositories whose events start tasks for the agent, comma-separated, as github:owner/name: it takes pull requests and @mentions from those your network linked to the Agentiscale GitHub App, and posts its answer as a review comment. Only a codex or claude agent with -owner-config=false and -network=false takes them; it can read its directory, so give it one with nothing the repositories may not see"

// triggersError says why agent a may not take the trigger sources it is
// set to, nil when it may. A trigger's task is written by people outside
// the node and its answer is posted unattended, so the agent runs it
// read-only and confined to its own directory, with none of the owner's
// tools, MCP servers or sign-ins, and calls no other agent: the isolated
// configuration of codex and claude (-owner-config=false), the only
// runtimes whose isolated configuration is read-only, without the network
// (-network=false).
func triggersError(a agentConfig) error {
	switch {
	case len(a.Triggers) == 0:
		return nil
	case a.Runtime != "codex" && a.Runtime != "claude" || a.ACP:
		return errors.New("only a codex or claude agent, not run over ACP, takes triggers: theirs is the only isolated configuration that is read-only")
	case a.policy().OwnerConfig:
		return errors.New("an agent that takes triggers runs with an isolated read-only configuration, not your own: set -owner-config=false")
	case !a.NoNetwork:
		return errors.New("an agent that takes triggers calls no other agent: set -network=false")
	}
	return nil
}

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
	// ReceivedAt is when the control service took the event in.
	ReceivedAt time.Time `json:"received_at"`
	// LeasedUntil is when the lease ends, on the node's clock once pull
	// returns it.
	LeasedUntil time.Time `json:"leased_until"`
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
// fields, to path, decoding a 200 answer into out. It returns how far the
// control service's clock is ahead of the node's, as the answer's Date
// header says (0 without one), to read the times it gives.
func (c inboxClient) call(ctx context.Context, path string, payload func(peerID string, unixMs int64) []byte, body map[string]any, out any) (time.Duration, error) {
	pid, err := peer.IDFromPrivateKey(c.priv)
	if err != nil {
		return 0, err
	}
	ts := time.Now().UnixMilli()
	sig, err := c.priv.Sign(payload(pid.String(), ts))
	if err != nil {
		return 0, err
	}
	req := map[string]any{"network_id": c.network, "peer_id": pid.String(), "timestamp_ms": ts, "signature": base64.RawURLEncoding.EncodeToString(sig)}
	for k, v := range body {
		req[k] = v
	}
	b, _ := json.Marshal(req)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.control, "/")+path, bytes.NewReader(b))
	if err != nil {
		return 0, err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(r)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var ahead time.Duration
	if at, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		ahead = at.Sub(time.Now())
	}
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
		return 0, e
	}
	return ahead, json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

// pull leases the network's events for agents, waiting up to wait for one.
func (c inboxClient) pull(ctx context.Context, agents []string, wait time.Duration) ([]inboxEvent, error) {
	var out struct {
		Events []inboxEvent `json:"events"`
	}
	ahead, err := c.call(ctx, "/v1/node-inbox", func(pid string, ts int64) []byte { return inboxPayload(c.network, pid, ts, agents) },
		map[string]any{"agents": agents, "wait_ms": wait.Milliseconds()}, &out)
	for i := range out.Events {
		out.Events[i].LeasedUntil = out.Events[i].LeasedUntil.Add(-ahead)
	}
	return out.Events, err
}

// ack acknowledges the events of leases, as handled.
func (c inboxClient) ack(ctx context.Context, leases []inboxLease) error {
	var out struct {
		Acked []inboxLease `json:"acked"`
	}
	_, err := c.call(ctx, "/v1/node-inbox/ack", func(pid string, ts int64) []byte {
		return inboxLeasesPayload("agentiscale-node-inbox-ack", c.network, pid, ts, leases)
	}, map[string]any{"leases": leases}, &out)
	return err
}

// extendedLease is a lease extend renewed, with its new end on the node's
// clock.
type extendedLease struct {
	inboxLease
	LeasedUntil time.Time `json:"leased_until"`
}

// extend extends leases and returns those that were.
func (c inboxClient) extend(ctx context.Context, leases []inboxLease) ([]extendedLease, error) {
	var out struct {
		Extended []extendedLease `json:"extended"`
	}
	ahead, err := c.call(ctx, "/v1/node-inbox/extend", func(pid string, ts int64) []byte {
		return inboxLeasesPayload("agentiscale-node-inbox-extend", c.network, pid, ts, leases)
	}, map[string]any{"leases": leases}, &out)
	for i := range out.Extended {
		out.Extended[i].LeasedUntil = out.Extended[i].LeasedUntil.Add(-ahead)
	}
	return out.Extended, err
}

// deferLease gives the event of lease back to the control service until
// delay from now, without spending an attempt, and reports whether it
// still held the lease to give back.
func (c inboxClient) deferLease(ctx context.Context, lease inboxLease, delay time.Duration) (bool, error) {
	var out struct {
		Deferred []inboxLease `json:"deferred"`
	}
	leases := []inboxLease{lease}
	delayMs := max(delay.Milliseconds(), 1)
	_, err := c.call(ctx, "/v1/node-inbox/defer", func(pid string, ts int64) []byte {
		return fmt.Appendf(inboxLeasesPayload("agentiscale-node-inbox-defer", c.network, pid, ts, leases), "\n%d", delayMs)
	}, map[string]any{"leases": leases, "delay_ms": delayMs}, &out)
	return slices.Contains(out.Deferred, lease), err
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
	_, err := c.call(ctx, "/v1/node-inbox/token", func(pid string, ts int64) []byte {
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
// out, was cancelled or asked a question no one answers). A task the agent
// refused to start returns errTaskRefused. trigger is the source and
// repository the task comes from (source:owner/name), which the agent
// itself checks it takes before it starts the task (caller.TriggerMetadataKey).
type taskRunner interface {
	runTask(ctx context.Context, agent, text, trigger string) (answer string, done bool, err error)
}

// errTaskRefused is an agent's refusal of a new task: it runs another, is
// drained or being changed, or its node is stopping. None of it is the
// event's doing, so the event is tried again.
var errTaskRefused = errors.New("the agent refused the task")

// triggerInbox takes the node's events and hands each to its agent.
type triggerInbox struct {
	inbox inboxClient
	// agents are the agents that take triggers, as the node hosts them
	// now: it is read again for each event before its task.
	agents func() []triggerAgent
	runner taskRunner
	github githubAPI

	mu sync.Mutex
	// held are the leases the node holds.
	held map[inboxLease]*heldLease
	// running are the agents a trigger task runs with, by ID: an agent
	// runs one task at a time.
	running map[string]bool
}

// heldLease is a lease the node holds: until is its end on the node's
// clock, at which timer cancels the event's handling, since another node
// may take the event from then on.
type heldLease struct {
	cancel context.CancelFunc
	until  time.Time
	timer  *time.Timer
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
		t.handleAll(ctx, events)
	}
}

// handleAll handles a batch of events, a few at a time, extending every
// lease it holds until its event is handled. An event's handling stops
// when its lease ends unextended.
func (t *triggerInbox) handleAll(ctx context.Context, events []inboxEvent) {
	if len(events) == 0 {
		return
	}
	contexts := make(map[inboxLease]context.Context, len(events))
	t.mu.Lock()
	t.held = make(map[inboxLease]*heldLease, len(events))
	for _, ev := range events {
		evCtx, cancel := context.WithCancel(ctx)
		contexts[ev.lease()] = evCtx
		h := &heldLease{cancel: cancel, until: ev.LeasedUntil}
		h.timer = time.AfterFunc(time.Until(ev.LeasedUntil)-leaseMargin, func() {
			log.Printf("triggers: event %d: lease ended; leaving the event", ev.ID)
			cancel()
		})
		t.held[ev.lease()] = h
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
				t.handle(contexts[ev.lease()], ev)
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
	if h, ok := t.held[l]; ok {
		h.timer.Stop()
		h.cancel()
		delete(t.held, l)
	}
	t.mu.Unlock()
}

// leaseLeft is how long the node still holds l, less leaseMargin.
func (t *triggerInbox) leaseLeft(l inboxLease) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	h, ok := t.held[l]
	if !ok {
		return 0
	}
	return time.Until(h.until) - leaseMargin
}

// extendHeld extends the leases the node holds, moving each one's end to
// the one the control service confirms, and cancels the handling of each
// that no longer extends: another node may have it by now. When the
// control service is out of reach, each lease still ends at its last
// confirmed end.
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
			log.Printf("triggers: extend: %v", err)
			return
		}
		extended = nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, l := range leases {
		h, ok := t.held[l]
		if !ok {
			continue
		}
		i := slices.IndexFunc(extended, func(e extendedLease) bool { return e.inboxLease == l })
		// A timer that already fired has cancelled the handling.
		if i >= 0 && h.timer.Stop() {
			if until := extended[i].LeasedUntil; until.After(h.until) {
				h.until = until
			}
			h.timer.Reset(time.Until(h.until) - leaseMargin)
			continue
		}
		if i < 0 {
			log.Printf("triggers: event %d: lease lost; leaving the event", l.ID)
		}
		h.timer.Stop()
		h.cancel()
		delete(t.held, l)
	}
}

// keepLease makes sure the node holds l for at least d more, extending it
// now when it ends sooner.
func (t *triggerInbox) keepLease(ctx context.Context, l inboxLease, d time.Duration) bool {
	if t.leaseLeft(l) >= d {
		return true
	}
	t.extendHeld(ctx)
	return t.leaseLeft(l) >= d
}

// dispatch runs ev's task, from repository repo, once its agent is free
// and returns the agent's name, its answer and whether it gave one. The
// agent is picked again right before the task starts, from the agents as
// the node hosts them then: one set to take no more of the repository's
// events, or drained, gets no task; and the agent that the task reaches by
// its name checks again that it takes them before it starts it, so a
// reload in between can't hand it to another. An agent runs one task at a
// time, so the event waits while its agent runs another, up to
// triggerBusyWait; err is set when the task did not run.
func (t *triggerInbox) dispatch(ctx context.Context, ev inboxEvent, repo, text string) (string, string, bool, error) {
	giveUp := time.Now().Add(triggerBusyWait)
	for {
		agent, ok := t.freeAgentFor(ev, repo)
		if !ok {
			return "", "", false, errors.New("no agent here takes the event now")
		}
		if !agent.Busy && t.take(agent.ID) {
			log.Printf("triggers: %s %s: task for %s", ev.Event, ev.Subject, agent.Name)
			answer, done, err := t.runner.runTask(ctx, agent.Name, text, ev.Source+":"+repo)
			t.free(agent.ID)
			if !errors.Is(err, errTaskRefused) {
				return agent.Name, answer, done, err
			}
		}
		if time.Now().After(giveUp) {
			return agent.Name, "", false, fmt.Errorf("agent %s stayed busy", agent.Name)
		}
		if !sleepCtx(ctx, triggerBusyCheck) {
			return agent.Name, "", false, ctx.Err()
		}
	}
}

// freeAgentFor picks ev's agent from the agents as the node hosts them
// now: the one ev names, or for an event that names none, one that takes
// its source and runs no task, else the first that takes it.
func (t *triggerInbox) freeAgentFor(ev inboxEvent, repo string) (triggerAgent, bool) {
	agents := t.agents()
	if ev.Agent == "" {
		t.mu.Lock()
		i := slices.IndexFunc(agents, func(a triggerAgent) bool {
			return takesTrigger(a.Triggers, ev.Source, repo) && !a.Busy && !t.running[a.ID]
		})
		t.mu.Unlock()
		if i >= 0 {
			return agents[i], true
		}
	}
	return agentFor(ev, repo, agents)
}

// take marks the agent with ID id as running a trigger task, unless it
// already does.
func (t *triggerInbox) take(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.running[id] {
		return false
	}
	if t.running == nil {
		t.running = map[string]bool{}
	}
	t.running[id] = true
	return true
}

func (t *triggerInbox) free(id string) {
	t.mu.Lock()
	delete(t.running, id)
	t.mu.Unlock()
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
// latest reload left them, without those the owner drained: a drained
// agent takes no new task.
func (h *agentHost) triggerAgents() []triggerAgent {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []triggerAgent
	for _, r := range h.running {
		if len(r.saved.Triggers) == 0 || triggersError(r.saved) != nil || r.svc.drain() != nil {
			continue
		}
		out = append(out, triggerAgent{ID: r.saved.stateKey(), Name: r.Name, Triggers: slices.Clone(r.saved.Triggers), Busy: r.svc.busy()})
	}
	return out
}

// callerRunner runs an event's task as the node's owner would with
// `agentiscaled task send`, through the node's own API, so it counts and
// shows like any other task of the agent.
type callerRunner struct{ client taskClient }

// taskClient is what callerRunner needs of caller.Client.
type taskClient interface {
	SendWithMetadata(ctx context.Context, target caller.Target, text string, metadata map[string]any) (caller.Task, error)
	Watch(ctx context.Context, target caller.Target, id a2a.TaskID, wait time.Duration, notify func(string)) (caller.Task, error)
	Cancel(ctx context.Context, target caller.Target, id string) (caller.Task, error)
}

func (r callerRunner) runTask(ctx context.Context, agent, text, trigger string) (string, bool, error) {
	name, err := caller.ParseAgentName(agent)
	if err != nil {
		return "", false, err
	}
	target := caller.Target{Service: name}
	sent, err := r.client.SendWithMetadata(ctx, target, text, map[string]any{caller.TriggerMetadataKey: trigger})
	if err != nil {
		return "", false, err
	}
	// Watch can end before it reads the task, with none: the task is
	// cancelled by the ID Send gave.
	id := sent.TaskID
	task, err := r.client.Watch(ctx, target, a2a.TaskID(id), triggerTaskWait, nil)
	switch {
	case err == nil && task.State == caller.StateName(a2a.TaskStateRejected):
		return "", false, fmt.Errorf("%w: %s", errTaskRefused, task.Message)
	case err == nil && task.State == caller.StateName(a2a.TaskStateInputRequired):
		// A question no one is there to answer: the task ends without one.
		r.cancel(ctx, target, id)
		return "", false, nil
	case err != nil || task.Terminal == "":
		// The lease was lost, the node is stopping, or the task outran its
		// wait: it would answer no one.
		r.cancel(ctx, target, id)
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
