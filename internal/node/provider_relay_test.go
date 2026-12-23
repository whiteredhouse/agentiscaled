package node

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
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

	"golang.org/x/net/websocket"
)

// relayTo serves h as a model provider over TLS, with HTTP/2, and gives the
// relays' way to it: every provider address leads there.
func relayTo(t testing.TB, h http.Handler) func() (*http.Transport, error) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return func() (*http.Transport, error) {
		tr := newRelayTransport(func(*url.URL) (*url.URL, error) { return nil, nil }, "", nil)
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, srv.Listener.Addr().String())
		}
		tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		tr.TLSClientConfig.ServerName = "example.com" // the test certificate's
		return tr, nil
	}
}

// codexProvider is OpenAI's API, or with account set ChatGPT's Codex
// backend, for one sign-in, answering with model over HTTP or a WebSocket.
type codexProvider struct {
	t         *testing.T
	model     http.Handler
	bearer    string
	account   string
	webSocket bool

	mu       sync.Mutex
	got      []string
	upgraded bool
}

func (p *codexProvider) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.got)
}

func (p *codexProvider) setBearer(bearer string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bearer = bearer
}

func (p *codexProvider) usedWebSocket() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.upgraded
}

func (p *codexProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.got = append(p.got, r.Method+" "+r.Host+r.URL.Path)
	bearer := p.bearer
	p.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+bearer || r.Header.Get("Chatgpt-Account-Id") != p.account {
		p.t.Errorf("%s %s came without the agent's sign-in", r.Method, r.URL.Path)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/accounts/check"):
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, unboundWorkspace(p.account))
	case r.Header.Get("Upgrade") == "":
		p.model.ServeHTTP(w, r)
	case !p.webSocket:
		w.WriteHeader(http.StatusUpgradeRequired)
	default:
		p.mu.Lock()
		p.upgraded = true
		p.mu.Unlock()
		websocket.Server{Handler: p.serveWebSocket}.ServeHTTP(w, r)
	}
}

// serveWebSocket answers each response.create with the model's events. A
// request that continues the last one sends only what is new.
func (p *codexProvider) serveWebSocket(c *websocket.Conn) {
	var input []any
	for {
		var b string
		if websocket.Message.Receive(c, &b) != nil {
			return
		}
		var req map[string]any
		_ = json.Unmarshal([]byte(b), &req)
		if req["previous_response_id"] == nil {
			input = nil
		}
		added, _ := req["input"].([]any)
		input = append(input, added...)
		req["input"] = input
		if generate, ok := req["generate"].(bool); ok && !generate {
			for _, m := range []string{`{"type":"response.created","response":{"id":"r0"}}`, `{"type":"response.completed","response":{"id":"r0","usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}}`} {
				_ = websocket.Message.Send(c, m)
			}
			continue
		}
		body, _ := json.Marshal(req)
		rec := httptest.NewRecorder()
		p.model.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
		for line := range strings.Lines(rec.Body.String()) {
			if d, ok := strings.CutPrefix(line, "data: "); ok {
				_ = websocket.Message.Send(c, strings.TrimSpace(d))
			}
		}
	}
}

// relayTest is a Codex agent's profile and runs of it.
type relayTest struct {
	t       *testing.T
	profile string
	to      func() (*http.Transport, error)
	logged  *lockedBuffer
	// lookup answers what ChatGPT is asked of the account's workspaces;
	// nil for a workspace bound to nothing.
	lookup http.HandlerFunc
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Every secret of these tests has relaySecret in it, and none may reach a
// run or the log.
const relaySecret = "s3cr3t"

func newRelayTest(t *testing.T, provider http.HandlerFunc) *relayTest {
	rt := &relayTest{t: t, profile: filepath.Join(t.TempDir(), "profile"), logged: &lockedBuffer{}}
	rt.to = relayTo(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != "/backend-api/wham/accounts/check":
			provider(w, r)
		case rt.lookup != nil:
			rt.lookup(w, r)
		default:
			io.WriteString(w, unboundWorkspace(r.Header.Get("Chatgpt-Account-Id")))
		}
	}))
	prev := log.Writer()
	log.SetOutput(rt.logged)
	t.Cleanup(func() {
		log.SetOutput(prev)
		if strings.Contains(rt.logged.String(), relaySecret) {
			t.Errorf("the log shows a sign-in:\n%s", rt.logged)
		}
	})
	return rt
}

// unboundWorkspace is ChatGPT's answer for a workspace bound to no region.
func unboundWorkspace(id string) string {
	return fmt.Sprintf(`{"accounts":[{"id":%q,"workspace_backend_origin":"NO_CONSTRAINT","account_routing_override":"NO_CONSTRAINT"}]}`, id)
}

func (rt *relayTest) signIn(auth string) {
	write(rt.t, filepath.Join(rt.profile, "auth.json"), auth)
}

func relayKey(name string) string {
	return `{"auth_mode":"apikey","OPENAI_API_KEY":"sk-` + relaySecret + name + `"}`
}

// relayChatGPT is a ChatGPT sign-in for account, and its access token, good
// until expires.
func relayChatGPT(account string, expires time.Time) (auth, access string) {
	access = testJWT(map[string]any{"exp": expires.Unix()}) + relaySecret
	return string(codexAuthJSON(codexIDToken("user-1", account), access, relaySecret+"-refresh", account, map[string]any{"auth_mode": "chatgpt"})), access
}

// relayRun is one run's relay as its CLI uses it.
type relayRun struct {
	t      *testing.T
	relay  *providerRelay
	bearer string
	// turn is what the relay ends when the account changes.
	turn context.Context
}

func (rt *relayTest) run(ctx context.Context) *relayRun {
	rt.t.Helper()
	return rt.runWith(ctx, codexRelay)
}

func (rt *relayTest) runWith(ctx context.Context, spec *relaySpec) *relayRun {
	rt.t.Helper()
	turn, end := context.WithCancelCause(ctx)
	r, err := openRelay(ctx, spec, rt.profile, "run", rt.to, end)
	if err != nil {
		rt.t.Fatal(err)
	}
	rt.t.Cleanup(r.close)
	if all := fmt.Sprintf("%s %q", r.placeholder.files["auth.json"], r.placeholder.env); strings.Contains(all, relaySecret) {
		rt.t.Errorf("the run's sign-in holds the agent's: %s", all)
	}
	return &relayRun{t: rt.t, relay: r, bearer: r.placeholder.credential, turn: turn}
}

// do sends a request as the run's CLI does, following no redirect. An
// answer that shows the agent's sign-in fails the test.
func (r *relayRun) do(method, path, body string, header ...string) (int, string) {
	r.t.Helper()
	req, err := http.NewRequest(method, "http://"+r.relay.addrs[0]+path, strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+r.bearer)
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if all := fmt.Sprint(resp.Header, string(b)); strings.Contains(all, relaySecret) {
		r.t.Errorf("%s %s: the run got the agent's sign-in: %s", method, path, all)
	}
	return resp.StatusCode, string(b)
}

// TestRelayPutsTheSignInInPlace: the provider gets the run's request with
// the agent's sign-in and nothing the run put beside it; the run gets the
// answer without the provider's cookies.
func TestRelayPutsTheSignInInPlace(t *testing.T) {
	var mu sync.Mutex
	var got *http.Request
	var body string
	rt := newRelayTest(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got, body = r, string(b)
		mu.Unlock()
		w.Header().Set("Set-Cookie", "session="+relaySecret)
		w.Header().Set("X-Request-Id", "r-1")
		io.WriteString(w, "answer")
	})
	auth, access := relayChatGPT("acct-1", time.Now().Add(24*time.Hour))
	for _, c := range []struct{ name, auth, path, host, bearer, account string }{
		{"API key", relayKey("-1"), "/v1/responses", "api.openai.com", "sk-" + relaySecret + "-1", ""},
		// As older versions of Codex write it.
		{"API key without a mode", `{"OPENAI_API_KEY":"sk-` + relaySecret + `"}`, "/v1/responses", "api.openai.com", "sk-" + relaySecret, ""},
		{"ChatGPT", auth, "/backend-api/codex/responses", "chatgpt.com", access, "acct-1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rt.signIn(c.auth)
			run := rt.run(t.Context())
			status, answer := run.do(http.MethodPost, c.path+"?client_version=1", "\x28\xb5\x2f\xfd", "Content-Encoding", "zstd", "Openai-Beta", "x",
				"Cookie", "a=b", "X-Api-Key", "mine", "Chatgpt-Account-Id", c.account, "X-Forwarded-For", "10.0.0.1", "Connection", "Authorization")
			if status != http.StatusOK || answer != "answer" {
				t.Fatalf("%d %s", status, answer)
			}
			mu.Lock()
			defer mu.Unlock()
			h := got.Header
			if h.Get("Authorization") != "Bearer "+c.bearer || h.Get("Chatgpt-Account-Id") != c.account || got.Host != c.host || got.URL.RawQuery != "client_version=1" || got.ProtoMajor != 2 {
				t.Errorf("the provider got %s %s%s %v", got.Proto, got.Host, got.URL, h)
			}
			if h.Get("Openai-Beta") != "x" || h.Get("Content-Encoding") != "zstd" || body != "\x28\xb5\x2f\xfd" {
				t.Errorf("the request changed on its way: %v %q", h, body)
			}
			for _, k := range []string{"Cookie", "X-Api-Key", "X-Forwarded-For"} {
				if v := h.Get(k); v != "" {
					t.Errorf("the provider got the run's %s %q", k, v)
				}
			}
		})
	}
}

// TestRelayTakesOnlyTheRunsRequests: the relay answers only its own run,
// and sends only what a turn needs, however the path is spelled.
func TestRelayTakesOnlyTheRunsRequests(t *testing.T) {
	rt := newRelayTest(t, func(_ http.ResponseWriter, r *http.Request) { t.Errorf("the provider got %s %s", r.Method, r.URL) })
	rt.signIn(relayKey(""))
	run, other := rt.run(t.Context()), rt.run(t.Context())
	if run.bearer == other.bearer {
		t.Fatal("two runs have one placeholder")
	}
	for _, bearer := range []string{"", other.bearer, run.bearer + "x", "sk-guess"} {
		if status, _ := (&relayRun{t: t, relay: run.relay, bearer: bearer}).do(http.MethodPost, "/v1/responses", "{}"); status != http.StatusUnauthorized {
			t.Errorf("a request with %q: %d", bearer, status)
		}
	}
	for _, c := range []struct{ method, path string }{
		{"GET", "/"}, {"GET", "/v1/files"}, {"POST", "/v1/files"}, {"POST", "/v1/images/generations"}, {"GET", "/v1/organization/admin_api_keys"},
		{"DELETE", "/v1/responses"}, {"PUT", "/v1/responses"}, {"POST", "/v1/models"}, {"GET", "/v1/responses/resp_1"},
		{"POST", "/v1/responses/"}, {"POST", "//v1/responses"}, {"POST", "/v1/files/../responses"}, {"POST", "/v1/responses%2f..%2ffiles"}, {"POST", "/v1/%72esponses"}, {"POST", "/v1/responses;a"},
		{"POST", "/backend-api/codex/responses"}, {"GET", "/backend-api/wham/accounts/check"},
	} {
		if status, _ := run.do(c.method, c.path, "{}"); status != http.StatusForbidden {
			t.Errorf("%s %s: %d", c.method, c.path, status)
		}
	}
	for _, c := range []struct{ method, to string }{{"GET", "h2c"}, {"POST", "websocket"}, {"GET", "tcp"}} {
		if status, _ := run.do(c.method, "/v1/responses", "", "Connection", "Upgrade", "Upgrade", c.to); status != http.StatusForbidden {
			t.Errorf("%s upgraded to %s: %d", c.method, c.to, status)
		}
	}
	// What Codex asks for on every turn and does without isn't logged.
	before := rt.logged.String()
	if status, _ := run.do("GET", "/backend-api/ps/plugins/list", ""); status != http.StatusForbidden || rt.logged.String() != before {
		t.Errorf("the plugins: %d, logged %s", status, strings.TrimPrefix(rt.logged.String(), before))
	}
	// The run chooses what it asks: the log says so much and no more.
	for i := range 100 {
		run.do("GET", fmt.Sprintf("/%d", i), "")
	}
	if n := strings.Count(rt.logged.String(), "\n"); n == 0 || n > 2*maxRelayNotes {
		t.Errorf("%d lines logged", n)
	}
}

// TestRelayHidesHowTheProviderFails: an answer that quotes the sign-in, as
// OpenAI's to a key it refuses does, an answer that leads elsewhere and one
// that never comes give the run a reason and nothing of the sign-in.
func TestRelayHidesHowTheProviderFails(t *testing.T) {
	var elsewhere int
	rt := newRelayTest(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.RawQuery {
		case "refused":
			w.Header().Set("Www-Authenticate", relaySecret)
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"message":"Incorrect API key provided: sk-`+relaySecret+`"}}`)
		case "redirect":
			http.Redirect(w, r, "https://elsewhere.example/v1/responses", http.StatusTemporaryRedirect)
		case "limited":
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, "slow down")
		case "dropped":
			panic(http.ErrAbortHandler)
		}
		if r.Host == "elsewhere.example" {
			elsewhere++
		}
	})
	rt.signIn(relayKey(""))
	run := rt.run(t.Context())
	for _, c := range []struct {
		query  string
		status int
		says   string
	}{
		{"refused", http.StatusForbidden, "sign it in again"},
		{"redirect", http.StatusTemporaryRedirect, ""},
		{"limited", http.StatusTooManyRequests, "slow down"},
		{"dropped", http.StatusBadGateway, "couldn't get an answer from api.openai.com"},
	} {
		if status, body := run.do(http.MethodPost, "/v1/responses?"+c.query, "{}"); status != c.status || !strings.Contains(body, c.says) {
			t.Errorf("%s: %d %s", c.query, status, body)
		}
	}
	if elsewhere != 0 {
		t.Error("the relay followed a redirect")
	}
	if !strings.Contains(rt.logged.String(), "sign the agent in again") {
		t.Errorf("the log doesn't say the sign-in was refused:\n%s", rt.logged)
	}
}

// TestRelayStreams: the run gets each part of an answer as it comes; a
// request the run gives up ends at the provider; and the end of the run ends
// what is under way, a WebSocket too, and the placeholder with it.
func TestRelayStreams(t *testing.T) {
	ended := make(chan string, 4)
	rt := newRelayTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" {
			websocket.Server{Handler: func(c *websocket.Conn) {
				io.Copy(c, c)
				ended <- "WebSocket"
			}}.ServeHTTP(w, r)
			return
		}
		io.WriteString(w, "data: 1\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		ended <- "stream"
	})
	rt.signIn(relayKey(""))
	wait := func(what string) {
		t.Helper()
		select {
		case got := <-ended:
			if got != what {
				t.Errorf("%s ended, not %s", got, what)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the %s went on at the provider", what)
		}
	}
	stream := func(ctx context.Context, run *relayRun) *bufio.Reader {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+run.relay.addrs[0]+"/v1/responses", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+run.bearer)
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		b := bufio.NewReader(resp.Body)
		if line, err := b.ReadString('\n'); err != nil || line != "data: 1\n" {
			t.Fatalf("%q, %v", line, err)
		}
		return b
	}

	run := rt.run(t.Context())
	ctx, giveUp := context.WithCancel(t.Context())
	stream(ctx, run)
	giveUp()
	wait("stream")

	for _, end := range []string{"closed", "cancelled"} {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		run := rt.run(ctx)
		stop := run.relay.close
		if end == "cancelled" {
			stop = cancel
		}
		rest := stream(t.Context(), run)
		conf, _ := websocket.NewConfig("ws://"+run.relay.addrs[0]+"/v1/responses", "http://127.0.0.1")
		conf.Header.Set("Authorization", "Bearer "+run.bearer)
		ws, err := conf.DialContext(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer ws.Close()
		var echo string
		if websocket.Message.Send(ws, "hello") != nil || websocket.Message.Receive(ws, &echo) != nil || echo != "hello" {
			t.Errorf("the WebSocket answered %q", echo)
		}
		stop()
		got := []string{<-ended, <-ended}
		slices.Sort(got)
		if !slices.Equal(got, []string{"WebSocket", "stream"}) {
			t.Errorf("%s: %q ended", end, got)
		}
		if _, err := rest.ReadString('\n'); err == nil {
			t.Errorf("%s: the stream went on", end)
		}
		if websocket.Message.Receive(ws, &echo) == nil {
			t.Errorf("%s: the WebSocket went on", end)
		}
		if status, _ := run.do(http.MethodPost, "/v1/responses", "{}"); status != 0 {
			t.Errorf("%s: the relay still answers: %d", end, status)
		}
	}
}

// TestRelayAnswersBeforeTheRequestEnds: a provider that answers before it has
// the whole request still gets the rest of it, and the run its whole answer.
func TestRelayAnswersBeforeTheRequestEnds(t *testing.T) {
	rt := newRelayTest(t, func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		io.Copy(w, r.Body)
	})
	rt.signIn(relayKey(""))
	run := rt.run(t.Context())
	body, rest := io.Pipe()
	req, _ := http.NewRequest(http.MethodPost, "http://"+run.relay.addrs[0]+"/v1/responses", body)
	req.Header.Set("Authorization", "Bearer "+run.bearer)
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	go func() {
		io.WriteString(rest, "the rest")
		rest.Close()
	}()
	if b, err := io.ReadAll(resp.Body); err != nil || string(b) != "the rest" {
		t.Errorf("answered %q, %v", b, err)
	}
}

// TestRelayUsesTheCurrentSignIn (rules I2, I6): a request goes with the
// sign-in as it is when it is made, so a renewal, and the same user signing in
// again, hold at once, for every run.
func TestRelayUsesTheCurrentSignIn(t *testing.T) {
	rt := newRelayTest(t, func(w http.ResponseWriter, r *http.Request) {
		// What tells the sign-ins apart, without the secret.
		io.WriteString(w, strings.ReplaceAll(r.Header.Get("Authorization"), relaySecret, ""))
	})
	valid := func(left time.Duration) (string, string) { return relayChatGPT("acct-1", time.Now().Add(left)) }
	first, access := valid(24 * time.Hour)
	rt.signIn(first)
	runs := []*relayRun{rt.run(t.Context()), rt.run(t.Context())}
	all := func(want int, says string) {
		t.Helper()
		says = strings.ReplaceAll(says, relaySecret, "")
		var wg sync.WaitGroup
		for _, run := range runs {
			for range 4 {
				wg.Go(func() {
					if status, body := run.do(http.MethodPost, "/backend-api/codex/responses", "{}"); status != want || !strings.HasSuffix(body, says) {
						t.Errorf("%d %s, want %d %s", status, body, want, says)
					}
				})
			}
		}
		wg.Wait()
	}
	all(http.StatusOK, access)
	again, access := valid(25 * time.Hour)
	write(t, filepath.Join(codexSignInDir(rt.profile), "auth.json"), again)
	all(http.StatusOK, access)

	// About to expire: used until it is renewed, once.
	_, later := valid(26 * time.Hour)
	o := newOpenAITokens(t, renewed("", later, relaySecret+"-next"))
	soon, access := valid(5 * time.Minute)
	rt.signIn(soon)
	runs[0].do(http.MethodPost, "/backend-api/codex/responses", "{}")
	settleCodexRenewals(rt.profile)
	all(http.StatusOK, later)
	if n := o.calls.Load(); n != 1 {
		t.Errorf("renewed %d times", n)
	}
	// A renewal OpenAI refuses leaves one that still works in use, and only
	// that one.
	newOpenAITokens(t, func(w http.ResponseWriter, _ map[string]string) { w.WriteHeader(http.StatusBadRequest) })
	rt.signIn(soon)
	all(http.StatusOK, access)
	settleCodexRenewals(rt.profile)
	all(http.StatusOK, access)
	gone, _ := valid(-time.Minute)
	rt.signIn(gone)
	all(http.StatusForbidden, `"}}`)
	for _, run := range runs {
		if cause := context.Cause(run.turn); cause != nil {
			t.Errorf("a turn of the same account ended: %v", cause)
		}
	}
}

// TestRelayEndsWithTheAccount: once the agent has another account, or none,
// its turns end with all they have under way, also when they ask for nothing
// more, and stay ended. Another sign-in of the same user ends nothing.
func TestRelayEndsWithTheAccount(t *testing.T) {
	until := time.Now().Add(24 * time.Hour)
	mine, _ := relayChatGPT("acct-1", until)
	renewedLater, _ := relayChatGPT("acct-1", until.Add(time.Hour))
	workspace, _ := relayChatGPT("acct-2", until)
	colleague := string(codexAuthJSON(codexIDToken("user-2", "acct-1"), testJWT(map[string]any{"exp": until.Unix()})+relaySecret, relaySecret, "acct-1", nil))
	nobody := string(codexAuthJSON(testJWT(map[string]any{"email": "a@example.com"}), testJWT(map[string]any{"exp": until.Unix()})+relaySecret, relaySecret, "acct-1", nil))
	for _, c := range []struct {
		name, was, then string
		// inFolder: the owner's codex login, which nobody has taken in yet.
		inFolder, asks, ends bool
	}{
		{name: "a colleague in the same workspace", was: mine, then: colleague, inFolder: true, ends: true},
		{name: "a colleague, at the next request", was: mine, then: colleague, inFolder: true, asks: true, ends: true},
		{name: "another workspace of the user's", was: mine, then: workspace, inFolder: true, ends: true},
		{name: "an API key", was: mine, then: relayKey(""), inFolder: true, ends: true},
		{name: "another API key", was: relayKey("-1"), then: relayKey("-2"), inFolder: true, ends: true},
		{name: "a sign-in of nobody's", was: mine, then: nobody, ends: true},
		{name: "signed out", was: mine, ends: true},
		{name: "not a sign-in", was: mine, then: "{", ends: true},
		{name: "renewed", was: mine, then: renewedLater},
		{name: "the same user again", was: mine, then: renewedLater, inFolder: true},
		{name: "the same key again", was: relayKey("-1"), then: `{"OPENAI_API_KEY":"sk-` + relaySecret + `-1"}`, inFolder: true},
		{name: "still being written", was: mine, then: `{"tokens":`, inFolder: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ended := make(chan string, 2)
			rt := newRelayTest(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Upgrade") != "" {
					websocket.Server{Handler: func(c *websocket.Conn) {
						io.Copy(c, c)
						ended <- "WebSocket"
					}}.ServeHTTP(w, r)
					return
				}
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				ended <- "stream"
			})
			rt.signIn(c.was)
			run := rt.run(t.Context())
			path := "/v1/responses"
			if c.was == mine {
				path = "/backend-api/codex/responses"
			}
			req, _ := http.NewRequest(http.MethodPost, "http://"+run.relay.addrs[0]+path, strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+run.bearer)
			resp, err := http.DefaultTransport.RoundTrip(req)
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatal(resp, err)
			}
			defer resp.Body.Close()
			conf, _ := websocket.NewConfig("ws://"+run.relay.addrs[0]+path, "http://127.0.0.1")
			conf.Header.Set("Authorization", "Bearer "+run.bearer)
			ws, err := conf.DialContext(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()

			to := rt.profile
			if c.inFolder {
				to = codexSignInDir(rt.profile)
			}
			if c.then == "" {
				os.Remove(filepath.Join(to, "auth.json"))
			} else {
				write(t, filepath.Join(to, "auth.json"), c.then)
			}
			if c.asks {
				if status, body := run.do(http.MethodPost, path, "{}"); status == http.StatusOK {
					t.Errorf("the request went out: %s", body)
				}
			}
			if !c.ends {
				select {
				case what := <-ended:
					t.Errorf("the %s ended", what)
				case <-run.turn.Done():
					t.Error(context.Cause(run.turn))
				case <-time.After(relayWatch + relayWatch/2):
				}
				return
			}
			for range 2 {
				select {
				case <-ended:
				case <-time.After(10 * relayWatch):
					t.Fatal("a request went on at the provider")
				}
			}
			if cause := context.Cause(run.turn); cause != errAccountChanged {
				t.Errorf("the turn: %v", cause)
			}
			// For good, though the account comes back.
			rt.signIn(c.was)
			os.RemoveAll(codexSignInDir(rt.profile))
			if status, _ := run.do(http.MethodPost, path, "{}"); status != 0 {
				t.Errorf("the relay still answers: %d", status)
			}
		})
	}
}

// TestRelayFollowsTheWorkspace: the requests of a ChatGPT workspace go to
// the backend and region ChatGPT names for it, only ever one of ChatGPT's,
// and Codex is told of that workspace alone, with an address it takes. A turn
// for which ChatGPT names none doesn't start.
func TestRelayFollowsTheWorkspace(t *testing.T) {
	was := relayLookupPauses
	relayLookupPauses = []time.Duration{0, 0}
	t.Cleanup(func() { relayLookupPauses = was })
	var host, region string
	rt := newRelayTest(t, func(_ http.ResponseWriter, r *http.Request) {
		host, region = r.Host, r.Header.Get(accountRoutingHeader)
	})
	auth, access := relayChatGPT("acct-1", time.Now().Add(24*time.Hour))
	rt.signIn(auth)
	answer := func(accounts string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Host != "chatgpt.com" || r.Header.Get("Authorization") != "Bearer "+access || r.Header.Get("Chatgpt-Account-Id") != "acct-1" {
				t.Errorf("asked %s with %v", r.Host, r.Header)
			}
			io.WriteString(w, `{"accounts":`+accounts+`,"default_account_id":"acct-2"}`)
		}
	}
	mine := func(origin, region string) string {
		return fmt.Sprintf(`{"id":"acct-1","name":"Work","workspace_backend_origin":%s,"account_routing_override":%s}`, origin, region)
	}
	const any, own = `"NO_CONSTRAINT"`, `"https://chatgpt.com"`
	const told = `{"accounts":[{"id":"acct-1","workspace_backend_origin":"https://chatgpt.com","account_routing_override":"NO_CONSTRAINT"}]}`
	for _, c := range []struct{ name, accounts, host, region string }{
		{"anywhere", `[` + mine(any, any) + `]`, "chatgpt.com", ""},
		{"ChatGPT's own", `[` + mine(own, `"us"`) + `]`, "chatgpt.com", "us"},
		{"another backend", `[{"id":"acct-2"},` + mine(`"https://eu.chatgpt.com"`, `"us_cr"`) + `]`, "eu.chatgpt.com", "us_cr"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rt.lookup = answer(c.accounts)
			run := rt.run(t.Context())
			// No request need have asked for the workspace first, and what
			// the run sends as its region doesn't count.
			if status, body := run.do(http.MethodPost, "/backend-api/codex/responses", "{}", accountRoutingHeader, "mars"); status != http.StatusOK {
				t.Fatalf("%d %s", status, body)
			}
			if host != c.host || region != c.region {
				t.Errorf("the request went to %s, region %q", host, region)
			}
			rt.lookup = func(http.ResponseWriter, *http.Request) { t.Error("the run's own question went out") }
			if status, body := run.do(http.MethodGet, "/backend-api/wham/accounts/check", ""); status != http.StatusOK || body != told {
				t.Errorf("Codex was told %d %s", status, body)
			}
		})
	}

	asked := 0
	fails := func(status int, times int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if asked++; asked <= times {
				w.WriteHeader(status)
				io.WriteString(w, relaySecret)
				return
			}
			answer(`[`+mine(any, any)+`]`)(w, r)
		}
	}
	const unknown = "which backend and region"
	for _, c := range []struct {
		name   string
		lookup http.HandlerFunc
		says   string // the error, "" for none
		asked  int
	}{
		{"an older answer", answer(`{"acct-1":{"account":{"account_id":"acct-1"}}}`), unknown, 0},
		{"no answer", answer(`null`), unknown, 0},
		{"not among them", answer(`[{"id":"acct-2","name":"Private"}]`), unknown, 0},
		{"there twice", answer(`[` + mine(any, any) + `,` + mine(own, `"us"`) + `]`), unknown, 0},
		{"no backend", answer(`[` + mine(`null`, `"us"`) + `]`), unknown, 0},
		{"an empty backend", answer(`[` + mine(`""`, `"us"`) + `]`), unknown, 0},
		{"no region", answer(`[` + mine(any, `null`) + `]`), unknown, 0},
		{"an empty region", answer(`[` + mine(any, `""`) + `]`), unknown, 0},
		{"an unknown region", answer(`[` + mine(own, `"moon"`) + `]`), unknown, 0},
		{"someone else's", answer(`[` + mine(`"https://chatgpt.com.example"`, any) + `]`), unknown, 0},
		{"in the clear", answer(`[` + mine(`"http://chatgpt.com"`, any) + `]`), unknown, 0},
		{"with a port", answer(`[` + mine(`"https://chatgpt.com:8443"`, any) + `]`), unknown, 0},
		{"not JSON", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "<html>") }, unknown, 0},
		{"a redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://elsewhere.example", http.StatusFound)
		}, unknown, 0},
		{"refused", fails(http.StatusUnauthorized, 9), "sign it in again", 1},
		{"forbidden", fails(http.StatusForbidden, 9), unknown, 1},
		{"down", fails(http.StatusServiceUnavailable, 9), unknown, 3},
		{"down for a moment", fails(http.StatusServiceUnavailable, 2), "", 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			asked, rt.lookup = 0, c.lookup
			r, err := openRelay(t.Context(), codexRelay, rt.profile, "run", rt.to, func(error) {})
			if err == nil {
				r.close()
			}
			if c.says == "" && err != nil || c.says != "" && (err == nil || !strings.Contains(err.Error(), c.says) || strings.Contains(err.Error(), relaySecret)) {
				t.Errorf("the turn: %v", err)
			}
			if asked != c.asked {
				t.Errorf("asked %d times", asked)
			}
		})
	}
}

// TestRelayNeedsASignIn: a turn of an agent whose sign-in the relay can't
// use is refused before it starts, with what its owner can do.
func TestRelayNeedsASignIn(t *testing.T) {
	rt := newRelayTest(t, func(_ http.ResponseWriter, r *http.Request) { t.Errorf("the provider got %s", r.URL) })
	newOpenAITokens(t, func(w http.ResponseWriter, _ map[string]string) { w.WriteHeader(http.StatusBadRequest) })
	expired, _ := relayChatGPT("acct-1", time.Now().Add(-time.Minute))
	for name, auth := range map[string]string{
		"none":                  "",
		"not JSON":              "{",
		"empty":                 "{}",
		"an empty key":          `{"auth_mode":"apikey","OPENAI_API_KEY":""}`,
		"an access token":       `{"personal_access_token":"` + relaySecret + `"}`,
		"Bedrock":               `{"auth_mode":"bedrockApiKey","OPENAI_API_KEY":"` + relaySecret + `"}`,
		"tokens of no one":      `{"auth_mode":"chatgpt","tokens":{"id_token":"` + testJWT(nil) + `","access_token":"` + codexAccess(time.Now().Add(time.Hour)) + `"}}`,
		"expired":               expired,
		"tokens of a workspace": `{"auth_mode":"chatgpt","tokens":{"id_token":"` + testJWT(nil) + `","access_token":"` + codexAccess(time.Now().Add(time.Hour)) + `","account_id":"acct-1"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			os.RemoveAll(rt.profile)
			if auth != "" {
				rt.signIn(auth)
			}
			r, err := openRelay(t.Context(), codexRelay, rt.profile, "run", rt.to, func(error) {})
			if err == nil {
				r.close()
				t.Fatal("the run started")
			}
			if strings.Contains(err.Error(), relaySecret) || !strings.Contains(err.Error(), "sign") {
				t.Errorf("the error %q", err)
			}
		})
	}
}

// TestRelayGoesThroughTheNodesProxy: the relay takes the proxy the node's
// environment named for the provider as its egress started, honours its
// exemptions, checks the provider's certificate, and refuses a proxy setting
// it can't read without showing it.
func TestRelayGoesThroughTheNodesProxy(t *testing.T) {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
	proxyOf := func(egress *nodeEgress, host string) string {
		t.Helper()
		tr, err := egress.relayTransport()
		if err != nil {
			t.Fatal(err)
		}
		if tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify {
			t.Error("the relay checks no certificate")
		}
		u, err := tr.Proxy(&http.Request{URL: &url.URL{Scheme: "https", Host: host}})
		if err != nil {
			t.Fatal(err)
		}
		if u == nil {
			return ""
		}
		return u.Host
	}
	without := testEgress(t)
	if got := proxyOf(without, "api.openai.com"); got != "" {
		t.Errorf("a proxy with none set: %s", got)
	}
	t.Setenv("https_proxy", "proxy.example:3128")
	t.Setenv("no_proxy", "chatgpt.com")
	with := testEgress(t)
	if a, b := proxyOf(with, "api.openai.com"), proxyOf(with, "chatgpt.com"); a != "proxy.example:3128" || b != "" {
		t.Errorf("proxies %q and %q", a, b)
	}
	if got := proxyOf(without, "api.openai.com"); got != "" {
		t.Errorf("the relay took a proxy set after the node started: %s", got)
	}
	t.Setenv("https_proxy", "http://user:"+relaySecret+"@[bad")
	if _, err := testEgress(t).relayTransport(); err == nil || strings.Contains(err.Error(), relaySecret) || !strings.Contains(err.Error(), "https_proxy") {
		t.Errorf("a bad proxy: %v", err)
	}

	// A provider with a certificate of its own making.
	rt := newRelayTest(t, func(http.ResponseWriter, *http.Request) { t.Error("the relay trusted anyone's certificate") })
	to := rt.to
	rt.to = func() (*http.Transport, error) {
		tr, err := to()
		tr.TLSClientConfig = &tls.Config{ServerName: "example.com"}
		return tr, err
	}
	rt.signIn(relayKey(""))
	if status, body := rt.run(t.Context()).do(http.MethodPost, "/v1/responses", "{}"); status != http.StatusBadGateway {
		t.Errorf("%d %s", status, body)
	}
}

// TestCodexPlaceholder: the run's auth.json has the shape of the agent's
// sign-in, names its workspace, outlasts the turn, and can renew nothing.
func TestCodexPlaceholder(t *testing.T) {
	until := time.Now().Add(time.Hour)
	in, err := codexChatGPTSignIn(&codexTokens{
		IDToken: testJWT(map[string]any{"email": "owner@example.com", "https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "acct-0", "chatgpt_plan_type": "pro", "chatgpt_user_id": "user-1", "chatgpt_account_is_fedramp": true}}),
		AccessToken: codexAccess(until), RefreshToken: "refresh", AccountID: "acct-1"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := in.placeholder("random", until)
	if err != nil {
		t.Fatal(err)
	}
	bearer, files := p.credential, p.files
	m, tokens := readAuth(t, files["auth.json"])
	if m["auth_mode"] != "chatgpt" || tokens["access_token"] != bearer || tokens["id_token"] != bearer || tokens["refresh_token"] != "" || tokens["account_id"] != "acct-1" {
		t.Errorf("auth.json %s", files["auth.json"])
	}
	got, err := unverifiedClaims(bearer)
	if err != nil || got.Auth.AccountID != "acct-1" || got.Auth.PlanType != "pro" || !got.Auth.FedRAMP || time.Unix(got.ExpiresAt, 0).Before(until.Add(time.Hour)) {
		t.Errorf("claims %+v, %v", got, err)
	}
}

// claudeProvider is Anthropic's API for one sign-in, answering with model.
type claudeProvider struct {
	t      *testing.T
	model  http.Handler
	signIn string

	mu  sync.Mutex
	got []string
}

func (p *claudeProvider) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.got)
}

func (p *claudeProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.got = append(p.got, r.Method+" "+r.Host+r.URL.String())
	p.mu.Unlock()
	key, bearer := p.signIn, ""
	if !isClaudeKey(p.signIn) {
		key, bearer = "", "Bearer "+p.signIn
	}
	if r.Header.Get("X-Api-Key") != key || r.Header.Get("Authorization") != bearer {
		p.t.Errorf("%s %s came without the agent's sign-in", r.Method, r.URL)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	// Anthropic takes a long-lived token only with this one.
	if bearer != "" && !strings.Contains(r.Header.Get("Anthropic-Beta"), "oauth-") {
		p.t.Errorf("%s %s came with a token and no beta for it: %v", r.Method, r.URL, r.Header)
	}
	p.model.ServeHTTP(w, r)
}

// TestClaudeRelay: a Claude Code run's requests go out with the agent's API
// key or token, whichever it has, in the header of its kind and no other;
// only a turn's do; and another sign-in, or none, ends the turn, also when it
// asks for nothing more, while the same one saved again doesn't.
func TestClaudeRelay(t *testing.T) {
	var got http.Header
	rt := newRelayTest(t, func(_ http.ResponseWriter, r *http.Request) {
		if r.Host != "api.anthropic.com" {
			t.Errorf("a request to %s", r.Host)
		}
		got = r.Header
	})
	signIn := func(s string) {
		t.Helper()
		if err := writeToken(rt.profile, claudeToken, s); err != nil {
			t.Fatal(err)
		}
	}
	key, token := "sk-ant-api03-"+relaySecret, "sk-ant-oat01-"+relaySecret
	for _, c := range []struct{ signIn, other, variable, keyHeader, bearer string }{
		{key, token, "ANTHROPIC_API_KEY=sk-ant-api03-", key, ""},
		{token, key, "CLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat01-", "", "Bearer " + token},
	} {
		signIn(c.signIn)
		run := rt.runWith(t.Context(), claudeRelay)
		if env := run.relay.placeholder.env; len(env) != 1 || env[0] != strings.TrimSuffix(c.variable, "-")+"-"+strings.TrimPrefix(run.bearer, c.variable[strings.Index(c.variable, "=")+1:]) {
			t.Errorf("the run's variables %q", env)
		}
		asKey := []string{"Authorization", "", "X-Api-Key", run.bearer}
		for _, path := range []string{"/v1/messages?beta=true", "/v1/messages/count_tokens"} {
			for _, header := range [][]string{nil, asKey} {
				got = nil
				status, body := run.do(http.MethodPost, path, "{}", append([]string{"Anthropic-Beta", "oauth-2025-04-20,x"}, header...)...)
				if status != http.StatusOK || got.Get("X-Api-Key") != c.keyHeader || got.Get("Authorization") != c.bearer || got.Get("Anthropic-Beta") != "oauth-2025-04-20,x" {
					t.Errorf("%s: %d %s, sent %v", path, status, body, got)
				}
			}
		}
		if status, _ := run.do(http.MethodPost, "/v1/messages", "{}", "Authorization", "", "X-Api-Key", c.signIn[:13]+"guess"); status != http.StatusUnauthorized {
			t.Errorf("a guessed key: %d", status)
		}
		for _, path := range []string{"/v1/files", "/v1/messages/batches", "/api/oauth/claude_cli/create_api_key", "/v1/organizations/me", "/v1/oauth/token"} {
			if status, _ := run.do(http.MethodPost, path, "{}"); status != http.StatusForbidden {
				t.Errorf("%s: %d", path, status)
			}
		}
		signIn(c.signIn)
		if status, _ := run.do(http.MethodPost, "/v1/messages", "{}"); status != http.StatusOK {
			t.Errorf("the same sign-in saved again: %d", status)
		}
		for name, change := range map[string]func(){
			"a new one of the kind": func() { signIn(c.signIn + "-new") },
			"one of the other kind": func() { signIn(c.other) },
			"none":                  func() { os.Remove(tokenPath(rt.profile, claudeToken)) },
			"not one":               func() { write(t, tokenPath(rt.profile, claudeToken), "a\nb\n") },
		} {
			signIn(c.signIn)
			run := rt.runWith(t.Context(), claudeRelay)
			change()
			select {
			case <-run.turn.Done():
			case <-time.After(10 * relayWatch):
			}
			if cause := context.Cause(run.turn); cause != errAccountChanged {
				t.Errorf("%s: the turn: %v", name, cause)
			}
			got = nil
			if status, _ := run.do(http.MethodPost, "/v1/messages", "{}"); status != 0 || got != nil {
				t.Errorf("%s: the relay still answers: %d", name, status)
			}
		}
	}
	os.Remove(tokenPath(rt.profile, claudeToken))
	if _, err := openRelay(t.Context(), claudeRelay, rt.profile, "run", rt.to, func(error) {}); !errors.Is(err, errNoToken) {
		t.Errorf("a run without a sign-in: %v", err)
	}
}

// TestRelayTrustsExtraCertificates: a certificate NODE_EXTRA_CA_CERTS adds,
// as for a proxy that reads TLS, is trusted beside the system's; a file the
// node can't use stops the agent as it starts, naming the variable.
func TestRelayTrustsExtraCertificates(t *testing.T) {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy"} {
		t.Setenv(k, "")
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "extra.pem")
	write(t, file, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	get := func(egress *nodeEgress) error {
		t.Helper()
		tr, err := egress.relayTransport()
		if err != nil {
			t.Fatal(err)
		}
		defer tr.CloseIdleConnections()
		resp, err := (&http.Client{Transport: tr}).Get(srv.URL)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	t.Setenv("NODE_EXTRA_CA_CERTS", "")
	if get(testEgress(t)) == nil {
		t.Error("trusted a certificate nobody named")
	}
	t.Setenv("NODE_EXTRA_CA_CERTS", file)
	if err := get(testEgress(t)); err != nil {
		t.Error(err)
	}
	write(t, file, "no certificate")
	for _, bad := range []string{file, file + ".gone"} {
		t.Setenv("NODE_EXTRA_CA_CERTS", bad)
		if _, err := testEgress(t).proxy(); err == nil || !strings.Contains(err.Error(), "NODE_EXTRA_CA_CERTS") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestCodexRelays(t *testing.T) {
	for version, want := range map[string]bool{
		"codex-cli 0.114.0\n": false, "codex-cli 0.99.1": false, "codex-cli 0.115.0": true, "codex-cli 0.163.0-alpha.1": true, "codex-cli 1.0.0": true,
		"codex-cli dev": true, "": true,
	} {
		if got := codexRelays(version); got != want {
			t.Errorf("%q: %v", version, got)
		}
	}
}
