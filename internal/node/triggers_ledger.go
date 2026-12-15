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
// before each is sent, and counts one GitHub may have taken (its whole
// request was written, and no answer, or a 5xx, came back) as posted.
// An event's answer is posted at most once, and so is an agent's review
// of a diff, whatever GitHub shows yet; a post GitHub surely refused is
// struck off. GitHub's lists still count, for posts this node didn't
// send or no longer remembers, such as before a restart.

// postLedgerTTL is how long the node remembers a post it sent: long past
// the time GitHub takes to list it.
var postLedgerTTL = 24 * time.Hour

// postLedger is the posts the node sent, by key. Each entry belongs to the
// write that made it (ledgerWrite): pending while that write's post is
// on its way, then final once GitHub took it or may have. Only a final
// entry counts as posted. A write rolls back only the pending entries it
// made itself, never another write's, final or not.
type postLedger struct {
	mu      sync.Mutex
	entries map[string]*ledgerEntry
}

type ledgerEntry struct {
	owner *ledgerWrite
	final bool
	at    time.Time
}

// ledgerWrite is one post's entries in the ledger.
type ledgerWrite struct {
	l    *postLedger
	keys []string
	done bool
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

// begin makes a pending entry for each of keys that has none, owned by
// the write it returns; a key another write holds stays that write's.
func (l *postLedger) begin(keys []string) *ledgerWrite {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.entries == nil {
		l.entries = map[string]*ledgerEntry{}
	}
	for k, e := range l.entries {
		if e.final && now.Sub(e.at) > postLedgerTTL {
			delete(l.entries, k)
		}
	}
	w := &ledgerWrite{l: l}
	for _, k := range keys {
		if _, held := l.entries[k]; !held {
			l.entries[k] = &ledgerEntry{owner: w, at: now}
			w.keys = append(w.keys, k)
		}
	}
	return w
}

// finish makes the write's entries final: its post counts as posted.
func (w *ledgerWrite) finish() {
	w.l.mu.Lock()
	defer w.l.mu.Unlock()
	if w.done {
		return
	}
	w.done = true
	now := time.Now()
	for _, k := range w.keys {
		if e := w.l.entries[k]; e != nil && e.owner == w {
			e.final, e.at = true, now
		}
	}
}

// rollback removes the write's entries, unless it finished: its post
// surely didn't reach GitHub.
func (w *ledgerWrite) rollback() {
	w.l.mu.Lock()
	defer w.l.mu.Unlock()
	if w.done {
		return
	}
	w.done = true
	for _, k := range w.keys {
		if e := w.l.entries[k]; e != nil && e.owner == w {
			delete(w.l.entries, k)
		}
	}
}

// has reports whether a post under key counts as posted: its entry is
// final, and recent.
func (l *postLedger) has(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.entries[key]
	return e != nil && e.final && time.Since(e.at) <= postLedgerTTL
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
