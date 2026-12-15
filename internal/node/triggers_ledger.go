package node

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// GitHub takes no idempotency key, and lists what was posted only some
// time after, so whether a post whose answer was lost (a 5xx, a dropped
// connection) landed can't be learned from GitHub in time. The node
// doesn't try: it keeps its own record of the posts it sent, from right
// before each is sent, and counts one whose outcome is unknown as posted.
// An event's answer is posted at most once, and so is an agent's review
// of a diff, whatever GitHub shows yet; a post GitHub surely refused is
// struck off. GitHub's lists still count, for posts this node didn't
// send or no longer remembers, such as before a restart.

// postLedgerTTL is how long the node remembers a post it sent: long past
// the time GitHub takes to list it.
var postLedgerTTL = 24 * time.Hour

// postLedger is the posts the node sent, by key, with when.
type postLedger struct {
	mu   sync.Mutex
	sent map[string]time.Time
}

// eventPostKey names ev's answer; diffPostKey the agent's review of pr's
// diff, as its marks do.
func eventPostKey(ev inboxEvent) string { return fmt.Sprintf("event %d", ev.ID) }

func diffPostKey(data githubEvent, pr pullRequest, agent string) string {
	return fmt.Sprintf("diff %d#%d %s", data.RepositoryID, data.Number, diffMark(pr, agent))
}

// postKeys are the keys a post of ev's answer is sent under.
func postKeys(ev inboxEvent, data githubEvent, pr pullRequest) []string {
	keys := []string{eventPostKey(ev)}
	if !data.answers() {
		keys = append(keys, diffPostKey(data, pr, ev.Agent))
	}
	return keys
}

func (l *postLedger) mark(keys []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.sent == nil {
		l.sent = map[string]time.Time{}
	}
	for k, at := range l.sent {
		if now.Sub(at) > postLedgerTTL {
			delete(l.sent, k)
		}
	}
	for _, k := range keys {
		l.sent[k] = now
	}
}

func (l *postLedger) strike(keys []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range keys {
		delete(l.sent, k)
	}
}

func (l *postLedger) has(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	at, ok := l.sent[key]
	return ok && time.Since(at) <= postLedgerTTL
}

// postedFor reports whether ev's answer was posted: sent by this node, or,
// on a later attempt, on the pull request with the event's mark.
func (t *triggerInbox) postedFor(ctx context.Context, ev inboxEvent, tok *githubToken, data githubEvent) (bool, error) {
	if t.ledger.has(eventPostKey(ev)) {
		return true, nil
	}
	if ev.Attempt <= 1 {
		return false, nil
	}
	var found bool
	err := t.githubCall(ctx, ev, tok, func(tok githubToken) (err error) {
		found, err = t.github.posted(ctx, tok, ev, data)
		return err
	})
	return found, err
}

// reviewedBy reports whether ev's agent reviewed pr's diff: a review this
// node sent, or one on the pull request with the diff's mark.
func (t *triggerInbox) reviewedBy(ctx context.Context, ev inboxEvent, tok *githubToken, data githubEvent, pr pullRequest) (bool, error) {
	if t.ledger.has(diffPostKey(data, pr, ev.Agent)) {
		return true, nil
	}
	var reviewed bool
	err := t.githubCall(ctx, ev, tok, func(tok githubToken) (err error) {
		reviewed, err = t.github.reviewed(ctx, tok, data.Number, pr, ev.Agent)
		return err
	})
	return reviewed, err
}
