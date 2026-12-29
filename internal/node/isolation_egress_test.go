package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/agentmesh/sdk/meshnet"
)

// Every runtime reaches its provider only through its run's relay: an
// address in the egress would be a way around it.
func TestNativeSandboxEgressAllowsNoProvider(t *testing.T) {
	for runtime, manifest := range isolationManifests {
		if manifest.relay == nil || len(manifest.providerHosts) > 0 {
			t.Errorf("%s reaches its provider without a relay, at %q", runtime, manifest.providerHosts)
		}
	}
	if ceiling := sandboxEgressCeiling(); len(ceiling) > 0 {
		t.Errorf("the egress allows %q", ceiling)
	}
}

func TestNativeSandboxEgressSessions(t *testing.T) {
	// Any permitted outbound connection would reach this fixture, never an
	// external service. The requests below must all be refused before dialing.
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(upstream.Close)
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	gateway, err := newSandboxEgressGateway(t.Context(), u)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gateway.Close() })
	prepare := func(runtime string) (*meshnet.EgressSession, string) {
		t.Helper()
		session, err := gateway.PrepareSession(meshnet.EgressSessionPolicy{
			Owner: runtime, Labels: map[string]string{"agent": runtime}, AllowHosts: isolationManifests[runtime].providerHosts,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { gateway.RevokeSession(session.ID) })
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if err := gateway.BindSession(session.ID, ln); err != nil {
			t.Fatal(err)
		}
		return session, ln.Addr().String()
	}
	claude, claudeAddr := prepare("claude")
	codex, codexAddr := prepare("codex")
	check := func(addr, credential, target string, want int) {
		t.Helper()
		proxyURL := &url.URL{Scheme: "http", Host: addr, User: url.UserPassword("run", credential)}
		client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true}}
		response, err := client.Get(target)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("proxy response for %s = %d, want %d", target, response.StatusCode, want)
		}
	}
	check(claudeAddr, claude.Credential, "http://api.openai.com/", http.StatusForbidden)
	check(claudeAddr, codex.Credential, "http://api.openai.com/", http.StatusProxyAuthRequired)
	check(codexAddr, codex.Credential, "http://api.anthropic.com/", http.StatusForbidden)
	(&runSandbox{egress: gateway, proxySession: claude, tmp: t.TempDir()}).close()
	select {
	case <-claude.Done:
	default:
		t.Fatal("sandbox close returned before its proxy session closed")
	}
	if conn, err := net.DialTimeout("tcp", claudeAddr, time.Second); err == nil {
		_ = conn.Close()
		t.Fatal("sandbox close left its listener open")
	}
	check(codexAddr, codex.Credential, "http://api.anthropic.com/", http.StatusForbidden)
	if upstreamCalls.Load() != 0 {
		t.Fatal("refused requests reached the upstream")
	}
}

func TestNativeSandboxEgressPreparationRollback(t *testing.T) {
	gateway, err := newSandboxEgressGateway(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gateway.Close() })
	session, err := gateway.PrepareSession(meshnet.EgressSessionPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	(&runSandbox{egress: gateway, proxySession: session, tmp: t.TempDir()}).close()
	select {
	case <-session.Done:
	default:
		t.Fatal("sandbox preparation rollback left its session live")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := gateway.BindSession(session.ID, ln); err == nil {
		t.Fatal("revoked preparation accepted a listener")
	}
}

// A proxy setting the node's egress proxy can't use makes an os agent
// unavailable when the node starts it, with why, and runs none of its CLI,
// rather than leaving it advertised while each turn fails.
func TestAnOSAgentWithABadEgressProxyIsUnavailable(t *testing.T) {
	available := sandboxAvailable
	t.Cleanup(func() { sandboxAvailable = available })
	sandboxAvailable = func() error { return nil }
	if err := isolationRefusal(agentConfig{Runtime: "claude", OwnConfig: true}); err != nil {
		t.Skipf("the node can't hold claude at os here: %v", err)
	}
	egress := testEgress(t)
	egress.start = func() (*meshnet.EgressProxy, error) {
		return nil, errors.New("sandbox egress: the proxy in HTTPS_PROXY can't be used: must be an http:// proxy URL")
	}
	ran := filepath.Join(t.TempDir(), "ran")
	cli := filepath.Join(fakeDir(t), "claude")
	if err := writeExecutable(cli, []byte("#!/bin/sh\ntouch "+shellQuote(ran)+"\necho 9.9.9\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	c := config{dataDir: data, agents: []agentConfig{{Runtime: "claude", Name: "claude-os", UID: "claude-os", Command: cli, Dir: t.TempDir(), OwnConfig: true}}}
	agents, err := newAgents(t.Context(), &c, egress)
	if err != nil {
		t.Fatal(err)
	}
	a := agents[0].svc.activity()
	if a.State != activityUnavailable || !strings.Contains(a.Unavailable, "HTTPS_PROXY") {
		t.Errorf("agent with a bad egress proxy shows as %s %q", a.State, a.Unavailable)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the agent's CLI ran")
	}
}

// The node's egress proxy goes through the proxy its environment names for
// the runs' destinations, read as Go and curl read it for https, and
// refuses one it can't use naming the variable, never its value.
func TestSandboxEgressUpstreamFromEnvironment(t *testing.T) {
	vars := []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy", "REQUEST_METHOD"}
	for _, c := range []struct {
		what     string
		env      map[string]string
		upstream string // the upstream's host, "" for none
		err      string // "" when the proxy starts
	}{
		{"no proxy", nil, "", ""},
		{"a proxy URL", map[string]string{"HTTPS_PROXY": "http://proxy.example:3128"}, "proxy.example:3128", ""},
		{"host and port alone, as curl takes it", map[string]string{"HTTPS_PROXY": "proxy.example:3128"}, "proxy.example:3128", ""},
		{"the lower-case variable first", map[string]string{"https_proxy": "http://lower.example:1", "HTTPS_PROXY": "http://upper.example:1"}, "lower.example:1", ""},
		{"HTTP_PROXY is not for https", map[string]string{"HTTP_PROXY": "http://proxy.example:3128"}, "", ""},
		{"every destination exempt", map[string]string{"HTTPS_PROXY": "http://proxy.example:3128", "NO_PROXY": "*"}, "", ""},
		{"some destinations exempt", map[string]string{"HTTPS_PROXY": "http://proxy.example:3128", "NO_PROXY": "claude.ai,.openai.com"}, "proxy.example:3128", ""},
		{"a TLS proxy", map[string]string{"HTTPS_PROXY": "https://user:secret@proxy.example:3128"}, "", "the proxy in HTTPS_PROXY can't be used"},
		{"a proxy with a path", map[string]string{"HTTPS_PROXY": "http://proxy.example:3128/path?token=secret"}, "", "with no path"},
		{"not a URL", map[string]string{"https_proxy": "http://proxy.example:3128/%zz?token=secret"}, "", "https_proxy is not a proxy URL"},
		{"no kind of proxy", map[string]string{"HTTPS_PROXY": "ftp://proxy.example:3128"}, "", "HTTPS_PROXY is not a proxy URL"},
		{"no host", map[string]string{"HTTPS_PROXY": "http://"}, "", "HTTPS_PROXY is not a proxy URL"},
	} {
		t.Run(c.what, func(t *testing.T) {
			for _, k := range vars {
				t.Setenv(k, c.env[k])
			}
			hosts := []string{"claude.ai", "api.openai.com", "chatgpt.com"}
			upstream, _, err := sandboxEgressUpstream(hosts)
			switch {
			case c.err != "":
			case err == nil && c.upstream == "" && upstream != nil:
				t.Errorf("upstream %s, want none", upstream.Host)
			case err == nil && c.upstream != "" && (upstream == nil || upstream.Host != c.upstream):
				t.Errorf("upstream %v, want %s", upstream, c.upstream)
			}
			p, err := startSandboxEgress(hosts)
			if p != nil {
				_ = p.Close()
			}
			switch {
			case c.err == "" && err != nil:
				t.Errorf("start: %v", err)
			case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
				t.Errorf("start: %v, want %q", err, c.err)
			case err != nil && (strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "proxy.example")):
				t.Errorf("start: the error shows the setting: %v", err)
			}
		})
	}
}

// Every refusal is in the node's log, whatever the log level.
func TestNativeSandboxEgressLogsEveryRefusal(t *testing.T) {
	var out bytes.Buffer
	var mu sync.Mutex
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(writerFunc(func(b []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return out.Write(b) }))
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(prevOut); log.SetFlags(prevFlags) })
	gateway, err := newSandboxEgressGateway(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	session, err := gateway.PrepareSession(meshnet.EgressSessionPolicy{
		Owner: "run-1", Labels: map[string]string{"agent": "claude", "task": "t1"}, AllowHosts: isolationManifests["claude"].providerHosts,
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := gateway.BindSession(session.ID, ln); err != nil {
		t.Fatal(err)
	}
	proxyURL := &url.URL{Scheme: "http", Host: ln.Addr().String(), User: url.UserPassword("run", session.Credential)}
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true}}
	const refusals = 20
	for i := range refusals {
		resp, err := client.Get(fmt.Sprintf("http://refused-%d.example/", i))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	// Close returns once every queued decision has been delivered.
	if err := gateway.Close(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if n := strings.Count(out.String(), "egress: run run-1 agent claude task t1: GET refused-"); n != refusals {
		t.Fatalf("the log has %d of %d refusals:\n%s", n, refusals, out.String())
	}
}

// Stopping a node's egress proxy, as the node does when it stops its
// agents, delivers every queued refusal to the log, ends every session, and
// refuses later runs of that node.
func TestNodeEgressCloseDeliversRefusals(t *testing.T) {
	var out bytes.Buffer
	var mu sync.Mutex
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(writerFunc(func(b []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return out.Write(b) }))
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(prevOut); log.SetFlags(prevFlags) })
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		t.Setenv(k, "")
	}
	egress := testEgress(t)
	gateway, err := egress.proxy()
	if err != nil {
		t.Fatal(err)
	}
	session, addr := bindTestEgressSession(t, gateway, "run-2")
	client := testEgressClient(addr, session.Credential)
	const refusals = 5
	for i := range refusals {
		resp, err := client.Get(fmt.Sprintf("http://refused-%d.example/", i))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	egress.close(t.Context())
	select {
	case <-session.Done:
	default:
		t.Error("the run's session outlived the proxy")
	}
	if _, err := egress.proxy(); !errors.Is(err, errEgressStopped) {
		t.Errorf("a run after the node stopped its agents: %v, want errEgressStopped", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if n := strings.Count(out.String(), "egress: run run-2 "); n != refusals {
		t.Fatalf("the log has %d of %d refusals:\n%s", n, refusals, out.String())
	}
}

// Each node owns its egress proxy: a node started after another in the same
// process stopped gets a proxy of its own, which serves its runs.
func TestEachNodeOwnsItsEgress(t *testing.T) {
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		t.Setenv(k, "")
	}
	first := newNodeEgress()
	if _, err := first.proxy(); err != nil {
		t.Fatal(err)
	}
	first.close(t.Context())
	second := testEgress(t)
	gateway, err := second.proxy()
	if err != nil {
		t.Fatalf("the second node's egress: %v", err)
	}
	session, addr := bindTestEgressSession(t, gateway, "run-3")
	resp, err := testEgressClient(addr, session.Credential).Get("http://refused.example/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("the second node's proxy answered %d, want 403", resp.StatusCode)
	}
}

// A node's egress proxy starts once, on first use; a start that fails fails
// every later use the same way, without starting again.
func TestNodeEgressStartsOnce(t *testing.T) {
	egress := testEgress(t)
	var starts int
	egress.start = func() (*meshnet.EgressProxy, error) {
		starts++
		return nil, errors.New("sandbox egress: the proxy in HTTPS_PROXY can't be used")
	}
	for range 3 {
		if _, err := egress.proxy(); err == nil || !strings.Contains(err.Error(), "HTTPS_PROXY") {
			t.Fatalf("proxy() = %v", err)
		}
	}
	if starts != 1 {
		t.Fatalf("started %d times, want once", starts)
	}
}

// The node checks an os agent for a command with its own egress proxy, the
// one the agent's runs would use: a later change of the node's environment,
// as a reload's reading of the owner's shell can make, changes neither.
func TestNodeChecksUseTheNodesEgress(t *testing.T) {
	available := sandboxAvailable
	t.Cleanup(func() { sandboxAvailable = available })
	sandboxAvailable = func() error { return nil }
	a := agentConfig{Runtime: "claude", Name: "helper", Command: filepath.Join(fakeDir(t), "claude"), Dir: t.TempDir(), OwnConfig: true}
	if err := isolationRefusal(a); err != nil {
		t.Skipf("the node can't hold claude at os here: %v", err)
	}
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		t.Setenv(k, "")
	}
	data := t.TempDir()
	egress := testEgress(t)
	var starts int
	start := egress.start
	egress.start = func() (*meshnet.EgressProxy, error) { starts++; return start() }
	if _, err := egress.proxy(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HTTPS_PROXY", "https://user:secret@proxy.example:3128")
	if c := checkHere(t.Context(), a, data, egress); strings.Contains(c.Err, "egress") {
		t.Errorf("the node's check used a proxy setting its runs don't: %q", c.Err)
	}
	if starts != 1 {
		t.Errorf("the node's egress proxy started %d times, want once", starts)
	}

	broken := testEgress(t)
	broken.start = func() (*meshnet.EgressProxy, error) {
		return nil, errors.New("sandbox egress: the proxy in HTTPS_PROXY can't be used")
	}
	if c := checkHere(t.Context(), a, data, broken); !strings.Contains(c.Err, "the proxy in HTTPS_PROXY can't be used") {
		t.Errorf("a check on a node whose egress can't start: %q", c.Err)
	}
}

func bindTestEgressSession(t *testing.T, gateway *meshnet.EgressProxy, owner string) (*meshnet.EgressSession, string) {
	t.Helper()
	session, err := gateway.PrepareSession(meshnet.EgressSessionPolicy{Owner: owner, AllowHosts: isolationManifests["claude"].providerHosts})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := gateway.BindSession(session.ID, ln); err != nil {
		t.Fatal(err)
	}
	return session, ln.Addr().String()
}

func testEgressClient(addr, credential string) *http.Client {
	proxyURL := &url.URL{Scheme: "http", Host: addr, User: url.UserPassword("run", credential)}
	return &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true}}
}

// testEgress is a node's egress proxy for a test, closed when it ends.
func testEgress(t testing.TB) *nodeEgress {
	e := newNodeEgress()
	t.Cleanup(func() { e.close(context.Background()) })
	return e
}
