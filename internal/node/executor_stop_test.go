package node

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/agentmesh/api"
	meshnode "github.com/google/agentmesh/export/node"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-yamux/v5"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
)

// startExec runs the executor in the background until the test ends, and
// waits until its link is open.
func startExec(t *testing.T, ctx context.Context, c execConfig, f *farEnd) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- runExec(ctx, c, f.dial(t)) }()
	select {
	case <-f.opened:
	case err := <-done:
		t.Fatalf("exec ended before its link opened: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the link never opened")
	}
	return done
}

// discoverOver asks the node API on dataDir's socket for the network's agents.
func discoverOver(ctx context.Context, dataDir string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://agentiscaled/mesh/service/discover", nil)
	if err != nil {
		return err
	}
	resp, err := nodeclient.SocketClient(filepath.Join(dataDir, nodeclient.MeshSocketName)).Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	return nil
}

// skilledSender is a sendingRuntime that loads one skill.
type skilledSender struct{ *sendingRuntime }

func (skilledSender) Skills(string) []a2a.AgentSkill {
	return []a2a.AgentSkill{{ID: "review", Name: "review"}}
}

// An executor that stops while its agent's task waits on a task it sent
// to another agent cancels that task, and revokes the turn's token,
// through the node API, which it keeps until both are done.
func TestExecStopCancelsTheTasksItsAgentSent(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// The other agent, on another node, works on what it gets until it is
	// cancelled.
	key, _, err := crypto.GenerateEd25519Key(nil)
	if err != nil {
		t.Fatal(err)
	}
	remote, err := peer.IDFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	helper := &hangingRuntime{started: make(chan string, 1), stopped: make(chan string, 1)}
	hsvc, err := newAgentService(t.TempDir(), helper, shortTempDir(t), "helper", "helper")
	if err != nil {
		t.Fatal(err)
	}
	target, _, err := serveAgent(ctx, hsvc, "helper")
	if err != nil {
		t.Fatal(err)
	}
	toHelper, err := localAgentProxy(target)
	if err != nil {
		t.Fatal(err)
	}

	dataDir, _ := execFixtureAs(t, func(a *agentConfig) { a.Name, a.NoNetwork = "caller", false })
	f := newFarEnd(t, "caller")
	f.providers = []*api.DiscoveredProvider{{PeerId: remote.String(), SrvName: "helper"}}
	prefix := "/mesh/" + remote.String() + "/a2a/helper"
	f.mesh = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok {
			http.NotFound(w, r)
			return
		}
		r.URL.Path = "/" + strings.TrimPrefix(rest, "/")
		r.Header.Set(api.HeaderPeerID, f.info.PeerID)
		toHelper.ServeHTTP(w, r)
	})

	sender := &sendingRuntime{sending: make(chan string, 1), sent: make(chan string, 1), peer: remote.String()}
	run, stop := context.WithCancel(ctx)
	defer stop()
	done := startExec(t, run, execConfig{dataDir: dataDir, agent: "caller", idleExit: time.Hour, runtime: skilledSender{sender}}, f)

	// The caller's task sends one to the helper and waits.
	go func() {
		for ctx.Err() == nil {
			c := a2aClient(t, "http://agent", f.agent(testSender).Transport)
			res, err := c.SendMessage(ctx, &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("stay"))})
			if err == nil {
				if task, ok := res.(*a2a.Task); ok && task.Status.State != a2a.TaskStateCanceled {
					t.Logf("the caller's task: %s %s", task.Status.State, caller.MessageText(task.Status.Message))
				}
				return
			}
			select {
			case <-sender.sending:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	recv := func(what string, ch chan string) string {
		t.Helper()
		select {
		case v := <-ch:
			return v
		case <-time.After(20 * time.Second):
			t.Fatalf("waiting for %s", what)
			return ""
		}
	}
	recv("the caller's send", sender.sent)
	recv("the helper's task", helper.started)

	// The agent is listed with the skills it loads, as a node lists it,
	// once they have been looked at.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		f.mu.Lock()
		listed := false
		for _, s := range f.services {
			md, _ := s["metadata"].(map[string]any)
			listed = listed || md[caller.SkillsMetadataKey] != nil
		}
		services := f.services
		f.mu.Unlock()
		if listed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("listings %v", services)
		}
	}

	// The executor is told to stop, as by SIGTERM.
	stop()
	if got := recv("the helper's task to be cancelled", helper.stopped); got != "stay" {
		t.Fatalf("the helper stopped %q", got)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exec = %v", err)
		}
	case <-time.After(45 * time.Second):
		t.Fatal("the executor did not stop")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.minted == 0 || !slices.Contains(f.revoked, "turn-token-1") {
		t.Errorf("minted %d, revoked %q", f.minted, f.revoked)
	}
}

// An executor starts only in a data directory no node or other executor
// runs from, and leaves what it finds there as it was: their sockets keep
// answering, and a file in a socket's place stays.
func TestExecLeavesARunningNodeAlone(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dataDir, _ := execFixture(t)
	socket := filepath.Join(dataDir, nodeclient.MeshSocketName)

	t.Run("another executor", func(t *testing.T) {
		life, stop := context.WithCancel(ctx)
		defer stop()
		first := newFarEnd(t, "helper")
		done := startExec(t, life, execConfig{dataDir: dataDir, idleExit: time.Hour}, first)
		// Its node API comes up just after the link.
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			err := discoverOver(ctx, dataDir)
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the first executor's node API: %v", err)
			}
		}
		second := newFarEnd(t, "helper")
		err := runExec(ctx, execConfig{dataDir: dataDir, idleExit: time.Hour}, second.dial(t))
		if ExecExitCode(err) != ExecExitSetup || !strings.Contains(err.Error(), "already running from") {
			t.Fatalf("second exec = %v", err)
		}
		if len(second.opened) != 0 {
			t.Error("the second executor opened its link")
		}
		if err := discoverOver(ctx, dataDir); err != nil {
			t.Fatalf("the first executor's node API after the second's try: %v", err)
		}
		// Nor does a node start there.
		err = run(ctx, config{dataDir: dataDir, agentsFromSettings: true, logLevel: "error"})
		if err == nil || !strings.Contains(err.Error(), "already running from") {
			t.Fatalf("run = %v", err)
		}
		if err := discoverOver(ctx, dataDir); err != nil {
			t.Fatalf("the first executor's node API after a node's try: %v", err)
		}
		stop()
		if err := <-done; err != nil {
			t.Fatalf("first exec = %v", err)
		}
	})

	t.Run("a node", func(t *testing.T) {
		store, err := meshnode.NewStore(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		f := newFarEnd(t, "helper")
		err = runExec(ctx, execConfig{dataDir: dataDir, idleExit: time.Hour}, f.dial(t))
		if ExecExitCode(err) != ExecExitSetup || !strings.Contains(err.Error(), "already running from") {
			t.Fatalf("exec = %v", err)
		}
		if len(f.opened) != 0 {
			t.Error("the executor opened its link")
		}
	})

	t.Run("a socket someone listens on", func(t *testing.T) {
		ln, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() { _ = http.Serve(ln, http.NotFoundHandler()) }()
		err = runExec(ctx, execConfig{dataDir: dataDir, idleExit: time.Hour}, newFarEnd(t, "helper").dial(t))
		if ExecExitCode(err) != ExecExitSetup || !strings.Contains(err.Error(), "listening on") {
			t.Fatalf("exec = %v", err)
		}
		conn, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatalf("the listener went: %v", err)
		}
		conn.Close()
	})

	t.Run("a file", func(t *testing.T) {
		if err := os.WriteFile(socket, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := runExec(ctx, execConfig{dataDir: dataDir, idleExit: time.Hour}, newFarEnd(t, "helper").dial(t))
		if ExecExitCode(err) != ExecExitSetup || !strings.Contains(err.Error(), "not a socket") {
			t.Fatalf("exec = %v", err)
		}
		if b, err := os.ReadFile(socket); err != nil || string(b) != "keep" {
			t.Fatalf("the file = %q, %v", b, err)
		}
	})
}

// Told to stop, as by SIGTERM, an executor drains the link while it is
// still open, also when the far end takes a while to answer, so the far
// end learns that it stops.
func TestExecDrainsWhenToldToStop(t *testing.T) {
	t.Parallel()
	dataDir, _ := execFixture(t)
	f := newFarEnd(t, "helper")
	f.drainDelay = 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	run, stop := context.WithCancel(ctx)
	defer stop()
	done := startExec(t, run, execConfig{dataDir: dataDir, idleExit: time.Hour}, f)
	for deadline := time.Now().Add(10 * time.Second); discoverOver(ctx, dataDir) != nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the executor never served its node API")
		}
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("exec = %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.drains != 1 {
		t.Errorf("drains answered = %d", f.drains)
	}
}

// A link that drops as soon as it opens is opened again after a growing
// pause, not in a loop.
func TestLinkRedialBacksOff(t *testing.T) {
	defer func(stable, low, high time.Duration) {
		linkStableFor, linkRedialMin, linkRedialMax = stable, low, high
	}(linkStableFor, linkRedialMin, linkRedialMax)
	linkStableFor, linkRedialMin, linkRedialMax = time.Hour, 100*time.Millisecond, 400*time.Millisecond
	f := newFarEnd(t, "helper")
	f.dropOnOpen = true
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	link, err := f.dial(t)(ctx)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	link.Close()
	f.mu.Lock()
	opens := len(f.sessions)
	f.mu.Unlock()
	// 0, 100, 200, 400, 400, 400 ms: about six in 1.5 s.
	if opens < 3 || opens > 8 {
		t.Errorf("%d links opened in 1.5 s", opens)
	}
}

// Opening the link is tried again only while the failure can clear: a 503
// or the network, not another answer, a certificate the link's CA does not
// vouch for, or another protocol.
func TestOpenLinkEndsOnWhatCannotClear(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, c := range []struct {
		name  string
		err   error
		tries int
	}{
		{"503", &linkStatusError{status: http.StatusServiceUnavailable}, 2},
		{"network", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, 2},
		{"404", &linkStatusError{status: http.StatusNotFound}, 1},
		{"500", &linkStatusError{status: http.StatusInternalServerError}, 1},
		{"another protocol", &linkUpgradeError{protocol: "websocket"}, 1},
		{"unknown CA", &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, 1},
		{"TLS alert", &net.OpError{Op: "remote error", Err: errors.New("tls: protocol version not supported")}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			tries := 0
			_, err := openLink(ctx, func(context.Context) (*yamux.Session, error) {
				tries++
				if tries == 1 {
					return nil, c.err
				}
				return nil, errors.New("stop")
			}, time.Now().Add(1500*time.Millisecond))
			if err == nil || tries != c.tries {
				t.Errorf("tries = %d, err = %v", tries, err)
			}
		})
	}

	// And a far end whose certificate the link's CA does not vouch for
	// fails at once.
	f := newFarEnd(t, "helper")
	lc, err := newLinkConfig(f.srv.URL, f.token, otherCA(t))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := openLink(ctx, func(ctx context.Context) (*yamux.Session, error) { return openLinkSession(ctx, lc) }, time.Now().Add(time.Minute)); err == nil || time.Since(start) > 5*time.Second {
		t.Errorf("open with another CA = %v after %s", err, time.Since(start))
	}

	// And so does a far end that speaks no TLS 1.3, whose alert says so.
	old := httptest.NewUnstartedServer(http.NotFoundHandler())
	old.TLS = &tls.Config{MaxVersion: tls.VersionTLS12}
	old.StartTLS()
	defer old.Close()
	lc, err = newLinkConfig(old.URL, f.token, f.ca())
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if _, err := openLink(ctx, func(ctx context.Context) (*yamux.Session, error) { return openLinkSession(ctx, lc) }, time.Now().Add(time.Minute)); err == nil || time.Since(start) > 5*time.Second {
		t.Errorf("open with TLS 1.2 only = %v after %s", err, time.Since(start))
	}
}

// The node API socket forwards only the node API's paths over the link,
// never the link's own: through it, any process of the node's user could
// have the node's key sign what it chose.
func TestNodeAPIPath(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]bool{
		"/oauth/token":                   true,
		"/oauth/revoke":                  true,
		"/mesh/service/discover":         true,
		"/mesh/12D3Koo/a2a/helper":       true,
		"/v1/link/sign":                  false,
		"/v1/link/drain":                 false,
		"/v1/link/service":               false,
		"/v1/link/info":                  false,
		"/mesh/../v1/link/sign":          false,
		"/mesh/%2e%2e/v1/link/sign":      false,
		"/mesh/a%2F..%2F..%2Fv1/link":    false,
		"//v1/link/sign":                 false,
		"/oauth/token/../../v1/link/sig": false,
		"/":                              false,
	} {
		u, err := url.Parse("http://agentiscaled" + path)
		if err != nil {
			t.Fatal(err)
		}
		if got := nodeAPIPath(u); got != want {
			t.Errorf("%s: %v", path, got)
		}
	}
}

// Through the executor's node API socket the link's own paths answer 404,
// and the far end signs nothing.
func TestExecNodeSocketRefusesLinkPaths(t *testing.T) {
	t.Parallel()
	dataDir, _ := execFixture(t)
	f := newFarEnd(t, "helper")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	run, stop := context.WithCancel(ctx)
	defer stop()
	done := startExec(t, run, execConfig{dataDir: dataDir, idleExit: time.Hour}, f)
	for deadline := time.Now().Add(10 * time.Second); discoverOver(ctx, dataDir) != nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the executor never served its node API")
		}
	}
	client := nodeclient.SocketClient(filepath.Join(dataDir, nodeclient.MeshSocketName))
	for _, p := range []string{linkSignPath, linkAgentCredentialPath, linkDrainPath, linkServicePath, linkInfoPath, "/mesh/../v1/link/sign"} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://agentiscaled"+p, strings.NewReader(`{"payload":"eA"}`))
		req.URL.Path, req.URL.RawPath = p, ""
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %s", p, resp.Status)
		}
	}
	f.mu.Lock()
	signed, drains := len(f.signed), f.drains
	f.mu.Unlock()
	if signed != 0 || drains != 0 {
		t.Errorf("through the socket: %d signed, %d drains", signed, drains)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("exec = %v", err)
	}
}

// On an idle exit, the executor tells the far end to drain at once, and
// then lets the inbox's pull in flight end, as a node does, rather than
// cancel it and lose a lease the control service may just have made.
func TestExecIdleExitLetsTheInboxPullEnd(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var pulls, ended, cancelled, drainedFirst int
	var f *farEnd
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/node-inbox" {
			writeTestJSON(w, http.StatusOK, map[string]any{})
			return
		}
		mu.Lock()
		pulls++
		mu.Unlock()
		select {
		case <-time.After(2 * time.Second):
			f.mu.Lock()
			drains := f.drains
			f.mu.Unlock()
			mu.Lock()
			ended++
			if drains > 0 {
				drainedFirst++
			}
			mu.Unlock()
			writeTestJSON(w, http.StatusOK, map[string]any{"events": []any{}})
		case <-r.Context().Done():
			mu.Lock()
			cancelled++
			mu.Unlock()
		}
	}))
	defer control.Close()
	// An agent that takes triggers: its own configuration, no network, os.
	dataDir, _ := execFixtureAs(t, func(a *agentConfig) { a.Isolation = isolationOS })
	f = newFarEnd(t, "helper")
	f.info.ControlURL = control.URL
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	done := startExec(t, ctx, execConfig{dataDir: dataDir, idleExit: 300 * time.Millisecond}, f)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exec = %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("an idle executor did not stop")
	}
	mu.Lock()
	defer mu.Unlock()
	if pulls == 0 || cancelled != 0 || ended != pulls {
		t.Errorf("pulls %d, ended %d, cancelled %d", pulls, ended, cancelled)
	}
	// The far end was told to drain while the last pull was still held,
	// not once it ended: until then it would send tasks the agent refuses.
	if drainedFirst == 0 {
		t.Error("the drain came only after the inbox's last pull")
	}
}

// otherCA is the PEM of a CA no test server chains to.
func otherCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "other CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// The executor's inbox takes the events of the sources its agent takes,
// as a node's does: it names them for the agent (triggersOf), so an event
// for it is not deferred as one of a source the agent takes no events of.
func TestExecInboxTakesItsAgentsSources(t *testing.T) {
	t.Parallel()
	dataDir, _ := execFixtureAs(t, func(a *agentConfig) { a.Isolation = isolationOS })
	f := newFarEnd(t, "helper")
	pub, err := crypto.UnmarshalEd25519PublicKey(f.key.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := peer.IDFromPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	f.info.PeerID, f.info.NetworkID = pid.String(), testNetwork
	inbox := newFakeInbox(t, pub)
	ev := prEvent(1, nil)
	ev.Agent = "uid-1"
	inbox.events = []inboxEvent{ev}
	inbox.leaseAgent = "uid-1" // exec acts for its agent alone
	f.info.ControlURL = inbox.srv.URL
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	run, stop := context.WithCancel(ctx)
	defer stop()
	done := startExec(t, run, execConfig{dataDir: dataDir, idleExit: time.Hour}, f)
	// The event is taken, and handled one way or another: the agent here
	// has no sandbox, so its run fails, which is not the point.
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		inbox.mu.Lock()
		handled := len(inbox.acked)+len(inbox.retried)+len(inbox.deferred)+len(inbox.ended) > 0
		deferred := slices.Clone(inbox.deferred)
		inbox.mu.Unlock()
		if handled {
			if len(deferred) != 0 {
				t.Fatalf("the event was deferred: %v", deferred)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the event was never handled")
		}
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("exec = %v", err)
	}
}

// Told to stop while it is still opening its link, the executor exits as
// stopped (0), not with a setup error.
func TestExecStoppedWhileStarting(t *testing.T) {
	t.Parallel()
	dataDir, record := execFixture(t)
	f := newFarEnd(t, "helper")
	f.refuse = http.StatusServiceUnavailable
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(300*time.Millisecond, cancel)
	start := time.Now()
	err := runExec(ctx, execConfig{dataDir: dataDir, idleExit: time.Hour}, f.dial(t))
	if err != nil || ExecExitCode(err) != ExecExitDone {
		t.Fatalf("exec = %v (status %d)", err, ExecExitCode(err))
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("stopped after %s", time.Since(start))
	}
	if _, err := os.Stat(record + ".runs"); err == nil {
		t.Error("the agent ran")
	}
}

// The link's retry windows are hard bounds: a try that hangs ends at the
// deadline, a try that opens the link past it does not count, and after a
// drop the window runs from the drop, its backoff included.
func TestLinkWindowsAreHardBounds(t *testing.T) {
	f := newFarEnd(t, "helper")
	lc, err := newLinkConfig(f.srv.URL, f.token, f.ca())
	if err != nil {
		t.Fatal(err)
	}
	hang := func(ctx context.Context) (*yamux.Session, error) {
		<-ctx.Done()
		return nil, &net.OpError{Op: "dial", Err: ctx.Err()}
	}

	start := time.Now()
	if _, err := openLink(context.Background(), hang, time.Now().Add(300*time.Millisecond)); err == nil {
		t.Error("a hanging try opened the link")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("a hanging try ended after %s, the window was 300ms", d)
	}

	late, closed := false, make(chan struct{})
	_, err = openLink(context.Background(), func(context.Context) (*yamux.Session, error) {
		time.Sleep(400 * time.Millisecond)
		sess, err := openLinkSession(context.Background(), lc)
		if err == nil {
			late = true
			go func() { <-sess.CloseChan(); close(closed) }()
		}
		return sess, err
	}, time.Now().Add(200*time.Millisecond))
	if !late {
		t.Fatal("the late try did not open")
	}
	if err == nil {
		t.Error("a link opened past the deadline was taken")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Error("a link opened past the deadline was left open")
	}

	defer func(stable, low, high, redial time.Duration) {
		linkStableFor, linkRedialMin, linkRedialMax, linkRedialFor = stable, low, high, redial
	}(linkStableFor, linkRedialMin, linkRedialMax, linkRedialFor)
	linkStableFor, linkRedialMin, linkRedialMax, linkRedialFor = time.Hour, 400*time.Millisecond, 400*time.Millisecond, 500*time.Millisecond
	// A far end of its own, set before it serves anything.
	f = newFarEnd(t, "helper")
	f.dropOnOpen = true
	if lc, err = newLinkConfig(f.srv.URL, f.token, f.ca()); err != nil {
		t.Fatal(err)
	}
	first := true
	link, err := dialTaskLink(context.Background(), func(ctx context.Context) (*yamux.Session, error) {
		if first {
			first = false
			return openLinkSession(ctx, lc)
		}
		return hang(ctx)
	})
	if err != nil {
		t.Fatal(err)
	}
	dropped := time.Now()
	defer link.Close()
	select {
	case <-link.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the link was never given up")
	}
	// 400ms of backoff and the rest of the 500ms window, not 400ms + 500ms.
	if d := time.Since(dropped); d > 750*time.Millisecond {
		t.Errorf("given up %s after the drop, the window was 500ms", d)
	}
}

// Where the network gives agents credentials of their own, the executor's
// agent calls as itself, as on a node: it asks the control service for its
// agent token, signed through the link, trades the token for its
// credential over the link, and its turns' tokens are made from that
// credential, never from the node's.
func TestExecAgentCallsAsItself(t *testing.T) {
	t.Parallel()
	control := newFakeAgentControl(t, "mesh")
	dataDir, _ := execFixtureAs(t, func(a *agentConfig) { a.NoNetwork = false })
	f := newFarEnd(t, "helper")
	pub, err := crypto.UnmarshalEd25519PublicKey(f.key.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := peer.IDFromPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	f.info.PeerID, f.info.NetworkID, f.info.ControlURL = pid.String(), control.network, control.url
	f.credential = base64.StdEncoding.EncodeToString([]byte("the agent's own credential"))
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	run, stop := context.WithCancel(ctx)
	defer stop()
	done := startExec(t, run, execConfig{dataDir: dataDir, idleExit: time.Hour}, f)
	// A turn that starts before the credential is held opens without a
	// token (its calls wait for it), and this agent's turns make no call,
	// so tasks go until a turn has made its token.
	c := a2aClient(t, "http://agent", f.agent(testSender).Transport)
	for deadline := time.Now().Add(20 * time.Second); ; {
		if _, err := c.SendMessage(ctx, &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hello"))}); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		minted := len(f.subjects)
		f.mu.Unlock()
		if minted > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no turn made a token")
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("exec = %v", err)
	}

	if asked := control.requests(); len(asked) == 0 || !slices.Equal(asked[0], []string{"uid-1"}) {
		t.Errorf("the control service was asked for %v, want the agent's token", asked)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.agentTokens) == 0 || f.agentTokens[0] == "" {
		t.Fatal("no agent token was traded over the link")
	}
	if len(f.subjects) == 0 {
		t.Fatal("the turn made no token")
	}
	for _, s := range f.subjects {
		if s != f.credential {
			t.Errorf("a turn's token was made from %q, not the agent's credential", s)
		}
	}
}

// An agent whose credential the far end won't give, such as one that has
// no route for it, waits for it: its turns never fall back to the node's
// credential.
func TestExecAgentWaitsForItsOwnCredential(t *testing.T) {
	t.Parallel()
	control := newFakeAgentControl(t, "mesh")
	dataDir, _ := execFixtureAs(t, func(a *agentConfig) { a.NoNetwork = false })
	f := newFarEnd(t, "helper")
	pub, err := crypto.UnmarshalEd25519PublicKey(f.key.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := peer.IDFromPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	f.info.PeerID, f.info.NetworkID, f.info.ControlURL = pid.String(), control.network, control.url
	f.credentialStatus = http.StatusNotFound
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	run, stop := context.WithCancel(ctx)
	defer stop()
	done := startExec(t, run, execConfig{dataDir: dataDir, idleExit: time.Hour}, f)

	send, sent := context.WithTimeout(ctx, 3*time.Second)
	defer sent()
	c := a2aClient(t, "http://agent", f.agent(testSender).Transport)
	_, _ = c.SendMessage(send, &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hello"))})
	stop()
	if err := <-done; err != nil {
		t.Fatalf("exec = %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.agentTokens) == 0 {
		t.Error("the agent never asked for its credential")
	}
	for _, s := range f.subjects {
		if s == "" {
			t.Error("a turn's token was made from the node's credential")
		}
	}
}

// An agent saved before agents had IDs in the network has none: the
// executor refuses it, rather than run it with the node's credential or
// with an ID the network does not know.
func TestExecRefusesAnAgentWithoutAnID(t *testing.T) {
	t.Parallel()
	dataDir, record := execFixtureAs(t, func(a *agentConfig) { a.UID, a.NoNetwork = "", false })
	f := newFarEnd(t, "helper")
	f.info.AgentID = ""
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := runExec(ctx, execConfig{dataDir: dataDir, idleExit: time.Hour}, f.dial(t))
	if ExecExitCode(err) != ExecExitSetup || err == nil || !strings.Contains(err.Error(), "no ID in the network") {
		t.Fatalf("exec = %v (status %d)", err, ExecExitCode(err))
	}
	if _, err := os.Stat(record + ".runs"); err == nil {
		t.Error("the agent ran")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sessions) != 0 {
		t.Error("the link was opened")
	}
}
