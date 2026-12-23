package node

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"golang.org/x/net/netutil"
)

// The provider relay keeps an os agent's sign-in out of its runs (rule I2,
// RT-LVL-8). Each run gets a relay of its own: an HTTP server on the node's
// loopback, outside the sandbox, which the run's CLI takes for its model
// provider. The CLI signs in to it with a placeholder made for that run,
// worth nothing anywhere else and nothing once the run ends. For each
// request the relay checks the placeholder, reads the agent's sign-in as it
// then is, puts it in the placeholder's place and sends the request to the
// provider over the node's own TLS connection. So whatever the sandbox holds
// or a command there reads, it is never the sign-in.
//
// The relay sends only what a turn needs (relayRoute), to addresses the node
// names, never to one the run gives; it follows no redirect, and gives the
// run no answer that could show the sign-in: a refused sign-in's, which
// OpenAI words with part of the key, becomes the relay's own. A run whose
// CLI goes around the relay reaches nothing: its egress allows no provider.

// relaySpec is how a runtime's runs use the relay (isolationManifest.relay).
type relaySpec struct {
	// signIn is the sign-in of the agent whose profile is profile, as it
	// now is, renewed first when it is about to expire. The relay reads it
	// for every request, so an owner's new sign-in, or a renewal, holds
	// from the next request on.
	signIn func(ctx context.Context, profile string) (*providerSignIn, error)
	// files name the files of the CLI's state its sign-in is in. A run
	// finds the placeholder there, and never one of them it lacks.
	files []string
	// unneeded are the paths, by their beginning, of what the CLI asks for
	// on every turn and does without: refused like anything else that is
	// no route, but not logged.
	unneeded []string
}

// providerSignIn is an agent's sign-in with its model provider. Only the
// node holds one.
type providerSignIn struct {
	// account tells sign-ins apart that a run's CLI treats differently: a
	// run made for one account sends nothing with another's.
	account string
	// header is what signs a request in, in place of anything the run
	// sent under those names; a name without a value is only taken out.
	header http.Header
	// routes are the requests a turn makes, by path.
	routes map[string]relayRoute
	// origins is how many addresses the CLI is given for the relay.
	origins int
	// placeholder makes what the run signs in with, good until until, with
	// secret in it.
	placeholder func(secret string, until time.Time) (*relayPlaceholder, error)
	// point gives the CLI's arguments and variables that point it at the
	// relay's addresses.
	point func(origins []string) (args, env []string)
}

// relayPlaceholder is what one run signs in to its relay with.
type relayPlaceholder struct {
	// credential is what the CLI sends, as a bearer token or an API key.
	credential string
	// files, by name among relaySpec.files, and env are where the CLI
	// reads it.
	files map[string][]byte
	env   []string
}

// relayRoute is one request the relay sends on.
type relayRoute struct {
	methods []string
	// upstream is where it goes: a URL without a query.
	upstream string
	// atBackend sends it to the backend the provider named for the
	// account (relayBackend), once it has, rather than to upstream's host.
	atBackend bool
	// answer, if set, makes the provider's answer into the run's, and may
	// find the account's backend in it.
	answer func(body []byte) ([]byte, *relayBackend, error)
}

// relayBackend is where the provider wants an account's requests.
type relayBackend struct {
	host   string
	header http.Header
}

// Bounds of one run's relay: connections open at once, and the answer of a
// route that is read whole.
const (
	maxRelayConns  = 128
	maxRelayAnswer = 4 << 20
	maxRelayNotes  = 20
)

// providerRelay is one run's relay.
type providerRelay struct {
	spec    *relaySpec
	profile string
	// label names the run in the node's log.
	label string
	// account is the account the run was made for, placeholder what it
	// signs in with, and credential the hash of what its CLI sends.
	account     string
	placeholder *relayPlaceholder
	credential  [sha256.Size]byte
	point       func([]string) (args, env []string)
	// addrs are the relay's addresses on the node's loopback.
	addrs []string

	transport *http.Transport
	server    *http.Server
	cancel    context.CancelFunc

	mu      sync.Mutex
	backend *relayBackend
	noted   map[string]bool
}

// openRelay starts the relay of a run of the agent whose profile is profile,
// until ctx is done or it is closed. The sign-in is read first, so an agent
// that isn't signed in, or whose sign-in can't be renewed, fails its turn
// before the prompt. transport makes its way to the provider.
func openRelay(ctx context.Context, spec *relaySpec, profile, label string, transport func() (*http.Transport, error)) (*providerRelay, error) {
	in, err := spec.signIn(ctx, profile)
	if err != nil {
		return nil, err
	}
	until, ok := ctx.Deadline()
	if !ok {
		until = time.Now().Add(taskDeadline)
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	placeholder, err := in.placeholder(hex.EncodeToString(secret), until)
	if err != nil {
		return nil, err
	}
	r := &providerRelay{spec: spec, profile: profile, label: label, account: in.account,
		placeholder: placeholder, credential: sha256.Sum256([]byte(placeholder.credential)), point: in.point, noted: map[string]bool{}}
	if r.transport, err = transport(); err != nil {
		return nil, err
	}
	var lns []net.Listener
	for range in.origins {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			for _, ln := range lns {
				ln.Close()
			}
			return nil, fmt.Errorf("the provider relay: %w", err)
		}
		lns = append(lns, ln)
		r.addrs = append(r.addrs, ln.Addr().String())
	}
	ctx, r.cancel = context.WithCancel(ctx)
	r.server = &http.Server{
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
		// Every request ends with the run, a WebSocket's too, which the
		// server no longer knows of once it is upgraded.
		BaseContext: func(net.Listener) context.Context { return ctx },
		ErrorLog:    log.New(io.Discard, "", 0),
	}
	context.AfterFunc(ctx, func() {
		r.server.Close()
		r.transport.CloseIdleConnections()
	})
	for _, ln := range lns {
		go r.server.Serve(netutil.LimitListener(ln, maxRelayConns))
	}
	return r, nil
}

// close ends the relay: its placeholder is worth nothing from then on, and
// every request still under way ends.
func (r *providerRelay) close() {
	if r != nil {
		r.cancel()
		r.server.Close()
	}
}

// signedIn says whether a request with header h is the run's.
func (r *providerRelay) signedIn(h http.Header) bool {
	credential, ok := strings.CutPrefix(h.Get("Authorization"), "Bearer ")
	if !ok {
		credential = h.Get("X-Api-Key")
	}
	sum := sha256.Sum256([]byte(credential))
	return subtle.ConstantTimeCompare(sum[:], r.credential[:]) == 1
}

func (r *providerRelay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if !r.signedIn(req.Header) {
		r.refuse(w, req, http.StatusUnauthorized, "this is not the run's sign-in", nil)
		return
	}
	in, err := r.spec.signIn(req.Context(), r.profile)
	if err != nil {
		r.refuse(w, req, http.StatusForbidden, "the agent's sign-in can't be used now; the node's log says why", err)
		return
	}
	if in.account != r.account {
		r.refuse(w, req, http.StatusForbidden, "the agent was signed in to another account during this turn; the next turn uses it", nil)
		return
	}
	// The path as sent, so that no other spelling of it, such as one with
	// %2f, reads as a route here and as something else at the provider.
	route, ok := in.routes[req.URL.EscapedPath()]
	if !ok || !slices.Contains(route.methods, req.Method) {
		r.refuse(w, req, http.StatusForbidden, "a turn doesn't need this request, so the node doesn't send it", nil)
		return
	}
	// An upgraded connection carries whatever its ends agree on, so only a
	// WebSocket's, whose messages are the provider's own.
	if up := req.Header.Get("Upgrade"); up != "" && (req.Method != http.MethodGet || !strings.EqualFold(up, "websocket")) {
		r.refuse(w, req, http.StatusForbidden, "the node upgrades a request only to a WebSocket", nil)
		return
	}
	to, err := url.Parse(route.upstream)
	if err != nil {
		r.refuse(w, req, http.StatusInternalServerError, "the node has no address for this request", err)
		return
	}
	sent := []http.Header{in.header}
	if b := r.accountBackend(); route.atBackend && b != nil {
		to.Host = b.host
		sent = append(sent, b.header)
	}
	(&httputil.ReverseProxy{
		Transport: r.transport,
		// Each part of a streamed answer as it comes.
		FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) {
			to.RawQuery = p.Out.URL.RawQuery
			p.Out.URL, p.Out.Host = to, to.Host
			for _, k := range []string{"Authorization", "X-Api-Key", "Cookie"} {
				p.Out.Header.Del(k)
			}
			for _, h := range sent {
				for k, v := range h {
					p.Out.Header[k] = slices.Clone(v)
				}
			}
			if route.answer != nil {
				// The transport asks for and undoes a compression of its own.
				p.Out.Header.Del("Accept-Encoding")
			}
		},
		ModifyResponse: func(resp *http.Response) error { return r.modify(resp, req, route, to.Host) },
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			if req.Context().Err() != nil {
				w.WriteHeader(http.StatusBadGateway) // nobody reads it: the run or its request ended
				return
			}
			r.refuse(w, req, http.StatusBadGateway, "the node couldn't get an answer from "+to.Host+"; its log says why", err)
		},
		ErrorLog: log.New(io.Discard, "", 0),
	}).ServeHTTP(w, req)
}

// modify makes the provider's answer to req into the run's.
func (r *providerRelay) modify(resp *http.Response, req *http.Request, route relayRoute, host string) error {
	// Cookies could sign in too, and the rest speaks of the provider's
	// address, which the run's CLI doesn't know.
	for _, k := range []string{"Set-Cookie", "Alt-Svc", "Strict-Transport-Security"} {
		resp.Header.Del(k)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		// Not the provider's own words, which may quote the sign-in; and
		// not 401, at which a CLI would try to renew its placeholder.
		r.note(req, fmt.Sprintf("%s refused the agent's sign-in (%s); sign the agent in again", host, resp.Status), nil)
		setBody(resp, http.StatusForbidden, relayError(host+" refused the agent's sign-in; its owner has to sign it in again"))
		return nil
	}
	if route.answer == nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxRelayAnswer+1))
	if err != nil {
		return err
	}
	if len(b) > maxRelayAnswer {
		return errors.New("its answer is too long")
	}
	out, backend, err := route.answer(b)
	if err != nil {
		return err
	}
	if backend != nil {
		r.mu.Lock()
		r.backend = backend
		r.mu.Unlock()
	}
	setBody(resp, http.StatusOK, out)
	return nil
}

func (r *providerRelay) accountBackend() *relayBackend {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.backend
}

// setBody makes resp a JSON answer with body b.
func setBody(resp *http.Response, status int, b []byte) {
	resp.Body.Close()
	resp.StatusCode, resp.Status = status, ""
	resp.Header = http.Header{"Content-Type": {"application/json"}, "Content-Length": {strconv.Itoa(len(b))}}
	resp.Trailer, resp.TransferEncoding = nil, nil
	resp.ContentLength = int64(len(b))
	resp.Body = io.NopCloser(bytes.NewReader(b))
}

// relayError is an error as the providers word theirs, which a CLI shows.
func relayError(message string) []byte {
	b, _ := json.Marshal(map[string]any{"error": map[string]string{"type": "agentiscale_relay", "message": message}})
	return b
}

// refuse answers req with message, which the run may see, and logs it with
// err, which it may not.
func (r *providerRelay) refuse(w http.ResponseWriter, req *http.Request, status int, message string, err error) {
	r.note(req, message, err)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(relayError(message))
}

// note logs why a request of the run's failed: each reason once, and only so
// many, since the run chooses its requests.
func (r *providerRelay) note(req *http.Request, why string, err error) {
	path := req.URL.EscapedPath()
	if slices.ContainsFunc(r.spec.unneeded, func(p string) bool { return strings.HasPrefix(path, p) }) {
		return
	}
	if len(path) > 200 {
		path = path[:200] + "..."
	}
	line := fmt.Sprintf("%s %q: %s", req.Method, path, why)
	if err != nil {
		line += ": " + err.Error()
	}
	r.mu.Lock()
	known := r.noted[line] || len(r.noted) >= maxRelayNotes
	if !known {
		r.noted[line] = true
	}
	r.mu.Unlock()
	if !known {
		log.Printf("provider relay: %s: %s", r.label, line)
	}
}

// relayLabel names a run of agent's task in the log.
func relayLabel(agent caller.AgentName, task string) string {
	return fmt.Sprintf("agent %s task %s", agent, task)
}

// newRelayTransport is the node's own way to a model provider: over TLS it
// checks with config, or the system's certificates for nil (relayTLS), and
// through the proxy proxyFor gives for the provider, if any, which the node's
// environment names in name (nodeProxy).
func newRelayTransport(proxyFor func(*url.URL) (*url.URL, error), name string, config *tls.Config) *http.Transport {
	return &http.Transport{
		TLSClientConfig: config.Clone(),
		Proxy: func(req *http.Request) (*url.URL, error) {
			u, err := proxyFor(req.URL)
			if err != nil {
				// Without the value, which may hold credentials.
				return nil, fmt.Errorf("%s is not a proxy URL", name)
			}
			return u, nil
		},
		DialContext:         (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 15 * time.Second,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
		// A connection that died without a word fails its request rather
		// than hold it until the turn's deadline.
		HTTP2: &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 15 * time.Second},
	}
}

// relayTLS trusts the system's certificates, or those SSL_CERT_FILE names,
// and the ones in NODE_EXTRA_CA_CERTS.
func relayTLS() (*tls.Config, error) {
	const name = "NODE_EXTRA_CA_CERTS"
	path := os.Getenv(name)
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	if !pool.AppendCertsFromPEM(b) {
		return nil, fmt.Errorf("%s: %s has no certificate", name, path)
	}
	return &tls.Config{RootCAs: pool}, nil
}
