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
		// As ChatGPT answers for a workspace bound to no region.
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"accounts":[{"id":%q,"workspace_backend_origin":"NO_CONSTRAINT","account_routing_override":"NO_CONSTRAINT"}]}`, p.account)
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
	rt := &relayTest{t: t, profile: filepath.Join(t.TempDir(), "profile"), to: relayTo(t, provider), logged: &lockedBuffer{}}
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
}

func (rt *relayTest) run(ctx context.Context) *relayRun {
	rt.t.Helper()
	return rt.runWith(ctx, codexRelay)
}

func (rt *relayTest) runWith(ctx context.Context, spec *relaySpec) *relayRun {
	rt.t.Helper()
	r, err := openRelay(ctx, spec, rt.profile, "run", rt.to)
	if err != nil {
		rt.t.Fatal(err)
	}
	rt.t.Cleanup(r.close)
	if all := fmt.Sprintf("%s %q", r.placeholder.files["auth.json"], r.placeholder.env); strings.Contains(all, relaySecret) {
		rt.t.Errorf("the run's sign-in holds the agent's: %s", all)
	}
	return &relayRun{t: rt.t, relay: r, bearer: r.placeholder.credential}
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

// TestRelayUsesTheCurrentSignIn (rules I2, I6): a request goes with the
// sign-in as it is when it is made, so an owner's new one and a renewal hold
// at once, for every run; one with another account, or none, ends the run's
// requests rather than mix two.
func TestRelayUsesTheCurrentSignIn(t *testing.T) {
	rt := newRelayTest(t, func(w http.ResponseWriter, r *http.Request) {
		// What tells the sign-ins apart, without the secret.
		io.WriteString(w, strings.ReplaceAll(r.Header.Get("Authorization"), relaySecret, ""))
	})
	rt.signIn(relayKey("-old"))
	runs := []*relayRun{rt.run(t.Context()), rt.run(t.Context())}
	all := func(path string, want int, says string) {
		t.Helper()
		var wg sync.WaitGroup
		for _, run := range runs {
			for range 4 {
				wg.Go(func() {
					if status, body := run.do(http.MethodPost, path, "{}"); status != want || !strings.HasSuffix(body, says) {
						t.Errorf("%d %s, want %d %s", status, body, want, says)
					}
				})
			}
		}
		wg.Wait()
	}
	const refused = `"}}`
	all("/v1/responses", http.StatusOK, "-old")
	write(t, filepath.Join(codexSignInDir(rt.profile), "auth.json"), relayKey("-new"))
	all("/v1/responses", http.StatusOK, "-new")
	first, access := relayChatGPT("acct-1", time.Now().Add(5*time.Minute))
	rt.signIn(first)
	all("/v1/responses", http.StatusForbidden, refused)

	// About to expire: renewed once, before the run and not again.
	_, later := relayChatGPT("acct-1", time.Now().Add(24*time.Hour))
	o := newOpenAITokens(t, renewed("", later, relaySecret+"-next"))
	runs = []*relayRun{rt.run(t.Context()), rt.run(t.Context())}
	all("/backend-api/codex/responses", http.StatusOK, strings.ReplaceAll(later, relaySecret, ""))
	if n := o.calls.Load(); n != 1 {
		t.Errorf("renewed %d times", n)
	}
	// It comes to expire while the runs go on: renewed for their next
	// request. A renewal OpenAI refuses leaves one that still works in use.
	rt.signIn(first)
	all("/backend-api/codex/responses", http.StatusOK, strings.ReplaceAll(later, relaySecret, ""))
	if n := o.calls.Load(); n != 2 {
		t.Errorf("renewed %d times", n)
	}
	newOpenAITokens(t, func(w http.ResponseWriter, _ map[string]string) { w.WriteHeader(http.StatusBadRequest) })
	rt.signIn(first)
	all("/backend-api/codex/responses", http.StatusOK, strings.ReplaceAll(access, relaySecret, ""))
	gone, _ := relayChatGPT("acct-1", time.Now().Add(-time.Minute))
	rt.signIn(gone)
	all("/backend-api/codex/responses", http.StatusForbidden, refused)

	other, _ := relayChatGPT("acct-2", time.Now().Add(24*time.Hour))
	rt.signIn(other)
	all("/backend-api/codex/responses", http.StatusForbidden, refused)
	os.Remove(filepath.Join(rt.profile, "auth.json"))
	all("/backend-api/codex/responses", http.StatusForbidden, refused)
}

// TestRelayFollowsTheWorkspace: the requests of a ChatGPT workspace go to
// the backend and region ChatGPT names for it, only ever one of ChatGPT's,
// and Codex is told of that workspace alone, with an address it takes.
func TestRelayFollowsTheWorkspace(t *testing.T) {
	accounts := ""
	var host, region string
	rt := newRelayTest(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/accounts/check") {
			io.WriteString(w, accounts)
			return
		}
		host, region = r.Host, r.Header.Get(accountRoutingHeader)
	})
	auth, _ := relayChatGPT("acct-1", time.Now().Add(24*time.Hour))
	rt.signIn(auth)
	const told = `{"accounts":[{"id":"acct-1","workspace_backend_origin":"https://chatgpt.com","account_routing_override":"NO_CONSTRAINT"}]}`
	const mine = `{"id":"acct-1","name":"Work","workspace_backend_origin":%q,"account_routing_override":%q}`
	for _, c := range []struct {
		name, accounts, told, host, region string
	}{
		{"anywhere", `[` + fmt.Sprintf(mine, "NO_CONSTRAINT", "NO_CONSTRAINT") + `]`, told, "chatgpt.com", ""},
		{"ChatGPT's own", `[` + fmt.Sprintf(mine, "https://chatgpt.com", "us") + `]`, told, "chatgpt.com", "us"},
		{"another backend", `[{"id":"acct-2"},` + fmt.Sprintf(mine, "https://eu.chatgpt.com", "us_cr") + `]`, told, "eu.chatgpt.com", "us_cr"},
		{"an older answer", `{"acct-1":{"account":{"account_id":"acct-1"}}}`, told, "chatgpt.com", ""},
		{"not among them", `[{"id":"acct-2","name":"Private"}]`, `{"accounts":[]}`, "chatgpt.com", ""},
		{"someone else's", `[` + fmt.Sprintf(mine, "https://chatgpt.com.example", "us") + `]`, "", "chatgpt.com", ""},
		{"in the clear", `[` + fmt.Sprintf(mine, "http://chatgpt.com", "us") + `]`, "", "chatgpt.com", ""},
		{"with a port", `[` + fmt.Sprintf(mine, "https://chatgpt.com:8443", "us") + `]`, "", "chatgpt.com", ""},
		{"an unknown region", `[` + fmt.Sprintf(mine, "https://chatgpt.com", "moon") + `]`, "", "chatgpt.com", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			accounts = `{"accounts":` + c.accounts + `,"default_account_id":"acct-2"}`
			run := rt.run(t.Context())
			status, body := run.do(http.MethodGet, "/backend-api/wham/accounts/check", "", "Accept-Encoding", "gzip")
			if c.told == "" {
				if status != http.StatusBadGateway {
					t.Errorf("%d %s", status, body)
				}
			} else if status != http.StatusOK || body != c.told {
				t.Errorf("%d %s", status, body)
			}
			// What the run sends as its region doesn't count.
			if status, body := run.do(http.MethodPost, "/backend-api/codex/responses", "{}", accountRoutingHeader, "mars"); status != http.StatusOK {
				t.Fatalf("%d %s", status, body)
			}
			if host != c.host || region != c.region {
				t.Errorf("the request went to %s, region %q", host, region)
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
		"none":             "",
		"not JSON":         "{",
		"empty":            "{}",
		"an empty key":     `{"auth_mode":"apikey","OPENAI_API_KEY":""}`,
		"an access token":  `{"personal_access_token":"` + relaySecret + `"}`,
		"Bedrock":          `{"auth_mode":"bedrockApiKey","OPENAI_API_KEY":"` + relaySecret + `"}`,
		"tokens of no one": `{"auth_mode":"chatgpt","tokens":{"id_token":"` + testJWT(nil) + `","access_token":"` + codexAccess(time.Now().Add(time.Hour)) + `"}}`,
		"expired":          expired,
	} {
		t.Run(name, func(t *testing.T) {
			os.RemoveAll(rt.profile)
			if auth != "" {
				rt.signIn(auth)
			}
			r, err := openRelay(t.Context(), codexRelay, rt.profile, "run", rt.to)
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
// only a turn's do; and one signed in the other way meanwhile sends none.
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
		// A new one of the kind holds at once; one of the other kind is for
		// the next turn.
		signIn(c.signIn + "-new")
		if status, _ := run.do(http.MethodPost, "/v1/messages", "{}"); status != http.StatusOK || !strings.HasSuffix(got.Get("X-Api-Key")+got.Get("Authorization"), "-new") {
			t.Errorf("signed in again: %d, sent %v", status, got)
		}
		signIn(c.other)
		if status, _ := run.do(http.MethodPost, "/v1/messages", "{}"); status != http.StatusForbidden {
			t.Errorf("signed in another way: %d", status)
		}
	}
	os.Remove(tokenPath(rt.profile, claudeToken))
	if _, err := openRelay(t.Context(), claudeRelay, rt.profile, "run", rt.to); !errors.Is(err, errNoToken) {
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
