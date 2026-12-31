package node

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// startMCP runs `agentiscale mcp` as an agent client does, on its standard
// input and output, with home as the user's: the server also uses the nodes
// of the user's contexts, and a test must not see this machine's. stop, which
// also runs at the test's end, closes the client, which has to end the server
// cleanly.
func startMCP(t *testing.T, ctx context.Context, home string, args ...string) (session *mcp.ClientSession, stop func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"mcp"}, args...)...)
	cmd.Env = append(os.Environ(), "AGENTISCALED_TEST_MCP=1", "HOME="+home, "XDG_CONFIG_HOME=", nodestate.DataDirEnv+"=", nodestate.ContextEnv+"=")
	cmd.Stderr = os.Stderr
	session, err := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "test"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	stop = sync.OnceFunc(func() {
		if err := session.Close(); err != nil {
			t.Errorf("agentiscale mcp did not end cleanly: %v", err)
		}
	})
	t.Cleanup(stop)
	return session, stop
}

// A client speaking MCP over stdio reaches the tools of a Streamable HTTP
// server on a Unix socket through `agentiscale mcp`, for a session of
// several requests, with the bridge's instructions.
func TestMCPBridgeReachesTheNodeOverItsSocket(t *testing.T) {
	t.Parallel()
	// Unix socket paths are short; t.TempDir can be too long on macOS.
	dir, err := os.MkdirTemp("", "ais")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, nodeclient.MeshSocketName)

	server := mcp.NewServer(&mcp.Implementation{Name: "node", Version: "test"}, nil)
	type echoIn struct {
		Text string `json:"text"`
	}
	echo := func(_ context.Context, _ *mcp.CallToolRequest, in echoIn) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: in.Text}}}, nil, nil
	}
	mcp.AddTool(server, &mcp.Tool{Name: "get_mesh_info", Description: "echo"}, echo)
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	// The node serves MCP at /mcp, like agentmesh-node's NewMCPHandler.
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	session, stop := startMCP(t, ctx, t.TempDir(), "-data-dir", dir)
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	if !slices.Contains(names, "get_mesh_info") {
		t.Fatalf("tools: %v", names)
	}
	if got := session.InitializeResult().Instructions; got != caller.BridgeInstructions {
		t.Fatalf("instructions: %q", got)
	}
	for _, text := range []string{"one", "two"} {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_mesh_info", Arguments: map[string]any{"text": text}})
		if err != nil {
			t.Fatal(err)
		}
		if got := res.Content[0].(*mcp.TextContent).Text; got != text {
			t.Fatalf("echo %q: got %q", text, got)
		}
	}

	stop()
}

// At login the client may start before the node's background service has
// opened its socket, and a socket file may be left from before a restart:
// the wait ends only when the node accepts connections.
func TestMCPWaitsForTheNodeToStart(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("", "ais")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s.sock")
	stale, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	stale.Close()
	if _, err := os.Stat(socket); err != nil {
		t.Fatalf("stale socket file: %v", err)
	}

	started := make(chan net.Listener, 1)
	go func() {
		time.Sleep(500 * time.Millisecond)
		os.Remove(socket)
		ln, _ := net.Listen("unix", socket)
		started <- ln
	}()
	t.Cleanup(func() {
		if ln := <-started; ln != nil {
			ln.Close()
		}
	})
	start := time.Now()
	if err := nodeclient.WaitForSocket(context.Background(), socket, 5*time.Second); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if time.Since(start) < 400*time.Millisecond {
		t.Fatal("a stale socket file counted as a running node")
	}
	if err := nodeclient.WaitForSocket(context.Background(), filepath.Join(dir, "none.sock"), 300*time.Millisecond); err == nil {
		t.Fatal("no node: want an error")
	}
}
