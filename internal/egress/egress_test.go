package egress

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// loopback lets tests stand a site in on the node's loopback, which the
// checks otherwise refuse.
var loopback = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}

// names is a resolver from a fixed table, counting lookups.
type names struct {
	mu      sync.Mutex
	answers map[string][][]netip.Addr
	lookups map[string]int
}

func (n *names) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.lookups == nil {
		n.lookups = map[string]int{}
	}
	i := n.lookups[host]
	n.lookups[host]++
	as := n.answers[host]
	if len(as) == 0 {
		return nil, fmt.Errorf("no such host %s", host)
	}
	return as[min(i, len(as)-1)], nil
}

func addrs(ss ...string) []netip.Addr {
	var out []netip.Addr
	for _, s := range ss {
		out = append(out, netip.MustParseAddr(s))
	}
	return out
}

type fixture struct {
	p   *Proxy
	log []Decision
	mu  sync.Mutex
}

func newFixture(res Resolver, allow ...netip.Prefix) *fixture {
	f := &fixture{}
	f.p = &Proxy{Resolver: res, allowAddrs: allow, Log: func(d Decision) {
		f.mu.Lock()
		f.log = append(f.log, d)
		f.mu.Unlock()
	}}
	return f
}

func (f *fixture) decisions() []Decision {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Decision{}, f.log...)
}

// serve starts an endpoint for g on a fresh loopback listener.
func (f *fixture) serve(t *testing.T, g Grant) (*Endpoint, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e, err := f.p.Serve(ln, g)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Revoke)
	return e, ln.Addr().String()
}

// client is an HTTP client using the proxy at addr with credential.
func client(addr, credential string) *http.Client {
	u := &url.URL{Scheme: "http", Host: addr, User: url.UserPassword("run", credential)}
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy:             http.ProxyURL(u),
		DisableKeepAlives: true,
	}}
}

func get(t *testing.T, c *http.Client, u string) (int, string) {
	t.Helper()
	resp, err := c.Get(u)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func site(t *testing.T, body string) (host, port string) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
	t.Cleanup(srv.Close)
	h, p, _ := net.SplitHostPort(srv.Listener.Addr().String())
	return h, p
}

func TestAllowList(t *testing.T) {
	g := Grant{Allow: []string{"api.anthropic.com", "*.github.com", "example.com:8443"}}
	for _, c := range []struct {
		host, port string
		want       bool
	}{
		{"api.anthropic.com", "443", true},
		{"api.anthropic.com", "80", true},
		{"api.anthropic.com", "22", false},
		{"evil-api.anthropic.com", "443", false},
		{"uploads.github.com", "443", true},
		{"github.com", "443", false},
		{"example.com", "8443", true},
		{"example.com", "443", false},
	} {
		if got := g.allowed(c.host, c.port); got != c.want {
			t.Errorf("%s:%s: got %v", c.host, c.port, got)
		}
	}
}

func TestGrantNeedsCredential(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	if _, err := (&Proxy{}).Serve(ln, Grant{}); err == nil {
		t.Fatal("a grant without a credential was served")
	}
}

func TestServeSnapshotsGrantAllowlist(t *testing.T) {
	f := newFixture(nil)
	grant := Grant{Allow: []string{"original.test"}, Credential: "c"}
	e, _ := f.serve(t, grant)

	grant.Allow[0] = "changed.test"
	if !e.grant.allowed("original.test", "443") {
		t.Error("changing the caller's allowlist removed an existing grant")
	}
	if e.grant.allowed("changed.test", "443") {
		t.Error("changing the caller's allowlist changed the endpoint's policy")
	}
}

// TestForwardAndTunnel: an allowed name reaches its site over plain HTTP
// and over CONNECT, through the address the proxy checked.
func TestForwardAndTunnel(t *testing.T) {
	h, port := site(t, "hello")
	res := &names{answers: map[string][][]netip.Addr{"site.test": {addrs(h)}}}
	f := newFixture(res, loopback...)
	_, addr := f.serve(t, Grant{Run: "r1", Agent: "a", Task: "t", Allow: []string{"site.test:" + port}, Credential: "c1"})
	code, body := get(t, client(addr, "c1"), "http://site.test:"+port+"/")
	if code != 200 || body != "hello" {
		t.Fatalf("plain: %d %q", code, body)
	}
	// A CONNECT tunnel by hand: the site speaks plain HTTP inside it.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	auth := base64.StdEncoding.EncodeToString([]byte("run:c1"))
	fmt.Fprintf(conn, "CONNECT site.test:%s HTTP/1.1\r\nHost: site.test:%s\r\nProxy-Authorization: Basic %s\r\n\r\nGET / HTTP/1.1\r\nHost: site.test\r\nConnection: close\r\n\r\n", port, port, auth)
	b, _ := io.ReadAll(conn)
	if !strings.HasPrefix(string(b), "HTTP/1.1 200 Connection established") || !strings.HasSuffix(string(b), "hello") {
		t.Fatalf("tunnel: %q", b)
	}
	ds := f.decisions()
	if len(ds) != 2 || !ds[0].Allowed || ds[0].Run != "r1" || ds[0].Agent != "a" || ds[0].Task != "t" || ds[1].Method != "CONNECT" || ds[1].Addr != net.JoinHostPort(h, port) {
		t.Errorf("decisions: %+v", ds)
	}
	if res.lookups["site.test"] != 2 {
		t.Errorf("lookups: %v", res.lookups)
	}
}

// TestRefusals: hosts outside the grant, metadata names even when
// allowed, and names or literals that land on the node's side.
func TestRefusals(t *testing.T) {
	res := &names{answers: map[string][][]netip.Addr{
		"loopback.test": {addrs("127.0.0.1")},
		"private.test":  {addrs("10.1.2.3")},
		"metadata.test": {addrs("169.254.169.254")},
		"tailnet.test":  {addrs("100.100.100.100")},
		"v6.test":       {addrs("fd00::1")},
		"mapped.test":   {addrs("::ffff:127.0.0.1")},
	}}
	f := newFixture(res)
	allow := []string{"loopback.test", "private.test", "metadata.test", "tailnet.test", "v6.test", "mapped.test", "metadata.google.internal", "127.0.0.1", "169.254.169.254"}
	_, addr := f.serve(t, Grant{Allow: allow, Credential: "c"})
	c := client(addr, "c")
	for _, u := range []string{
		"http://other.test/", "http://loopback.test/", "http://private.test/", "http://metadata.test/",
		"http://tailnet.test/", "http://v6.test/", "http://mapped.test/", "http://metadata.google.internal/",
		"http://127.0.0.1/", "http://169.254.169.254/",
	} {
		if code, body := get(t, c, u); code == 200 {
			t.Errorf("%s: allowed: %q", u, body)
		}
	}
	if res.lookups["metadata.google.internal"] != 0 {
		t.Error("a metadata name was looked up")
	}
	for _, d := range f.decisions() {
		if d.Allowed {
			t.Errorf("allowed: %+v", d)
		}
	}
}

// TestNoRebinding: the proxy resolves once and dials what it checked; a
// name whose next answer would be the node's loopback can't reach it,
// and a first answer that fails the checks isn't dialled at all.
func TestNoRebinding(t *testing.T) {
	h, port := site(t, "public")
	// 127.0.0.1 stands in for a public address here; the node's side is
	// 127.0.0.2, which the checks refuse.
	res := &names{answers: map[string][][]netip.Addr{
		"rebind.test": {addrs(h), addrs("127.0.0.2")},
		"mixed.test":  {addrs("10.0.0.1", h)},
	}}
	f := newFixture(res, loopback...)
	_, addr := f.serve(t, Grant{Allow: []string{"rebind.test:" + port, "mixed.test:" + port}, Credential: "c"})
	c := client(addr, "c")
	if code, body := get(t, c, "http://rebind.test:"+port+"/"); code != 200 || body != "public" {
		t.Fatalf("first: %d %q", code, body)
	}
	if code, _ := get(t, c, "http://rebind.test:"+port+"/"); code == 200 {
		t.Fatal("the second answer, on the node's side, was dialled")
	}
	if code, body := get(t, c, "http://mixed.test:"+port+"/"); code != 200 || body != "public" {
		t.Fatalf("mixed: %d %q", code, body)
	}
	for _, d := range f.decisions() {
		if d.Allowed && d.Addr != net.JoinHostPort(h, port) {
			t.Errorf("dialled %s", d.Addr)
		}
	}
}

// TestRunsAreTheirListeners: a connection is the run's whose listener it
// arrives on. Another run's credential on it is refused, and the grant is
// the listener's, whatever the request says.
func TestRunsAreTheirListeners(t *testing.T) {
	h, port := site(t, "ok")
	res := &names{answers: map[string][][]netip.Addr{"a.test": {addrs(h)}, "b.test": {addrs(h)}}}
	f := newFixture(res, loopback...)
	_, addrA := f.serve(t, Grant{Run: "A", Allow: []string{"a.test:" + port}, Credential: "ca"})
	_, addrB := f.serve(t, Grant{Run: "B", Allow: []string{"b.test:" + port}, Credential: "cb"})
	if code, _ := get(t, client(addrA, "ca"), "http://a.test:"+port+"/"); code != 200 {
		t.Errorf("A to a.test: %d", code)
	}
	if code, _ := get(t, client(addrA, "ca"), "http://b.test:"+port+"/"); code != http.StatusForbidden {
		t.Errorf("A to b.test: %d, want 403", code)
	}
	if code, _ := get(t, client(addrA, "cb"), "http://b.test:"+port+"/"); code != http.StatusProxyAuthRequired {
		t.Errorf("B's credential on A's listener: %d, want 407", code)
	}
	if code, _ := get(t, client(addrB, ""), "http://b.test:"+port+"/"); code != http.StatusProxyAuthRequired {
		t.Errorf("no credential: %d, want 407", code)
	}
}

// echoSite accepts connections and echoes them, recording when each ends.
type echoSite struct {
	ln     net.Listener
	closed atomic.Int32
}

func newEcho(t *testing.T) *echoSite {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &echoSite{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				io.Copy(c, c)
				c.Close()
				s.closed.Add(1)
			}()
		}
	}()
	return s
}

// tunnel opens a CONNECT tunnel through the proxy at addr and checks it
// echoes.
func tunnel(t *testing.T, addr, credential, target string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	auth := base64.StdEncoding.EncodeToString([]byte("run:" + credential))
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", target, target, auth)
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("CONNECT: %v %v", resp, err)
	}
	fmt.Fprint(c, "ping\n")
	line, err := br.ReadString('\n')
	if err != nil || line != "ping\n" {
		t.Fatalf("echo: %q %v", line, err)
	}
	return c
}

func waitClosed(t *testing.T, what string, c net.Conn, site *echoSite, want int32) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("%s: the run's end of the tunnel stayed open (%v)", what, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for site.closed.Load() < want && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if site.closed.Load() < want {
		t.Fatalf("%s: the site's end of the tunnel stayed open", what)
	}
}

// TestRevokeClosesEverything: revoking a run closes both ends of its open
// tunnel and its listener; another run's tunnel stays up.
func TestRevokeClosesEverything(t *testing.T) {
	s := newEcho(t)
	_, port, _ := net.SplitHostPort(s.ln.Addr().String())
	target := "echo.test:" + port
	res := &names{answers: map[string][][]netip.Addr{"echo.test": {addrs("127.0.0.1")}}}
	f := newFixture(res, loopback...)
	eA, addrA := f.serve(t, Grant{Run: "A", Allow: []string{target}, Credential: "ca"})
	_, addrB := f.serve(t, Grant{Run: "B", Allow: []string{target}, Credential: "cb"})
	a := tunnel(t, addrA, "ca", target)
	defer a.Close()
	b := tunnel(t, addrB, "cb", target)
	defer b.Close()

	eA.Revoke()
	waitClosed(t, "revoke", a, s, 1)
	select {
	case <-eA.Done():
	default:
		t.Error("Done not closed")
	}
	if c, err := net.DialTimeout("tcp", addrA, time.Second); err == nil {
		c.Close()
		t.Error("the revoked run's listener still accepts")
	}
	fmt.Fprint(b, "pong\n")
	b.SetReadDeadline(time.Now().Add(5 * time.Second))
	if line, err := bufio.NewReader(b).ReadString('\n'); err != nil || line != "pong\n" {
		t.Fatalf("the other run's tunnel: %q %v", line, err)
	}
	f.p.RevokeRun("B")
	waitClosed(t, "RevokeRun", b, s, 2)
}

// TestDeadlineEndsTunnels: no tunnel outlives the run's deadline.
func TestDeadlineEndsTunnels(t *testing.T) {
	s := newEcho(t)
	_, port, _ := net.SplitHostPort(s.ln.Addr().String())
	target := "echo.test:" + port
	res := &names{answers: map[string][][]netip.Addr{"echo.test": {addrs("127.0.0.1")}}}
	f := newFixture(res, loopback...)
	_, addr := f.serve(t, Grant{Allow: []string{target}, Credential: "c", Deadline: time.Now().Add(500 * time.Millisecond)})
	c := tunnel(t, addr, "c", target)
	defer c.Close()
	waitClosed(t, "deadline", c, s, 1)
}

// TestUpstreamGetsTheCheckedAddress: behind the node's own proxy, the
// upstream is asked for the address this proxy checked, not the name.
func TestUpstreamGetsTheCheckedAddress(t *testing.T) {
	h, port := site(t, "via upstream")
	var asked []string
	var mu sync.Mutex
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.Host)
		mu.Unlock()
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		out, err := net.Dial("tcp", r.Host)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		in, _, _ := w.(http.Hijacker).Hijack()
		io.WriteString(in, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { io.Copy(out, in); out.Close() }()
		io.Copy(in, out)
		in.Close()
	}))
	defer up.Close()
	res := &names{answers: map[string][][]netip.Addr{"site.test": {addrs(h)}}}
	f := newFixture(res, loopback...)
	f.p.Upstream, _ = url.Parse(up.URL)
	_, addr := f.serve(t, Grant{Allow: []string{"site.test:" + port}, Credential: "c"})
	if code, body := get(t, client(addr, "c"), "http://site.test:"+port+"/"); code != 200 || body != "via upstream" {
		t.Fatalf("got %d %q", code, body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 1 || asked[0] != net.JoinHostPort(h, port) {
		t.Fatalf("upstream asked for %q", asked)
	}
}
