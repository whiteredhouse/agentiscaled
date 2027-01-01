package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/agentmesh/api"
	"github.com/libp2p/go-yamux/v5"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
)

// farEnd is the far end of an executor's link, as a test runs it: it
// takes the link with token, serves the link's own paths and a node API
// stand-in on the executor's streams, and can call the agent down the link.
type farEnd struct {
	t     *testing.T
	srv   *httptest.Server
	token string
	info  linkInfo
	key   ed25519.PrivateKey

	mu       sync.Mutex
	sessions []*yamux.Session
	// refuse, when set, is the status the far end answers a new link with.
	refuse int
	// serviceFails refuses that many listings first.
	serviceFails int
	services     []map[string]any
	drains       int
	signed       [][]byte
	paths        []string
	opened       chan struct{}
	// providers are the network's other agents, served by mesh, which
	// takes the calls to them.
	providers []*api.DiscoveredProvider
	mesh      http.Handler
	// drainDelay holds each drain's answer that long; drains counts the
	// drains answered.
	drainDelay time.Duration
	// dropOnOpen closes each link as soon as it is open.
	dropOnOpen bool
	// minted counts the turn tokens made; revoked are those revoked.
	minted  int
	revoked []string
	// subjects are the subject tokens of the turn tokens made: an agent's
	// own credential, or empty for the node's.
	subjects []string
	// agentTokens are the agent tokens traded for the agent's credential
	// (agentCredentialPath), which the far end answers with credential
	// unless credentialStatus is set.
	agentTokens      []string
	credential       string
	credentialStatus int
}

func newFarEnd(t *testing.T, agent string) *farEnd {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &farEnd{t: t, token: "link-token-for-the-test", key: key, opened: make(chan struct{}, 8),
		info: linkInfo{TaskID: "task-1", NetworkID: "net-1", PeerID: testSender, Agent: agent, AgentID: "uid-1", ExpiresAt: time.Now().Add(time.Hour)}}
	f.srv = httptest.NewUnstartedServer(http.HandlerFunc(f.serveLink))
	f.srv.StartTLS()
	t.Cleanup(func() {
		f.srv.Close()
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sessions {
			s.Close()
		}
	})
	return f
}

// ca is the PEM of the certificate the far end's server chains to.
func (f *farEnd) ca() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw})
}

func (f *farEnd) serveLink(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	refuse := f.refuse
	f.mu.Unlock()
	switch {
	case r.URL.Path != "/v1/link" || r.Method != http.MethodGet:
		http.NotFound(w, r)
		return
	case r.Header.Get("Authorization") != "Bearer "+f.token:
		http.Error(w, "bad token", http.StatusUnauthorized)
		return
	case r.Header.Get("Upgrade") != linkProtocol:
		http.Error(w, "upgrade required", http.StatusUpgradeRequired)
		return
	case refuse != 0:
		w.Header().Set("Retry-After", "0")
		http.Error(w, "not now", refuse)
		return
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		f.t.Error(err)
		return
	}
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + linkProtocol + "\r\n\r\n")
	if err := rw.Flush(); err != nil {
		conn.Close()
		return
	}
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Server(conn, cfg, nil)
	if err != nil {
		f.t.Error(err)
		return
	}
	f.mu.Lock()
	f.sessions = append(f.sessions, sess)
	drop := f.dropOnOpen
	f.mu.Unlock()
	if drop {
		sess.Close()
	} else {
		go func() { _ = (&http.Server{Handler: http.HandlerFunc(f.serveOut)}).Serve(sess) }()
	}
	select {
	case f.opened <- struct{}{}:
	default:
	}
}

// serveOut serves the executor's calls out.
func (f *farEnd) serveOut(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == linkInfoPath:
		_ = json.NewEncoder(w).Encode(f.info)
	case r.Method == http.MethodPut && r.URL.Path == linkServicePath:
		f.mu.Lock()
		fail := f.serviceFails > 0
		if fail {
			f.serviceFails--
		}
		f.mu.Unlock()
		if fail {
			http.Error(w, "not now", http.StatusServiceUnavailable)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.services = append(f.services, body)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && r.URL.Path == linkDrainPath:
		f.mu.Lock()
		delay := f.drainDelay
		f.mu.Unlock()
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		f.mu.Lock()
		f.drains++
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && r.URL.Path == linkSignPath:
		var body struct{ Payload string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		payload, err := base64.RawURLEncoding.DecodeString(body.Payload)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.signed = append(f.signed, payload)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"peer_id": f.info.PeerID, "signature": base64.RawURLEncoding.EncodeToString(ed25519.Sign(f.key, payload))})
	case r.Method == http.MethodGet && r.URL.Path == "/mesh/service/discover":
		f.mu.Lock()
		providers := append([]*api.DiscoveredProvider{}, f.providers...)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(providers)
	case r.Method == http.MethodPost && r.URL.Path == linkAgentCredentialPath:
		var body struct{ Token string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.agentTokens = append(f.agentTokens, body.Token)
		status, cred := f.credentialStatus, f.credential
		f.mu.Unlock()
		if status != 0 {
			http.Error(w, "no", status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"credential": cred, "expires_at": time.Now().Add(time.Hour)})
	case r.Method == http.MethodPost && r.URL.Path == "/oauth/token":
		_ = r.ParseForm()
		f.mu.Lock()
		f.subjects = append(f.subjects, r.PostForm.Get("subject_token"))
		f.minted++
		token := fmt.Sprintf("turn-token-%d", f.minted)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": token, "token_type": "Bearer", "expires_in": 3600})
	case r.Method == http.MethodPost && r.URL.Path == "/oauth/revoke":
		_ = r.ParseForm()
		f.mu.Lock()
		f.revoked = append(f.revoked, r.PostForm.Get("token"))
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case strings.HasPrefix(r.URL.Path, "/mesh/") && f.mesh != nil:
		f.mesh.ServeHTTP(w, r)
	default:
		http.NotFound(w, r)
	}
}

// session is the far end's live session.
func (f *farEnd) session() *yamux.Session {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions[len(f.sessions)-1]
}

// agent is a client of the agent down the link, as the network calls it
// for sender.
func (f *farEnd) agent(sender string) *http.Client {
	return &http.Client{Transport: &meshHeadersOver{sender: sender, next: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return f.session().OpenStream(ctx) },
	}}}
}

type meshHeadersOver struct {
	sender string
	next   http.RoundTripper
}

func (m *meshHeadersOver) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	// What the network sends the agent's target: its own credential,
	// which the executor replaces with the agent's.
	r.Header.Set("Authorization", "Bearer mesh-target-credential")
	r.Header.Set(api.HeaderPeerID, m.sender)
	return m.next.RoundTrip(r)
}

// execFixture is a node's data directory with one codex agent, helper,
// whose fake answers "done".
func execFixture(t *testing.T) (dataDir, record string) {
	t.Helper()
	return execFixtureAs(t, nil)
}

// execFixtureAs is execFixture with the agent as edit changes it.
func execFixtureAs(t *testing.T, edit func(*agentConfig)) (dataDir, record string) {
	t.Helper()
	// The executor claims the sandbox for its data directory.
	giveBackTestSandbox(t)
	dataDir = shortTempDir(t)
	work := t.TempDir()
	command, record := fakeCodex(t, t.TempDir(), fakeOutput{Out: codexThreadStarted, Final: "done"})
	s := settings{Agents: []agentConfig{{Name: "helper", UID: "uid-1", Runtime: "codex", Command: command, Dir: work, OwnConfig: true, NoNetwork: true, Isolation: isolationNone}}}
	if edit != nil {
		edit(&s.Agents[0])
	}
	if err := saveSettings(dataDir, s); err != nil {
		t.Fatal(err)
	}
	// The agent's Codex is signed in, in its own profile.
	writeFiles(t, agentProfileDir(dataDir, s.Agents[0].stateKey()), map[string]string{"auth.json": `{"OPENAI_API_KEY":"sk-agent"}`})
	return dataDir, record
}

func (f *farEnd) dial(t *testing.T) func(context.Context) (execLink, error) {
	lc, err := newLinkConfig(f.srv.URL, f.token, f.ca())
	if err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context) (execLink, error) {
		return dialTaskLink(ctx, func(ctx context.Context) (*yamux.Session, error) { return openLinkSession(ctx, lc) })
	}
}

// An executor opens its link, takes the network's calls to its agent down
// it, reaches the node API over it, opens it again after it drops, and
// stops once it has had no work for its idle time, draining the link
// first.
func TestExecServesAgentOverLink(t *testing.T) {
	defer func(d time.Duration) { idleCheckEvery = d }(idleCheckEvery)
	idleCheckEvery = 50 * time.Millisecond
	dataDir, _ := execFixture(t)
	f := newFarEnd(t, "helper")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runExec(ctx, execConfig{dataDir: dataDir, agent: "uid-1", idleExit: 2 * time.Second}, f.dial(t))
	}()
	select {
	case <-f.opened:
	case err := <-done:
		t.Fatalf("exec ended before its link opened: %v", err)
	}

	send := func(text string) *a2a.Task {
		t.Helper()
		var task *a2a.Task
		deadline := time.Now().Add(10 * time.Second)
		for {
			c := a2aClient(t, "http://agent", f.agent(testSender).Transport)
			res, err := c.SendMessage(ctx, &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart(text))})
			if err == nil {
				var ok bool
				if task, ok = res.(*a2a.Task); !ok {
					t.Fatalf("answer %T", res)
				}
				return task
			}
			// The agent may not be served yet.
			if time.Now().After(deadline) {
				t.Fatalf("send %q: %v", text, err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	task := send("first task")
	if task.Status.State != a2a.TaskStateCompleted {
		t.Fatalf("first task %s: %s", task.Status.State, caller.MessageText(task.Status.Message))
	}

	// The turns' node API leads over the link.
	providers, err := caller.Discover(ctx, nodeclient.SocketClient(filepath.Join(dataDir, nodeclient.MeshSocketName)), "http://agentiscaled", "")
	if err != nil || len(providers) != 0 {
		t.Fatalf("discovery over the link = %v, %v", providers, err)
	}

	// A link that drops is opened again, and calls go on.
	f.session().Close()
	select {
	case <-f.opened:
	case <-time.After(10 * time.Second):
		t.Fatal("the link was not opened again")
	}
	if task := send("second task"); task.Status.State != a2a.TaskStateCompleted {
		t.Fatalf("second task %s", task.Status.State)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exec = %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("an idle executor did not stop")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.drains != 1 {
		t.Errorf("drains = %d", f.drains)
	}
	if len(f.services) == 0 {
		t.Fatal("the agent's listing never reached the far end")
	}
	if _, ok := f.services[0]["metadata"].(map[string]any); !ok {
		t.Errorf("listing %v", f.services[0])
	}
}

// A link that refuses the credential ends the executor with its own exit
// status, before any task.
func TestExecRefusedLink(t *testing.T) {
	t.Parallel()
	dataDir, record := execFixture(t)
	f := newFarEnd(t, "helper")
	f.token = "another-token"
	lc, err := newLinkConfig(f.srv.URL, "wrong-token", f.ca())
	if err != nil {
		t.Fatal(err)
	}
	err = runExec(context.Background(), execConfig{dataDir: dataDir, idleExit: time.Minute}, func(ctx context.Context) (execLink, error) {
		return dialTaskLink(ctx, func(ctx context.Context) (*yamux.Session, error) { return openLinkSession(ctx, lc) })
	})
	if ExecExitCode(err) != ExecExitRefused || !errors.Is(err, errLinkRefused) {
		t.Fatalf("exec = %v (status %d)", err, ExecExitCode(err))
	}
	if _, err := os.Stat(record + ".runs"); err == nil {
		t.Error("the agent ran")
	}
}

// A link that drops and cannot be opened again ends the executor with its
// own exit status.
func TestExecLinkLost(t *testing.T) {
	defer func(d time.Duration) { linkRedialFor = d }(linkRedialFor)
	linkRedialFor = 300 * time.Millisecond
	dataDir, _ := execFixture(t)
	f := newFarEnd(t, "helper")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runExec(ctx, execConfig{dataDir: dataDir, idleExit: time.Minute}, f.dial(t)) }()
	select {
	case <-f.opened:
	case err := <-done:
		t.Fatalf("exec ended before its link opened: %v", err)
	}
	// Let the executor read the link's info and start serving.
	deadline := time.Now().Add(10 * time.Second)
	for {
		f.mu.Lock()
		served := len(f.services) > 0
		f.mu.Unlock()
		if served || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.mu.Lock()
	f.refuse = http.StatusServiceUnavailable
	f.mu.Unlock()
	f.session().Close()
	select {
	case err := <-done:
		if ExecExitCode(err) != ExecExitLinkLost {
			t.Fatalf("exec = %v (status %d)", err, ExecExitCode(err))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the executor went on without its link")
	}
}

// The far end signs the control service's node-API payloads for the
// executor, as the node it holds the key of.
func TestLinkSigner(t *testing.T) {
	t.Parallel()
	f := newFarEnd(t, "helper")
	link, err := f.dial(t)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer link.Close()
	client, _ := linkHTTP(link)
	payload := inboxPayload("net-1", testSender, time.Now().UnixMilli(), []string{"uid-1"})
	sig, err := linkSigner{client: linkClient{http: client}, peer: testSender}.Sign(payload)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(f.key.Public().(ed25519.PublicKey), payload, sig) {
		t.Fatal("the signature does not verify")
	}
	if _, err := (linkSigner{client: linkClient{http: client}, peer: "another-peer"}).Sign(payload); err == nil {
		t.Fatal("a signature as another node was taken")
	}
	c := inboxClient{control: "http://control", network: "net-1", priv: linkSigner{client: linkClient{http: client}, peer: testSender}, peer: testSender}
	req, err := c.request(context.Background(), "/v1/node-inbox/pull", func(peerID string, unixMs int64) []byte {
		return inboxPayload("net-1", peerID, unixMs, []string{"uid-1"})
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		PeerID string `json:"peer_id"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.PeerID != testSender {
		t.Fatalf("inbox request for %q (%v)", body.PeerID, err)
	}
}

// The link's URL is https with a host and nothing else, and its CA file
// holds a certificate.
func TestLinkConfigChecks(t *testing.T) {
	t.Parallel()
	f := newFarEnd(t, "helper")
	for _, bad := range []string{"http://host:1", "https://", "https://u:p@host:1", "https://host:1/path", "https://host:1?q=1", "tls://host:1"} {
		if _, err := newLinkConfig(bad, "t", f.ca()); err == nil {
			t.Errorf("%q taken", bad)
		}
	}
	if _, err := newLinkConfig("https://host:1", "t", []byte("not a certificate")); err == nil {
		t.Error("a CA file with no certificate taken")
	}
	if !strings.HasPrefix(f.srv.URL, "https://") {
		t.Fatal(f.srv.URL)
	}
	if _, err := newLinkConfig(f.srv.URL, "t", f.ca()); err != nil {
		t.Error(err)
	}
}

// -agent names the agent by its ID in the network or by its name.
func TestExecAgent(t *testing.T) {
	t.Parallel()
	s := settings{Agents: []agentConfig{{Name: "one", UID: "u1"}, {Name: "two", UID: "u2"}}}
	for name, want := range map[string]string{"u2": "two", "one": "one", "two": "two"} {
		if a, err := execAgent(s, name); err != nil || a.Name != want {
			t.Errorf("-agent %s = %v, %v", name, a.Name, err)
		}
	}
	for _, name := range []string{"", "three"} {
		if _, err := execAgent(s, name); err == nil {
			t.Errorf("-agent %q taken", name)
		}
	}
	if a, err := execAgent(settings{Agents: s.Agents[:1]}, ""); err != nil || a.Name != "one" {
		t.Errorf("the only agent = %v, %v", a.Name, err)
	}
}

// A listing the far end did not take is sent again, though the agent's
// activity has not changed since.
func TestListAgentRetries(t *testing.T) {
	defer func(d time.Duration) { activityEvery = d }(activityEvery)
	activityEvery = 20 * time.Millisecond
	f := newFarEnd(t, "helper")
	f.serviceFails = 2
	link, err := f.dial(t)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer link.Close()
	client, _ := linkHTTP(link)
	dir := t.TempDir()
	svc, err := newAgentService(dir, newFixture(), dir, "helper", "helper")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); listAgent(ctx, linkClient{http: client}, svc) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		f.mu.Lock()
		n, left := len(f.services), f.serviceFails
		f.mu.Unlock()
		if n > 0 {
			if left != 0 {
				t.Fatalf("listed with %d refusals left", left)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a refused listing was never sent again")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Once taken, an unchanged listing is not sent again.
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.services) != 1 {
		t.Errorf("listed %d times", len(f.services))
	}
}
