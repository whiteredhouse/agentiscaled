package node

import (
	"context"
	"errors"
	"flag"
	"fmt"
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
	meshnode "github.com/google/agentmesh/export/node"
	"github.com/libp2p/go-yamux/v5"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
	"github.com/whiteredhouse/agentiscaled/internal/runproc"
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
	// runtime, when set, runs the agent's tasks in place of its CLI: for
	// tests of what the executor does around them.
	runtime runtime
}

// RunExec runs agentiscaled exec (ExecExitCode says how it ended).
func RunExec(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	dataDir := nodestate.DataDirFlags(fs, "Data directory of the node")
	agent := fs.String("agent", "", "The agent to run, by its ID in the network or its name; may be left out when the node has only one")
	linkURL := fs.String("link", "", "The link to the node's place in the network, https://host:port")
	tokenPath := fs.String("link-token-path", "", "File holding the link's credential")
	caPath := fs.String("link-ca-path", "", "File holding the CA certificates (PEM) that the link's server must chain to")
	idleExit := fs.Duration("idle-exit", 15*time.Minute, "Stop once the agent has had no task, and the trigger inbox no event, for this long")
	relayOnly := fs.Bool("github-relay-only", false, "Take GitHub events only when the control service reads and posts GitHub for the node, which then never holds a GitHub token")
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
	}
	// The credential is read before any agent process runs, and kept
	// where none inherits it.
	token, err := readSecret(*tokenPath)
	if err != nil {
		return setup(fmt.Errorf("-link-token-path: %w", err))
	}
	ca, err := os.ReadFile(*caPath)
	if err != nil {
		return setup(fmt.Errorf("-link-ca-path: %w", err))
	}
	lc, err := newLinkConfig(*linkURL, token, ca)
	if err != nil {
		return setup(err)
	}
	c := execConfig{dataDir: *dataDir, agent: *agent, idleExit: *idleExit, relayOnly: *relayOnly}
	return runExec(ctx, c, func(ctx context.Context) (execLink, error) {
		return dialTaskLink(ctx, func(ctx context.Context) (*yamux.Session, error) { return openLinkSession(ctx, lc) })
	})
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
	// The executor runs from the data directory alone, as a node does:
	// holding the node's store refuses a node or another executor there,
	// and their start refuses this one, before either changes anything in
	// it. The store holds no key the executor reads; it is the node's lock.
	store, err := meshnode.NewStore(c.dataDir)
	if errors.Is(err, meshnode.ErrStoreLocked) {
		return setup(fmt.Errorf("a node or another executor is running from %s", c.dataDir))
	} else if err != nil {
		return setup(fmt.Errorf("open the node's store: %w", err))
	}
	defer store.Close()
	if err := runproc.Contain(); err != nil {
		log.Printf("agent runs: no cgroup of their own (%v); a stop finds their processes by session instead", err)
	}
	// Owning the directory, it owns the sandbox, as the node does (run):
	// an os agent's checks and runs fail closed without it (sandboxOwned).
	if err := claimSandbox(c.dataDir); err != nil {
		log.Print(err)
	}
	// And the task states and half-written files a node or executor that
	// ended there left.
	clearTaskStates(c.dataDir)
	dropLeftovers(c.dataDir)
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

	// life is the agent's: it ends when the executor stops.
	life, stopLife := context.WithCancel(ctx)
	defer stopLife()
	// apis is the node API's and the local agent API's: they outlast the
	// agent, since its tasks' end cancels the tasks they sent and revokes
	// their tokens through them, and end only once that has settled.
	apis, stopAPIs := context.WithCancel(context.WithoutCancel(ctx))
	defer stopAPIs()
	gate := newWorkGate(time.Now())
	svc.gate = gate

	// The turns, and the trigger inbox's tasks, reach the network through
	// the node API on its usual socket, which here leads over the link.
	socket := filepath.Join(c.dataDir, nodeclient.MeshSocketName)
	nodeAPI, err := serveOverLink(apis, socket, link)
	if err != nil {
		return setup(fmt.Errorf("serve the node API: %w", err))
	}
	defer nodeAPI.Close()
	agentSocket := filepath.Join(c.dataDir, localAgentSocketName)
	var network *taskNetwork
	if !hosted.NoNetwork {
		mesh := nodeclient.SocketClient(socket)
		// The agent calls with the node's credential: the link carries no
		// exchange for a credential of the agent's own.
		network, err = serveTaskNetwork(life, socket, agentSocket, func(ctx context.Context) ([]*api.DiscoveredProvider, error) {
			return caller.Discover(ctx, mesh, "http://agentiscaled", "")
		})
		if err != nil {
			return setup(fmt.Errorf("start the agent's network API: %w", err))
		}
		svc.network = network
	}
	github, err := serveGitHubGrants(life)
	if err != nil {
		return setup(fmt.Errorf("start the agent's GitHub reads API: %w", err))
	}
	svc.github = github

	target, agentDone, err := serveAgent(life, svc, hosted.Name)
	if err != nil {
		return setup(fmt.Errorf("start agent %s: %w", hosted.Name, err))
	}
	proxy, err := localAgentProxy(target)
	if err != nil {
		stopLife()
		<-agentDone
		return setup(err)
	}
	// The node's own calls to the agent (the trigger inbox's) take the
	// local agent API, as on any node.
	name := caller.AgentName(hosted.Name)
	localAPI, err := serveLocalAgentFrom(apis, info.PeerID, execAuthorizer, localAgentSource{
		proxy: func(n caller.AgentName) *httputil.ReverseProxy {
			if n == name {
				return proxy
			}
			return nil
		},
		names:    func() []caller.AgentName { return []caller.AgentName{name} },
		activity: func() []agentActivity { return []agentActivity{svc.activity()} },
	}, c.dataDir)
	if err != nil {
		stopLife()
		<-agentDone
		return setup(fmt.Errorf("start local agent API: %w", err))
	}
	defer localAPI.Close()

	// The network's calls come down the link.
	calls := &http.Server{Handler: proxy, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := calls.Serve(link); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			log.Printf("link: %v", err)
		}
	}()
	// The far end lists the agent with what it does, while it runs and
	// once it sleeps.
	go listAgent(life, lc, svc)
	// with the skills it loads, looked at again as a node does.
	go refreshSkillsEvery(life, []*agentService{svc})
	log.Printf("executor: serving a2a://%s: %s agent in %s", hosted.Name, hosted.Runtime, hosted.Dir)

	var inboxDone chan struct{}
	if info.ControlURL != "" && takesTriggers(hosted.agentConfig) {
		inbox := &triggerInbox{
			gone:  func() {},
			inbox: inboxClient{control: info.ControlURL, network: info.NetworkID, priv: linkSigner{client: lc, peer: info.PeerID}, peer: info.PeerID, http: inboxHTTPClient},
			agents: func() []triggerAgent {
				if svc.drain() != nil {
					return nil
				}
				// With the sources it takes events of, as a node names them
				// (agentHost.triggerAgents): without, none is ever its.
				return []triggerAgent{{ID: hosted.UID, Name: hosted.Name, Busy: svc.busy(), Sources: triggersOf(hosted.agentConfig)}}
			},
			runner: callerRunner{client: &caller.Client{
				Mesh:    nodeclient.SocketClient(socket),
				BaseURL: "http://agentiscaled",
				Local:   nodeclient.SocketClient(agentSocket),
			}},
			github:    githubAPI{http: githubHTTPClient},
			grants:    github,
			relayOnly: c.relayOnly,
			gate:      gate,
		}
		inboxDone = make(chan struct{})
		go func() {
			defer close(inboxDone)
			inbox.run(life)
		}()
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
	if idled && inboxDone != nil {
		select {
		case <-inboxDone:
		case <-ctx.Done():
		case <-link.Done():
		case <-time.After(inboxHTTPClient.Timeout + giveBackTimeout + 5*time.Second):
			log.Printf("triggers: the inbox's last pull has not ended; not waiting longer")
		}
	}
	stopLife()
	<-agentDone
	if inboxDone != nil {
		select {
		case <-inboxDone:
		case <-time.After(triggerFinishTimeout + 5*time.Second):
			log.Printf("triggers: events still ending at shutdown; not waiting longer")
		}
	}
	if network != nil {
		settle, cancel := context.WithTimeout(context.Background(), execStopWait)
		network.settle(settle)
		cancel()
	}
	// The drain ends while the link is still open: shutting the calls'
	// server down closes its listener, which is the link. A call still
	// open when the agent stopped ends with the agent's server, without a
	// last status, as on a node.
	<-drained
	stopAPIs()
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
