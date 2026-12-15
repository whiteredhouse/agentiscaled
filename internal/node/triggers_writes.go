package node

import (
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// A trigger task's agent gives its event's answer through the
// agentiscale-github server: a review with inline comments for a review
// event (post_review), a reply for a mention (reply). The node checks the
// answer when the agent gives it, keeps it, and posts it once the task has
// ended (triggerInbox.publish), the one way anything is posted for an
// event: nothing is posted while the task runs, so no post races the task
// or another of the event's posts. An agent that gave no answer this way
// has its final answer posted instead.

// Limits on what an agent posts.
var (
	// maxReviewComments bounds a review's inline comments.
	maxReviewComments = 30
	// maxAnswerBytes bounds a review, its body and inline comments
	// together, or a reply.
	maxAnswerBytes = 64 << 10
	// maxAnswerBody bounds the body alone: GitHub's limit, with room for
	// the node's mark.
	maxAnswerBody = maxGitHubComment - 200
	// maxCommentLine bounds a line number.
	maxCommentLine = 10_000_000
)

// taskWrites is a trigger task's answer, as its agent gave it: the latest
// one it gave replaces any earlier. Once the task ends, close takes it and
// refuses any after.
type taskWrites struct {
	// review says the event gets a review (post_review), else a reply.
	review bool
	number int
	head   string
	// lines are the diff's lines an inline comment may be on.
	lines diffLines
	// threads are the open threads of the agent's earlier reviews a
	// review may resolve, by the name the task gives them (T1, T2...),
	// with GitHub's node ID for each.
	threads map[string]string

	mu     sync.Mutex
	write  *githubWrite
	closed bool
}

// newTaskWrites gives ev's task its answer, on pr as the task read it.
func newTaskWrites(data githubEvent, pr pullRequest) *taskWrites {
	w := &taskWrites{review: !data.answers(), number: data.Number, head: pr.HeadSHA, lines: parseDiffLines(pr.Diff, pr.DiffCut)}
	if pr.Earlier != nil && w.review {
		w.threads = map[string]string{}
		for _, th := range pr.Earlier.Threads {
			w.threads[th.Handle] = th.id
		}
	}
	return w
}

// close ends the task's writes and gives the answer the agent gave, if it
// gave one.
func (w *taskWrites) close() (githubWrite, bool) {
	if w == nil {
		return githubWrite{}, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.write == nil {
		return githubWrite{}, false
	}
	return *w.write, true
}

// closeWrites ends the task's writes (taskWrites.close).
func (r *taskReads) closeWrites() (githubWrite, bool) {
	if r == nil {
		return githubWrite{}, false
	}
	return r.writes.close()
}

func (w *taskWrites) what() string {
	if w.review {
		return "review"
	}
	return "reply"
}

// post keeps write as the event's answer, once it checks out, and says
// so, for the agent: an error says it was not kept, and why.
func (w *taskWrites) post(write githubWrite) (string, error) {
	if err := w.check(write); err != nil {
		return "", err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return "", fmt.Errorf("refused: the task has ended")
	}
	again := w.write != nil
	write.Comments = append([]reviewComment(nil), write.Comments...)
	write.resolve = nil
	for _, h := range write.Resolve {
		if id := w.threads[h]; !slices.Contains(write.resolve, id) {
			write.resolve = append(write.resolve, id)
		}
	}
	w.write = &write
	where := fmt.Sprintf("in pull request #%d's conversation", w.number)
	if w.review {
		where = fmt.Sprintf("on pull request #%d, as a comment on commit %s", w.number, w.head)
	}
	note := ""
	if again {
		note = " It replaces the one you gave before."
	}
	return fmt.Sprintf("Your %[1]s is ready: the node posts it %[2]s once your task ends.%[3]s If you call this again, the new %[1]s replaces it. Otherwise end the task: your final answer is not posted.", w.what(), where, note), nil
}

// check refuses an answer past the limits, or one GitHub would refuse for
// its form, such as an inline comment on a line outside the diff.
func (w *taskWrites) check(write githubWrite) error {
	refuse := func(format string, a ...any) error {
		return fmt.Errorf("refused, fix it and call again: "+format, a...)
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
		if why := w.lines.outside(c); why != "" {
			return refuse("inline comment %d: %s; put a comment on a line the diff doesn't show in the body", n, why)
		}
	}
	for _, h := range write.Resolve {
		if _, ok := w.threads[h]; !ok {
			if len(w.threads) == 0 {
				return refuse("resolve: you have no open threads of earlier reviews to resolve; leave it out")
			}
			return refuse("resolve: %q is not one of your open threads (T1, T2 and so on, as the task lists them)", h)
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

// diffLines are the lines a diff shows, by file: GitHub takes an inline
// comment only on one of them, on the base's version (LEFT: removed and
// unchanged lines) or the head's (RIGHT: added and unchanged lines).
type diffLines struct {
	files map[string]*fileLines
	// cut says the diff was cut, after its last file or within it: a file
	// it doesn't show in full, or at all, isn't checked.
	cut  bool
	last string
}

type fileLines struct {
	left, right map[int]bool
}

// parseDiffLines reads the lines a unified diff shows, as GitHub's
// compare serves it.
func parseDiffLines(diff string, cut bool) diffLines {
	d := diffLines{files: map[string]*fileLines{}, cut: cut}
	var f *fileLines
	var oldPath string
	oldLine, newLine := 0, 0
	inHunk := false
	for line := range strings.SplitSeq(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			f, inHunk, oldPath = nil, false, ""
		case !inHunk && strings.HasPrefix(line, "--- "):
			oldPath = strings.TrimPrefix(diffPath(strings.TrimPrefix(line, "--- ")), "a/")
		case !inHunk && strings.HasPrefix(line, "+++ "):
			p := diffPath(strings.TrimPrefix(line, "+++ "))
			if p == "/dev/null" {
				// A deleted file goes by its old name.
				p = oldPath
			} else {
				p = strings.TrimPrefix(p, "b/")
			}
			f = &fileLines{left: map[int]bool{}, right: map[int]bool{}}
			d.files[p], d.last = f, p
		case strings.HasPrefix(line, "@@ "):
			old, new, ok := hunkStarts(line)
			if f == nil || !ok {
				inHunk = false
				continue
			}
			oldLine, newLine, inHunk = old, new, true
		case !inHunk || f == nil:
		case strings.HasPrefix(line, "+"):
			f.right[newLine] = true
			newLine++
		case strings.HasPrefix(line, "-"):
			f.left[oldLine] = true
			oldLine++
		case strings.HasPrefix(line, " "):
			f.left[oldLine], f.right[newLine] = true, true
			oldLine++
			newLine++
		}
	}
	return d
}

// diffPath reads a file name as a patch header gives it: git quotes one
// with unusual characters, such as "a/caf\303\251.go", in C style, which
// Go's own quoting reads, and ends a plain one with a space in it with a
// tab, which a plain name never holds.
func diffPath(s string) string {
	if strings.HasPrefix(s, `"`) {
		if p, err := strconv.Unquote(s); err == nil {
			return p
		}
		return s
	}
	p, _, _ := strings.Cut(s, "\t")
	return p
}

// hunkStarts reads a hunk header's first lines, old and new: "@@ -3,7
// +3,8 @@".
func hunkStarts(header string) (old, new int, ok bool) {
	fields := strings.Fields(header)
	if len(fields) < 3 || !strings.HasPrefix(fields[1], "-") || !strings.HasPrefix(fields[2], "+") {
		return 0, 0, false
	}
	start := func(s string) (int, bool) {
		s, _, _ = strings.Cut(s[1:], ",")
		n, err := strconv.Atoi(s)
		return n, err == nil
	}
	o, ok1 := start(fields[1])
	n, ok2 := start(fields[2])
	return o, n, ok1 && ok2
}

// outside says why c is not on lines the diff shows, "" when it is or
// the diff, cut, doesn't say.
func (d diffLines) outside(c reviewComment) string {
	f := d.files[c.Path]
	if f == nil {
		if d.cut {
			return ""
		}
		return c.Path + " is not in the pull request's diff"
	}
	if d.cut && c.Path == d.last {
		return ""
	}
	on := func(side string, line int) bool {
		if side == "LEFT" {
			return f.left[line]
		}
		return f.right[line]
	}
	if !on(c.Side, c.Line) {
		return fmt.Sprintf("line %d of %s (side %s) is not a line of the diff", c.Line, c.Path, sideName(c.Side))
	}
	if c.StartLine > 0 {
		side := c.StartSide
		if side == "" {
			side = c.Side
		}
		if !on(side, c.StartLine) {
			return fmt.Sprintf("start_line %d of %s (side %s) is not a line of the diff", c.StartLine, c.Path, sideName(side))
		}
	}
	return ""
}

func sideName(s string) string {
	if s == "" {
		return "RIGHT"
	}
	return s
}

type postReviewIn struct {
	Body     string          `json:"body" jsonschema:"the review's summary, in Markdown: findings first, most important first"`
	Comments []reviewComment `json:"comments,omitempty" jsonschema:"inline comments, each on lines of the pull request's diff, at most 30"`
	Resolve  []string        `json:"resolve,omitempty" jsonschema:"your open threads of earlier reviews (T1, T2 and so on, as the task lists them) whose issue the changes fixed: the node resolves them once it posts the review"`
}

type replyIn struct {
	Body string `json:"body" jsonschema:"the reply, in Markdown"`
}

func githubPostReviewDescription(w *taskWrites) string {
	return fmt.Sprintf(`Give your review of pull request #%[1]d: a summary body and inline comments on lines of its diff. The node checks it now and posts it once your task ends, as a comment on the head commit %[2]s that you read: never an approval or a request for changes. Calling it again replaces the review you gave; your final answer is not posted once you gave one.
An inline comment's path is a file the pull request changes, and line a line the diff shows in that file: on the head's version (side RIGHT, the default: added or unchanged lines), or on the base's (side LEFT: removed or unchanged lines). For several lines, start_line is the first and line the last.
At most %[3]d inline comments and %[4]d KB in all. An error says what to fix.%[5]s`, w.number, w.head, maxReviewComments, maxAnswerBytes>>10, resolveNote(w))
}

// resolveNote tells the agent of post_review's resolve, when it has
// threads to resolve.
func resolveNote(w *taskWrites) string {
	if len(w.threads) == 0 {
		return ""
	}
	return "\nresolve names your open threads of earlier reviews (T1, T2 and so on, as the task lists them) whose issue the changes fixed; the node resolves them once it posts the review. Leave out a thread whose issue still stands."
}

func githubReplyDescription(w *taskWrites) string {
	return fmt.Sprintf(`Give your answer to the comment that mentioned you. The node posts it once your task ends, as a reply in pull request #%[1]d's conversation. Calling it again replaces the answer you gave; your final answer is not posted once you gave one. At most %[2]d KB. An error says what to fix.`, w.number, maxAnswerBytes>>10)
}
