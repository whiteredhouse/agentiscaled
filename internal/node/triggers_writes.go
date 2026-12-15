package node

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
)

// A trigger task's agent posts its event's answer itself, through the
// agentiscale-github server: a review with inline comments for a review
// event (post_review), a reply for a mention (reply). The agent says only
// what to post. The node posts it with the App's token, on the event's
// pull request, as a COMMENT on the head commit the task read, after the
// same checks as its own post of an agent's final answer
// (triggerInbox.publish), which is the one way anything is posted for an
// event. An event gets one answer: once the agent posted, nothing more is
// posted for it, and the node posts the agent's final answer only when the
// agent posted nothing.

// Limits on what an agent posts.
var (
	// maxReviewComments bounds a review's inline comments.
	maxReviewComments = 30
	// maxAnswerBytes bounds a review, its body and inline comments
	// together, or a reply.
	maxAnswerBytes = 64 << 10
	// maxAnswerBody bounds the body alone: GitHub's limit, with room for
	// the node's marks.
	maxAnswerBody = maxGitHubComment - 200
	// maxCommentLine bounds a line number.
	maxCommentLine = 10_000_000
)

// taskWrites is a trigger task's one answer to post. Writes run one at a
// time, each to its end under the event's context, not the tool call's:
// a runtime that drops the call, or stops, doesn't cut a post short. The
// first post that settles the event, by posting or by deciding it
// otherwise (triggerInbox.settle), ends the writes: only a post GitHub
// refused for its content leaves them open, for the agent to fix it. Once
// the task ends, close waits for a write in flight and refuses any after,
// so the node knows what the agent's posts decided before it decides on
// its own post.
type taskWrites struct {
	// review says the event gets a review (post_review), else a reply.
	review bool
	number int
	head   string
	ctx    context.Context
	// publish checks the pull request and posts w (triggerInbox.publish).
	publish func(ctx context.Context, w githubWrite) postOutcome

	mu sync.Mutex
	// last is the outcome of the post that settled the event, when
	// settled says one did.
	last    postOutcome
	settled bool
	closed  bool
}

// newTaskWrites gives ev's task its answer to post, on pr as the task read
// it.
func (t *triggerInbox) newTaskWrites(ctx context.Context, ev inboxEvent, tok githubToken, data githubEvent, pr pullRequest) *taskWrites {
	w := &taskWrites{review: !data.answers(), number: data.Number, head: pr.HeadSHA, ctx: ctx}
	w.publish = func(ctx context.Context, write githubWrite) postOutcome {
		// Called under w.mu: tok is the writes' own.
		return t.publish(ctx, ev, &tok, data, pr, write)
	}
	return w
}

// close ends the task's writes, once a write in flight ended, and gives
// the outcome of the post that settled the event, if one did.
func (w *taskWrites) close() (postOutcome, bool) {
	if w == nil {
		return postOutcome{}, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	return w.last, w.settled
}

// closeWrites ends the task's writes (taskWrites.close).
func (r *taskReads) closeWrites() (postOutcome, bool) {
	if r == nil {
		return postOutcome{}, false
	}
	return r.writes.close()
}

func (w *taskWrites) what() string {
	if w.review {
		return "review"
	}
	return "reply"
}

// post posts write as the event's answer, and says what became of it, for
// the agent: an error says it was not posted, or may not have been, why,
// and whether to post again or end the task.
func (w *taskWrites) post(write githubWrite) (string, error) {
	if err := w.check(write); err != nil {
		return "", err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case w.closed:
		return "", errors.New("refused: the task has ended")
	case w.settled && w.last.posted:
		return "", fmt.Errorf("refused: you posted this event's %s already, and an event gets one; end the task", w.what())
	case w.settled:
		return "", fmt.Errorf("refused: your earlier post settled this event, and nothing more is posted for it; end the task")
	}
	o := w.publish(w.ctx, write)
	if !o.fixable() {
		w.last, w.settled = o, true
	}
	var status *githubStatusError
	errors.As(o.err, &status)
	switch {
	case o.posted:
		return fmt.Sprintf("Posted your %s on pull request #%d. You are done: end the task. Your final answer is not posted.", w.what(), w.number), nil
	case o.skip != "":
		return "", fmt.Errorf("not posted, and nothing will be for this event: %s; end the task", o.skip)
	case o.later != "":
		return "", fmt.Errorf("not posted: %s; the node runs the task again later, so end this one", o.later)
	case o.unknown():
		// Before any "not posted": the post may have landed.
		return "", fmt.Errorf("GitHub failed (%v), and may or may not have taken the %s; it counts as posted and is not posted again, so end the task", o.err, w.what())
	case errors.Is(o.err, errLeaseEnding) || w.ctx.Err() != nil:
		return "", errors.New("not posted: the node no longer holds the event; end the task")
	case o.fixable():
		return "", fmt.Errorf("not posted: GitHub refused the %s (%d: %s); fix it and post again: GitHub refuses, for one, an inline comment on a line outside the diff", w.what(), status.Status, status.Message)
	case status != nil && status.RetryAfter > 0:
		return "", errors.New("not posted: GitHub limits the App's calls now; end the task, and the node tries again later")
	case o.step != "post":
		return "", fmt.Errorf("not posted: the node could not check the pull request on GitHub (%v); end the task, and the node tries again later", o.err)
	case status == nil:
		// The post never reached GitHub, such as a refused connection or
		// no token to be had.
		return "", fmt.Errorf("not posted: the node could not reach GitHub (%v); end the task, and the node tries again later", o.err)
	}
	return "", fmt.Errorf("not posted: GitHub refused the %s (%v); end the task", w.what(), o.err)
}

// check refuses an answer past the limits, or one GitHub would refuse for
// its form, before anything is posted.
func (w *taskWrites) check(write githubWrite) error {
	refuse := func(format string, a ...any) error {
		return fmt.Errorf("refused, nothing posted: "+format, a...)
	}
	if strings.TrimSpace(write.Body) == "" {
		return refuse("the body is empty")
	}
	if len(write.Body) > maxAnswerBody {
		return refuse("the body has %d bytes, and may have %d", len(write.Body), maxAnswerBody)
	}
	if len(write.Comments) > maxReviewComments {
		return refuse("%d inline comments, and a review may have %d: keep the most important inline, and put the rest in the body", len(write.Comments), maxReviewComments)
	}
	total := len(write.Body)
	for i, c := range write.Comments {
		total += len(c.Path) + len(c.Body)
		n := i + 1
		switch {
		case !plainFilePath(c.Path):
			return refuse("inline comment %d: path must be a file's path in the repository, such as src/main.go", n)
		case c.Line < 1 || c.Line > maxCommentLine:
			return refuse("inline comment %d: line must be a line number of the file", n)
		case c.StartLine < 0 || (c.StartLine > 0 && c.StartLine >= c.Line):
			return refuse("inline comment %d: start_line, for a comment on several lines, must come before line", n)
		case c.StartSide != "" && c.StartLine == 0:
			return refuse("inline comment %d: start_side goes with start_line", n)
		case !reviewSide(c.Side) || !reviewSide(c.StartSide):
			return refuse("inline comment %d: side is RIGHT (the head's version, the default) or LEFT (the base's, for a removed line)", n)
		case strings.TrimSpace(c.Body) == "":
			return refuse("inline comment %d: the body is empty", n)
		}
	}
	if total > maxAnswerBytes {
		return refuse("the %s has %d bytes in all, and may have %d", w.what(), total, maxAnswerBytes)
	}
	return nil
}

func reviewSide(s string) bool { return s == "" || s == "LEFT" || s == "RIGHT" }

// plainFilePath says p is a plain relative path, as GitHub names a file
// of a pull request.
func plainFilePath(p string) bool {
	if p == "" || len(p) > 4096 || strings.ContainsAny(p, "\\\x00") || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return false
	}
	return path.Clean(p) == p && p != "." && p != ".." && !strings.HasPrefix(p, "../")
}

type postReviewIn struct {
	Body     string          `json:"body" jsonschema:"the review's summary, in Markdown: findings first, most important first"`
	Comments []reviewComment `json:"comments,omitempty" jsonschema:"inline comments, each on lines of the pull request's diff, at most 30"`
}

type replyIn struct {
	Body string `json:"body" jsonschema:"the reply, in Markdown"`
}

func githubPostReviewDescription(w *taskWrites) string {
	return fmt.Sprintf(`Post your review of pull request #%[1]d: a summary body and inline comments on lines of its diff. It posts once, as a comment on the head commit %[2]s that you read: never an approval or a request for changes. Put everything in this one call; once it is posted, end the task: your final answer is not posted.
An inline comment's path is a file the pull request changes, and line a line of the diff in that file: on the head's version (side RIGHT, the default), or for a removed line on the base's (side LEFT). For several lines, start_line is the first and line the last.
At most %[3]d inline comments and %[4]d KB in all. An error says nothing was posted, and whether to fix the review and post again or end the task.`, w.number, w.head, maxReviewComments, maxAnswerBytes>>10)
}

func githubReplyDescription(w *taskWrites) string {
	return fmt.Sprintf(`Post your answer to the comment that mentioned you, as a reply in pull request #%[1]d's conversation. It posts once: put everything in this one call; once it is posted, end the task: your final answer is not posted. At most %[2]d KB. An error says nothing was posted, and whether to fix the reply and post again or end the task.`, w.number, maxAnswerBytes>>10)
}
