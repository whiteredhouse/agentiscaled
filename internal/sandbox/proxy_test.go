package sandbox

import (
	"context"
	"net/netip"
	"strings"
	"testing"
)

func TestProxyAllowList(t *testing.T) {
	p := &Proxy{Allow: []string{"api.anthropic.com", "*.github.com", "example.com:8443"}}
	for _, c := range []struct {
		host, port string
		want       bool
	}{
		{"api.anthropic.com", "443", true},
		{"api.anthropic.com", "22", false},
		{"evil-api.anthropic.com", "443", false},
		{"uploads.github.com", "443", true},
		{"github.com", "443", false},
		{"example.com", "8443", true},
		{"example.com", "443", false},
	} {
		if got := p.allowed(c.host, c.port); got != c.want {
			t.Errorf("%s:%s: got %v", c.host, c.port, got)
		}
	}
}

func TestProxyRefusesNodeSideAddresses(t *testing.T) {
	p := &Proxy{}
	for _, a := range []string{"127.0.0.1", "10.1.2.3", "192.168.1.1", "172.16.0.1", "169.254.169.254",
		"100.100.100.100", "0.0.0.0", "::1", "fd00::1", "fe80::1", "::ffff:127.0.0.1"} {
		if !p.addrRefused(netip.MustParseAddr(a)) {
			t.Errorf("%s allowed", a)
		}
	}
	if p.addrRefused(netip.MustParseAddr("93.184.215.14")) {
		t.Error("a public address refused")
	}
	p.AllowAddrs = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	if p.addrRefused(netip.MustParseAddr("10.1.2.3")) {
		t.Error("AllowAddrs ignored")
	}
}

// TestProxyRefusesNameToLoopback: an allowed name that resolves to the
// node's own loopback is refused at dial time.
func TestProxyRefusesNameToLoopback(t *testing.T) {
	p := &Proxy{Allow: []string{"localhost"}}
	_, err := p.dial(context.Background(), "localhost", "443")
	if err == nil || !strings.Contains(err.Error(), "may not reach") {
		t.Fatalf("got %v", err)
	}
}
