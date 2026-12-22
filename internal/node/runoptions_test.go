package node

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/agentmesh/export/standalone"
)

// writeFiles writes each file of files, by path under dir, with its text.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// An idle node stops after its idle time with no work, counted from when
// its work last ended; a busy one doesn't.
func TestWatchIdle(t *testing.T) {
	t.Parallel()
	gate := newWorkGate(time.Now())
	gate.begin()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idle := watchIdle(ctx, gate, 50*time.Millisecond, 5*time.Millisecond)
	select {
	case <-idle:
		t.Fatal("stopped while busy")
	case <-time.After(150 * time.Millisecond):
	}
	gate.end()
	start := time.Now()
	select {
	case <-idle:
		if waited := time.Since(start); waited < 40*time.Millisecond {
			t.Fatalf("stopped %s after the last task", waited)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an idle node did not stop")
	}
	if gate.begin() {
		t.Fatal("a stopping node took new work")
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	never := watchIdle(ctx2, newWorkGate(time.Now()), time.Hour, time.Millisecond)
	cancel2()
	select {
	case <-never:
		t.Fatal("stopped before its idle time")
	case <-time.After(20 * time.Millisecond):
	}
}

// Work that starts and ends between two looks still counts: the idle time
// is counted from when it ended.
func TestWatchIdleCountsWorkBetweenLooks(t *testing.T) {
	t.Parallel()
	gate := newWorkGate(time.Now())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idle := watchIdle(ctx, gate, 300*time.Millisecond, 100*time.Millisecond)
	time.Sleep(250 * time.Millisecond)
	gate.begin()
	gate.end()
	end := time.Now()
	select {
	case <-idle:
		if waited := time.Since(end); waited < 300*time.Millisecond {
			t.Fatalf("stopped %s after work ended", waited)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an idle node did not stop")
	}
}

// The idle decision and new work exclude each other: work begun before the
// decision keeps the node running, and none begins after it.
func TestWorkGateDecidesUnderOneLock(t *testing.T) {
	t.Parallel()
	start := time.Now()
	gate := newWorkGate(start)
	if !gate.begin() {
		t.Fatal("refused work before the decision")
	}
	if gate.stopIfIdle(time.Millisecond, start.Add(time.Hour)) {
		t.Fatal("stopped with work running")
	}
	gate.end()
	if gate.stopIfIdle(time.Hour, time.Now()) {
		t.Fatal("stopped right after work ended")
	}
	if !gate.stopIfIdle(time.Millisecond, time.Now().Add(time.Second)) || gate.begin() {
		t.Fatal("an idle node did not stop, or took work after deciding to")
	}
	var none *workGate
	if !none.begin() {
		t.Fatal("a node without an idle stop refused work")
	}
	none.end()
}

// A node run with -exit-on-halt that finds a halt it saved before exits
// with it, instead of waiting halted.
func TestHaltExitsOnASavedHalt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := saveHalt(dir, newHalt(haltRemoved, "n1", dir)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := run(ctx, config{dataDir: dir, haltExits: true, agentsFromSettings: true})
	if err == nil || ctx.Err() != nil || !strings.Contains(err.Error(), "removed") {
		t.Fatalf("run = %v (context %v)", err, ctx.Err())
	}
}

// A node run with -exit-on-halt that its network halts ends, saying why,
// instead of waiting halted.
func TestHaltExits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := config{dataDir: dir, haltExits: true}
	err := c.halt(context.Background(), newHalt(haltRemoved, "n1", dir))
	if err == nil || !strings.Contains(err.Error(), "removed") {
		t.Fatalf("halt = %v", err)
	}
	if h, _ := loadHalt(dir); h == nil {
		t.Fatal("the halt is not recorded")
	}
}

// A node that takes GitHub events only through the control service drops
// one the control service does not read and post for, asking for no token;
// one it does is reviewed as before.
func TestRelayOnlyDropsEventsWithAToken(t *testing.T) {
	h := newTriggerHarness(t)
	h.t.relayOnly = true
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if h.inbox.tokens != 0 || len(h.runner.tasks) != 0 || len(h.inbox.ackedLeases()) != 1 || !slices.Equal(h.inbox.endedRuns(), []string{"failed:relay_required"}) {
		t.Fatalf("tokens %d tasks %d acked %v ended %v", h.inbox.tokens, len(h.runner.tasks), h.inbox.ackedLeases(), h.inbox.endedRuns())
	}

	r := newRelayHarness(t, giveReview(t))
	r.t.relayOnly = true
	r.t.handleAll(context.Background(), []inboxEvent{readingEvent(1)})
	if r.inbox.tokens != 0 || len(r.inbox.githubPosts) != 1 || len(r.inbox.ackedLeases()) != 1 {
		t.Fatalf("tokens %d posts %d acked %v", r.inbox.tokens, len(r.inbox.githubPosts), r.inbox.ackedLeases())
	}
}

// run refuses a negative idle time before it reads anything.
func TestRunRefusesANegativeIdleExit(t *testing.T) {
	t.Parallel()
	err := RunSaved(context.Background(), []string{"-data-dir", t.TempDir(), "-idle-exit", "-1m"})
	if err == nil || !strings.Contains(err.Error(), "-idle-exit") {
		t.Fatalf("run -idle-exit -1m = %v", err)
	}
}

// A halt ready together with the idle stop wins, so that the node records
// it and, with -exit-on-halt, exits with its error.
func TestWaitForStopPrefersAHalt(t *testing.T) {
	idle := make(chan struct{})
	close(idle)
	for range 200 {
		halts := make(chan nodeHalt, 1)
		halts <- nodeHalt{Message: "removed"}
		halted, idled := waitForStop(context.Background(), halts, idle)
		if halted == nil || halted.Message != "removed" || idled {
			t.Fatalf("waitForStop = %v, %v", halted, idled)
		}
	}
	if halted, idled := waitForStop(context.Background(), make(chan nodeHalt), idle); halted != nil || !idled {
		t.Fatalf("idle alone: %v, %v", halted, idled)
	}
}

// A node stopping for being idle waits for its inbox to end its last pull,
// and takes a halt that comes meanwhile; when the control service refused
// that pull as from a node no longer admitted, its answer decides before
// the node stops.
func TestAwaitInboxEnd(t *testing.T) {
	no := func() bool { return false }
	checked := 0
	check := func(context.Context) *nodeHalt { checked++; return &nodeHalt{Message: "removed"} }
	done := make(chan struct{})
	time.AfterFunc(50*time.Millisecond, func() { close(done) })
	start := time.Now()
	if h := awaitInboxEnd(context.Background(), done, nil, time.Minute, no, check); h != nil || time.Since(start) < 50*time.Millisecond || checked != 0 {
		t.Fatalf("awaitInboxEnd = %v after %s, %d checks", h, time.Since(start), checked)
	}
	halts := make(chan nodeHalt, 1)
	halts <- nodeHalt{Message: "credential refused"}
	if h := awaitInboxEnd(context.Background(), make(chan struct{}), halts, time.Minute, no, check); h == nil || h.Message != "credential refused" {
		t.Fatalf("awaitInboxEnd with a halt = %v", h)
	}
	if h := awaitInboxEnd(context.Background(), make(chan struct{}), nil, 10*time.Millisecond, no, check); h != nil {
		t.Fatalf("awaitInboxEnd past its limit = %v", h)
	}
	// The inbox ended for a refused pull, before the watch has decided.
	ended := make(chan struct{})
	close(ended)
	if h := awaitInboxEnd(context.Background(), ended, make(chan nodeHalt), time.Minute, func() bool { return true }, check); h == nil || h.Message != "removed" || checked != 1 {
		t.Fatalf("awaitInboxEnd after a refused pull = %v, %d checks", h, checked)
	}
	// The watch finds the halt while the check, which finds none, runs.
	watched := make(chan nodeHalt, 1)
	none := func(context.Context) *nodeHalt { watched <- nodeHalt{Message: "removed"}; return nil }
	if h := awaitInboxEnd(context.Background(), ended, watched, time.Minute, func() bool { return true }, none); h == nil || h.Message != "removed" {
		t.Fatalf("awaitInboxEnd with a halt found during the check = %v", h)
	}
}

// A node run with -idle-exit stops by itself once it has had no work for
// that long, and exits cleanly: the whole stop, as `agentiscaled run`
// makes it.
func TestIdleExitStopsTheNode(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a mesh and a node")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	mesh, err := standalone.New(standalone.Options{BindAddress: "127.0.0.1:0", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	startMesh(t, ctx, mesh)
	defer mesh.Close()
	joinToken := filepath.Join(t.TempDir(), "join-token")
	if err := os.WriteFile(joinToken, []byte(mesh.JoinToken()), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := shortTempDir(t)
	c := config{dataDir: dir, controlPlane: mesh.PublicURL(), bootstrapTokenPath: joinToken, listen: "/ip4/127.0.0.1/tcp/0", logLevel: "info", machineName: "idle"}
	if _, err := enrollOnly(ctx, c); err != nil {
		t.Fatal(err)
	}
	writeSettings(t, dir, settings{Listen: c.listen, LogLevel: "info", Clients: "none", Foreground: true, MeshURL: mesh.PublicURL()})
	// The idle time runs from some point after the process starts, so
	// the stop can come no sooner than that after started.
	started := time.Now()
	p := startNodeCommand(t, dir, os.Args[0], []string{"AGENTISCALED_TEST_MAIN=1"}, []string{"-idle-exit", "2s", "-exit-on-halt"})
	p.waitLog(t, "agentiscaled running", 30*time.Second)
	exited := make(chan error, 1)
	go func() { exited <- p.cmd.Wait() }()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("the node exited with %v:\n%s", err, p.output())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the node did not stop when idle:\n%s", p.output())
	}
	if took := time.Since(started); took < 2*time.Second {
		t.Fatalf("the node stopped after %s, before its idle time", took)
	}
	p.waitLog(t, "no task for 2s; stopping the node", time.Second)
}
