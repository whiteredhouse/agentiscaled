package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/runproc"
)

// runTestTool is a tool an agent started in a process group of its own, as
// grok runs each command: a signal to the agent's group does not reach it.
// It notes its PID in pidFile and runs until it is stopped, ignoring
// SIGTERM when AGENTISCALED_TEST_TOOL_HANG is set.
func runTestTool(pidFile string) {
	if os.Getenv("AGENTISCALED_TEST_TOOL_HANG") != "" {
		signal.Ignore(syscall.SIGTERM)
	}
	if err := syscall.Setpgid(0, 0); err != nil {
		os.Exit(3)
	}
	tmp := pidFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		os.Exit(4)
	}
	if err := os.Rename(tmp, pidFile); err != nil {
		os.Exit(5)
	}
	time.Sleep(time.Hour)
	os.Exit(0)
}

// agentWithTool writes an agent CLI that, for a turn, starts runTestTool and
// works until it is stopped; with hang, it and the tool ignore SIGTERM. It
// answers --version with version.
func agentWithTool(t *testing.T, name, version string, hang bool) (command, pidFile string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := shortTempDir(t)
	command, pidFile = filepath.Join(dir, name), filepath.Join(dir, "tool.pid")
	hangs := ""
	if hang {
		hangs = "AGENTISCALED_TEST_TOOL_HANG=1 "
	}
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = --version ]; then echo %q; exit 0; fi
cat > /dev/null
if [ -n %q ]; then trap '' TERM; fi
%sAGENTISCALED_TEST_TOOL=%q GORACE=atexit_sleep_ms=0 %q &
sleep 600
`, version, hangs, hangs, pidFile, exe)
	if err := writeExecutable(command, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return command, pidFile
}

// A cancelled turn stops what its agent started, also in process groups of
// its own, for each runtime; and kills them, with the agent, when they do
// not stop when asked.
func TestCancelledRunStopsItsTools(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, version string
		hang          bool
		runtime       func(command, dir string) runtime
	}{
		{"claude", "9.9.9 (Claude Code)", false, func(command, dir string) runtime {
			return &claudeRuntime{command: command, config: filepath.Join(dir, "config")}
		}},
		{"codex", "codex-cli 9.9.9", false, func(command, dir string) runtime {
			return &codexRuntime{command: command, home: filepath.Join(dir, "home")}
		}},
		{"agy", "9.9.9", false, func(command, dir string) runtime { return &agyRuntime{command: command} }},
		{"opencode", "2.4.4", false, func(command, dir string) runtime { return &opencodeRuntime{command: command} }},
		{"grok", "grok 1.0.104 (c886b8920efa) [stable]", false, func(command, dir string) runtime { return &grokRuntime{command: command} }},
		// grok asks its tools to stop; one that hangs past the grace
		// period, with its tools, is killed with them.
		{"grok-hangs", "grok 1.0.104 (c886b8920efa) [stable]", true, func(command, dir string) runtime { return &grokRuntime{command: command} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			command, pidFile := agentWithTool(t, tc.name, tc.version, tc.hang)
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ended := make(chan error, 1)
			go func() {
				_, err := tc.runtime(command, dir).Run(ctx, dir, taskRequest{Sender: testSender, Text: "x"})
				ended <- err
			}()
			tool := waitForPID(t, pidFile, ended)
			t.Cleanup(func() { _ = syscall.Kill(tool, syscall.SIGKILL) })
			cancelled := time.Now()
			cancel()
			select {
			case err := <-ended:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("the cancelled turn: %v", err)
				}
			case <-time.After(runStopGrace + 10*time.Second):
				t.Fatal("the cancelled turn did not end")
			}
			// What does not stop when asked has the whole grace
			// period before it is killed.
			if took := time.Since(cancelled); tc.hang && took < runStopGrace {
				t.Errorf("the hung run was killed after %s, before its grace period of %s", took, runStopGrace)
			}
			expectGone(t, tool)
		})
	}
}

// waitForPID waits for the PID in pidFile, while the turn that writes it
// has not ended.
func waitForPID(t *testing.T, pidFile string, ended chan error) int {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		// The tool may have made the file and not yet written to it.
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				return pid
			}
		}
		select {
		case err := <-ended:
			t.Fatalf("the turn ended before its tool started: %v", err)
		case <-deadline:
			t.Fatal("the tool never started")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// expectGone fails unless pid stops running within a moment.
func expectGone(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); runproc.Running(pid) && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if runproc.Running(pid) {
		t.Errorf("tool %d still runs after its turn was cancelled", pid)
	}
}

// An ACP agent's process ends with its task, and what it started in process
// groups of their own with it.
func TestACPRunStopsItsTools(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(shortTempDir(t), "tool.pid")
	r := newFakeACP(t, ownerPolicy, "-status", "-tool", pidFile)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := make(chan error, 1)
	go func() {
		_, err := r.Run(ctx, t.TempDir(), taskRequest{Text: "SLOW"})
		ended <- err
	}()
	tool := waitForPID(t, pidFile, ended)
	t.Cleanup(func() { _ = syscall.Kill(tool, syscall.SIGKILL) })
	cancel()
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the cancelled turn: %v", err)
		}
	case <-time.After(acpCancelGrace + 10*time.Second):
		t.Fatal("the cancelled turn did not end")
	}
	// The task has ended: its agent's process goes.
	r.releaseAll()
	expectGone(t, tool)
}

// What an ACP agent left running gets a whole grace period to stop once the
// agent has exited, also when the agent took most of its own grace period
// to exit after its stdin closed.
func TestACPLeftoversGetTheirGrace(t *testing.T) {
	t.Parallel()
	dir := shortTempDir(t)
	pidFile, stopped := filepath.Join(dir, "tool.pid"), filepath.Join(dir, "stopped")
	// The agent exits 4 of its 5 seconds after its stdin closes; its tool
	// takes a second and a half to stop on SIGTERM.
	r := newFakeACP(t, ownerPolicy, "-status", "-tool", pidFile, "-tool-stops", stopped, "-exit-delay", (acpCancelGrace - time.Second).String())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := make(chan error, 1)
	go func() {
		_, err := r.Run(ctx, t.TempDir(), taskRequest{Text: "SLOW"})
		ended <- err
	}()
	tool := waitForPID(t, pidFile, ended)
	t.Cleanup(func() { _ = syscall.Kill(tool, syscall.SIGKILL) })
	cancel()
	select {
	case <-ended:
	case <-time.After(acpCancelGrace + 10*time.Second):
		t.Fatal("the cancelled turn did not end")
	}
	r.releaseAll()
	expectGone(t, tool)
	if b, err := os.ReadFile(stopped); err != nil || strings.TrimSpace(string(b)) != "stopped" {
		t.Errorf("the tool was killed before it could stop: %q, %v", b, err)
	}
}

// A turn of an ACP agent ends, its agent let go of, when a kill does not
// reach the agent, such as when a filter refuses the signal: the node waits
// for the agent's exit only a moment once it has killed it.
func TestACPTeardownEndsWhenTheKillFails(t *testing.T) {
	t.Parallel()
	// The agent never exits on its own once its stdin closes.
	r := newFakeACP(t, ownerPolicy, "-status", "-exit-delay", "1h")
	var mu sync.Mutex
	var unkilled []*runproc.Run
	r.killRun = func(run *runproc.Run) {
		mu.Lock()
		defer mu.Unlock()
		unkilled = append(unkilled, run)
	}
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, run := range unkilled {
			run.Kill()
		}
	})
	ended := make(chan error, 1)
	go func() {
		_, err := r.Run(t.Context(), t.TempDir(), taskRequest{Text: "hello"})
		ended <- err
	}()
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("the turn: %v", err)
		}
	case <-time.After(acpCancelGrace + acpKillWait + 5*time.Second):
		t.Fatal("the turn never ended: its teardown waits for an agent the kill did not reach")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(unkilled) != 1 {
		t.Errorf("the agent was killed %d times, want once", len(unkilled))
	}
}

// When an ACP agent that a kill did not reach exits later, what it left,
// which the kill missed too, is stopped before the agent is reaped.
func TestACPLeftoversEndWhenAnUnkilledAgentExits(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(shortTempDir(t), "tool.pid")
	// The agent exits a while after the node has stopped waiting for it.
	r := newFakeACP(t, ownerPolicy, "-status", "-tool", pidFile, "-exit-delay", (acpCancelGrace + acpKillWait + 2*time.Second).String())
	r.killRun = func(*runproc.Run) {}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := make(chan error, 1)
	go func() {
		_, err := r.Run(ctx, t.TempDir(), taskRequest{Text: "SLOW"})
		ended <- err
	}()
	tool := waitForPID(t, pidFile, ended)
	t.Cleanup(func() { _ = syscall.Kill(tool, syscall.SIGKILL) })
	cancel()
	select {
	case <-ended:
	case <-time.After(acpCancelGrace + acpKillWait + 5*time.Second):
		t.Fatal("the turn never ended")
	}
	if !runproc.Running(tool) {
		t.Fatal("the tool was stopped although the kill reached nothing")
	}
	for deadline := time.Now().Add(2*time.Second + runStopGrace + 5*time.Second); runproc.Running(tool) && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	if runproc.Running(tool) {
		t.Error("the tool still runs after its agent exited")
	}
}
