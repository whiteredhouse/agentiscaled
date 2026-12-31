package caller

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

const DefaultTaskDeadline = 15 * time.Minute

const MaxProgressLine = 200

// ProgressLine normalizes one progress message for display or transmission.
func ProgressLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= MaxProgressLine {
		return s
	}
	r := []rune(s)
	return string(r[:MaxProgressLine-1]) + "…"
}

// The client and node service can start together at login.
const nodeStartWait = 45 * time.Second

// readySocket waits up to wait for the node in dataDir to accept connections.
func readySocket(ctx context.Context, dataDir string, wait time.Duration) error {
	socket := filepath.Join(dataDir, nodeclient.MeshSocketName)
	if err := nodeclient.WaitForSocket(ctx, socket, wait); err != nil {
		if errors.Is(err, nodeclient.ErrSocketDenied) {
			return fmt.Errorf("cannot connect to agentiscaled at %s: a sandbox may block its socket (%w)", socket, err)
		}
		return fmt.Errorf("no running agentiscaled at %s: start it first (%w).%s", socket, err, nodestate.CurrentNote(dataDir))
	}
	return nil
}

// checkNode says why the node in dataDir can't be used, waiting up to wait
// for it to start. A halted node says why before its socket is tried.
func checkNode(ctx context.Context, dataDir string, wait time.Duration) error {
	if err := nodestate.CheckHalt(dataDir); err != nil {
		return err
	}
	return readySocket(ctx, dataDir, wait)
}

// socketClient acts as the owner through the sockets of the node in dataDir.
func socketClient(dataDir string) *Client {
	return &Client{
		Mesh:    nodeclient.SocketClient(filepath.Join(dataDir, nodeclient.MeshSocketName)),
		BaseURL: "http://agentiscaled",
		Local:   nodeclient.SocketClient(filepath.Join(dataDir, nodeclient.AgentSocketName)),
	}
}

func openClient(ctx context.Context, dataDir string) (*Client, error) {
	// A hosted agent's turn never gets here (openNetwork): its node is not
	// dataDir's.
	err := checkNode(ctx, dataDir, nodeStartWait)
	if errors.Is(err, nodeclient.ErrSocketDenied) {
		// The words "permission denied" in err are what the skill tells an
		// agent to look for before it falls back to the MCP server, which
		// its client starts outside the sandbox.
		return nil, fmt.Errorf("%w; use the agentiscale MCP server, or run this command outside the sandbox", err)
	}
	if err != nil {
		return nil, err
	}
	return socketClient(dataDir), nil
}

// RunMCP serves the owner's MCP bridge on standard input and output.
func RunMCP(ctx context.Context, args []string) error {
	dir, only, err := mcpNode(args)
	if err != nil {
		return err
	}
	return BridgeMCP(ctx, &mcp.StdioTransport{}, dir, only)
}

// mcpNode is the data directory of the node that the MCP bridge starts from,
// and whether it serves that one only: a flag or a variable that names a node
// keeps the client on it, and without one it reaches all nodes, the current
// one first.
func mcpNode(args []string) (dataDir string, only bool, err error) {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	dir := nodestate.DataDirFlags(fs, "Data directory of the only node to serve, instead of all your nodes")
	if err := cli.Parse(fs, args); err != nil {
		return "", false, err
	}
	only = fs.NFlag() > 0 || os.Getenv(nodestate.DataDirEnv) != "" || os.Getenv(nodestate.ContextEnv) != ""
	return *dir, only, nil
}
