package node

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/google/agentmesh/api"
	meshnode "github.com/google/agentmesh/export/node"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"github.com/whiteredhouse/agentiscaled/internal/runproc"
)

// A node (run) and an executor (runExec) serve their agents the same way:
// each owns its data directory first (ownDataDir), and then serves its
// agents on one agentStack, which starts them, serves the local agent API
// and the trigger inbox, and stops it all in one order. Only how each
// reaches the network differs: the node through its own mesh node, the
// executor over its link.

// ownDataDir makes this process the one running from dataDir, as a node
// or an executor, before it changes anything there. It holds the node's
// store, which refuses any other node or executor there (and their start
// refuses this one); it then owns the sandbox, as an os agent's checks and
// runs need (sandboxOwned), and clears what the last one to run there
// left: the agents' task states and the files a crash left mid-write. The
// caller closes the store when it stops.
func ownDataDir(dataDir string) (*meshnode.Store, error) {
	if err := runproc.Contain(); err != nil {
		log.Printf("agent runs: no cgroup of their own (%v); a stop finds their processes by session instead", err)
	} else {
		log.Printf("agent runs: each in a cgroup of its own under %s", runproc.CgroupDir())
	}
	store, err := meshnode.NewStore(dataDir)
	if errors.Is(err, meshnode.ErrStoreLocked) {
		return nil, fmt.Errorf("a node or an executor is already running from %s: %w", dataDir, err)
	} else if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	if err := claimSandbox(dataDir); err != nil {
		log.Print(err)
	}
	clearTaskStates(dataDir)
	// rule I7
	dropLeftovers(dataDir)
	return store, nil
}

// agentStackConfig is what an agentStack serves its agents with.
type agentStackConfig struct {
	dataDir string
	// egress is the egress proxy of the os agents' runs, closed once they
	// have ended.
	egress *nodeEgress
	// registry offers the agents to the network. nil leaves that to the
	// caller: an executor's far end lists its agent (listAgent).
	registry serviceRegistry
	// discover lists the network's agents for the agents' turns.
	discover func(context.Context) ([]*api.DiscoveredProvider, error)
	// gate counts the agents' work for an idle stop, if there is one.
	gate *workGate
	// fromSettings and ownerEnvRead are agentHost's.
	fromSettings, ownerEnvRead bool
	// started, if set, runs for each agent once it is served, after what
	// every agent gets (its skills, the log line).
	started func(ctx context.Context, a *hostedAgent)
}

// agentStack serves a node's agents: their tasks' network API and GitHub
// reads, the agents themselves (host), the local agent API and the
// trigger inbox. Its life ends with stop, or with the context it was made
// from; the local agent API outlasts it until stop has settled what the
// agents' tasks left (stop).
type agentStack struct {
	cfg     agentStackConfig
	host    *agentHost
	network *taskNetwork
	github  *githubGrants
	// life is the agents': their tasks, the network API and the inbox.
	life     context.Context
	stopLife context.CancelFunc
	// apis is the local agent API's, which the end of the agents' tasks
	// still reaches (a task's cancel of a task it sent to an agent of this
	// node), and the inbox's last calls to the agents.
	apis      context.Context
	stopAPIs  context.CancelFunc
	inboxDone chan struct{}
	stop      func()
}

// newAgentStack makes the stack that serves agents from ctx; start serves
// them. The node API must be on its socket in cfg.dataDir before the
// agents' turns call out.
func newAgentStack(ctx context.Context, cfg agentStackConfig) (*agentStack, error) {
	life, stopLife := context.WithCancel(ctx)
	apis, stopAPIs := context.WithCancel(context.WithoutCancel(ctx))
	s := &agentStack{cfg: cfg, life: life, stopLife: stopLife, apis: apis, stopAPIs: stopAPIs}
	s.stop = sync.OnceFunc(s.stopAll)
	network, err := serveTaskNetwork(life, filepath.Join(cfg.dataDir, nodeclient.MeshSocketName), filepath.Join(cfg.dataDir, localAgentSocketName), cfg.discover)
	if err != nil {
		s.stop()
		return nil, fmt.Errorf("start the agents' network API: %w", err)
	}
	s.network = network
	// Trigger tasks read GitHub through the node, with its access.
	if s.github, err = serveGitHubGrants(life); err != nil {
		s.stop()
		return nil, fmt.Errorf("start the agents' GitHub reads API: %w", err)
	}
	s.host = &agentHost{ctx: life, dataDir: cfg.dataDir, egress: cfg.egress, registry: cfg.registry, network: network, github: s.github, gate: cfg.gate, fromSettings: cfg.fromSettings, ownerEnvRead: cfg.ownerEnvRead}
	s.host.started = func(ctx context.Context, a *hostedAgent) {
		// Each agent's skills are read on their own, first right away,
		// so that a slow directory never holds up the start or the
		// activity reports. Until then the metadata lists none.
		go refreshSkillsEvery(ctx, []*agentService{a.svc})
		log.Printf("serving a2a://%s: %s agent in %s", a.Name, a.Runtime, a.Dir)
		if cfg.started != nil {
			cfg.started(ctx, a)
		}
	}
	return s, nil
}

// start serves agents, made from saved.
func (s *agentStack) start(agents []*hostedAgent, saved []agentConfig) error {
	return s.host.start(agents, saved)
}

// serveLocal serves the local agent API of the node peerID for the stack's
// agents, letting through the calls authorize allows, until stop ends.
func (s *agentStack) serveLocal(peerID string, authorize localAuthorizer) (*http.Server, error) {
	h := s.host
	return serveLocalAgentFrom(s.apis, peerID, authorize, localAgentSource{
		proxy:    h.proxy,
		names:    h.names,
		activity: func() []agentActivity { return agentsActivity(h.services()) },
		drains:   h.services,
		reload:   h.reload,
		check: func(ctx context.Context, a agentConfig) agentCheck {
			return checkHere(ctx, a, s.cfg.dataDir, h.egress)
		},
	}, s.cfg.dataDir)
}

// runInbox takes the events of the triggers the agents are set to take
// from the control service's inbox through client, until the stack stops.
// gone is the inbox's (triggerInbox).
func (s *agentStack) runInbox(client inboxClient, gone func(), relayOnly bool) {
	inbox := &triggerInbox{
		gone:   gone,
		inbox:  client,
		agents: s.host.triggerAgents,
		runner: callerRunner{client: &caller.Client{
			Mesh:    nodeclient.SocketClient(filepath.Join(s.cfg.dataDir, nodeclient.MeshSocketName)),
			BaseURL: "http://agentiscaled",
			Local:   nodeclient.SocketClient(filepath.Join(s.cfg.dataDir, localAgentSocketName)),
		}},
		github:    githubAPI{http: githubHTTPClient},
		grants:    s.github,
		relayOnly: relayOnly,
		gate:      s.cfg.gate,
	}
	s.inboxDone = make(chan struct{})
	go func() {
		defer close(s.inboxDone)
		inbox.run(s.life)
	}()
}

// stopAll is stop: it stops every agent, and then lets what their
// tasks leave end while the node can still reach the network: the inbox's
// events say how their runs ended, and the tasks the agents' tasks sent
// are cancelled and their tokens revoked. It then closes the egress proxy
// and the local agent API. The node API, which those last calls go
// through, is the caller's to close after stop.
func (s *agentStack) stopAll() {
	{
		// Cancel every agent before joining any of them, also when the
		// start failed after one began taking tasks.
		s.stopLife()
		if s.host != nil {
			s.host.mu.RLock()
			running := slices.Clone(s.host.running)
			s.host.mu.RUnlock()
			for _, r := range running {
				<-r.done
			}
		}
		if s.inboxDone != nil {
			// The inbox's events end before the node does: each says how
			// its run ended, as a post recorded but never sent must, or a
			// later lease would skip the review.
			select {
			case <-s.inboxDone:
			case <-time.After(triggerFinishTimeout + 5*time.Second):
				log.Printf("triggers: events still ending at shutdown; not waiting longer")
			}
		}
		if s.network != nil {
			// A service is done before its last turns are, as is one a
			// reload took away: each turn ends its task, which cancels the
			// tasks it sent to other agents, which would go on working for
			// no one.
			ctx, cancel := context.WithTimeout(context.Background(), agentsStopWait)
			s.network.settle(ctx)
			cancel()
		}
		// The runs are over: closing the egress proxy delivers the
		// refusals it still holds to the log.
		if s.cfg.egress != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			s.cfg.egress.close(ctx)
			cancel()
		}
		s.stopAPIs()
	}
}
