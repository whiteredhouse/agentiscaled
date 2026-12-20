package egress

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"math/rand/v2"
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

// These tests hold the rules of the package comment that make a revoke
// final (E3), the deadline a revoke (E4) and the endpoint's state safe at
// once (E5). Run them with -race.

// slowNames answers names after a hold: "stall.*" names until the lookup's
// context ends, every other name from table at once.
type slowNames struct {
	table   map[string]netip.Addr
	entered chan string
	// ended counts stalled lookups that saw their context end.
	ended atomic.Int32
}

func newSlowNames(table map[string]netip.Addr) *slowNames {
	return &slowNames{table: table, entered: make(chan string, 1024)}
}

func (n *slowNames) LookupNetIP(ctx context.Context, _, host string) ([]netip.Addr, error) {
	if strings.HasPrefix(host, "stall.") {
		n.entered <- host
		<-ctx.Done()
		time.Sleep(100 * time.Millisecond) // slow to return, as lookups can be
		n.ended.Add(1)
		return nil, ctx.Err()
	}
	if a, ok := n.table[host]; ok {
		return []netip.Addr{a}, nil
	}
	return nil, fmt.Errorf("no such host %s", host)
}

// upstreamProxy stands in for the node's own proxy: it tunnels CONNECTs
// to the address asked for, except to holdPort, whose handshake it never
// answers. It counts the connections it holds open.
type upstreamProxy struct {
	ln       net.Listener
	holdPort string
	accepted chan struct{}
	open     atomic.Int32
}

func newUpstream(t *testing.T, holdPort string) *upstreamProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := &upstreamProxy{ln: ln, holdPort: holdPort, accepted: make(chan struct{}, 1024)}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			u.open.Add(1)
			u.accepted <- struct{}{}
			go func() {
				defer u.open.Add(-1)
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				if _, port, _ := net.SplitHostPort(req.Host); port == u.holdPort {
					io.Copy(io.Discard, br) // until the proxy lets go
					return
				}
				out, err := net.Dial("tcp", req.Host)
				if err != nil {
					io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer out.Close()
				io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
				go func() { io.Copy(out, br); out.Close() }()
				io.Copy(c, out)
			}()
		}
	}()
	return u
}

func (u *upstreamProxy) url() *url.URL {
	return &url.URL{Scheme: "http", Host: u.ln.Addr().String()}
}

// ask sends a request through the endpoint at addr on a raw connection
// and returns the connection; CONNECT asks for a tunnel to target, GET
// for http://target/, POST for that with a body it never sends.
func ask(t *testing.T, addr, credential, method, target string) net.Conn {
	t.Helper()
	c, err := asked(addr, credential, method, target)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func asked(addr, credential, method, target string) (net.Conn, error) {
	c, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	auth := base64.StdEncoding.EncodeToString([]byte("run:" + credential))
	uri, body := target, ""
	if method != http.MethodConnect {
		uri = "http://" + target + "/"
	}
	if method == http.MethodPost {
		body = "Content-Length: 1000\r\n" // and none of it sent
	}
	fmt.Fprintf(c, "%s %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n%s\r\n", method, uri, target, auth, body)
	return c, nil
}

// revokeIn revokes e and fails unless Revoke returns within d.
func revokeIn(t *testing.T, e *Endpoint, d time.Duration) {
	t.Helper()
	returned := make(chan struct{})
	go func() { e.Revoke(); close(returned) }()
	select {
	case <-returned:
	case <-time.After(d):
		t.Fatalf("Revoke did not return within %v", d)
	}
}

// closedSoon fails unless open falls to zero within d.
func closedSoon(t *testing.T, what string, open *atomic.Int32, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for open.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := open.Load(); n > 0 {
		t.Fatalf("%s: %d connections still open %v after the revoke", what, n, d)
	}
}

// TestRevokeEndsAHandshakeWithTheUpstream: a connection to the node's
// own proxy whose CONNECT handshake is still under way is the run's from
// the moment it opens; revoking the run closes it at once, for a tunnel
// and for a forwarded request alike (E3).
func TestRevokeEndsAHandshakeWithTheUpstream(t *testing.T) {
	for _, method := range []string{http.MethodConnect, http.MethodGet} {
		t.Run(method, func(t *testing.T) {
			up := newUpstream(t, "4444")
			f := newFixture(newSlowNames(map[string]netip.Addr{"held.test": netip.MustParseAddr("127.0.0.1")}), loopback...)
			f.p.Upstream = up.url()
			e, addr := f.serve(t, Grant{Allow: []string{"held.test:4444"}, Credential: "c"})
			c := ask(t, addr, "c", method, "held.test:4444")
			defer c.Close()
			select {
			case <-up.accepted:
			case <-time.After(5 * time.Second):
				t.Fatal("the upstream got no connection")
			}
			revokeIn(t, e, 2*time.Second)
			closedSoon(t, "upstream", &up.open, time.Second)
		})
	}
}

// TestClientGoneEndsTheHandshake: a run that drops its request while the
// upstream handshake is under way ends that handshake; the connection
// out does not wait for the dial timeout.
func TestClientGoneEndsTheHandshake(t *testing.T) {
	up := newUpstream(t, "4444")
	f := newFixture(newSlowNames(map[string]netip.Addr{"held.test": netip.MustParseAddr("127.0.0.1")}), loopback...)
	f.p.Upstream = up.url()
	_, addr := f.serve(t, Grant{Allow: []string{"held.test:4444"}, Credential: "c"})
	c := ask(t, addr, "c", http.MethodGet, "held.test:4444")
	select {
	case <-up.accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream got no connection")
	}
	c.Close()
	closedSoon(t, "upstream", &up.open, 2*time.Second)
}

// TestRevokeEndsALookup: a name lookup still under way when the run is
// revoked ends before Revoke returns (E3), also for a request whose body
// the run has yet to send, which the HTTP server would not end itself.
func TestRevokeEndsALookup(t *testing.T) {
	for _, method := range []string{http.MethodConnect, http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			res := newSlowNames(nil)
			f := newFixture(res)
			e, addr := f.serve(t, Grant{Allow: []string{"stall.test"}, Credential: "c"})
			c := ask(t, addr, "c", method, "stall.test:443")
			defer c.Close()
			select {
			case <-res.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("no lookup")
			}
			revokeIn(t, e, 2*time.Second)
			if res.ended.Load() != 1 {
				t.Fatal("Revoke returned with a lookup of the run still under way")
			}
		})
	}
}

// TestDeadlineAtServe: a deadline already passed, or passing as the
// endpoint starts, revokes it whole, also while the node revokes it too
// (E4, E5).
func TestDeadlineAtServe(t *testing.T) {
	f := newFixture(&names{})
	for i := range 50 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		dl := time.Now().Add(time.Duration(i%5-2) * time.Microsecond)
		e, err := f.p.Serve(ln, Grant{Credential: "c", Deadline: dl})
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			go e.Revoke()
		}
		select {
		case <-e.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("the deadline did not revoke the endpoint")
		}
		if c, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
			c.Close()
			t.Fatal("the listener of an endpoint past its deadline accepts")
		}
	}
}

// TestRevokeReturnsWhenRevoked: every Revoke returns only once the
// endpoint is revoked whole, not only the first of them (E3).
func TestRevokeReturnsWhenRevoked(t *testing.T) {
	res := newSlowNames(nil)
	f := newFixture(res)
	e, addr := f.serve(t, Grant{Allow: []string{"stall.test"}, Credential: "c"})
	c := ask(t, addr, "c", http.MethodConnect, "stall.test:443")
	defer c.Close()
	<-res.entered
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			e.Revoke()
			select {
			case <-e.Done():
			default:
				t.Error("a Revoke returned before the endpoint was revoked")
			}
		})
	}
	wg.Wait()
}

// TestForwardDroppedDuringItsDial: a forwarded request the run drops
// while its connection out is still being made is safe: nothing of the
// request is written from another goroutine after its handler moved on
// (E5). The race detector sees it only when the two meet, so the test
// drops many. Run with -race.
func TestForwardDroppedDuringItsDial(t *testing.T) {
	h, port := site(t, "late")
	type hold struct{ entered, release chan struct{} }
	holds := map[string]hold{}
	res := resolverFunc(func(ctx context.Context, host string) ([]netip.Addr, error) {
		close(holds[host].entered)
		<-holds[host].release // a resolver slow to see its context end
		return addrs(h), nil
	})
	f := newFixture(res, loopback...)
	var allow []string
	for i := range 40 {
		name := fmt.Sprintf("late%d.test", i)
		holds[name] = hold{make(chan struct{}), make(chan struct{})}
		allow = append(allow, name+":"+port)
	}
	e, addr := f.serve(t, Grant{Allow: allow, Credential: "c"})
	var wg sync.WaitGroup
	for i := range 40 {
		name := fmt.Sprintf("late%d.test", i)
		wg.Go(func() {
			ctx, cancel := context.WithCancel(context.Background())
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+name+":"+port+"/", nil)
			errc := make(chan error, 1)
			go func() {
				resp, err := client(addr, "c").Do(req)
				if err == nil {
					resp.Body.Close()
				}
				errc <- err
			}()
			<-holds[name].entered
			cancel()
			<-errc
			close(holds[name].release)
		})
	}
	wg.Wait()
	revokeIn(t, e, 2*time.Second)
	time.Sleep(100 * time.Millisecond) // for a dial left behind to finish
}

type resolverFunc func(ctx context.Context, host string) ([]netip.Addr, error)

func (f resolverFunc) LookupNetIP(ctx context.Context, _, host string) ([]netip.Addr, error) {
	return f(ctx, host)
}

// streamSite streams to every request until its connection ends,
// counting the requests it is serving.
func streamSite(t *testing.T) (*httptest.Server, *atomic.Int32) {
	var open atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		open.Add(1)
		defer open.Add(-1)
		for {
			if _, err := io.WriteString(w, "x"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &open
}

// countingEcho echoes every connection, counting those open.
func countingEcho(t *testing.T) (net.Listener, *atomic.Int32) {
	var open atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			open.Add(1)
			go func() {
				defer open.Add(-1)
				io.Copy(c, c)
				c.Close()
			}()
		}
	}()
	return ln, &open
}

// TestRevokeUnderLoad: whatever a run has under way when it is revoked,
// tunnels moving bytes, forwarded responses streaming, lookups, dials and
// upstream handshakes, Revoke returns soon, and by then nothing of the run
// is left open anywhere: not at the sites, not at the upstream, not on the
// run's side, and the listener takes nothing more (E3). Run with -race.
func TestRevokeUnderLoad(t *testing.T) {
	for _, viaUpstream := range []bool{false, true} {
		name := "direct"
		if viaUpstream {
			name = "upstream"
		}
		t.Run(name, func(t *testing.T) {
			echo, echoOpen := countingEcho(t)
			stream, streamOpen := streamSite(t)
			_, echoPort, _ := net.SplitHostPort(echo.Addr().String())
			_, streamPort, _ := net.SplitHostPort(stream.Listener.Addr().String())
			local := netip.MustParseAddr("127.0.0.1")
			res := newSlowNames(map[string]netip.Addr{"echo.test": local, "stream.test": local, "held.test": local})
			var up *upstreamProxy
			if viaUpstream {
				up = newUpstream(t, "4444")
			}
			for round := range 10 {
				f := newFixture(res, loopback...)
				if up != nil {
					f.p.Upstream = up.url()
				}
				e, addr := f.serve(t, Grant{
					Allow:      []string{"echo.test:" + echoPort, "stream.test:" + streamPort, "held.test:4444", "stall.test"},
					Credential: "c",
				})
				var wg sync.WaitGroup
				var runSide sync.Map
				for i := range 24 {
					wg.Go(func() {
						method, target := http.MethodConnect, "echo.test:"+echoPort
						switch i % 4 {
						case 1:
							method, target = http.MethodGet, "stream.test:"+streamPort
						case 2:
							target = "stall.test:443"
						case 3:
							method, target = []string{http.MethodConnect, http.MethodGet}[i/4%2], "held.test:4444"
						}
						c, err := asked(addr, "c", method, target)
						if err != nil {
							return // the revoke came first
						}
						if i%4 == 0 {
							go func() {
								for {
									if _, err := io.WriteString(c, "ping\n"); err != nil {
										return
									}
									time.Sleep(time.Millisecond)
								}
							}()
						}
						runSide.Store(c, true)
						io.Copy(io.Discard, c)
					})
				}
				time.Sleep(time.Duration(rand.IntN(60)) * time.Millisecond)
				revokeIn(t, e, 3*time.Second)
				if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
					c.Close()
					t.Fatalf("round %d: the revoked endpoint's listener accepts", round)
				}
				// Every connection of the run's side ends: each reader
				// above returns.
				ended := make(chan struct{})
				go func() { wg.Wait(); close(ended) }()
				select {
				case <-ended:
				case <-time.After(3 * time.Second):
					t.Fatalf("round %d: a connection on the run's side stayed open", round)
				}
				runSide.Range(func(k, _ any) bool { k.(net.Conn).Close(); return true })
				closedSoon(t, "echo site", echoOpen, 2*time.Second)
				closedSoon(t, "stream site", streamOpen, 2*time.Second)
				if up != nil {
					closedSoon(t, "upstream", &up.open, 2*time.Second)
				}
			}
		})
	}
}
