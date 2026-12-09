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

// startIn starts a process that waits, and moves it into cgroup dir.
func startIn(t *testing.T, dir string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(strconv.Itoa(cmd.Process.Pid)), 0); err != nil {
		t.Fatal(err)
	}
	return cmd
}

// A node that starts leaves the runs of another node in the same delegated
// cgroup alone, and ends those of a node that has exited.
func TestCgroupSweepKeepsAnotherNodesRuns(t *testing.T) {
	needCgroup(t)
	tr := contained.Load()
	other := filepath.Join(tr.base, instancePrefix+"other-"+randomID())
	gone := filepath.Join(tr.base, instancePrefix+"gone-"+randomID())
	for _, d := range []string{other, other + "/node", other + "/runs", other + "/runs/run-1", gone, gone + "/node", gone + "/runs", gone + "/runs/run-1"} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		removeCgroup(other)
		removeCgroup(gone)
	})
	// The other node runs, with a run; the gone one left a run behind.
	startIn(t, other+"/node")
	otherRun := startIn(t, other+"/runs/run-1")
	goneRun := startIn(t, gone+"/runs/run-1")
	tr.sweep()
	if !Running(otherRun.Process.Pid) {
		t.Error("the sweep ended a run of a node that still runs")
	}
	if _, err := os.Stat(other + "/runs/run-1"); err != nil {
		t.Errorf("the sweep removed a run's cgroup of a node that still runs: %v", err)
	}
	if err := goneRun.Wait(); err == nil {
		t.Error("the run that an exited node left was not killed")
	}
	if _, err := os.Stat(gone); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the exited node's cgroup is still there (%v)", err)
	}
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
