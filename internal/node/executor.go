package node

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/agentmesh/api"
	"github.com/libp2p/go-yamux/v5"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// Executor mode (agentiscaled exec) runs one of the node's agents while it
// has work, and exits once it has had none for a while. The node's place
// in the network is elsewhere: the far end of the executor's link holds
// the node's key, takes the network's calls for the agent and passes them
// down the link. The executor holds no key of the node and never joins
// the network itself.
//
// The link is one connection that the executor opens (executor_link.go),
// so nothing needs to reach the executor. Over it, both ways:
//
//   - in: the network's calls to the agent, as a node forwards them to an
//     agent's service (with the sender in api.HeaderPeerID and
//     api.HeaderMeshTask), answered by the agent's own A2A service;
//   - out: the node API, which the far end serves for the node, for the
//     calls the agent's turns make to the network (their tokens,
//     discovery, calls to other agents). The executor serves it on the
//     node's usual socket, so a turn reaches the network as on any node.
//     The far end also signs the control service's node-API requests
//     with the node's key, so the trigger inbox works as on any node.

// Exit statuses of agentiscaled exec.
const (
	// ExecExitDone: the executor stopped, after its idle time or when
	// asked to. The node's state is worth keeping.
	ExecExitDone = 0
	// ExecExitSetup: the executor could not start; no task ran.
	ExecExitSetup = 1
	// ExecExitRefused: the link refused the executor's credential; no task
	// ran.
	ExecExitRefused = 2
	// ExecExitLinkLost: the link dropped and could not be opened again; a
	// task's end may not have reached its caller. The node's state is
	// still worth keeping.
	ExecExitLinkLost = 3
)

// execError is an error of agentiscaled exec with the status it exits with.
type execError struct {
	code int
	err  error
}

func (e *execError) Error() string { return e.err.Error() }
func (e *execError) Unwrap() error { return e.err }

// ExecExitCode is the status agentiscaled exec exits with after err.
func ExecExitCode(err error) int {
	if err == nil {
		return ExecExitDone
	}
	var e *execError
	if errors.As(err, &e) {
		return e.code
	}
	return ExecExitSetup
}

// errLinkRefused says the far end refused the link's credential.
var errLinkRefused = errors.New("the link refused the executor's credential")

// errLinkLost says the link dropped and could not be opened again.
var errLinkLost = errors.New("the link dropped and could not be opened again")

// execLink is the executor's link: as a listener, it yields the streams the
// far end opens to the agent; DialNode opens a stream to the far end. Done
// closes once the link is closed or lost for good.
type execLink interface {
	net.Listener
	DialNode(ctx context.Context) (net.Conn, error)
	Done() <-chan struct{}
}

// execConfig is what agentiscaled exec runs.
type execConfig struct {
	dataDir string
	// agent names the agent to run; "" runs the node's only agent.
	agent string
	// idleExit is how long the executor runs with no work before it stops.
	idleExit  time.Duration
	relayOnly bool
	// ownVM says the machine is the agent's alone (ownVMUsage): the agent
	// runs at vm, whatever level it is saved with.
	ownVM bool
	// gateway, when set, is what the agent reaches its model through, at vm.
	gateway *modelGateway
	// runtime, when set, runs the agent's tasks in place of its CLI: for
	// tests of what the executor does around them.
	runtime runtime
}

// ownVMUsage documents exec's -own-vm.
const ownVMUsage = "Say that this machine is a VM (or a container in a VM of its own) that runs this agent alone, with its network limited from outside: the agent then runs at isolation level vm, without a sandbox of the node's. Only whoever starts the machine can know this; the executor does not check it"

// RunExec runs agentiscaled exec (ExecExitCode says how it ended).
func RunExec(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	dataDir := nodestate.DataDirFlags(fs, "Data directory of the node")
	agent := fs.String("agent", "", "The agent to run, by its ID in the network or its name; may be left out when the node has only one")
	linkURL := fs.String("link", "", "The link to the node's place in the network, https://host:port")
	tokenPath := fs.String("link-token-path", "", "File holding the link's credential, which the executor deletes once it has read it; or a pipe, such as /dev/fd/3")
	caPath := fs.String("link-ca-path", "", "File holding the CA certificates (PEM) that the link's server must chain to")
	idleExit := fs.Duration("idle-exit", 15*time.Minute, "Stop once the agent has had no task, and the trigger inbox no event, for this long")
	relayOnly := fs.Bool("github-relay-only", false, "Take GitHub events only when the control service reads and posts GitHub for the node, which then never holds a GitHub token")
	ownVM := fs.Bool("own-vm", false, ownVMUsage)
	gatewayURL := fs.String("model-gateway", "", "With -own-vm, the gateway the agent reaches its model through, https://host:port/path, directly and not through a proxy. The gateway holds the model's real key: the agent's runs get only the gateway's own, and the agent needs no sign-in")
	gatewayKeyPath := fs.String("model-gateway-key-path", "", "File holding the key the gateway knows this agent by, which the executor deletes once it has read it; or a pipe. The agent's runs can read this key")
	gatewayCAPath := fs.String("model-gateway-ca-path", "", "File holding CA certificates (PEM) to trust for the gateway besides the usual ones; it must stay in place while the executor runs")
	setup := func(err error) error { return &execError{code: ExecExitSetup, err: err} }
	if err := cli.Parse(fs, args); err != nil {
		return setup(err)
	}
	switch {
	case fs.NArg() > 0:
		return setup(fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " ")))
	case *linkURL == "":
		return setup(errors.New("-link is required"))
	case *tokenPath == "":
		return setup(errors.New("-link-token-path is required"))
	case *caPath == "":
		return setup(errors.New("-link-ca-path is required"))
	case *idleExit <= 0:
		return setup(errors.New("-idle-exit must be positive"))
	case *gatewayURL != "" && !*ownVM:
		return setup(errors.New("-model-gateway needs -own-vm"))
	case (*gatewayURL == "") != (*gatewayKeyPath == ""):
		return setup(errors.New("-model-gateway and -model-gateway-key-path go together"))
	case *gatewayCAPath != "" && *gatewayURL == "":
		return setup(errors.New("-model-gateway-ca-path needs -model-gateway"))
	}
	// The credential is read before any agent process runs, and kept
	// where none inherits it or finds it: not in its file, nor open, nor in
	// this process's memory, which an agent run as the same user could read.
	for _, keep := range []func() error{hideMemory, keepInheritedFiles} {
		if err := keep(); err != nil {
			return setup(fmt.Errorf("keep the link's credential from the agent: %w", err))
		}
	}
	if *ownVM {
		if err := memoryStaysHidden(); err != nil {
			return setup(fmt.Errorf("-own-vm: keep the link's credential from the agent: %w", err))
		}
	}
	// The rest is checked first: reading a credential deletes it.
	ca, err := os.ReadFile(*caPath)
	if err != nil {
		return setup(fmt.Errorf("-link-ca-path: %w", err))
	}
	lc, err := newLinkConfig(*linkURL, "", ca)
	if err != nil {
		return setup(err)
	}
	var gateway *modelGateway
	if *gatewayURL != "" {
		if gateway, err = newModelGateway(*gatewayURL, *gatewayCAPath); err != nil {
			return setup(err)
		}
		if gateway.key, err = takeSecret(*gatewayKeyPath); err != nil {
			return setup(fmt.Errorf("-model-gateway-key-path: %w", err))
		}
		if gateway.key == "" || strings.ContainsAny(gateway.key, "\x00\r\n") {
			return setup(errors.New("-model-gateway-key-path: the file is not one line of a key"))
		}
	}
	if lc.token, err = takeSecret(*tokenPath); err != nil {
		return setup(fmt.Errorf("-link-token-path: %w", err))
	}
	c := execConfig{dataDir: *dataDir, agent: *agent, idleExit: *idleExit, relayOnly: *relayOnly, ownVM: *ownVM, gateway: gateway}
	return runExec(ctx, c, func(ctx context.Context) (execLink, error) {
		return dialTaskLink(ctx, func(ctx context.Context) (*yamux.Session, error) { return openLinkSession(ctx, lc) })
	})
}

// takeSecret reads the secret in the file at path and deletes the file, or
// reads it from a pipe. A file it can't delete is an error: whoever runs as
// this user could still read it there.
func takeSecret(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxToken+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxToken {
		return "", fmt.Errorf("%s is too long for a credential", path)
	}
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if fi.Mode().IsRegular() {
		// The file itself, not a link to it.
		file, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		if err := os.Remove(file); err != nil {
			return "", fmt.Errorf("delete it once read: %w", err)
		}
	}
	return strings.TrimSpace(string(b)), nil
}

// execAgent finds the agent that name names, by its ID in the network or
// its name, among the node's saved agents: the only one, for "".
func execAgent(s settings, name string) (agentConfig, error) {
	if name == "" {
		if len(s.Agents) != 1 {
			return agentConfig{}, fmt.Errorf("the node has %d agents: name one with -agent", len(s.Agents))
		}
		return s.Agents[0], nil
	}
	for _, a := range s.Agents {
		if a.UID == name {
			return a, nil
		}
	}
	for _, a := range s.Agents {
		if a.effectiveName() == name {
			return a, nil
		}
	}
	return agentConfig{}, fmt.Errorf("the node has no agent %s", name)
}

// execStopWait bounds each step of the executor's stop: the far end's
// drain and the settling of the calls the agent's tasks sent.
var execStopWait = 30 * time.Second

// runExec sets up the agent, opens the link with dial, serves the agent
// over it until it has been idle for c.idleExit or ctx ends, and stops.
func runExec(ctx context.Context, c execConfig, dial func(context.Context) (execLink, error)) error {
	// A setup that ends because the executor was told to stop, as by
	// SIGTERM while the link opens, is a stop (0), not a setup error.
	setup := func(err error) error {
		if ctx.Err() != nil {
			log.Printf("executor: stopped while starting: %v", err)
			return nil
		}
		return &execError{code: ExecExitSetup, err: err}
	}
	s, err := loadSettings(c.dataDir)
	if errors.Is(err, os.ErrNotExist) {
		return setup(fmt.Errorf("no settings in %s", c.dataDir))
	} else if err != nil {
		return setup(err)
	}
	a, err := execAgent(s, c.agent)
	if err != nil {
		return setup(err)
	}
	// The agent calls other agents as itself, by its ID in the network
	// (agentIdentity), and the far end names the agent by that ID too. An
	// agent saved before agents had IDs has none: a node gives it one at
	// its start (saveAgentUIDs), but an ID the executor made up would not
	// be the one the network knows, so it is refused, not run as the node.
	if a.UID == "" {
		return setup(fmt.Errorf("agent %s has no ID in the network: start the node once with 'agentiscaled run' or change the agent with 'agentiscaled agent set', either of which gives it one", caller.ShownAgentName(a.Name)))
	}
	if c.ownVM {
		// vm is the highest level, so this never runs the agent lower
		// than its owner chose (RT-LVL-1).
		a.Isolation, a.ownVM, a.gateway = isolationVM, true, c.gateway
		log.Printf("executor: this machine is the agent's own (-own-vm): agent %s runs at -isolation vm", caller.QuotedAgentName(a.effectiveName()))
	}
	// It alone runs from the data directory, as a node does (ownDataDir).
	// The store holds no key the executor reads: it is the node's lock.
	store, err := ownDataDir(c.dataDir)
	if err != nil {
		return setup(err)
	}
	defer store.Close()
	nc := s.config(c.dataDir)
	nc.agents = []agentConfig{a}
	// The executor's own egress proxy, for an os agent's runs, closed once
	// the agent has stopped.
	egress := newNodeEgress()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		egress.close(ctx)
	}()
	agents, err := newAgents(ctx, &nc, egress)
	if err != nil {
		return setup(err)
	}
	hosted := agents[0]
	svc := hosted.svc
	if c.runtime != nil {
		svc.rt = c.runtime
	}

	link, err := dial(ctx)
	if errors.Is(err, errLinkRefused) {
		return &execError{code: ExecExitRefused, err: err}
	} else if err != nil {
		return setup(fmt.Errorf("open the link: %w", err))
	}
	defer link.Close()
	httpOverLink, transport := linkHTTP(link)
	defer transport.CloseIdleConnections()
	lc := linkClient{http: httpOverLink}
	info, err := lc.info(ctx)
	if err != nil {
		return setup(fmt.Errorf("the link: %w", err))
	}
	if info.Agent != hosted.Name || (info.AgentID != "" && info.AgentID != hosted.UID) {
		return setup(fmt.Errorf("the link is for agent %s (%s), not %s (%s)", info.Agent, info.AgentID, hosted.Name, hosted.UID))
	}
	if info.PeerID == "" || info.NetworkID == "" {
		return setup(errors.New("the link names no node or network"))
	}
	log.Printf("executor: link open for %s of node %s", info.Agent, info.PeerID)

	gate := newWorkGate(time.Now())
	// The turns, and the trigger inbox's tasks, reach the network through
	// the node API on its usual socket, which here leads over the link. It
	// closes only after the stack has stopped: the end of the agent's
	// tasks cancels the tasks they sent and revokes their tokens through it.
	nodeAPILife, stopNodeAPI := context.WithCancel(context.WithoutCancel(ctx))
	defer stopNodeAPI()
	socket := filepath.Join(c.dataDir, nodeclient.MeshSocketName)
	nodeAPI, err := serveOverLink(nodeAPILife, socket, link)
	if err != nil {
		return setup(fmt.Errorf("serve the node API: %w", err))
	}
	defer nodeAPI.Close()
	mesh := nodeclient.SocketClient(socket)
	stack, err := newAgentStack(ctx, agentStackConfig{
		dataDir: c.dataDir,
		egress:  egress,
		// The far end lists the agent (listAgent).
		registry: nil,
		discover: func(ctx context.Context) ([]*api.DiscoveredProvider, error) {
			return caller.Discover(ctx, mesh, "http://agentiscaled", "")
		},
		gate:         gate,
		ownerEnvRead: hosted.policy().OwnerConfig,
	})
	if err != nil {
		return setup(err)
	}
	// Also when the start fails after the agent began taking tasks.
	defer stack.stop()
	// The agent calls other agents as itself where the network gives
	// agents credentials of their own, as on a node: it asks the control
	// service for its agent token, signed through the link, and the far end
	// exchanges the token for its credential.
	stack.network.identity = newAgentIdentity(info.ControlURL, info.NetworkID, linkSigner{client: lc, peer: info.PeerID}, info.PeerID, func() []string {
		if caller.ValidAgentID(hosted.UID) {
			return []string{hosted.UID}
		}
		return nil
	}, lc.agentCredential)
	if err := stack.start(agents, []agentConfig{a}); err != nil {
		return setup(err)
	}
	life := stack.life
	go stack.network.identity.run(life)
	// The node's own calls to the agent (the trigger inbox's) take the
	// local agent API, as on any node.
	localAPI, err := stack.serveLocal(info.PeerID, execAuthorizer)
	if err != nil {
		return setup(fmt.Errorf("start local agent API: %w", err))
	}
	defer localAPI.Close()

	// The network's calls come down the link.
	calls := &http.Server{Handler: stack.host.proxy(caller.AgentName(hosted.Name)), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := calls.Serve(link); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			log.Printf("link: %v", err)
		}
	}()
	// The far end lists the agent with what it does, while it runs and
	// once it sleeps.
	go listAgent(life, lc, svc)

	if info.ControlURL != "" && takesTriggers(hosted.agentConfig) {
		stack.runInbox(inboxClient{control: info.ControlURL, network: info.NetworkID, priv: linkSigner{client: lc, peer: info.PeerID}, peer: info.PeerID, http: inboxHTTPClient, agent: hosted.UID}, func() {}, c.relayOnly)
	}

	idle := watchIdle(life, gate, c.idleExit, idleCheckEvery)
	var runErr error
	idled := false
	select {
	case <-ctx.Done():
		log.Printf("executor: stopping")
	case <-idle:
		log.Printf("executor: no work for %s; stopping", c.idleExit)
		idled = true
	case <-link.Done():
		runErr = &execError{code: ExecExitLinkLost, err: errLinkLost}
	}
	// The far end sends no more calls, and answers once those in flight
	// have ended: on a stop that is when the agent has stopped, below.
	drained := make(chan struct{})
	if runErr == nil {
		go func() {
			defer close(drained)
			drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), execStopWait)
			defer cancel()
			if err := lc.drain(drain); err != nil {
				log.Printf("link: drain: %v", err)
			}
		}()
		if ctx.Err() == nil {
			// Idle: nothing runs, so the drain answers right away.
			<-drained
		}
	} else {
		close(drained)
	}
	// Idle, and the far end told: the inbox ends by itself once the gate
	// has closed. It lets its pull end and gives back what it leased, as on
	// a node (awaitInboxEnd); cancelling the pull could lose a lease the
	// control service has just made.
	if idled && stack.inboxDone != nil {
		select {
		case <-stack.inboxDone:
		case <-ctx.Done():
		case <-link.Done():
		case <-time.After(inboxHTTPClient.Timeout + giveBackTimeout + 5*time.Second):
			log.Printf("triggers: the inbox's last pull has not ended; not waiting longer")
		}
	}
	stack.stop()
	// The drain ends while the link is still open: shutting the calls'
	// server down closes its listener, which is the link. A call still
	// open when the agent stopped ends with the agent's server, without a
	// last status, as on a node.
	<-drained
	stopNodeAPI()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = calls.Shutdown(shutdown)
	cancel()
	return runErr
}

// listAgent tells the far end the agent's description and activity
// metadata when it starts and whenever they change, until ctx ends. A
// listing the far end did not take is sent again at the next look, so it
// never stays stale.
func listAgent(ctx context.Context, lc linkClient, svc *agentService) {
	tick := time.NewTicker(activityEvery)
	defer tick.Stop()
	var sent map[string]string
	for {
		if md := svc.activity().serviceMetadata(); sent == nil || !maps.Equal(sent, md) {
			put, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := lc.setService(put, svc.cardDescription(), md)
			cancel()
			switch {
			case err == nil:
				sent = md
			case ctx.Err() == nil:
				log.Printf("link: the agent's listing was not updated: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// execAuthorizer lets the executor's own calls to its agent (the trigger
// inbox's), which only the node reaches on its socket, through, and refuses
// a turn's: the executor cannot check a task's token, which the node's key
// backs, and serves no other agent of its node.
func execAuthorizer(_ context.Context, _, _, _, callerToken string) (string, error) {
	if callerToken != "" {
		return "", errors.New("an executor serves no other agent of its node")
	}
	return "", nil
}

// nodeAPIPath says whether u is a path of the node API that the socket
// forwards over the link: the sidecar's token paths and its /mesh/ ones,
// as the far end serves them, written plainly. The link's own paths
// (/v1/link/...) are the executor's alone: through the socket any process
// of the node's user could have the node's key sign what it chose, drain
// the link or change the agent's listing.
func nodeAPIPath(u *url.URL) bool {
	p := u.EscapedPath()
	if p != u.Path || path.Clean(p) != p {
		return false
	}
	return p == "/oauth/token" || p == "/oauth/revoke" || strings.HasPrefix(p, "/mesh/")
}

// serveOverLink serves socket by forwarding each request for the node API
// (nodeAPIPath) over the link to its far end.
func serveOverLink(ctx context.Context, socket string, link execLink) (*http.Server, error) {
	// Only a socket no one listens on, left from an earlier run, makes way.
	ln, err := listenSocket(socket, "node API")
	if err != nil {
		return nil, err
	}
	_, transport := linkHTTP(link)
	backend := &url.URL{Scheme: "http", Host: "node"}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(backend)
		},
		Transport:     transport,
		FlushInterval: -1,
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !nodeAPIPath(r.URL) {
			http.NotFound(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	})
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("node API over the link: %v", err)
		}
	}()
	go func() {
		<-ctx.Done()
		_ = srv.Close()
		transport.CloseIdleConnections()
	}()
	return srv, nil
}
