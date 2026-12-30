package node

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// modelGateway is the service an agent on a machine of its own reaches its
// model through (agentiscaled exec -model-gateway). It holds the model's
// real key and adds it to the agent's calls; the agent's runs get key, by
// which the gateway knows them and which is worth nothing elsewhere.
type modelGateway struct {
	url, key string
	// caPath, when set, is a file of CA certificates that the runs trust
	// for the gateway besides the usual ones.
	caPath string
}

// errNoGateway refuses a gateway to a runtime that can't be pointed at one.
var errNoGateway = errors.New("-model-gateway: this agent's runtime can't use a model gateway")

// newModelGateway checks a gateway's address and CA file; the caller adds
// its key.
func newModelGateway(rawURL, caPath string) (*modelGateway, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("-model-gateway: want https://host:port/path")
	}
	g := &modelGateway{url: strings.TrimSuffix(rawURL, "/")}
	if caPath == "" {
		return g, nil
	}
	pem, err := os.ReadFile(caPath)
	if err != nil {
		return nil, fmt.Errorf("-model-gateway-ca-path: %w", err)
	}
	if !x509.NewCertPool().AppendCertsFromPEM(pem) {
		return nil, errors.New("-model-gateway-ca-path: no certificate in the file")
	}
	// A run starts in the agent's directory.
	g.caPath, err = filepath.Abs(caPath)
	return g, err
}

// withoutProxies is environ without the variables that name a proxy.
func withoutProxies(environ []string) []string {
	return slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY":
			return true
		}
		return false
	})
}
