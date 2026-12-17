package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A review builds on the agent's earlier reviews of the pull request. The
// control service names, with each lease, the review runs of the event's
// rule, pull request and agent that GitHub took or may have
// (inboxEvent.Reviews): the commit each read, its diff's key, GitHub's ID
// for it and the threads it started that are still open as far as the
// control service knows. The node reads the text from GitHub, with the
// event's token: the latest review's summary, those threads with the
// replies to them, the conversation since, and the changes since the
// commit the latest review read. The agent reviews what changed, says
// which earlier findings still stand, and names the threads the changes
// fixed. The control service, not the node, decides which threads are the
// agent's and resolves them: the node reports, when it finishes a posted
// review's run, the threads the review started and those it fixed
// (inboxOutcome). Nothing of it is needed: a read that fails, other than
// for GitHub's limits, leaves the review without it.

// Limits on what a review gets of the earlier ones.
var (
	// maxEarlierBody bounds the latest review's summary.
	maxEarlierBody = 16 << 10
	// maxEarlierThreads bounds the open threads a review gets, and
	// maxThreadComments the comments of each.
	maxEarlierThreads = 50
	maxThreadComments = 20
	// maxEarlierComment bounds each comment of a thread or the
	// conversation.
	maxEarlierComment = 4 << 10
	// maxConversation bounds the conversation's comments since the
	// latest review.
	maxConversation = 20
	// maxConversationPages bounds the pages of the conversation since
	// read, 100 comments each.
	maxConversationPages = 10
	// maxConversationSearch bounds the pages read to find a mention in
	// the conversation and the comments before it: halving finds it in
	// any conversation of up to 2^18 pages of 100 comments.
	maxConversationSearch = 20
	// maxSinceDiffBytes bounds the diff of the changes since the latest
	// review.
	maxSinceDiffBytes = 100 << 10
	// maxReviewPages and maxThreadPages bound the pages of reviews and
	// review threads read.
	maxReviewPages = 10
	maxThreadPages = 5
)

// earlierReview is an earlier review run of the event's rule and pull
// request, as the control service names it: the commit it read, its
// diff's key (diffKey) and GitHub's ID for it, "" when the node that
// posted it never learnt it.
type earlierReview struct {
	Commit string `json:"commit"`
	Diff   string `json:"diff,omitempty"`
	ID     string `json:"id,omitempty"`
	// Threads are the review threads this review started that are still
	// open, as the control service keeps them.
	Threads []string `json:"threads,omitempty"`
}

// continuity is what a review builds on: the agent's latest review of the
// pull request that GitHub has, the open threads of its reviews, the
// conversation since, and the changes since the latest review's commit.
type continuity struct {
	// ID, Commit and Body are the latest review's: GitHub's ID, the
	// commit it is on, and its summary without the node's mark.
	ID     int64
	Commit string
	Body   string
	// Threads are the open threads of the agent's reviews.
	Threads []reviewThread
	// Conversation is what people wrote in the pull request's
	// conversation since the latest review.
	Conversation []earlierComment
	// SinceDiff is the diff of the changes since Commit, cut when
	// SinceCut; empty with Rewritten, when the head is Commit, or when
	// GitHub didn't give it (too large to compare, or unreadable).
	SinceDiff string
	SinceCut  bool
	// Rewritten says the head's history no longer holds Commit: the
	// branch was rebased or force-pushed.
	Rewritten bool
}

// reviewThread is an open thread of one of the agent's reviews.
type reviewThread struct {
	// Handle names the thread to the agent: T1, T2 and so on.
	Handle string
	// id is GitHub's node ID for it, which resolving it takes.
	id       string
	Path     string
	Line     int
	Outdated bool
	// Comments are the finding that started the thread and the latest
	// replies; Omitted counts the replies between, left out.
	Comments []earlierComment
	Omitted  int
}

// threadComments are comments of a review thread, as GitHub's GraphQL API
// gives them.
type threadComments struct {
	TotalCount int `json:"totalCount"`
	Nodes      []struct {
		Body   string `json:"body"`
		Author *struct {
			Login string `json:"login"`
		} `json:"author"`
	} `json:"nodes"`
}

// earlierComment is a comment of a thread or of the conversation.
type earlierComment struct {
	Author string
	Body   string
	// Bot says an app wrote it, such as the App's own earlier answers.
	Bot bool
}

// earlier reads what ev's review builds on (continuity), nil when it
// builds on none. An error is returned only while GitHub limits the App's
// calls, which defers the event; any other failure is logged, and the
// review goes without what it could not read.
func (t *triggerInbox) earlier(ctx context.Context, ev inboxEvent, tok *githubToken, data githubEvent, pr pullRequest) (*continuity, error) {
	if data.answers() || len(ev.Reviews) == 0 {
		return nil, nil
	}
	var c *continuity
	err := t.githubCall(ctx, ev, tok, func(tok githubToken) (err error) {
		c, err = t.github.latestReview(ctx, tok, data.Number, ev.Reviews)
		return err
	})
	if err != nil || c == nil {
		if err != nil {
			log.Printf("triggers: %s: the earlier reviews are not read: %v", ev.Subject, err)
		}
		return nil, limitedOnly(err)
	}
	var ids []string
	for _, r := range ev.Reviews {
		for _, id := range r.Threads {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	err = t.githubCall(ctx, ev, tok, func(tok githubToken) (err error) {
		c.Threads, err = t.github.openThreads(ctx, tok, data.Number, ids)
		return err
	})
	if err != nil {
		log.Printf("triggers: %s: the earlier reviews' threads are not read: %v", ev.Subject, err)
		if limitedOnly(err) != nil {
			return nil, err
		}
	}
	err = t.githubCall(ctx, ev, tok, func(tok githubToken) (err error) {
		c.Conversation, err = t.github.conversationSince(ctx, tok, data.Number, c.ID)
		return err
	})
	if err != nil {
		log.Printf("triggers: %s: the conversation since the earlier review is not read: %v", ev.Subject, err)
		if limitedOnly(err) != nil {
			return nil, err
		}
	}
	if c.Commit != pr.HeadSHA {
		err = t.githubCall(ctx, ev, tok, func(tok githubToken) (err error) {
			c.SinceDiff, c.SinceCut, c.Rewritten, err = t.github.since(ctx, tok, c.Commit, pr.HeadSHA)
			return err
		})
		if err != nil {
			log.Printf("triggers: %s: the changes since the earlier review are not read: %v", ev.Subject, err)
			if limitedOnly(err) != nil {
				return nil, err
			}
			// Without them, the whole diff is reviewed again.
			c.SinceDiff, c.SinceCut, c.Rewritten = "", false, false
		}
	}
	return c, nil
}

// limitedOnly is err when it says GitHub limits the App's calls, else nil.
func limitedOnly(err error) error {
	if rateLimited(err) > 0 {
		return err
	}
	return nil
}

// latestReview finds, among GitHub's reviews of pull request number, the
// latest of the earlier reviews runs names that GitHub has: by GitHub's
// ID, or, for a review whose ID the node never learnt, by a bot's review
// on its commit with its diff's mark. It returns nil when GitHub has none
// of them.
func (g githubAPI) latestReview(ctx context.Context, tok githubToken, number int, runs []earlierReview) (*continuity, error) {
	type review struct {
		ID       int64  `json:"id"`
		Body     string `json:"body"`
		CommitID string `json:"commit_id"`
		User     struct {
			Type string `json:"type"`
		} `json:"user"`
	}
	var all []review
	const perPage = 100
	for page := 1; page <= maxReviewPages; page++ {
		b, err := g.do(ctx, tok, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d/reviews?per_page=%d&page=%d", repoPath(tok.Repository), number, perPage, page), "application/vnd.github+json", nil, 16<<20)
		if err != nil {
			return nil, err
		}
		var items []review
		if err := json.Unmarshal(b, &items); err != nil {
			return nil, fmt.Errorf("unreadable list: %w", err)
		}
		all = append(all, items...)
		if len(items) < perPage {
			break
		}
	}
	find := func(r earlierReview) *review {
		id, _ := strconv.ParseInt(r.ID, 10, 64)
		// GitHub lists reviews oldest first; a review whose ID the node
		// never learnt is the newest with its commit and mark, as a
		// review asked for again on one commit carries the same mark.
		for i := len(all) - 1; i >= 0; i-- {
			it := all[i]
			if it.User.Type != "Bot" || it.CommitID != r.Commit {
				continue
			}
			if id > 0 && it.ID == id || id <= 0 && r.Diff != "" && strings.Contains(it.Body, diffMarkPrefix+r.Diff+" -->") {
				return &all[i]
			}
		}
		return nil
	}
	for _, r := range runs {
		if found := find(r); found != nil {
			return &continuity{ID: found.ID, Commit: found.CommitID, Body: cut(unmarkedReview(found.Body), maxEarlierBody)}, nil
		}
	}
	return nil, nil
}

// unmarkedReview is a review's body without the node's mark that ends it.
func unmarkedReview(body string) string {
	if i := strings.LastIndex(body, diffMarkPrefix); i >= 0 {
		body = body[:i]
	}
	return strings.TrimSpace(body)
}

// openThreads reads, of the review threads ids the control service
// names, those of pull request number that are still open, at most
// maxEarlierThreads, each with its comments: GitHub's REST API says
// neither which comments make a thread nor whether it is resolved, its
// GraphQL API does. A thread of another pull request is left out.
func (g githubAPI) openThreads(ctx context.Context, tok githubToken, number int, ids []string) ([]reviewThread, error) {
	query := `query($ids: [ID!]!) {
  nodes(ids: $ids) {
    ... on PullRequestReviewThread {
      id isResolved isOutdated path line originalLine
      pullRequest { number repository { nameWithOwner } }
      first: comments(first: 1) { nodes { body author { login } } }
      latest: comments(last: ` + strconv.Itoa(maxThreadComments-1) + `) { totalCount nodes { body author { login } } }
    }
  }
}`
	var out []reviewThread
	for chunk := range slices.Chunk(ids, 100) {
		if len(out) == maxEarlierThreads {
			break
		}
		var page struct {
			Nodes []*struct {
				ID           string `json:"id"`
				IsResolved   bool   `json:"isResolved"`
				IsOutdated   bool   `json:"isOutdated"`
				Path         string `json:"path"`
				Line         *int   `json:"line"`
				OriginalLine *int   `json:"originalLine"`
				PullRequest  *struct {
					Number     int `json:"number"`
					Repository struct {
						NameWithOwner string `json:"nameWithOwner"`
					} `json:"repository"`
				} `json:"pullRequest"`
				// The finding, and the latest replies: the one a thread
				// is resolved by is the latest.
				First  threadComments `json:"first"`
				Latest threadComments `json:"latest"`
			} `json:"nodes"`
		}
		// A thread GitHub no longer has comes back null, with an error for
		// it: the others still count.
		if err := g.graphqlPartial(ctx, tok, query, map[string]any{"ids": chunk}, &page); err != nil {
			return nil, err
		}
		for _, th := range page.Nodes {
			if th == nil || th.ID == "" || th.IsResolved || th.PullRequest == nil || th.PullRequest.Number != number ||
				!strings.EqualFold(th.PullRequest.Repository.NameWithOwner, tok.Repository) || len(th.First.Nodes) == 0 {
				continue
			}
			if len(out) == maxEarlierThreads {
				break
			}
			rt := reviewThread{Handle: "T" + strconv.Itoa(len(out)+1), id: th.ID, Path: th.Path, Outdated: th.IsOutdated}
			switch {
			case th.Line != nil:
				rt.Line = *th.Line
			case th.OriginalLine != nil:
				rt.Line = *th.OriginalLine
			}
			comments := th.Latest.Nodes
			if th.Latest.TotalCount > len(th.Latest.Nodes) {
				// The finding is not among the latest: it goes first, and
				// the replies between are left out.
				comments = append(th.First.Nodes[:1:1], comments...)
				rt.Omitted = th.Latest.TotalCount - len(comments)
			}
			for _, c := range comments {
				author := ""
				if c.Author != nil {
					author = c.Author.Login
				}
				rt.Comments = append(rt.Comments, earlierComment{Author: author, Body: cut(unmarkAnswer(c.Body), maxEarlierComment)})
			}
			out = append(out, rt)
		}
	}
	return out, nil
}

// startedThreads reads the IDs of the threads that review reviewID, just
// posted on ev's pull request with comments inline comments, started, for
// the control service to keep. A failed read is only logged: the review
// stands, without threads a later review could resolve.
func (t *triggerInbox) startedThreads(ctx context.Context, ev inboxEvent, tok *githubToken, data githubEvent, reviewID int64, comments int) []string {
	if comments == 0 {
		return nil
	}
	var ids []string
	err := t.githubCall(ctx, ev, tok, func(tok githubToken) (err error) {
		ids, err = t.github.reviewThreads(ctx, tok, data.Number, reviewID)
		return err
	})
	if err != nil {
		log.Printf("triggers: %s: the review's threads are not read: %v", ev.Subject, err)
	}
	return ids
}

// reviewThreads reads the IDs of the threads of pull request number that
// review reviewID started, at most maxReviewComments.
func (g githubAPI) reviewThreads(ctx context.Context, tok githubToken, number int, reviewID int64) ([]string, error) {
	owner, name, _ := strings.Cut(tok.Repository, "/")
	const query = `query($owner: String!, $name: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      reviewThreads(first: 100, after: $after) {
        pageInfo { hasNextPage endCursor }
        nodes { id comments(first: 1) { nodes { pullRequestReview { fullDatabaseId } } } }
      }
    }
  }
}`
	var out []string
	var after *string
	for range maxThreadPages {
		var page struct {
			Repository *struct {
				PullRequest *struct {
					ReviewThreads struct {
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
						Nodes []struct {
							ID       string `json:"id"`
							Comments struct {
								Nodes []struct {
									Review *struct {
										// A BigInt, as a string: review IDs
										// outgrew databaseId's 32 bits.
										FullDatabaseID string `json:"fullDatabaseId"`
									} `json:"pullRequestReview"`
								} `json:"nodes"`
							} `json:"comments"`
						} `json:"nodes"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := g.graphql(ctx, tok, query, map[string]any{"owner": owner, "name": name, "number": number, "after": after}, &page); err != nil {
			return out, err
		}
		if page.Repository == nil || page.Repository.PullRequest == nil {
			return out, errors.New("unreadable review threads")
		}
		threads := page.Repository.PullRequest.ReviewThreads
		for _, th := range threads.Nodes {
			cs := th.Comments.Nodes
			if len(cs) > 0 && cs[0].Review != nil && cs[0].Review.FullDatabaseID == strconv.FormatInt(reviewID, 10) && len(out) < maxReviewComments {
				out = append(out, th.ID)
			}
		}
		if !threads.PageInfo.HasNextPage {
			break
		}
		after = &threads.PageInfo.EndCursor
	}
	return out, nil
}

// conversation reads, for a comment event, the conversation before the
// comment (conversationBefore). An error is returned only while GitHub
// limits the App's calls, which defers the event; any other failure is
// logged, and the task goes without it.
func (t *triggerInbox) conversation(ctx context.Context, ev inboxEvent, tok *githubToken, data githubEvent) ([]earlierComment, error) {
	if !data.answers() {
		return nil, nil
	}
	var out []earlierComment
	err := t.githubCall(ctx, ev, tok, func(tok githubToken) (err error) {
		out, err = t.github.conversationBefore(ctx, tok, data.Number, data.CommentID)
		return err
	})
	if err != nil {
		log.Printf("triggers: %s: the conversation before the comment is not read: %v", ev.Subject, err)
		return nil, limitedOnly(err)
	}
	return out, nil
}

// errConversationPages is returned when finding a mention would read more
// than maxConversationSearch pages.
var errConversationPages = errors.New("the conversation has too many pages to read")

// conversationBefore reads the latest maxConversation comments of pull
// request number's conversation before comment id, oldest first, the
// App's own and other apps' among them. GitHub lists the comments oldest
// first, by rising ID, with no way to start at a comment, so it finds the
// page holding the mention by halving the pages the conversation's count
// gives, then reads back from it until it has the comments before the
// mention: however long the conversation and wherever the mention is in
// it, it reads about log2 of its pages, at most maxConversationSearch.
func (g githubAPI) conversationBefore(ctx context.Context, tok githubToken, number int, id int64) ([]earlierComment, error) {
	b, err := g.do(ctx, tok, http.MethodGet, fmt.Sprintf("/repos/%s/issues/%d", repoPath(tok.Repository), number), "application/vnd.github+json", nil, 1<<20)
	if err != nil {
		return nil, err
	}
	var issue struct {
		Comments *int `json:"comments"`
	}
	if err := json.Unmarshal(b, &issue); err != nil || issue.Comments == nil || *issue.Comments < 0 {
		return nil, errors.New("unreadable pull request")
	}
	const perPage = 100
	type comment struct {
		ID   int64  `json:"id"`
		Body string `json:"body"`
		User *struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"user"`
	}
	pages := map[int][]comment{}
	read := func(page int) ([]comment, error) {
		if items, ok := pages[page]; ok {
			return items, nil
		}
		if len(pages) >= maxConversationSearch {
			return nil, errConversationPages
		}
		q := url.Values{"per_page": {strconv.Itoa(perPage)}, "page": {strconv.Itoa(page)}}
		b, err := g.do(ctx, tok, http.MethodGet, fmt.Sprintf("/repos/%s/issues/%d/comments?%s", repoPath(tok.Repository), number, q.Encode()), "application/vnd.github+json", nil, 16<<20)
		if err != nil {
			return nil, err
		}
		var items []comment
		if err := json.Unmarshal(b, &items); err != nil {
			return nil, fmt.Errorf("unreadable comments: %w", err)
		}
		pages[page] = items
		return items, nil
	}
	// A comment written since the count was read starts a page past it.
	// The mention is on the first page whose last comment is not before
	// it, or past the last page when none is.
	at := *issue.Comments/perPage + 1
	for lo, hi := 1, at; lo <= hi; {
		mid := (lo + hi) / 2
		items, err := read(mid)
		if err != nil {
			return nil, err
		}
		if len(items) == 0 || items[len(items)-1].ID >= id {
			at, hi = mid, mid-1
		} else {
			lo = mid + 1
		}
	}
	var out []earlierComment
	for page := at; page >= 1 && len(out) < maxConversation; page-- {
		items, err := read(page)
		if errors.Is(err, errConversationPages) {
			break
		}
		if err != nil {
			return nil, err
		}
		var before []earlierComment
		for _, it := range items {
			if it.ID >= id {
				break
			}
			c := earlierComment{Author: "ghost", Body: cut(unmarkAnswer(it.Body), maxEarlierComment)}
			if it.User != nil {
				c.Author, c.Bot = it.User.Login, it.User.Type == "Bot"
			}
			before = append(before, c)
		}
		out = append(before, out...)
	}
	return out[max(0, len(out)-maxConversation):], nil
}

// conversationSince reads what people, not bots, wrote in pull request
// number's conversation after review id, the latest maxConversation.
func (g githubAPI) conversationSince(ctx context.Context, tok githubToken, number int, id int64) ([]earlierComment, error) {
	b, err := g.do(ctx, tok, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d/reviews/%d", repoPath(tok.Repository), number, id), "application/vnd.github+json", nil, 1<<20)
	if err != nil {
		return nil, err
	}
	var r struct {
		SubmittedAt time.Time `json:"submitted_at"`
	}
	if err := json.Unmarshal(b, &r); err != nil || r.SubmittedAt.IsZero() {
		return nil, errors.New("unreadable review")
	}
	// GitHub lists the comments oldest first, so all the pages since are
	// read to keep the latest; a conversation past maxConversationPages
	// pages keeps the latest of those.
	const perPage = 100
	var out []earlierComment
	for page := 1; page <= maxConversationPages; page++ {
		q := url.Values{"since": {r.SubmittedAt.UTC().Format(time.RFC3339)}, "per_page": {strconv.Itoa(perPage)}, "page": {strconv.Itoa(page)}}
		b, err = g.do(ctx, tok, http.MethodGet, fmt.Sprintf("/repos/%s/issues/%d/comments?%s", repoPath(tok.Repository), number, q.Encode()), "application/vnd.github+json", nil, 16<<20)
		if err != nil {
			return nil, err
		}
		var items []struct {
			Body      string    `json:"body"`
			CreatedAt time.Time `json:"created_at"`
			User      *struct {
				Login string `json:"login"`
				Type  string `json:"type"`
			} `json:"user"`
		}
		if err := json.Unmarshal(b, &items); err != nil {
			return nil, fmt.Errorf("unreadable comments: %w", err)
		}
		for _, it := range items {
			// since takes comments updated since: one written before the
			// review is not of the conversation since.
			if it.User == nil || it.User.Type == "Bot" || !it.CreatedAt.After(r.SubmittedAt) {
				continue
			}
			out = append(out, earlierComment{Author: it.User.Login, Body: cut(it.Body, maxEarlierComment)})
			if len(out) > maxConversation {
				out = out[len(out)-maxConversation:]
			}
		}
		if len(items) < perPage {
			break
		}
	}
	return out, nil
}

// since reads the changes from commit to head: their diff, cut at
// maxSinceDiffBytes, when head's history holds commit, else rewritten.
func (g githubAPI) since(ctx context.Context, tok githubToken, commit, head string) (diff string, cutDiff, rewritten bool, err error) {
	base, err := g.mergeBase(ctx, tok, commit, head)
	var status *githubStatusError
	if errors.As(err, &status) && (status.Status == http.StatusNotFound || status.Status == http.StatusUnprocessableEntity) {
		// The commit is gone, as after a force push GitHub collected.
		return "", false, true, nil
	}
	if err != nil {
		return "", false, false, err
	}
	if base != commit {
		return "", false, true, nil
	}
	diff, cutDiff, err = g.diffWithin(ctx, tok, commit, head, maxSinceDiffBytes)
	return diff, cutDiff, false, err
}

// graphql runs query with vars on GitHub's GraphQL API and decodes its
// data into out. An answer with errors fails.
func (g githubAPI) graphql(ctx context.Context, tok githubToken, query string, vars map[string]any, out any) error {
	return g.graphqlWith(ctx, tok, query, vars, out, false)
}

// graphqlPartial is graphql that takes an answer with errors when it has
// data, as GitHub gives for nodes of which some are gone; a rate limit
// still fails it.
func (g githubAPI) graphqlPartial(ctx context.Context, tok githubToken, query string, vars map[string]any, out any) error {
	return g.graphqlWith(ctx, tok, query, vars, out, true)
}

func (g githubAPI) graphqlWith(ctx context.Context, tok githubToken, query string, vars map[string]any, out any, partial bool) error {
	base := g.base
	if base == "" {
		base = defaultGitHubAPI
	}
	base = strings.TrimSuffix(base, "/")
	// GitHub Enterprise Server serves REST under /api/v3 and GraphQL at
	// /api/graphql.
	if b, ok := strings.CutSuffix(base, "/api/v3"); ok {
		base = b + "/api"
	}
	b, err := githubAPI{base: base, http: g.http}.do(ctx, tok, http.MethodPost, "/graphql", "application/vnd.github+json", map[string]any{"query": query, "variables": vars}, 16<<20)
	if err != nil {
		return err
	}
	var answer struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(b, &answer); err != nil {
		return fmt.Errorf("unreadable GraphQL answer: %w", err)
	}
	for _, e := range answer.Errors {
		if e.Type == "RATE_LIMITED" {
			return &githubStatusError{Status: http.StatusForbidden, RetryAfter: githubRateLimitWait, Message: cut(e.Message, 1<<10)}
		}
	}
	if len(answer.Errors) > 0 && !(partial && len(answer.Data) > 0 && string(answer.Data) != "null") {
		return fmt.Errorf("GraphQL: %s", cut(answer.Errors[0].Message, 1<<10))
	}
	return json.Unmarshal(answer.Data, out)
}

// describe tells the agent what its review builds on; the earlier review's
// text goes between the markers, with the rest of what GitHub says
// (describeData).
func (c *continuity) describe(b *strings.Builder, pr pullRequest, data githubEvent, posts bool) {
	fmt.Fprintf(b, "You reviewed this pull request before: your latest review is on commit %s. Build on it rather than starting over.", c.Commit)
	switch {
	case data.Command == "review":
		b.WriteString(" A person asked for this review: review the whole pull request again, not only what changed since.")
	case c.Commit == pr.HeadSHA:
		b.WriteString(" No commit was pushed since: look at it again, as you were asked, without repeating what your earlier review said unless it still matters.")
	case c.Rewritten:
		b.WriteString(" The branch was rewritten since (rebased or force-pushed), so that commit is no longer in its history: review the whole diff again, keeping your earlier review in mind.")
	case c.SinceDiff == "":
		b.WriteString(" The changes since that commit can't be shown here (GitHub didn't give them, as for a diff too large to compare): review the whole diff again, keeping your earlier review in mind.")
	case c.SinceCut:
		b.WriteString(" The changes since that commit are too long to show whole (\"Changes since your last review\" below is cut, and a merge of the base branch may fill it): review the whole diff again, keeping your earlier review in mind.")
	default:
		// The changes since lead, but the scope stays the whole diff: it
		// can hold code no review saw, as after the base branch changed.
		b.WriteString(" Your review covers the whole diff. Start with the changes since that commit (\"Changes since your last review\" below): they are what's new. The whole diff can also hold code your earlier review didn't see, as after the pull request's base branch changed, so review that too. An inline comment goes on a line of the whole diff.")
	}
	b.WriteString(" Don't repeat a finding of your earlier review that still stands: say in a line which ones still stand. Read the replies in your open threads and the conversation since, and answer what they ask in your review.")
	if posts && len(c.Threads) > 0 {
		fmt.Fprintf(b, " For each of your open threads (T1, T2 and so on) whose issue the changes fixed, put its name in post_review's resolve: it is resolved once your review is posted. Leave a thread open when its issue still stands or a reply in it waits for an answer.")
	}
	b.WriteString("\n\n")
}

// describeData writes the earlier review, its open threads, the
// conversation since and the changes since its commit, as data.
func (c *continuity) describeData(b *strings.Builder) {
	fmt.Fprintf(b, "\nYour latest review, on commit %s:\n%s\n", c.Commit, unmarked(c.Body))
	if len(c.Threads) > 0 {
		b.WriteString("\nYour open threads:\n")
		for _, th := range c.Threads {
			state := ""
			if th.Outdated {
				state = " (outdated: the lines changed since)"
			}
			fmt.Fprintf(b, "\n%s, %s:%d%s\n", th.Handle, unmarked(th.Path), th.Line, state)
			for i, cm := range th.Comments {
				fmt.Fprintf(b, "@%s: %s\n", cm.Author, unmarked(cm.Body))
				if i == 0 && th.Omitted > 0 {
					fmt.Fprintf(b, "[%d earlier replies left out; the latest follow.]\n", th.Omitted)
				}
			}
		}
	}
	if len(c.Conversation) > 0 {
		b.WriteString("\nThe conversation since your latest review:\n")
		for _, cm := range c.Conversation {
			fmt.Fprintf(b, "\n@%s: %s\n", cm.Author, unmarked(cm.Body))
		}
	}
	if c.SinceDiff != "" {
		fmt.Fprintf(b, "\nChanges since your last review (%s and later commits; a merge of the base branch shows here too):\n%s", c.Commit, unmarked(c.SinceDiff))
		if c.SinceCut {
			fmt.Fprintf(b, "\n[The changes since your last review are longer than %d KB and were cut here.]\n", maxSinceDiffBytes>>10)
		}
	}
}
