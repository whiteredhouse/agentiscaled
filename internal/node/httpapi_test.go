package node

import (
	"bytes"
	"context"
	"flag"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	meshnode "github.com/google/agentmesh/export/node"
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
	if got := httpAPIStatus(dir, addr, nodeListening(dir)); got != addr+" not served (address already in use); the node API is on its Unix socket" {
		t.Fatalf("status HTTP API while running: %q", got)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatalf("node stopped with %v", err)
	}
	if got := httpAPIStatus(dir, addr, nodeListening(dir)); got != addr+" configured; the node is not running" {
		t.Fatalf("status HTTP API after stop: %q", got)
	}
}

func TestHTTPAPIStatus(t *testing.T) {
	t.Parallel()
	dir := shortTempDir(t)
	if got := httpAPIStatus(dir, "", false); got != "off (the node API is on its Unix socket)" {
		t.Fatalf("off: %q", got)
	}
	// A stopped node serves nothing, whatever it did when it last ran.
	saveHTTPAPIState(dir, httpAPIState{Addr: legacyBindAddr})
	if nodeListening(dir) {
		t.Fatal("no node, yet listening")
	}
	if got := httpAPIStatus(dir, legacyBindAddr, false); got != "127.0.0.1:8080 configured; the node is not running" {
		t.Fatalf("stopped: %q", got)
	}
	// A socket file a crashed node left behind is not a running node.
	socket := filepath.Join(dir, meshnode.DefaultSocketName)
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	if nodeListening(dir) {
		t.Fatal("stale socket counts as a running node")
	}
	os.Remove(socket)
	if l, err = net.Listen("unix", socket); err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	running := nodeListening(dir)
	if !running {
		t.Fatal("listening node not seen")
	}
	if got := httpAPIStatus(dir, legacyBindAddr, running); got != "http://127.0.0.1:8080/mcp" {
		t.Fatalf("served: %q", got)
	}
	saveHTTPAPIState(dir, httpAPIState{Addr: legacyBindAddr, Error: "address already in use"})
	if got := httpAPIStatus(dir, legacyBindAddr, running); !strings.Contains(got, "not served (address already in use)") {
		t.Fatalf("taken: %q", got)
	}
	// Settings changed since the node started.
	if got := httpAPIStatus(dir, "127.0.0.1:9090", running); got != "127.0.0.1:9090 configured; restart the node to serve it" {
		t.Fatalf("changed address: %q", got)
	}
	// A node started without an address leaves no record.
	saveHTTPAPIState(dir, httpAPIState{})
	if _, err := os.Stat(filepath.Join(dir, httpAPIFile)); !os.IsNotExist(err) {
		t.Fatalf("record left: %v", err)
	}
	if got := httpAPIStatus(dir, legacyBindAddr, running); got != "127.0.0.1:8080 configured" {
		t.Fatalf("no record: %q", got)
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
		saved  string
		chosen bool
		args   []string
		want   string
		note   bool
	}{
		{saved: legacyBindAddr, want: "", note: true},
		{saved: legacyBindAddr, args: []string{"-bind-addr", legacyBindAddr}, want: legacyBindAddr},
		// The opt-in the docs give is the old default too, and stays.
		{saved: legacyBindAddr, chosen: true, want: legacyBindAddr},
		{saved: "127.0.0.1:9090", want: "127.0.0.1:9090"},
		{saved: "", want: ""},
	} {
		s := base
		s.BindAddr, s.BindAddrChosen = tc.saved, tc.chosen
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

// An owner who opts in with -bind-addr keeps it through later plain runs of
// `up`, even at the address that was once the default.
func TestUpKeepsAnExplicitBindAddr(t *testing.T) {
	dir := withDefaultDataDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mesh := newStandInMesh(t, "fine")
	pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
	writeSettings(t, dir, settings{Control: "https://control.test", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", PeerID: pid, NetworkID: "saved-network", MeshURL: mesh.srv.URL})
	for i, args := range [][]string{{"-bind-addr", legacyBindAddr}, nil, nil} {
		var out bytes.Buffer
		if err := RunUp(context.Background(), append([]string{"-y", "-foreground", "-clients", "none"}, args...), &out); err != nil {
			t.Fatal(err)
		}
		got, err := loadSettings(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got.BindAddr != legacyBindAddr || !got.BindAddrChosen || strings.Contains(out.String(), "is now off") {
			t.Fatalf("up %d: bind_addr %q chosen %v\n%s", i, got.BindAddr, got.BindAddrChosen, out.String())
		}
	}
	// Turning it off clears the choice.
	if err := RunUp(context.Background(), []string{"-y", "-foreground", "-clients", "none", "-bind-addr="}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, err := loadSettings(dir); err != nil || got.BindAddr != "" || got.BindAddrChosen {
		t.Fatalf("off: %+v %v", got, err)
	}
}
