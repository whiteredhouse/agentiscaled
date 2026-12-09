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
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

const DefaultTaskDeadline = 15 * time.Minute

const clientDataDirEnv = "AGENTISCALE_DATA_DIR"

func defaultClientDataDir() string {
	if dir := os.Getenv(clientDataDirEnv); dir != "" {
		return dir
	}
	return nodestate.DefaultDataDir()
}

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

func readySocket(ctx context.Context, dataDir string) (string, error) {
	socket := filepath.Join(dataDir, nodeclient.MeshSocketName)
	if err := nodeclient.WaitForSocket(ctx, socket, nodeStartWait); err != nil {
		if errors.Is(err, nodeclient.ErrSocketDenied) {
			return "", fmt.Errorf("cannot connect to agentiscaled at %s: a sandbox may block its socket (%w)", socket, err)
		}
		return "", fmt.Errorf("no running agentiscaled at %s: start it first (%w)", socket, err)
	}
	return socket, nil
}

func openClient(ctx context.Context, dataDir string) (*Client, error) {
	// A halted node says why before its socket is tried. A hosted agent's
	// turn never gets here (openNetwork): its node is not dataDir's.
	if err := nodestate.CheckHalt(dataDir); err != nil {
		return nil, err
	}
	socket, err := readySocket(ctx, dataDir)
	if errors.Is(err, nodeclient.ErrSocketDenied) {
		// The words "permission denied" in err are what the skill tells an
		// agent to look for before it falls back to the MCP server, which
		// its client starts outside the sandbox.
		return nil, fmt.Errorf("%w; use the agentiscale MCP server, or run this command outside the sandbox", err)
	}
	if err != nil {
		return nil, err
	}
	return &Client{Mesh: nodeclient.SocketClient(socket), BaseURL: "http://agentiscaled", Local: nodeclient.SocketClient(filepath.Join(dataDir, nodeclient.AgentSocketName))}, nil
}

// RunMCP serves the owner's MCP bridge on standard input and output.
func RunMCP(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	dir := fs.String("data-dir", defaultClientDataDir(), "Data directory of the running agentiscaled")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := nodestate.CheckHalt(*dir); err != nil {
		return err
	}
	socket, err := readySocket(ctx, *dir)
	if err != nil {
		return err
	}
	return BridgeMCP(ctx, &mcp.StdioTransport{}, socket)
}
