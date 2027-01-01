package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/agentmesh/api"
	meshnode "github.com/google/agentmesh/export/node"
	"github.com/google/uuid"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/clients"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
	"github.com/whiteredhouse/agentiscaled/internal/sandbox"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// testSandboxState is where the test binary keeps the sandbox's state
// (TestMain), which a test that claims the sandbox for a node or an
// executor gives back (giveBackTestSandbox).
var testSandboxState string

// giveBackTestSandbox makes the test binary the sandbox's owner again once
// the test ends, after it ran a node or an executor, which claim it for
// their data directory, so that the tests after it run theirs.
func giveBackTestSandbox(t *testing.T) {
	t.Cleanup(func() {
		if err := sandbox.Recover(testSandboxState); err != nil {
			t.Errorf("give the sandbox back to the tests: %v", err)
		}
		sandboxOwner.Lock()
		sandboxOwner.dataDir, sandboxOwner.err = "", nil
		sandboxOwner.Unlock()
	})
}

// TestMain lets a test start the node as its own process, the way the
// background service does, with its output in a log file.
func TestMain(m *testing.M) {
	// A run's sandbox starts as the test binary re-executed.
	sandbox.Main()
	// Tests see no sandbox, whatever this machine has, so that an agent
	// at the default os is refused alike everywhere; the tests of the
	// sandbox itself take the machine's (useMachineSandbox).
	sandboxAvailable = func() error { return errNoTestSandbox }
	// A failed sync stops the test it is in, not the whole test binary.
	syncFailed = func(err error) { panic(fmt.Sprintf("the disk failed to keep a change: %v", err)) }
	// and the level rules of Linux, whatever this system is.
	levelSystem = "linux"
	// Tests see only Codex installed, whatever this machine has.
	installedRuntimes = func() []string { return []string{"codex"} }
	// and no agentiscale skill to install or update, whatever this
	// machine's home has.
	skillTargets = func(context.Context) []skillTarget { return nil }
	// and no Claude Code, so that no test installs the agentiscale
	// plugin into this machine's Claude Code.
	clients.ClaudeCLI = func() string { return "" }
	// and agentiscale, the client, next to the test binary, as the
	// packages install it next to agentiscaled.
	clientExecutable = func() (string, error) {
		exe, err := os.Executable()
		return filepath.Join(filepath.Dir(exe), clientCommand), err
	}
	// and no service manager, whatever this machine has.
	machineServices = &serviceManager{
		booted: func() bool { return false },
		home:   os.UserHomeDir,
		wait:   machineServices.wait,
		command: func(_ context.Context, name string, _ ...string) ([]byte, error) {
			if name == "launchctl" {
				return []byte("Could not find service"), errors.New("exit status 113")
			}
			return nil, errors.New("no service manager in tests")
		},
	}
	// A tool that an agent stub starts (TestCancelledRunStopsItsTools).
	if pidFile := os.Getenv("AGENTISCALED_TEST_TOOL"); pidFile != "" {
		runTestTool(pidFile)
		return
	}
	// A process that calls the sockets of the node of this data directory
	// (TestNodeRefusesItsRunsOnItsSockets).
	if dir := os.Getenv("AGENTISCALED_TEST_SOCKETS"); dir != "" {
		fmt.Println(callSockets(dir))
		return
	}
	// agentiscaled exec, as its own process (TestExecHidesItsCredential).
	if os.Getenv("AGENTISCALED_TEST_EXEC") == "1" {
		err := RunExec(context.Background(), os.Args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(ExecExitCode(err))
	}
	if os.Getenv("AGENTISCALED_TEST_MCP") == "1" {
		if err := caller.RunMCP(context.Background(), os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	// agy starts the network bridge from the test binary
	// (TestAgyCallsTheNetwork).
	if os.Getenv("AGENTISCALED_TEST_BRIDGE") == "1" && len(os.Args) > 1 && os.Args[1] == networkBridgeCommand {
		if err := RunNetworkBridge(context.Background(), os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if os.Getenv("AGENTISCALED_TEST_MAIN") == "1" {
		watchPoll, watchCheckAfter, watchCheckEvery = 50*time.Millisecond, 300*time.Millisecond, 500*time.Millisecond
		idleCheckEvery = 100 * time.Millisecond
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		if err := RunSaved(ctx, os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	cleanup, err := setUpFakeACP()
	if err != nil {
		fmt.Fprintln(os.Stderr, "set up the fake ACP agent:", err)
		os.Exit(1)
	}
	// The test binary owns the sandbox for its whole run, as one node
	// does (ownSandbox); a test that runs a node claims it for that node.
	sandboxState, err := os.MkdirTemp("", "node-sandbox-")
	if err != nil {
		panic(err)
	}
	testSandboxState = sandboxState
	sandbox.Recover(sandboxState)
	// Tests reach the nodes they name, whichever this shell selects.
	for _, env := range []string{nodestate.DataDirEnv, nodestate.ContextEnv} {
		if err := os.Unsetenv(env); err != nil {
			panic(err)
		}
	}
	// The parallel tests mostly wait, for processes and for time to pass, so
	// more of them run at once than there are CPUs, unless -parallel says
	// how many.
	flag.Parse()
	given := false
	flag.Visit(func(f *flag.Flag) { given = given || f.Name == "test.parallel" })
	if !given {
		if err := flag.Set("test.parallel", strconv.Itoa(4*goruntime.GOMAXPROCS(0))); err != nil {
			panic(err)
		}
	}
	code := m.Run()
	cleanup()
	os.RemoveAll(sandboxState)
	os.Exit(code)
}

// standInMesh answers a node's pulls from its network's mesh the way a mesh
// in each state would.
type standInMesh struct {
	mu   sync.Mutex
	mode string // fine, gone (no mesh at the address), down, refuse (the credential), rekeyed, rotated (to next, key in grace)
	key  ed25519.PrivateKey
	next ed25519.PrivateKey
	hits int
	srv  *httptest.Server
}

func newStandInMesh(t *testing.T, mode string) *standInMesh {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, next, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	m := &standInMesh{mode: mode, key: key, next: next}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *standInMesh) set(mode string) {
	m.mu.Lock()
	m.mode = mode
	m.mu.Unlock()
}

func (m *standInMesh) requests() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hits
}

func (m *standInMesh) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.hits++
	mode := m.mode
	m.mu.Unlock()
	reply := func(msg proto.Message) {
		b, _ := proto.Marshal(msg)
		_, _ = w.Write(b)
	}
	switch {
	case mode == "gone":
		// The address answers, but no mesh is behind it.
		http.Error(w, "not found", http.StatusNotFound)
	case mode == "down":
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	case r.URL.Path == "/keys":
		signer := m.key
		if mode == "rekeyed" {
			_, signer, _ = ed25519.GenerateKey(rand.Reader)
		}
		signers := []ed25519.PrivateKey{signer}
		if mode == "rotated" {
			signers = append(signers, m.next)
		}
		resp := &api.KeysResponse{SignTime: timestamppb.Now()}
		for _, k := range signers {
			resp.PublicKeys = append(resp.PublicKeys, k.Public().(ed25519.PublicKey))
		}
		if err := api.SignKeysResponse(resp, signers, time.Now()); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		reply(resp)
	case r.URL.Path == "/info":
		reply(&api.ControlPlaneInfoResponse{})
	case mode == "refuse":
		http.Error(w, "node credential required", http.StatusUnauthorized)
	case r.URL.Path == "/refresh":
		// A renewed credential, signed by the mesh's key.
		body, _ := io.ReadAll(r.Body)
		var req api.TokenRefreshRequest
		pid, err := peer.Decode(func() string { _ = proto.Unmarshal(body, &req); return req.PeerId }())
		if err != nil {
			http.Error(w, "bad peer", http.StatusBadRequest)
			return
		}
		exp := time.Now().Add(24 * time.Hour)
		signer := m.key
		if mode == "rotated" {
			signer = m.next
		}
		biscuit, err := meshnode.MintBootstrapBiscuitToken(signer, pid, api.RoleNode, exp, nil, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		reply(&api.TokenRefreshResponse{BiscuitToken: biscuit, ExpireTime: timestamppb.New(exp)})
	case r.URL.Path == "/policies":
		reply(&api.PolicyConfigGetResponse{})
	default:
		http.NotFound(w, r)
	}
}

// standInControl answers /v1/node-status with a fixed status and code, after
// checking the node's signature.
type standInControl struct {
	t      *testing.T
	mu     sync.Mutex
	status int
	code   string
	srv    *httptest.Server
}

func newStandInControl(t *testing.T, status int, code string) *standInControl {
	c := &standInControl{t: t, status: status, code: code}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/node-status" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			NetworkID   string `json:"network_id"`
			PeerID      string `json:"peer_id"`
			TimestampMs int64  `json:"timestamp_ms"`
			Signature   string `json:"signature"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		pid, err := peer.Decode(req.PeerID)
		sig, _ := base64.RawURLEncoding.DecodeString(req.Signature)
		if err == nil {
			pub, _ := pid.ExtractPublicKey()
			if ok, _ := pub.Verify(nodeStatusPayload(req.NetworkID, req.PeerID, req.TimestampMs), sig); !ok {
				err = io.ErrUnexpectedEOF
			}
		}
		if err != nil {
			t.Errorf("node-status request not signed by the node: %+v", req)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		c.mu.Lock()
		status, code := c.status, c.code
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		switch status {
		case http.StatusOK:
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "member"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "code": code})
		}
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *standInControl) set(status int, code string) {
	c.mu.Lock()
	c.status, c.code = status, code
	c.mu.Unlock()
}

// shortTempDir is a data directory whose socket path fits the Unix limit.
func shortTempDir(t *testing.T) string {
	dir, err := os.MkdirTemp("", "ais")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// seedNode gives the data directory a node enrolled on mesh, signed by its
// key, and the settings `up` would save; it returns the peer ID.
func seedNode(t *testing.T, dir, meshURL string, key ed25519.PrivateKey) string {
	t.Helper()
	return seedNodeSignedBy(t, dir, meshURL, key, key)
}

// seedNodeSignedBy is seedNode with a credential signed by signer while the
// node trusts only key, as when it no longer keeps the key that signed it.
func seedNodeSignedBy(t *testing.T, dir, meshURL string, key, signer ed25519.PrivateKey) string {
	t.Helper()
	store, err := meshnode.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	priv := meshnode.GetOrGenerateKey(store)
	pid, err := peer.IDFromPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(24 * time.Hour)
	biscuit, err := meshnode.MintBootstrapBiscuitToken(signer, pid, api.RoleNode, exp, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		store.SaveControlPlaneURL(meshURL),
		store.SaveMeshConfig(key.Public().(ed25519.PublicKey), nil),
		store.SaveIdentity(biscuit),
		store.SaveIdentityExpiration(exp.Unix()),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	return pid.String()
}

// nodeProcess is `agentiscaled run` in its own process, logging to a file
// as under launchd or systemd.
type nodeProcess struct {
	cmd       *exec.Cmd
	log       string
	logOffset int64 // position before this process began appending
	// waiting is the one wait for cmd (exited); err its result once done
	// is closed.
	waiting sync.Once
	done    chan struct{}
	err     error
}

// exited is closed once the process exited, err then saying how. It is
// the only wait for the process, so a test and its cleanup can both use
// it.
func (p *nodeProcess) exited() <-chan struct{} {
	p.waiting.Do(func() {
		p.done = make(chan struct{})
		go func() { p.err = p.cmd.Wait(); close(p.done) }()
	})
	return p.done
}

func startNode(t *testing.T, dir string) *nodeProcess {
	t.Helper()
	return startNodeProgram(t, dir, os.Args[0], "AGENTISCALED_TEST_MAIN=1")
}

// startNodeProgram starts the node of dir as program run (the test binary,
// or a built agentiscaled), with env added to the test's environment.
func startNodeProgram(t *testing.T, dir, program string, env ...string) *nodeProcess {
	t.Helper()
	return startNodeCommand(t, dir, program, env, nil)
}

// startNodeCommand is startNodeProgram with more options for `run` (args).
func startNodeCommand(t *testing.T, dir, program string, env, args []string) *nodeProcess {
	t.Helper()
	logPath := filepath.Join(dir, logFile)
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(program, append([]string{"run", "-data-dir", dir}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &nodeProcess{cmd: cmd, log: logPath, logOffset: stat.Size()}
	t.Cleanup(p.stop)
	return p
}

func (p *nodeProcess) stop() {
	select {
	case <-p.exited():
		return
	default:
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.exited():
	case <-time.After(10 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.exited()
	}
}

func (p *nodeProcess) output() string {
	b, _ := os.ReadFile(p.log)
	return string(b)
}

// waitLog waits until the log has a line containing want, and returns it.
func (p *nodeProcess) waitLog(t *testing.T, want string, wait time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(wait)
	for {
		output := p.output()
		if int64(len(output)) > p.logOffset {
			for _, line := range strings.Split(output[p.logOffset:], "\n") {
				if strings.Contains(line, want) {
					return line
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("log has no line with %q:\n%s", want, p.output())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func writeSettings(t *testing.T, dir string, s settings) {
	t.Helper()
	if err := saveSettings(dir, s); err != nil {
		t.Fatal(err)
	}
}

func statusOf(t *testing.T, dir string) string {
	t.Helper()
	var out bytes.Buffer
	if err := RunStatus(context.Background(), []string{"-data-dir", dir}, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// For each way a network can stop admitting a node, the node says so in one
// line, in its log and in `status`, names the fix, and stops retrying: the
// log gets no further line and the mesh no further request, also after the
// service starts it again.
func TestNodeStopsWhenItsNetworkNoLongerAdmitsIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, mesh string
		status     int
		code, want string
	}{
		{"network gone", "gone", http.StatusNotFound, "unknown_network", "no longer exists"},
		{"node removed", "fine", http.StatusGone, "node_removed", "was removed from network"},
		{"credential refused", "refuse", http.StatusOK, "", "no longer accepts its credential"},
		{"signing key rejected", "rekeyed", http.StatusOK, "", "signed with a key this node no longer trusts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mesh := newStandInMesh(t, tc.mesh)
			control := newStandInControl(t, tc.status, tc.code)
			dir := shortTempDir(t)
			network := uuid.NewString()
			pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
			writeSettings(t, dir, settings{Control: control.srv.URL, Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", PeerID: pid, NetworkID: network, MeshURL: mesh.srv.URL})

			node := startNode(t, dir)
			line := node.waitLog(t, "This node stopped", 30*time.Second)
			if !strings.Contains(line, tc.want) || !strings.Contains(line, network) || !strings.Contains(line, "Run "+quoteCommand(resetCommand(dir))) || !strings.Contains(line, "then "+quoteCommand(upCommand(dir))) {
				t.Fatalf("stop line %q, want it to say %q about network %s and name reset, then up", line, tc.want, network)
			}
			status := statusOf(t, dir)
			if !strings.Contains(status, "Mesh connection: "+strings.TrimSpace(line[strings.Index(line, "This node stopped"):])) {
				t.Errorf("status does not show the stop line:\n%s", status)
			}

			// No retries after the stop: watch for many check intervals.
			logged, asked := node.output(), mesh.requests()
			time.Sleep(2 * time.Second)
			if after := node.output(); after != logged {
				t.Errorf("the log went on after the stop:\n%s", strings.TrimPrefix(after, logged))
			}
			if mesh.requests() != asked {
				t.Errorf("the node asked its mesh %d more times after the stop", mesh.requests()-asked)
			}
			if strings.Count(logged, "This node stopped") != 1 {
				t.Errorf("the stop is logged %d times, want once:\n%s", strings.Count(logged, "This node stopped"), logged)
			}

			// Started again, as the service does at login, it says why once
			// and does not retry.
			node.stop()
			before := node.output()
			again := startNode(t, dir)
			again.waitLog(t, "This node stopped", 10*time.Second)
			time.Sleep(time.Second)
			if added := strings.TrimPrefix(again.output(), before); strings.Count(added, "\n") != 1 {
				t.Errorf("after a restart the log got more than the stop line:\n%s", added)
			}
			if mesh.requests() != asked {
				t.Errorf("after a restart the node asked its mesh again")
			}
		})
	}
}

// An outage of the mesh or the control service is not a lost network: the
// node keeps retrying and never suggests a reset, also once they are back.
func TestNodeKeepsRetryingThroughAnOutage(t *testing.T) {
	t.Parallel()
	mesh := newStandInMesh(t, "gone")
	control := newStandInControl(t, http.StatusServiceUnavailable, "")
	dir := shortTempDir(t)
	network := uuid.NewString()
	pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
	writeSettings(t, dir, settings{Control: control.srv.URL, Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", PeerID: pid, NetworkID: network, MeshURL: mesh.srv.URL})

	node := startNode(t, dir)
	node.waitLog(t, "agentiscaled running", 30*time.Second)
	for _, phase := range []struct{ mesh, control string }{
		// The mesh's address answers 404 while the control service is down:
		// only the control service can say the network is gone.
		{"gone", "down"},
		{"down", "down"},
		{"down", "member"},
		// Back again.
		{"fine", "member"},
	} {
		mesh.set(phase.mesh)
		if phase.control == "member" {
			control.set(http.StatusOK, "")
		} else {
			control.set(http.StatusServiceUnavailable, "")
		}
		asked := mesh.requests()
		time.Sleep(1500 * time.Millisecond)
		if mesh.requests() == asked {
			t.Errorf("mesh %s, control %s: the node stopped asking its mesh", phase.mesh, phase.control)
		}
		if out := node.output(); strings.Contains(out, "This node stopped") || strings.Contains(out, "reset") {
			t.Fatalf("mesh %s, control %s: the node gave up:\n%s", phase.mesh, phase.control, out)
		}
		if status := statusOf(t, dir); strings.Contains(status, "reset") {
			t.Fatalf("mesh %s, control %s: status suggests a reset:\n%s", phase.mesh, phase.control, status)
		}
	}
	if !strings.Contains(node.output(), "retrying") {
		t.Errorf("the log does not say the node is retrying:\n%s", node.output())
	}
}

// A credential the node's trusted keys no longer verify, as when it dropped
// the key that signed it, needs the mesh to renew it. While the mesh does not
// answer, as on a laptop that wakes for a few seconds without a network, the
// node keeps trying; it renews the credential once the mesh answers, and
// stops only when the mesh refuses it.
func TestNodeRenewsACredentialItsKeysNoLongerVerify(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, then, want string
	}{
		{"mesh renews", "fine", "agentiscaled running"},
		// The mesh rotated its signing key during the outage and renews the
		// credential under the new key, which only its /keys answer,
		// vouched for by the old one, lets the node trust.
		{"mesh rotated its key during the outage", "rotated", "agentiscaled running"},
		{"mesh refuses", "refuse", "This node stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mesh := newStandInMesh(t, "down")
			control := newStandInControl(t, http.StatusServiceUnavailable, "")
			dir := shortTempDir(t)
			network := uuid.NewString()
			_, dropped, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			pid := seedNodeSignedBy(t, dir, mesh.srv.URL, mesh.key, dropped)
			writeSettings(t, dir, settings{Control: control.srv.URL, Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", PeerID: pid, NetworkID: network, MeshURL: mesh.srv.URL})

			node := startNode(t, dir)
			node.waitLog(t, "cannot renew this node's credential yet", 30*time.Second)
			asked := mesh.requests()
			time.Sleep(1500 * time.Millisecond)
			if mesh.requests() == asked {
				t.Errorf("the node stopped asking its mesh")
			}
			if out := node.output(); strings.Contains(out, "This node stopped") {
				t.Fatalf("the node gave up while its mesh did not answer:\n%s", out)
			}

			control.set(http.StatusOK, "")
			mesh.set(tc.then)
			line := node.waitLog(t, tc.want, 30*time.Second)
			if tc.then == "refuse" && !strings.Contains(line, "no longer accepts its credential") {
				t.Errorf("stop line %q, want a refused credential", line)
			}
			if tc.then != "refuse" && strings.Contains(node.output(), "This node stopped") {
				t.Errorf("the node stopped although its mesh renewed the credential:\n%s", node.output())
			}
		})
	}
}

// `reset` replaces only the node's identity and enrollment: every stored
// setting, agent policy included, the agent's own Codex home and sign-in,
// the API token and every client configuration file stay as they were, and
// an agent signed in on its own takes a task afterwards without signing in
// again.
func TestResetKeepsEverythingButTheIdentity(t *testing.T) {
	home := shortTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CODEX_HOME", "")
	dir := filepath.Join(home, "node")
	agentDir := filepath.Join(home, "work")
	for _, d := range []string{dir, agentDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// A Codex that works only with the agent's own sign-in.
	codex := filepath.Join(home, "bin", "codex")
	write(t, codex, "#!/bin/sh\n[ \"$1\" = --version ] && { echo codex-test; exit 0; }\n[ -f \"$CODEX_HOME/auth.json\" ] || { echo 'not signed in' >&2; exit 1; }\nwhile [ $# -gt 0 ]; do [ \"$1\" = --output-last-message ] && out=$2; shift; done\ncat > /dev/null\necho 'Done after reset' > \"$out\"\n")
	if err := os.Chmod(codex, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(agentProfileDir(dir, "helper"), "auth.json"), `{"agent":"own sign-in"}`)
	write(t, filepath.Join(dir, "api-token"), "TOKEN\n")

	_, oldKey, _ := ed25519.GenerateKey(rand.Reader)
	oldPeer := seedNode(t, dir, "https://old.mesh.test", oldKey)
	before := settings{
		Control: "https://control.test", BindAddr: "", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "debug",
		Agents: []agentConfig{{Runtime: "codex", Dir: agentDir, Command: codex, Name: "helper", Description: "Answers questions",
			IgnoreDirInstructions: true, IgnoreDirSkills: true, OwnConfig: true, Isolation: isolationNone, Env: []string{"SOME_VAR=1"}}},
		MachineName: "laptop", Path: "/usr/bin:/bin",
		PeerID: oldPeer, NetworkID: uuid.NewString(), MeshURL: "https://old.mesh.test",
	}
	writeSettings(t, dir, before)
	if err := saveHalt(dir, newHalt(haltNetworkGone, before.NetworkID, dir)); err != nil {
		t.Fatal(err)
	}
	clientFiles := []string{
		filepath.Join(home, ".config", "Claude", "claude_desktop_config.json"),
		filepath.Join(home, ".codex", "config.toml"),
	}
	write(t, clientFiles[0], `{"mcpServers":{"agentiscale":{"command":"agentiscaled","args":["mcp","-data-dir","`+dir+`"]}}}`)
	write(t, clientFiles[1], "[mcp_servers.agentiscale]\ncommand = \"agentiscaled\"\nargs = [\"mcp\", \"-data-dir\", \""+dir+"\"]\n")
	kept := append([]string{filepath.Join(agentProfileDir(dir, "helper"), "auth.json"), filepath.Join(dir, "api-token")}, clientFiles...)
	snapshot := map[string][]byte{}
	for _, f := range kept {
		snapshot[f], _ = os.ReadFile(f)
	}

	var out bytes.Buffer
	if err := RunReset(context.Background(), []string{"-data-dir", dir}, &out); err != nil {
		t.Fatalf("reset: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), upCommand(dir)) || !strings.Contains(out.String(), "-join-code-path") {
		t.Errorf("reset does not say how to join again:\n%s", out.String())
	}

	after, err := loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := before
	want.PeerID, want.NetworkID, want.MeshURL = "", "", ""
	if !reflect.DeepEqual(after, want) {
		t.Errorf("settings changed beyond the identity:\n got %+v\nwant %+v", after, want)
	}
	for _, f := range kept {
		if b, _ := os.ReadFile(f); !bytes.Equal(b, snapshot[f]) {
			t.Errorf("%s changed: %q, was %q", f, b, snapshot[f])
		}
	}
	if h, _ := loadHalt(dir); h != nil {
		t.Errorf("the stop is still recorded after reset: %+v", h)
	}
	moved, _ := filepath.Glob(filepath.Join(dir, meshnode.StoreFile+".replaced-*"))
	if len(moved) != 1 {
		t.Fatalf("previous identity moved to %v, want one file", moved)
	}
	if _, err := os.Stat(filepath.Join(dir, meshnode.StoreFile)); !os.IsNotExist(err) {
		t.Fatalf("reset left a store: %v", err)
	}
	if status := statusOf(t, dir); strings.Contains(status, "stopped") || strings.Contains(status, oldPeer) || !strings.Contains(status, "not joined") || !strings.Contains(status, upCommand(dir)+"\n") {
		t.Errorf("status after reset:\n%s", status)
	}

	// The agent, signed in on its own, takes a task with no new sign-in.
	c := after.config(dir)
	agent, err := newAgent(t.Context(), &c.agents[0], dir, nil, testEgress(t))
	if err != nil {
		t.Fatalf("agent after reset: %v", err)
	}
	srv := httptest.NewServer(agent.handler(c.agents[0].Name, "secret"))
	t.Cleanup(srv.Close)
	h := &agentHarness{svc: agent, url: srv.URL, dir: agentDir, client: a2aClient(t, srv.URL, meshHeaders{"secret", testSender})}
	task := h.await(t, h.send(t, "", "What changed?", nil).ID, a2a.TaskStateCompleted)
	if got := caller.DescribeTask(task).Result; !strings.Contains(got, "Done after reset") {
		t.Errorf("task answer %q", got)
	}
}

// connectedProbe is a node still connected to its mesh.
type connectedProbe struct{}

func (connectedProbe) IsConnected() bool                       { return true }
func (connectedProbe) SyncControlPlane(context.Context) error  { return nil }
func (connectedProbe) RefreshEnrollment(context.Context) error { return nil }

// On recheck the watch asks the control service at once, also while the
// node is still connected, and halts the node only on its final answer.
func TestWatchNetworkRecheck(t *testing.T) {
	t.Parallel()
	priv, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	control := newStandInControl(t, http.StatusOK, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recheck := make(chan struct{}, 1)
	halted := watchNetwork(ctx, connectedProbe{}, diagnosis{dataDir: t.TempDir(), control: control.srv.URL, network: uuid.NewString(), priv: priv}, recheck)

	recheck <- struct{}{}
	select {
	case h := <-halted:
		t.Fatalf("halted a member: %+v", h)
	case <-time.After(300 * time.Millisecond):
	}
	control.set(http.StatusGone, "node_removed")
	recheck <- struct{}{}
	select {
	case h := <-halted:
		if h.Reason != haltRemoved {
			t.Fatalf("halt %+v", h)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no halt after the control service said the node was removed")
	}
}
