package node

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A runtime that starts its first model request without waiting for its
// MCP servers (grok) finds the network's tools at once, while the bridge
// is still reaching the node, and a call made meanwhile waits for it.
func TestNetworkBridgeAnswersBeforeTheNode(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	network, calls := fakeNodeNetworkServer(t)
	g, err := network.grantFor("caller", "t-slow")
	if err != nil {
		t.Fatal(err)
	}
	defer g.begin(ctx, "turn-token", time.Now().Add(time.Minute))()
	ticket, _, err := network.ticket(g)
	if err != nil {
		t.Fatal(err)
	}
	// A node slow to take the ticket: it is held until release.
	target, err := url.Parse(network.url)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: target.Scheme, Host: target.Host})
	proxy.FlushInterval = -1
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == networkTicketPath {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	defer slow.Close()

	ticketFile := filepath.Join(t.TempDir(), "ticket")
	write(t, ticketFile, ticket)
	toBridge, bridgeIn := io.Pipe()
	bridgeOut, fromBridge := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- RunNetworkBridge(ctx, []string{"-url", slow.URL + "/mcp", "-ticket-file", ticketFile}, toBridge, fromBridge)
		fromBridge.Close()
	}()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "grok", Version: "1"}, nil).
		Connect(ctx, &mcp.IOTransport{Reader: bridgeOut, Writer: bridgeIn}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !hasTool(tools.Tools, "list_agents") {
		t.Fatalf("the bridge lists %d tools before it reaches the node, without list_agents", len(tools.Tools))
	}
	called := make(chan error, 1)
	go func() {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_agents"})
		if err == nil && res.IsError {
			err = io.ErrUnexpectedEOF
		}
		called <- err
	}()
	select {
	case err := <-called:
		t.Fatalf("list_agents answered before the bridge reached the node: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-called; err != nil {
		t.Fatalf("list_agents through the bridge: %v", err)
	}
	if got := calls(); got == "" {
		t.Error("the call never reached the node")
	}
	session.Close()
	if err := <-done; err != nil {
		t.Errorf("bridge: %v", err)
	}
}

// The tools the bridge serves before it reaches the node are the node's
// own: same names, descriptions and schemas.
func TestNetworkBridgeToolsAreTheNodes(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	network, _ := fakeNodeNetworkServer(t)
	g, err := network.grantFor("caller", "t-tools")
	if err != nil {
		t.Fatal(err)
	}
	defer g.begin(ctx, "turn-token", time.Now().Add(time.Minute))()
	ticket, _, err := network.ticket(g)
	if err != nil {
		t.Fatal(err)
	}
	node, err := connectNode(ctx, network.url, ticket)
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	served, err := node.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	static, err := networkTools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(static)
	want, _ := json.Marshal(served.Tools)
	if string(got) != string(want) {
		t.Errorf("the bridge serves\n%s\nthe node serves\n%s", got, want)
	}
}

// A bridge whose ticket is refused answers a call with that refusal and
// ends with it.
func TestNetworkBridgeRefusedTicket(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	network, _ := fakeNodeNetworkServer(t)
	ticketFile := filepath.Join(t.TempDir(), "ticket")
	write(t, ticketFile, "not-a-ticket")
	toBridge, bridgeIn := io.Pipe()
	bridgeOut, fromBridge := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- RunNetworkBridge(ctx, []string{"-url", network.url, "-ticket-file", ticketFile}, toBridge, fromBridge)
		fromBridge.Close()
	}()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "grok", Version: "1"}, nil).
		Connect(ctx, &mcp.IOTransport{Reader: bridgeOut, Writer: bridgeIn}, nil)
	if err == nil {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_agents"})
		if err == nil && !res.IsError {
			t.Error("a call went through on a refused ticket")
		}
		session.Close()
	}
	if err := <-done; err == nil {
		t.Error("the bridge ended without the refusal")
	}
}

func hasTool(tools []*mcp.Tool, name string) bool {
	for _, tool := range tools {
		if tool.Name == name {
			return true
		}
	}
	return false
}
