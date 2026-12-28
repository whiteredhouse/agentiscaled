package node

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// giveReview is an agent that gives a review with one inline comment.
func giveReview(t *testing.T) func(s *mcp.ClientSession) {
	return func(s *mcp.ClientSession) {
		if text, isErr := callTool(t, s, "post_review", map[string]any{
			"body":     "One finding.",
			"comments": []map[string]any{{"path": "main.go", "line": 2, "body": "Unchecked error."}},
		}); isErr {
			t.Errorf("post_review: %s", text)
		}
	}
}

func postingEvent(id int64) inboxEvent {
	ev := prEvent(id, nil)
	ev.GitHubPosts = true
	return ev
}

// For a control service that posts, the node holds only a read-only token
// and has the control service post its review: with the node's mark, its
// inline comments, once; the node posts nothing to GitHub itself.
func TestReviewPostsThroughControl(t *testing.T) {
	h := newWritesHarness(t, giveReview(t))
	h.t.handleAll(context.Background(), []inboxEvent{postingEvent(1)})
	if len(h.gh.reviews) != 0 || len(h.gh.comments) != 0 {
		t.Fatalf("the node posted to GitHub: reviews %v comments %v", h.gh.reviews, h.gh.comments)
	}
	if len(h.inbox.tokenAccess) == 0 || slices.ContainsFunc(h.inbox.tokenAccess, func(a string) bool { return a != tokenRead }) {
		t.Fatalf("token access %q", h.inbox.tokenAccess)
	}
	if len(h.inbox.githubPosts) != 1 {
		t.Fatalf("posts %v", h.inbox.githubPosts)
	}
	p := h.inbox.githubPosts[0]
	if !strings.HasPrefix(p.Body, "One finding.") || !reviewMark.MatchString(p.Body) || len(p.Comments) != 1 || p.Comments[0].Path != "main.go" || p.Comments[0].Line != 2 {
		t.Fatalf("post %+v", p)
	}
	if len(h.inbox.recordedRuns) != 1 || h.inbox.recordedRuns[0].Comments != 1 || !h.inbox.recordedRuns[0].Relayed || h.inbox.outcomes[1] != runPosted || len(h.inbox.ackedLeases()) != 1 {
		t.Fatalf("recorded %+v outcomes %v acked %v", h.inbox.recordedRuns, h.inbox.outcomes, h.inbox.ackedLeases())
	}

	// A control service from before posts nothing for the node: it asks
	// for a token that may comment, and posts itself.
	h = newWritesHarness(t, giveReview(t))
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if len(h.gh.reviews) != 1 || len(h.inbox.githubPosts) != 0 || slices.Contains(h.inbox.tokenAccess, tokenRead) || h.inbox.recordedRuns[0].Relayed {
		t.Fatalf("before: reviews %d, posts %d, access %q", len(h.gh.reviews), len(h.inbox.githubPosts), h.inbox.tokenAccess)
	}
}

// A reply goes through the control service too, as text alone.
func TestReplyPostsThroughControl(t *testing.T) {
	h := newWritesHarness(t, func(s *mcp.ClientSession) {
		if text, isErr := callTool(t, s, "reply", map[string]any{"body": "It runs on every push."}); isErr {
			t.Errorf("reply: %s", text)
		}
	})
	ev := mentionEvent(1)
	ev.GitHubPosts = true
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	if len(h.inbox.githubPosts) != 1 || h.inbox.githubPosts[0].Body != "It runs on every push." || len(h.gh.comments) != 0 {
		t.Fatalf("posts %+v, comments on GitHub %v", h.inbox.githubPosts, h.gh.comments)
	}
}

// The threads of earlier reviews the review fixed go with the post, for
// the control service to resolve.
func TestReviewThroughControlNamesFixedThreads(t *testing.T) {
	h := newWritesHarness(t, func(s *mcp.ClientSession) {
		callTool(t, s, "post_review", map[string]any{"body": "Handled now.", "resolve": []string{"T1"}})
	})
	earlierGitHub(h)
	ev := postingEvent(1)
	ev.Reviews, ev.KeepsThreads = earlierReviews("41"), true
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	if len(h.inbox.githubPosts) != 1 || !slices.Equal(h.inbox.githubPosts[0].Resolve, []string{"PRRT_open"}) || len(h.gh.resolved) != 0 {
		t.Fatalf("posts %+v, resolved by the node %v", h.inbox.githubPosts, h.gh.resolved)
	}
}

// GitHub refusing the inline comments has them posted in the body.
func TestReviewThroughControlInlineRefused(t *testing.T) {
	h := newWritesHarness(t, giveReview(t))
	h.inbox.githubPostStatuses = []int{http.StatusUnprocessableEntity}
	h.t.handleAll(context.Background(), []inboxEvent{postingEvent(1)})
	if len(h.inbox.githubPosts) != 1 {
		t.Fatalf("posts %+v", h.inbox.githubPosts)
	}
	p := h.inbox.githubPosts[0]
	if len(p.Comments) != 0 || !strings.Contains(p.Body, "Inline comments:") || !strings.Contains(p.Body, "Unchecked error.") || !reviewMark.MatchString(p.Body) {
		t.Fatalf("post %+v", p)
	}
	if len(h.inbox.ackedLeases()) != 1 {
		t.Fatalf("acked %v", h.inbox.ackedLeases())
	}
}

// What becomes of the event when the control service doesn't post: a
// refusal drops it; a long rate limit defers it for GitHub's wait, with
// the run said refused; a failure whose outcome only the control service
// knows defers it, and leaves the run as the control service recorded it.
func TestReviewThroughControlNotPosted(t *testing.T) {
	t.Parallel()
	h := newWritesHarness(t, giveReview(t))
	h.inbox.githubPostStatuses = []int{http.StatusConflict}
	h.t.handleAll(context.Background(), []inboxEvent{postingEvent(1)})
	if len(h.inbox.ackedLeases()) != 1 || len(h.inbox.deferred) != 0 || h.inbox.outcomes[1] != runRefused {
		t.Fatalf("refused: acked %v deferred %v outcome %s", h.inbox.ackedLeases(), h.inbox.deferred, h.inbox.outcomes[1])
	}

	h = newWritesHarness(t, giveReview(t))
	h.inbox.githubPostStatuses, h.inbox.githubRetryAfter = []int{http.StatusServiceUnavailable}, "120"
	h.t.handleAll(context.Background(), []inboxEvent{postingEvent(1)})
	if len(h.inbox.ackedLeases()) != 0 || !slices.Equal(h.inbox.deferDelays, []int64{120_000}) || h.inbox.outcomes[1] != runRefused {
		t.Fatalf("limited: acked %v delays %v outcome %s", h.inbox.ackedLeases(), h.inbox.deferDelays, h.inbox.outcomes[1])
	}

	// A short wait is waited out.
	h = newWritesHarness(t, giveReview(t))
	h.inbox.githubPostStatuses = []int{http.StatusServiceUnavailable}
	h.t.handleAll(context.Background(), []inboxEvent{postingEvent(1)})
	if len(h.inbox.githubPosts) != 1 || len(h.inbox.ackedLeases()) != 1 {
		t.Fatalf("short wait: posts %d acked %v", len(h.inbox.githubPosts), h.inbox.ackedLeases())
	}

	for _, status := range []int{http.StatusBadGateway, -1} {
		h = newWritesHarness(t, giveReview(t))
		h.inbox.githubPostStatuses = []int{status}
		h.t.handleAll(context.Background(), []inboxEvent{postingEvent(1)})
		if len(h.inbox.ackedLeases()) != 0 || !slices.Equal(h.inbox.deferDelays, []int64{60_000}) || h.inbox.outcomes[1] != "" {
			t.Fatalf("%d: acked %v delays %v outcome %q", status, h.inbox.ackedLeases(), h.inbox.deferDelays, h.inbox.outcomes[1])
		}
	}
}
