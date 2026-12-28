package node

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptrace"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// newWritesHarness is a trigger harness whose tasks get their GitHub
// access, as on a node, and whose agent's run calls act with it.
func newWritesHarness(t *testing.T, act func(s *mcp.ClientSession)) *triggerHarness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h := newTriggerHarness(t)
	grants, err := serveGitHubGrants(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h.t.grants = grants
	archive := testTarball(t, []tarEntry{{name: "acme-app-abc123/main.go", body: "package main\n", typ: tar.TypeReg}})
	fake := h.gh.srv.Config.Handler
	h.gh.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/app/tarball/abc123" {
			w.Write(archive)
			return
		}
		fake.ServeHTTP(w, r)
	})
	if act == nil {
		return h
	}
	h.runner.onTask = func() {
		h.runner.mu.Lock()
		grant := h.runner.grants[len(h.runner.grants)-1]
		h.runner.mu.Unlock()
		access, err := grants.claim(grant, "reviewer")
		if err != nil {
			t.Errorf("claim: %v", err)
			return
		}
		act(githubSession(t, access))
	}
	return h
}

// callTool calls a tool of the task's GitHub access and gives its text,
// and whether it is an error.
func callTool(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return err.Error(), true
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return text.String(), res.IsError
}

func githubToolNames(t *testing.T, s *mcp.ClientSession) []string {
	t.Helper()
	res, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

func mentionEvent(id int64) inboxEvent {
	b, _ := json.Marshal(map[string]any{"repository_id": 10, "repository": "acme/app", "number": 7, "comment_id": 99})
	return inboxEvent{ID: id, Source: "github", Agent: "reviewer", Event: "issue_comment", Action: "created", Subject: "acme/app#7", Data: b, Attempt: 1, LeasedUntil: time.Now().Add(5 * time.Minute), ReceivedAt: time.Now().Add(-time.Minute)}
}

var reviewMark = regexp.MustCompile(`\n\n<!-- agentiscale diff [0-9a-f]{16} -->$`)

// The agent gives its review, with inline comments: nothing is posted
// while the task runs, a second review replaces the first, and once the
// task ends the node posts the last one, once, as a COMMENT on the head
// commit the task read, and none of the agent's final answer, also when
// the task fails after it gave one.
func TestAgentGivesItsReview(t *testing.T) {
	for _, failed := range []bool{false, true} {
		var tools []string
		var first, second string
		var postsMeanwhile int
		var h *triggerHarness
		h = newWritesHarness(t, func(s *mcp.ClientSession) {
			tools = githubToolNames(t, s)
			var isErr bool
			first, isErr = callTool(t, s, "post_review", map[string]any{"body": "Draft."})
			if isErr {
				t.Errorf("post_review: %s", first)
			}
			second, isErr = callTool(t, s, "post_review", map[string]any{
				"body": "Two findings. <!-- agentiscale diff 0123456789abcdef -->",
				"comments": []map[string]any{
					{"path": "main.go", "line": 2, "body": "Unchecked error."},
					{"path": "main.go", "start_line": 1, "line": 3, "side": "RIGHT", "body": "Prints twice."},
					{"path": "main.go", "line": 2, "side": "LEFT", "body": "Was fine."},
				},
			})
			if isErr {
				t.Errorf("post_review again: %s", second)
			}
			h.gh.mu.Lock()
			postsMeanwhile = h.gh.posts
			h.gh.mu.Unlock()
		})
		if failed {
			h.runner.done, h.runner.err = false, errors.New("the run failed")
		}
		h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})

		if !slices.Equal(tools, []string{"github_get", "post_review"}) {
			t.Fatalf("tools %v", tools)
		}
		if !strings.Contains(first, "Your review is ready") || !strings.Contains(first, "once your task ends") || !strings.Contains(second, "replaces the one you gave before") || postsMeanwhile != 0 {
			t.Fatalf("first %q, second %q, posts while the task ran %d", first, second, postsMeanwhile)
		}
		if len(h.inbox.recordedRuns) != 1 || h.inbox.recordedRuns[0].Kind != "review" || h.inbox.recordedRuns[0].Commit == "" ||
			h.inbox.recordedRuns[0].Diff == "" || h.inbox.recordedRuns[0].Comments != 3 || h.inbox.outcomes[1] != runPosted || h.inbox.postedIDs[1] != "1" {
			t.Fatalf("recorded %+v outcomes %v ids %v", h.inbox.recordedRuns, h.inbox.outcomes, h.inbox.postedIDs)
		}
		if len(h.gh.reviews) != 1 || len(h.gh.comments) != 0 {
			t.Fatalf("reviews %v comments %v", h.gh.reviews, h.gh.comments)
		}
		r := h.gh.reviews[0]
		if r["event"] != "COMMENT" || r["commit_id"] != "abc123" || !strings.HasPrefix(r["body"], "Two findings. <!-- 0123456789abcdef -->") || !reviewMark.MatchString(r["body"]) {
			t.Fatalf("review %v", r)
		}
		var comments []map[string]any
		if err := json.Unmarshal([]byte(r["comments"]), &comments); err != nil || len(comments) != 3 || comments[0]["path"] != "main.go" || comments[0]["line"] != 2.0 || comments[1]["start_line"] != 1.0 || comments[1]["side"] != "RIGHT" || comments[2]["side"] != "LEFT" {
			t.Fatalf("comments %s (%v)", r["comments"], err)
		}
		if _, ok := comments[0]["side"]; ok {
			t.Fatalf("a side the agent didn't give: %v", comments[0])
		}
		if len(h.inbox.ackedLeases()) != 1 || h.inbox.recorded[1] != 1 {
			t.Fatalf("acked %v recorded %v", h.inbox.ackedLeases(), h.inbox.recorded)
		}
		task := h.runner.tasks[0]
		if !strings.Contains(task, "Give your review with post_review of the agentiscale-github server") || !strings.Contains(task, "head commit abc123") || !strings.Contains(task, "If you give none, your final answer is posted") {
			t.Fatalf("task:\n%s", task)
		}
	}
}

// An agent that gives no answer gets its final answer posted by the node,
// as before.
func TestAgentThatGivesNothing(t *testing.T) {
	h := newWritesHarness(t, func(*mcp.ClientSession) {})
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if len(h.gh.reviews) != 1 || h.gh.reviews[0]["body"] != h.runner.answer+reviewMark.FindString(h.gh.reviews[0]["body"]) || !reviewMark.MatchString(h.gh.reviews[0]["body"]) {
		t.Fatalf("reviews %v", h.gh.reviews)
	}
	if _, ok := h.gh.reviews[0]["comments"]; ok {
		t.Fatalf("the fallback has inline comments: %v", h.gh.reviews[0])
	}
}

// A review past the limits, of a form GitHub refuses, or with an inline
// comment on a line the diff doesn't show, is refused when the agent gives
// it, and the agent may give it again.
func TestAgentReviewLimits(t *testing.T) {
	t.Parallel()
	comment := func(path string, line int) map[string]any {
		return map[string]any{"path": path, "line": line, "body": "Finding."}
	}
	many := make([]map[string]any, 31)
	for i := range many {
		many[i] = comment("main.go", 1)
	}
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"empty body", map[string]any{"body": "  "}, "the body is empty"},
		{"long body", map[string]any{"body": strings.Repeat("a", maxAnswerBody+1)}, "the body has"},
		{"too many comments", map[string]any{"body": "x", "comments": many}, "a review may have 30"},
		{"too large in all", map[string]any{"body": strings.Repeat("a", 40<<10), "comments": []map[string]any{{"path": "main.go", "line": 1, "body": strings.Repeat("b", 30<<10)}}}, "bytes in all"},
		{"path out of the repository", map[string]any{"body": "x", "comments": []map[string]any{comment("../etc/passwd", 1)}}, "path must be"},
		{"absolute path", map[string]any{"body": "x", "comments": []map[string]any{comment("/main.go", 1)}}, "path must be"},
		{"unclean path", map[string]any{"body": "x", "comments": []map[string]any{comment("a//main.go", 1)}}, "path must be"},
		{"no line", map[string]any{"body": "x", "comments": []map[string]any{comment("main.go", 0)}}, "line must be"},
		{"start after line", map[string]any{"body": "x", "comments": []map[string]any{{"path": "main.go", "line": 2, "start_line": 2, "body": "x"}}}, "start_line"},
		{"start side alone", map[string]any{"body": "x", "comments": []map[string]any{{"path": "main.go", "line": 2, "start_side": "LEFT", "body": "x"}}}, "start_side goes with start_line"},
		{"unknown side", map[string]any{"body": "x", "comments": []map[string]any{{"path": "main.go", "line": 2, "side": "BOTH", "body": "x"}}}, "side is RIGHT"},
		{"empty comment", map[string]any{"body": "x", "comments": []map[string]any{{"path": "main.go", "line": 2, "body": " "}}}, "inline comment 1: the body is empty"},
		{"line off the diff", map[string]any{"body": "x", "comments": []map[string]any{comment("main.go", 90)}}, "line 90 of main.go (side RIGHT) is not a line of the diff"},
		{"added line on the base", map[string]any{"body": "x", "comments": []map[string]any{{"path": "main.go", "line": 3, "side": "LEFT", "body": "x"}}}, "line 3 of main.go (side LEFT)"},
		{"start off the diff", map[string]any{"body": "x", "comments": []map[string]any{{"path": "main.go", "line": 2, "start_line": 1, "start_side": "LEFT", "side": "RIGHT", "body": "x"}, {"path": "main.go", "line": 3, "start_line": 1, "start_side": "LEFT", "body": "x"}, {"path": "main.go", "line": 3, "start_line": 2, "start_side": "RIGHT", "body": "x"}, {"path": "main.go", "line": 9, "start_line": 7, "body": "x"}}}, "inline comment 4: line 9"},
		{"file off the diff", map[string]any{"body": "x", "comments": []map[string]any{comment("other.go", 1)}}, "other.go is not in the pull request's diff"},
		// The node says what is posted where; the agent can't.
		{"approval", map[string]any{"body": "x", "event": "APPROVE"}, "unexpected additional properties"},
		{"commit", map[string]any{"body": "x", "commit_id": "def456"}, "unexpected additional properties"},
	}
	var got []string
	var after string
	h := newWritesHarness(t, func(s *mcp.ClientSession) {
		for _, c := range cases {
			text, isErr := callTool(t, s, "post_review", c.args)
			if !isErr {
				text = "kept: " + text
			}
			got = append(got, text)
		}
		after, _ = callTool(t, s, "post_review", map[string]any{"body": "Fine after all.", "comments": []map[string]any{comment("main.go", 1)}})
	})
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	for i, c := range cases {
		if !strings.Contains(got[i], c.want) {
			t.Errorf("%s: %q, want %q", c.name, got[i], c.want)
		}
	}
	if !strings.Contains(after, "Your review is ready") || strings.Contains(after, "replaces the one you gave before") || len(h.gh.reviews) != 1 || !strings.HasPrefix(h.gh.reviews[0]["body"], "Fine after all.") {
		t.Fatalf("after %q, reviews %v", after, h.gh.reviews)
	}
}

// A mention gets the agent's reply, the last it gave, once, in the
// conversation, and the agent has no way to give a review for it.
func TestAgentReplies(t *testing.T) {
	var tools []string
	var first, second string
	h := newWritesHarness(t, func(s *mcp.ClientSession) {
		tools = githubToolNames(t, s)
		first, _ = callTool(t, s, "reply", map[string]any{"body": "It greets."})
		second, _ = callTool(t, s, "reply", map[string]any{"body": "It greets the world."})
	})
	h.t.handleAll(context.Background(), []inboxEvent{mentionEvent(1)})
	if !slices.Equal(tools, []string{"github_get", "reply"}) {
		t.Fatalf("tools %v", tools)
	}
	if !strings.Contains(first, "Your reply is ready") || !strings.Contains(first, "conversation") || !strings.Contains(second, "replaces") {
		t.Fatalf("first %q second %q", first, second)
	}
	if len(h.gh.reviews) != 0 || len(h.gh.comments) != 1 || h.gh.comments[0]["body"] != "It greets the world." {
		t.Fatalf("reviews %v comments %v", h.gh.reviews, h.gh.comments)
	}
	if len(h.inbox.recordedDiffs) != 1 || h.inbox.recordedDiffs[0] != "" {
		t.Fatalf("recorded %v", h.inbox.recordedDiffs)
	}
	if !strings.Contains(h.runner.tasks[0], "give your answer with reply of the agentiscale-github server") {
		t.Fatalf("task:\n%s", h.runner.tasks[0])
	}
}

// A review goes on the commit the agent read, whatever happened to the
// pull request while the task ran: the next push has its own event.
func TestReviewPostsOnTheCommitItRead(t *testing.T) {
	var h *triggerHarness
	h = newWritesHarness(t, func(s *mcp.ClientSession) {
		h.gh.mu.Lock()
		h.gh.pr["head"] = map[string]any{"sha": "def456", "repo": map[string]int{"id": 10}}
		h.gh.mu.Unlock()
		callTool(t, s, "post_review", map[string]any{"body": "On abc123."})
	})
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if len(h.gh.reviews) != 1 || h.gh.reviews[0]["commit_id"] != "abc123" || h.gh.pulls != 1 || len(h.inbox.ackedLeases()) != 1 {
		t.Fatalf("reviews %v pulls read %d acked %v", h.gh.reviews, h.gh.pulls, h.inbox.ackedLeases())
	}
}

// A review GitHub refuses for its inline comments, as after the diff
// changed under it, is posted again with them in its body.
func TestRefusedInlineCommentsGoInTheBody(t *testing.T) {
	h := newWritesHarness(t, func(s *mcp.ClientSession) {
		callTool(t, s, "post_review", map[string]any{"body": "Findings.", "comments": []map[string]any{
			{"path": "main.go", "line": 2, "body": "Unchecked error."},
			{"path": "main.go", "start_line": 1, "line": 2, "side": "LEFT", "body": "Was fine."},
		}})
	})
	h.gh.postStatusOnce = http.StatusUnprocessableEntity
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if len(h.gh.reviews) != 1 || h.gh.posts != 2 || len(h.inbox.ackedLeases()) != 1 {
		t.Fatalf("reviews %v posts %d acked %v", h.gh.reviews, h.gh.posts, h.inbox.ackedLeases())
	}
	r := h.gh.reviews[0]
	if _, ok := r["comments"]; ok || r["commit_id"] != "abc123" || !strings.HasPrefix(r["body"], "Findings.") ||
		!strings.Contains(r["body"], "**main.go:2**\n\nUnchecked error.") || !strings.Contains(r["body"], "**main.go:1-2** (base)\n\nWas fine.") || !reviewMark.MatchString(r["body"]) {
		t.Fatalf("review %v", r)
	}
	// The run says what was posted: no inline comments, though the
	// review was recorded with two.
	h.inbox.mu.Lock()
	defer h.inbox.mu.Unlock()
	if h.inbox.recordedRuns[0].Comments != 2 || h.inbox.outcomes[1] != runPosted || h.inbox.postedComments[1] != 0 {
		t.Fatalf("recorded %+v outcome %q comments %d", h.inbox.recordedRuns, h.inbox.outcomes[1], h.inbox.postedComments[1])
	}
}

// failPost fails every post before anything is sent, as a refused
// connection does.
type failPost struct{ next http.RoundTripper }

func (f failPost) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost {
		return nil, errors.New("dial tcp: connection refused")
	}
	return f.next.RoundTrip(r)
}

// takenUnseen has each post reach GitHub whole while the transport, as
// HTTP/2 may, hasn't said it wrote the request when it fails: the post got
// its connection, then timed out.
type takenUnseen struct{ next http.RoundTripper }

func (f takenUnseen) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodPost {
		return f.next.RoundTrip(r)
	}
	if trace := httptrace.ContextClientTrace(r.Context()); trace != nil && trace.GotConn != nil {
		trace.GotConn(httptrace.GotConnInfo{})
	}
	if resp, err := f.next.RoundTrip(r.Clone(context.Background())); err == nil {
		resp.Body.Close()
	}
	return nil, errors.New("http2: timeout awaiting response headers")
}

// What becomes of an event after its post: one GitHub surely didn't take
// is recorded as refused and given back, deferred while GitHub limits the
// App's calls and retried, spending the attempt, otherwise, so a later
// attempt posts; the retry itself says GitHub refused the post, so it
// still holds when the control service never heard how the run ended,
// and with a control service that takes no retry the event is deferred,
// which says so too; one
// GitHub may have taken (no answer once the whole request was written, or
// GitHub's own failure) is recorded as unknown and counts as posted, so
// the event is done and a later attempt posts nothing; one GitHub refuses
// for good is recorded as refused and drops the event.
func TestEventAfterItsPost(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name       string
		set        func(h *triggerHarness)
		acked      int
		deferred   int
		retried    int
		recorded   bool
		outcome    string
		laterPosts bool
	}{
		{"not sent", func(h *triggerHarness) { h.t.github.http = &http.Client{Transport: failPost{http.DefaultTransport}} }, 0, 0, 1, true, runRefused, true},
		{"not sent, its end unheard", func(h *triggerHarness) {
			h.t.github.http = &http.Client{Transport: failPost{http.DefaultTransport}}
			h.inbox.finishStatus = http.StatusServiceUnavailable
		}, 0, 0, 1, true, runRefused, true},
		{"not sent, no retries", func(h *triggerHarness) {
			h.t.github.http = &http.Client{Transport: failPost{http.DefaultTransport}}
			h.inbox.finishStatus, h.inbox.retryStatus = http.StatusServiceUnavailable, http.StatusNotFound
		}, 0, 1, 0, false, "", true},
		{"rate limited", func(h *triggerHarness) {
			h.gh.limited, h.gh.limit = 1, http.Header{"Retry-After": {"7"}}
		}, 0, 1, 0, false, runRefused, true},
		// The record was made but its answers were lost: nothing was
		// posted, and the run says so.
		{"record made, its answers lost", func(h *triggerHarness) { h.inbox.recordLost = true }, 0, 0, 1, true, runRefused, true},
		{"connection dropped after the request", func(h *triggerHarness) { h.gh.dropAfterPost = true }, 1, 0, 0, true, runUnknown, false},
		{"taken before the transport said it wrote it", func(h *triggerHarness) { h.t.github.http = &http.Client{Transport: takenUnseen{http.DefaultTransport}} }, 1, 0, 0, true, runUnknown, false},
		{"GitHub failed", func(h *triggerHarness) { h.gh.failAfterPost = 1 }, 1, 0, 0, true, runUnknown, false},
		{"refused for good", func(h *triggerHarness) { h.gh.postStatusOnce = http.StatusNotFound }, 1, 0, 0, true, runRefused, true},
		{"posted", func(h *triggerHarness) {}, 1, 0, 0, true, runPosted, false},
	} {
		h := newTriggerHarness(t)
		c.set(h)
		h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
		_, recorded := h.inbox.recorded[1]
		if len(h.inbox.ackedLeases()) != c.acked || len(h.inbox.deferred) != c.deferred || len(h.inbox.retried) != c.retried || recorded != c.recorded {
			t.Fatalf("%s: acked %v deferred %v retried %v recorded %v", c.name, h.inbox.ackedLeases(), h.inbox.deferred, h.inbox.retried, h.inbox.recorded)
		}
		h.inbox.mu.Lock()
		outcome, id := h.inbox.outcomes[1], h.inbox.postedIDs[1]
		h.inbox.mu.Unlock()
		if outcome != c.outcome || (id != "") != (c.outcome == runPosted) {
			t.Fatalf("%s: outcome %q id %q", c.name, outcome, id)
		}
		if c.name == "rate limited" && (len(h.inbox.deferDelays) != 1 || h.inbox.deferDelays[0] != 7000) {
			t.Fatalf("rate limited: delays %v", h.inbox.deferDelays)
		}
		if slices.Contains(h.inbox.retryRefused, false) {
			t.Fatalf("%s: a retry didn't say GitHub refused the post", c.name)
		}
		// A later attempt posts only when the record was taken back.
		h.t.github.http = githubHTTPClient
		h.inbox.mu.Lock()
		h.inbox.recordLost, h.inbox.finishStatus = false, 0
		h.inbox.mu.Unlock()
		reviews := len(h.gh.reviews)
		again := prEvent(1, nil)
		again.Attempt = 2
		h.t.handleAll(context.Background(), []inboxEvent{again})
		if posted := len(h.gh.reviews) - reviews; (posted == 1) != c.laterPosts {
			t.Fatalf("%s: the later attempt posted %d", c.name, posted)
		}
		// A later attempt that posts nothing skips: GitHub lists the
		// review it took, else the control service names the earlier post.
		want := []string{"skipped:posted_earlier"}
		if c.laterPosts {
			want = nil
		} else if c.name == "GitHub failed" || c.name == "posted" || c.name == "taken before the transport said it wrote it" {
			want = []string{"skipped:reviewed"}
		}
		if got := h.inbox.endedRuns(); !slices.Equal(got, want) {
			t.Fatalf("%s: runs ended %v, want %v", c.name, got, want)
		}
	}
}

// A post recorded as the event's handling is cancelled, with the answer
// lost, is said refused all the same, so a later attempt posts.
func TestCancelledRecordIsRefused(t *testing.T) {
	h := newTriggerHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.inbox.recordLost, h.inbox.onRecord = true, cancel
	h.t.handleAll(ctx, []inboxEvent{prEvent(1, nil)})
	h.inbox.mu.Lock()
	outcome := h.inbox.outcomes[1]
	h.inbox.recordLost, h.inbox.onRecord = false, nil
	h.inbox.mu.Unlock()
	if len(h.gh.reviews) != 0 || outcome != runRefused {
		t.Fatalf("reviews %d outcome %q", len(h.gh.reviews), outcome)
	}
	again := prEvent(1, nil)
	again.Attempt = 2
	h.t.handleAll(context.Background(), []inboxEvent{again})
	if len(h.gh.reviews) != 1 {
		t.Fatalf("the later attempt posted %d", len(h.gh.reviews))
	}
}

// The control service names the diff its latest review of the pull
// request was of, which GitHub may not list yet: another event of that
// diff gets no review.
func TestControlServiceNamesReviewedDiff(t *testing.T) {
	h := newTriggerHarness(t)
	h.gh.lateAfterPost = time.Hour
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if len(h.inbox.recordedDiffs) != 1 || len(h.gh.reviews) != 0 {
		t.Fatalf("recorded %v listed %v", h.inbox.recordedDiffs, h.gh.reviews)
	}
	push := pushEvent(2)
	push.PostedDiff = h.inbox.recordedDiffs[0]
	h.t.handleAll(context.Background(), []inboxEvent{push})
	if len(h.runner.tasks) != 1 || len(h.inbox.ackedLeases()) != 2 {
		t.Fatalf("tasks %d acked %v", len(h.runner.tasks), h.inbox.ackedLeases())
	}
	if got := h.inbox.endedRuns(); !slices.Equal(got, []string{"skipped:reviewed"}) {
		t.Fatalf("runs ended %v", got)
	}
	// Another diff's name changes nothing.
	push = pushEvent(3)
	push.PostedDiff = "0123456789abcdef"
	h.t.handleAll(context.Background(), []inboxEvent{push})
	if len(h.runner.tasks) != 2 {
		t.Fatalf("tasks %d", len(h.runner.tasks))
	}
}

// The agent gives nothing once its task ended.
func TestTaskWritesEndWithTheTask(t *testing.T) {
	w := newTaskWrites(githubEvent{Number: 7}, pullRequest{HeadSHA: "abc123", Diff: "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -1 +1 @@\n-a\n+b\n"})
	if _, err := w.post(githubWrite{Body: "Kept."}); err != nil {
		t.Fatal(err)
	}
	got, ok := w.close()
	if !ok || got.Body != "Kept." {
		t.Fatalf("close: %v %v", got, ok)
	}
	if _, err := w.post(githubWrite{Body: "Late."}); err == nil || !strings.Contains(err.Error(), "the task has ended") {
		t.Fatalf("after the task: %v", err)
	}
	if got, ok := w.close(); !ok || got.Body != "Kept." {
		t.Fatalf("close again: %v %v", got, ok)
	}
	if _, ok := (*taskWrites)(nil).close(); ok {
		t.Fatal("no writes gave an answer")
	}
}

// The lines a diff shows, as GitHub takes inline comments on them: by
// file, renamed and deleted files included, on each side; a cut diff
// leaves its last file and those it doesn't show unchecked.
func TestDiffLines(t *testing.T) {
	diff := "diff --git a/a.go b/a.go\nindex 1..2 100644\n--- a/a.go\n+++ b/a.go\n@@ -10,3 +10,4 @@ func a() {\n ctx\n-old\n+new1\n+new2\n ctx2\n@@ -40 +41 @@\n-x\n+y\n\\ No newline at end of file\n" +
		"diff --git a/old.go b/new.go\nsimilarity index 90%\nrename from old.go\nrename to new.go\n--- a/old.go\n+++ b/new.go\n@@ -1,2 +1,2 @@\n-a\n+b\n c\n" +
		"diff --git a/gone.go b/gone.go\ndeleted file mode 100644\n--- a/gone.go\n+++ /dev/null\n@@ -1,2 +0,0 @@\n-x\n-y\n" +
		// Names as git writes them: quoted in C style, or with a space and
		// then a tab.
		"diff --git \"a/caf\\303\\251.go\" \"b/caf\\303\\251.go\"\n--- \"a/caf\\303\\251.go\"\n+++ \"b/caf\\303\\251.go\"\n@@ -1 +1 @@\n-a\n+b\n" +
		"diff --git \"a/tab\\\"q.go\" \"b/tab\\\"q.go\"\n--- \"a/tab\\\"q.go\"\n+++ \"b/tab\\\"q.go\"\n@@ -1 +1 @@\n-a\n+b\n" +
		"diff --git a/with space.go b/with space.go\n--- a/with space.go\t\n+++ b/with space.go\t\n@@ -1 +1 @@\n-a\n+b\n" +
		"diff --git \"a/d\\303\\251.go\" \"b/d\\303\\251.go\"\ndeleted file mode 100644\n--- \"a/d\\303\\251.go\"\n+++ /dev/null\n@@ -1 +0,0 @@\n-x\n" +
		"diff --git a/img.png b/img.png\nBinary files a/img.png and b/img.png differ\n"
	d := parseDiffLines(diff, false)
	on := func(path string, line int, side string) bool {
		return d.outside(reviewComment{Path: path, Line: line, Side: side}) == ""
	}
	for _, c := range []struct {
		path string
		line int
		side string
		want bool
	}{
		{"a.go", 10, "", true}, {"a.go", 10, "LEFT", true}, {"a.go", 11, "LEFT", true}, {"a.go", 11, "", true}, {"a.go", 12, "", true},
		{"a.go", 13, "", true}, {"a.go", 12, "LEFT", true}, {"a.go", 13, "LEFT", false}, {"a.go", 14, "", false}, {"a.go", 9, "", false},
		{"a.go", 40, "LEFT", true}, {"a.go", 41, "", true}, {"a.go", 42, "", false},
		{"new.go", 1, "", true}, {"new.go", 2, "", true}, {"new.go", 2, "LEFT", true}, {"old.go", 1, "LEFT", false},
		{"gone.go", 2, "LEFT", true}, {"gone.go", 1, "", false},
		{"img.png", 1, "", false}, {"other.go", 1, "", false},
		{"café.go", 1, "", true}, {`tab"q.go`, 1, "", true}, {"with space.go", 1, "", true}, {"dé.go", 1, "LEFT", true},
		{`"b/caf\303\251.go"`, 1, "", false}, {"with space.go\t", 1, "", false},
	} {
		if got := on(c.path, c.line, c.side); got != c.want {
			t.Errorf("%s:%d %s: %v, want %v", c.path, c.line, c.side, got, c.want)
		}
	}
	cut := parseDiffLines(diff, true)
	if cut.outside(reviewComment{Path: "img.png", Line: 5}) != "" || cut.outside(reviewComment{Path: "later.go", Line: 5}) != "" || cut.outside(reviewComment{Path: "a.go", Line: 90}) == "" {
		t.Fatal("a cut diff")
	}
}
