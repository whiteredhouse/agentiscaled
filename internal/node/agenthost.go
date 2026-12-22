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
	egress   *nodeEgress
	registry serviceRegistry
	network  *taskNetwork
	// github serves trigger tasks' GitHub reads to the agents.
	github *githubGrants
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
// so they always say what it serves. It compares the agents by ID with the
// ones it serves: one whose settings and definition copy are the same
// keeps running untouched; the others it checks and makes first, as it
// does when it starts, with the definitions of req.Definitions copied into
// their state, and changes nothing if one fails. An agent it would stop
// that has a task running or waiting for an answer makes it refuse, unless
// req.Force, and from that check on, takes no new task. Then it saves the
// settings, stops the removed and changed agents and serves the changed
// and new ones; if one of those fails to start, it takes the whole change
// back, files included (takeBack). Last, it removes what a removed agent
// left: its definition copy and drain.
func (h *agentHost) reload(req reloadRequest) (reloadAnswer, error) {
	h.reloading.Lock()
	defer h.reloading.Unlock()
	refuse := func(err error) (reloadAnswer, error) {
		return reloadAnswer{}, &reloadError{Kind: reloadRefused, Err: err.Error()}
	}
	if !h.fromSettings {
		return reloadAnswer{}, errReloadNotHere
	}
	if len(req.Agents) == 0 {
		return refuse(errors.New("a reload needs the agents to serve; a node that serves none restarts"))
	}
	// The reload is one change of the settings, as a command's is: it
	// holds the settings lock from its check of the revision until it
	// has saved the change or put it back, so no other writer, such as a
	// command that saves and restarts the node, comes in between.
	unlockSettings, err := lockSettings(h.ctx, h.dataDir, nil, false)
	if err != nil {
		return refuse(fmt.Errorf("lock the settings: %w", err))
	}
	defer unlockSettings()
	s, err := loadSettings(h.dataDir)
	if err != nil {
		return refuse(fmt.Errorf("load settings: %w", err))
	}
	// Only a change made from the settings as they are now: one made
	// before another change, as when its command gave up waiting while
	// another change went on, would undo that change unseen.
	if req.Base != agentsRevision(s.Agents) {
		return refuse(errors.New("the agents' settings changed since this command read them: run it again"))
	}
	saved := slices.Clone(req.Agents)
	agents := slices.Clone(req.Agents)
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
	// An agent saved without a name, or without an ID, is keyed by the
	// name the node gives it, as when it started.
	keyOf := agentConfig.stateKey

	// The new definitions go beside those the settings name, where their
	// agents are made from. One that can't be dropped again is never read.
	drop, err := copyDefinitions(h.dataDir, saved, req.Definitions)
	if err != nil {
		return refuse(err)
	}
	dropDefinitions := func() {
		if err := drop(); err != nil {
			log.Printf("remove the definition of a change not made: %v", err)
		}
	}
	refuseUndone := func(err error) (reloadAnswer, error) {
		dropDefinitions()
		return refuse(err)
	}

	h.mu.RLock()
	current := slices.Clone(h.running)
	h.mu.RUnlock()
	byKey := map[string]*runningAgent{}
	for _, r := range current {
		byKey[keyOf(r.saved)] = r
	}
	var answer reloadAnswer
	var fresh []string                         // keys of the new agents
	next := make([]*runningAgent, len(agents)) // kept ones now, started ones below
	made := map[int]*hostedAgent{}
	keep := map[*runningAgent]bool{}
	for i, a := range agents {
		r := byKey[keyOf(saved[i])]
		if r != nil && reflect.DeepEqual(r.saved, saved[i]) && r.definition == definitionHash(h.dataDir, saved[i]) {
			next[i], keep[r] = r, true
			answer.Kept = append(answer.Kept, a.Name)
			continue
		}
		if !slices.ContainsFunc(s.Agents, func(o agentConfig) bool { return keyOf(o) == keyOf(saved[i]) }) {
			// A new agent starts out taking tasks, whatever drain an
			// agent of its ID left before, once it takes over (below).
			// An agent the settings have is not new, also when the node
			// does not serve it, as after a change it could not take
			// back whole: it keeps its drain.
			fresh = append(fresh, keyOf(saved[i]))
		}
		svc, err := newAgent(h.ctx, &agents[i], h.dataDir, pinned, h.egress)
		if err != nil && h.ctx.Err() == nil && req.leaves(s.Agents, saved[i]) {
			// An agent the change leaves as it is that can't start does
			// not stop the change of another (as in newAgents): the node
			// goes on with the one it serves, such as one whose
			// definition's copy went bad since, or serves it as unavailable.
			log.Print(err)
			if r != nil && reflect.DeepEqual(r.saved, saved[i]) {
				next[i], keep[r] = r, true
				answer.Kept = append(answer.Kept, a.Name)
				continue
			}
			svc, err = unavailableAgent(&agents[i], h.dataDir, err)
		}
		if err != nil {
			return refuseUndone(err)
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
		if r.svc.beginClose(req.Force) {
			busy = append(busy, caller.ShownAgentName(r.Name))
			continue
		}
		closed = append(closed, r)
	}
	reopen := func() {
		for _, r := range closed {
			r.svc.endClose()
		}
	}
	if len(busy) > 0 {
		reopen()
		slices.Sort(busy)
		err := fmt.Errorf("the change stops %s, which has a task running or waiting for an answer: let it finish first, such as with 'agentiscaled agent drain %s -wait', or change it anyway with -force", strings.Join(busy, ", "), busy[0])
		dropDefinitions()
		return reloadAnswer{}, &reloadError{Kind: reloadBusy, Err: err.Error()}
	}
	// The settings name the new agents, and with them their definitions,
	// before any agent stops, and are put back if the change is taken back.
	restoreSettings := keepSettingsFile(h.dataDir)
	s.Agents = saved
	if err := saveSettings(h.dataDir, s); err != nil {
		// A failed save leaves the settings as they were (rule I7); the
		// restore makes sure of it.
		reopen()
		return refuseUndone(errors.Join(fmt.Errorf("save settings: %w", err), restoreSettings()))
	}
	undo := func() error {
		// Settings that could not be put back may name the new definitions.
		if err := restoreSettings(); err != nil {
			return err
		}
		dropDefinitions()
		return nil
	}

	// The drain of a new agent's ID, left by an agent that may still run
	// until it stops below, goes once the new one takes over, and comes
	// back if the change is taken back.
	liftDrains := func() (restore func() error, err error) {
		kept := map[string]drainMark{}
		restore = func() error {
			var errs []error
			for key, d := range kept {
				errs = append(errs, saveDrain(h.dataDir, key, d))
			}
			return errors.Join(errs...)
		}
		for _, key := range fresh {
			d := loadDrain(drainPath(h.dataDir, key))
			if d == nil {
				continue
			}
			if _, err := removeDrain(h.dataDir, key); err != nil {
				return restore, err
			}
			kept[key] = *d
		}
		return restore, nil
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

	restoreDrains, startErr := liftDrains()
	var started []*runningAgent
	for i := range agents {
		if startErr != nil {
			break
		}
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
		return h.takeBack(current, keep, stopping, started, startErr, func() error { return errors.Join(undo(), restoreDrains()) })
	}
	h.mu.Lock()
	h.running = slices.DeleteFunc(next, func(r *runningAgent) bool { return r == nil })
	h.mu.Unlock()

	// What the change leaves behind: the state of a removed agent, which
	// an agent added later under its ID must not take over, and the copy
	// of a definition taken away or replaced.
	report := func(a agentConfig, err error) {
		if err != nil {
			log.Printf("agent %s: remove a definition it no longer uses: %v", a.effectiveName(), err)
		}
	}
	for _, r := range stopping {
		key := keyOf(r.saved)
		if !slices.ContainsFunc(saved, func(a agentConfig) bool { return keyOf(a) == key }) {
			report(r.saved, removeDefinitionCopies(h.dataDir, key))
			if _, err := removeDrain(h.dataDir, key); err != nil {
				log.Printf("agent %s: lift its drain: %v", r.Name, err)
			}
		}
	}
	for _, a := range saved {
		report(a, removeOtherDefinitionCopies(h.dataDir, keyOf(a), a.Definition))
	}
	answer.Revision = agentsRevision(saved)
	return answer, nil
}

// takeBack undoes a reload whose start failed: it withdraws the agents it
// started, puts the settings back, which name the definitions as they were
// (undo), and serves again, as they were, the agents it stopped, so the node
// serves what it served and the change is refused. Only an agent that cannot
// be served again, or settings that cannot be put back, leave the node
// partly changed.
func (h *agentHost) takeBack(current []*runningAgent, keep map[*runningAgent]bool, stopping, started []*runningAgent, startErr error, undo func() error) (reloadAnswer, error) {
	for _, r := range started {
		if err := h.registry.UnregisterService(h.ctx, r.Name); err != nil {
			log.Printf("agent %s: withdraw from the network: %v", r.Name, err)
		}
		r.stop()
		<-r.done
	}
	var againErrs []error
	if err := undo(); err != nil {
		againErrs = append(againErrs, err)
	}
	// Each agent is served again even when another cannot be.
	again := map[*runningAgent]*runningAgent{}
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
		// It runs with the definition it had.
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
		return reloadAnswer{}, &reloadError{Kind: reloadPartial, Err: fmt.Sprintf("%v; and the node could not take the change back whole: %v", startErr, againErr)}
	}
	return reloadAnswer{}, &reloadError{Kind: reloadRefused, Err: startErr.Error()}
}
