package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
)

// legacyBindAddr is where nodes served their API over TCP by default before
// that became opt-in. `up` drops it from saved settings, since nothing of
// agentiscale's own uses it and a port this common is often taken.
const legacyBindAddr = "127.0.0.1:8080"

// httpAPIFile is where a running node says how its TCP API (-bind-addr)
// went at start, for `status`.
const httpAPIFile = "http-api.json"

// httpAPIState is how the node's TCP API went at start: the address it was
// given, and the one it listens on (the port the system chose for port 0)
// or why it could not listen.
type httpAPIState struct {
	Addr  string `json:"addr"`
	Bound string `json:"bound,omitempty"`
	Error string `json:"error,omitempty"`
}

// saveHTTPAPIState records st for `status`. A node with no TCP address
// leaves no record. Failing to record it only costs `status` the detail.
func saveHTTPAPIState(dataDir string, st httpAPIState) {
	path := filepath.Join(dataDir, httpAPIFile)
	if st.Addr == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("remove %s: %v", httpAPIFile, err)
		}
		return
	}
	b, err := json.Marshal(st)
	if err != nil {
		return
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o600); err != nil {
		log.Printf("save %s: %v", httpAPIFile, err)
	}
}

func loadHTTPAPIState(dataDir string) (httpAPIState, bool) {
	var st httpAPIState
	b, err := os.ReadFile(filepath.Join(dataDir, httpAPIFile))
	if err != nil || json.Unmarshal(b, &st) != nil {
		return httpAPIState{}, false
	}
	return st, true
}

// listenReason is why a TCP listen failed, without the address the caller
// already names: "address already in use" for a port another program holds.
func listenReason(err *net.OpError) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	return err.Err.Error()
}

// httpAPIStatus is the HTTP API line of `status` for a node whose settings
// give it bindAddr, where running says a node answers on its socket: off;
// while the node runs, the endpoint it serves or why it could not listen
// there, as it recorded when it started; otherwise the address as
// configured. It never probes the TCP address, where any program may
// listen once the node is gone.
func httpAPIStatus(dataDir, bindAddr string, running bool) string {
	st, ok := loadHTTPAPIState(dataDir)
	current := ok && st.Addr == bindAddr
	switch {
	case bindAddr == "":
		return "off (the node API is on its Unix socket)"
	case !running:
		return bindAddr + " configured; the node is not running"
	case current && st.Error != "":
		return fmt.Sprintf("%s not served (%s); the node API is on its Unix socket", bindAddr, st.Error)
	case current && st.Bound != "":
		return "http://" + st.Bound + "/mcp"
	case current:
		return "http://" + bindAddr + "/mcp"
	case ok:
		// Running with an address changed since it started: restarting
		// it applies the new one.
		return bindAddr + " configured; restart the node to serve it"
	default:
		return bindAddr + " configured"
	}
}

// nodeListening tells whether a node answers on its socket in dataDir. A
// socket file left by a node that crashed does not count.
func nodeListening(dataDir string) bool {
	conn, err := net.DialTimeout("unix", filepath.Join(dataDir, nodeclient.MeshSocketName), time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}
