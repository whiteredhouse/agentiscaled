package node

import (
	"bytes"
	"context"
	"flag"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/agentmesh/export/standalone"
)

// Streamable HTTP is opt-in: a node serves its API on its Unix socket only
// unless given a TCP address.
func TestBindAddrDefaultsToSocketOnly(t *testing.T) {
	t.Parallel()
	var c config
	nodeFlags(flag.NewFlagSet("run", flag.ContinueOnError), &c)
	if c.bindAddr != "" {
		t.Fatalf("default -bind-addr %q", c.bindAddr)
	}
}

// A TCP address another program holds costs the node its Streamable HTTP,
// not its start: under launchd or systemd an exit would only restart it
// into the same failure. `status` says why HTTP is not served.
func TestNodeRunsOnItsSocketWhenTCPAddressIsTaken(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("starts a mesh and a node")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	mesh, err := standalone.New(standalone.Options{BindAddress: "127.0.0.1:0", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := mesh.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	joinToken := filepath.Join(t.TempDir(), "join-token")
	if err := os.WriteFile(joinToken, []byte(mesh.JoinToken()), 0o600); err != nil {
		t.Fatal(err)
	}
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	addr := taken.Addr().String()

	dir := shortTempDir(t)
	c := config{dataDir: dir, controlPlane: mesh.PublicURL(), bootstrapTokenPath: joinToken, bindAddr: addr, listen: "/ip4/127.0.0.1/tcp/0", logLevel: "info", machineName: "taken-port"}
	if _, err := enrollOnly(ctx, c); err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- run(runCtx, c) }()
	for {
		if err := nodeReady(ctx, dir); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("node exited: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("node stopped with %v", err)
	}
	if got := httpAPIStatus(dir, addr); got != addr+" not served (address already in use); the node API is on its Unix socket" {
		t.Fatalf("status HTTP API: %q", got)
	}
}

func TestHTTPAPIStatus(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if got := httpAPIStatus(dir, ""); got != "off (the node API is on its Unix socket)" {
		t.Fatalf("off: %q", got)
	}
	// Not started yet, or started with it served.
	if got := httpAPIStatus(dir, legacyBindAddr); got != "http://127.0.0.1:8080/mcp" {
		t.Fatalf("no record: %q", got)
	}
	saveHTTPAPIState(dir, httpAPIState{Addr: legacyBindAddr})
	if got := httpAPIStatus(dir, legacyBindAddr); got != "http://127.0.0.1:8080/mcp" {
		t.Fatalf("served: %q", got)
	}
	saveHTTPAPIState(dir, httpAPIState{Addr: legacyBindAddr, Error: "address already in use"})
	if got := httpAPIStatus(dir, legacyBindAddr); !strings.Contains(got, "not served (address already in use)") {
		t.Fatalf("taken: %q", got)
	}
	// A record of another address is about settings since changed.
	if got := httpAPIStatus(dir, "127.0.0.1:9090"); got != "http://127.0.0.1:9090/mcp" {
		t.Fatalf("changed address: %q", got)
	}
	// A node started without an address leaves no record.
	saveHTTPAPIState(dir, httpAPIState{})
	if _, err := os.Stat(filepath.Join(dir, httpAPIFile)); !os.IsNotExist(err) {
		t.Fatalf("record left: %v", err)
	}
}

// `up` turns off the TCP API nodes once had by default, unless asked for it,
// and keeps any other address the owner chose.
func TestUpDropsTheOldDefaultBindAddr(t *testing.T) {
	dir := withDefaultDataDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mesh := newStandInMesh(t, "fine")
	pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
	base := settings{Control: "https://control.test", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", PeerID: pid, NetworkID: "saved-network", MeshURL: mesh.srv.URL}
	for _, tc := range []struct {
		saved string
		args  []string
		want  string
		note  bool
	}{
		{saved: legacyBindAddr, want: "", note: true},
		{saved: legacyBindAddr, args: []string{"-bind-addr", legacyBindAddr}, want: legacyBindAddr},
		{saved: "127.0.0.1:9090", want: "127.0.0.1:9090"},
		{saved: "", want: ""},
	} {
		s := base
		s.BindAddr = tc.saved
		writeSettings(t, dir, s)
		var out bytes.Buffer
		if err := RunUp(context.Background(), append([]string{"-y", "-foreground", "-clients", "none"}, tc.args...), &out); err != nil {
			t.Fatal(err)
		}
		got, err := loadSettings(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got.BindAddr != tc.want {
			t.Errorf("saved %q, args %q: bind_addr %q, want %q", tc.saved, tc.args, got.BindAddr, tc.want)
		}
		note := "Streamable HTTP on 127.0.0.1:8080 is now off; agentiscaled mcp and the CLI use the node's Unix socket. To turn it back on, run 'agentiscaled up -bind-addr 127.0.0.1:8080'.\n"
		if strings.Contains(out.String(), note) != tc.note {
			t.Errorf("saved %q, args %q: output\n%s", tc.saved, tc.args, out.String())
		}
	}
}
