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
	agents, err := newAgents(t.Context(), &c, testEgress(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	reg = &fakeRegistry{}
	h = &agentHost{ctx: ctx, dataDir: def, registry: reg, ownerEnvRead: true, fromSettings: true}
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

// pendingAgents are, by data directory, the agents a test changed with
// changeAgents and has not had a node take yet: as a command, it sends
// them and the revision of the settings it changed them from.
var pendingAgents sync.Map

// reloadSaved asks h to serve the agents as changeAgents left them, or as
// saved, made from the settings saved now.
func reloadSaved(t *testing.T, h *agentHost, force bool) (reloadAnswer, error) {
	t.Helper()
	s, err := loadSettings(h.dataDir)
	if err != nil {
		t.Fatal(err)
	}
	agents := s.Agents
	if p, ok := pendingAgents.Load(h.dataDir); ok {
		agents = p.([]agentConfig)
	}
	return h.reload(reloadRequest{Agents: slices.Clone(agents), Base: agentsRevision(s.Agents), Force: force})
}

// changeAgents changes the node's agents as change leaves them, for the
// next reloadSaved, from what the last change left or else the saved
// agents.
func changeAgents(t *testing.T, def string, change func(agents []agentConfig) []agentConfig) {
	t.Helper()
	s, err := loadSettings(def)
	if err != nil {
		t.Fatal(err)
	}
	agents := s.Agents
	if p, ok := pendingAgents.Load(def); ok {
		agents = p.([]agentConfig)
	}
	pendingAgents.Store(def, change(slices.Clone(agents)))
}

// savedRevision is the revision of the agents saved now.
func savedRevision(t *testing.T, def string) string {
	t.Helper()
	s, err := loadSettings(def)
	if err != nil {
		t.Fatal(err)
	}
	return agentsRevision(s.Agents)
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
	answer, err := reloadSaved(t, h, false)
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
	if _, err := reloadSaved(t, h, false); err != nil {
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
	if _, err := reloadSaved(t, h, false); err != nil {
		t.Fatal(err)
	}
	if got := reg.take(); !slices.Equal(got, []string{"withdraw renamed", "offer three"}) {
		t.Errorf("registry after a remove and an add: %v", got)
	}
	if serviceOf(h, "one") != one {
		t.Error("one was not kept")
	}
	if _, err := reloadSaved(t, h, false); err != nil {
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
	if _, err := reloadSaved(t, h, false); err != nil {
		t.Fatal(err)
	}
	reg.take()
	before := serviceOf(h, "codex")
	if before == nil {
		t.Fatalf("served: %v", h.names())
	}
	if _, err := reloadSaved(t, h, false); err != nil {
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
	copied, err := saveDefinition(def, "two", toml)
	if err != nil {
		t.Fatal(err)
	}
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Definition = copied; return a })
	if _, err := reloadSaved(t, h, false); err != nil {
		t.Fatal(err)
	}
	reg.take()
	before := serviceOf(h, "two")
	write(t, definitionCopy(def, "two", copied), strings.Replace(codexAgentFile, "docs", "API docs", 1))
	if _, err := reloadSaved(t, h, false); err != nil {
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
		changeAgents(t, def, change)
		_, err := reloadSaved(t, h, false)
		if reloadKind(err) != reloadRefused {
			t.Errorf("%s: %v", name, err)
		}
		if serviceOf(h, "one") != one || serviceOf(h, "two") != two || two.closing {
			t.Errorf("%s: the agents changed", name)
		}
		if got := reg.take(); len(got) != 0 {
			t.Errorf("%s: registry %v", name, got)
		}
		pendingAgents.Delete(def)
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
	if _, err := reloadSaved(t, h, false); err != nil {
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
	_, err := reloadSaved(t, h, false)
	if reloadKind(err) != reloadBusy || !strings.Contains(err.Error(), "two") || strings.Contains(err.Error(), "one,") {
		t.Fatalf("a change of busy two: %v", err)
	}
	if serviceOf(h, "two") != two || two.closing {
		t.Error("refused, two did not stay as it was")
	}
	if got := reg.take(); len(got) != 0 {
		t.Errorf("registry: %v", got)
	}
	if _, err := reloadSaved(t, h, true); err != nil {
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
		run, _, why, _ := h.svc.admit(h.svc.life, e, taskSender{peer: testSender}, nil, "work", cancel)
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
	_, err := reloadSaved(t, h, false)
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
	if _, err := reloadSaved(t, h, false); reloadKind(err) != reloadRefused {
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
	if _, err := reloadSaved(t, h, false); reloadKind(err) != reloadPartial || !strings.Contains(err.Error(), "could not take the change back whole") {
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
	_, err := reloadSaved(t, h, false)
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
	copied, err := saveDefinition(def, "two", toml)
	if err != nil {
		t.Fatal(err)
	}
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Definition = copied; return a })
	if _, err := reloadSaved(t, h, false); err != nil {
		t.Fatal(err)
	}
	copyPath := definitionCopy(def, "two", copied)
	original, _ := os.ReadFile(copyPath)
	// A rename with a new definition that the network refuses.
	write(t, copyPath, strings.Replace(codexAgentFile, "docs", "API docs", 1))
	reg.refuse = []string{"renamed"}
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Name = "renamed"; return a })
	if _, err := reloadSaved(t, h, false); reloadKind(err) != reloadRefused {
		t.Fatalf("a rename the network refuses: %v", err)
	}
	// The node put the settings back; the copy, which the test wrote
	// itself, the test puts back. The next change leaves two be.
	write(t, copyPath, string(original))
	pendingAgents.Delete(def)
	reg.take()
	served := serviceOf(h, "two")
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[0].Description = "Changed."; return a })
	if _, err := reloadSaved(t, h, false); err != nil {
		t.Fatal(err)
	}
	if serviceOf(h, "two") != served {
		t.Error("the agent served again was replaced by an unrelated change")
	}
	if got := reg.take(); !slices.Equal(got, []string{"withdraw one", "offer one"}) {
		t.Errorf("registry: %v", got)
	}
}

// R12: the node saves the agents it serves once a reload changed them,
// and forgets the drain and the definition copy of an agent it removed,
// so that an agent added later under its ID starts anew.
func TestReloadForgetsARemovedAgent(t *testing.T) {
	h, _, def := hostNode(t)
	toml := writeDefinition(t, t.TempDir(), ".codex/agents/docs-writer.toml", codexAgentFile)
	s, _ := loadSettings(def)
	agents := slices.Clone(s.Agents)
	agents[1].Definition = definitionCopyFor(t, def, "two", toml)
	if _, err := h.reload(reloadRequest{Agents: agents, Definitions: map[string]string{"two": toml}, Base: agentsRevision(s.Agents)}); err != nil {
		t.Fatal(err)
	}
	if after, _ := loadSettings(def); len(after.Agents) != 2 || after.Agents[1].Definition != agents[1].Definition {
		t.Fatalf("saved: %+v", after.Agents)
	}
	if _, err := os.Stat(agents[1].Definition); err != nil {
		t.Fatalf("the node did not copy the definition: %v", err)
	}
	if err := saveDrain(def, "two", drainMark{Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.reload(reloadRequest{Agents: agents[:1], Base: savedRevision(t, def)}); err != nil {
		t.Fatal(err)
	}
	if after, _ := loadSettings(def); len(after.Agents) != 1 || after.Agents[0].ID != "one" {
		t.Errorf("saved after the remove: %+v", after.Agents)
	}
	if _, err := os.Stat(agents[1].Definition); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the removed agent's definition copy stays: %v", err)
	}
	if loadDrain(drainPath(def, "two")) != nil {
		t.Error("the removed agent's drain stays")
	}
}

// R8, R12: a change taken back leaves the settings and the definition
// copies as they were before the reload.
func TestReloadTakenBackPutsTheSettingsBack(t *testing.T) {
	h, reg, def := hostNode(t)
	toml := writeDefinition(t, t.TempDir(), ".codex/agents/docs-writer.toml", codexAgentFile)
	s, _ := loadSettings(def)
	agents := slices.Clone(s.Agents)
	agents[1].Definition = definitionCopyFor(t, def, "two", toml)
	if _, err := h.reload(reloadRequest{Agents: agents, Definitions: map[string]string{"two": toml}, Base: agentsRevision(s.Agents)}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(def, settingsFile))
	original, _ := os.ReadFile(agents[1].Definition)

	changed := writeDefinition(t, t.TempDir(), ".codex/agents/docs-writer.toml", strings.Replace(codexAgentFile, "docs", "API docs", 1))
	next := slices.Clone(agents)
	next[1].Name = "renamed"
	next[1].Definition = definitionCopyFor(t, def, "two", changed)
	reg.refuse = []string{"renamed"}
	if _, err := h.reload(reloadRequest{Agents: next, Definitions: map[string]string{"two": changed}, Base: savedRevision(t, def)}); reloadKind(err) != reloadRefused {
		t.Fatalf("a rename the network refuses: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) {
		t.Errorf("settings after the change was taken back:\n%s", after)
	}
	if copied, _ := os.ReadFile(agents[1].Definition); !bytes.Equal(copied, original) {
		t.Errorf("definition after the change was taken back:\n%s", copied)
	}
	if _, err := os.Stat(next[1].Definition); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the definition of the change taken back stays: %v", err)
	}
}

// R9: the node takes only a change made from the settings it has, so a
// command whose change was made before another change went on cannot
// undo that change unseen.
func TestReloadRefusesAChangeMadeFromOlderSettings(t *testing.T) {
	h, _, def := hostNode(t)
	s, _ := loadSettings(def)
	old := agentsRevision(s.Agents)
	first := slices.Clone(s.Agents)
	first[0].Description = "First."
	if _, err := h.reload(reloadRequest{Agents: first, Base: old}); err != nil {
		t.Fatal(err)
	}
	second := slices.Clone(s.Agents)
	second[1].Description = "Second."
	_, err := h.reload(reloadRequest{Agents: second, Base: old})
	if reloadKind(err) != reloadRefused || !strings.Contains(err.Error(), "agents changed while") {
		t.Fatalf("a change made from older settings: %v", err)
	}
	if after, _ := loadSettings(def); after.Agents[0].Description != "First." || after.Agents[1].Description != "" {
		t.Errorf("saved: %+v", after.Agents)
	}
}

// R8, R12: an agent the settings have is not new to a reload, also when
// the node does not serve it, as after a change it could not take back
// whole: it keeps its drain.
func TestReloadKeepsTheDrainOfAnAgentItDoesNotServe(t *testing.T) {
	h, reg, def := hostNode(t)
	if err := saveDrain(def, "two", drainMark{Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// two cannot be served again once stopped: the node is partly changed.
	reg.refuse = []string{"dos", "two"}
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Name = "dos"; return a })
	if _, err := reloadSaved(t, h, false); reloadKind(err) != reloadPartial {
		t.Fatalf("partly changed: %v", err)
	}
	pendingAgents.Delete(def)
	if h.proxy("two") != nil {
		t.Fatal("two is served")
	}
	// An unrelated change serves two again, still drained.
	reg.refuse = nil
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[0].Description = "Changed."; return a })
	if _, err := reloadSaved(t, h, false); err != nil {
		t.Fatal(err)
	}
	if h.proxy("two") == nil || loadDrain(drainPath(def, "two")) == nil {
		t.Errorf("two served %v, drain %v", h.proxy("two") != nil, loadDrain(drainPath(def, "two")))
	}
}

// R5: an agent the change leaves as it is that can't be made again does not
// stop the change of another: the node goes on with the one it serves, or
// serves one it does not serve as unavailable.
func TestReloadLeavesAnotherAgentThatCantStart(t *testing.T) {
	h, reg, def := hostNode(t)
	toml := writeDefinition(t, t.TempDir(), ".codex/agents/docs-writer.toml", codexAgentFile)
	copied, err := saveDefinition(def, "two", toml)
	if err != nil {
		t.Fatal(err)
	}
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Definition = copied; return a })
	if _, err := reloadSaved(t, h, false); err != nil {
		t.Fatal(err)
	}
	pendingAgents.Delete(def)
	change := func(description string) {
		t.Helper()
		changeAgents(t, def, func(a []agentConfig) []agentConfig { a[0].Description = description; return a })
		if _, err := reloadSaved(t, h, false); err != nil {
			t.Fatalf("a change of one: %v", err)
		}
		pendingAgents.Delete(def)
		if s, _ := loadSettings(def); s.Agents[0].Description != description || h.proxy("one") == nil {
			t.Errorf("one is not changed: %+v", s.Agents[0])
		}
	}

	served := serviceOf(h, "two")
	write(t, copied, "broken")
	change("First.")
	if serviceOf(h, "two") != served || served.unavailable != nil {
		t.Error("the agent served was replaced")
	}

	// two cannot be served again once stopped: the node is partly changed.
	reg.refuse = []string{"dos", "two"}
	write(t, copied, codexAgentFile)
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Name = "dos"; return a })
	if _, err := reloadSaved(t, h, false); reloadKind(err) != reloadPartial {
		t.Fatalf("partly changed: %v", err)
	}
	pendingAgents.Delete(def)
	reg.refuse = nil
	write(t, copied, "broken")
	change("Second.")
	if two := serviceOf(h, "two"); two == nil || two.unavailable == nil {
		t.Errorf("two is not served as unavailable: %+v", two)
	}

	// The same agent, changed, must pass its checks.
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Description = "Changed."; return a })
	if _, err := reloadSaved(t, h, false); reloadKind(err) != reloadRefused {
		t.Errorf("a change of the agent that can't start: %v", err)
	}
	pendingAgents.Delete(def)
}

// R4: a reload holds the settings lock, as every writer of the settings
// does, so that a command that saves them itself waits for it.
func TestReloadHoldsTheSettingsLock(t *testing.T) {
	h, _, def := hostNode(t)
	unlock, err := lockSettings(t.Context(), def, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[0].Description = "Changed."; return a })
	done := make(chan error, 1)
	go func() { _, err := reloadSaved(t, h, false); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("the reload did not wait for the lock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// R12: a new agent whose ID an agent the node still serves has, as after
// a remove the node did not apply, takes its drain away only once it
// takes over: a change refused, or taken back, leaves the drain.
func TestReloadLiftsADrainOnlyWhenTheNewAgentTakesOver(t *testing.T) {
	h, reg, def := hostNode(t)
	if err := saveDrain(def, "two", drainMark{Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	// two was removed from the settings, but the node still serves it.
	s, _ := loadSettings(def)
	two := s.Agents[1]
	s.Agents = s.Agents[:1]
	writeSettings(t, def, s)

	gone := two
	gone.Dir = filepath.Join(t.TempDir(), "gone")
	if _, err := h.reload(reloadRequest{Agents: []agentConfig{s.Agents[0], gone}, Base: savedRevision(t, def)}); reloadKind(err) != reloadRefused {
		t.Fatalf("a re-add whose check fails: %v", err)
	}
	if loadDrain(drainPath(def, "two")) == nil {
		t.Fatal("a refused re-add lifted the drain of the agent still served")
	}

	again := two
	again.Description = "Again."
	reg.refuse = []string{"two"}
	if _, err := h.reload(reloadRequest{Agents: []agentConfig{s.Agents[0], again}, Base: savedRevision(t, def)}); err == nil {
		t.Fatal("a re-add the network refuses was applied")
	}
	if loadDrain(drainPath(def, "two")) == nil {
		t.Fatal("a re-add taken back lifted the drain")
	}

	reg.refuse = nil
	if _, err := h.reload(reloadRequest{Agents: []agentConfig{s.Agents[0], again}, Base: savedRevision(t, def)}); err != nil {
		t.Fatal(err)
	}
	if loadDrain(drainPath(def, "two")) != nil {
		t.Error("the new agent took over still drained")
	}
}

// R8: an agent served again after a change taken back keeps its tasks,
// and their results, as they were.
func TestReloadTakenBackKeepsTheAgentsTasks(t *testing.T) {
	h, reg, def := hostNode(t)
	tasks := serviceOf(h, "two").tasks
	if tasks == nil {
		t.Fatal("two has no task store")
	}
	reg.refuse = []string{"renamed"}
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].Name = "renamed"; return a })
	if _, err := reloadSaved(t, h, false); reloadKind(err) != reloadRefused {
		t.Fatalf("a rename the network refuses: %v", err)
	}
	if s := serviceOf(h, "two"); s == nil || s.tasks != tasks {
		t.Error("two, served again, lost its tasks")
	}
}

// R2: a node given its agents on its command line does not serve the
// agents of its settings, so it does not reload them, and the command
// restarts it instead.
func TestReloadRefusedByANodeNotFromSettings(t *testing.T) {
	h, _, def := hostNode(t)
	h.fromSettings = false
	s, _ := loadSettings(def)
	before, _ := os.ReadFile(filepath.Join(def, settingsFile))
	if _, err := h.reload(reloadRequest{Agents: s.Agents[:1]}); !errors.Is(err, errReloadNotHere) {
		t.Fatalf("reload of a node not from settings: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) {
		t.Errorf("settings changed:\n%s", after)
	}
}

// standInNode answers the local agent API of a running node: what its
// agents do, and a reload as reload says.
type standInNode struct {
	mu       sync.Mutex
	activity []agentActivity
	mute     bool // its activity API fails, as a node that hangs
	// working, when set, says what its agents do instead of activity.
	working func() []agentActivity
	reload  func(force bool) (int, any)
	// old makes it a node from before reloadPath, which answers 404;
	// unknown are settings it does not know, whose change it refuses as
	// serveReload does.
	old      bool
	unknown  []string
	reloads  []bool // the force of each reload asked
	requests []reloadRequest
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
		activity := append([]agentActivity{}, n.activity...)
		if n.working != nil {
			activity = n.working()
		}
		_ = json.NewEncoder(w).Encode(localAgentsActivity{Agents: activity})
	})
	mux.HandleFunc("POST "+reloadPath, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req reloadRequest
		_ = json.Unmarshal(raw, &req)
		n.mu.Lock()
		old, unknown := n.old, n.unknown
		n.mu.Unlock()
		if old {
			http.NotFound(w, r)
			return
		}
		for _, name := range unknown {
			if bytes.Contains(raw, []byte(`"`+name+`":`)) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_ = json.NewEncoder(w).Encode(reloadError{Kind: reloadUnsupported, Err: "unknown field " + name})
				return
			}
		}
		n.mu.Lock()
		n.reloads = append(n.reloads, req.Force)
		n.requests = append(n.requests, req)
		reload := n.reload
		n.mu.Unlock()
		status, body := reload(req.Force)
		// A node that applies a change saves it and says what it saved,
		// as agentHost.reload does.
		if a, ok := body.(reloadAnswer); ok && status == http.StatusOK && a.Revision == "" {
			a.Revision = agentsRevision(req.Agents)
			body = a
		}
		if status == http.StatusOK {
			s, _ := loadSettings(def)
			s.Agents = req.Agents
			writeSettings(t, def, s)
		}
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
// every agent a restart has; one that could not take a change back whole
// is left for the owner to restart.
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

	// A node that could not take a change back whole says so; the command
	// restarts nothing and leaves the settings, which the node put back.
	n.reload = func(bool) (int, any) {
		return http.StatusInternalServerError, reloadError{Kind: reloadPartial, Err: "start agent helper: no port"}
	}
	before, _ = os.ReadFile(filepath.Join(def, settingsFile))
	err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Partly."}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "nor take it all back") || !strings.Contains(err.Error(), "agentiscaled up") {
		t.Fatalf("a partly changed node: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) || sup.stops != stops || sup.starts != 1 {
		t.Errorf("partly changed, the settings changed or the node restarted: %d stops, %d starts", sup.stops, sup.starts)
	}
}

// R10, R11: remove on a node that keeps serving other agents asks the node
// to serve the others, and leaves the agent's state to the node; refused,
// it stays.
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
	n.reload = func(force bool) (int, any) { return http.StatusOK, reloadAnswer{Stopped: []string{"second"}} }
	if err := RunAgent(shortCtx(t), []string{"remove", "-data-dir", def, "second", "-force"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	// The node removes the agent's state once it stopped serving it
	// (TestReloadForgetsARemovedAgent); the command leaves it to it.
	if loadDrain(drainPath(def, "second")) == nil {
		t.Error("the command lifted the drain of an agent the node served")
	}
	if got := n.requests[len(n.requests)-1]; len(got.Agents) != 1 || got.Agents[0].Name != "helper" || !got.Force {
		t.Errorf("asked: %+v", got)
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
// stop it. Nor does it stop a change that restarts the node, which serves
// that agent as unavailable: the command says so.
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
	var out bytes.Buffer
	if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Again."}, &out); err != nil {
		t.Fatalf("restart with an agent whose directory is gone: %v\n%s", err, &out)
	}
	if !strings.Contains(out.String(), "Agent second has a problem") || !strings.Contains(out.String(), s.Agents[1].Dir) || strings.Contains(out.String(), "Agent helper has a problem") {
		t.Errorf("output:\n%s", &out)
	}
	after, _ := loadSettings(def)
	if after.Agents[0].Description != "Again." || after.Agents[1].Dir != s.Agents[1].Dir || sup.stops == 0 || sup.starts != 1 || !sup.running {
		t.Errorf("agents %+v, %d stops, %d starts, running %v", after.Agents, sup.stops, sup.starts, sup.running)
	}
	stops := sup.stops // launchd is told to stop before a start too
	// The agent changed must still pass its own checks.
	err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "second", "-description", "Changed."}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), s.Agents[1].Dir) || sup.stops != stops {
		t.Errorf("a change of the agent whose directory is gone: %v, %d stops more", err, sup.stops-stops)
	}
}

// R9: the command sees a reload it asked for through, also when it is
// cancelled meanwhile; an answer that is lost restarts nothing and writes
// nothing, since the node may have applied the change, and its settings
// say whether it did.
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
	// The node saves what it serves: the settings say which it is.
	if s, _ := loadSettings(def); s.Agents[0].Description != "Changed." || sup.stops != 0 || sup.starts != 0 {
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
	if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Changed."}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if sent := n.requests[0]; len(sent.Agents) != 2 || sent.Agents[1].Command != s.Agents[1].Command || sent.Agents[0].Description != "Changed." {
		t.Errorf("sent: %+v", sent.Agents)
	}
}

// R1: a node run in the foreground from its settings applies a change in
// place as its background service does.
func TestAgentSetAppliesInPlaceInTheForeground(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	n.activity = []agentActivity{{Name: "helper", State: activityIdle}, {Name: "second", State: activityBusy}}
	s, _ := loadSettings(def)
	s.Foreground = true
	writeSettings(t, def, s)
	var out bytes.Buffer
	if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Changed."}, &out); err != nil {
		t.Fatalf("set on a node in the foreground: %v\n%s", err, &out)
	}
	if !slices.Equal(n.reloads, []bool{false}) || sup.stops != 0 || !strings.Contains(out.String(), "without a restart") {
		t.Errorf("reloads %v, %d stops\n%s", n.reloads, sup.stops, &out)
	}
	if after, _ := loadSettings(def); after.Agents[0].Description != "Changed." || !after.Foreground {
		t.Errorf("saved: %+v", after)
	}
}

// R2: the busy check of a restart is its last step before the stop: an
// agent that began a task while the command checked the agents and copied
// the definition refuses the change, which leaves nothing.
func TestAgentSetRestartChecksTheAgentsLast(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	n.reload = func(bool) (int, any) { return http.StatusNotFound, nil }
	role := writeDefinition(t, t.TempDir(), "role.toml", codexAgentFile)
	copied := definitionCopyFor(t, def, "helper", role)
	n.working = func() []agentActivity {
		state := activityIdle
		if _, err := os.Stat(copied); err == nil {
			state = activityBusy // a task that began once the change was under way
		}
		return []agentActivity{{Name: "helper", State: activityIdle}, {Name: "second", State: state}}
	}
	before, _ := os.ReadFile(filepath.Join(def, settingsFile))
	err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-definition", role}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "of second") {
		t.Fatalf("restart while second began a task: %v", err)
	}
	if _, err := os.Stat(copied); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused definition stays: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) || sup.stops != 0 {
		t.Errorf("%d stops; settings:\n%s", sup.stops, after)
	}
}

// R2: a background service that runs agents but whose node does not say
// what they do, as when its agent API is not there, is restarted only
// with -force.
func TestAgentSetRestartNeedsAnswerFromARunningService(t *testing.T) {
	def, sup, _ := inPlaceNode(t)
	if err := os.Remove(filepath.Join(def, localAgentSocketName)); err != nil {
		t.Fatal(err)
	}
	set := []string{"set", "-data-dir", def, "helper", "-description", "Changed."}
	err := RunAgent(shortCtx(t), set, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "-force") || sup.stops != 0 {
		t.Fatalf("restart of a service whose node does not answer: %v, %d stops", err, sup.stops)
	}
	if s, _ := loadSettings(def); s.Agents[0].Description == "Changed." {
		t.Error("the change was saved")
	}
	if err := RunAgent(shortCtx(t), append(set, "-force"), io.Discard); err != nil || sup.starts != 1 {
		t.Fatalf("with -force: %v, %d starts", err, sup.starts)
	}
}

// The caller's cancellation reaches agent remove: cancelled before it
// restarts the node, it changes nothing.
func TestAgentRemoveHonorsCancellation(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	ctx, cancel := context.WithCancel(shortCtx(t))
	n.reload = func(bool) (int, any) {
		cancel()
		return http.StatusNotFound, nil
	}
	before, _ := os.ReadFile(filepath.Join(def, settingsFile))
	if err := RunAgent(ctx, []string{"remove", "-data-dir", def, "second"}, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("remove cancelled: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) || sup.stops != 0 {
		t.Errorf("%d stops; settings:\n%s", sup.stops, after)
	}
}

// R2, R9: a command that saves the settings itself takes their lock
// again and saves its change only on the agents it was made from, also
// one that leaves no agent, as a reload the node went on with meanwhile
// changed them; the rest of the settings are kept as they are now.
func TestSaveAndRestartTakesTheSettingsAsTheyAreNow(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	n.reload = func(bool) (int, any) { return http.StatusNotFound, nil }
	n.activity = []agentActivity{{Name: "helper", State: activityIdle}, {Name: "second", State: activityIdle}}
	read, _ := loadSettings(def)

	// The agents changed since the command read them.
	now := read
	now.Agents = append(slices.Clone(read.Agents), read.Agents[0])
	now.Agents[2].Name, now.Agents[2].ID = "third", "third"
	writeSettings(t, def, now)
	_, err := applyAgents(shortCtx(t), agentEdit{dataDir: def, saved: read, agents: nil}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "changed while") || sup.stops != 0 {
		t.Fatalf("removing every agent after another change: %v, %d stops", err, sup.stops)
	}
	if after, _ := loadSettings(def); len(after.Agents) != 3 {
		t.Errorf("saved: %+v", after.Agents)
	}

	// Only another setting changed: it is kept.
	now = read
	now.LogLevel = "debug"
	writeSettings(t, def, now)
	changed := slices.Clone(read.Agents)
	changed[0].Description = "Changed."
	if _, err := applyAgents(shortCtx(t), agentEdit{dataDir: def, saved: read, agents: changed}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if after, _ := loadSettings(def); after.LogLevel != "debug" || after.Agents[0].Description != "Changed." || sup.starts != 1 {
		t.Errorf("saved: log level %q, %+v, %d starts", after.LogLevel, after.Agents[0], sup.starts)
	}
}

// R9: a forced command cancelled before the restart stops the node
// restarts nothing and saves nothing.
func TestForcedRestartHonorsCancellation(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	n.reload = func(bool) (int, any) { return http.StatusNotFound, nil }
	ctx, cancel := context.WithCancel(shortCtx(t))
	supervised := machineServices.command
	machineServices.command = func(c context.Context, name string, args ...string) ([]byte, error) {
		if slices.Contains(args, "is-active") || slices.Contains(args, "print") {
			cancel() // while the command checks the agents it restarts
		}
		return supervised(c, name, args...)
	}
	before, _ := os.ReadFile(filepath.Join(def, settingsFile))
	err := RunAgent(ctx, []string{"remove", "-data-dir", def, "second", "-force"}, io.Discard)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("forced remove cancelled: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) || sup.stops != 0 {
		t.Errorf("%d stops; settings:\n%s", sup.stops, after)
	}
}

// R12: agent drain finds the agent and writes its drain under the
// settings lock, so that no reload comes in between, and gives the lock
// back before it waits.
func TestAgentDrainWaitsForTheSettingsLock(t *testing.T) {
	def, _, n := inPlaceNode(t)
	n.activity = []agentActivity{{Name: "helper", State: activityIdle}, {Name: "second", State: activityIdle}}
	unlock, err := lockSettings(t.Context(), def, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- RunAgent(shortCtx(t), []string{"drain", "-data-dir", def, "second"}, io.Discard)
	}()
	select {
	case err := <-done:
		t.Fatalf("drain did not wait for the lock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if loadDrain(drainPath(def, "second")) != nil {
		t.Fatal("drain written without the lock")
	}
	unlock()
	// The stand-in node does not report drains, which the command says.
	if err := <-done; err != nil && !strings.Contains(err.Error(), "the drain is saved") {
		t.Fatal(err)
	}
	if loadDrain(drainPath(def, "second")) == nil {
		t.Error("not drained")
	}
	// The lock is free again once the command is done.
	again, err := lockSettings(shortCtx(t), def, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	again()
}

// R11: a removed agent keeps its drain also when the node that runs does
// not say what it serves, which only -force changes.
func TestAgentRemoveKeepsTheDrainWhenTheNodeDoesNotSay(t *testing.T) {
	def, _, n := inPlaceNode(t)
	n.reload = func(bool) (int, any) { return http.StatusNotFound, nil }
	n.mute = true
	s, _ := loadSettings(def)
	s.Foreground = true
	writeSettings(t, def, s)
	if err := saveDrain(def, "second", drainMark{Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := RunAgent(shortCtx(t), []string{"remove", "-data-dir", def, "second", "-force"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if after, _ := loadSettings(def); len(after.Agents) != 1 || loadDrain(drainPath(def, "second")) == nil {
		t.Errorf("agents %+v, drain %v", after.Agents, loadDrain(drainPath(def, "second")))
	}
}

// R11: remove on a node that runs in the foreground and cannot reload,
// such as one run with -agent, keeps the agent's drain while the node
// says it still serves it; an agent added anew under its ID later starts
// out taking tasks.
func TestAgentRemoveFromAForegroundNodeKeepsItsDrain(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	n.reload = func(bool) (int, any) { return http.StatusNotFound, nil }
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
	if loadDrain(drainPath(def, "second")) == nil || sup.stops != 0 || !strings.Contains(out.String(), "Restart the node to apply it") {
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
	if err == nil || !strings.Contains(err.Error(), "settings are as they were") {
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
		{name: "answer lost", reload: func(bool) (int, any) { return http.StatusInternalServerError, nil }, wantErr: "answer was lost", saved: kept},
		{name: "cannot reload, busy", reload: func(bool) (int, any) { return http.StatusNotFound, nil }, busy: true, wantErr: "of second", saved: kept},
		{name: "cannot reload, idle", reload: func(bool) (int, any) { return http.StatusNotFound, nil }, restarts: 1, saved: changed},
		{name: "cannot reload, mute", reload: func(bool) (int, any) { return http.StatusNotFound, nil }, mute: true, wantErr: "did not say", saved: kept},
		{name: "cannot reload, cancelled", reload: func(bool) (int, any) { return http.StatusNotFound, nil }, cancel: true, wantErr: "canceled", saved: kept},
		{name: "partly changed", reload: partial, wantErr: "nor take it all back", saved: kept},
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

// R11: while a node in the foreground that cannot reload still offers a
// removed agent, its drain stays and its name is not taken again.
func TestAgentAddWaitsForTheRemovedAgentToStop(t *testing.T) {
	def, _, n := inPlaceNode(t)
	n.reload = func(bool) (int, any) { return http.StatusNotFound, nil }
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
	if err := RunAgent(shortCtx(t), add, io.Discard); err == nil || !strings.Contains(err.Error(), "still offers an agent named") {
		t.Fatalf("add while the removed agent is served: %v", err)
	}
	if loadDrain(drainPath(def, "second")) == nil {
		t.Error("the drain of the agent still served was lifted")
	}
}

// R2: with no node to ask, as when no socket is there or its path is too
// long for a socket (as macOS temporary directories can be), the command
// saves and restarts instead.
func TestAskNodeReloadWithoutANode(t *testing.T) {
	t.Parallel()
	long := filepath.Join(t.TempDir(), strings.Repeat("d", 120))
	if err := os.MkdirAll(long, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{t.TempDir(), long} {
		if _, err := askNodeReload(context.Background(), dir, reloadRequest{}); !errors.Is(err, errReloadUnavailable) {
			t.Errorf("reload with no node in %s: %v", dir, err)
		}
	}
	// A socket file there whose path is too long to dial.
	write(t, filepath.Join(long, localAgentSocketName), "")
	if _, err := askNodeReload(context.Background(), long, reloadRequest{}); !errors.Is(err, errReloadUnavailable) {
		t.Errorf("reload through a path too long: %v", err)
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
		{errReloadNotHere, http.StatusNotFound},
	} {
		var got reloadRequest
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/agents/reload", strings.NewReader(`{"agents":[{"runtime":"codex","name":"one"}],"definitions":{"one":"/d.md"},"force":true}`))
		serveReload(w, r, func(req reloadRequest) (reloadAnswer, error) {
			got = req
			return reloadAnswer{Kept: []string{"one"}}, tc.err
		})
		if w.Code != tc.want || !got.Force || len(got.Agents) != 1 || got.Agents[0].Name != "one" || got.Definitions["one"] != "/d.md" {
			t.Errorf("%v: status %d, request %+v", tc.err, w.Code, got)
		}
		if tc.err != nil && tc.err != errReloadNotHere {
			var got reloadError
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Err != tc.err.Error() {
				t.Errorf("%v: body %s", tc.err, w.Body)
			}
		}
	}
}

// An agent set up with -network=false is served without the network, so
// its turns get no token; the others keep it.
func TestReloadServesAnAgentWithoutTheNetwork(t *testing.T) {
	h, _, def := hostNode(t)
	network := &taskNetwork{}
	h.network = network
	changeAgents(t, def, func(a []agentConfig) []agentConfig {
		a[0].Description = "Served again."
		a[1].NoNetwork = true
		return a
	})
	if _, err := reloadSaved(t, h, false); err != nil {
		t.Fatal(err)
	}
	if one, two := serviceOf(h, "one"), serviceOf(h, "two"); one.network != network || two.network != nil {
		t.Errorf("network of one %p, two %p; want %p and none", one.network, two.network, network)
	}
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].NoNetwork = false; return a })
	if _, err := reloadSaved(t, h, false); err != nil {
		t.Fatal(err)
	}
	if two := serviceOf(h, "two"); two.network != network {
		t.Error("two did not get the network back")
	}
}

// A node that cannot take a change whole, because it predates reloadPath
// or does not know a setting of it, is restarted with the settings
// instead, so that it never saves the change without them; a node that
// knows the settings takes it in place.
func TestAgentSetRestartsANodeThatDoesNotKnowASetting(t *testing.T) {
	for _, tc := range []struct {
		name    string
		old     bool
		unknown []string
	}{
		{name: "from before the versioned reload", old: true},
		{name: "without no_network", unknown: []string{"no_network"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def, sup, n := inPlaceNode(t)
			n.old, n.unknown = tc.old, tc.unknown
			var out bytes.Buffer
			if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-network=false"}, &out); err != nil {
				t.Fatalf("set: %v\n%s", err, &out)
			}
			if len(n.requests) != 0 || sup.starts == 0 || strings.Contains(out.String(), "without a restart") {
				t.Errorf("reloads applied %d, starts %d\n%s", len(n.requests), sup.starts, &out)
			}
			if s, _ := loadSettings(def); !s.Agents[0].NoNetwork {
				t.Errorf("settings: %+v", s.Agents[0])
			}
		})
	}
	// A change without the setting needs nothing more of the node.
	def, sup, n := inPlaceNode(t)
	n.unknown = []string{"no_network"}
	if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Changed."}, io.Discard); err != nil {
		t.Fatal(err)
	}
	n.unknown = nil
	if err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-network=false"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(n.requests) != 2 || sup.starts != 0 || !n.requests[1].Agents[0].NoNetwork {
		t.Errorf("reloads %d, starts %d", len(n.requests), sup.starts)
	}
}

// The node refuses a reload with a setting it does not know before it
// changes anything, and the command takes that as a node it must restart.
func TestServeReloadRefusesAnUnknownSetting(t *testing.T) {
	called := false
	reload := func(reloadRequest) (reloadAnswer, error) { called = true; return reloadAnswer{}, nil }
	w := httptest.NewRecorder()
	serveReload(w, httptest.NewRequest(http.MethodPost, reloadPath, strings.NewReader(`{"agents":[{"name":"a","runtime":"codex","dir":"/x","from_the_future":true}],"base":""}`)), reload)
	var rerr reloadError
	_ = json.NewDecoder(w.Body).Decode(&rerr)
	if called || w.Code != http.StatusUnprocessableEntity || rerr.Kind != reloadUnsupported {
		t.Errorf("called %v, %d %+v", called, w.Code, rerr)
	}
	w = httptest.NewRecorder()
	serveReload(w, httptest.NewRequest(http.MethodPost, reloadPath, strings.NewReader(`{"agents":[{"name":"a","runtime":"codex","dir":"/x","no_network":true}],"base":""}`)), reload)
	if !called || w.Code != http.StatusOK {
		t.Errorf("a known setting: called %v, %d", called, w.Code)
	}
}

// A request the node cannot read, or one too large, is refused: only a
// setting it does not know asks the command to restart it.
func TestServeReloadRefusesARequestItCannotRead(t *testing.T) {
	called := false
	reload := func(reloadRequest) (reloadAnswer, error) { called = true; return reloadAnswer{}, nil }
	for name, tc := range map[string]struct {
		body   string
		status int
	}{
		"malformed":  {`{"agents":[{"name":`, http.StatusBadRequest},
		"wrong type": {`{"agents":{"name":"a"}}`, http.StatusBadRequest},
		"two values": {`{"agents":[],"base":""} {"agents":[]}`, http.StatusBadRequest},
		"too large":  {`{"agents":[],"base":"` + strings.Repeat("x", maxReloadRequest) + `"}`, http.StatusRequestEntityTooLarge},
	} {
		w := httptest.NewRecorder()
		serveReload(w, httptest.NewRequest(http.MethodPost, reloadPath, strings.NewReader(tc.body)), reload)
		var rerr reloadError
		_ = json.NewDecoder(w.Body).Decode(&rerr)
		if called || w.Code != tc.status || rerr.Kind != reloadRefused {
			t.Errorf("%s: called %v, %d %+v", name, called, w.Code, rerr)
		}
	}
}

// The command does not restart a node that refused the request, even with
// -force: a restart would stop the other agents' tasks for nothing.
func TestAgentSetDoesNotRestartForARefusedRequest(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	n.reload = func(bool) (int, any) {
		return http.StatusBadRequest, reloadError{Kind: reloadRefused, Err: "the node cannot read the change: unexpected EOF"}
	}
	before, _ := os.ReadFile(filepath.Join(def, settingsFile))
	err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Changed.", "-force"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "cannot read the change") {
		t.Fatalf("set: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) {
		t.Errorf("settings changed:\n%s", after)
	}
	if sup.stops != 0 || sup.starts != 0 {
		t.Errorf("restarted: %d stops, %d starts", sup.stops, sup.starts)
	}
}

// The command checks the reload it asked for by the revision the node
// answers with, not by reading the settings again.
func TestAgentSetChecksTheRevisionTheNodeApplied(t *testing.T) {
	def, sup, n := inPlaceNode(t)
	n.reload = func(bool) (int, any) { return http.StatusOK, reloadAnswer{Revision: "something else"} }
	var out bytes.Buffer
	err := RunAgent(shortCtx(t), []string{"set", "-data-dir", def, "helper", "-description", "Changed."}, &out)
	if err == nil || !strings.Contains(err.Error(), "not as it was sent") || strings.Contains(out.String(), "without a restart") {
		t.Fatalf("set: %v\n%s", err, &out)
	}
	if sup.starts != 0 {
		t.Errorf("restarted %d times", sup.starts)
	}
}

// The node answers a reload with the revision of the agents it saved.
func TestReloadAnswersTheRevisionItSaved(t *testing.T) {
	h, _, def := hostNode(t)
	changeAgents(t, def, func(a []agentConfig) []agentConfig { a[1].NoNetwork = true; return a })
	answer, err := reloadSaved(t, h, false)
	if err != nil {
		t.Fatal(err)
	}
	if answer.Revision == "" || answer.Revision != savedRevision(t, def) {
		t.Errorf("revision %q, saved %q", answer.Revision, savedRevision(t, def))
	}
}

// An agent the node can't start, such as one whose CLI is gone, leaves the
// node's other agents to start, takes no events, and fails each of its
// tasks with why (rule I3).
func TestAnAgentThatCantStartLeavesTheOthers(t *testing.T) {
	def, command := agentSetNode(t)
	env := []string{"CODEX_HOME=" + os.Getenv("CODEX_HOME")}
	c := config{dataDir: def, agents: []agentConfig{
		{Runtime: "codex", Name: "one", ID: "one", Dir: t.TempDir(), Command: command, Env: env},
		{Runtime: "codex", Name: "gone", ID: "gone", Dir: t.TempDir(), Command: filepath.Join(t.TempDir(), "codex"), Env: env},
	}}
	agents, err := newAgents(t.Context(), &c, testEgress(t))
	if err != nil {
		t.Fatalf("one agent that can't start stopped the node: %v", err)
	}
	if len(agents) != 2 {
		t.Fatalf("got %d agents", len(agents))
	}
	if _, ok := agents[0].svc.rt.(unavailableRuntime); ok {
		t.Error("the agent that can start is unavailable")
	}
	gone := agents[1].svc
	if gone.triggers != nil {
		t.Errorf("an agent that can't start takes events: %q", gone.triggers)
	}
	if a := gone.activity(); a.State != activityUnavailable || !strings.Contains(a.Unavailable, "not found") {
		t.Errorf("an agent that can't start shows as %s %q", a.State, a.Unavailable)
	}
	if a := agents[0].svc.activity(); a.State != activityIdle {
		t.Errorf("the agent that can start shows as %s", a.State)
	}
	_, err = gone.rt.Run(t.Context(), gone.dir, taskRequest{Task: "t"})
	if err == nil || !strings.Contains(err.Error(), "couldn't start") || !strings.Contains(err.Error(), "not found") {
		t.Errorf("a task of the agent that can't start: %v", err)
	}
}

// Rule I7: a reload whose settings save fails before the rename changes
// nothing; one whose folder sync fails after the rename stops the node, as
// a crash would, so it never runs agents other than the settings it reads
// when it starts again.
func TestReloadWhoseSettingsSaveFailsChangesNothingOrStops(t *testing.T) {
	t.Run("rename fails", func(t *testing.T) {
		h, _, def := hostNode(t)
		one, two := serviceOf(h, "one"), serviceOf(h, "two")
		before, _ := os.ReadFile(filepath.Join(def, settingsFile))
		s, _ := loadSettings(def)
		agents := slices.Clone(s.Agents)
		agents[1].Description = "Changed."
		failRenamesTo(t, filepath.Join(def, settingsFile))
		if _, err := h.reload(reloadRequest{Agents: agents, Base: agentsRevision(s.Agents)}); err == nil || !strings.Contains(err.Error(), "save settings") {
			t.Fatalf("reload whose save fails: %v", err)
		}
		if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) {
			t.Errorf("settings after the failed save:\n%s", after)
		}
		if serviceOf(h, "one") != one || serviceOf(h, "two") != two {
			t.Error("the node changed its agents for settings it couldn't save")
		}
	})
	t.Run("sync fails after the rename", func(t *testing.T) {
		h, _, def := hostNode(t)
		s, _ := loadSettings(def)
		agents := slices.Clone(s.Agents)
		agents[1].Description = "Changed."
		stop := stopOnSyncFailure(t)
		was := fileSteps
		t.Cleanup(func() { fileSteps = was })
		renamed := false
		fileSteps.rename = func(oldpath, newpath string) error {
			err := was.rename(oldpath, newpath)
			renamed = renamed || (err == nil && newpath == filepath.Join(def, settingsFile))
			return err
		}
		fileSteps.syncDir = func(dir string) error {
			if renamed && dir == def {
				return errors.New("injected sync failure")
			}
			return was.syncDir(dir)
		}
		err := runUntilStopped(func() error {
			_, err := h.reload(reloadRequest{Agents: agents, Base: agentsRevision(s.Agents)})
			return err
		})
		fileSteps = was
		if !renamed || !*stop {
			t.Fatalf("renamed %v, stopped %v, error %v: want the node stopped", renamed, *stop, err)
		}
		// The node starts again from the settings the disk holds.
		got, err := loadSettings(def)
		if err != nil || got.Agents[1].Description != "Changed." {
			t.Errorf("settings the next start reads: %+v, %v", got.Agents, err)
		}
	})
}
