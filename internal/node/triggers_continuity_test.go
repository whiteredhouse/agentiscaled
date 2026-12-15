package node

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// thread is a review thread as GitHub's GraphQL API gives it, started by
// an inline comment of review, with replies.
func thread(id string, review int, resolved, outdated bool, path string, line int, comments ...[2]string) map[string]any {
	var nodes []map[string]any
	for i, c := range comments {
		n := map[string]any{"body": c[1], "author": map[string]string{"login": c[0]}}
		if i == 0 {
			n["pullRequestReview"] = map[string]any{"databaseId": review}
		}
		nodes = append(nodes, n)
	}
	return map[string]any{"id": id, "isResolved": resolved, "isOutdated": outdated, "path": path, "line": line, "originalLine": line,
		"comments": map[string]any{"nodes": nodes}}
}

// earlierGitHub gives h's pull request an earlier review by the agent, on
// commit old111, with an open thread and its reply, a resolved thread,
// another agent's review and thread, and a comment in the conversation
// since; the pull request's head abc123 builds on old111.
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
	}
	h.gh.diffs = map[string]string{"old111...abc123": "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -2,1 +2,1 @@\n-greet()\n+if err := greet(); err != nil { return }\n"}
}

// A review builds on the agent's earlier review the control service
// names: the task gets that review, its open threads with their replies,
// the conversation since, and the changes since its commit, but not
// another agent's review, a resolved thread, a bot's comment or one from
// before.
func TestReviewBuildsOnTheEarlierReview(t *testing.T) {
	h := newTriggerHarness(t)
	earlierGitHub(h)
	ev := pushEvent(1)
	ev.Reviews = []earlierReview{{Commit: "old111", Diff: "0123456789abcdef", ID: "41"}}
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	if len(h.runner.tasks) != 1 || len(h.gh.reviews) != 3 {
		t.Fatalf("tasks %d reviews %d", len(h.runner.tasks), len(h.gh.reviews))
	}
	task := h.runner.tasks[0]
	for _, want := range []string{
		"your latest review is on commit old111", "Focus on the changes since that commit",
		"Your latest review, on commit old111:\nEarlier finding: greet() ignores its error.\n",
		"T1, main.go:2 (outdated", "@agentiscale-net: greet() drops the error.", "@octocat: Fixed in the next commit?",
		"The conversation since your latest review:\n\n@octocat: Pushed a fix for the error.",
		"Changes since your last review (old111", "+if err := greet(); err != nil { return }",
	} {
		if !strings.Contains(task, want) {
			t.Fatalf("task lacks %q:\n%s", want, task)
		}
	}
	for _, unwanted := range []string{"Another agent", "Already resolved", "Written before", "A bot's status", "T2", "agentiscale diff 0123"} {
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
	ev.Reviews = []earlierReview{{Commit: "old111", Diff: "0123456789abcdef"}}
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
// fixed: the node checks they are its open threads, and resolves them
// once it posts the review, not before.
func TestAgentResolvesFixedThreads(t *testing.T) {
	var refused, other string
	var resolvedMeanwhile int
	var h *triggerHarness
	h = newWritesHarness(t, func(s *mcp.ClientSession) {
		refused, _ = callTool(t, s, "post_review", map[string]any{"body": "Fixed.", "resolve": []string{"T2"}})
		callTool(t, s, "post_review", map[string]any{"body": "The error is handled now; nothing else stands.", "resolve": []string{"T1", "T1"}})
		h.gh.mu.Lock()
		resolvedMeanwhile = len(h.gh.resolved)
		h.gh.mu.Unlock()
	})
	earlierGitHub(h)
	ev := pushEvent(1)
	ev.Reviews = []earlierReview{{Commit: "old111", Diff: "0123456789abcdef", ID: "41"}}
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	if !strings.Contains(refused, `"T2" is not one of your open threads`) {
		t.Fatalf("an unknown thread: %q", refused)
	}
	if resolvedMeanwhile != 0 || !slices.Equal(h.gh.resolved, []string{"PRRT_open"}) || len(h.gh.reviews) != 3 {
		t.Fatalf("resolved %v (meanwhile %d), reviews %d", h.gh.resolved, resolvedMeanwhile, len(h.gh.reviews))
	}
	if !strings.Contains(h.runner.tasks[0], "post_review's resolve") {
		t.Fatalf("the task doesn't say how to resolve:\n%s", h.runner.tasks[0])
	}

	// Without threads to resolve, resolve is refused.
	h2 := newWritesHarness(t, func(s *mcp.ClientSession) {
		other, _ = callTool(t, s, "post_review", map[string]any{"body": "Fine.", "resolve": []string{"T1"}})
	})
	h2.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if !strings.Contains(other, "no open threads") || len(h2.gh.resolved) != 0 {
		t.Fatalf("no threads: %q resolved %v", other, h2.gh.resolved)
	}
}

// A review GitHub refused resolves nothing.
func TestRefusedReviewResolvesNothing(t *testing.T) {
	h := newWritesHarness(t, func(s *mcp.ClientSession) {
		callTool(t, s, "post_review", map[string]any{"body": "Fixed.", "resolve": []string{"T1"}})
	})
	earlierGitHub(h)
	h.gh.postStatus = 403
	ev := pushEvent(1)
	ev.Reviews = []earlierReview{{Commit: "old111", Diff: "0123456789abcdef", ID: "41"}}
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	if len(h.gh.resolved) != 0 {
		t.Fatalf("resolved %v", h.gh.resolved)
	}
}
