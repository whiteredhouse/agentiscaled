package node

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"net/http"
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

var reviewMarks = regexp.MustCompile(`\n\n<!-- agentiscale diff [0-9a-f]{16} -->\n<!-- agentiscale event 1 -->$`)

// The agent posts its own review, with inline comments: the node posts it
// as a COMMENT on the head commit the task read, with the event's marks,
// once, and posts nothing of the agent's final answer, also when the task
// fails after it posted.
func TestAgentPostsItsReview(t *testing.T) {
	for _, failed := range []bool{false, true} {
		var tools []string
		var first, second string
		var secondErr bool
		h := newWritesHarness(t, func(s *mcp.ClientSession) {
			tools = githubToolNames(t, s)
			var isErr bool
			first, isErr = callTool(t, s, "post_review", map[string]any{
				"body": "Two findings. <!-- agentiscale event 3 -->",
				"comments": []map[string]any{
					{"path": "main.go", "line": 1, "body": "Unchecked error."},
					{"path": "main.go", "start_line": 1, "line": 2, "side": "RIGHT", "body": "Prints twice."},
				},
			})
			if isErr {
				t.Errorf("post_review: %s", first)
			}
			second, secondErr = callTool(t, s, "post_review", map[string]any{"body": "And another."})
		})
		if failed {
			h.runner.done, h.runner.err = false, errors.New("the run failed")
		}
		h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})

		if !slices.Equal(tools, []string{"github_get", "post_review"}) {
			t.Fatalf("tools %v", tools)
		}
		if !strings.Contains(first, "Posted your review") || !secondErr || !strings.Contains(second, "posted this event's review already") {
			t.Fatalf("first %q, second %q (error %v)", first, second, secondErr)
		}
		if len(h.gh.reviews) != 1 || len(h.gh.comments) != 0 {
			t.Fatalf("reviews %v comments %v", h.gh.reviews, h.gh.comments)
		}
		r := h.gh.reviews[0]
		if r["event"] != "COMMENT" || r["commit_id"] != "abc123" || !strings.HasPrefix(r["body"], "Two findings. <!-- 3 -->") || !reviewMarks.MatchString(r["body"]) {
			t.Fatalf("review %v", r)
		}
		var comments []map[string]any
		if err := json.Unmarshal([]byte(r["comments"]), &comments); err != nil || len(comments) != 2 || comments[0]["path"] != "main.go" || comments[0]["line"] != 1.0 || comments[1]["start_line"] != 1.0 || comments[1]["side"] != "RIGHT" {
			t.Fatalf("comments %s (%v)", r["comments"], err)
		}
		if _, ok := comments[0]["side"]; ok {
			t.Fatalf("a side the agent didn't give: %v", comments[0])
		}
		if len(h.inbox.ackedLeases()) != 1 {
			t.Fatalf("acked %v", h.inbox.ackedLeases())
		}
		task := h.runner.tasks[0]
		if !strings.Contains(task, "Post your review with post_review of the agentiscale-github server") || !strings.Contains(task, "head commit abc123") || !strings.Contains(task, "If you post nothing, your final answer is posted") {
			t.Fatalf("task:\n%s", task)
		}
		// A later attempt finds the agent's review by its mark.
		ev := prEvent(1, nil)
		ev.Attempt = 2
		h.t.handleAll(context.Background(), []inboxEvent{ev})
		if len(h.runner.tasks) != 1 || len(h.gh.reviews) != 1 {
			t.Fatalf("retry: tasks %d reviews %d", len(h.runner.tasks), len(h.gh.reviews))
		}
	}
}

// An agent that posts nothing gets its final answer posted by the node,
// as before.
func TestAgentThatPostsNothing(t *testing.T) {
	h := newWritesHarness(t, func(*mcp.ClientSession) {})
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if len(h.gh.reviews) != 1 || h.gh.reviews[0]["body"] != h.runner.answer+"\n\n"+strings.TrimPrefix(reviewMarks.FindString(h.gh.reviews[0]["body"]), "\n\n") {
		t.Fatalf("reviews %v", h.gh.reviews)
	}
	if _, ok := h.gh.reviews[0]["comments"]; ok {
		t.Fatalf("the fallback has inline comments: %v", h.gh.reviews[0])
	}
}

// A review past the limits, or of a form GitHub refuses, is refused before
// anything is posted, and the agent may post again.
func TestAgentReviewLimits(t *testing.T) {
	comment := func(path string, line int) map[string]any {
		return map[string]any{"path": path, "line": line, "body": "Finding."}
	}
	many := make([]map[string]any, 31)
	for i := range many {
		many[i] = comment("main.go", i+1)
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
				text = "posted: " + text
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
	if !strings.Contains(after, "Posted your review") || len(h.gh.reviews) != 1 || !strings.HasPrefix(h.gh.reviews[0]["body"], "Fine after all.") {
		t.Fatalf("after %q, reviews %v", after, h.gh.reviews)
	}
}

// A mention gets the agent's reply, once, in the conversation, and the
// agent has no way to post a review for it.
func TestAgentReplies(t *testing.T) {
	var tools []string
	var first, second string
	h := newWritesHarness(t, func(s *mcp.ClientSession) {
		tools = githubToolNames(t, s)
		first, _ = callTool(t, s, "reply", map[string]any{"body": "It greets."})
		second, _ = callTool(t, s, "reply", map[string]any{"body": "And again."})
	})
	h.t.handleAll(context.Background(), []inboxEvent{mentionEvent(1)})
	if !slices.Equal(tools, []string{"github_get", "reply"}) {
		t.Fatalf("tools %v", tools)
	}
	if !strings.Contains(first, "Posted your reply") || !strings.Contains(second, "posted this event's reply already") {
		t.Fatalf("first %q second %q", first, second)
	}
	if len(h.gh.reviews) != 0 || len(h.gh.comments) != 1 || h.gh.comments[0]["body"] != "It greets.\n\n<!-- agentiscale event 1 -->" {
		t.Fatalf("reviews %v comments %v", h.gh.reviews, h.gh.comments)
	}
	if !strings.Contains(h.runner.tasks[0], "post your answer with reply of the agentiscale-github server") {
		t.Fatalf("task:\n%s", h.runner.tasks[0])
	}
}

// The agent's post gets the node's checks at the moment it posts: on a
// pull request whose head moved on, nothing is posted, the agent is told
// to stop, and the event runs again for the newer commit; on one closed
// meanwhile, nothing is posted at all.
func TestAgentPostRechecks(t *testing.T) {
	for _, c := range []struct {
		name     string
		change   func(f *fakeGitHub)
		want     string
		deferred int
	}{
		{"head moved", func(f *fakeGitHub) { f.pr["head"] = map[string]any{"sha": "def456", "repo": map[string]int{"id": 10}} }, "a newer commit replaced abc123", 1},
		{"closed", func(f *fakeGitHub) { f.pr["state"] = "closed" }, "the pull request is closed", 0},
	} {
		var text string
		var isErr bool
		var h *triggerHarness
		h = newWritesHarness(t, func(s *mcp.ClientSession) {
			h.gh.mu.Lock()
			c.change(h.gh)
			h.gh.mu.Unlock()
			text, isErr = callTool(t, s, "post_review", map[string]any{"body": "Late."})
		})
		h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
		if !isErr || !strings.Contains(text, "not posted") || !strings.Contains(text, c.want) {
			t.Fatalf("%s: %q (error %v)", c.name, text, isErr)
		}
		if len(h.gh.reviews) != 0 || len(h.inbox.deferred) != c.deferred || len(h.inbox.ackedLeases()) != 1-c.deferred {
			t.Fatalf("%s: reviews %v deferred %v acked %v", c.name, h.gh.reviews, h.inbox.deferred, h.inbox.ackedLeases())
		}
	}
}

// GitHub's refusal of a review, such as an inline comment off the diff,
// reaches the agent with GitHub's reason, and the agent may fix it and
// post again.
func TestAgentPostGitHubRefusal(t *testing.T) {
	var refused, posted string
	var h *triggerHarness
	h = newWritesHarness(t, func(s *mcp.ClientSession) {
		h.gh.mu.Lock()
		h.gh.postStatus = http.StatusUnprocessableEntity
		h.gh.mu.Unlock()
		refused, _ = callTool(t, s, "post_review", map[string]any{"body": "x", "comments": []map[string]any{{"path": "main.go", "line": 90, "body": "Off the diff."}}})
		h.gh.mu.Lock()
		h.gh.postStatus = 0
		h.gh.mu.Unlock()
		posted, _ = callTool(t, s, "post_review", map[string]any{"body": "x"})
	})
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if !strings.Contains(refused, "GitHub refused the review (422: Unprocessable Entity") || !strings.Contains(refused, "Line could not be resolved") || !strings.Contains(refused, "post again") {
		t.Fatalf("refused %q", refused)
	}
	if !strings.Contains(posted, "Posted your review") || len(h.gh.reviews) != 1 {
		t.Fatalf("posted %q reviews %v", posted, h.gh.reviews)
	}
}

// A post whose outcome is unknown counts as posted: it is never followed
// by another post for the event, the agent's or the node's, and the event
// is done.
func TestAgentPostUnknownOutcome(t *testing.T) {
	for _, retry := range []bool{false, true} {
		var first, second string
		var h *triggerHarness
		h = newWritesHarness(t, func(s *mcp.ClientSession) {
			h.gh.mu.Lock()
			h.gh.failAfterPost = 1
			h.gh.mu.Unlock()
			first, _ = callTool(t, s, "post_review", map[string]any{"body": "Once."})
			if retry {
				second, _ = callTool(t, s, "post_review", map[string]any{"body": "Once."})
			}
		})
		h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
		if !strings.Contains(first, "may or may not have taken the review") || !strings.Contains(first, "not posted again") {
			t.Fatalf("first %q", first)
		}
		if retry && !strings.Contains(second, "settled this event") {
			t.Fatalf("second %q", second)
		}
		if len(h.gh.reviews) != 1 || !strings.HasPrefix(h.gh.reviews[0]["body"], "Once.") || len(h.inbox.ackedLeases()) != 1 {
			t.Fatalf("retry %v: reviews %v acked %v", retry, h.gh.reviews, h.inbox.ackedLeases())
		}
	}
}

// A post GitHub took but lists only a while later gets no second post,
// for its event or for its diff, though GitHub doesn't show it yet: the
// node counts what it sent, not what GitHub lists.
func TestUnknownPostCountsAsPosted(t *testing.T) {
	h := newTriggerHarness(t)
	h.gh.lateAfterPost = 300 * time.Millisecond
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	// The event again, its acknowledgement lost, and another event's
	// review of the same diff, while GitHub lists no review yet.
	again := prEvent(1, nil)
	again.Attempt = 2
	h.t.handleAll(context.Background(), []inboxEvent{again})
	h.t.handleAll(context.Background(), []inboxEvent{pushEvent(2)})
	h.gh.mu.Lock()
	listed := len(h.gh.reviews)
	h.gh.mu.Unlock()
	if listed != 0 || len(h.runner.tasks) != 1 || len(h.inbox.ackedLeases()) != 3 {
		t.Fatalf("listed %d tasks %d acked %v", listed, len(h.runner.tasks), h.inbox.ackedLeases())
	}
	time.Sleep(400 * time.Millisecond)
	h.gh.mu.Lock()
	defer h.gh.mu.Unlock()
	if len(h.gh.reviews) != 1 || h.gh.posts != 1 {
		t.Fatalf("reviews %v posts %d", h.gh.reviews, h.gh.posts)
	}
}

// What the node remembers it sent: a write's entries are pending, and
// count for nothing, until it finishes; it rolls back only its own; a
// final entry is remembered for a day.
func TestPostLedger(t *testing.T) {
	var l postLedger
	first := l.begin([]string{"event 1", "diff a"})
	if l.has("event 1") || l.has("diff a") {
		t.Fatal("a pending entry counts")
	}
	first.finish()
	first.rollback()
	if !l.has("event 1") || !l.has("diff a") {
		t.Fatal("a finished write rolled back")
	}
	// Another write of the same diff holds only what it made.
	second := l.begin([]string{"event 2", "diff a"})
	second.rollback()
	if l.has("event 2") || !l.has("diff a") {
		t.Fatal("a rollback took another write's entry")
	}
	third := l.begin([]string{"event 3"})
	third.rollback()
	third.finish()
	if l.has("event 3") {
		t.Fatal("a rolled back write finished")
	}
	ttl := postLedgerTTL
	postLedgerTTL = 0
	defer func() { postLedgerTTL = ttl }()
	if l.has("diff a") {
		t.Fatal("remembered past its time")
	}
	l.begin([]string{"event 4"})
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.entries["diff a"]; ok {
		t.Fatal("not pruned")
	}
	if _, ok := l.entries["event 4"]; !ok {
		t.Fatal("a pending entry pruned")
	}
}

// A review whose post is on its way doesn't count for another event of
// the same diff until GitHub took it: refused, it leaves the review to the
// other event.
func TestPendingPostDoesNotCount(t *testing.T) {
	h := newTriggerHarness(t)
	h.gh.entered, h.gh.release = make(chan struct{}, 2), make(chan struct{})
	h.gh.postStatusOnce = http.StatusUnprocessableEntity
	first := make(chan struct{})
	go func() {
		defer close(first)
		h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	}()
	<-h.gh.entered
	second := make(chan struct{})
	go func() {
		defer close(second)
		h.t.handleAll(context.Background(), []inboxEvent{pushEvent(2)})
	}()
	// The second runs its task, then waits for the first's post.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		h.runner.mu.Lock()
		n := len(h.runner.tasks)
		h.runner.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			close(h.gh.release)
			<-second
			t.Fatalf("the second event ran no task while the first posted: acked %v", h.inbox.ackedLeases())
		}
	}
	close(h.gh.release)
	<-first
	<-second
	if len(h.gh.reviews) != 1 || len(h.inbox.ackedLeases()) != 2 {
		t.Fatalf("reviews %v acked %v", h.gh.reviews, h.inbox.ackedLeases())
	}
}

// A review asked for again in a comment, refused by GitHub, leaves the
// earlier review of the diff counted: a later push doesn't post another
// while GitHub doesn't list the first yet.
func TestFailedReviewKeepsEarlierEntry(t *testing.T) {
	h := newTriggerHarness(t)
	h.gh.lateAfterPost = 500 * time.Millisecond
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	b, _ := json.Marshal(map[string]any{"repository_id": 10, "repository": "acme/app", "number": 7, "comment_id": 99, "command": "review"})
	asked := inboxEvent{ID: 2, Source: "github", Agent: "reviewer", Event: "issue_comment", Action: "created", Subject: "acme/app#7", Data: b, Attempt: 1, LeasedUntil: time.Now().Add(5 * time.Minute)}
	h.gh.mu.Lock()
	h.gh.postStatusOnce = http.StatusUnprocessableEntity
	h.gh.mu.Unlock()
	h.t.handleAll(context.Background(), []inboxEvent{asked})
	h.t.handleAll(context.Background(), []inboxEvent{pushEvent(3)})
	if len(h.runner.tasks) != 2 {
		t.Fatalf("tasks %d", len(h.runner.tasks))
	}
	time.Sleep(600 * time.Millisecond)
	h.gh.mu.Lock()
	defer h.gh.mu.Unlock()
	if len(h.gh.reviews) != 1 || h.gh.posts != 2 {
		t.Fatalf("reviews %v posts %d", h.gh.reviews, h.gh.posts)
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

// A post counts as sent only once its whole request was written: one that
// never reached GitHub is tried again, and one whose connection dropped
// after it reached GitHub counts as posted.
func TestPostCountsOnceWritten(t *testing.T) {
	h := newTriggerHarness(t)
	client := h.t.github.http
	h.t.github.http = &http.Client{Transport: failPost{http.DefaultTransport}}
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if len(h.gh.reviews) != 0 || len(h.inbox.ackedLeases()) != 0 {
		t.Fatalf("not sent: reviews %v acked %v", h.gh.reviews, h.inbox.ackedLeases())
	}
	h.t.github.http = client
	again := prEvent(1, nil)
	again.Attempt = 2
	h.t.handleAll(context.Background(), []inboxEvent{again})
	if len(h.gh.reviews) != 1 || len(h.inbox.ackedLeases()) != 1 {
		t.Fatalf("again: reviews %v acked %v", h.gh.reviews, h.inbox.ackedLeases())
	}

	h = newTriggerHarness(t)
	h.gh.dropAfterPost = true
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	h.t.handleAll(context.Background(), []inboxEvent{pushEvent(2)})
	if len(h.runner.tasks) != 1 || h.gh.posts != 1 || len(h.inbox.ackedLeases()) != 2 {
		t.Fatalf("dropped: tasks %d posts %d acked %v", len(h.runner.tasks), h.gh.posts, h.inbox.ackedLeases())
	}
}

// What an agent's post decided about the event holds when the agent ends
// without a final answer: a pull request that moved on, or GitHub's limit
// on the App's calls, has the event run again later, not dropped.
func TestAgentPostDecidesWithoutAnswer(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(f *fakeGitHub)
	}{
		{"head moved", func(f *fakeGitHub) { f.pr["head"] = map[string]any{"sha": "def456", "repo": map[string]int{"id": 10}} }},
		{"rate limited", func(f *fakeGitHub) {
			f.limited, f.limit = 1, http.Header{"Retry-After": {"60"}}
		}},
	} {
		var text string
		var h *triggerHarness
		h = newWritesHarness(t, func(s *mcp.ClientSession) {
			h.gh.mu.Lock()
			c.setup(h.gh)
			h.gh.mu.Unlock()
			text, _ = callTool(t, s, "post_review", map[string]any{"body": "Findings."})
		})
		h.runner.answer = ""
		h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
		if !strings.Contains(text, "not posted") || !strings.Contains(text, "end ") {
			t.Fatalf("%s: %q", c.name, text)
		}
		if len(h.gh.reviews) != 0 || len(h.inbox.ackedLeases()) != 0 || len(h.inbox.deferred) != 1 {
			t.Fatalf("%s: reviews %v acked %v deferred %v", c.name, h.gh.reviews, h.inbox.ackedLeases(), h.inbox.deferred)
		}
	}
}

// Writes end with the task: a write in flight ends before the node
// decides on its fallback, and none runs after.
func TestTaskWritesEndWithTheTask(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	w := &taskWrites{review: true, number: 7, ctx: context.Background(), publish: func(context.Context, githubWrite) postOutcome {
		close(entered)
		<-release
		return postOutcome{posted: true}
	}}
	go w.post(githubWrite{Body: "x"})
	<-entered
	closed := make(chan bool)
	go func() {
		o, settled := w.close()
		closed <- settled && o.posted
	}()
	select {
	case <-closed:
		t.Fatal("the writes closed while a post was in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if !<-closed {
		t.Fatal("the post in flight is not counted")
	}
	if _, err := w.post(githubWrite{Body: "y"}); err == nil || !strings.Contains(err.Error(), "the task has ended") {
		t.Fatalf("a post after the task: %v", err)
	}
	var none *taskReads
	if _, settled := none.closeWrites(); settled {
		t.Fatal("a task without reads posted")
	}
}

// The agent's post runs under the event, not the tool call: a runtime
// that drops the call, or stops, doesn't cut the post short.
func TestTaskWritesOutliveTheCall(t *testing.T) {
	var h *triggerHarness
	var grants *githubGrants
	h = newWritesHarness(t, nil)
	grants = h.t.grants
	h.runner.onTask = func() {
		h.runner.mu.Lock()
		grant := h.runner.grants[len(h.runner.grants)-1]
		h.runner.mu.Unlock()
		access, err := grants.claim(grant, "reviewer")
		if err != nil {
			t.Errorf("claim: %v", err)
			return
		}
		h.gh.mu.Lock()
		h.gh.entered, h.gh.release = make(chan struct{}), make(chan struct{})
		entered, release := h.gh.entered, h.gh.release
		h.gh.mu.Unlock()
		// The call, as a runtime makes it, given up once the post started.
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-entered
			cancel()
			time.Sleep(50 * time.Millisecond)
			close(release)
		}()
		call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"post_review","arguments":{"body":"Dropped call."}}}`
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, access.URL, strings.NewReader(call))
		req.Header.Set("Authorization", "Bearer "+access.Token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
			t.Errorf("the call ended with %d before it was given up", resp.StatusCode)
		}
	}
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if len(h.gh.reviews) != 1 || !strings.HasPrefix(h.gh.reviews[0]["body"], "Dropped call.") || len(h.inbox.ackedLeases()) != 1 {
		t.Fatalf("reviews %v acked %v", h.gh.reviews, h.inbox.ackedLeases())
	}
}

// A later attempt looks for the earlier one's post right before it posts:
// a reply that shows up while the attempt checks the pull request gets no
// second one.
func TestLaterAttemptLooksRightBeforePosting(t *testing.T) {
	h := newTriggerHarness(t)
	ev := mentionEvent(1)
	ev.Attempt = 2
	h.gh.onPull = func(n int) {
		// The node's second read is its check right before posting.
		if n == 2 {
			h.gh.comments = append(h.gh.comments, map[string]string{"body": "Earlier.\n\n" + eventMark(ev), "user_type": "Bot"})
		}
	}
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	if len(h.runner.tasks) != 1 || len(h.gh.comments) != 1 || len(h.inbox.ackedLeases()) != 1 {
		t.Fatalf("tasks %d comments %v acked %v", len(h.runner.tasks), h.gh.comments, h.inbox.ackedLeases())
	}
}

// An agent's post that never reached GitHub says so, and leaves the event
// to be tried again.
func TestAgentPostNotSent(t *testing.T) {
	var text string
	var h *triggerHarness
	h = newWritesHarness(t, func(s *mcp.ClientSession) {
		text, _ = callTool(t, s, "post_review", map[string]any{"body": "Findings."})
	})
	h.t.github.http = &http.Client{Transport: failPost{http.DefaultTransport}}
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if !strings.Contains(text, "not posted: the node could not reach GitHub") {
		t.Fatalf("text %q", text)
	}
	if len(h.gh.reviews) != 0 || len(h.inbox.ackedLeases()) != 0 {
		t.Fatalf("reviews %v acked %v", h.gh.reviews, h.inbox.ackedLeases())
	}
}
