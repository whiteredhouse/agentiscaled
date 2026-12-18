package node

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// networkBridgeCommand is the hidden agentiscaled command that serves a run
// the network's agents on stdio (RunNetworkBridge).
const networkBridgeCommand = "network-bridge"

// RunNetworkBridge is `agentiscaled network-bridge -url URL [-ticket-file
// FILE]`: it serves one hosted run the network's other agents as an MCP
// server on stdio, for a runtime that starts only stdio MCP servers, or
// starts them from a configuration the agent itself can read (agy,
// opencode).
// The bridge reads a one-time ticket from FILE, which it then removes, or
// else from AGENTISCALE_NETWORK_TICKET (an ACP agent's stdio server), so
// that it is in no process list, and exchanges it at the node for a bearer
// of its own for the run's grant, which stays in the bridge's memory.
// Whoever redeems a ticket first spends it. The node drops a ticket still
// unspent when it expires or its task ends, and for agy and opencode,
// when the turn ends, also the bearer it redeemed.
// The bridge answers the runtime at once, with the network's tools as this
// agentiscaled serves them (networkTools), and redeems the ticket and
// connects to the node behind them: a runtime that starts its first model
// request without waiting for its MCP servers still finds the tools,
// and a call made before the bridge reaches the node waits for it. A bridge
// that cannot reach the node, or whose ticket is refused, ends with that
// error.
func RunNetworkBridge(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet(networkBridgeCommand, flag.ContinueOnError)
	endpoint := fs.String("url", "", "the run's network MCP endpoint on this node")
	ticketFile := fs.String("ticket-file", "", "the file that holds the run's one-time ticket, removed once read")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if err := loopbackEndpoint(*endpoint); err != nil {
		return err
	}
	ticket := os.Getenv(networkTicketEnv)
	os.Unsetenv(networkTicketEnv)
	if *ticketFile != "" {
		b, err := os.ReadFile(*ticketFile)
		if err != nil {
			return fmt.Errorf("read the ticket: %w", err)
		}
		os.Remove(*ticketFile)
		ticket = string(b)
	}
	if ticket = strings.TrimSpace(ticket); ticket == "" {
		return errors.New("no ticket: give -ticket-file or " + networkTicketEnv)
	}
	return bridgeNetwork(ctx, &mcp.IOTransport{Reader: io.NopCloser(stdin), Writer: nopWriteCloser{stdout}}, *endpoint, ticket)
}

// loopbackEndpoint checks that endpoint is a node's network endpoint, on a
// loopback address, so that a ticket never leaves the machine.
func loopbackEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Path != "/mcp" {
		return fmt.Errorf("-url %q is not a node's network endpoint", endpoint)
	}
	host, _, err := net.SplitHostPort(u.Host)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("-url %q is not on a loopback address", endpoint)
	}
	return nil
}

// redeemTicket exchanges a ticket for its run's bearer.
func redeemTicket(ctx context.Context, client *http.Client, endpoint, ticket string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(url.Values{"ticket": {ticket}}.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("reach the node: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the node refused the ticket (%s): it is spent, expired, or its task has ended", resp.Status)
	}
	bearer := strings.TrimSpace(string(b))
	if bearer == "" {
		return "", errors.New("the node sent no credential for the ticket")
	}
	return bearer, nil
}

// bridgeNetwork serves on the client transport the network's tools
// (networkTools), under the network server's name and instructions, until
// the client closes. Meanwhile it redeems ticket at the node's endpoint and
// connects with the bearer it gets; each tool call waits for that, then
// goes to the node. A failure to connect ends the bridge with it.
func bridgeNetwork(ctx context.Context, client mcp.Transport, endpoint, ticket string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tools, err := networkTools(ctx)
	if err != nil {
		return err
	}
	node := &bridgeNode{ready: make(chan struct{})}
	go func() {
		node.session, node.err = connectNode(ctx, endpoint, ticket)
		close(node.ready)
		if node.err != nil {
			cancel()
		}
	}()
	server := mcp.NewServer(&mcp.Implementation{Name: networkServerName, Version: "0.1.0"},
		&mcp.ServerOptions{Instructions: networkInstructions})
	for _, tool := range tools {
		name := tool.Name
		server.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			session, err := node.wait(ctx)
			if err != nil {
				return nil, err
			}
			return session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: req.Params.Arguments})
		})
	}
	serveErr := caller.ServeUntilClosed(ctx, server, client)
	// A client that closes before the bridge reached the node stops it.
	cancel()
	<-node.ready
	if node.session != nil {
		node.session.Close()
	}
	if node.err != nil {
		return node.err
	}
	return serveErr
}

// bridgeNode is the bridge's connection to the node, once ready is closed:
// session, or why there is none (err).
type bridgeNode struct {
	ready   chan struct{}
	session *mcp.ClientSession
	err     error
}

// wait waits for the connection to the node, or for ctx.
func (n *bridgeNode) wait(ctx context.Context) (*mcp.ClientSession, error) {
	select {
	case <-n.ready:
		return n.session, n.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// connectNode redeems ticket at the node's endpoint for the run's bearer,
// and connects to the run's network server with it.
func connectNode(ctx context.Context, endpoint, ticket string) (*mcp.ClientSession, error) {
	client := &http.Client{Timeout: 10 * time.Second, Transport: loopbackTransport(), CheckRedirect: noRedirect}
	bearer, err := redeemTicket(ctx, client, ticketURL(endpoint), ticket)
	if err != nil {
		return nil, err
	}
	httpClient := &http.Client{Transport: bearerTransport{bearer: bearer, next: loopbackTransport()}, CheckRedirect: noRedirect}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "agentiscaled-network-bridge", Version: "0.1.0"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: httpClient}, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to the node: %w", err)
	}
	return session, nil
}

// networkTools are the tools of a run's network server (newNetworkServer),
// as this agentiscaled defines them, read from a copy of it that serves no
// one.
func networkTools(ctx context.Context) ([]*mcp.Tool, error) {
	server := newNetworkServer(func(context.Context) (*mcp.CallToolResult, listAgentsOut, error) {
		return nil, listAgentsOut{}, errors.New("not served")
	}, &caller.Client{})
	serverEnd, clientEnd := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, serverEnd, nil)
	if err != nil {
		return nil, err
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "agentiscaled-network-bridge", Version: "0.1.0"}, nil).Connect(ctx, clientEnd, nil)
	if err != nil {
		return nil, err
	}
	defer cs.Close()
	var tools []*mcp.Tool
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			return nil, fmt.Errorf("list the network's tools: %w", err)
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

// bearerTransport adds the run's bearer to each request to the node.
type bearerTransport struct {
	bearer string
	next   http.RoundTripper
}

func (t bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+t.bearer)
	return t.next.RoundTrip(r)
}

// noRedirect keeps the ticket and the bearer to the endpoint the bridge
// was given: it follows no redirect.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// loopbackTransport reaches the node directly, never through a proxy.
func loopbackTransport() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return t
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// bridgeExecutable is the agentiscaled executable that a runtime starts as
// the network bridge.
var bridgeExecutable = os.Executable

// TurnCommand checks that args, agentiscaled's arguments, are a command a
// hosted agent's turn may run: version, help, or the network bridge that
// its runtime starts. Every other agentiscaled command acts on this
// machine's node with its owner's credential, such as agent, client, up,
// down or reset, or runs a node, which a turn must not do. A turn calls the
// network with agentiscale, which keeps to its own commands
// (caller.TurnCommand).
func TurnCommand(args []string) error {
	if len(args) > 0 && (args[0] == "version" || args[0] == "help" || args[0] == networkBridgeCommand) {
		return nil
	}
	command := "agentiscaled"
	if len(args) > 0 {
		command += " " + args[0]
	}
	return fmt.Errorf("%s is not open to an agent's task: its run may use agentiscale network agent list|card and task send|wait|cancel only", command)
}
