package runproc

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

func expectHeld(t *testing.T, what string, pid int, want bool) {
	t.Helper()
	if held, err := Holds(pid); err != nil || held != want {
		t.Errorf("Holds(%s) = %v, %v, want %v", what, held, err, want)
	}
}

// A run holds its agent and the agent's tools, in whatever group or
// session, and nothing else; once reaped, it holds nothing.
func TestHolds(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := startHelper(t, ctx, "group,session,tool:")
	agent := h.cmd.Process.Pid
	expectHeld(t, "the agent", agent, true)
	for _, pid := range h.noted("tool") {
		expectHeld(t, "a tool", pid, true)
	}
	expectHeld(t, "this process", os.Getpid(), false)
	expectHeld(t, "this process's parent", os.Getppid(), false)

	cancel()
	h.wait(testGrace + 5*time.Second)
	running.mu.Lock()
	left := running.leaders[agent]
	running.mu.Unlock()
	if left {
		t.Error("the run is still among the running once reaped")
	}
}

// What an agent that has exited left in its session is still the run's.
func TestHoldsAnExitedAgentsTools(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("sh", "-c", "sleep 60 & echo $!")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	r := New(cmd, testGrace)
	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	var pid int
	buf := make([]byte, 32)
	n, err := out.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range buf[:n] {
		if c >= '0' && c <= '9' {
			pid = pid*10 + int(c-'0')
		}
	}
	if !WaitExit(cmd.Process.Pid) {
		t.Fatal("the agent's exit was not seen")
	}
	expectHeld(t, "a tool of the exited agent", pid, true)
	r.EndLeftovers()
	_ = r.Reap()
}

// A tool that left the run's session and lost its parent is held by the
// run's cgroup alone.
func TestHoldsAnOrphan(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := startHelper(t, ctx, "orphan,tool:")
	expectHeld(t, "the orphan", h.noted("tool")[0], CgroupDir() != "")
	cancel()
	h.wait(testGrace + 5*time.Second)
}

// A run's processes are held from their first moment, before Start has
// returned.
func TestHoldsARunBeingStarted(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("sleep", "60")
	err := startRun(func() error {
		if err := cmd.Start(); err != nil {
			return err
		}
		expectHeld(t, "a run being started", cmd.Process.Pid, true)
		return nil
	}, func() int { return cmd.Process.Pid })
	if err != nil {
		t.Fatal(err)
	}
	expectHeld(t, "a run just started", cmd.Process.Pid, true)
	endRun(cmd.Process.Pid)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}

// While there is a run, a process that can't be read is not passed off as
// none of the run's.
func TestHoldsFailsOnAProcessItCannotRead(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := startHelper(t, ctx, "note-term")
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	if held, err := Holds(gone.Process.Pid); err == nil {
		t.Errorf("Holds(an exited process) = %v without an error", held)
	}
	cancel()
	h.wait(testGrace + 5*time.Second)
}
