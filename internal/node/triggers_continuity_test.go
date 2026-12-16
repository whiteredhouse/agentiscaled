package node

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// thread is a review thread of pull request acme/app#7 as GitHub's
// GraphQL API gives it, started by an inline comment of review, with
// replies.
func thread(id string, review int, resolved, outdated bool, path string, line int, comments ...[2]string) map[string]any {
	var nodes []map[string]any
	for i, c := range comments {
		n := map[string]any{"body": c[1], "author": map[string]string{"login": c[0]}}
		if i == 0 {
			n["pullRequestReview"] = map[string]any{"fullDatabaseId": strconv.Itoa(review)}
		}
		nodes = append(nodes, n)
	}
	return map[string]any{"id": id, "isResolved": resolved, "isOutdated": outdated, "path": path, "line": line, "originalLine": line,
		"pullRequest": map[string]any{"number": 7, "repository": map[string]any{"nameWithOwner": "acme/app"}},
		"comments":    map[string]any{"nodes": nodes}}
}

// earlierGitHub gives h's pull request an earlier review by the agent, on
// commit old111, with an open thread and its reply, a resolved thread,
// another agent's review and thread, and a comment in the conversation
// since; a thread of another pull request; and a thread the agent's new
// review starts. The pull request's head abc123 builds on old111.
func earlierGitHub(h *triggerHarness) {
	h.gh.mu.Lock()
	defer h.gh.mu.Unlock()
	h.gh.reviews = []map[string]string{
		{"id": "40", "body": "Another agent's review.\n\n<!-- agentiscale diff 9999999999999999 -->", "commit_id": "old111", "user_type": "Bot", "at": "2026-12-15T09:30:00Z"},
		{"id": "41", "body": "Earlier finding: greet() ignores its error.\n\n<!-- agentiscale diff 0123456789abcdef -->", "commit_id": "old111", "user_type": "Bot", "at": "2026-12-15T10:00:00Z"},
	}
	h.gh.comments = []map[string]string{
		{"body": "Written before the review.", "login": "octocat", "user_type": "User", "at": "2026-12-15T09:00:00Z"},
		{"body": "Pushed a fix for the error.", "login": "octocat", "user_type": "User", "at": "2026-12-15T11:00:00Z"},
		{"body": "A bot's status.", "login": "ci", "user_type": "Bot", "at": "2026-12-15T11:30:00Z"},
	}
	h.gh.threads = []map[string]any{
		thread("PRRT_open", 41, false, true, "main.go", 2, [2]string{"agentiscale-net", "greet() drops the error."}, [2]string{"octocat", "Fixed in the next commit?"}),
		thread("PRRT_done", 41, true, false, "main.go", 3, [2]string{"agentiscale-net", "Already resolved."}),
		thread("PRRT_other", 40, false, false, "main.go", 1, [2]string{"agentiscale-net", "Another agent's thread."}),
		thread("PRRT_elsewhere", 41, false, false, "main.go", 1, [2]string{"agentiscale-net", "A thread of another pull request."}),
		// The fake answers each post with review ID postID, past 32 bits.
		thread("PRRT_new", 3000000001, false, false, "main.go", 2, [2]string{"agentiscale-net", "Unchecked error."}),
	}
	h.gh.postID = 3000000001
	h.gh.threads[3]["pullRequest"] = map[string]any{"number": 8, "repository": map[string]any{"nameWithOwner": "acme/app"}}
	h.gh.diffs = map[string]string{"old111...abc123": "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -2,1 +2,1 @@\n-greet()\n+if err := greet(); err != nil { return }\n"}
}

// earlierReviews are the agent's earlier review runs as the control
// service names them: the review on old111, with GitHub's ID id, and the
// threads it keeps for it, of which GitHub has one resolved since, one on
// another pull request, and one no longer.
func earlierReviews(id string) []earlierReview {
	return []earlierReview{{Commit: "old111", Diff: "0123456789abcdef", ID: id, Threads: []string{"PRRT_gone", "PRRT_done", "PRRT_elsewhere", "PRRT_open"}}}
}

// A review builds on the agent's earlier review the control service
// names: the task gets that review, the open threads the control service
// keeps for it with their replies, the conversation since, and the
// changes since its commit, but not another agent's review or thread, a
// resolved thread, one of another pull request, a bot's comment or one
// from before.
func TestReviewBuildsOnTheEarlierReview(t *testing.T) {
	h := newTriggerHarness(t)
	earlierGitHub(h)
	ev := pushEvent(1)
	ev.Reviews = earlierReviews("41")
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	if len(h.runner.tasks) != 1 || len(h.gh.reviews) != 3 {
		t.Fatalf("tasks %d reviews %d", len(h.runner.tasks), len(h.gh.reviews))
	}
	task := h.runner.tasks[0]
	for _, want := range []string{
		"your latest review is on commit old111", "Your review covers the whole diff", "Start with the changes since that commit",
		"Your latest review, on commit old111:\nEarlier finding: greet() ignores its error.\n",
		"T1, main.go:2 (outdated", "@agentiscale-net: greet() drops the error.", "@octocat: Fixed in the next commit?",
		"The conversation since your latest review:\n\n@octocat: Pushed a fix for the error.",
		"Changes since your last review (old111", "+if err := greet(); err != nil { return }",
	} {
		if !strings.Contains(task, want) {
			t.Fatalf("task lacks %q:\n%s", want, task)
		}
	}
	for _, unwanted := range []string{"Another agent", "Already resolved", "another pull request", "Written before", "A bot's status", "T2", "agentiscale diff 0123"} {
		if strings.Contains(task, unwanted) {
			t.Fatalf("task has %q:\n%s", unwanted, task)
		}
	}
	// What GitHub says goes between the markers.
	if strings.Index(task, "Earlier finding") < strings.Index(task, markerOpen) || strings.Index(task, "Changes since your last review (") < strings.Index(task, markerOpen) {
		t.Fatalf("earlier review outside the data:\n%s", task)
	}
}

// A review whose ID the node never learnt (its post went unanswered) is
// found by its commit and its diff's mark; a branch rewritten since, its
// commit no longer in the head's history, is reviewed whole again.
func TestReviewBuildsOnAnUnansweredReviewAfterARewrite(t *testing.T) {
	h := newTriggerHarness(t)
	earlierGitHub(h)
	h.gh.mergeBases = map[string]string{"old111...abc123": "root000"}
	ev := pushEvent(1)
	ev.Reviews = earlierReviews("")
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	task := h.runner.tasks[0]
	for _, want := range []string{"Earlier finding: greet() ignores its error.", "The branch was rewritten since", "T1, main.go:2"} {
		if !strings.Contains(task, want) {
			t.Fatalf("task lacks %q:\n%s", want, task)
		}
	}
	if strings.Contains(task, "Changes since your last review (") {
		t.Fatalf("changes since a commit no longer in the branch:\n%s", task)
	}
}

// Changes since that GitHub won't give, as for a diff too large to
// compare, leave the agent to review the whole diff again, not to look for
// a section that isn't there.
func TestReviewWithoutTheChangesSinceCoversTheWholeDiff(t *testing.T) {
	h := newTriggerHarness(t)
	earlierGitHub(h)
	h.gh.diffs = map[string]string{"old111...abc123": tooLargeDiff}
	ev := pushEvent(1)
	ev.Reviews = earlierReviews("41")
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	task := h.runner.tasks[0]
	for _, want := range []string{"Earlier finding: greet() ignores its error.", "can't be shown here", "review the whole diff again"} {
		if !strings.Contains(task, want) {
			t.Fatalf("task lacks %q:\n%s", want, task)
		}
	}
	for _, unwanted := range []string{"Start with the changes since", "Changes since your last review ("} {
		if strings.Contains(task, unwanted) {
			t.Fatalf("task has %q:\n%s", unwanted, task)
		}
	}
}

// A busy conversation since, past a page of comments, gives the agent
// its latest comments.
func TestReviewReadsTheLatestConversation(t *testing.T) {
	h := newTriggerHarness(t)
	earlierGitHub(h)
	h.gh.mu.Lock()
	at := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for i := range 150 {
		h.gh.comments = append(h.gh.comments, map[string]string{"body": fmt.Sprintf("Comment %03d.", i), "login": "octocat", "user_type": "User", "at": at.Add(time.Duration(i) * time.Minute).Format(time.RFC3339)})
	}
	h.gh.mu.Unlock()
	ev := pushEvent(1)
	ev.Reviews = earlierReviews("41")
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	task := h.runner.tasks[0]
	if !strings.Contains(task, "@octocat: Comment 149.") || !strings.Contains(task, "@octocat: Comment 130.") {
		t.Fatalf("task lacks the latest comments:\n%s", task)
	}
	if strings.Contains(task, "Comment 129.") || strings.Contains(task, "Pushed a fix") {
		t.Fatalf("task has more than the latest %d comments:\n%s", maxConversation, task)
	}
}

// Changes since longer than the prompt holds, as after a large merge of
// the base, may be cut before the pull request's own edits: the agent
// reviews the whole diff again.
func TestReviewWithCutChangesSinceCoversTheWholeDiff(t *testing.T) {
	h := newTriggerHarness(t)
	earlierGitHub(h)
	h.gh.diffs = map[string]string{"old111...abc123": "diff --git a/vendor.go b/vendor.go\n--- a/vendor.go\n+++ b/vendor.go\n@@ -1,1 +1,5000 @@\n" + strings.Repeat("+// merged from the base branch\n", 5000)}
	ev := pushEvent(1)
	ev.Reviews = earlierReviews("41")
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	task := h.runner.tasks[0]
	for _, want := range []string{"too long to show whole", "review the whole diff again", "were cut here"} {
		if !strings.Contains(task, want) {
			t.Fatalf("task lacks %q:\n%s", want, task)
		}
	}
	if strings.Contains(task, "Start with the changes since") {
		t.Fatalf("task focuses on cut changes:\n%s", task)
	}
}

// A review whose ID the node never learnt is the newest with its commit
// and mark: a review asked for again on the same commit carries the
// same mark as the one before it.
func TestUnansweredReviewIsTheNewestWithItsMark(t *testing.T) {
	h := newTriggerHarness(t)
	earlierGitHub(h)
	h.gh.mu.Lock()
	h.gh.reviews = append(h.gh.reviews, map[string]string{"id": "42", "body": "Asked again: the error is still dropped.\n\n<!-- agentiscale diff 0123456789abcdef -->", "commit_id": "old111", "user_type": "Bot", "at": "2026-12-15T11:15:00Z"})
	h.gh.mu.Unlock()
	ev := pushEvent(1)
	ev.Reviews = earlierReviews("")
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	task := h.runner.tasks[0]
	if !strings.Contains(task, "Asked again: the error is still dropped.") || strings.Contains(task, "Earlier finding") {
		t.Fatalf("not the newest review:\n%s", task)
	}
	// The conversation since is since that review.
	if strings.Contains(task, "Pushed a fix for the error.") {
		t.Fatalf("conversation from before the newest review:\n%s", task)
	}
}

// A thread with more replies than the task holds gives the agent the
// finding and the latest replies, saying some between were left out: the
// latest may say the issue still stands.
func TestLongThreadKeepsItsLatestReply(t *testing.T) {
	h := newTriggerHarness(t)
	earlierGitHub(h)
	h.gh.mu.Lock()
	comments := [][2]string{{"agentiscale-net", "greet() drops the error."}}
	for i := 1; i < 25; i++ {
		comments = append(comments, [2]string{"octocat", fmt.Sprintf("Reply %02d.", i)})
	}
	comments[24][1] = "Still broken after the fix."
	h.gh.threads[0] = thread("PRRT_open", 41, false, true, "main.go", 2, comments...)
	h.gh.mu.Unlock()
	ev := pushEvent(1)
	ev.Reviews = earlierReviews("41")
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	task := h.runner.tasks[0]
	for _, want := range []string{"@agentiscale-net: greet() drops the error.\n[5 earlier replies left out; the latest follow.]\n@octocat: Reply 06.", "@octocat: Still broken after the fix."} {
		if !strings.Contains(task, want) {
			t.Fatalf("task lacks %q:\n%s", want, task)
		}
	}
	if strings.Contains(task, "Reply 05.") {
		t.Fatalf("task has a left-out reply:\n%s", task)
	}
}

// Without earlier reviews GitHub has, as when none was taken, the review
// starts afresh, as before.
func TestReviewWithoutEarlierReviews(t *testing.T) {
	h := newTriggerHarness(t)
	earlierGitHub(h)
	ev := pushEvent(1)
	ev.Reviews = []earlierReview{{Commit: "gone000", Diff: "fedcba9876543210"}}
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	if len(h.runner.tasks) != 1 || strings.Contains(h.runner.tasks[0], "You reviewed this pull request before") {
		t.Fatalf("tasks %v", h.runner.tasks)
	}
}

// The same lines pushed again on another commit keep the earlier review:
// a review names its diff, not its commit.
func TestSameLinesPushedAgainKeepTheReview(t *testing.T) {
	h := newTriggerHarness(t)
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if len(h.gh.reviews) != 1 {
		t.Fatalf("reviews %v", h.gh.reviews)
	}
	h.gh.mu.Lock()
	h.gh.pr["head"] = map[string]any{"sha": "def456", "repo": map[string]int{"id": 10}}
	h.gh.diffs = map[string]string{"base1...def456": h.runner.tasks[0][strings.Index(h.runner.tasks[0], "diff --git"):strings.Index(h.runner.tasks[0], "\n"+markerClose)]}
	h.gh.mu.Unlock()
	push := pushEvent(2)
	push.Data = []byte(`{"repository_id":10,"repository":"acme/app","number":7,"head_sha":"def456","from_fork":false,"draft":false}`)
	h.t.handleAll(context.Background(), []inboxEvent{push})
	if len(h.runner.tasks) != 1 || len(h.gh.reviews) != 1 || !slices.Contains(h.inbox.endedRuns(), "skipped:reviewed") {
		t.Fatalf("the same lines again: tasks %d reviews %d runs %v", len(h.runner.tasks), len(h.gh.reviews), h.inbox.endedRuns())
	}
	// Another line is a new diff.
	h.gh.mu.Lock()
	h.gh.pr["head"] = map[string]any{"sha": "fed789", "repo": map[string]int{"id": 10}}
	h.gh.mu.Unlock()
	push = pushEvent(3)
	push.Data = []byte(`{"repository_id":10,"repository":"acme/app","number":7,"head_sha":"fed789","from_fork":false,"draft":false}`)
	h.gh.diffs = map[string]string{"base1...fed789": "diff --git a/main.go b/main.go\n+other\n"}
	h.t.handleAll(context.Background(), []inboxEvent{push})
	if len(h.gh.reviews) != 2 {
		t.Fatalf("another diff: reviews %d", len(h.gh.reviews))
	}
}

// The agent names the threads of its earlier reviews that the changes
// fixed, which the node checks are its open threads. When it finishes the
// posted review's run, the node reports the threads the review started
// and those it fixed, and resolves, after the post, only those the
// control service answers, of those it named.
func TestReviewResolvesTheThreadsControlAllows(t *testing.T) {
	var refused, other string
	var resolvedMeanwhile int
	var h *triggerHarness
	review := func(s *mcp.ClientSession) {
		refused, _ = callTool(t, s, "post_review", map[string]any{"body": "Fixed.", "resolve": []string{"T2"}})
		callTool(t, s, "post_review", map[string]any{"body": "The error is handled now; one thing stands.", "resolve": []string{"T1", "T1"},
			"comments": []map[string]any{{"path": "main.go", "line": 2, "body": "Unchecked error."}}})
		h.gh.mu.Lock()
		resolvedMeanwhile = len(h.gh.resolved)
		h.gh.mu.Unlock()
	}
	h = newWritesHarness(t, review)
	earlierGitHub(h)
	// The control service answers a thread the node didn't name too.
	h.inbox.allow = []string{"PRRT_open", "PRRT_other"}
	// Threads are resolved while the lease is live, before the ack, so
	// the event's token can still be renewed.
	ackedBefore := -1
	h.gh.onResolve = func() { ackedBefore = len(h.inbox.ackedLeases()) }
	ev := pushEvent(1)
	ev.Reviews, ev.KeepsThreads = earlierReviews("41"), true
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	if !strings.Contains(refused, `"T2" is not one of your open threads`) {
		t.Fatalf("an unknown thread: %q", refused)
	}
	if h.inbox.outcomes[1] != "posted" || !slices.Equal(h.inbox.threads[1], []string{"PRRT_new"}) || !slices.Equal(h.inbox.resolve[1], []string{"PRRT_open"}) {
		t.Fatalf("run %s threads %v resolve %v", h.inbox.outcomes[1], h.inbox.threads[1], h.inbox.resolve[1])
	}
	if resolvedMeanwhile != 0 || !slices.Equal(h.gh.resolved, []string{"PRRT_open"}) || len(h.gh.reviews) != 3 {
		t.Fatalf("resolved %v (meanwhile %d), reviews %d", h.gh.resolved, resolvedMeanwhile, len(h.gh.reviews))
	}
	if ackedBefore != 0 || len(h.inbox.ackedLeases()) != 1 {
		t.Fatalf("acked %d before resolving, %d after", ackedBefore, len(h.inbox.ackedLeases()))
	}
	if !strings.Contains(h.runner.tasks[0], "post_review's resolve") {
		t.Fatalf("the task doesn't say how to resolve:\n%s", h.runner.tasks[0])
	}

	// A thread the control service doesn't allow stays open.
	h = newWritesHarness(t, review)
	earlierGitHub(h)
	h.inbox.allow = []string{}
	ev = pushEvent(1)
	ev.Reviews, ev.KeepsThreads = earlierReviews("41"), true
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	if !slices.Equal(h.inbox.resolve[1], []string{"PRRT_open"}) || len(h.gh.resolved) != 0 {
		t.Fatalf("not allowed: resolve %v resolved %v", h.inbox.resolve[1], h.gh.resolved)
	}

	// A control service that doesn't keep threads gets none, and none is
	// resolved.
	h = newWritesHarness(t, review)
	earlierGitHub(h)
	ev = pushEvent(1)
	ev.Reviews = earlierReviews("41")
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	if h.inbox.outcomes[1] != "posted" || h.inbox.threads[1] != nil || h.inbox.resolve[1] != nil || len(h.gh.resolved) != 0 {
		t.Fatalf("without keeps_threads: run %s threads %v resolve %v resolved %v", h.inbox.outcomes[1], h.inbox.threads[1], h.inbox.resolve[1], h.gh.resolved)
	}

	// Without threads to resolve, resolve is refused.
	h2 := newWritesHarness(t, func(s *mcp.ClientSession) {
		other, _ = callTool(t, s, "post_review", map[string]any{"body": "Fine.", "resolve": []string{"T1"}})
	})
	h2.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if !strings.Contains(other, "no open threads") {
		t.Fatalf("no threads: %q", other)
	}
}

// A review GitHub refused reports and resolves no thread.
func TestRefusedReviewResolvesNothing(t *testing.T) {
	h := newWritesHarness(t, func(s *mcp.ClientSession) {
		callTool(t, s, "post_review", map[string]any{"body": "Fixed.", "resolve": []string{"T1"}})
	})
	earlierGitHub(h)
	h.gh.postStatus = 403
	ev := pushEvent(1)
	ev.Reviews, ev.KeepsThreads = earlierReviews("41"), true
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	if h.inbox.outcomes[1] == "posted" || h.inbox.resolve[1] != nil || len(h.gh.resolved) != 0 {
		t.Fatalf("run %s resolve %v resolved %v", h.inbox.outcomes[1], h.inbox.resolve[1], h.gh.resolved)
	}
}

// A clean rebase or a merge of the base moves a diff's hunks and changes
// its blob IDs and context, but adds and removes the same lines: it keeps
// the diff's key. Another added line doesn't.
func TestDiffKeyNamesChangedLines(t *testing.T) {
	before := "diff --git a/main.go b/main.go\nindex 1111111..2222222 100644\n--- a/main.go\n+++ b/main.go\n@@ -1,2 +1,3 @@ func main() {\n package main\n+fmt.Println(\"hi\")\n func main() {}\n"
	// Rebased on a base that changed nothing in the file: other blob
	// IDs, the same edit in the same place.
	rebased := strings.Replace(before, "index 1111111..2222222", "index 3333333..4444444", 1)
	other := strings.Replace(before, `"hi"`, `"hello"`, 1)
	moved := strings.Replace(before, "@@ func main() {", "@@ func run() {", 1)
	beside := strings.Replace(before, " func main() {}", " func run() {}", 1)
	// The same setting changed in the second of two identical blocks:
	// the same heading and lines, another place.
	block := "@@ -%d,3 +%d,3 @@ var defaults = map[string]int{\n \"a\": 1,\n-\"b\": 2,\n+\"b\": 3,\n"
	first := "diff --git a/c.go b/c.go\n--- a/c.go\n+++ b/c.go\n" + fmt.Sprintf(block, 10, 10)
	second := "diff --git a/c.go b/c.go\n--- a/c.go\n+++ b/c.go\n" + fmt.Sprintf(block, 20, 20)
	key := func(d string) string { return diffKey(pullRequest{HeadSHA: d[:8], Diff: d}, "a") }
	if key(before) != key(rebased) {
		t.Error("a clean rebase changed the key")
	}
	for name, d := range map[string]string{"another added line": other, "the same edit in another function": moved, "the same edit beside other code": beside} {
		if key(before) == key(d) {
			t.Errorf("%s kept the key", name)
		}
	}
	if key(first) == key(second) {
		t.Error("the same edit in another of identical blocks kept the key")
	}
	// A binary file's diff says only that it differs: its blob IDs name
	// the version.
	binary := "diff --git a/logo.png b/logo.png\nindex 1111111..2222222 100644\nBinary files a/logo.png and b/logo.png differ\n"
	if key(binary) == key(strings.Replace(binary, "..2222222", "..3333333", 1)) {
		t.Error("another version of a binary file kept the key")
	}
	if key(before+binary) == key(rebased+strings.Replace(binary, "..2222222", "..3333333", 1)) {
		t.Error("another version of a binary file beside a text file kept the key")
	}
	if key(before+binary) != key(rebased+binary) {
		t.Error("a clean rebase beside a binary file changed the key")
	}
}

// A person who asks for a review gets the whole pull request reviewed
// again, still with the earlier review and its threads.
func TestRequestedReviewCoversTheWholePullRequest(t *testing.T) {
	h := newTriggerHarness(t)
	earlierGitHub(h)
	ev := reviewRequest(1)
	ev.Reviews = earlierReviews("41")
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	task := h.runner.tasks[0]
	for _, want := range []string{"review the whole pull request again", "T1, main.go:2"} {
		if !strings.Contains(task, want) {
			t.Fatalf("task lacks %q:\n%s", want, task)
		}
	}
	if strings.Contains(task, "Start with the changes since") {
		t.Fatalf("a requested review limited to the changes since:\n%s", task)
	}
}
