package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http/httputil"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/google/agentmesh/api"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// serviceRegistry offers the node's agents to the network and withdraws
// them: the mesh node, or a stand-in in tests.
type serviceRegistry interface {
	RegisterStaticServices(ctx context.Context, services []api.ServiceConfig) error
	UnregisterService(ctx context.Context, name string) error
}

// agentHost is the set of agents a running node serves, which a reload
// changes in place (reload): agents that do not change keep running,
// their tasks included.
type agentHost struct {
	ctx     context.Context
	dataDir string
	// egress is the node's egress proxy, for the os agents a reload makes.
	egress *nodeEgress
	// registry offers the agents to the network; nil where the caller
	// does (an executor's far end lists its agent).
	registry serviceRegistry
	network  *taskNetwork
	// github serves trigger tasks' GitHub reads to the agents.
	github *githubGrants
	// gate counts the agents' tasks for the node's idle stop.
	gate *workGate
	// started runs for each agent once it is served: its skills, the
	// check for another node offering its name, the log line.
	started func(ctx context.Context, a *hostedAgent)
	// ownerEnvRead says the node took the owner's login shell and agent.env
	// in its environment (ownerEnv), which it does once.
	ownerEnvRead bool
	// fromSettings says the node serves the agents of its settings, as
	// 'agentiscaled run' does, and not ones given on its command line:
	// only then does it take a reload.
	fromSettings bool

	// reloading serializes reloads.
	reloading sync.Mutex
	mu        sync.RWMutex
	running   []*runningAgent
}

// runningAgent is an agent the node serves, with what it was made from.
type runningAgent struct {
	*hostedAgent
	// saved is the agent's settings as saved, and definition the hash of
	// its definition's copy: a reload keeps the agent when both are the
	// same.
	saved      agentConfig
	definition string
	stop       context.CancelFunc
	done       <-chan struct{}
	proxy      *httputil.ReverseProxy
}

// definitionHash is the hash of the agent's definition copy, "" without one.
func definitionHash(dataDir string, a agentConfig) string {
	if a.Definition == "" {
		return ""
	}
	b, err := os.ReadFile(definitionCopy(dataDir, a.stateKey(), a.Definition))
	if err != nil {
		return "unreadable"
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// agentsRevision names the agents' settings as saved, so that the node
// can tell a change made from the settings it has from one made from
// settings that changed since (reloadRequest.Base).
func agentsRevision(agents []agentConfig) string {
	b, err := json.Marshal(agents)
	if err != nil {
		return "unreadable"
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// serve starts serving a, which saved was made from, and offers it to the
// network unless register is false (start offers its agents together).
func (h *agentHost) serve(a *hostedAgent, saved agentConfig, register bool) (*runningAgent, api.ServiceConfig, error) {
	ctx, cancel := context.WithCancel(h.ctx)
	// An agent set up without the network (-network=false) calls no
	// other agent: its turns get no token and no agentiscale-network.
	a.svc.network = nil
	if !a.NoNetwork {
		a.svc.network = h.network
	}
	a.svc.github = h.github
	// A task of an earlier serve may still be ending and reading the gate.
	a.svc.mu.Lock()
	a.svc.gate = h.gate
	a.svc.mu.Unlock()
	target, done, err := serveAgent(ctx, a.svc, a.Name)
	if err != nil {
		cancel()
		return nil, api.ServiceConfig{}, fmt.Errorf("start agent %s: %w", a.Name, err)
	}
	a.target = target
	proxy, err := localAgentProxy(target)
	if err != nil {
		cancel()
		<-done
		return nil, api.ServiceConfig{}, fmt.Errorf("agent %s: %w", a.Name, err)
	}
	service := api.ServiceConfig{
		Type:        api.ServiceTypeStringA2A,
		Name:        a.Name,
		Description: a.svc.cardDescription(),
		TargetURL:   target,
		// A drained agent is never listed as taking tasks, also not
		// before its first activity report.
		Metadata: a.svc.activity().serviceMetadata(),
	}
	if register {
		if err := h.offer([]api.ServiceConfig{service}); err != nil {
			cancel()
			<-done
			return nil, api.ServiceConfig{}, fmt.Errorf("offer agent %s: %w", a.Name, err)
		}
	}
	r := &runningAgent{hostedAgent: a, saved: saved, definition: definitionHash(h.dataDir, saved), stop: cancel, done: done, proxy: proxy}
	if h.started != nil {
		h.started(ctx, a)
	}
	return r, service, nil
}

// start serves the node's first agents, made from saved, and offers them
// to the network together.
func (h *agentHost) start(agents []*hostedAgent, saved []agentConfig) error {
	var services []api.ServiceConfig
	var running []*runningAgent
	for i, a := range agents {
		r, service, err := h.serve(a, saved[i], false)
		if err != nil {
			h.stopAll(running)
			return err
		}
		running = append(running, r)
		services = append(services, service)
	}
	h.mu.Lock()
	h.running = running
	h.mu.Unlock()
	if err := h.offer(services); err != nil {
		return fmt.Errorf("register agents: %w", err)
	}
	return nil
}

// offer offers services to the network, through the registry if any.
func (h *agentHost) offer(services []api.ServiceConfig) error {
	if h.registry == nil {
		return nil
	}
	return h.registry.RegisterStaticServices(h.ctx, services)
}

// withdraw withdraws the agent name from the network, through the
// registry if any.
func (h *agentHost) withdraw(name string) error {
	if h.registry == nil {
		return nil
	}
	return h.registry.UnregisterService(h.ctx, name)
}

// stopAll stops agents without withdrawing them, for a start that failed.
func (h *agentHost) stopAll(agents []*runningAgent) {
	for _, r := range agents {
		r.stop()
	}
	for _, r := range agents {
		<-r.done
	}
}

// services is each agent's service, as the node serves them now.
func (h *agentHost) services() []*agentService {
	h.mu.RLock()
	defer h.mu.RUnlock()
	svcs := make([]*agentService, 0, len(h.running))
	for _, r := range h.running {
		svcs = append(svcs, r.svc)
	}
	return svcs
}

// whileServed runs write while the node serves s, and reports whether it
// did. It holds the lock a reload takes to change the agents it serves,
// and a reload offers an agent in place of another of the same name only
// once that one left them, so what write publishes under s's name is
// never about an agent a reload replaced.
func (h *agentHost) whileServed(s *agentService, write func()) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if !slices.ContainsFunc(h.running, func(r *runningAgent) bool { return r.svc == s }) {
		return false
	}
	write()
	return true
}

// proxy is how the local agent API reaches the agent named name, nil when
// the node serves none.
func (h *agentHost) proxy(name caller.AgentName) *httputil.ReverseProxy {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, r := range h.running {
		if r.svc.name == name {
			return r.proxy
		}
	}
	return nil
}

// names is the name of each agent the node serves, sorted.
func (h *agentHost) names() []caller.AgentName {
	h.mu.RLock()
	defer h.mu.RUnlock()
	names := make([]caller.AgentName, 0, len(h.running))
	for _, r := range h.running {
		names = append(names, r.svc.name)
	}
	slices.Sort(names)
	return names
}

// localAgentProxy forwards the local agent API's calls to an agent's
// service at target, with the credential target holds.
func localAgentProxy(target string) (*httputil.ReverseProxy, error) {
	backend, err := url.Parse(target)
	if err != nil || backend == nil || backend.User == nil {
		return nil, errors.New("invalid local agent backend")
	}
	token, ok := backend.User.Password()
	if !ok || token == "" {
		return nil, errors.New("local agent backend has no credential")
	}
	backend.User = nil
	return &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(backend)
		pr.Out.Header.Set("Authorization", "Bearer "+token)
	}}, nil
}

// reloadAnswer is what a reload did, by agent name.
type reloadAnswer struct {
	Kept    []string `json:"kept,omitempty"`
	Stopped []string `json:"stopped,omitempty"`
	Started []string `json:"started,omitempty"`
	// Revision is that of the agents the node saved and serves
	// (agentsRevision), which the command checks against what it sent.
	Revision string `json:"revision,omitempty"`
}

// reloadError is why a reload did not go through: Kind says what the
// command does next.
type reloadError struct {
	// Kind is reloadRefused (the node serves what it served: a check
	// failed, or an agent failed to start and the node took the change
	// back), reloadBusy (likewise: an agent it would stop has work,
	// without force), reloadPartial (an agent failed to start and the
	// node could not take the change back whole, so only a restart serves
	// the saved settings again) or, on the command's side only,
	// reloadUnknown (the node's answer was lost; its settings say what it
	// serves). reloadUnsupported is a request with a setting the node does
	// not know, which it refuses before it changes anything.
	Kind string `json:"kind"`
	Err  string `json:"error"`
}

const (
	reloadRefused = "refused"
	reloadBusy    = "busy"
	reloadPartial = "partial"
	reloadUnknown = "unknown"
	// reloadUnsupported: the command is newer than the node.
	reloadUnsupported = "unsupported"
)

func (e *reloadError) Error() string { return e.Err }

// errReloadNotHere is what a node that does not serve its agents from its
// settings, such as one run with -agent, answers a reload: the command
// then restarts it, or says how.
var errReloadNotHere = errors.New("this node does not serve the agents of its settings")

// reload makes the agents the node serves req.Agents, and its settings name
// them: the node is the one writer of its agents' settings while it runs,
// so they always say what it serves. It is an agentsChange that the node
// serves in place (inPlace).
func (h *agentHost) reload(req reloadRequest) (reloadAnswer, error) {
	h.reloading.Lock()
	defer h.reloading.Unlock()
	if !h.fromSettings {
		return reloadAnswer{}, errReloadNotHere
	}
	refuse := func(err error) (reloadAnswer, error) {
		var rerr *reloadError
		if errors.As(err, &rerr) {
			return reloadAnswer{}, rerr
		}
		return reloadAnswer{}, &reloadError{Kind: reloadRefused, Err: err.Error()}
	}
	if len(req.Agents) == 0 {
		return refuse(errors.New("a reload needs the agents to serve; a node that serves none restarts"))
	}
	by := &inPlace{h: h, force: req.Force}
	c := agentsChange{dataDir: h.dataDir, base: req.Base, agents: req.Agents, definitions: req.Definitions, warn: log.Printf}
	if err := c.apply(h.ctx, by, nil); err != nil {
		return refuse(err)
	}
	by.answer.Revision = agentsRevision(req.Agents)
	return by.answer, nil
}

// inPlace serves a change of a node's agents in the running node. It
// compares the agents by ID with the ones the node serves: one whose
// settings and definition copy are the same keeps running untouched.
type inPlace struct {
	h     *agentHost
	force bool

	answer reloadAnswer
	// current are the agents the node serves before the change: keep are
	// those it leaves, and stopping the others.
	current  []*runningAgent
	keep     map[*runningAgent]bool
	stopping []*runningAgent
	// made are the agents to start, by their place among the change's, and
	// next those the node serves after it: the kept ones, and the started
	// ones once they are.
	made map[int]*hostedAgent
	next []*runningAgent
	// stopped says that serve stopped agents, and started are those it
	// started.
	stopped bool
	started []*runningAgent
}

// prepare makes the changed and new agents, as the node does when it starts,
// and refuses the change if one can't be made. An agent it would stop that
// has a task running or waiting for an answer makes it refuse, unless
// force; from that check on, each takes no new task.
func (p *inPlace) prepare(c *settingsChange) error {
	h := p.h
	agents := slices.Clone(c.after.Agents)
	for i := range agents {
		agents[i].Name = agents[i].effectiveName()
	}
	pinned := map[string]string{}
	if slices.ContainsFunc(agents, func(a agentConfig) bool { return a.policy().OwnerConfig }) {
		if !h.ownerEnvRead {
			if err := ownerEnv(h.ctx, h.dataDir); err != nil {
				return err
			}
			h.ownerEnvRead = true
		}
		var err error
		if pinned, err = pinnedOwnerVars(h.dataDir); err != nil {
			return err
		}
	}

	h.mu.RLock()
	p.current = slices.Clone(h.running)
	h.mu.RUnlock()
	byKey := map[string]*runningAgent{}
	for _, r := range p.current {
		byKey[r.saved.stateKey()] = r
	}
	p.next = make([]*runningAgent, len(agents))
	p.made = map[int]*hostedAgent{}
	p.keep = map[*runningAgent]bool{}
	for i, saved := range c.after.Agents {
		r := byKey[saved.stateKey()]
		same := r != nil && reflect.DeepEqual(r.saved, saved)
		keep := func() {
			p.next[i], p.keep[r] = r, true
			p.answer.Kept = append(p.answer.Kept, agents[i].Name)
		}
		if same && r.definition == definitionHash(h.dataDir, saved) {
			keep()
			continue
		}
		svc, err := newAgent(h.ctx, &agents[i], h.dataDir, pinned, h.egress)
		if err != nil && h.ctx.Err() == nil && c.leaves(saved) {
			// An agent the change leaves as it is that can't start does
			// not stop the change of another (as in newAgents): the node
			// goes on with the one it serves, such as one whose
			// definition's copy went bad since, or serves it as unavailable.
			log.Print(err)
			if same {
				keep()
				continue
			}
			svc, err = unavailableAgent(&agents[i], h.dataDir, err)
		}
		if err != nil {
			return err
		}
		p.made[i] = &hostedAgent{agentConfig: agents[i], svc: svc}
	}
	for _, r := range p.current {
		if !p.keep[r] {
			p.stopping = append(p.stopping, r)
			c.alsoGone = append(c.alsoGone, r.saved)
		}
	}

	// The check and the stop are one step for each agent: from beginClose
	// on, it takes no new task.
	var closed []*runningAgent
	var busy []string
	for _, r := range p.stopping {
		if r.svc.beginClose(p.force) {
			busy = append(busy, caller.ShownAgentName(r.Name))
			continue
		}
		closed = append(closed, r)
	}
	if len(busy) == 0 {
		return nil
	}
	for _, r := range closed {
		r.svc.endClose()
	}
	slices.Sort(busy)
	return &reloadError{Kind: reloadBusy, Err: fmt.Sprintf("the change stops %s, which has a task running or waiting for an answer: let it finish first, such as with 'agentiscaled agent drain %s -wait', or change it anyway with -force", strings.Join(busy, ", "), busy[0])}
}

// serve stops the removed and changed agents and starts the changed and
// new ones.
func (p *inPlace) serve(c *settingsChange) error {
	h := p.h
	p.stopped = true
	for _, r := range p.stopping {
		if err := h.withdraw(r.Name); err != nil {
			log.Printf("agent %s: withdraw from the network: %v", r.Name, err)
		}
		r.stop()
		<-r.done
		p.answer.Stopped = append(p.answer.Stopped, r.Name)
	}
	h.mu.Lock()
	h.running = slices.DeleteFunc(h.running, func(r *runningAgent) bool { return !p.keep[r] })
	h.mu.Unlock()

	for i, saved := range c.after.Agents {
		a := p.made[i]
		if a == nil {
			continue
		}
		// What a stopped agent of the same ID recorded until it stopped.
		if err := a.svc.reloadDeliveries(); err != nil {
			return fmt.Errorf("agent %s: %w", a.Name, err)
		}
		r, _, err := h.serve(a, saved, true)
		if err != nil {
			return err
		}
		p.next[i] = r
		p.started = append(p.started, r)
		p.answer.Started = append(p.answer.Started, a.Name)
	}
	h.mu.Lock()
	h.running = p.next
	h.mu.Unlock()
	return nil
}

// takeBack withdraws the agents serve started and serves again, as they
// were, those it stopped, so the node serves what it served and the change
// is refused. Only an agent that cannot be served again leaves the node
// partly changed. With settings that still have the change (stuck) the node
// stops, as after a sync that failed: its next start serves them, and it
// never runs agents they don't have (rule I7).
func (p *inPlace) takeBack(_ *settingsChange, startErr, stuck error) error {
	h := p.h
	if stuck != nil {
		syncFailed(fmt.Errorf("%v; %w", startErr, stuck))
		return errors.Join(startErr, stuck)
	}
	if !p.stopped {
		for _, r := range p.stopping {
			r.svc.endClose()
		}
		return startErr
	}
	for _, r := range p.started {
		if err := h.withdraw(r.Name); err != nil {
			log.Printf("agent %s: withdraw from the network: %v", r.Name, err)
		}
		r.stop()
		<-r.done
	}
	var againErrs []error
	// Each agent is served again even when another cannot be.
	again := map[*runningAgent]*runningAgent{}
	for _, r := range p.stopping {
		r.svc.endClose()
		if err := r.svc.reloadDeliveries(); err != nil {
			againErrs = append(againErrs, fmt.Errorf("agent %s: %w", r.Name, err))
			continue
		}
		served, _, err := h.serve(r.hostedAgent, r.saved, true)
		if err != nil {
			againErrs = append(againErrs, err)
			continue
		}
		// It runs with the definition it had.
		served.definition = r.definition
		again[r] = served
	}
	var running []*runningAgent
	for _, r := range p.current {
		switch {
		case p.keep[r]:
			running = append(running, r)
		case again[r] != nil:
			running = append(running, again[r])
		}
	}
	h.mu.Lock()
	h.running = running
	h.mu.Unlock()
	if err := errors.Join(againErrs...); err != nil {
		return &reloadError{Kind: reloadPartial, Err: fmt.Sprintf("%v; and the node could not take the change back whole: %v", startErr, err)}
	}
	return startErr
}
