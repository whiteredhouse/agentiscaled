package runproc

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"testing"
	"time"
)

// needCgroup skips a test of what only a run's cgroup can do, where runs
// get none (see TestMain).
func needCgroup(t *testing.T) {
	t.Helper()
	if CgroupDir() == "" {
		t.Skip("runs get no cgroup here; set AGENTISCALE_TEST_CGROUP in a delegated cgroup")
	}
}

// expectCgroupRemoved checks that the run's cgroup is gone once it ended.
func (h *helperRun) expectCgroupRemoved() {
	h.t.Helper()
	h.run.mu.Lock()
	cg := h.run.cg
	h.run.mu.Unlock()
	if cg == nil {
		h.t.Fatal("the run had no cgroup")
	}
	if _, err := os.Stat(cg.dir); !errors.Is(err, fs.ErrNotExist) {
		h.t.Errorf("the run's cgroup %s is still there (%v)", cg.dir, err)
	}
}

// A stop reaches a tool that started a session of its own and lost its
// parent while the agent ran, which no look at sessions or descendants
// finds, and asks it before it kills it.
func TestCgroupStopReachesAnOrphan(t *testing.T) {
	needCgroup(t)
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	h := startHelper(t, ctx, "note-term,orphan,tool:,note-term")
	cancel()
	h.wait(testGrace + 5*time.Second)
	tool := h.noted("tool")[0]
	if !slices.Contains(h.noted("term"), tool) {
		t.Errorf("the orphaned tool was not asked to stop: %q", h.read())
	}
	h.expectToolsGone()
	h.expectCgroupRemoved()
}

// What an exited agent left in a session of its own, without a parent, ends
// with its run, also when it does not stop when asked.
func TestCgroupLeftoverOrphanEndsWithTheRun(t *testing.T) {
	needCgroup(t)
	t.Parallel()
	h := startHelper(t, t.Context(), "orphan,exit,tool:,ignore-term")
	h.wait(testGrace + 5*time.Second)
	h.expectToolsGone()
	h.expectCgroupRemoved()
}

// Each run has a cgroup of its own, and the agent starts in it.
func TestCgroupHoldsTheAgent(t *testing.T) {
	needCgroup(t)
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	h := startHelper(t, ctx, "note-term")
	h.run.mu.Lock()
	cg := h.run.cg
	h.run.mu.Unlock()
	if cg == nil {
		t.Fatal("the run has no cgroup")
	}
	if !inCgroup(h.cmd.Process.Pid, cg.dir) {
		t.Errorf("the agent is not in the run's cgroup %s", cg.dir)
	}
	cancel()
	h.wait(testGrace + 5*time.Second)
	h.expectCgroupRemoved()
}
