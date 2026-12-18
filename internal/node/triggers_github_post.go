package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"
)

// githubPost asks the control service to post p as the answer of lease's
// GitHub event, whose run the node recorded: GitHub's ID for the post
// ("" when GitHub named none), the run's state, and the threads the
// control service resolves for a review that fixed them. The signature
// covers p byte for byte, as sent.
func (c inboxClient) githubPost(ctx context.Context, lease inboxLease, p githubPost) (string, string, []string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", "", nil, err
	}
	var out struct {
		ID        string   `json:"id"`
		State     string   `json:"state"`
		Resolving []string `json:"resolving"`
	}
	leases := []inboxLease{lease}
	_, err = c.call(ctx, "/v1/node-inbox/github/post", func(pid string, ts int64) []byte {
		return fmt.Appendf(inboxLeasesPayload("agentiscale-node-inbox-github-post", c.network, pid, ts, leases), "\n%s", sha256Hex(string(raw)))
	}, map[string]any{"leases": leases, "post": json.RawMessage(raw)}, &out)
	return out.ID, out.State, out.Resolving, err
}

// Waits a post through the control service sits out.
const (
	githubPostTries = 3
	// githubWaitHere is the longest wait for GitHub's limit that the node
	// waits out while handling the event: a longer one defers it.
	githubWaitHere = 5 * time.Second
)

// publishThroughControl has the control service post w, what, as the
// answer of ev, whose run the node recorded: the one way anything is
// posted for a GitHub event of a control service that posts
// (inboxEvent.GitHubPosts). The node holds no token that may write. The
// control service posts the answer once, records how it went, and
// resolves the threads of earlier reviews it fixed.
//
// What becomes of the event:
//   - posted: acknowledged;
//   - GitHub refused the inline comments: asked again with them in the
//     body;
//   - GitHub refused the post (the control service records the run
//     refused): acknowledged, as asking again ends the same;
//   - GitHub rate limited it, or another request is sending it: asked
//     again after the wait while that is short, a few times; otherwise the
//     run says nothing was posted and the event is deferred for the wait;
//   - any other answer, or none, as when GitHub failed once the post was
//     sent: the event is deferred, and the control service, which records
//     how its send went, tells the next attempt whether it was posted.
func (t *triggerInbox) publishThroughControl(ctx context.Context, ev inboxEvent, data githubEvent, pr pullRequest, what string, w githubWrite) {
	notPosted := func(why string, wait time.Duration) {
		// Nothing was posted: the run says so, with a context of its own in
		// case the event's has ended, and the event waits. The control
		// service keeps a run whose send another request claimed.
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		t.finish(fctx, ev, inboxOutcome{State: runRefused})
		t.deferFor(fctx, ev, wait, what+" was not posted: "+why)
	}
	for try := 1; ; try++ {
		p := postOf(ev, data, pr, w)
		id, state, resolving, err := t.inbox.githubPost(ctx, ev.lease(), p)
		var refused *inboxError
		errors.As(err, &refused)
		switch {
		case err == nil:
			log.Printf("triggers: %s: posted %s", ev.Subject, what)
			if len(resolving) > 0 {
				log.Printf("triggers: %s: the control service resolves %d fixed thread(s) of earlier reviews", ev.Subject, len(resolving))
			}
			if state != runPosted && state != runUnknown {
				// Posted, but the control service couldn't record it.
				o := inboxOutcome{State: runUnknown, Comments: len(p.Comments)}
				if id != "" {
					o.State, o.ID = runPosted, id
				}
				t.finish(ctx, ev, o)
			}
			t.ack(ctx, ev)
			return
		case refused != nil && refused.Status == http.StatusUnprocessableEntity && len(w.Comments) > 0:
			// GitHub refused the review for its inline comments, which a
			// change of the diff since the task read it can explain: GitHub
			// took nothing, and the comments go in the body instead.
			log.Printf("triggers: %s: GitHub refused %s's inline comments (%v); posting them in the body", ev.Subject, what, err)
			w = w.inBody()
		case refused != nil && refused.Status == http.StatusServiceUnavailable:
			wait := refused.RetryAfter
			if wait <= 0 {
				wait = time.Minute
			}
			if wait <= githubWaitHere && try < githubPostTries {
				if !t.sleep(ctx, wait) {
					notPosted("the node stopped", time.Minute)
					return
				}
				continue
			}
			notPosted(refused.Message, max(wait, githubWaitHere))
			return
		case refused != nil && refused.Status == http.StatusConflict:
			log.Printf("triggers: %s: %s was not posted: %v; dropping the event", ev.Subject, what, err)
			t.ack(ctx, ev)
			return
		default:
			// Any other answer, or none, such as a gateway's 502 or the
			// control service's after GitHub failed: only the control
			// service knows whether it posted the answer. It records how its
			// send went and holds the event while it is out, so the next
			// attempt learns whether it was posted (an unknown send counts
			// as posted).
			log.Printf("triggers: %s: posting %s failed (%v); the event is taken again later", ev.Subject, what, err)
			t.deferFor(ctx, ev, time.Minute, what+": the control service did not post it")
			return
		}
		if try >= githubPostTries {
			notPosted("GitHub refused it", time.Minute)
			return
		}
	}
}
