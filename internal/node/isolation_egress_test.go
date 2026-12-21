package node

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/agentmesh/api"
	meshnode "github.com/google/agentmesh/export/node"
)

func TestNativeSandboxEgressCeilingUsesExplicitPorts(t *testing.T) {
	allowed := sandboxGatewayAllowHosts()
	for _, host := range allowed {
		if _, _, err := net.SplitHostPort(host); err != nil {
			t.Errorf("gateway ceiling contains a portless entry %q", host)
		}
	}
	for _, host := range []string{"api.anthropic.com", "claude.ai", "platform.claude.com", "api.openai.com", "chatgpt.com"} {
		for _, port := range []string{"80", "443"} {
			entry := net.JoinHostPort(host, port)
			if !slices.Contains(allowed, entry) {
				t.Errorf("gateway ceiling missing %q", entry)
			}
		}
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
	t.Cleanup(func() { _ = gateway.Close(context.Background()) })
	prepare := func(runtime string) (meshnode.ProxySession, string) {
		t.Helper()
		session, err := gateway.PrepareProxySession(&api.CreateWrapSessionRequest{EnableProxy: true}, meshnode.ProxySessionPolicy{
			Run: runtime, Agent: runtime, AllowHosts: isolationManifests[runtime].providerHosts,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { gateway.RevokeWrapSession(session.ID) })
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if err := gateway.BindProxySession(session.ID, ln); err != nil {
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
	t.Cleanup(func() { _ = gateway.Close(context.Background()) })
	session, err := gateway.PrepareProxySession(&api.CreateWrapSessionRequest{EnableProxy: true}, meshnode.ProxySessionPolicy{})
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
	if err := gateway.BindProxySession(session.ID, ln); err == nil {
		t.Fatal("revoked preparation accepted a listener")
	}
}
