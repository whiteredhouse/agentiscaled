// Package egress is the node's proxy for the network traffic of sandboxed
// agent runs (RT-LVL-5, RT-LVL-7 of the runtime standard).
//
// One Proxy holds the shared parts: the resolver, the address checks, the
// dialer, the upstream proxy and the decision log. Each run gets an
// Endpoint of its own: a listener made for that run alone, served with
// the run's Grant (its agent, task, allowlist, credential and deadline).
// A connection belongs to a run by the listener it arrives on, never by
// what the request says, and must carry the run's credential as well.
// The endpoint owns every connection opened under it, both ends of each
// CONNECT tunnel and each forwarded request, and Revoke closes them all at
// once, as the run's deadline does.
//
// The proxy resolves each name itself, once, checks every address it got,
// and dials the address it checked, never the name again, so a second DNS
// answer can't swap another address in. The socket's own address is
// checked again as it connects. Behind an upstream proxy it asks the
// upstream for the checked address, not the name. TLS stays end to end.
//
// # Rules
//
// Every path through the proxy keeps these; the tests name them.
//
//   - E1 A connection is a run's by the listener it arrives on, and must
//     carry the run's credential. Nothing in a request names its run.
//   - E2 A name is resolved once; only an address that passes the checks
//     is dialled, the socket's address is checked again as it connects,
//     and an upstream proxy is asked for that address, not the name.
//   - E3 Revoke is final. When it returns, to whichever caller, the
//     run's listener is closed, every connection the endpoint accepted or
//     opened is closed, and no request of the run is still being handled,
//     so nothing more of the run reaches the network. To that end every
//     connection is the endpoint's from the moment it exists, before any
//     handshake on it, and one that comes into being after the revoke is
//     closed before it is used; every request's context ends with the
//     endpoint, so lookups, dials and forwarded requests under way stop;
//     and Revoke waits for every request it ended to return.
//   - E4 The deadline is a revoke: the endpoint's life ends at the
//     deadline, and that revokes it the same way.
//   - E5 At once is safe. An endpoint's fields are set before anything
//     can reach it and never change; what does change (whether it is
//     revoked, its connections, the requests it is handling) changes
//     only under its lock. A request's state is its handler's alone:
//     no other goroutine writes it. A Proxy's exported fields are set
//     before its first Serve and never changed.
package egress

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"code.dny.dev/ssrf"
)

// dialTimeout bounds making one connection out: its lookup, its dial and
// its handshake with an upstream proxy.
const dialTimeout = 30 * time.Second

// metadataNames are cloud instance metadata services by name. Their
// addresses are link-local or shared, and refused as such; the names are
// refused before any lookup, whatever an allowlist says.
var metadataNames = []string{
	"metadata", "metadata.google.internal", "metadata.goog",
	"instance-data", "instance-data.ec2.internal",
}

// Decision is one request's outcome, for the node's log.
type Decision struct {
	Run, Agent, Task string
	// Method is CONNECT or the HTTP method of a forwarded request.
	Method string
	// Host and Port are what the run asked for.
	Host, Port string
	// Addr is the address dialled, when there was one.
	Addr    string
	Allowed bool
	// Reason says why a request was refused or failed.
	Reason string
}

func (d Decision) String() string {
	verdict := "allowed"
	if !d.Allowed {
		verdict = "refused: " + d.Reason
	}
	s := fmt.Sprintf("run %s agent %s task %s: %s %s", d.Run, d.Agent, d.Task, d.Method, net.JoinHostPort(d.Host, d.Port))
	if d.Addr != "" {
		s += " (" + d.Addr + ")"
	}
	return s + " " + verdict
}

// Resolver looks names up. net.DefaultResolver is one.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Proxy is the engine every run's endpoint shares.
type Proxy struct {
	// Upstream, when set, is the HTTP proxy the node itself must use to
	// reach the internet. Every connection out is a CONNECT to it, for
	// the address this proxy checked.
	Upstream *url.URL
	// Log, when set, gets every decision. It is called from many
	// requests at once, and must return without waiting on the proxy.
	Log func(Decision)
	// Resolver looks names up; nil means net.DefaultResolver. A lookup
	// must return once its context ends.
	Resolver Resolver

	// allowAddrs are address ranges let through despite the checks, for
	// tests that stand in for a site on the node's loopback.
	allowAddrs []netip.Prefix

	once  sync.Once
	guard *ssrf.Guardian

	mu        sync.Mutex
	endpoints map[*Endpoint]bool
}

func (p *Proxy) init() {
	p.once.Do(func() {
		var v4, v6 []netip.Prefix
		for _, a := range p.allowAddrs {
			if a.Addr().Is4() {
				v4 = append(v4, a)
			} else {
				v6 = append(v6, a)
			}
		}
		// Ports are the allowlist's to decide; addresses are the
		// guardian's: everything in IANA's special-purpose registries
		// (loopback, private, link-local and so metadata, shared
		// address space and so tailnets, and the like) and all of IPv6
		// outside global unicast.
		p.guard = ssrf.New(ssrf.WithAnyPort(), ssrf.WithAllowedV4Prefixes(v4...), ssrf.WithAllowedV6Prefixes(v6...))
		p.endpoints = map[*Endpoint]bool{}
	})
}

// Grant is what one run may reach, and how it proves a connection is its.
type Grant struct {
	// Run, Agent and Task name the run in every decision logged.
	Run, Agent, Task string
	// Allow lists hosts: "example.com", "*.example.com" (subdomains only)
	// or either with ":port". Without a port only 443 and 80 are allowed.
	// The run's network policy: its model provider's endpoints, and in a
	// writable run the agent's allowlist (RT-LVL-5).
	Allow []string
	// Credential is the password of user "run" every request must carry
	// in Proxy-Authorization.
	Credential string
	// Deadline, when set, revokes the endpoint: no tunnel outlives it.
	Deadline time.Time
}

// errRevoked is what a request gets once its endpoint is revoked.
var errRevoked = errors.New("the run's endpoint was revoked")

// Endpoint is one run's listener on the proxy.
type Endpoint struct {
	// These are set before anything can reach the endpoint and never
	// change (E5).
	p     *Proxy
	grant Grant
	ln    net.Listener
	srv   *http.Server
	// life ends when the endpoint is revoked or its deadline passes;
	// every request's context is made from it (E3, E4).
	life context.Context
	end  context.CancelFunc
	done chan struct{}

	// These change only under mu.
	mu       sync.Mutex
	revoked  bool
	conns    map[net.Conn]bool
	handling sync.WaitGroup
}

// Serve snapshots grant, including its allowlist, and serves it on ln, a
// listener made for that run alone, until the endpoint is revoked. The
// endpoint owns ln from here on.
func (p *Proxy) Serve(ln net.Listener, grant Grant) (*Endpoint, error) {
	p.init()
	if grant.Credential == "" {
		ln.Close()
		return nil, errors.New("egress: a grant needs a credential")
	}
	grant.Allow = slices.Clone(grant.Allow)
	e := &Endpoint{p: p, grant: grant, ln: ln, done: make(chan struct{}), conns: map[net.Conn]bool{}}
	if grant.Deadline.IsZero() {
		e.life, e.end = context.WithCancel(context.Background())
	} else {
		e.life, e.end = context.WithDeadline(context.Background(), grant.Deadline)
	}
	e.srv = &http.Server{
		Handler:           e,
		ReadHeaderTimeout: 30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return e.life },
	}
	p.mu.Lock()
	p.endpoints[e] = true
	p.mu.Unlock()
	// The endpoint is whole from here: its end, by the deadline or by
	// Revoke, revokes it (E4).
	context.AfterFunc(e.life, e.Revoke)
	go e.srv.Serve(&trackingListener{Listener: ln, e: e})
	return e, nil
}

// Revoke closes the endpoint's listener and every connection opened under
// it, both ends of every tunnel and forwarded request, ends every request
// under way, and returns once they have all returned (E3). The node
// revokes a run's endpoint when the run ends, its task is cancelled, its
// agent is removed or changed, or its allowlist changes. It is safe to
// call more than once and at once; each call returns only when the
// endpoint is revoked whole.
func (e *Endpoint) Revoke() {
	e.mu.Lock()
	if e.revoked {
		e.mu.Unlock()
		<-e.done
		return
	}
	e.revoked = true
	conns := e.conns
	e.conns = nil
	e.mu.Unlock()
	e.end()
	e.ln.Close() // also when the server has yet to start on it
	e.srv.Close()
	for c := range conns {
		c.Close()
	}
	e.handling.Wait()
	e.p.mu.Lock()
	delete(e.p.endpoints, e)
	e.p.mu.Unlock()
	close(e.done)
}

// Done is closed once the endpoint is revoked whole.
func (e *Endpoint) Done() <-chan struct{} { return e.done }

// RevokeRun revokes every endpoint served for run, such as when its task
// is cancelled elsewhere in the node.
func (p *Proxy) RevokeRun(run string) {
	p.init()
	p.mu.Lock()
	var es []*Endpoint
	for e := range p.endpoints {
		if e.grant.Run == run {
			es = append(es, e)
		}
	}
	p.mu.Unlock()
	for _, e := range es {
		e.Revoke()
	}
}

// own makes c the endpoint's until it is closed or the endpoint revoked.
// A connection that comes into being after the revoke is closed at once
// and never used (E3).
func (e *Endpoint) own(c net.Conn) (net.Conn, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.revoked {
		c.Close()
		return nil, errRevoked
	}
	e.conns[c] = true
	return &trackedConn{Conn: c, e: e}, nil
}

// begin counts a request in, unless the endpoint is revoked; Revoke
// waits for every request counted in to end (E3).
func (e *Endpoint) begin() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.revoked {
		return false
	}
	e.handling.Add(1)
	return true
}

func (e *Endpoint) untrack(c net.Conn) {
	e.mu.Lock()
	delete(e.conns, c)
	e.mu.Unlock()
	c.Close()
}

// trackingListener hands the endpoint every connection it accepts, so
// that a connection the HTTP server lets go of (a hijacked CONNECT) stays
// the endpoint's to close.
type trackingListener struct {
	net.Listener
	e *Endpoint
}

func (l *trackingListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if c, err := l.e.own(c); err == nil {
			return c, nil
		}
	}
}

type trackedConn struct {
	net.Conn
	e    *Endpoint
	once sync.Once
}

func (c *trackedConn) Close() error {
	c.once.Do(func() { c.e.untrack(c.Conn) })
	return nil
}

func (e *Endpoint) log(d Decision) {
	d.Run, d.Agent, d.Task = e.grant.Run, e.grant.Agent, e.grant.Task
	if e.p.Log != nil {
		e.p.Log(d)
	}
}

func (e *Endpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !e.begin() {
		http.Error(w, errRevoked.Error(), http.StatusServiceUnavailable)
		return
	}
	defer e.handling.Done()
	if !e.authorized(r) {
		w.Header().Set("Proxy-Authenticate", `Basic realm="agentiscale"`)
		http.Error(w, "proxy credential missing or wrong", http.StatusProxyAuthRequired)
		return
	}
	if r.Method == http.MethodConnect {
		e.connect(w, r)
		return
	}
	if !r.URL.IsAbs() || r.URL.Scheme != "http" {
		http.Error(w, "only absolute http:// requests and CONNECT", http.StatusBadRequest)
		return
	}
	e.forward(w, r)
}

func (e *Endpoint) authorized(r *http.Request) bool {
	h := r.Header.Get("Proxy-Authorization")
	r.Header.Del("Proxy-Authorization")
	raw, ok := strings.CutPrefix(h, "Basic ")
	if !ok {
		return false
	}
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(b, []byte("run:"+e.grant.Credential)) == 1
}

// hostPort gives a request target as host and port, with a default port.
func hostPort(hostport, def string) (string, string, error) {
	h, port, err := net.SplitHostPort(hostport)
	if err != nil {
		h, port = hostport, def
	}
	h = strings.TrimSuffix(strings.ToLower(strings.Trim(h, "[]")), ".")
	if h == "" {
		return "", "", errors.New("no host")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", "", fmt.Errorf("bad port %q", port)
	}
	return h, port, nil
}

// allowed says whether the grant's allowlist names host:port.
func (g *Grant) allowed(host, port string) bool {
	for _, a := range g.Allow {
		pat, pport, err := net.SplitHostPort(a)
		if err != nil {
			pat, pport = a, ""
		}
		pat = strings.TrimSuffix(strings.ToLower(pat), ".")
		if pport == "" {
			if port != "443" && port != "80" {
				continue
			}
		} else if pport != port {
			continue
		}
		if sub, ok := strings.CutPrefix(pat, "*."); ok {
			if strings.HasSuffix(host, "."+sub) {
				return true
			}
		} else if host == pat {
			return true
		}
	}
	return false
}

// refuseName says why a host is refused before any lookup, or "".
func (e *Endpoint) refuseName(host, port string) string {
	for _, m := range metadataNames {
		if host == m {
			return "a cloud metadata service"
		}
	}
	if !e.grant.allowed(host, port) {
		return "not in the run's network policy"
	}
	return ""
}

// dial opens a connection to host:port for the run: it resolves the name
// once, keeps the addresses that pass the checks, and dials the first of
// those, never the name again (E2). The dialer checks the socket's own
// address as it connects. Behind an upstream proxy it asks the upstream
// for the checked address. ctx is the request's, which ends with the
// endpoint; the connection is the endpoint's as soon as it opens (E3).
func (e *Endpoint) dial(ctx context.Context, host, port string) (net.Conn, string, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	p := e.p
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		res := p.Resolver
		if res == nil {
			res = net.DefaultResolver
		}
		if addrs, err = res.LookupNetIP(ctx, "ip", host); err != nil {
			return nil, "", fmt.Errorf("look up %s: %w", host, err)
		}
	}
	pn, _ := strconv.Atoi(port)
	var checked netip.AddrPort
	var lastErr error
	for _, a := range addrs {
		ap := netip.AddrPortFrom(a.Unmap(), uint16(pn))
		if err := p.guard.SafeAddr(ap.Addr()); err != nil {
			lastErr = err
			continue
		}
		checked = ap
		break
	}
	if !checked.IsValid() {
		if lastErr == nil {
			lastErr = errors.New("no address")
		}
		return nil, "", fmt.Errorf("%s: %w", host, lastErr)
	}
	addr := checked.String()
	to := addr
	d := net.Dialer{Control: func(network, address string, rc syscall.RawConn) error {
		// The address the socket connects to, as the kernel has it.
		return p.guard.Safe(network, address, rc)
	}}
	if p.Upstream != nil {
		// The node's own proxy, which may well be on its loopback.
		to = p.upstreamAddr()
		d.Control = nil
	}
	raw, err := d.DialContext(ctx, "tcp", to)
	if err != nil {
		return nil, addr, err
	}
	c, err := e.own(raw)
	if err != nil {
		return nil, addr, err
	}
	if p.Upstream != nil {
		if err := p.handshake(ctx, c, addr); err != nil {
			c.Close()
			return nil, addr, err
		}
	}
	return c, addr, nil
}

func (p *Proxy) upstreamAddr() string {
	if p.Upstream.Port() == "" {
		return net.JoinHostPort(p.Upstream.Hostname(), "80")
	}
	return p.Upstream.Host
}

// handshake asks the node's own upstream proxy, on c, for a tunnel to
// addr, an address already checked. The end of ctx, by the dial timeout,
// a dropped request or the revoke, ends the handshake.
func (p *Proxy) handshake(ctx context.Context, c net.Conn, addr string) error {
	stop := context.AfterFunc(ctx, func() { c.Close() })
	err := p.askUpstream(c, addr)
	if !stop() {
		return context.Cause(ctx)
	}
	return err
}

func (p *Proxy) askUpstream(c net.Conn, addr string) error {
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: addr}, Host: addr, Header: http.Header{}}
	if u := p.Upstream.User; u != nil {
		pw, _ := u.Password()
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u.Username()+":"+pw)))
	}
	if err := req.Write(c); err != nil {
		return err
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("upstream proxy: %s", resp.Status)
	}
	if br.Buffered() > 0 {
		return errors.New("upstream proxy sent data before the tunnel")
	}
	return nil
}

func (e *Endpoint) connect(w http.ResponseWriter, r *http.Request) {
	d := Decision{Method: http.MethodConnect}
	host, port, err := hostPort(r.Host, "443")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	d.Host, d.Port = host, port
	if why := e.refuseName(host, port); why != "" {
		d.Reason = why
		e.log(d)
		http.Error(w, "refused: "+why, http.StatusForbidden)
		return
	}
	up, addr, err := e.dial(r.Context(), host, port)
	d.Addr = addr
	if err != nil {
		d.Reason = err.Error()
		e.log(d)
		http.Error(w, "refused: "+err.Error(), http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		up.Close()
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	down, brw, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	d.Allowed = true
	e.log(d)
	defer down.Close()
	defer up.Close()
	if _, err := io.WriteString(down, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Bytes the client sent after its CONNECT are already read.
		if n := brw.Reader.Buffered(); n > 0 {
			b, _ := brw.Reader.Peek(n)
			if _, err := up.Write(b); err != nil {
				return
			}
		}
		io.Copy(up, down)
		closeWrite(up)
	}()
	io.Copy(down, up)
	closeWrite(down)
	<-done
}

func closeWrite(c net.Conn) {
	if t, ok := c.(*trackedConn); ok {
		c = t.Conn
	}
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	}
}

// hopHeaders are the request headers that apply to one hop only.
var hopHeaders = []string{"Proxy-Connection", "Connection", "Keep-Alive", "Te", "Trailer", "Upgrade", "Proxy-Authorization"}

func (e *Endpoint) forward(w http.ResponseWriter, r *http.Request) {
	d := Decision{Method: r.Method}
	host, port, err := hostPort(r.URL.Host, "80")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	d.Host, d.Port = host, port
	if why := e.refuseName(host, port); why != "" {
		d.Reason = why
		e.log(d)
		http.Error(w, "refused: "+why, http.StatusForbidden)
		return
	}
	// The handler dials, here and not in the transport's own goroutine,
	// so the request's state stays its own (E5) and the connection is the
	// endpoint's before the request goes out (E3).
	up, addr, err := e.dial(r.Context(), host, port)
	d.Addr = addr
	if err != nil {
		d.Reason = err.Error()
		e.log(d)
		http.Error(w, "refused: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer up.Close()
	var taken atomic.Bool
	tr := &http.Transport{
		// The request goes over the one connection dialled above.
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			if !taken.CompareAndSwap(false, true) {
				return nil, errors.New("one connection per forwarded request")
			}
			return up, nil
		},
		DisableKeepAlives: true,
		Proxy:             nil,
	}
	defer tr.CloseIdleConnections()
	out := r.Clone(r.Context())
	out.RequestURI = ""
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	resp, err := tr.RoundTrip(out)
	if err != nil {
		d.Reason = err.Error()
		e.log(d)
		http.Error(w, "refused: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	d.Allowed = true
	e.log(d)
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	fl, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if fl != nil {
				fl.Flush() // keep server-sent events streaming
			}
		}
		if err != nil {
			return
		}
	}
}
