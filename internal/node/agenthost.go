package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	ctx      context.Context
	dataDir  string
	registry serviceRegistry
	network  *taskNetwork
	// started runs for each agent once it is served: its skills, the
	// check for another node offering its name, the log line.
	started func(ctx context.Context, a *hostedAgent)
	// ownerEnvRead says the node took the owner's login shell and agent.env
	// in its environment (ownerEnv), which it does once.
	ownerEnvRead bool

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

// serve starts serving a, which saved was made from, and offers it to the
// network unless register is false (start offers its agents together).
func (h *agentHost) serve(a *hostedAgent, saved agentConfig, register bool) (*runningAgent, api.ServiceConfig, error) {
	ctx, cancel := context.WithCancel(h.ctx)
	a.svc.network = h.network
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
		if err := h.registry.RegisterStaticServices(h.ctx, []api.ServiceConfig{service}); err != nil {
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
	if err := h.registry.RegisterStaticServices(h.ctx, services); err != nil {
		return fmt.Errorf("register agents: %w", err)
	}
	return nil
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
}

// reloadError is why a reload did not go through: Kind says what the
// command does next.
type reloadError struct {
	// Kind is reloadRefused (the node serves what it served: a check
	// failed, or an agent failed to start and the node took the change
	// back), reloadBusy (likewise: an agent it would stop has work,
	// without force), reloadPartial (an agent failed to start and the
	// node could not serve again an agent it had stopped, so only a
	// restart serves the saved settings) or, on the command's side only,
	// reloadUnknown (the node's answer was lost).
	Kind string `json:"kind"`
	Err  string `json:"error"`
}

const (
	reloadRefused = "refused"
	reloadBusy    = "busy"
	reloadPartial = "partial"
	reloadUnknown = "unknown"
)

func (e *reloadError) Error() string { return e.Err }

// reload makes the agents the node serves the ones its saved settings
// name. It compares them by ID with the ones it serves: one whose settings
// and definition copy are the same keeps running untouched; the others it
// checks and makes first, as it does when it starts, and changes nothing
// if one fails. An agent it would stop that has a task running or waiting
// for an answer makes it refuse, unless force, and from that check on,
// takes no new task. Then it stops the removed and changed agents and
// serves the changed and new ones; if one of those fails to start, it
// takes the whole change back (takeBack).
func (h *agentHost) reload(force bool) (reloadAnswer, error) {
	h.reloading.Lock()
	defer h.reloading.Unlock()
	refuse := func(err error) (reloadAnswer, error) {
		return reloadAnswer{}, &reloadError{Kind: reloadRefused, Err: err.Error()}
	}
	s, err := loadSettings(h.dataDir)
	if err != nil {
		return refuse(fmt.Errorf("load settings: %w", err))
	}
	saved := slices.Clone(s.Agents)
	agents := slices.Clone(s.Agents)
	for i := range agents {
		agents[i].Name = agents[i].effectiveName()
	}
	if err := agentsTogether(agents, h.dataDir); err != nil {
		return refuse(err)
	}
	pinned := map[string]string{}
	if slices.ContainsFunc(agents, func(a agentConfig) bool { return a.policy().OwnerConfig }) {
		if !h.ownerEnvRead {
			if err := ownerEnv(h.ctx, h.dataDir); err != nil {
				return refuse(err)
			}
			h.ownerEnvRead = true
		}
		if pinned, err = pinnedOwnerVars(h.dataDir); err != nil {
			return refuse(err)
		}
	}

	h.mu.RLock()
	current := slices.Clone(h.running)
	h.mu.RUnlock()
	// An agent saved without a name, or without an ID, is keyed by the
	// name the node gives it, as when it started.
	keyOf := func(a agentConfig) string {
		a.Name = a.effectiveName()
		return a.stateKey()
	}
	byKey := map[string]*runningAgent{}
	for _, r := range current {
		byKey[keyOf(r.saved)] = r
	}
	var answer reloadAnswer
	next := make([]*runningAgent, len(agents)) // kept ones now, started ones below
	made := map[int]*hostedAgent{}
	keep := map[*runningAgent]bool{}
	for i, a := range agents {
		if r := byKey[keyOf(saved[i])]; r != nil && reflect.DeepEqual(r.saved, saved[i]) && r.definition == definitionHash(h.dataDir, saved[i]) {
			next[i], keep[r] = r, true
			answer.Kept = append(answer.Kept, a.Name)
			continue
		}
		svc, err := newAgent(h.ctx, &agents[i], h.dataDir, pinned)
		if err != nil {
			return refuse(err)
		}
		made[i] = &hostedAgent{agentConfig: agents[i], svc: svc}
	}
	var stopping []*runningAgent
	for _, r := range current {
		if !keep[r] {
			stopping = append(stopping, r)
		}
	}

	// The check and the stop are one step for each agent: from beginClose
	// on, it takes no new task.
	var closed []*runningAgent
	var busy []string
	for _, r := range stopping {
		if r.svc.beginClose(force) {
			busy = append(busy, caller.ShownAgentName(r.Name))
			continue
		}
		closed = append(closed, r)
	}
	if len(busy) > 0 {
		for _, r := range closed {
			r.svc.endClose()
		}
		slices.Sort(busy)
		return reloadAnswer{}, &reloadError{Kind: reloadBusy, Err: fmt.Sprintf("the change stops %s, which has a task running or waiting for an answer: let it finish first, such as with 'agentiscaled agent drain %s -wait', or change it anyway with -force", strings.Join(busy, ", "), busy[0])}
	}
	for _, r := range stopping {
		if err := h.registry.UnregisterService(h.ctx, r.Name); err != nil {
			log.Printf("agent %s: withdraw from the network: %v", r.Name, err)
		}
		r.stop()
		<-r.done
		answer.Stopped = append(answer.Stopped, r.Name)
	}
	h.mu.Lock()
	h.running = slices.DeleteFunc(h.running, func(r *runningAgent) bool { return !keep[r] })
	h.mu.Unlock()

	var startErr error
	var started []*runningAgent
	for i := range agents {
		a := made[i]
		if a == nil {
			continue
		}
		// What a stopped agent of the same ID recorded until it stopped.
		if err := a.svc.reloadDeliveries(); err != nil {
			startErr = fmt.Errorf("agent %s: %w", a.Name, err)
			break
		}
		r, _, err := h.serve(a, saved[i], true)
		if err != nil {
			startErr = err
			break
		}
		next[i] = r
		started = append(started, r)
		answer.Started = append(answer.Started, a.Name)
	}
	if startErr != nil {
		return h.takeBack(current, keep, stopping, started, startErr)
	}
	h.mu.Lock()
	h.running = slices.DeleteFunc(next, func(r *runningAgent) bool { return r == nil })
	h.mu.Unlock()
	return answer, nil
}

// takeBack undoes a reload whose start failed: it withdraws the agents it
// started and serves again, as they were, the ones it stopped, so the node
// serves what it served and the change is refused. Only an agent that
// cannot be served again leaves the node partly changed.
func (h *agentHost) takeBack(current []*runningAgent, keep map[*runningAgent]bool, stopping, started []*runningAgent, startErr error) (reloadAnswer, error) {
	for _, r := range started {
		if err := h.registry.UnregisterService(h.ctx, r.Name); err != nil {
			log.Printf("agent %s: withdraw from the network: %v", r.Name, err)
		}
		r.stop()
		<-r.done
	}
	// Each agent is served again even when another cannot be.
	again := map[*runningAgent]*runningAgent{}
	var againErrs []error
	for _, r := range stopping {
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
		// It runs with the definition it had, whatever copy the
		// command left on disk meanwhile.
		served.definition = r.definition
		again[r] = served
	}
	againErr := errors.Join(againErrs...)
	var running []*runningAgent
	for _, r := range current {
		switch {
		case keep[r]:
			running = append(running, r)
		case again[r] != nil:
			running = append(running, again[r])
		}
	}
	h.mu.Lock()
	h.running = running
	h.mu.Unlock()
	if againErr != nil {
		return reloadAnswer{}, &reloadError{Kind: reloadPartial, Err: fmt.Sprintf("%v; and agents it had stopped could not be served again: %v", startErr, againErr)}
	}
	return reloadAnswer{}, &reloadError{Kind: reloadRefused, Err: startErr.Error()}
}
