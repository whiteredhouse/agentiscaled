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
	"sync/atomic"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// Triggers start tasks from events outside the network, the Agentiscale
// GitHub App first. The owner routes each repository to an agent in the
// console, and the control service queues the repository's events for that
// agent; the node that hosts it takes them from the control service's
// inbox, signed with its own key as for node status, runs a task with the
// agent and posts the answer back to the source. The node lets only an
// isolated agent take them (takesTriggers). For GitHub the node gets
// a short-lived token of the App for the event's repository and keeps it
// to itself: the agent works in a read-only copy of the repository and
// reads GitHub through the node, within what the event allows
// (githubGrants), never holding the token, and the node posts its answer
// as a review comment, never an approval.

// Trigger sources an agent can take.
const (
	triggerGitHub  = "github"
	triggerSlack   = "slack"
	triggerWebhook = "webhook"
)

var triggerSources = []string{triggerGitHub, triggerSlack, triggerWebhook}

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
	// triggerBusyDefer is how long an event waits, deferred, while its
	// agent runs another task.
	triggerBusyDefer = 30 * time.Second
	// inboxBusyWait bounds a pull's wait while one of the node's agents
	// runs a task, so an agent that becomes free is soon in a pull again.
	inboxBusyWait = 5 * time.Second
	// triggerRetryFirst is how long an event the node failed to handle
	// waits before its next attempt, after its first; each attempt waits
	// four times as long as the one before, up to triggerRetryMax, so the
	// control service's 5 attempts span more than an hour of an outage.
	triggerRetryFirst = time.Minute
	triggerRetryMax   = time.Hour
	// triggerLimitDefer is how long an event waits, deferred, while its
	// agent's runtime account is out of its usage limit.
	triggerLimitDefer = 30 * time.Minute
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
	// ID is the agent's ID in the network (agentConfig.UID), which an
	// event names and the inbox pull lists.
	ID string
	// Name is the agent's name in the network, which tasks are sent to.
	Name string
	// Busy says the agent runs a task, so it would refuse another now.
	Busy bool
	// Sources are the trigger sources whose events it takes (triggersOf).
	Sources []string
}

// triggersOf are the trigger sources whose events the node lets agent a
// take, which the owner routes to it from the console (Channels), or none.
// A trigger's task is written by people outside the node and its answer is
// posted unattended, so only an agent with its own configuration
// (-owner-config=false), not over ACP, without the network (-network=false)
// and at os or vm, takes any, and only the sources whose rules its runtime
// meets on this system (channelRulesAt, runtimeRules, platformRules). The console names the agent by its ID
// in the network, so an agent saved before IDs takes none until it has one.
func triggersOf(a agentConfig) []string {
	if a.ACP || a.policy().OwnerConfig || !a.NoNetwork || a.UID == "" {
		return nil
	}
	var sources []string
	for _, source := range triggerSources {
		// A source without rules, or a level that takes no events, is
		// taken by no agent: one added without them must not fall to
		// every runtime (runtimeMeets of no rules).
		rules := channelRulesAt(source, a.isolation())
		if len(rules) > 0 && runtimeMeets(a.Runtime, rules) {
			sources = append(sources, source)
		}
	}
	return sources
}

// takesTriggers reports whether the node lets agent a take the events of
// any trigger source (triggersOf).
func takesTriggers(a agentConfig) bool {
	return len(triggersOf(a)) > 0
}

// --- The control service's inbox ---

// inboxClient calls the control service's node inbox, signed with the
// node's key.
type inboxClient struct {
	control string
	network string
	// priv signs for the node: its key, or what signs with it elsewhere
	// (linkSigner), when peer names the node.
	priv signer
	peer string
	http *http.Client
	// agent, when set, is the ID of the one agent the client acts for
	// (an executor's): every lease it names says so, signed, so that a
	// signer serving only that agent signs it and the control service
	// can check each event was leased for it.
	agent string
}

// signer signs with the node's key.
type signer interface {
	Sign(data []byte) ([]byte, error)
}

// peerID is the node the client signs for.
func (c inboxClient) peerID() (string, error) {
	if c.peer != "" {
		return c.peer, nil
	}
	key, ok := c.priv.(crypto.PrivKey)
	if !ok {
		return "", errors.New("the inbox client has no peer ID")
	}
	pid, err := peer.IDFromPrivateKey(key)
	if err != nil {
		return "", err
	}
	return pid.String(), nil
}

// inboxLease names one lease of an event: the event and the attempt the
// node got it as.
type inboxLease struct {
	ID      int64 `json:"id"`
	Attempt int   `json:"attempt"`
}

// agentLease is a lease as a client acting for one agent sends it.
type agentLease struct {
	inboxLease
	Agent string `json:"agent"`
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
	// Counted is how many of the event's attempts its leases spent, this
	// one included (a deferral spends none); 0 from a control service
	// from before it said.
	Counted int `json:"counted,omitempty"`
	// ReceivedAt is when the control service took the event in.
	ReceivedAt time.Time `json:"received_at"`
	// LeasedUntil is when the lease ends, on the node's clock once pull
	// returns it.
	LeasedUntil time.Time `json:"leased_until"`
	// Posted says an earlier lease of the event recorded the post of its
	// answer (inboxClient.post): nothing more is posted for it.
	Posted bool `json:"posted,omitempty"`
	// PostedDiff names the diff of the latest review posted for the
	// event's pull request and agent (diffKey), "" if none is known.
	PostedDiff string `json:"posted_diff,omitempty"`
	// Reviews are the earlier review runs of the event's pull request and
	// agent that GitHub took or may have, newest first: what its review
	// builds on (continuity).
	Reviews []earlierReview `json:"reviews,omitempty"`
	// KeepsThreads says the control service keeps a review's threads and
	// decides which of them a later review may resolve
	// (inboxOutcome.Threads and Resolve): the node reports them when it
	// finishes the run, and the control service resolves them.
	KeepsThreads bool `json:"keeps_threads,omitempty"`
	// GitHubPosts says the control service posts a GitHub event's answer
	// (inboxClient.githubPost): the node asks only for a read-only token
	// and posts nothing to GitHub itself.
	GitHubPosts bool `json:"github_posts,omitempty"`
	// GitHubReads says the control service also reads GitHub for the node
	// (githubRelay), the repository's archive by its short-lived link:
	// the node holds no GitHub token at all.
	GitHubReads bool `json:"github_reads,omitempty"`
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

// leasesPayload is inboxLeasesPayload for the client's network and agent.
func (c inboxClient) leasesPayload(kind, peerID string, unixMs int64, leases []inboxLease) []byte {
	return inboxLeasesPayload(kind, c.network, peerID, unixMs, leases, c.agent)
}

// inboxLeasesPayload is what the node signs for a request about leases: the
// lines after the time are the leases, each ID:ATTEMPT, followed by
// @AGENT when agent is set.
func inboxLeasesPayload(kind, network, peerID string, unixMs int64, leases []inboxLease, agent string) []byte {
	s := make([]string, len(leases))
	for i, l := range leases {
		s[i] = strconv.FormatInt(l.ID, 10) + ":" + strconv.Itoa(l.Attempt)
		if agent != "" {
			s[i] += "@" + agent
		}
	}
	return fmt.Appendf(nil, "%s\n%s\n%s\n%d\n%s", kind, network, peerID, unixMs, strings.Join(s, ","))
}

// call signs payload for the node and posts body, with the signature's
// fields, to path, decoding a 200 answer into out. It returns how far the
// control service's clock is ahead of the node's, as the answer's Date
// header says (0 without one), to read the times it gives.
func (c inboxClient) call(ctx context.Context, path string, payload func(peerID string, unixMs int64) []byte, body map[string]any, out any) (time.Duration, error) {
	r, err := c.request(ctx, path, payload, body)
	if err != nil {
		return 0, err
	}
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
		return 0, inboxErrorOf(resp)
	}
	return ahead, json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

// request is the request call sends: body, with the fields of the node's
// signature of payload, posted to path.
func (c inboxClient) request(ctx context.Context, path string, payload func(peerID string, unixMs int64) []byte, body map[string]any) (*http.Request, error) {
	pid, err := c.peerID()
	if err != nil {
		return nil, err
	}
	ts := time.Now().UnixMilli()
	sig, err := c.priv.Sign(payload(pid, ts))
	if err != nil {
		return nil, err
	}
	req := map[string]any{"network_id": c.network, "peer_id": pid, "timestamp_ms": ts, "signature": base64.RawURLEncoding.EncodeToString(sig)}
	for k, v := range body {
		req[k] = v
	}
	if leases, ok := body["leases"].([]inboxLease); ok && c.agent != "" {
		named := make([]agentLease, len(leases))
		for i, l := range leases {
			named[i] = agentLease{l, c.agent}
		}
		req["leases"] = named
	}
	b, _ := json.Marshal(req)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.control, "/")+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	return r, nil
}

// inboxErrorOf reads the control service's refusal resp, whose body the
// caller closes.
func inboxErrorOf(resp *http.Response) *inboxError {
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

// pull leases at most most of the network's events for agents, waiting up
// to wait for one.
func (c inboxClient) pull(ctx context.Context, agents []string, wait time.Duration, most int) ([]inboxEvent, error) {
	var out struct {
		Events []inboxEvent `json:"events"`
	}
	ahead, err := c.call(ctx, "/v1/node-inbox", func(pid string, ts int64) []byte { return inboxPayload(c.network, pid, ts, agents) },
		map[string]any{"agents": agents, "wait_ms": wait.Milliseconds(), "max": most, "sources": triggerSources}, &out)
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
		return c.leasesPayload("agentiscale-node-inbox-ack", pid, ts, leases)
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
		return c.leasesPayload("agentiscale-node-inbox-extend", pid, ts, leases)
	}, map[string]any{"leases": leases}, &out)
	for i := range out.Extended {
		out.Extended[i].LeasedUntil = out.Extended[i].LeasedUntil.Add(-ahead)
	}
	return out.Extended, err
}

// received tells the control service the node got the events of leases,
// right after the pull: a lease spends one of its event's attempts only
// once its node says so, so a pull whose answer never reached the node, as
// when it stopped mid-pull, spends none. A control service from before
// receipts answers 404, and counts each lease as it makes it.
func (c inboxClient) received(ctx context.Context, leases []inboxLease) error {
	var out struct {
		Received []inboxLease `json:"received"`
	}
	_, err := c.call(ctx, "/v1/node-inbox/received", func(pid string, ts int64) []byte {
		return c.leasesPayload("agentiscale-node-inbox-received", pid, ts, leases)
	}, map[string]any{"leases": leases}, &out)
	return err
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
		return fmt.Appendf(c.leasesPayload("agentiscale-node-inbox-defer", pid, ts, leases), "\n%d", delayMs)
	}, map[string]any{"leases": leases, "delay_ms": delayMs}, &out)
	return slices.Contains(out.Deferred, lease), err
}

// retryLease gives the event of lease back to the control service, which
// leases it again no sooner than delay from now, after the node failed to
// handle it: unlike a deferral, the lease spent one of the event's
// attempts. It reports whether the node still held the lease to give
// back, and whether that lease was the event's last try, after which no
// node takes it again; a control service from before retries answers 404,
// and the event waits for its lease to run out. refused says GitHub surely
// refused the post the lease recorded, which the control service records
// with the retry, so a later attempt posts again.
func (c inboxClient) retryLease(ctx context.Context, lease inboxLease, delay time.Duration, refused bool) (held, last bool, err error) {
	var out struct {
		Retried []struct {
			inboxLease
			Last bool `json:"last"`
		} `json:"retried"`
	}
	leases := []inboxLease{lease}
	delayMs := max(delay.Milliseconds(), 1)
	body := map[string]any{"leases": leases, "delay_ms": delayMs}
	if refused {
		body["refused"] = true
	}
	_, err = c.call(ctx, "/v1/node-inbox/retry", func(pid string, ts int64) []byte {
		b := fmt.Appendf(c.leasesPayload("agentiscale-node-inbox-retry", pid, ts, leases), "\n%d", delayMs)
		if refused {
			b = append(b, "\nrefused"...)
		}
		return b
	}, body, &out)
	for _, r := range out.Retried {
		if r.inboxLease == lease {
			return true, r.Last, err
		}
	}
	return false, false, err
}

// The states of a run's record (inboxClient.post).
const (
	// postRecorded: the lease holds the record; the node posts.
	postRecorded = "posting"
	// postEarlier: an earlier lease of the event recorded a run GitHub
	// did not surely refuse; the node posts nothing.
	postEarlier = "posted"
)

// How a run ended (inboxClient.finish): its post, or why it posted
// nothing.
const (
	runPosted  = "posted"
	runUnknown = "unknown"
	runRefused = "refused"
	runSkipped = "skipped"
	runFailed  = "failed"
)

// inboxRun is what the control service keeps of the output the node
// posts at GitHub for an event (a trigger run): a review of a commit,
// with a short hash of the diff it read (diffKey) and its inline comment
// count, or a reply. Never its text.
type inboxRun struct {
	Kind     string `json:"kind"`
	Commit   string `json:"commit,omitempty"`
	Diff     string `json:"diff,omitempty"`
	Comments int    `json:"comments,omitempty"`
	// Relayed says the control service posts the output for the node
	// (inboxClient.githubPost), which posts nothing itself.
	Relayed bool `json:"relayed,omitempty"`
}

// post records, with lease, the run whose output the node posts now,
// right before it posts, and returns the record's state: postRecorded,
// also again for the lease that recorded it; postEarlier; or another
// state when the node no longer holds the lease.
func (c inboxClient) post(ctx context.Context, lease inboxLease, r inboxRun) (string, error) {
	var out struct {
		State string `json:"state"`
	}
	leases := []inboxLease{lease}
	_, err := c.call(ctx, "/v1/node-inbox/post", func(pid string, ts int64) []byte {
		b := fmt.Appendf(c.leasesPayload("agentiscale-node-inbox-post", pid, ts, leases),
			"\n%s\n%s\n%s\n%d", r.Kind, r.Commit, r.Diff, r.Comments)
		if r.Relayed {
			b = append(b, "\nrelayed"...)
		}
		return b
	}, map[string]any{"leases": leases, "run": r}, &out)
	return out.State, err
}

// inboxOutcome is how a run ended: runPosted with GitHub's ID for its post,
// runUnknown or runRefused for a post, with the inline comments of what
// was posted, or runSkipped or runFailed with a reason code when it
// posted nothing.
type inboxOutcome struct {
	State    string `json:"state"`
	ID       string `json:"id,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Comments int    `json:"comments,omitempty"`
	// Threads are, for a posted review, GitHub's IDs of the threads it
	// started; Resolve those of the agent's earlier threads its changes
	// fixed, of which the control service resolves those that are the
	// agent's. Only to a control service that keeps threads.
	Threads []string `json:"threads,omitempty"`
	Resolve []string `json:"resolve,omitempty"`
}

// finish says how the run of lease ended. The lease need not be live. For
// a posted review it returns the threads, of those o names as fixed, that
// the control service takes to resolve: candidates, which it resolves only
// if GitHub shows the App started them and lets it. GitHub resolves a
// thread only for a token that may write contents, which the node isn't
// given.
func (c inboxClient) finish(ctx context.Context, lease inboxLease, o inboxOutcome) ([]string, error) {
	leases := []inboxLease{lease}
	var out struct {
		State     string   `json:"state"`
		Resolving []string `json:"resolving"`
	}
	_, err := c.call(ctx, "/v1/node-inbox/finish", func(pid string, ts int64) []byte {
		b := fmt.Appendf(c.leasesPayload("agentiscale-node-inbox-finish", pid, ts, leases), "\n%s\n%s\n%s\n%d", o.State, o.ID, o.Reason, o.Comments)
		if len(o.Threads) > 0 || len(o.Resolve) > 0 {
			b = fmt.Appendf(b, "\n%s\n%s", strings.Join(o.Threads, ","), strings.Join(o.Resolve, ","))
		}
		return b
	}, map[string]any{"leases": leases, "outcome": o}, &out)
	if err != nil {
		return nil, err
	}
	// Only threads the node named.
	var resolve []string
	for _, id := range out.Resolving {
		if slices.Contains(o.Resolve, id) && !slices.Contains(resolve, id) {
			resolve = append(resolve, id)
		}
	}
	return resolve, nil
}

// githubToken is the node's access to GitHub for one event: an
// installation token, or, when the control service reads GitHub for the
// node, its lease of the event (relay), and no token.
type githubToken struct {
	Token      string    `json:"token"`
	ExpiresAt  time.Time `json:"expires_at"`
	Repository string    `json:"repository"`
	relay      *githubRelay
}

// tokenRead is the access a node asks for to get a read-only token.
const tokenRead = "read"

// token gets a token for the event of lease: read-only for access
// tokenRead, or, for "", one that may also comment on pull requests.
func (c inboxClient) token(ctx context.Context, lease inboxLease, access string) (githubToken, error) {
	var out githubToken
	leases := []inboxLease{lease}
	body := map[string]any{"leases": leases}
	if access != "" {
		body["access"] = access
	}
	_, err := c.call(ctx, "/v1/node-inbox/token", func(pid string, ts int64) []byte {
		b := c.leasesPayload("agentiscale-node-inbox-token", pid, ts, leases)
		if access != "" {
			b = fmt.Appendf(b, "\n%s", access)
		}
		return b
	}, body, &out)
	if err == nil && (out.Token == "" || out.Repository == "") {
		err = errors.New("control service: token answer without a token")
	}
	return out, err
}

// --- The loop ---

// taskRunner runs a task with one of the node's agents and returns its
// answer: done is false when the task ended without one (it failed, timed
// out or was cancelled). A task that asked a question, which no one is
// there to answer, is cancelled and returns a *taskQuestion with it. A
// task the agent refused to start returns errTaskRefused. trigger is the source and
// repository the task comes from (source:owner/name), which the agent
// itself checks it takes before it starts the task (caller.TriggerMetadataKey).
// grant, when set, names the task's GitHub access (githubGrants), which the
// agent claims when it starts it.
type taskRunner interface {
	runTask(ctx context.Context, agent, agentID, text, trigger, grant string) (answer string, done bool, err error)
}

// errTaskRefused is an agent's refusal of a new task: it runs another, is
// drained or being changed, or its node is stopping. None of it is the
// event's doing, so the event is tried again.
var errTaskRefused = errors.New("the agent refused the task")

// taskQuestion is a task that ended asking a question, such as which of two
// things was meant: no one is there to answer it, so the task was
// cancelled. A mention, on Slack or GitHub, posts the question as its
// answer, so the person can answer it in their next mention; a review
// counts it as no answer.
type taskQuestion struct{ task, question string }

func (q *taskQuestion) Error() string {
	return fmt.Sprintf("task %s asked a question no one can answer: %s", q.task, cut(q.question, 500))
}

// triggerInbox takes the node's events and hands each to its agent.
type triggerInbox struct {
	// noReceiptsUntil is when, in Unix nanoseconds, the node sends
	// receipts again after the control service turned one down as one
	// from before receipts (confirmReceipt).
	noReceiptsUntil atomic.Int64
	// gate counts the events the node holds for its idle stop; once it is
	// closed, the inbox takes no more.
	gate  *workGate
	inbox inboxClient
	// agents are the agents that take triggers, as the node hosts them
	// now: it is read again for each event before its task.
	agents func() []triggerAgent
	runner taskRunner
	github githubAPI
	// grants, when set, gives each task the GitHub reads of its event
	// (githubGrants): a copy of the repository to work in and the
	// agentiscale-github server. Without it the task has only what its
	// text says.
	grants *githubGrants
	// relayOnly takes GitHub events only when the control service reads
	// and posts GitHub for the node (inboxEvent.GitHubReads and
	// GitHubPosts), so that the node never holds a GitHub token: any other
	// is dropped (relay_required).
	relayOnly bool
	// gone, when set, tells the node the control service refused the
	// inbox as from a node its network no longer admits: the node's watch
	// checks at once and halts the node, which stops its agents' tasks,
	// as cancelling the inbox's own work can't (the tasks run in the
	// agents, and the node's credential no longer reaches them to cancel).
	gone func()

	mu sync.Mutex
	// held are the leases the node holds.
	held map[inboxLease]*heldLease
	// running are the agents a trigger task runs with, by ID: an agent
	// runs one task at a time.
	running map[string]bool
	// slackKeeps are what attempts at Slack events got that their next
	// attempts start from, by event ID (slackKept).
	slackKeeps map[int64]slackKept
	// wait, when set, stands in for sleepCtx: tests wait no time.
	wait func(context.Context, time.Duration) bool
}

// sleep waits d, or until ctx ends: false if it ended.
func (t *triggerInbox) sleep(ctx context.Context, d time.Duration) bool {
	if t.wait != nil {
		return t.wait(ctx, d)
	}
	return sleepCtx(ctx, d)
}

// heldLease is a lease the node holds: until is its end on the node's
// clock, at which timer cancels the event's handling, since another node
// may take the event from then on.
type heldLease struct {
	// agent is the ID of the agent the event is for.
	agent  string
	cancel context.CancelFunc
	until  time.Time
	timer  *time.Timer
	// started says the event's agent task started (startTask).
	started bool
}

// run pulls events and handles them until ctx ends or the network no
// longer admits the node. It pulls whenever a worker is free, for as many
// events as are free, so a long task holds up only its own worker; it
// extends every lease it holds until its event is handled. Once the node
// decides to stop for being idle (gate) it pulls no more, and ends after
// the pull it has made, if any, giving back what that leased: cancelling
// the pull instead could lose a lease the control service has made, which
// would then spend an attempt.
func (t *triggerInbox) run(ctx context.Context) {
	// pulling ends the waits between pulls, not a pull itself, once the
	// node decides to stop.
	pulling, stopPulling := context.WithCancel(ctx)
	defer stopPulling()
	stopped := t.gate.stopped()
	go func() {
		select {
		case <-stopped:
			stopPulling()
		case <-pulling.Done():
		}
	}()
	// more says whether to pull again: not once ctx ends or the node has
	// decided to stop, which it checks itself, not only through pulling,
	// whose cancel may not have run yet.
	more := func() bool {
		select {
		case <-stopped:
			return false
		default:
			return pulling.Err() == nil
		}
	}
	extending, stopExtending := context.WithCancel(ctx)
	defer stopExtending()
	go t.extendEvery(extending)
	// Events are handled in handling, which ends, cancelling every task,
	// once the network no longer admits the node.
	handling, stopHandling := context.WithCancel(ctx)
	defer stopHandling()
	var workers sync.WaitGroup
	defer workers.Wait()
	// free holds a token per worker that is free.
	free := make(chan struct{}, triggerWorkers)
	for range triggerWorkers {
		free <- struct{}{}
	}
	backoff := time.Second
	for more() {
		n := takeFree(pulling, free)
		if n == 0 {
			return
		}
		giveBack := func(k int) {
			for range k {
				free <- struct{}{}
			}
		}
		agents := t.agents()
		if len(agents) == 0 {
			giveBack(n)
			if !sleepCtx(pulling, inboxIdleCheck) {
				return
			}
			continue
		}
		// Only agents free to take a task now are pulled for: a busy
		// agent's events wait in the control service's queue, in order,
		// rather than leased only to be deferred. With every agent busy
		// the node still pulls, for none, so it learns at once when its
		// network no longer admits it.
		ids := t.idle(agents)
		wait := inboxWait
		if len(ids) < len(agents) {
			wait = min(wait, inboxBusyWait)
		}
		if !more() {
			giveBack(n)
			return
		}
		events, err := t.inbox.pull(ctx, ids, wait, n)
		var refused *inboxError
		switch {
		case ctx.Err() != nil:
			// The node is stopping, maybe after the pull leased events,
			// which admit gives back.
		case errors.As(err, &refused) && refused.gone():
			// The node's own watch halts it; no event is for it now, and
			// none it holds is its to finish.
			log.Printf("triggers: %v; taking no more events and stopping those it handles", err)
			stopHandling()
			if t.gone != nil {
				t.gone()
			}
			return
		case err != nil:
			giveBack(n)
			log.Printf("triggers: inbox: %v; trying again in %s", err, backoff)
			if !sleepCtx(pulling, backoff) {
				return
			}
			backoff = min(2*backoff, inboxMaxBackoff)
			continue
		}
		backoff = time.Second
		if !t.admit(ctx, handling, events, n, free, &workers) {
			return
		}
		giveBack(max(0, n-len(events)))
	}
}

// admit takes the events a pull leased, the node having n workers free
// for them, into its care until each one's agent task starts (startTask):
// once the node stops (ctx) or has decided to stop for being idle (the
// gate) before then, as while it confirms getting them, an event waits
// for a worker or its task is prepared (its token, its GitHub reads), it
// goes back to the queue at once (giveBackUnstarted), not when its lease
// ends, which would cost it an attempt. Giving back an event its handling
// already acknowledged or gave back does nothing. It reports false once
// the node stops pulling.
func (t *triggerInbox) admit(ctx, handling context.Context, events []inboxEvent, n int, free chan struct{}, workers *sync.WaitGroup) bool {
	if len(events) == 0 {
		return ctx.Err() == nil
	}
	if ctx.Err() != nil || !t.gate.begin() {
		t.giveBackUnstarted(ctx, events)
		return false
	}
	t.confirmReceipt(ctx, events)
	contexts := make([]context.Context, len(events))
	for i, ev := range events {
		contexts[i] = t.hold(handling, ev)
	}
	t.gate.end()
	for i, ev := range events {
		if i >= n {
			// A control service from before max sends more than the node
			// asked for: they wait for a worker, their leases extended
			// meanwhile.
			select {
			case <-free:
			case <-ctx.Done():
				t.giveBackUnstarted(ctx, events[i:])
				return false
			}
		}
		workers.Go(func() {
			defer func() { free <- struct{}{} }()
			// The node may have stopped since, as while it confirmed
			// getting the events.
			if ctx.Err() != nil {
				t.giveBackUnstarted(ctx, []inboxEvent{ev})
				return
			}
			t.handle(contexts[i], ev)
			if ctx.Err() != nil && !t.taskStarted(ev.lease()) {
				t.giveBackUnstarted(ctx, []inboxEvent{ev})
				return
			}
			t.release(ev.lease())
		})
	}
	return ctx.Err() == nil
}

// startTask records that the agent task of the event of lease l starts.
func (t *triggerInbox) startTask(l inboxLease) {
	t.mu.Lock()
	if h, ok := t.held[l]; ok {
		h.started = true
	}
	t.mu.Unlock()
}

// taskStarted says whether the agent task of the event of lease l
// started.
func (t *triggerInbox) taskStarted(l inboxLease) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	h, ok := t.held[l]
	return ok && h.started
}

// giveBackUnstarted lets go of events the node pulled and started no task
// for, and gives them back to the queue (returnUnhandled).
func (t *triggerInbox) giveBackUnstarted(ctx context.Context, events []inboxEvent) {
	log.Printf("triggers: the node is stopping; giving %d events back", len(events))
	for _, ev := range events {
		t.release(ev.lease())
	}
	t.returnUnhandled(ctx, events)
}

// confirmReceipt tells the control service the node got events, so that
// their leases spend their attempts (inboxClient.received). It is best
// effort: a lease the receipt misses is confirmed by the node's next call
// that names it. Once the control service answers 404, as one from before
// receipts does, the node sends none for noReceiptsFor: an update of the
// control service may roll out meanwhile, its old and new versions
// answering side by side.
func (t *triggerInbox) confirmReceipt(ctx context.Context, events []inboxEvent) {
	if len(events) == 0 || time.Now().UnixNano() < t.noReceiptsUntil.Load() {
		return
	}
	leases := make([]inboxLease, len(events))
	for i, ev := range events {
		leases[i] = ev.lease()
	}
	ctx, cancel := context.WithTimeout(ctx, giveBackTimeout)
	defer cancel()
	err := t.inbox.received(ctx, leases)
	var refused *inboxError
	switch {
	case errors.As(err, &refused) && refused.Status == http.StatusNotFound && refused.Code == "":
		t.noReceiptsUntil.Store(time.Now().Add(noReceiptsFor).UnixNano())
	case err != nil:
		log.Printf("triggers: confirm getting %d events: %v; their next calls confirm them", len(events), err)
	}
}

// noReceiptsFor is how long the node sends no receipts after the control
// service turned one down as one from before receipts.
const noReceiptsFor = 10 * time.Minute

// giveBackTimeout bounds how long returnUnhandled tries to give events back.
const giveBackTimeout = 10 * time.Second

// returnUnhandled defers the leases of events the node pulled but will not
// handle, as it stops: the control service leases them again at once, to
// another node or this one's next start, without spending an attempt.
func (t *triggerInbox) returnUnhandled(ctx context.Context, events []inboxEvent) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), giveBackTimeout)
	defer cancel()
	for _, ev := range events {
		if _, err := t.inbox.deferLease(ctx, ev.lease(), 0); err != nil {
			log.Printf("triggers: event %d: give it back: %v; it waits for its lease to end", ev.ID, err)
		}
	}
}

// takeFree waits for a free worker and takes it with every other one free
// now: the number it took, 0 once ctx ends.
func takeFree(ctx context.Context, free chan struct{}) int {
	select {
	case <-free:
	case <-ctx.Done():
		return 0
	}
	n := 1
	for {
		select {
		case <-free:
			n++
		default:
			return n
		}
	}
}

// hold starts holding ev's lease: the context its handling runs in, which
// ends when the lease does unextended.
func (t *triggerInbox) hold(ctx context.Context, ev inboxEvent) context.Context {
	evCtx, cancel := context.WithCancel(ctx)
	h := &heldLease{agent: ev.Agent, cancel: cancel, until: ev.LeasedUntil}
	h.timer = time.AfterFunc(time.Until(ev.LeasedUntil)-leaseMargin, func() {
		log.Printf("triggers: event %d: lease ended; leaving the event", ev.ID)
		cancel()
	})
	t.mu.Lock()
	if t.held == nil {
		t.held = make(map[inboxLease]*heldLease)
	}
	if _, ok := t.held[ev.lease()]; !ok {
		t.gate.add()
	}
	t.held[ev.lease()] = h
	t.mu.Unlock()
	return evCtx
}

// extendEvery extends the leases the node holds every inboxExtendEvery
// until ctx ends.
func (t *triggerInbox) extendEvery(ctx context.Context) {
	tick := time.NewTicker(inboxExtendEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			t.extendHeld(ctx)
		}
	}
}

// release stops extending l, its event handled or left.
func (t *triggerInbox) release(l inboxLease) {
	t.mu.Lock()
	if h, ok := t.held[l]; ok {
		h.timer.Stop()
		h.cancel()
		delete(t.held, l)
		t.gate.end()
	}
	t.mu.Unlock()
}

// extendHeld extends the leases the node holds, moving each one's end to
// the one the control service confirms, and cancels the handling of each
// that no longer extends: another node may have it by now. When the
// control service is out of reach, each lease still ends at its last
// confirmed end. It reports whether the control service answered.
func (t *triggerInbox) extendHeld(ctx context.Context) bool {
	t.mu.Lock()
	leases := make([]inboxLease, 0, len(t.held))
	for l := range t.held {
		leases = append(leases, l)
	}
	t.mu.Unlock()
	if len(leases) == 0 {
		return false
	}
	slices.SortFunc(leases, func(a, b inboxLease) int { return int(a.ID - b.ID) })
	extended, err := t.inbox.extend(ctx, leases)
	if err != nil {
		var refused *inboxError
		if !errors.As(err, &refused) || !refused.gone() {
			log.Printf("triggers: extend: %v", err)
			return false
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
		t.gate.end()
	}
	return true
}

// dispatch runs ev's task, from repository repo, and returns the agent's
// name, its answer and whether it gave one. The agent is picked again
// right before the task starts, from the agents as the node hosts them
// then: one that no longer takes events, or is drained, gets no task. The
// task names the agent by its ID as well as its name, and the agent that
// the task reaches checks both before it starts it, so a reload in between
// can't hand it to another agent under the same name. An agent runs one
// task at a time: errAgentBusy says it runs another, or refused the task,
// and the event is deferred rather than holding a worker.
func (t *triggerInbox) dispatch(ctx context.Context, ev inboxEvent, repo, text string, reads *taskReads) (string, string, bool, error) {
	agent, ok := agentFor(ev, t.agents())
	if !ok {
		return "", "", false, errors.New("no agent here takes the event now")
	}
	if agent.Busy || !t.take(agent.ID) {
		return agent.Name, "", false, errAgentBusy
	}
	defer t.free(agent.ID)
	log.Printf("triggers: %s %s: task for %s", ev.Event, ev.Subject, agent.Name)
	// The task's GitHub access is the agent's alone, and ends with the
	// task.
	var grant string
	if reads != nil && t.grants != nil {
		id, err := t.grants.add(&githubGrant{agent: agent.ID, reads: reads.reads, api: t.github, token: reads.token, dir: reads.dir, writes: reads.writes, asks: reads.asks})
		if err != nil {
			return agent.Name, "", false, err
		}
		defer t.grants.revoke(id)
		grant = id
	}
	// From here the event is the task's: a node that stops now no longer
	// gives it back (admit).
	if ctx.Err() != nil {
		return agent.Name, "", false, ctx.Err()
	}
	t.startTask(ev.lease())
	answer, done, err := t.runner.runTask(ctx, agent.Name, agent.ID, text, ev.Source+":"+repo, grant)
	if errors.Is(err, errTaskRefused) {
		log.Printf("triggers: %s: %v", ev.Subject, err)
		return agent.Name, "", false, errAgentBusy
	}
	return agent.Name, answer, done, err
}

// errAgentBusy says an event's agent runs another task or refused its
// task now.
var errAgentBusy = errors.New("the agent is busy")

// busyFor reports whether ev's agent runs a task now.
func (t *triggerInbox) busyFor(ev inboxEvent) bool {
	agent, ok := agentFor(ev, t.agents())
	if !ok {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return agent.Busy || t.running[agent.ID]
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

// idle are the IDs of agents that run no task now, theirs or a trigger's,
// and hold no event the node is about to handle: an event's agent counts
// as busy from its lease, before its task starts.
func (t *triggerInbox) idle(agents []triggerAgent) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	holding := make(map[string]bool, len(t.held))
	for _, h := range t.held {
		holding[h.agent] = true
	}
	ids := make([]string, 0, len(agents))
	for _, a := range agents {
		if !a.Busy && !t.running[a.ID] && !holding[a.ID] {
			ids = append(ids, a.ID)
		}
	}
	return ids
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

// triggerAgents are the agents h serves that take trigger events, as its
// latest reload left them, without those the owner drained: a drained
// agent takes no new task.
func (h *agentHost) triggerAgents() []triggerAgent {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []triggerAgent
	for _, r := range h.running {
		sources := triggersOf(r.saved)
		if len(sources) == 0 || r.svc.drain() != nil {
			continue
		}
		out = append(out, triggerAgent{ID: r.saved.UID, Name: r.Name, Busy: r.svc.busy(), Sources: sources})
	}
	return out
}

// callerRunner runs an event's task as the node's owner would with
// `agentiscale task send`, through the node's own API, so it counts and
// shows like any other task of the agent.
type callerRunner struct{ client taskClient }

// taskClient is what callerRunner needs of caller.Client.
type taskClient interface {
	SendWithMetadata(ctx context.Context, target caller.Target, text string, metadata map[string]any) (caller.Task, error)
	Watch(ctx context.Context, target caller.Target, id a2a.TaskID, wait time.Duration, notify func(string)) (caller.Task, error)
	Cancel(ctx context.Context, target caller.Target, id string) (caller.Task, error)
}

func (r callerRunner) runTask(ctx context.Context, agent, agentID, text, trigger, grant string) (string, bool, error) {
	name, err := caller.ParseAgentName(agent)
	if err != nil {
		return "", false, err
	}
	target := caller.Target{Service: name}
	metadata := map[string]any{caller.TriggerMetadataKey: trigger, caller.TriggerAgentMetadataKey: agentID}
	if grant != "" {
		metadata[caller.TriggerGrantMetadataKey] = grant
	}
	sent, err := r.client.SendWithMetadata(ctx, target, text, metadata)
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
		// A question no one is there to answer: the task ends, and its
		// event's channel decides what becomes of the question.
		log.Printf("triggers: task %s of %s asked a question no one can answer: %s", id, agent, cut(task.Message, 500))
		r.cancel(ctx, target, id)
		return "", false, &taskQuestion{task: id, question: task.Message}
	case err != nil || task.Terminal == "":
		// The lease was lost, the node is stopping, or the task outran its
		// wait: it would answer no one.
		r.cancel(ctx, target, id)
		if err == nil {
			err = errors.New("the task did not end in time")
		}
		return "", false, err
	}
	if task.Terminal != "completed" {
		// Why it ended without an answer, such as a runtime that isn't
		// signed in, which the event's log line alone doesn't say.
		log.Printf("triggers: task %s of %s ended %s: %s", id, agent, task.Terminal, cut(task.Message, 500))
	}
	if task.Terminal == "failed" && task.Failure == caller.FailureEmptyQuestion {
		// A question with nothing in it: no answer, as a task that
		// completed with none.
		return "", false, nil
	}
	if task.Terminal == "failed" || task.Terminal == "timeout" {
		// The runtime stopped on an error, such as a usage limit or an
		// overloaded model API, not with an answer: the event is taken
		// again while attempts remain. A task someone cancelled is not.
		return "", false, &runtimeError{task: id, terminal: task.Terminal, message: task.Message}
	}
	return task.Result, task.Terminal == "completed", nil
}

// runtimeError is a task whose runtime stopped on an error: it failed or
// ran out of time, with the runtime's message.
type runtimeError struct{ task, terminal, message string }

func (e *runtimeError) Error() string {
	return fmt.Sprintf("task %s ended %s: %s", e.task, e.terminal, cut(e.message, 500))
}

// exhaustedWords are what runtimes say, word for word, when their
// account may run no more until its plan resets or it is paid for. Claude
// Code's error reference (code.claude.com/docs/en/errors): "You've hit
// your limit", "… your 5-hour limit" (the session limit, renamed in
// 2.1.312), "… your session / weekly / Opus / Sonnet limit", "… your
// monthly / individual / org's monthly / channel's monthly spend limit",
// "… your team's shared budget", "… your individual usage limit", "Usage
// limit reached", "spend limit reached", "Usage credits ran out" and
// "requires usage credits", "Credit balance is too low", "This request
// exceeds your group's budget". Codex: "You've hit your usage limit",
// "out of credits". OpenAI: "You exceeded your current quota"
// (insufficient_quota).
var exhaustedWords = regexp.MustCompile(`(?i)hit your [\w'’ -]{0,40}?(limit|budget)\b|usage limit reached|limit reached\W+resets|spend limit reached|usage credits|out of credits|credit balance is too low|credit balance too low|exceeds your [\w'’ -]{0,40}?budget|exceeded your current quota|insufficient_quota`)

// throttleWords are what a provider says of a throttle that passes within
// minutes: OpenAI's "Rate limit reached for requests", the APIs'
// rate_limit_error (429) and overloaded_error (529), Claude Code's "Server
// is temporarily limiting requests (not your usage limit)", "Request
// rejected (429)", "Opus is experiencing high load". They win over
// exhaustedWords: a review taken again costs a few attempts, one dropped
// is lost.
var throttleWords = regexp.MustCompile(`(?i)rate.?limit|temporarily|not your usage limit|overloaded|too many requests|high load|request rejected`)

// limited reports whether the runtime's account hit a limit, which the
// owner lifts with the runtime's provider, hours or days away: taking the
// event again would spend its attempts while it holds back later events of
// the pull request, so it is dropped (runtime_limit), and the owner asks
// for the review again. Any other runtime error, a throttle among them, is
// taken again (runtime). The message itself stays in the node's log: the
// control service keeps no text of a run.
func (e *runtimeError) limited() bool {
	return exhaustedWords.MatchString(e.message) && !throttleWords.MatchString(e.message)
}

// cancel cancels a task, also once ctx ended.
func (r callerRunner) cancel(ctx context.Context, target caller.Target, id string) {
	if id == "" {
		return
	}
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer stop()
	if _, err := r.client.Cancel(ctx, target, id); err != nil {
		log.Printf("triggers: cancel task %s of %s: %v", id, target.Service, err)
	}
}
