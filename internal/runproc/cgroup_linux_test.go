package runproc

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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

// moveIntoSubcgroup moves this process into a cgroup it makes below its
// own, as a tool that manages cgroups of its own may.
func moveIntoSubcgroup() error {
	own, err := ownCgroup()
	if err != nil {
		return err
	}
	sub := filepath.Join(cgroupFS, own, "sub-"+strconv.Itoa(os.Getpid()))
	if err := os.Mkdir(sub, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(sub, "cgroup.procs"), []byte(strconv.Itoa(os.Getpid())), 0)
}

// A process in a cgroup below the run's, which a tool made, is asked to
// stop too, before it is killed, and the run's cgroups are removed with
// those below them.
func TestCgroupStopReachesASubcgroup(t *testing.T) {
	needCgroup(t)
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	h := startHelper(t, ctx, "note-term,group,tool:,note-term,subtree")
	tool := h.noted("tool")[0]
	h.run.mu.Lock()
	cg := h.run.cg
	h.run.mu.Unlock()
	if own := ownCgroupOf(tool); !strings.HasPrefix(own, strings.TrimPrefix(cg.dir, cgroupFS)+"/sub-") {
		t.Fatalf("the tool is in cgroup %q, not one below the run's", own)
	}
	cancel()
	h.wait(testGrace + 5*time.Second)
	if !slices.Contains(h.noted("term"), tool) {
		t.Errorf("the tool in a cgroup below the run's was not asked to stop: %q", h.read())
	}
	h.expectToolsGone()
	h.expectCgroupRemoved()
}

// ownCgroupOf is process pid's cgroup.
func ownCgroupOf(pid int) string {
	b, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cgroup")
	for _, line := range strings.Split(string(b), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return path
		}
	}
	return ""
}

// Once runs get cgroups, a run whose cgroup cannot be made does not start.
func TestCgroupRunWithoutOneDoesNotStart(t *testing.T) {
	needCgroup(t)
	tr := contained.Load()
	// Not parallel: other runs are not started while the tree is swapped.
	contained.Store(&tree{base: tr.base, self: tr.self, runs: filepath.Join(tr.self, "no-such-cgroup")})
	t.Cleanup(func() { contained.Store(tr) })
	r := New(exec.Command("sleep", "60"), testGrace)
	if err := r.Start(); err == nil {
		r.Kill()
		_ = r.Wait()
		t.Fatal("the run started without a cgroup of its own")
	}
}

// A stop goes on, and kills at the end of its grace period, while the
// kernel counts a process in the run's cgroup that no scan of it lists,
// such as one that moved into a cgroup below the run's as the scan read
// them.
func TestCgroupStopWaitsForWhatTheScanMissed(t *testing.T) {
	needCgroup(t)
	h := startHelper(t, t.Context(), "ignore-term")
	// Not parallel: with no process table to read, every scan lists no
	// process, while the agent, ignoring SIGTERM, stays in the cgroup.
	saved := procDir
	procDir = t.TempDir()
	t.Cleanup(func() { procDir = saved })
	started := time.Now()
	// Stopped directly, not by a cancel, which os/exec backs up with a
	// kill of its own.
	h.run.Stop()
	h.wait(testGrace + 5*time.Second)
	if took := time.Since(started); took < testGrace {
		t.Errorf("the stop ended after %s, before its grace period of %s", took, testGrace)
	}
	h.expectCgroupRemoved()
}
