//go:build linux || darwin

package sandbox

import (
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

// upstream points the proxy at AGENTISCALE_TEST_SANDBOX_UPSTREAM, for a
// test host that reaches the internet only through a proxy of its own, and
// passes that host's CA bundle into the run when it re-signs TLS.
func upstream(t *testing.T, p *Policy) {
	t.Helper()
	if s := os.Getenv("AGENTISCALE_TEST_SANDBOX_UPSTREAM"); s != "" {
		u, err := url.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		p.Proxy.Upstream = u
	}
	for _, k := range []string{"SSL_CERT_FILE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"} {
		if v := os.Getenv(k); v != "" {
			p.Env = append(p.Env, k+"="+v)
			p.Read = append(p.Read, filepath.Dir(v))
		}
	}
}
