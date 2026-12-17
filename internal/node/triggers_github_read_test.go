package node

import (
	"archive/tar"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// readingEvent is a review event of a control service that reads and
// posts for the node.
func readingEvent(id int64) inboxEvent {
	ev := postingEvent(id)
	ev.GitHubReads = true
	return ev
}

// relayHarness is newWritesHarness with the control service reading
// GitHub for the node, and the archive served, as GitHub serves it, by a
// redirect to a short-lived link on another host that takes no token;
// archiveAuth is what each download of it was sent with.
type relayHarness struct {
	*triggerHarness
	mu          sync.Mutex
	archiveAuth []string
}

func newRelayHarness(t *testing.T, act func(s *mcp.ClientSession)) *relayHarness {
	t.Helper()
	h := &relayHarness{triggerHarness: newWritesHarness(t, act)}
	h.inbox.githubURL = h.gh.srv.URL
	archive := testTarball(t, []tarEntry{{name: "acme-app-abc123/main.go", body: "package main\n", typ: tar.TypeReg}})
	codeload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.archiveAuth = append(h.archiveAuth, r.Header.Get("Authorization"))
		h.mu.Unlock()
		if r.URL.Query().Get("token") != "SHORT" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write(archive)
	}))
	t.Cleanup(codeload.Close)
	fake := h.gh.srv.Config.Handler
	h.gh.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/app/tarball/abc123" {
			http.Redirect(w, r, codeload.URL+"/acme/app/legacy.tar.gz/abc123?token=SHORT", http.StatusFound)
			return
		}
		fake.ServeHTTP(w, r)
	})
	return h
}

// For a control service that reads and posts for the node, the node holds
// no GitHub token at all: it asks for none, every read of its own and of
// the agent goes through the control service, signed with the event's
// lease, and the archive comes from GitHub's short-lived link, which the
// node follows with no access of its own.
func TestReviewReadsThroughControl(t *testing.T) {
	var got string
	h := newRelayHarness(t, func(s *mcp.ClientSession) {
		got, _ = callTool(t, s, "github_get", map[string]any{"path": "pulls/7"})
		giveReview(t)(s)
	})
	h.t.handleAll(context.Background(), []inboxEvent{readingEvent(1)})
	if h.inbox.tokens != 0 {
		t.Fatalf("the node asked for %d tokens", h.inbox.tokens)
	}
	if len(h.inbox.githubPosts) != 1 || len(h.gh.reviews) != 0 || len(h.inbox.ackedLeases()) != 1 {
		t.Fatalf("posts %d, posted by the node %d, acked %v", len(h.inbox.githubPosts), len(h.gh.reviews), h.inbox.ackedLeases())
	}
	for _, a := range h.gh.auth {
		if a != "Bearer relay-token" {
			t.Fatalf("GitHub was read with %q", a)
		}
	}
	if !strings.Contains(got, "Add greeting") {
		t.Fatalf("the agent read %q", got)
	}
	for _, want := range []string{"GET /repos/acme/app/pulls/7", "GET /repos/acme/app/tarball/abc123"} {
		if !slices.Contains(h.inbox.githubReads, want) {
			t.Fatalf("reads %v, without %s", h.inbox.githubReads, want)
		}
	}
	if !slices.Equal(h.archiveAuth, []string{""}) {
		t.Fatalf("archive downloads %q", h.archiveAuth)
	}
}

// The control service reading nothing for the event (no token GitHub
// gives, or the lease is gone) drops it, as no token did.
func TestReviewReadsThroughControlRefused(t *testing.T) {
	h := newRelayHarness(t, nil)
	h.inbox.readStatus = http.StatusConflict
	h.t.handleAll(context.Background(), []inboxEvent{readingEvent(1)})
	if len(h.inbox.ackedLeases()) != 1 || !slices.Equal(h.inbox.endedRuns(), []string{"failed:no_token"}) || len(h.runner.tasks) != 0 {
		t.Fatalf("acked %v ended %v tasks %d", h.inbox.ackedLeases(), h.inbox.endedRuns(), len(h.runner.tasks))
	}
}

// A control service that reads but doesn't post still gets the node's
// own token, as before reads: the node posts with it.
func TestReadsNeedPostsThroughControl(t *testing.T) {
	h := newRelayHarness(t, giveReview(t))
	ev := prEvent(1, nil)
	ev.GitHubReads = true
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	if h.inbox.tokens == 0 || len(h.inbox.githubReads) != 0 || len(h.gh.reviews) != 1 {
		t.Fatalf("tokens %d, reads %v, reviews %d", h.inbox.tokens, h.inbox.githubReads, len(h.gh.reviews))
	}
}

func TestRelayedLink(t *testing.T) {
	g := githubAPI{}
	for _, c := range []struct {
		location, control string
		ok                bool
	}{
		{"https://codeload.github.com/acme/app/legacy.tar.gz/abc?token=x", "https://agentiscale.net", true},
		{"http://codeload.github.com/acme/app/legacy.tar.gz/abc", "https://agentiscale.net", false},
		{"http://127.0.0.1:9/a", "http://127.0.0.1:8", true},
		{"https://agentiscale.net/v1/node-inbox/ack", "https://agentiscale.net", false},
		{"/relative", "https://agentiscale.net", false},
		{"https://user:pw@codeload.github.com/x", "https://agentiscale.net", false},
		{"https://AgentiScale.NET/v1/node-inbox/ack", "https://agentiscale.net", false},
		{"https://agentiscale.net:443/v1/node-inbox/ack", "https://agentiscale.net", false},
		{"https://agentiscale.net./v1/node-inbox/ack", "https://agentiscale.net", false},
		{"https://agentiscale.net/v1/node-inbox/ack", "https://AGENTISCALE.net:443/", false},
		{"http://127.0.0.1:80/a", "http://127.0.0.1", false},
		{"https://agentiscale.net:8443/a", "https://agentiscale.net", true},
		{"https://agentiscale.net:0443/v1/node-inbox/ack", "https://agentiscale.net", false},
		{"https://agentiscale.net:00443/v1/node-inbox/ack", "https://agentiscale.net:443", false},
		{"http://127.0.0.1:0080/a", "http://127.0.0.1", false},
		{"http://[::ffff:127.0.0.1]:8/a", "http://127.0.0.1:8", false},
		{"http://[0:0:0:0:0:0:0:1]:8/a", "http://[::1]:8", false},
		{"https://agentiscale.net:99999/a", "https://agentiscale.net", false},
	} {
		if _, err := g.relayedLink(c.location, c.control); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.location, err)
		}
	}
}

// A review that builds on earlier ones reads them, GraphQL too, through
// the control service.
func TestEarlierReviewsReadThroughControl(t *testing.T) {
	h := newRelayHarness(t, func(s *mcp.ClientSession) {
		callTool(t, s, "post_review", map[string]any{"body": "Handled now.", "resolve": []string{"T1"}})
	})
	earlierGitHub(h.triggerHarness)
	ev := readingEvent(1)
	ev.Reviews, ev.KeepsThreads = earlierReviews("41"), true
	h.t.handleAll(context.Background(), []inboxEvent{ev})
	if h.inbox.tokens != 0 || !slices.Contains(h.inbox.githubReads, "POST /graphql") {
		t.Fatalf("tokens %d, reads %v", h.inbox.tokens, h.inbox.githubReads)
	}
	if len(h.inbox.githubPosts) != 1 || !slices.Equal(h.inbox.githubPosts[0].Resolve, []string{"PRRT_open"}) {
		t.Fatalf("posts %+v", h.inbox.githubPosts)
	}
}

// The control service refusing a read after the first ones, as when the
// event's lease was lost, stops the event before its task: the copy and
// the instructions are no fallback then.
func TestReadRefusedBeforeDispatch(t *testing.T) {
	for _, path := range []string{"/tarball/", "/contents/"} {
		h := newRelayHarness(t, nil)
		h.inbox.readRefused = path
		h.t.handleAll(context.Background(), []inboxEvent{readingEvent(1)})
		if len(h.runner.tasks) != 0 || len(h.inbox.ackedLeases()) != 1 || !slices.Equal(h.inbox.endedRuns(), []string{"failed:no_token"}) {
			t.Fatalf("%s: tasks %d acked %v ended %v", path, len(h.runner.tasks), h.inbox.ackedLeases(), h.inbox.endedRuns())
		}
	}
}

// Every hop of the archive's link is held to the first's rules: one back to
// the control service is not followed.
func TestRelayedLinkHops(t *testing.T) {
	h := newRelayHarness(t, giveReview(t))
	var back sync.Mutex
	hits := 0
	inbox := h.inbox.srv.Config.Handler
	h.inbox.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			back.Lock()
			hits++
			back.Unlock()
		}
		inbox.ServeHTTP(w, r)
	})
	bounce := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, h.inbox.srv.URL+"/archive", http.StatusFound)
	}))
	t.Cleanup(bounce.Close)
	fake := h.gh.srv.Config.Handler
	h.gh.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/app/tarball/abc123" {
			http.Redirect(w, r, bounce.URL+"/legacy.tar.gz", http.StatusFound)
			return
		}
		fake.ServeHTTP(w, r)
	})
	h.t.handleAll(context.Background(), []inboxEvent{readingEvent(1)})
	if hits != 0 {
		t.Fatalf("followed the link back to the control service %d times", hits)
	}
	if len(h.inbox.githubPosts) != 1 {
		t.Fatalf("the review didn't go on without the copy: posts %d", len(h.inbox.githubPosts))
	}
}
