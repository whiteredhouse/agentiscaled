package node

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// agentSetNode is a joined node with a fake codex, for the agent set tests,
// and the codex command. Its data directory is short, as the node's socket
// path must be on macOS.
func agentSetNode(t *testing.T) (dataDir, command string) {
	t.Helper()
	withDefaultDataDir(t)
	def := shortTempDir(t)
	mesh := newStandInMesh(t, "fine")
	command = filepath.Join(t.TempDir(), "codex")
	write(t, command, "#!/bin/sh\necho codex-cli-test\n")
	if err := os.Chmod(command, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "owner-codex"))
	write(t, filepath.Join(os.Getenv("CODEX_HOME"), "auth.json"), "{}")
	if err := os.MkdirAll(def, 0o700); err != nil {
		t.Fatal(err)
	}
	pid := seedNode(t, def, mesh.srv.URL, mesh.key)
	writeSettings(t, def, settings{Control: "https://control.test", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", Clients: "none", Foreground: true, PeerID: pid, MeshURL: mesh.srv.URL})
	return def, command
}

// agent set changes the settings it is given and keeps the others.
func TestAgentSetChangesOnlyWhatItIsGiven(t *testing.T) {
	def, command := agentSetNode(t)
	ctx := context.Background()
	work, other := t.TempDir(), t.TempDir()
	if err := RunAgent(ctx, []string{"add", "-data-dir", def, "codex", "-y", "-name", "helper", "-dir", work, "-command", command, "-description", "Helps.", "-dir-instructions=false"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	s, _ := loadSettings(def)
	if a := s.Agents[0]; a.ID != "helper" {
		t.Fatalf("a new agent's id: %+v", a)
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper"}, io.Discard); err == nil || !strings.Contains(err.Error(), "nothing to change") {
		t.Fatalf("set without a change: %v", err)
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "nobody", "-dir", other}, io.Discard); err == nil || !strings.Contains(err.Error(), "no agent named") {
		t.Fatalf("set of an unknown agent: %v", err)
	}
	var out bytes.Buffer
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper", "-dir-skills=false"}, &out); err != nil {
		t.Fatalf("set: %v\n%s", err, &out)
	}
	s, _ = loadSettings(def)
	if a := s.Agents[0]; len(s.Agents) != 1 || a.Name != "helper" || a.ID != "helper" || a.Dir != work || a.Description != "Helps." || !a.IgnoreDirInstructions || !a.IgnoreDirSkills || a.Command != command {
		t.Fatalf("after set -dir-skills=false: %+v", s.Agents)
	}
	// The node runs in the foreground and is not running: the change
	// waits for its next start.
	if !strings.Contains(out.String(), `change of agent "helper" is saved; the node serves it when it next starts`) || strings.Contains(out.String(), "Your network has") {
		t.Errorf("output:\n%s", &out)
	}
	// NAME may be left out when the machine offers one agent.
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "-dir", other, "-description="}, io.Discard); err != nil {
		t.Fatal(err)
	}
	s, _ = loadSettings(def)
	if a := s.Agents[0]; a.Dir != other || a.Description != "" || !a.IgnoreDirSkills {
		t.Fatalf("after set -dir: %+v", a)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"set", "-data-dir", def, "helper", "-runtime", "nope"}, "unknown"},
		{[]string{"set", "-data-dir", def, "helper", "-runtime", "acp"}, "needs the agent's command"},
		{[]string{"set", "-data-dir", def, "helper", "-runtime", "acp", "-command", `"my-agent acp`}, "never closed"},
		{[]string{"set", "-data-dir", def, "helper", "-name", "Bad.Name"}, "lowercase"},
		{[]string{"set", "-data-dir", def, "helper", "-dir", filepath.Join(other, "missing")}, "not a directory"},
	} {
		if err := RunAgent(ctx, tc.args, io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %v, want %q", tc.args, err, tc.want)
		}
	}
	if s2, _ := loadSettings(def); s2.Agents[0].Runtime != "codex" || s2.Agents[0].Name != "helper" {
		t.Fatalf("a refused set changed the agent: %+v", s2.Agents[0])
	}
}

// A renamed agent keeps its state where it is: its drain holds under the
// new name, and a new agent of the old name gets state of its own.
func TestAgentRenameKeepsItsState(t *testing.T) {
	def, command := agentSetNode(t)
	ctx := context.Background()
	if err := RunAgent(ctx, []string{"add", "-data-dir", def, "codex", "-y", "-name", "helper", "-dir", t.TempDir(), "-command", command}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := RunAgent(ctx, []string{"drain", "-data-dir", def, "helper", "-reason", "moving"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunAgent(ctx, []string{"rename", "-data-dir", def, "helper", "reviewer"}, &out); err != nil {
		t.Fatalf("rename: %v\n%s", err, &out)
	}
	for _, want := range []string{"Agent helper becomes reviewer", "when the node next starts", "needs the new name", "still drained; 'agentiscaled agent undrain reviewer'"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, &out)
		}
	}
	s, _ := loadSettings(def)
	if len(s.Agents) != 1 || s.Agents[0].Name != "reviewer" || s.Agents[0].ID != "helper" {
		t.Fatalf("after rename: %+v", s.Agents)
	}
	if d := loadDrain(drainPath(def, s.Agents[0].stateKey())); d == nil || d.Reason != "moving" {
		t.Fatalf("drain after rename: %+v", d)
	}
	out.Reset()
	if err := RunAgent(ctx, []string{"list", "-data-dir", def}, &out); err != nil || !strings.Contains(out.String(), "reviewer") || !strings.Contains(out.String(), "drained") {
		t.Fatalf("list after rename: %v\n%s", err, &out)
	}
	if err := RunAgent(ctx, []string{"undrain", "-data-dir", def, "reviewer"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if d := loadDrain(drainPath(def, "helper")); d != nil {
		t.Fatalf("undrain by the new name left %+v", d)
	}

	// The old name is free for a new agent, whose state is its own.
	if err := RunAgent(ctx, []string{"add", "-data-dir", def, "codex", "-y", "-name", "helper", "-dir", t.TempDir(), "-command", command}, io.Discard); err != nil {
		t.Fatal(err)
	}
	s, _ = loadSettings(def)
	if len(s.Agents) != 2 || s.Agents[1].Name != "helper" || s.Agents[1].ID != "helper-2" {
		t.Fatalf("a new agent of the old name: %+v", s.Agents)
	}
	// Replacing the renamed agent keeps its id, and so its state.
	if err := RunAgent(ctx, []string{"add", "-data-dir", def, "codex", "-y", "-replace", "-name", "reviewer", "-dir", t.TempDir(), "-command", command}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ = loadSettings(def); len(s.Agents) != 2 || s.Agents[0].Name != "reviewer" || s.Agents[0].ID != "helper" {
		t.Fatalf("after add -replace: %+v", s.Agents)
	}
	if err := RunAgent(ctx, []string{"rename", "-data-dir", def, "reviewer", "helper"}, io.Discard); err == nil || !strings.Contains(err.Error(), "already offers") {
		t.Fatalf("rename to a name in use: %v", err)
	}
	if err := RunAgent(ctx, []string{"rename", "-data-dir", def, "reviewer"}, io.Discard); err == nil || !strings.Contains(err.Error(), "OLD NEW") {
		t.Fatalf("rename without a new name: %v", err)
	}
}

// An agent saved before IDs keeps the state its name keyed when it is
// renamed: set saves that key as its ID.
func TestAgentRenameOfAnAgentSavedBeforeIDs(t *testing.T) {
	def, command := agentSetNode(t)
	s, _ := loadSettings(def)
	s.Agents = []agentConfig{{Runtime: "codex", Name: "old", Dir: t.TempDir(), Command: command, Env: []string{"CODEX_HOME=" + os.Getenv("CODEX_HOME")}}}
	writeSettings(t, def, s)
	if err := saveDrain(def, "old", drainMark{Reason: "kept"}); err != nil {
		t.Fatal(err)
	}
	if err := RunAgent(context.Background(), []string{"rename", "-data-dir", def, "old", "new"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	s, _ = loadSettings(def)
	if len(s.Agents) != 1 || s.Agents[0].Name != "new" || s.Agents[0].ID != "old" {
		t.Fatalf("after rename: %+v", s.Agents)
	}
	if d := loadDrain(drainPath(def, s.Agents[0].stateKey())); d == nil || d.Reason != "kept" {
		t.Fatalf("drain after rename: %+v", d)
	}
}

// set gives an agent a role, takes a changed file and takes the role away.
func TestAgentSetDefinition(t *testing.T) {
	def, command := agentSetNode(t)
	ctx := context.Background()
	project := t.TempDir()
	path := writeDefinition(t, project, ".codex/agents/docs-writer.toml", codexAgentFile)
	if err := RunAgent(ctx, []string{"add", "-data-dir", def, "codex", "-y", "-name", "writer", "-dir", t.TempDir(), "-command", command}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "writer", "-definition", path}, io.Discard); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(def, "agents", "writer", "definition.toml")
	s, _ := loadSettings(def)
	if a := s.Agents[0]; a.Definition != copyPath || a.Name != "writer" {
		t.Fatalf("after set -definition: %+v", a)
	}
	if err := RunAgent(ctx, []string{"rename", "-data-dir", def, "writer", "docs"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(copyPath); err != nil {
		t.Fatalf("copy after rename: %v", err)
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "docs", "-definition="}, io.Discard); err != nil {
		t.Fatal(err)
	}
	s, _ = loadSettings(def)
	if _, err := os.Stat(copyPath); !os.IsNotExist(err) || s.Agents[0].Definition != "" {
		t.Fatalf("after set -definition=: %+v, %v", s.Agents[0], err)
	}
}

// set refuses while any agent of the node has a task, which the restart
// would cancel, the agent it changes or another, unless forced.
func TestAgentSetRefusesABusyAgent(t *testing.T) {
	def, command := agentSetNode(t)
	ctx := context.Background()
	if err := RunAgent(ctx, []string{"add", "-data-dir", def, "codex", "-y", "-name", "helper", "-dir", t.TempDir(), "-command", command}, io.Discard); err != nil {
		t.Fatal(err)
	}
	listener, err := listenAgentSocket(filepath.Join(def, localAgentSocketName))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /agents", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(localAgentsActivity{Agents: []agentActivity{{Name: "helper", State: activityIdle}, {Name: "second", State: activityIdle, Waiting: 1}}})
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(listener)
	t.Cleanup(func() { srv.Close() })
	if err := RunAgent(ctx, []string{"rename", "-data-dir", def, "helper", "reviewer"}, io.Discard); err == nil || !strings.Contains(err.Error(), "waiting for an answer of second") || !strings.Contains(err.Error(), "agent drain second -wait") {
		t.Fatalf("rename of an idle agent next to a busy one: %v", err)
	}
	if err := RunAgent(ctx, []string{"rename", "-data-dir", def, "helper", "reviewer", "-force"}, io.Discard); err != nil {
		t.Fatalf("forced rename: %v", err)
	}
	if s, _ := loadSettings(def); s.Agents[0].Name != "reviewer" {
		t.Fatalf("after forced rename: %+v", s.Agents)
	}
}

func TestNewAgentID(t *testing.T) {
	t.Parallel()
	agents := []agentConfig{{Name: "reviewer", ID: "codex"}, {Name: "codex-2"}, {Name: "legacy"}}
	long := strings.Repeat("a", 62) + "b"
	for _, tc := range []struct {
		name string
		with []agentConfig
		want string
	}{
		{"helper", agents, "helper"},
		{"codex", agents, "codex-3"},
		{"legacy", agents, "legacy-2"},
		{long, []agentConfig{{Name: long}}, strings.Repeat("a", 61) + "-2"},
	} {
		if got := newAgentID(tc.name, tc.with); got != tc.want {
			t.Errorf("newAgentID(%q) = %q, want %q", tc.name, got, tc.want)
		}
		if !validAgentName(newAgentID(tc.name, tc.with)) {
			t.Errorf("newAgentID(%q) is not a valid key", tc.name)
		}
	}
}

// The wizard of add does not take a name the machine offers already, so
// that a new agent never changes another.
func TestAgentAddWizardRefusesATakenName(t *testing.T) {
	withDefaultDataDir(t)
	t.Setenv("XDG_DATA_HOME", "")
	bin := t.TempDir()
	write(t, filepath.Join(bin, "codex"), "#!/bin/sh\necho codex-cli-test\n")
	if err := os.Chmod(filepath.Join(bin, "codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	dir := t.TempDir()
	w, out := testWizard("helper\nother\n\n" + dir + "\n")
	w.taken = []string{"helper"}
	offer, err := w.chooseAgent(false, agentPolicy{}, nil)
	if err != nil || offer == nil || offer.name != "other" {
		t.Fatalf("offered %+v, %v\n%s", offer, err, out)
	}
	if !strings.Contains(out.String(), "already offers helper") {
		t.Errorf("output:\n%s", out)
	}
}

// set checks the agent as it will be, so that it can repair a saved agent
// the node would refuse: a definition moved to the other format, or a
// directory that is gone.
func TestAgentSetRepairsAnAgent(t *testing.T) {
	def, command := agentSetNode(t)
	ctx := context.Background()
	project := t.TempDir()
	toml := writeDefinition(t, project, ".codex/agents/docs-writer.toml", codexAgentFile)
	md := writeDefinition(t, project, ".claude/agents/security-reviewer.md", claudeAgentFile)
	work := t.TempDir()
	if err := RunAgent(ctx, []string{"add", "-data-dir", def, "codex", "-y", "-name", "writer", "-dir", work, "-command", command, "-definition", md}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "writer", "-definition", toml}, io.Discard); err != nil {
		t.Fatalf("set from a .md definition to a .toml one: %v", err)
	}
	s, _ := loadSettings(def)
	if a := s.Agents[0]; a.Definition != filepath.Join(def, "agents", "writer", "definition.toml") {
		t.Fatalf("after the switch: %+v", a)
	}
	if _, err := os.Stat(filepath.Join(def, "agents", "writer", "definition.md")); !os.IsNotExist(err) {
		t.Errorf("the .md copy stays: %v", err)
	}
	if err := os.RemoveAll(work); err != nil {
		t.Fatal(err)
	}
	moved := t.TempDir()
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "writer", "-dir", moved}, io.Discard); err != nil {
		t.Fatalf("set -dir of an agent whose directory is gone: %v", err)
	}
	if s, _ := loadSettings(def); s.Agents[0].Dir != moved {
		t.Fatalf("after set -dir: %+v", s.Agents[0])
	}
}

// A change whose start of the background service fails leaves the agent as
// it was, its settings and its definition's copy together, also when the
// service was not running and bringUp has saved the new settings.
func TestAgentSetRollsBackAFailedStart(t *testing.T) {
	def, command := agentSetNode(t)
	project := t.TempDir()
	md := writeDefinition(t, project, ".claude/agents/security-reviewer.md", claudeAgentFile)
	changed := writeDefinition(t, project, ".claude/agents/changed.md", strings.Replace(claudeAgentFile, "name: security-reviewer", "name: changed", 1))
	copied, err := copyDefinition(def, "writer", md)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := loadSettings(def)
	s.Foreground = false
	s.Agents = []agentConfig{{Runtime: "codex", Name: "writer", ID: "writer", Dir: t.TempDir(), Command: command, Definition: copied, Env: []string{"CODEX_HOME=" + os.Getenv("CODEX_HOME")}}}
	writeSettings(t, def, s)
	before, err := os.ReadFile(filepath.Join(def, settingsFile))
	if err != nil {
		t.Fatal(err)
	}
	supervisor := installTestSupervisor(t, def, false)
	supervisor.failStarts = 1
	err = RunAgent(context.Background(), []string{"set", "-data-dir", def, "writer", "-definition", changed, "-description", "Writes."}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "settings are as they were") {
		t.Fatalf("set with a failing start: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) {
		t.Errorf("settings after the failed set:\n%s\nwant\n%s", after, before)
	}
	if d, err := loadDefinition(copied); err != nil || d.Name != "security-reviewer" {
		t.Errorf("the saved definition's copy: %+v, %v", d, err)
	}
}

// addAgent applies the change the command meant to the agents as they are
// saved now, which another command may have changed since it read them.
func TestAddAgentChecksTheSavedAgentsAgain(t *testing.T) {
	def, command := agentSetNode(t)
	env := []string{"CODEX_HOME=" + os.Getenv("CODEX_HOME")}
	saved := agentConfig{Runtime: "codex", Name: "helper", ID: "helper", Dir: t.TempDir(), Command: command, Env: env}
	for _, tc := range []struct {
		name, id string
		change   agentChange
		want     string
	}{
		{"helper", "helper", agentNew, "already offers an agent named"},
		{"other", "helper", agentNew, "took the id helper"},
		{"helper", "gone", agentUpdate, "removed or changed"},
	} {
		c := config{dataDir: def, agents: []agentConfig{saved}}
		a := agentConfig{Runtime: "codex", Name: tc.name, ID: tc.id, Dir: t.TempDir(), Command: command, Env: env}
		if err := addAgent(context.Background(), &c, a, false, true, tc.change); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %s (%d): %v, want %q", tc.name, tc.id, tc.change, err, tc.want)
		}
		if len(c.agents) != 1 || c.agents[0].Dir != saved.Dir {
			t.Errorf("%s %s (%d) changed the agents: %+v", tc.name, tc.id, tc.change, c.agents)
		}
	}
	c := config{dataDir: def, agents: []agentConfig{saved}}
	a := saved
	a.Description = "Replaced."
	for _, change := range []agentChange{agentReplace, agentUpdate} {
		if err := addAgent(context.Background(), &c, a, false, true, change); err != nil || len(c.agents) != 1 || c.agents[0].Description != "Replaced." {
			t.Errorf("change %d: %v, %+v", change, err, c.agents)
		}
	}
}

// A task that begins on another agent while set asks or signs in still
// stops it, before the node's service is stopped: the last check is just
// before the stop.
func TestAgentSetRefusesATaskThatBeganMeanwhile(t *testing.T) {
	def, command := agentSetNode(t)
	s, _ := loadSettings(def)
	s.Foreground = false
	env := []string{"CODEX_HOME=" + os.Getenv("CODEX_HOME")}
	s.Agents = []agentConfig{
		{Runtime: "codex", Name: "helper", ID: "helper", Dir: t.TempDir(), Command: command, Env: env},
		{Runtime: "codex", Name: "second", ID: "second", Dir: t.TempDir(), Command: command, Env: env},
	}
	writeSettings(t, def, s)
	supervisor := installTestSupervisor(t, def, true)
	listener, err := listenAgentSocket(filepath.Join(def, localAgentSocketName))
	if err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /agents", func(w http.ResponseWriter, r *http.Request) {
		// Idle when set first asks; second has a task by the time set
		// would stop the node.
		second := agentActivity{Name: "second", State: activityIdle}
		if asked.Add(1) > 1 {
			second.State = activityBusy
		}
		_ = json.NewEncoder(w).Encode(localAgentsActivity{Agents: []agentActivity{{Name: "helper", State: activityIdle}, second}})
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(listener)
	t.Cleanup(func() { srv.Close() })
	before, _ := os.ReadFile(filepath.Join(def, settingsFile))
	err = RunAgent(context.Background(), []string{"set", "-data-dir", def, "helper", "-description", "Helps."}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "of second") {
		t.Fatalf("set while second began a task: %v", err)
	}
	if asked.Load() < 2 {
		t.Errorf("set asked the node %d times, want a last time before the stop", asked.Load())
	}
	if supervisor.stops != 0 {
		t.Errorf("the service was stopped %d times", supervisor.stops)
	}
	if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) {
		t.Errorf("settings changed:\n%s", after)
	}
}

// An add that another command overtakes before it takes the settings lock
// stops before it signs in or writes anything: it neither replaces the
// other agent's private sign-in, its definition nor its settings.
func TestAgentAddOvertakenBeforeItSignsIn(t *testing.T) {
	def, command := agentSetNode(t)
	project := t.TempDir()
	first := writeDefinition(t, project, ".claude/agents/first.md", strings.Replace(claudeAgentFile, "name: security-reviewer", "name: first", 1))
	second := writeDefinition(t, project, ".claude/agents/second.md", strings.Replace(claudeAgentFile, "name: security-reviewer", "name: second", 1))
	upWizardInput(t, "")
	old := runAttached
	signedIn := false
	runAttached = func(context.Context, *exec.Cmd) error {
		signedIn = true
		return nil
	}
	t.Cleanup(func() { runAttached = old })
	prev := settingsLockEvery
	settingsLockEvery = 5 * time.Millisecond
	t.Cleanup(func() { settingsLockEvery = prev })

	// Another command holds the lock while this add starts, and adds an
	// agent of the same name, with a sign-in and a definition of its own.
	unlock, err := lockSettings(context.Background(), def, io.Discard, false)
	if err != nil {
		t.Fatal(err)
	}
	var out syncBuffer
	done := make(chan error, 1)
	go func() {
		done <- RunAgent(context.Background(), []string{"add", "-data-dir", def, "codex", "-name", "writer", "-dir", t.TempDir(), "-command", command, "-definition", second, "-owner-config=false"}, &out)
	}()
	for !strings.Contains(out.String(), "Waiting for another agentiscaled command") {
		time.Sleep(5 * time.Millisecond)
	}
	copied, err := copyDefinition(def, "writer", first)
	if err != nil {
		t.Fatal(err)
	}
	auth := filepath.Join(agentProfileDir(def, "writer"), "auth.json")
	write(t, auth, `{"other":true}`)
	s, _ := loadSettings(def)
	s.Agents = []agentConfig{{Runtime: "codex", Name: "writer", ID: "writer", Dir: t.TempDir(), Command: command, Definition: copied, OwnConfig: true}}
	writeSettings(t, def, s)
	unlock()

	if err := <-done; err == nil || !strings.Contains(err.Error(), "changed while this command ran") {
		t.Fatalf("the overtaken add: %v\n%s", err, out.String())
	}
	if signedIn {
		t.Error("the overtaken add signed in")
	}
	if b, _ := os.ReadFile(auth); string(b) != `{"other":true}` {
		t.Errorf("the other agent's sign-in: %s", b)
	}
	if d, err := loadDefinition(copied); err != nil || d.Name != "first" {
		t.Errorf("the other agent's definition: %+v, %v", d, err)
	}
	if now, _ := loadSettings(def); !reflect.DeepEqual(now.Agents, s.Agents) {
		t.Errorf("agents after the overtaken add: %+v", now.Agents)
	}
}

// Each agent runs with its own CODEX_HOME: the one saved with it, else
// Codex's default, never another agent's or the node's (here a shell's);
// the node's environment keeps its own. agent.env pins it for every agent.
// The agent of a node run in the foreground with -agent has its shell's.
func TestAgentsRunWithTheirOwnCodexHome(t *testing.T) {
	_, command := agentSetNode(t)
	data := t.TempDir()
	prev := loginShellTimeout
	loginShellTimeout = time.Millisecond
	t.Cleanup(func() { loginShellTimeout = prev })
	nodeHome := os.Getenv("CODEX_HOME") // signed in by agentSetNode
	t.Setenv("HOME", t.TempDir())
	defaultHome := filepath.Join(os.Getenv("HOME"), ".codex")
	write(t, filepath.Join(defaultHome, "auth.json"), "{}")
	own := filepath.Join(t.TempDir(), "own-codex")
	write(t, filepath.Join(own, "auth.json"), "{}")
	c := &config{dataDir: data, agents: []agentConfig{
		{Runtime: "codex", Name: "plain", Dir: t.TempDir(), Command: command},
		{Runtime: "codex", Name: "own", Dir: t.TempDir(), Command: command, Env: []string{"CODEX_HOME=" + own}},
	}}
	agents, err := newAgents(t.Context(), c, testEgress(t))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{defaultHome, own} {
		r := agents[i].svc.rt.(*codexRuntime)
		if r.home != want {
			t.Errorf("agent %s: home %s, want %s", agents[i].Name, r.home, want)
		}
		if got, runWith := codexHomeOfRun(r), map[int]string{1: own}[i]; got != runWith {
			t.Errorf("agent %s runs with CODEX_HOME %q, want %q", agents[i].Name, got, runWith)
		}
	}
	if os.Getenv("CODEX_HOME") != nodeHome {
		t.Errorf("the node's CODEX_HOME became %q", os.Getenv("CODEX_HOME"))
	}
	write(t, filepath.Join(data, agentEnvFile), "CODEX_HOME="+own+"\n")
	if err := os.Chmod(filepath.Join(data, agentEnvFile), 0o600); err != nil {
		t.Fatal(err)
	}
	c.agents = []agentConfig{{Runtime: "codex", Name: "plain", Dir: t.TempDir(), Command: command, Env: []string{"CODEX_HOME=" + nodeHome}}}
	if agents, err = newAgents(t.Context(), c, testEgress(t)); err != nil {
		t.Fatal(err)
	}
	if r := agents[0].svc.rt.(*codexRuntime); r.home != own || codexHomeOfRun(r) != own {
		t.Errorf("with agent.env: home %s, runs with %s, want %s", r.home, codexHomeOfRun(r), own)
	}
	if err := os.Remove(filepath.Join(data, agentEnvFile)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", nodeHome) // the node put agent.env's in its own
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	agent := agentFlags(fs)
	if err := fs.Parse([]string{"-agent", "codex", "-agent-dir", t.TempDir(), "-agent-command", command}); err != nil {
		t.Fatal(err)
	}
	c.agents = []agentConfig{*parsedAgent(t, agent)}
	if agents, err = newAgents(t.Context(), c, testEgress(t)); err != nil {
		t.Fatal(err)
	}
	if r := agents[0].svc.rt.(*codexRuntime); r.home != nodeHome || codexHomeOfRun(r) != nodeHome {
		t.Errorf("run -agent: home %s, runs with %s, want the shell's %s", r.home, codexHomeOfRun(r), nodeHome)
	}
}

// codexHomeOfRun is the CODEX_HOME that a run of r has.
func codexHomeOfRun(r *codexRuntime) string {
	home := ""
	for _, kv := range r.env.environ(os.Environ()) {
		if v, ok := strings.CutPrefix(kv, "CODEX_HOME="); ok {
			home = v
		}
	}
	return home
}

// set checks the agent with the CODEX_HOME the node starts it with, which
// agent.env pins over the one saved with it: it accepts an agent whose
// saved one is not signed in, and refuses one whose pinned one is not.
func TestAgentSetChecksWhatAgentEnvPins(t *testing.T) {
	def, command := agentSetNode(t)
	signedIn := os.Getenv("CODEX_HOME")
	signedOut := filepath.Join(t.TempDir(), "signed-out")
	if err := os.MkdirAll(signedOut, 0o700); err != nil {
		t.Fatal(err)
	}
	pin := func(home string) {
		write(t, filepath.Join(def, agentEnvFile), "CODEX_HOME="+home+"\n")
		if err := os.Chmod(filepath.Join(def, agentEnvFile), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s, _ := loadSettings(def)
	s.Agents = []agentConfig{{Runtime: "codex", Name: "helper", ID: "helper", Dir: t.TempDir(), Command: command, Env: []string{"CODEX_HOME=" + signedOut}}}
	writeSettings(t, def, s)
	pin(signedIn)
	if err := RunAgent(context.Background(), []string{"set", "-data-dir", def, "helper", "-description", "Pinned."}, io.Discard); err != nil {
		t.Fatalf("set with agent.env pinning a signed-in CODEX_HOME: %v", err)
	}
	s, _ = loadSettings(def)
	s.Agents[0].Env = []string{"CODEX_HOME=" + signedIn}
	writeSettings(t, def, s)
	pin(signedOut)
	before, _ := os.ReadFile(filepath.Join(def, settingsFile))
	if err := RunAgent(context.Background(), []string{"set", "-data-dir", def, "helper", "-description", "Again."}, io.Discard); err == nil || !strings.Contains(err.Error(), "not signed in") {
		t.Fatalf("set with agent.env pinning a signed-out CODEX_HOME: %v", err)
	}
	if after, _ := os.ReadFile(filepath.Join(def, settingsFile)); !bytes.Equal(after, before) {
		t.Errorf("settings changed:\n%s", after)
	}
}

// Agents that share a CODEX_HOME move to another one at a time: each
// set -owner-config takes this shell's for that agent alone.
func TestAgentSetMovesOneAgentToAnotherCodexHome(t *testing.T) {
	def, command := agentSetNode(t)
	s, _ := loadSettings(def)
	env := []string{"CODEX_HOME=" + os.Getenv("CODEX_HOME")}
	s.Agents = []agentConfig{
		{Runtime: "codex", Name: "helper", ID: "helper", Dir: t.TempDir(), Command: command, Env: env},
		{Runtime: "codex", Name: "second", ID: "second", Dir: t.TempDir(), Command: command, Env: env},
	}
	writeSettings(t, def, s)
	other := filepath.Join(t.TempDir(), "other-codex")
	write(t, filepath.Join(other, "auth.json"), "{}")
	t.Setenv("CODEX_HOME", other)
	for _, name := range []string{"helper", "second"} {
		if err := RunAgent(context.Background(), []string{"set", "-data-dir", def, name, "-owner-config"}, io.Discard); err != nil {
			t.Fatalf("set %s from another CODEX_HOME: %v", name, err)
		}
		now, _ := loadSettings(def)
		for _, a := range now.Agents {
			want := env[0]
			if a.Name == name || a.Name == "helper" {
				want = "CODEX_HOME=" + other
			}
			if !slices.Equal(a.Env, []string{want}) {
				t.Errorf("after set %s, %s has %v, want %s", name, a.Name, a.Env, want)
			}
		}
	}
}

// The restore of a definition's copy acts once, so that a second call,
// after a restarted node may read it, neither removes nor rewrites it.
func TestDefinitionRestoreActsOnce(t *testing.T) {
	dir := t.TempDir()
	project := t.TempDir()
	md := writeDefinition(t, project, ".claude/agents/security-reviewer.md", claudeAgentFile)
	copied, err := copyDefinition(dir, "writer", md)
	if err != nil {
		t.Fatal(err)
	}
	restore := keepDefinitionCopies(dir, "writer")
	toml := writeDefinition(t, project, ".codex/agents/docs-writer.toml", codexAgentFile)
	if _, err := copyDefinition(dir, "writer", toml); err != nil {
		t.Fatal(err)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(copied); err != nil {
		t.Fatalf("after the restore: %v", err)
	}
	if _, err := os.Stat(definitionCopy(dir, "writer", toml)); !os.IsNotExist(err) {
		t.Errorf("the new format's copy stays: %v", err)
	}
	write(t, copied, "touched")
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(copied); string(b) != "touched" {
		t.Errorf("a second restore rewrote the copy: %q", b)
	}
}

// One command waits while another holds the node's settings lock, and
// gives up after settingsLockWait.
func TestSettingsLockWaitsForTheOtherCommand(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockSettings(context.Background(), dir, io.Discard, false)
	if err != nil {
		t.Fatal(err)
	}
	prev := settingsLockWait
	settingsLockWait = 50 * time.Millisecond
	t.Cleanup(func() { settingsLockWait = prev })
	var out bytes.Buffer
	if _, err := lockSettings(context.Background(), dir, &out, false); err == nil || !strings.Contains(err.Error(), "run this one again") || !strings.Contains(out.String(), "Waiting for another agentiscaled command") {
		t.Fatalf("a second lock: %v\n%s", err, &out)
	}
	settingsLockWait = 5 * time.Second
	got := make(chan error, 1)
	go func() {
		again, err := lockSettings(context.Background(), dir, io.Discard, false)
		if err == nil {
			again()
		}
		got <- err
	}()
	time.Sleep(50 * time.Millisecond)
	unlock()
	if err := <-got; err != nil {
		t.Fatalf("the lock once given back: %v", err)
	}
	if unlock, err := lockSettings(context.Background(), filepath.Join(dir, "missing"), io.Discard, false); err != nil {
		t.Fatal(err)
	} else {
		unlock()
	}
	if _, err := os.Stat(filepath.Join(dir, "missing")); !os.IsNotExist(err) {
		t.Errorf("the lock made the data directory: %v", err)
	}
	// The first up makes the data directory to lock it, so that another
	// command waits for it too.
	first, err := lockSettings(context.Background(), filepath.Join(dir, "new"), io.Discard, true)
	if err != nil {
		t.Fatal(err)
	}
	settingsLockWait = 50 * time.Millisecond
	if _, err := lockSettings(context.Background(), filepath.Join(dir, "new"), io.Discard, false); err == nil {
		t.Error("a second command took the lock of a first up")
	}
	first()
}

// When the changed node does not start and bringUp restarts the previous
// service, that service finds the definition its settings name: set puts
// the copy back before the restart, not after.
func TestAgentSetRestoresTheDefinitionBeforeTheRecoveryStart(t *testing.T) {
	def, command := agentSetNode(t)
	project := t.TempDir()
	md := writeDefinition(t, project, ".claude/agents/security-reviewer.md", claudeAgentFile)
	toml := writeDefinition(t, project, ".codex/agents/docs-writer.toml", codexAgentFile)
	copied, err := copyDefinition(def, "writer", md)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := loadSettings(def)
	s.Foreground = false
	s.Agents = []agentConfig{{Runtime: "codex", Name: "writer", ID: "writer", Dir: t.TempDir(), Command: command, Definition: copied, Env: []string{"CODEX_HOME=" + os.Getenv("CODEX_HOME")}}}
	writeSettings(t, def, s)
	supervisor := installTestSupervisor(t, def, true)
	supervisor.failStarts = 1
	var starts []bool // whether the saved definition's copy was there at each start
	supervised := commandRunner
	commandRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if slices.Contains(args, "restart") || slices.Contains(args, "bootstrap") {
			_, err := os.Stat(copied)
			starts = append(starts, err == nil)
		}
		return supervised(ctx, name, args...)
	}
	err = RunAgent(context.Background(), []string{"set", "-data-dir", def, "writer", "-definition", toml, "-force"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "settings are as they were") {
		t.Fatalf("set with a failing start: %v", err)
	}
	if len(starts) != 2 || !starts[1] {
		t.Fatalf("starts (the saved copy there at each): %v; want the recovery start to find it", starts)
	}
	if !supervisor.running {
		t.Error("the previous service is not running again")
	}
	if d, err := loadDefinition(copied); err != nil || d.Name != "security-reviewer" {
		t.Errorf("the saved definition's copy: %+v, %v", d, err)
	}
}

// A definition that cannot be put back is an error, and the previous
// service is not restarted to look for it: neither recovery nor set says
// that all is as it was.
func TestAgentSetReportsADefinitionItCouldNotPutBack(t *testing.T) {
	def, command := agentSetNode(t)
	project := t.TempDir()
	md := writeDefinition(t, project, ".claude/agents/security-reviewer.md", claudeAgentFile)
	toml := writeDefinition(t, project, ".codex/agents/docs-writer.toml", codexAgentFile)
	copied, err := copyDefinition(def, "writer", md)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := loadSettings(def)
	s.Foreground = false
	s.Agents = []agentConfig{{Runtime: "codex", Name: "writer", ID: "writer", Dir: t.TempDir(), Command: command, Definition: copied, Env: []string{"CODEX_HOME=" + os.Getenv("CODEX_HOME")}}}
	writeSettings(t, def, s)
	supervisor := installTestSupervisor(t, def, true)
	supervisor.failStarts = 1
	starts := 0
	supervised := commandRunner
	commandRunner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if slices.Contains(args, "restart") || slices.Contains(args, "bootstrap") {
			starts++
			// The restore's write of the old copy fails from here on.
			failRenamesTo(t, copied)
			_ = os.Remove(copied)
		}
		return supervised(ctx, name, args...)
	}
	err = RunAgent(context.Background(), []string{"set", "-data-dir", def, "writer", "-definition", toml, "-force"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "put back the agent's previous definition") || strings.Contains(err.Error(), "as they were") {
		t.Fatalf("set whose restore fails: %v", err)
	}
	if strings.Count(err.Error(), "put back the agent's previous definition") != 1 {
		t.Errorf("the restore's error more than once: %v", err)
	}
	if starts != 1 || supervisor.running {
		t.Errorf("starts %d, running %v: want no recovery start without the definition", starts, supervisor.running)
	}
}

// -network=false keeps an agent from calling other agents: add saves it,
// set changes it only when given, and an agent given on the node's command
// line (-agent) takes -agent-network.
func TestAgentNetworkSetting(t *testing.T) {
	def, command := agentSetNode(t)
	ctx := context.Background()
	if err := RunAgent(ctx, []string{"add", "-data-dir", def, "codex", "-y", "-name", "helper", "-dir", t.TempDir(), "-command", command, "-network=false"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ := loadSettings(def); !s.Agents[0].NoNetwork {
		t.Fatalf("after add -network=false: %+v", s.Agents[0])
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper", "-dir-skills=false"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ := loadSettings(def); !s.Agents[0].NoNetwork {
		t.Fatalf("set without -network changed it: %+v", s.Agents[0])
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper", "-network"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ := loadSettings(def); s.Agents[0].NoNetwork {
		t.Fatalf("after set -network: %+v", s.Agents[0])
	}
	if err := RunAgent(ctx, []string{"add", "-data-dir", def, "codex", "-y", "-name", "other", "-dir", t.TempDir(), "-command", command}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ := loadSettings(def); s.Agents[1].NoNetwork {
		t.Fatalf("an agent added without -network has none: %+v", s.Agents[1])
	}

	for _, tc := range []struct {
		args []string
		want bool
	}{
		{nil, false},
		{[]string{"-agent-network=false"}, true},
	} {
		fs := flag.NewFlagSet("run", flag.ContinueOnError)
		agent := agentFlags(fs)
		if err := fs.Parse(append([]string{"-agent", "codex", "-agent-dir", t.TempDir(), "-agent-command", command}, tc.args...)); err != nil {
			t.Fatal(err)
		}
		if a := parsedAgent(t, agent); a.NoNetwork != tc.want {
			t.Errorf("run %v: NoNetwork %v, want %v", tc.args, a.NoNetwork, tc.want)
		}
	}
}

// A change that stops an agent taking channel events says so, since the
// console's rules for it then send it nothing; one that keeps it says nothing.
func TestAgentSetSaysWhenTheAgentStopsTakingEvents(t *testing.T) {
	acceptAnyIsolation(t)
	def, command := agentSetNode(t)
	ctx := context.Background()
	// The isolated agent's own Codex sign-in.
	write(t, filepath.Join(agentStateDir(def, "helper"), "profile", "auth.json"), "{}")
	if err := RunAgent(ctx, []string{"add", "-data-dir", def, "codex", "-y", "-name", "helper", "-dir", t.TempDir(), "-command", command, "-owner-config=false", "-network=false"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ := loadSettings(def); !takesTriggers(s.Agents[0]) {
		t.Fatalf("an isolated codex agent without the network takes no events: %+v", s.Agents[0])
	}
	var out bytes.Buffer
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper", "-dir-skills=false"}, &out); err != nil {
		t.Fatalf("set: %v\n%s", err, &out)
	}
	if strings.Contains(out.String(), "no longer") {
		t.Errorf("a change that keeps events:\n%s", &out)
	}
	out.Reset()
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper", "-network"}, &out); err != nil {
		t.Fatalf("set: %v\n%s", err, &out)
	}
	// The node runs in the foreground and is not running, so the change
	// applies when it next starts.
	if !strings.Contains(out.String(), `Agent "helper" will no longer take GitHub or Slack events when the node next starts`) {
		t.Errorf("a change that stops events when the node next starts:\n%s", &out)
	}
}

// The note names only the channels an agent lost, and none when it lost
// none; until the node serves the change, it says the agent stops then.
func TestLostTriggersNote(t *testing.T) {
	both := []string{triggerGitHub, triggerSlack}
	for _, tc := range []struct {
		before, after []string
		want, not     string
	}{
		{both, both, "", ""},
		{nil, both, "", ""},
		{both, nil, "no longer takes GitHub or Slack events", ""},
		{both, []string{triggerSlack}, "no longer takes GitHub events", "Slack"},
		{both, []string{triggerGitHub}, "Its Slack rules", "GitHub"},
	} {
		got := lostTriggersNote("helper", tc.before, tc.after, true)
		if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) || tc.not != "" && strings.Contains(got, tc.not) {
			t.Errorf("%v -> %v: %q, want %q without %q", tc.before, tc.after, got, tc.want, tc.not)
		}
	}
	later := lostTriggersNote("helper", both, []string{triggerSlack}, false)
	if !strings.Contains(later, `Agent "helper" will no longer take GitHub events when the node next starts`) || strings.Contains(later, "no longer takes") || strings.Contains(later, "Slack") {
		t.Errorf("before the node serves the change: %q", later)
	}
}

// -model is saved with the agent, which agent list shows, and agent set
// changes or clears it; a runtime that cannot take one refuses it
// (RT-CFG-4).
func TestAgentModelSetting(t *testing.T) {
	def, command := agentSetNode(t)
	ctx := context.Background()
	if err := RunAgent(ctx, []string{"add", "-data-dir", def, "codex", "-y", "-name", "helper", "-dir", t.TempDir(), "-command", command, "-model", "gpt-5-codex"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ := loadSettings(def); s.Agents[0].Model != "gpt-5-codex" {
		t.Fatalf("saved: %+v", s.Agents[0])
	}
	if out, err := runAgentOut(def, "list"); err != nil || !strings.Contains(out, "gpt-5-codex") {
		t.Fatalf("list: %v\n%s", err, out)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"add", "-data-dir", def, "agy", "-y", "-name", "other", "-dir", t.TempDir(), "-model", "x"}, "cannot take a model"},
		{[]string{"add", "-data-dir", def, "codex", "-y", "-name", "other", "-dir", t.TempDir(), "-command", command, "-model", "son net"}, "-model"},
		{[]string{"set", "-data-dir", def, "helper", "-runtime", "agy"}, "-model="},
		{[]string{"set", "-data-dir", def, "helper", "-model", "a b"}, "-model"},
	} {
		if err := RunAgent(ctx, tc.args, io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: %v, want %q", tc.args, err, tc.want)
		}
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper", "-model", "gpt-5"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ := loadSettings(def); s.Agents[0].Model != "gpt-5" {
		t.Fatalf("after set -model: %+v", s.Agents[0])
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper", "-model="}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ := loadSettings(def); s.Agents[0].Model != "" {
		t.Fatalf("after set -model=: %+v", s.Agents[0])
	}
}

// parsedAgent is the agent of agentFlags once its flags are parsed.
func parsedAgent(t *testing.T, agent func() (*agentConfig, error)) *agentConfig {
	t.Helper()
	a, err := agent()
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// A node run in the foreground reports an ACP command line it can't split,
// rather than looking for a program named by the whole line.
func TestRunAgentReportsAMalformedACPCommand(t *testing.T) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	agent := agentFlags(fs)
	if err := fs.Parse([]string{"-agent", "acp", "-agent-dir", t.TempDir(), "-agent-command", "'my-agent acp"}); err != nil {
		t.Fatal(err)
	}
	if a, err := agent(); err == nil || !strings.Contains(err.Error(), "-agent-command") || !strings.Contains(err.Error(), "never closed") {
		t.Fatalf("agent %+v, %v; want the unclosed quote reported", a, err)
	}
}

// agent add grok -acp runs Grok Build's own ACP agent, "grok agent stdio",
// on the acp runtime, as a grok agent that can take a model; agent set -acp
// switches an agent between that and headless runs, and other runtimes
// refuse -acp.
func TestGrokACP(t *testing.T) {
	def, command := agentSetNode(t)
	ctx := context.Background()
	bin := t.TempDir()
	program, _, _ := splitACPCommand(fakeACPCommand(t, "-status"))
	// The fake answers --version as a headless grok would check it, and
	// speaks ACP otherwise.
	write(t, filepath.Join(bin, "grok"), "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'grok 1.0.104 (test) [stable]'; exit 0; fi\nexec '"+program+"' \"$@\"\n")
	if err := os.Chmod(filepath.Join(bin, "grok"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := RunAgent(ctx, []string{"add", "-data-dir", def, "grok", "-acp", "-y", "-dir", t.TempDir(), "-model", "grok code fast"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	s, _ := loadSettings(def)
	if a := s.Agents[0]; a.Runtime != "grok" || !a.ACP || a.Name != "grok" || filepath.Base(a.Command) != "grok" || !slices.Equal(a.Args, []string{"agent", "stdio"}) || a.Model != "grok code fast" {
		t.Fatalf("grok agent: %+v", a)
	}
	// agent list shows the model, and the node starts the agent with it,
	// on acp's rules, as add took it.
	if out, err := runAgentOut(def, "list"); err != nil || !strings.Contains(out, "grok (acp)") || !strings.Contains(out, "grok code fast") {
		t.Fatalf("list: %v\n%s", err, out)
	}
	saved := s.Agents[0]
	if _, err := newAgent(ctx, &saved, def, nil, testEgress(t)); err != nil {
		t.Fatalf("start the saved agent: %v", err)
	}
	// -command replaces Grok Build's line.
	if err := RunAgent(ctx, []string{"add", "-data-dir", def, "grok", "-acp", "-y", "-name", "brave", "-dir", t.TempDir(), "-command", "grok agent --always-approve stdio"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ = loadSettings(def); !s.Agents[1].ACP || !slices.Equal(s.Agents[1].Args, []string{"agent", "--always-approve", "stdio"}) {
		t.Fatalf("grok agent with -command: %+v", s.Agents[1])
	}
	// -acp, given again, takes Grok Build's line back.
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "brave", "-acp"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ = loadSettings(def); !s.Agents[1].ACP || !slices.Equal(s.Agents[1].Args, []string{"agent", "stdio"}) {
		t.Fatalf("after -acp again: %+v", s.Agents[1])
	}
	// Headless runs take no model, and say how to choose one.
	err := RunAgent(ctx, []string{"set", "-data-dir", def, "grok", "-acp=false"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "-acp") || !strings.Contains(err.Error(), "-model=") {
		t.Fatalf("headless grok with a model: %v", err)
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "grok", "-acp=false", "-model="}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ = loadSettings(def); s.Agents[0].ACP || len(s.Agents[0].Args) > 0 || filepath.Base(s.Agents[0].Command) != "grok" {
		t.Fatalf("after -acp=false: %+v", s.Agents[0])
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "grok", "-acp"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ = loadSettings(def); !s.Agents[0].ACP || !slices.Equal(s.Agents[0].Args, []string{"agent", "stdio"}) {
		t.Fatalf("after -acp: %+v", s.Agents[0])
	}
	// Another runtime runs headless, and has no ACP agent of its own.
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "brave", "-runtime", "codex", "-command", command}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, _ = loadSettings(def); s.Agents[1].ACP || len(s.Agents[1].Args) > 0 {
		t.Fatalf("after -runtime codex: %+v", s.Agents[1])
	}
	// brave is a codex agent with a command of its own, which -acp=false
	// must not reset.
	for _, args := range [][]string{
		{"set", "-data-dir", def, "brave", "-acp"},
		{"set", "-data-dir", def, "brave", "-acp=false"},
		{"add", "-data-dir", def, "codex", "-acp", "-y", "-name", "helper", "-dir", t.TempDir(), "-command", command},
		{"add", "-data-dir", def, "acp", "-acp", "-y", "-name", "helper", "-dir", t.TempDir(), "-command", "grok agent stdio"},
	} {
		if err := RunAgent(ctx, args, io.Discard); err == nil || !strings.Contains(err.Error(), "-acp:") {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if s, _ = loadSettings(def); s.Agents[1].Command != command {
		t.Fatalf("codex agent after the refused -acp: %+v", s.Agents[1])
	}
}

// An agent's ID in the network is its own: `agent set` and a rename keep
// it, while -replace and an agent added again after a removal get a new
// one, though they take the same state key back.
func TestAgentUIDIsNeverReused(t *testing.T) {
	def, command := agentSetNode(t)
	ctx := context.Background()
	work := t.TempDir()
	add := func(extra ...string) agentConfig {
		t.Helper()
		args := append([]string{"add", "-data-dir", def, "codex", "-y", "-name", "helper", "-dir", work, "-command", command}, extra...)
		if err := RunAgent(ctx, args, io.Discard); err != nil {
			t.Fatal(err)
		}
		return savedAgent(t, def)
	}
	seen := map[string]bool{}
	fresh := func(a agentConfig, what string) {
		t.Helper()
		if !caller.ValidAgentID(a.UID) || len(a.UID) != 32 || seen[a.UID] {
			t.Fatalf("%s: uid %q, seen %v", what, a.UID, seen)
		}
		if a.ID != "helper" {
			t.Fatalf("%s: state key %q", what, a.ID)
		}
		seen[a.UID] = true
	}
	first := add()
	fresh(first, "add")
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper", "-description", "Helps."}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if a := savedAgent(t, def); a.UID != first.UID {
		t.Fatalf("set changed the uid: %q, was %q", a.UID, first.UID)
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper", "-name", "renamed"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if a := savedAgent(t, def); a.UID != first.UID || a.Name != "renamed" {
		t.Fatalf("rename: %+v, uid was %q", a, first.UID)
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "renamed", "-name", "helper"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	fresh(add("-replace"), "add -replace")
	if err := RunAgent(ctx, []string{"remove", "-data-dir", def, "helper"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	fresh(add(), "add after remove")

	// An agent saved before UIDs gets one with its next change.
	s, _ := loadSettings(def)
	s.Agents[0].UID = ""
	if err := saveSettings(def, s); err != nil {
		t.Fatal(err)
	}
	if err := RunAgent(ctx, []string{"set", "-data-dir", def, "helper", "-description", "Helps more."}, io.Discard); err != nil {
		t.Fatal(err)
	}
	fresh(savedAgent(t, def), "set of an agent without a uid")
}

func savedAgent(t *testing.T, def string) agentConfig {
	t.Helper()
	s, err := loadSettings(def)
	if err != nil || len(s.Agents) != 1 {
		t.Fatalf("saved agents: %+v, %v", s.Agents, err)
	}
	return s.Agents[0]
}

// A node updated past agent IDs gives each saved agent without one a new
// one when it starts, and saves it, so the IDs stay the same from then on;
// an agent that has one keeps it. While a command holds the settings lock,
// it changes nothing.
func TestSaveAgentUIDsAtStart(t *testing.T) {
	dir := t.TempDir()
	writeSettings(t, dir, settings{Agents: []agentConfig{{Name: "old", Runtime: "codex", Dir: dir}, {Name: "new", Runtime: "codex", Dir: dir, UID: "kept"}}})
	s, err := loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := lockSettings(context.Background(), dir, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := saveAgentUIDs(dir, s); err != nil || got.Agents[0].UID != "" {
		t.Fatalf("locked: %v %+v", err, got.Agents)
	}
	unlock()
	got, err := saveAgentUIDs(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !caller.ValidAgentID(got.Agents[0].UID) || got.Agents[1].UID != "kept" || !reflect.DeepEqual(saved.Agents, got.Agents) {
		t.Fatalf("served %+v, saved %+v", got.Agents, saved.Agents)
	}
	again, err := saveAgentUIDs(dir, saved)
	if err != nil || !reflect.DeepEqual(again.Agents, got.Agents) {
		t.Fatalf("second start: %v %+v", err, again.Agents)
	}
}

// A change the command applies by saving the settings and restarting the
// node, as against a node from before reloads, gives every agent saved
// before IDs one: the restarted node starts while the command holds the
// settings lock, so it gives none itself.
func TestSaveAndRestartGivesAgentUIDs(t *testing.T) {
	dir := t.TempDir()
	s := settings{Foreground: true, Agents: []agentConfig{{Name: "edited", Runtime: "codex", Dir: dir}, {Name: "other", Runtime: "codex", Dir: dir}}}
	writeSettings(t, dir, s)
	s, err := loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	agents := slices.Clone(s.Agents)
	agents[0].Description = "changed"
	agents[0].UID = newAgentUID()
	if _, err := saveAndRestart(context.Background(), agentEdit{dataDir: dir, saved: s, agents: agents}, io.Discard); err != nil {
		t.Fatal(err)
	}
	saved, err := loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Agents[0].UID != agents[0].UID || !caller.ValidAgentID(saved.Agents[1].UID) || saved.Agents[0].Description != "changed" {
		t.Fatalf("saved %+v", saved.Agents)
	}
}
