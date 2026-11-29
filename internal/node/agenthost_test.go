package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/google/agentmesh/api"
)

// fakeRegistry stands in for the mesh node's service registry.
type fakeRegistry struct {
	mu     sync.Mutex
	events []string
	refuse []string // service names it cannot offer, as when the router is away
}

func (r *fakeRegistry) RegisterStaticServices(_ context.Context, services []api.ServiceConfig) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range services {
		if slices.Contains(r.refuse, s.Name) {
			return errors.New("router unavailable")
		}
	}
	for _, s := range services {
		r.events = append(r.events, "offer "+s.Name)
	}
	return nil
}

func (r *fakeRegistry) UnregisterService(_ context.Context, name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, "withdraw "+name)
	return nil
}

func (r *fakeRegistry) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.events
	r.events = nil
	return e
}

// hostNode is a node's data directory with the agents one and two saved,
// and a host serving them as a node does when it starts.
func hostNode(t *testing.T) (h *agentHost, reg *fakeRegistry, def string) {
	t.Helper()
	def, command := agentSetNode(t)
	prev := loginShellTimeout
	loginShellTimeout = time.Millisecond
	t.Cleanup(func() { loginShellTimeout = prev })
	s, _ := loadSettings(def)
	env := []string{"CODEX_HOME=" + os.Getenv("CODEX_HOME")}
	s.Agents = []agentConfig{
		{Runtime: "codex", Name: "one", ID: "one", Dir: t.TempDir(), Command: command, Env: env},
		{Runtime: "codex", Name: "two", ID: "two", Dir: t.TempDir(), Command: command, Env: env},
	}
	writeSettings(t, def, s)
	c := config{dataDir: def, agents: slices.Clone(s.Agents)}
	agents, err := newAgents(t.Context(), &c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	reg = &fakeRegistry{}
	h = &agentHost{ctx: ctx, dataDir: def, registry: reg, ownerEnvRead: true}
	if err := h.start(agents, s.Agents); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		h.mu.RLock()
		defer h.mu.RUnlock()
		for _, r := range h.running {
			<-r.done
		}
	})
	reg.take()
	return h, reg, def
}

// changeAgents saves the node's agents as change leaves them.
func changeAgents(t *testing.T, def string, change func(agents []agentConfig) []agentConfig) {
	t.Helper()
	s, err := loadSettings(def)
	if err != nil {
		t.Fatal(err)
	}
	s.Agents = change(s.Agents)
	writeSettings(t, def, s)
}

func serviceOf(h *agentHost, name string) *agentService {
	for _, s := range h.services() {
		if s.name.String() == name {
			return s
		}
	}
	return nil
}

func reloadKind(err error) string {
	var rerr *reloadError
	if errors.As(err, &rerr) {
		return rerr.Kind
	}
	return ""
}

// R4, R7: a reload keeps an agent whose settings and definition are the
// same, its service untouched, and replaces, renames, removes and adds the
// others, withdrawing and offering each under its name.
func TestReloadChangesOnlyTheChangedAgents(t *testing.T) {
	h, reg, def := hostNode(t)
	one, two := serviceOf(h, "one"), serviceOf(h, "two")

	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Description = "Changed."; return a })
	answer, err := h.reload(false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(answer.Kept, []string{"one"}) || !slices.Equal(answer.Stopped, []string{"two"}) || !slices.Equal(answer.Started, []string{"two"}) {
		t.Errorf("answer %+v", answer)
	}
	if serviceOf(h, "one") != one || serviceOf(h, "two") == two || serviceOf(h, "two") == nil {
		t.Error("one was not kept or two not replaced")
	}
	if got := reg.take(); !slices.Equal(got, []string{"withdraw two", "offer two"}) {
		t.Errorf("registry: %v", got)
	}

	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Name = "renamed"; return a })
	if _, err := h.reload(false); err != nil {
		t.Fatal(err)
	}
	if got := reg.take(); !slices.Equal(got, []string{"withdraw two", "offer renamed"}) {
		t.Errorf("registry after a rename: %v", got)
	}
	if names := h.names(); len(names) != 2 || names[0] != "one" || names[1] != "renamed" || h.proxy("renamed") == nil || h.proxy("two") != nil {
		t.Errorf("served after a rename: %v", names)
	}

	command := serviceOf(h, "one").rt.(*codexRuntime).command
	changeAgents(t, def, func(a []agentConfig) []agentConfig {
		return []agentConfig{a[0], {Runtime: "codex", Name: "three", ID: "three", Dir: t.TempDir(), Command: command, Env: a[0].Env}}
	})
	if _, err := h.reload(false); err != nil {
		t.Fatal(err)
	}
	if got := reg.take(); !slices.Equal(got, []string{"withdraw renamed", "offer three"}) {
		t.Errorf("registry after a remove and an add: %v", got)
	}
	if serviceOf(h, "one") != one {
		t.Error("one was not kept")
	}
	if _, err := h.reload(false); err != nil {
		t.Fatal(err)
	}
	if got := reg.take(); len(got) != 0 {
		t.Errorf("a reload without a change: %v", got)
	}
}

// R4: an agent saved before IDs, even without a name, is the same agent
// to a reload as to the node that started it.
func TestReloadKeepsAnAgentSavedBeforeIDs(t *testing.T) {
	h, reg, def := hostNode(t)
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].ID, a[1].Name = "", ""; return a })
	if _, err := h.reload(false); err != nil {
		t.Fatal(err)
	}
	reg.take()
	before := serviceOf(h, "codex")
	if before == nil {
		t.Fatalf("served: %v", h.names())
	}
	if _, err := h.reload(false); err != nil {
		t.Fatal(err)
	}
	if serviceOf(h, "codex") != before {
		t.Error("an unchanged agent without a name or ID was replaced")
	}
	if got := reg.take(); len(got) != 0 {
		t.Errorf("registry: %v", got)
	}
}

// R4: a changed definition copy changes the agent, though its settings
// name the same copy.
func TestReloadReplacesAnAgentWhoseDefinitionChanged(t *testing.T) {
	h, reg, def := hostNode(t)
	project := t.TempDir()
	toml := writeDefinition(t, project, ".codex/agents/docs-writer.toml", codexAgentFile)
	copied, err := copyDefinition(def, "two", toml)
	if err != nil {
		t.Fatal(err)
	}
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Definition = copied; return a })
	if _, err := h.reload(false); err != nil {
		t.Fatal(err)
	}
	reg.take()
	before := serviceOf(h, "two")
	write(t, definitionCopy(def, "two", copied), strings.Replace(codexAgentFile, "docs", "API docs", 1))
	if _, err := h.reload(false); err != nil {
		t.Fatal(err)
	}
	if serviceOf(h, "two") == before {
		t.Error("an agent whose definition changed was kept")
	}
	if got := reg.take(); !slices.Equal(got, []string{"withdraw two", "offer two"}) {
		t.Errorf("registry: %v", got)
	}
}

// R5: when a check fails the node changes nothing.
func TestReloadChangesNothingWhenACheckFails(t *testing.T) {
	h, reg, def := hostNode(t)
	one, two := serviceOf(h, "one"), serviceOf(h, "two")
	for name, change := range map[string]func([]agentConfig) []agentConfig{
		"a missing directory": func(a []agentConfig) []agentConfig { a[1].Dir = filepath.Join(t.TempDir(), "gone"); return a },
		"two agents named one": func(a []agentConfig) []agentConfig {
			a[1].Name = "one"
			return a
		},
	} {
		s, _ := loadSettings(def)
		changeAgents(t, def, change)
		_, err := h.reload(false)
		if reloadKind(err) != reloadRefused {
			t.Errorf("%s: %v", name, err)
		}
		if serviceOf(h, "one") != one || serviceOf(h, "two") != two || two.closing {
			t.Errorf("%s: the agents changed", name)
		}
		if got := reg.take(); len(got) != 0 {
			t.Errorf("%s: registry %v", name, got)
		}
		writeSettings(t, def, s)
	}
}

// R6: only an agent the reload would stop can stop it, while it has a
// task running or waiting for an answer, unless forced; refused, it takes
// tasks as before.
func TestReloadRefusesToStopABusyAgent(t *testing.T) {
	h, reg, def := hostNode(t)
	one, two := serviceOf(h, "one"), serviceOf(h, "two")
	one.mu.Lock()
	one.current = &agentRun{taskID: "busy-one"}
	one.mu.Unlock()
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Description = "Changed."; return a })
	if _, err := h.reload(false); err != nil {
		t.Fatalf("a change of two while one is busy: %v", err)
	}
	reg.take()
	two = serviceOf(h, "two")
	if serviceOf(h, "one") != one {
		t.Fatal("busy one was not kept")
	}

	two.mu.Lock()
	two.current = &agentRun{taskID: "busy-two"}
	two.mu.Unlock()
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Description = "Again."; return a })
	_, err := h.reload(false)
	if reloadKind(err) != reloadBusy || !strings.Contains(err.Error(), "two") || strings.Contains(err.Error(), "one,") {
		t.Fatalf("a change of busy two: %v", err)
	}
	if serviceOf(h, "two") != two || two.closing {
		t.Error("refused, two did not stay as it was")
	}
	if got := reg.take(); len(got) != 0 {
		t.Errorf("registry: %v", got)
	}
	if _, err := h.reload(true); err != nil {
		t.Fatalf("forced: %v", err)
	}
	if serviceOf(h, "two") == two {
		t.Error("forced, two was not replaced")
	}
}

// R6: the busy check is the last one before the stop. From then on the
// agent takes no new task, and a refused change lets it take them again.
func TestBeginCloseTakesNoNewTask(t *testing.T) {
	t.Parallel()
	h := newAgentHarness(t, testSender)
	admit := func(id a2a.TaskID) (*agentRun, string) {
		_, cancel := context.WithCancelCause(t.Context())
		t.Cleanup(func() { cancel(nil) })
		e := &a2asrv.ExecutorContext{TaskID: id, Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("work"))}
		run, _, why, _ := h.svc.admit(e, taskSender{peer: testSender}, nil, "work", cancel)
		return run, why
	}
	run, why := admit("first")
	if run == nil {
		t.Fatal(why)
	}
	if !h.svc.beginClose(false) {
		t.Fatal("a running task did not count as busy")
	}
	h.svc.finish(run)
	if h.svc.beginClose(false) {
		t.Fatal("an idle agent counted as busy")
	}
	if run, why := admit("second"); run != nil || !strings.Contains(why, "being changed") {
		t.Fatalf("a task while closing: %v, %q", run, why)
	}
	h.svc.endClose()
	if run, why := admit("third"); run == nil {
		t.Fatalf("a task once the change was refused: %q", why)
	}
}

// R8: a reload whose start fails takes the whole change back: it
// withdraws what it started and serves again, as they were, the agents it
// stopped, so the node serves what it served and the change is refused.
// Only an agent that cannot be served again leaves the node partly changed.
func TestReloadTakesBackAFailedChange(t *testing.T) {
	h, reg, def := hostNode(t)
	one, two := serviceOf(h, "one"), serviceOf(h, "two")
	reg.refuse = []string{"four"}
	changeAgents(t, def, func(a []agentConfig) []agentConfig {
		three, four := a[0], a[0]
		three.Name, three.ID, four.Name, four.ID = "three", "three", "four", "four"
		return append(a, three, four)
	})
	_, err := h.reload(false)
	if reloadKind(err) != reloadRefused || !strings.Contains(err.Error(), "router unavailable") {
		t.Fatalf("new agents the network cannot take: %v", err)
	}
	if got := reg.take(); !slices.Equal(got, []string{"offer three", "withdraw three"}) {
		t.Errorf("registry: %v", got)
	}
	if names := h.names(); len(names) != 2 || names[0] != "one" || names[1] != "two" || serviceOf(h, "one") != one || serviceOf(h, "two") != two {
		t.Errorf("served: %v", names)
	}

	// A renamed agent is stopped under its old name first.
	reg.refuse = []string{"renamed"}
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Name = "renamed"; return a[:2] })
	if _, err := h.reload(false); reloadKind(err) != reloadRefused {
		t.Fatalf("a renamed agent the network cannot take: %v", err)
	}
	if got := reg.take(); !slices.Equal(got, []string{"withdraw two", "offer two"}) {
		t.Errorf("registry: %v", got)
	}
	if names := h.names(); len(names) != 2 || names[0] != "one" || names[1] != "two" || serviceOf(h, "one") != one || h.proxy("two") == nil {
		t.Errorf("served once taken back: %v", names)
	}
	// Served again, it takes tasks again.
	if s := serviceOf(h, "two"); s == nil {
		t.Error("two is not served again")
	} else {
		s.mu.Lock()
		closing := s.closing
		s.mu.Unlock()
		if closing {
			t.Error("two, served again, refuses tasks")
		}
	}

	reg.refuse = []string{"renamed", "two"}
	if _, err := h.reload(false); reloadKind(err) != reloadPartial || !strings.Contains(err.Error(), "could not be served again") {
		t.Fatalf("an agent that cannot be served again: %v", err)
	}
	if names := h.names(); len(names) != 1 || names[0] != "one" {
		t.Errorf("served once partly changed: %v", names)
	}
}

// R8: taking a change back serves again every agent it can, also after
// one that cannot be, and says which could not.
func TestReloadServesAgainEveryAgentItCan(t *testing.T) {
	h, reg, def := hostNode(t)
	reg.refuse = []string{"uno", "one"}
	changeAgents(t, def, func(a []agentConfig) []agentConfig {
		a[0].Name, a[1].Name = "uno", "dos"
		return a
	})
	_, err := h.reload(false)
	if reloadKind(err) != reloadPartial || !strings.Contains(err.Error(), "offer agent one") {
		t.Fatalf("an agent that cannot be served again: %v", err)
	}
	if names := h.names(); len(names) != 1 || names[0] != "two" {
		t.Errorf("served: %v", names)
	}
}

// R4, R8: an agent served again runs with the definition it had, and the
// node knows it as that one, so it keeps it once the command put the
// definition's copy back.
func TestReloadTakenBackKeepsTheDefinitionItHad(t *testing.T) {
	h, reg, def := hostNode(t)
	toml := writeDefinition(t, t.TempDir(), ".codex/agents/docs-writer.toml", codexAgentFile)
	copied, err := copyDefinition(def, "two", toml)
	if err != nil {
		t.Fatal(err)
	}
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Definition = copied; return a })
	if _, err := h.reload(false); err != nil {
		t.Fatal(err)
	}
	before, _ := loadSettings(def)
	copyPath := definitionCopy(def, "two", copied)
	original, _ := os.ReadFile(copyPath)
	// A rename with a new definition that the network refuses.
	write(t, copyPath, strings.Replace(codexAgentFile, "docs", "API docs", 1))
	reg.refuse = []string{"renamed"}
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Name = "renamed"; return a })
	if _, err := h.reload(false); reloadKind(err) != reloadRefused {
		t.Fatalf("a rename the network refuses: %v", err)
	}
	// The command puts both back, and the next change leaves two be.
	write(t, copyPath, string(original))
	writeSettings(t, def, before)
	reg.take()
	served := serviceOf(h, "two")
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[0].Description = "Changed."; return a })
	if _, err := h.reload(false); err != nil {
		t.Fatal(err)
	}
	if serviceOf(h, "two") != served {
		t.Error("the agent served again was replaced by an unrelated change")
	}
	if got := reg.take(); !slices.Equal(got, []string{"withdraw one", "offer one"}) {
		t.Errorf("registry: %v", got)
	}
}

// standInNode answers the local agent API of a running node: what its
// agents do, and a reload as reload says.
type standInNode struct {
	mu       sync.Mutex
	activity []agentActivity
	mute     bool // its activity API fails, as a node that hangs
	reload   func(force bool) (int, any)
	reloads  []bool // the force of each reload asked
}

// inPlaceNode is a node with the agents helper and second, run by its
// background service, whose local agent API n stands in for.
func inPlaceNode(t *testing.T) (def string, sup *testSupervisor, n *standInNode) {
	t.Helper()
	def, command := agentSetNode(t)
	s, _ := loadSettings(def)
	s.Foreground = false
	s.Path = os.Getenv("PATH")
	env := []string{"CODEX_HOME=" + os.Getenv("CODEX_HOME")}
	s.Agents = []agentConfig{
		{Runtime: "codex", Name: "helper", ID: "helper", Dir: t.TempDir(), Command: command, Env: env},
		{Runtime: "codex", Name: "second", ID: "second", Dir: t.TempDir(), Command: command, Env: env},
	}
	writeSettings(t, def, s)
	sup = installTestSupervisor(t, def, true)
	n = &standInNode{reload: func(bool) (int, any) { return http.StatusOK, reloadAnswer{} }}
	listener, err := listenAgentSocket(filepath.Join(def, localAgentSocketName))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /agents", func(w http.ResponseWriter, r *http.Request) {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.mute {
			http.Error(w, "busy", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(localAgentsActivity{Agents: append([]agentActivity{}, n.activity...)})
	})
	mux.HandleFunc("POST /agents/reload", func(w http.ResponseWriter, r *http.Request) {
		var req reloadRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		n.mu.Lock()
		n.reloads = append(n.reloads, req.Force)
		reload := n.reload
		n.mu.Unlock()
		status, body := reload(req.Force)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(listener)
	t.Cleanup(func() { srv.Close() })
	return def, sup, n
}

func shortCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// R1, R10: set on a node that serves agents applies the change in place:
// no restart, and another agent's work does not stop it.
func TestAgentSetAppliesInPlace(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	n.activity = []agentActivity{{Name: "helper", State: activityIdle}, {Name: "second", State: activityBusy}}
	var out bytes.Buffer
	if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Changed."}, &out); err != nil {
		t.Fatalf("set next to a busy agent: %v\n%s", err, &out)
	}
	if sup.stops != 0 || sup.starts != 0 {
		t.Errorf("restarted: %d stops, %d starts", sup.stops, sup.starts)
	}
	if !slices.Equal(n.reloads, []bool{false}) || !strings.Contains(out.String(), "without a restart") {
		t.Errorf("reloads %v\n%s", n.reloads, &out)
	}
	if s, _ := loadSettings(def); s.Agents[0].Description != "Changed." {
		t.Errorf("settings: %+v", s.Agents[0])
	}
	// The agent it changes is asked about first, and -force is passed on.
	n.activity[0].State = activityBusy
	if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Again."}, io.Discard); err == nil || !strings.Contains(err.Error(), "of helper") {
		t.Fatalf("set of a busy agent: %v", err)
	}
	if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Again.", "-force"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(n.reloads, []bool{false, true}) {
		t.Errorf("reloads %v", n.reloads)
	}
}

// R9: when the node refuses, the settings and definition stay as they
// were and nothing restarts.
func TestAgentSetRefusedInPlace(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	n.reload = func(bool) (int, any) {
		return http.StatusConflict, reloadError{Kind: reloadBusy, Err: "the change stops helper, which has a task running"}
	}
	before, _ := os.ReadFile(filepath.Join(def, settingsFile))
	err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Changed."}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "stops helper") || !strings.Contains(err.Error(), "as they were") {
		t.Fatalf("set the node refuses: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) {
		t.Errorf("settings changed:\n%s", after)
	}
	if sup.stops != 0 || sup.starts != 0 {
		t.Errorf("restarted: %d stops, %d starts", sup.stops, sup.starts)
	}
}

// R2, R8: a node that cannot reload is restarted, with the busy check of
// every agent a restart has; one that changed part of it is restarted
// whatever its agents do, since only that repairs it.
func TestAgentSetRestartsANodeThatCannotReload(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	n.activity = []agentActivity{{Name: "helper", State: activityIdle}, {Name: "second", State: activityBusy}}
	n.reload = func(bool) (int, any) { return http.StatusNotFound, nil }
	before, _ := os.ReadFile(filepath.Join(def, settingsFile))
	if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Changed."}, io.Discard); err == nil || !strings.Contains(err.Error(), "of second") {
		t.Fatalf("restart with a busy agent: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) || sup.stops != 0 {
		t.Errorf("refused, the settings changed or the node stopped (%d stops)", sup.stops)
	}
	if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Changed.", "-force"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	// A launchd start unloads the job again first, so stops are counted
	// per platform; starts are one per restart everywhere.
	if sup.stops == 0 || sup.starts != 1 {
		t.Errorf("forced: %d stops, %d starts", sup.stops, sup.starts)
	}
	stops := sup.stops

	// A partly changed node is restarted with the rules of a restart.
	n.reload = func(bool) (int, any) {
		return http.StatusInternalServerError, reloadError{Kind: reloadPartial, Err: "start agent helper: no port"}
	}
	sup.running = true
	if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Partly."}, io.Discard); err == nil || !strings.Contains(err.Error(), "of second") {
		t.Fatalf("a partly changed node with a busy agent: %v", err)
	}
	if sup.stops != stops || sup.starts != 1 {
		t.Errorf("refused, the node restarted: %d stops, %d starts", sup.stops, sup.starts)
	}
	n.activity[1].State = activityIdle
	if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Partly."}, io.Discard); err != nil {
		t.Fatalf("a partly changed node: %v", err)
	}
	if sup.stops == stops || sup.starts != 2 {
		t.Errorf("partly changed: %d stops, %d starts", sup.stops, sup.starts)
	}
	if s, _ := loadSettings(def); s.Agents[0].Description != "Partly." {
		t.Errorf("settings: %+v", s.Agents[0])
	}
}

// R10, R11: remove on a node that keeps serving other agents applies in
// place, and the agent's state goes once the node no longer serves it;
// refused, it stays.
func TestAgentRemoveAppliesInPlace(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	if err := saveDrain(def, "second", drainMark{Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	n.reload = func(bool) (int, any) {
		return http.StatusConflict, reloadError{Kind: reloadBusy, Err: "the change stops second, which has a task running"}
	}
	if err := RunAgent(shortCtx(t), []string{"remove", "-data-dir", def, "second"}, io.Discard); err == nil || !strings.Contains(err.Error(), "stops second") {
		t.Fatalf("remove the node refuses: %v", err)
	}
	if s, _ := loadSettings(def); len(s.Agents) != 2 || loadDrain(drainPath(def, "second")) == nil {
		t.Fatalf("refused, the agent or its drain went: %+v", s.Agents)
	}
	var drainedWhileServed bool
	n.reload = func(force bool) (int, any) {
		drainedWhileServed = loadDrain(drainPath(def, "second")) != nil
		return http.StatusOK, reloadAnswer{Stopped: []string{"second"}}
	}
	if err := RunAgent(shortCtx(t), []string{"remove", "-data-dir", def, "second", "-force"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !drainedWhileServed || loadDrain(drainPath(def, "second")) != nil {
		t.Errorf("drain while the node served the agent %v, after %v", drainedWhileServed, loadDrain(drainPath(def, "second")))
	}
	if s, _ := loadSettings(def); len(s.Agents) != 1 || s.Agents[0].Name != "helper" {
		t.Errorf("settings: %+v", s.Agents)
	}
	if sup.stops != 0 || !slices.Equal(n.reloads, []bool{false, true}) {
		t.Errorf("%d stops, reloads %v", sup.stops, n.reloads)
	}
}

// R5, R9: a change the node applies in place leaves its other agents
// running as they are, so one that no longer passes its checks does not
// stop it; a restart starts every agent again, so then it does.
func TestAgentSetInPlaceLeavesTheOtherAgentsChecks(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	s, _ := loadSettings(def)
	if err := os.RemoveAll(s.Agents[1].Dir); err != nil {
		t.Fatal(err)
	}
	if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Changed."}, io.Discard); err != nil {
		t.Fatalf("set next to an agent whose directory is gone: %v", err)
	}
	if !slices.Equal(n.reloads, []bool{false}) || sup.starts != 0 {
		t.Errorf("reloads %v, %d starts", n.reloads, sup.starts)
	}
	n.reload = func(bool) (int, any) { return http.StatusNotFound, nil }
	before, _ := os.ReadFile(filepath.Join(def, settingsFile))
	err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Again."}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), s.Agents[1].Dir) {
		t.Fatalf("restart with an agent whose directory is gone: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) || sup.stops != 0 {
		t.Errorf("refused, the settings changed or the node stopped (%d stops)", sup.stops)
	}
}

// R9: the command sees a reload it asked for through, also when it is
// cancelled meanwhile; an answer that is lost leaves the change saved
// and restarts nothing, since the node may have applied it.
func TestAgentSetSeesTheReloadThrough(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	ctx, cancel := context.WithCancel(shortCtx(t))
	n.reload = func(bool) (int, any) {
		cancel()
		time.Sleep(50 * time.Millisecond)
		return http.StatusOK, reloadAnswer{}
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper", "-description", "Changed."}, io.Discard); err != nil {
		t.Fatalf("set cancelled while the node reloads: %v", err)
	}
	n.reload = func(bool) (int, any) { return http.StatusInternalServerError, nil }
	err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Again."}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "answer was lost") {
		t.Fatalf("set whose answer is lost: %v", err)
	}
	if s, _ := loadSettings(def); s.Agents[0].Description != "Again." || sup.stops != 0 || sup.starts != 0 {
		t.Errorf("settings %+v, %d stops, %d starts", s.Agents[0], sup.stops, sup.starts)
	}
}

// R4, R9: the agents a change leaves are sent to the node as saved, so it
// keeps them, also when checking them resolves something, such as the
// full path of a command found on PATH.
func TestAgentSetSendsTheOtherAgentsAsSaved(t *testing.T) {
	def, _, n := inPlaceNode(t)
	s, _ := loadSettings(def)
	t.Setenv("PATH", filepath.Dir(s.Agents[1].Command)+string(os.PathListSeparator)+os.Getenv("PATH"))
	s.Path = os.Getenv("PATH")
	s.Agents[1].Command = filepath.Base(s.Agents[1].Command)
	writeSettings(t, def, s)
	var sent settings
	n.reload = func(bool) (int, any) {
		sent, _ = loadSettings(def)
		return http.StatusOK, reloadAnswer{}
	}
	if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Changed."}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(sent.Agents) != 2 || sent.Agents[1].Command != s.Agents[1].Command || sent.Agents[0].Description != "Changed." {
		t.Errorf("sent: %+v", sent.Agents)
	}
}

// R11: remove on a node that runs in the foreground keeps the agent's
// drain while the node says it still serves it; an agent added anew under
// its ID later starts out taking tasks.
func TestAgentRemoveFromAForegroundNodeKeepsItsDrain(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	n.activity = []agentActivity{{Name: "helper", State: activityIdle}, {Name: "second", State: activityIdle}}
	s, _ := loadSettings(def)
	s.Foreground = true
	writeSettings(t, def, s)
	if err := saveDrain(def, "second", drainMark{Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunAgent(shortCtx(t), []string{"remove", "-data-dir", def, "second"}, &out); err != nil {
		t.Fatal(err)
	}
	if loadDrain(drainPath(def, "second")) == nil || sup.stops != 0 || !strings.Contains(out.String(), "until it restarts") {
		t.Errorf("drain %v, %d stops\n%s", loadDrain(drainPath(def, "second")), sup.stops, &out)
	}
	// Once the node restarted, it no longer offers the removed agent.
	n.mu.Lock()
	n.activity = n.activity[:1]
	n.mu.Unlock()
	if err := RunAgent(shortCtx(t), []string{"add", "-data-dir", def, "codex", "-y", "-name", "second", "-dir", t.TempDir(), "-command", s.Agents[1].Command}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if after, _ := loadSettings(def); len(after.Agents) != 2 || after.Agents[1].ID != "second" || loadDrain(drainPath(def, "second")) != nil {
		t.Errorf("added again: %+v, drain %v", after.Agents, loadDrain(drainPath(def, "second")))
	}
}

// R11: remove that restarts the node keeps the agent, its state and the
// running service when the restart fails.
func TestAgentRemoveRollsBackAFailedRestart(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	n.reload = func(bool) (int, any) { return http.StatusNotFound, nil }
	if err := saveDrain(def, "second", drainMark{Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(def, settingsFile))
	sup.failStarts = 1
	err := RunAgent(shortCtx(t), []string{"remove", "-data-dir", def, "second"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "Nothing was removed") {
		t.Fatalf("remove whose restart fails: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) {
		t.Errorf("settings changed:\n%s", after)
	}
	if loadDrain(drainPath(def, "second")) == nil || !sup.running || sup.starts != 2 {
		t.Errorf("drain %v, service running %v after %d starts", loadDrain(drainPath(def, "second")), sup.running, sup.starts)
	}
}

// R1, R2, R8, R9: what agent set does for each answer of the node, with
// another agent busy or idle: whether it restarts the node, what it saves
// and what it says. A restart never skips the busy check without -force,
// and a command cancelled meanwhile restarts nothing.
func TestAgentSetForEachAnswerOfTheNode(t *testing.T) {
	const (
		kept    = "Kept."
		changed = "Changed."
	)
	partial := func(bool) (int, any) {
		return http.StatusInternalServerError, reloadError{Kind: reloadPartial, Err: "start agent helper: no port"}
	}
	for _, tc := range []struct {
		name     string
		reload   func(force bool) (int, any)
		busy     bool // the other agent has a task
		mute     bool // the node does not say what its agents do
		cancel   bool // the command is cancelled while the node reloads
		wantErr  string
		restarts int
		saved    string
	}{
		{name: "applied", reload: func(bool) (int, any) { return http.StatusOK, reloadAnswer{} }, busy: true, saved: changed},
		{name: "applied though cancelled", reload: func(bool) (int, any) { return http.StatusOK, reloadAnswer{} }, busy: true, cancel: true, saved: changed},
		{name: "refused", reload: func(bool) (int, any) {
			return http.StatusUnprocessableEntity, reloadError{Kind: reloadRefused, Err: "no sign-in"}
		}, wantErr: "no sign-in", saved: kept},
		{name: "busy", reload: func(bool) (int, any) {
			return http.StatusConflict, reloadError{Kind: reloadBusy, Err: "the change stops helper"}
		}, wantErr: "stops helper", saved: kept},
		{name: "answer lost", reload: func(bool) (int, any) { return http.StatusInternalServerError, nil }, wantErr: "answer was lost", saved: changed},
		{name: "cannot reload, busy", reload: func(bool) (int, any) { return http.StatusNotFound, nil }, busy: true, wantErr: "of second", saved: kept},
		{name: "cannot reload, idle", reload: func(bool) (int, any) { return http.StatusNotFound, nil }, restarts: 1, saved: changed},
		{name: "cannot reload, mute", reload: func(bool) (int, any) { return http.StatusNotFound, nil }, mute: true, wantErr: "did not say", saved: kept},
		{name: "cannot reload, cancelled", reload: func(bool) (int, any) { return http.StatusNotFound, nil }, cancel: true, wantErr: "canceled", saved: kept},
		{name: "partly changed, busy", reload: partial, busy: true, wantErr: "of second", saved: kept},
		{name: "partly changed, idle", reload: partial, restarts: 1, saved: changed},
		{name: "partly changed, cancelled", reload: partial, cancel: true, wantErr: "partly changed", saved: kept},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def, sup, n := inPlaceNode(t)
			state := activityIdle
			if tc.busy {
				state = activityBusy
			}
			n.activity = []agentActivity{{Name: "helper", State: activityIdle}, {Name: "second", State: state}}
			n.mute = tc.mute
			s, _ := loadSettings(def)
			s.Agents[0].Description = kept
			writeSettings(t, def, s)
			ctx, cancel := context.WithCancel(shortCtx(t))
			n.reload = func(force bool) (int, any) {
				if tc.cancel {
					cancel()
				}
				return tc.reload(force)
			}
			err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper", "-description", changed}, io.Discard)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("error %v, want %q", err, tc.wantErr)
			}
			if sup.starts != tc.restarts || tc.restarts == 0 && sup.stops != 0 {
				t.Errorf("%d stops, %d starts, want %d restarts", sup.stops, sup.starts, tc.restarts)
			}
			if s, _ := loadSettings(def); s.Agents[0].Description != tc.saved {
				t.Errorf("saved %q, want %q", s.Agents[0].Description, tc.saved)
			}
		})
	}
}

// R11: while a node in the foreground still offers a removed agent, its
// drain stays and its name is not taken again.
func TestAgentAddWaitsForTheRemovedAgentToStop(t *testing.T) {
	def, _, n := inPlaceNode(t)
	n.activity = []agentActivity{{Name: "helper", State: activityIdle}, {Name: "second", State: activityIdle}}
	s, _ := loadSettings(def)
	s.Foreground = true
	writeSettings(t, def, s)
	if err := saveDrain(def, "second", drainMark{Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := RunAgent(shortCtx(t), []string{"remove", "-data-dir", def, "second"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	add := []string{"add", "-data-dir", def, "codex", "-y", "-name", "second", "-dir", t.TempDir(), "-command", s.Agents[1].Command}
	if err := RunAgent(shortCtx(t), add, io.Discard); err == nil || !strings.Contains(err.Error(), "still offers the removed agent") {
		t.Fatalf("add while the removed agent is served: %v", err)
	}
	if loadDrain(drainPath(def, "second")) == nil {
		t.Error("the drain of the agent still served was lifted")
	}
}

// The local agent API answers a reload with a status that says what the
// command does next (askNodeReload).
func TestServeReloadStatuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want int
	}{
		{nil, http.StatusOK},
		{&reloadError{Kind: reloadBusy, Err: "busy"}, http.StatusConflict},
		{&reloadError{Kind: reloadRefused, Err: "refused"}, http.StatusUnprocessableEntity},
		{&reloadError{Kind: reloadPartial, Err: "partial"}, http.StatusInternalServerError},
		{errors.New("other"), http.StatusInternalServerError},
	} {
		var forced bool
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/agents/reload", strings.NewReader(`{"force":true}`))
		serveReload(w, r, func(force bool) (reloadAnswer, error) {
			forced = force
			return reloadAnswer{Kept: []string{"one"}}, tc.err
		})
		if w.Code != tc.want || !forced {
			t.Errorf("%v: status %d, forced %v", tc.err, w.Code, forced)
		}
		if tc.err != nil {
			var got reloadError
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Err != tc.err.Error() {
				t.Errorf("%v: body %s", tc.err, w.Body)
			}
		}
	}
}
