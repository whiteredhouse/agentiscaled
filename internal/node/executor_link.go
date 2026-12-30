package node

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-yamux/v5"
)

// The link (agentiscale-link/1): the executor dials the link's URL with
// TLS 1.3, trusting only the link's CA, and asks to upgrade
//
//	GET /v1/link HTTP/1.1
//	Authorization: Bearer <link token>
//	Connection: Upgrade
//	Upgrade: agentiscale-link/1
//
// On 101 the connection carries a yamux session, the executor its client.
// Every stream is an HTTP/1.1 connection in the direction it was opened:
// the far end opens one for each call to the agent, the executor one for
// each call it makes out (the node API, and the link's own paths below).

// linkProtocol names the link's protocol in the upgrade.
const linkProtocol = "agentiscale-link/1"

// Paths the far end serves on the link for the executor.
const (
	linkInfoPath    = "/v1/link/info"
	linkServicePath = "/v1/link/service"
	linkSignPath    = "/v1/link/sign"
	linkDrainPath   = "/v1/link/drain"
	// linkAgentCredentialPath trades an agent token for the link's
	// agent's own credential.
	linkAgentCredentialPath = "/v1/link/agent-credential"
)

// linkRedialFor bounds how long the executor tries to open its link again
// after it dropped, counted from the drop: the backoff before the first
// try is part of it.
var linkRedialFor = time.Minute

// linkOpenFor bounds how long the executor tries to open its link while
// the failure can clear (linkCanClear), the last try included.
var linkOpenFor = 3 * time.Minute

// A link that drops sooner than linkStableFor after it opened is opened
// again only after a backoff, from linkRedialMin doubling up to
// linkRedialMax, so that a far end that takes the link and drops it at
// once is not dialled in a loop. One that stayed up that long starts the
// backoff again.
var (
	linkStableFor = 30 * time.Second
	linkRedialMin = time.Second
	linkRedialMax = 15 * time.Second
)

// linkConfig is where the link is and what opens it.
type linkConfig struct {
	url   *url.URL
	token string
	tls   *tls.Config
}

// newLinkConfig checks the link's URL and reads its CA.
func newLinkConfig(rawURL, token string, caPEM []byte) (linkConfig, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return linkConfig{}, fmt.Errorf("-link %q: want https://host:port", rawURL)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return linkConfig{}, errors.New("-link-ca-path: no certificate in the file")
	}
	return linkConfig{url: u, token: token, tls: &tls.Config{
		MinVersion: tls.VersionTLS13,
		RootCAs:    pool,
		ServerName: u.Hostname(),
		NextProtos: []string{"http/1.1"},
	}}, nil
}

// linkStatusError is the far end's refusal of a link.
type linkStatusError struct {
	status     int
	retryAfter time.Duration
	message    string
}

func (e *linkStatusError) Error() string {
	if e.message == "" {
		return fmt.Sprintf("the link answered %d %s", e.status, http.StatusText(e.status))
	}
	return fmt.Sprintf("the link answered %d %s: %s", e.status, http.StatusText(e.status), e.message)
}

// refused says the far end will not take this credential, now or later.
func (e *linkStatusError) refused() bool {
	return e.status == http.StatusUnauthorized || e.status == http.StatusForbidden || e.status == http.StatusConflict
}

// openLinkSession dials the link once and upgrades it to a yamux session.
func openLinkSession(ctx context.Context, c linkConfig) (*yamux.Session, error) {
	host := c.url.Host
	if c.url.Port() == "" {
		host = net.JoinHostPort(c.url.Hostname(), "443")
	}
	dialer := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}, Config: c.tls}
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.SetDeadline(time.Now()) })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	req := &http.Request{
		Method: http.MethodGet,
		URL:    &url.URL{Path: "/v1/link"},
		Host:   c.url.Host,
		Header: http.Header{
			"Authorization": {"Bearer " + c.token},
			"Connection":    {"Upgrade"},
			"Upgrade":       {linkProtocol},
		},
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
	}
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		conn.Close()
		e := &linkStatusError{status: resp.StatusCode, message: strings.TrimSpace(string(body))}
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s >= 0 {
			e.retryAfter = time.Duration(s) * time.Second
		}
		return nil, e
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), linkProtocol) {
		conn.Close()
		return nil, &linkUpgradeError{protocol: resp.Header.Get("Upgrade")}
	}
	_ = conn.SetDeadline(time.Time{})
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(&bufferedConn{Conn: conn, r: br}, cfg, nil)
	if err != nil {
		conn.Close()
		return nil, err
	}
	return sess, nil
}

// bufferedConn reads what the upgrade's reader holds before the rest of
// the connection.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// linkCanClear says whether a failed open of the link may succeed if
// tried again: the far end cannot serve it yet (503), or the network on
// the way failed (refused, reset, timed out, cut off). Any other answer, a
// certificate the link's CA does not vouch for, a TLS alert from the far
// end (such as no TLS 1.3), or another protocol does not change by itself.
func linkCanClear(err error) bool {
	var status *linkStatusError
	if errors.As(err, &status) {
		return status.status == http.StatusServiceUnavailable
	}
	var verify *tls.CertificateVerificationError
	var unknownCA x509.UnknownAuthorityError
	var badHost x509.HostnameError
	var invalid x509.CertificateInvalidError
	var record tls.RecordHeaderError
	var upgrade *linkUpgradeError
	switch {
	case errors.As(err, &verify), errors.As(err, &unknownCA), errors.As(err, &badHost), errors.As(err, &invalid),
		errors.As(err, &record), errors.As(err, &upgrade):
		return false
	}
	// Over TCP, crypto/tls reports the far end's alert as a "remote error".
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "remote error" {
		return false
	}
	return true
}

// linkUpgradeError is a far end that upgraded the connection to another
// protocol than the link's.
type linkUpgradeError struct{ protocol string }

func (e *linkUpgradeError) Error() string {
	return fmt.Sprintf("the link upgraded to %q, not %s", e.protocol, linkProtocol)
}

// openLink opens the link, trying again until deadline while the failure
// can clear (linkCanClear): a 503 after the wait it asks for, the network
// after a backoff. The deadline bounds each try too, so no try runs or
// succeeds past it. A refusal wraps errLinkRefused; any other failure ends
// it at once.
func openLink(ctx context.Context, open func(context.Context) (*yamux.Session, error), deadline time.Time) (*yamux.Session, error) {
	bounded, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	backoff := time.Second
	for {
		sess, err := open(bounded)
		if err == nil {
			if bounded.Err() != nil {
				// Opened as the deadline passed: too late.
				sess.Close()
				err = bounded.Err()
			} else {
				return sess, nil
			}
		}
		var status *linkStatusError
		if errors.As(err, &status) && status.refused() {
			return nil, fmt.Errorf("%w: %v", errLinkRefused, err)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if bounded.Err() != nil {
			return nil, fmt.Errorf("the link did not open in time: %w", err)
		}
		if !linkCanClear(err) {
			return nil, err
		}
		delay := backoff
		if errors.As(err, &status) && status.retryAfter > 0 {
			delay = status.retryAfter
		}
		backoff = min(backoff*2, 15*time.Second)
		if time.Now().Add(delay).After(deadline) {
			return nil, err
		}
		log.Printf("link: %v; trying again in %s", err, delay)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
}

// taskLink is the executor's link, opened again after it drops, up to
// linkRedialFor: the far end takes a new link with the same credential in
// place of the old one. Streams open on a link that dropped are lost.
type taskLink struct {
	open     func(context.Context) (*yamux.Session, error)
	accepted chan net.Conn
	done     chan struct{}
	ctx      context.Context
	stop     context.CancelFunc

	mu      sync.Mutex
	sess    *yamux.Session
	changed chan struct{} // closed when sess changes
	closed  bool
}

// dialTaskLink opens the link (openLink) and keeps it open.
func dialTaskLink(ctx context.Context, open func(context.Context) (*yamux.Session, error)) (*taskLink, error) {
	sess, err := openLink(ctx, open, time.Now().Add(linkOpenFor))
	if err != nil {
		return nil, err
	}
	life, stop := context.WithCancel(context.Background())
	l := &taskLink{open: open, accepted: make(chan net.Conn), done: make(chan struct{}), ctx: life, stop: stop, sess: sess, changed: make(chan struct{})}
	go l.run(sess)
	return l, nil
}

// run serves sess's streams and opens the link again once it drops,
// after a backoff when it dropped soon after it opened (linkStableFor).
func (l *taskLink) run(sess *yamux.Session) {
	defer close(l.done)
	var backoff time.Duration
	for {
		opened := time.Now()
		go l.acceptFrom(sess)
		select {
		case <-l.ctx.Done():
			sess.Close()
			return
		case <-sess.CloseChan():
		}
		dropped := time.Now()
		if dropped.Sub(opened) >= linkStableFor {
			backoff = 0
		} else {
			backoff = min(max(2*backoff, linkRedialMin), linkRedialMax)
		}
		log.Printf("link: dropped; opening it again in %s", backoff)
		select {
		case <-l.ctx.Done():
			return
		case <-time.After(backoff):
		}
		next, err := openLink(l.ctx, l.open, dropped.Add(linkRedialFor))
		if err != nil {
			if l.ctx.Err() == nil {
				log.Printf("link: lost: %v", err)
			}
			return
		}
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			next.Close()
			return
		}
		l.sess = next
		close(l.changed)
		l.changed = make(chan struct{})
		l.mu.Unlock()
		sess = next
	}
}

func (l *taskLink) acceptFrom(sess *yamux.Session) {
	for {
		conn, err := sess.Accept()
		if err != nil {
			return
		}
		select {
		case l.accepted <- conn:
		case <-l.ctx.Done():
			conn.Close()
			return
		}
	}
}

// Accept yields the next stream the far end opened.
func (l *taskLink) Accept() (net.Conn, error) {
	select {
	case conn := <-l.accepted:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close closes the link for good.
func (l *taskLink) Close() error {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.stop()
	<-l.done
	return nil
}

func (l *taskLink) Addr() net.Addr { return linkAddr{} }

// Done closes once the link is closed or lost for good.
func (l *taskLink) Done() <-chan struct{} { return l.done }

// DialNode opens a stream to the far end, on the link as it is now, or on
// the next one while it opens again.
func (l *taskLink) DialNode(ctx context.Context) (net.Conn, error) {
	for {
		l.mu.Lock()
		sess, changed := l.sess, l.changed
		l.mu.Unlock()
		if !sess.IsClosed() {
			s, err := sess.OpenStream(ctx)
			if err == nil {
				return s, nil
			}
			if !sess.IsClosed() {
				return nil, err
			}
		}
		select {
		case <-changed:
		case <-l.done:
			return nil, errLinkLost
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

type linkAddr struct{}

func (linkAddr) Network() string { return "agentiscale-link" }
func (linkAddr) String() string  { return linkProtocol }

// linkHTTP is an HTTP client whose every connection is a new stream to
// the far end of link.
func linkHTTP(link execLink) (*http.Client, *http.Transport) {
	t := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return link.DialNode(ctx)
		},
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
	}
	return &http.Client{Transport: t, Timeout: 30 * time.Second}, t
}

// linkInfo is what the far end says of the link (GET /v1/link/info).
type linkInfo struct {
	TaskID     string    `json:"task_id"`
	NetworkID  string    `json:"network_id"`
	PeerID     string    `json:"peer_id"`
	Agent      string    `json:"agent"`
	AgentID    string    `json:"agent_id"`
	ControlURL string    `json:"control_url"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// linkClient calls the far end's own paths.
type linkClient struct{ http *http.Client }

func (c linkClient) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://link"+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func (c linkClient) info(ctx context.Context) (linkInfo, error) {
	var info linkInfo
	err := c.do(ctx, http.MethodGet, linkInfoPath, nil, &info)
	return info, err
}

// setService tells the far end the agent's description and activity
// metadata, which it lists the agent with.
func (c linkClient) setService(ctx context.Context, description string, metadata map[string]string) error {
	return c.do(ctx, http.MethodPut, linkServicePath, map[string]any{"description": description, "metadata": metadata}, nil)
}

// drain asks the far end to send no more calls in, and returns once the
// calls in flight have ended.
func (c linkClient) drain(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, linkDrainPath, nil, nil)
}

// agentCredential trades an agent token from the control service for the
// agent's own credential (agentIdentity.exchange). The far end makes the
// exchange at the mesh with the node's key, as a node does itself
// (exchangeAgentToken), and only for a token that names the link's agent:
// a token for another agent is refused there. It also refuses a credential
// of no role, which the agent then waits out.
func (c linkClient) agentCredential(ctx context.Context, token string) (agentCredential, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var answer struct {
		Credential string    `json:"credential"`
		ExpiresAt  time.Time `json:"expires_at"`
	}
	if err := c.do(ctx, http.MethodPost, linkAgentCredentialPath, map[string]string{"token": token}, &answer); err != nil {
		return agentCredential{}, err
	}
	if raw, err := base64.StdEncoding.DecodeString(answer.Credential); err != nil || len(raw) == 0 || answer.ExpiresAt.IsZero() {
		return agentCredential{}, errors.New("the link answered without a credential")
	}
	return agentCredential{token: answer.Credential, expires: answer.ExpiresAt}, nil
}

// linkSigner signs with the node's key, which the far end holds: only the
// control service's node-API payloads for the link's node, which is peer.
type linkSigner struct {
	client linkClient
	peer   string
}

func (s linkSigner) Sign(payload []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var answer struct {
		PeerID    string `json:"peer_id"`
		Signature string `json:"signature"`
	}
	if err := s.client.do(ctx, http.MethodPost, linkSignPath, map[string]string{"payload": base64.RawURLEncoding.EncodeToString(payload)}, &answer); err != nil {
		return nil, err
	}
	if answer.PeerID != s.peer {
		return nil, fmt.Errorf("the link signed as %s, not as the node %s", answer.PeerID, s.peer)
	}
	sig, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(answer.Signature, "="))
	if err != nil || len(sig) == 0 {
		return nil, errors.New("the link's signature is not base64url")
	}
	return sig, nil
}
