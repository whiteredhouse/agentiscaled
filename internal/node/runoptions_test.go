package node

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

// An idle node stops after its idle time with no task, counted from its
// last busy look; a busy one doesn't.
func TestWatchIdle(t *testing.T) {
	t.Parallel()
	var busy atomic.Bool
	busy.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idle := watchIdle(ctx, 50*time.Millisecond, 5*time.Millisecond, busy.Load, func() time.Time { return time.Time{} })
	select {
	case <-idle:
		t.Fatal("stopped while busy")
	case <-time.After(150 * time.Millisecond):
	}
	busy.Store(false)
	start := time.Now()
	select {
	case <-idle:
		if waited := time.Since(start); waited < 40*time.Millisecond {
			t.Fatalf("stopped %s after the last task", waited)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an idle node did not stop")
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	never := watchIdle(ctx2, time.Hour, time.Millisecond, func() bool { return false }, func() time.Time { return time.Time{} })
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
	var ended atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idle := watchIdle(ctx, 300*time.Millisecond, 100*time.Millisecond, func() bool { return false }, func() time.Time {
		if n := ended.Load(); n != 0 {
			return time.Unix(0, n)
		}
		return time.Time{}
	})
	time.Sleep(250 * time.Millisecond)
	end := time.Now()
	ended.Store(end.UnixNano())
	select {
	case <-idle:
		if waited := time.Since(end); waited < 300*time.Millisecond {
			t.Fatalf("stopped %s after work ended", waited)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an idle node did not stop")
	}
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
