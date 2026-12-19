package sandbox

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
	"strings"
	"time"
)

// Proxy is the node-owned HTTP proxy a run's traffic goes through: plain
// HTTP requests and CONNECT tunnels (TLS stays end to end). It allows only
// listed hosts and refuses addresses on the node's side of the internet
// (loopback, private, link-local and so cloud metadata, CGNAT and so
// tailnets), checking the address it actually dials, so a name that
// resolves to one is refused too.
type Proxy struct {
	// Allow lists hosts: "example.com", "*.example.com" (subdomains only)
	// or either with ":port". Without a port only 443 and 80 are allowed.
	Allow []string
	// AllowAddrs lists address ranges allowed despite the checks above.
	AllowAddrs []netip.Prefix
	// Upstream, when set, is an HTTP proxy all traffic goes through, for a
	// node that itself sits behind one. Addresses are then the upstream's
	// to check: this proxy does not resolve names.
	Upstream *url.URL
	// Map sends a host:port to another address, as a provider relay would
	// send the model host to itself. Tests use it to reach a stand-in.
	Map map[string]string
	// Token is the password a request must carry in Proxy-Authorization,
	// as user "run". On macOS the proxy listens on the node's loopback,
	// where other local processes could reach it.
	Token string
	// Log, when set, gets one line per decision.
	Log func(string)
}

// URL is the proxy address with its credential, as HTTPS_PROXY takes it.
func (p *Proxy) URL(hostport string) string {
	return "http://run:" + p.Token + "@" + hostport
}

// Env is what a run needs to send its traffic to the proxy at hostport.
func (p *Proxy) Env(hostport string) []string {
	u := p.URL(hostport)
	no := "localhost,127.0.0.1,::1"
	return []string{
		"HTTP_PROXY=" + u, "HTTPS_PROXY=" + u, "ALL_PROXY=" + u,
		"http_proxy=" + u, "https_proxy=" + u, "all_proxy=" + u,
		"NO_PROXY=" + no, "no_proxy=" + no,
		// Node's fetch ignores the variables above without this.
		"NODE_USE_ENV_PROXY=1",
	}
}

// Serve answers on ln in the background, until the returned server is
// closed. One Proxy can serve any number of runs, each on its own
// listener.
func (p *Proxy) Serve(ln net.Listener) *http.Server {
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 30 * time.Second}
	go srv.Serve(ln)
	return srv
}

func (p *Proxy) logf(format string, args ...any) {
	if p.Log != nil {
		p.Log(fmt.Sprintf(format, args...))
	}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !p.authorized(r) {
		w.Header().Set("Proxy-Authenticate", `Basic realm="agentiscale"`)
		http.Error(w, "proxy credential missing or wrong", http.StatusProxyAuthRequired)
		return
	}
	if r.Method == http.MethodConnect {
		p.connect(w, r)
		return
	}
	if !r.URL.IsAbs() || r.URL.Scheme != "http" {
		http.Error(w, "only absolute http:// requests and CONNECT", http.StatusBadRequest)
		return
	}
	p.forward(w, r)
}

func (p *Proxy) authorized(r *http.Request) bool {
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
	return subtle.ConstantTimeCompare(b, []byte("run:"+p.Token)) == 1
}

// hostPort gives a request target as host:port with a default port.
func hostPort(hostport, def string) (string, string, error) {
	h, port, err := net.SplitHostPort(hostport)
	if err != nil {
		h, port = hostport, def
	}
	h = strings.TrimSuffix(strings.ToLower(strings.Trim(h, "[]")), ".")
	if h == "" {
		return "", "", errors.New("no host")
	}
	return h, port, nil
}

// allowed says whether the Allow list names host:port.
func (p *Proxy) allowed(host, port string) bool {
	for _, a := range p.Allow {
		pat, pport, err := net.SplitHostPort(a)
		if err != nil {
			pat, pport = a, ""
		}
		pat = strings.ToLower(pat)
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

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// addrRefused says whether a dialled address is on the node's side.
func (p *Proxy) addrRefused(a netip.Addr) bool {
	a = a.Unmap()
	for _, pre := range p.AllowAddrs {
		if pre.Contains(a) {
			return false
		}
	}
	return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() || a.IsMulticast() || a.IsUnspecified() ||
		cgnat.Contains(a) || (a.Is4() && a.As4()[0] == 0)
}

// dial opens a connection to an allowed host:port, through Upstream when
// set, else to the first resolved address that passes the checks. It dials
// that checked address, never the name again, so a second answer to the
// same name cannot swap a private address in.
func (p *Proxy) dial(ctx context.Context, host, port string) (net.Conn, error) {
	target := net.JoinHostPort(host, port)
	if m, ok := p.Map[target]; ok {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", m)
	}
	if p.Upstream != nil {
		return p.dialUpstream(ctx, target)
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	var refused netip.Addr
	for _, a := range addrs {
		if p.addrRefused(a) {
			refused = a
			continue
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", netip.AddrPortFrom(a, mustPort(port)).String())
	}
	return nil, fmt.Errorf("%s resolves to %s, which runs may not reach", host, refused)
}

func mustPort(s string) uint16 {
	var n uint16
	fmt.Sscan(s, &n)
	return n
}

func (p *Proxy) dialUpstream(ctx context.Context, target string) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", p.Upstream.Host)
	if err != nil {
		return nil, err
	}
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: http.Header{}}
	if u := p.Upstream.User; u != nil {
		pw, _ := u.Password()
		req.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(u.Username()+":"+pw)))
	}
	if err := req.Write(c); err != nil {
		c.Close()
		return nil, err
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		c.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		c.Close()
		return nil, fmt.Errorf("upstream proxy: %s", resp.Status)
	}
	if br.Buffered() > 0 {
		c.Close()
		return nil, errors.New("upstream proxy sent data before the tunnel")
	}
	return c, nil
}

func (p *Proxy) connect(w http.ResponseWriter, r *http.Request) {
	host, port, err := hostPort(r.Host, "443")
	if err != nil || !p.allowed(host, port) {
		p.logf("refused CONNECT %s: not allowed", r.Host)
		http.Error(w, "host not allowed for this run", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	up, err := p.dial(ctx, host, port)
	cancel()
	if err != nil {
		p.logf("refused CONNECT %s: %v", r.Host, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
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
	p.logf("CONNECT %s", r.Host)
	io.WriteString(down, "HTTP/1.1 200 Connection established\r\n\r\n")
	go func() {
		// Bytes the client sent after its CONNECT line are already read.
		if n := brw.Reader.Buffered(); n > 0 {
			b, _ := brw.Reader.Peek(n)
			up.Write(b)
		}
		io.Copy(up, down)
		up.Close()
	}()
	io.Copy(down, up)
	down.Close()
}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request) {
	host, port, err := hostPort(r.URL.Host, "80")
	if err != nil || !p.allowed(host, port) {
		p.logf("refused %s %s: not allowed", r.Method, r.URL.Host)
		http.Error(w, "host not allowed for this run", http.StatusForbidden)
		return
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return p.dial(ctx, host, port)
		},
		DisableKeepAlives: true,
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	for _, h := range []string{"Proxy-Connection", "Connection", "Keep-Alive", "Te", "Trailer", "Upgrade"} {
		out.Header.Del(h)
	}
	resp, err := tr.RoundTrip(out)
	if err != nil {
		p.logf("refused %s %s: %v", r.Method, r.URL.Host, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	p.logf("%s %s", r.Method, r.URL.Host)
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
			w.Write(buf[:n])
			if fl != nil {
				fl.Flush() // keep server-sent events streaming
			}
		}
		if err != nil {
			return
		}
	}
}
