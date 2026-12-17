package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// githubRelay is the node's way to GitHub for one event when the control
// service reads GitHub for it (inboxEvent.GitHubReads): every read goes,
// signed with the event's lease, to the control service, which makes it
// with a read-only token the node never holds and hands back GitHub's
// answer as it came. The repository's archive comes back as GitHub's
// redirect to a short-lived link that holds its own access, which the
// node downloads from GitHub itself.
type githubRelay struct {
	inbox inboxClient
	lease inboxLease
}

// githubRelayedHeader marks the control service's answer to a read as
// GitHub's, relayed; one without it is the service's own, such as a
// refusal.
const githubRelayedHeader = "Agentiscale-GitHub-Relayed"

// githubRead is a read the node asks the control service to make: a GET
// of path, or a GraphQL query (body) posted to /graphql.
type githubRead struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Accept string `json:"accept,omitempty"`
	Body   any    `json:"body,omitempty"`
}

// relayed has the control service make the read of method, path and
// body, with accept, for tok's event, and returns GitHub's answer, whose
// body the caller closes, whatever its status. The control service's own
// refusal fails with an *inboxError. A redirect away from GitHub's API,
// such as the archive's, is followed here, without any access of the
// node's: the link holds its own.
func (g githubAPI) relayed(ctx context.Context, tok githubToken, method, path, accept string, body any) (*http.Response, error) {
	raw, err := json.Marshal(githubRead{Method: method, Path: path, Accept: accept, Body: body})
	if err != nil {
		return nil, err
	}
	r := tok.relay
	leases := []inboxLease{r.lease}
	req, err := r.inbox.request(ctx, "/v1/node-inbox/github/read", func(pid string, ts int64) []byte {
		return fmt.Appendf(inboxLeasesPayload("agentiscale-node-inbox-github-read", r.inbox.network, pid, ts, leases), "\n%s", sha256Hex(string(raw)))
	}, map[string]any{"leases": leases, "read": json.RawMessage(raw)})
	if err != nil {
		return nil, err
	}
	client := *g.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.Header.Get(githubRelayedHeader) == "" {
		defer resp.Body.Close()
		return nil, inboxErrorOf(resp)
	}
	if resp.StatusCode < 300 || resp.StatusCode > 399 || resp.Header.Get("Location") == "" {
		return resp, nil
	}
	resp.Body.Close()
	link, err := g.relayedLink(resp.Header.Get("Location"), r.inbox.control)
	if err != nil {
		return nil, err
	}
	get, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	// Each further hop is held to the same: HTTPS, away from the control
	// service, a few at most.
	follow := *g.http
	follow.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= githubMaxLinkHops {
			return errors.New("GitHub's link redirected too many times")
		}
		_, err := g.relayedLink(next.URL.String(), r.inbox.control)
		return err
	}
	return follow.Do(get)
}

// githubMaxLinkHops bounds the requests made to follow a relayed read's
// link, its own redirects included.
const githubMaxLinkHops = 3

// relayedLink checks location, where GitHub redirected a relayed read: an
// absolute link over HTTPS, or HTTP when the control service is reached
// over HTTP (a test), to another host than the control service.
func (g githubAPI) relayedLink(location, control string) (string, error) {
	u, err := url.Parse(location)
	if err != nil || u.Host == "" || u.User != nil {
		return "", errors.New("GitHub redirected the read to no link the node follows")
	}
	c, _ := url.Parse(control)
	if u.Scheme != "https" && !(u.Scheme == "http" && c != nil && c.Scheme == "http") {
		return "", errors.New("GitHub redirected the read to a link that isn't HTTPS")
	}
	if origin(u) == "" {
		return "", errors.New("GitHub redirected the read to a link with no port the node reads")
	}
	if c != nil && origin(u) == origin(c) {
		return "", errors.New("GitHub redirected the read to the control service")
	}
	return u.String(), nil
}

// origin is where u goes, compared as HTTP compares origins' hosts: its
// host name in lower case, without a final dot, or its IP address in one
// form, and its port as a number, the scheme's default when it names none;
// "" for a port that is no number.
func origin(u *url.URL) string {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	port := 0
	switch p := u.Port(); {
	case p != "":
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil {
			return ""
		}
		port = int(n)
	case strings.EqualFold(u.Scheme, "https"):
		port = 443
	case strings.EqualFold(u.Scheme, "http"):
		port = 80
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}
