package runproc

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary is also the agent, and the tools it starts, of each run:
// RUNPROC_HELPER names what it does, as comma-separated words.
//
//	ignore-term  ignore SIGTERM
//	note-term    on SIGTERM, note it in RUNPROC_NOTES, then exit
//	slow-term    note each SIGTERM, and exit half a grace period after
//	             the first
//	spawn-on-term  on SIGTERM, keep running, and a moment later start a
//	             shell, noting its PID as "late", that on SIGTERM notes it
//	             as note-term does and exits, as an agent may start a tool
//	             while it stops
//	group        start a tool in a process group of its own, as grok does
//	session      start a tool in a session of its own, as a detached
//	             Node.js child is
//	subtree      move into a cgroup made below its own (Linux, in a run's
//	             cgroup only)
//	orphan       start a tool in a session of its own through a process
//	             that exits once the tool is ready, so that the tool is
//	             neither in the run's session nor the agent's descendant
//	exit         exit once the tools have started, else wait
//
// A tool takes the words after "tool:", and notes its PID in RUNPROC_NOTES.
//
// With AGENTISCALE_TEST_CGROUP set, every run gets a cgroup of its own
// (Contain), and the tests fail where it cannot: the test binary must run
// in a delegated cgroup, as CI runs it.
func TestMain(m *testing.M) {
	if words := os.Getenv("RUNPROC_HELPER"); words != "" {
		helper(strings.Split(words, ","))
		return
	}
	if os.Getenv("AGENTISCALE_TEST_CGROUP") != "" {
		if err := Contain(); err != nil {
			fmt.Fprintln(os.Stderr, "AGENTISCALE_TEST_CGROUP is set, but runs get no cgroup:", err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func helper(words []string) {
	notes := os.Getenv("RUNPROC_NOTES")
	note := func(s string) {
		f, err := os.OpenFile(notes, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			os.Exit(3)
		}
		fmt.Fprintln(f, s)
		f.Close()
	}
	var tool []string
	if i := slices.Index(words, "tool:"); i >= 0 {
		words, tool = words[:i], words[i+1:]
	}
	if slices.Contains(words, "subtree") {
		if err := moveIntoSubcgroup(); err != nil {
			os.Exit(5)
		}
	}
	exe, _ := os.Executable()
	if slices.Contains(words, "launch") {
		cmd := exec.Command(exe)
		cmd.Env = append(os.Environ(), "RUNPROC_HELPER=tool,"+strings.Join(tool, ","))
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			os.Exit(4)
		}
		note(fmt.Sprintf("tool %d", cmd.Process.Pid))
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if b, _ := os.ReadFile(notes); strings.Contains(string(b), fmt.Sprintf("ready %d\n", cmd.Process.Pid)) {
				break
			}
		}
		os.Exit(0)
	}
	if slices.Contains(words, "ignore-term") {
		signal.Ignore(syscall.SIGTERM)
	}
	if slices.Contains(words, "note-term") {
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGTERM)
		go func() {
			<-c
			note(fmt.Sprintf("term %d", os.Getpid()))
			os.Exit(0)
		}()
	}
	if slices.Contains(words, "slow-term") {
		c := make(chan os.Signal, 8)
		signal.Notify(c, syscall.SIGTERM)
		go func() {
			for range c {
				note(fmt.Sprintf("term %d", os.Getpid()))
				time.AfterFunc(testGrace/2, func() { os.Exit(0) })
			}
		}()
	}
	if slices.Contains(words, "spawn-on-term") {
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGTERM)
		go func() {
			<-c
			time.Sleep(100 * time.Millisecond)
			// A shell starts at once, where this binary may take a
			// second under -race.
			cmd := exec.Command("sh", "-c", `trap 'echo "term $$" >> "$0"; exit 0' TERM; while :; do sleep 0.05; done`, notes)
			if err := cmd.Start(); err != nil {
				os.Exit(4)
			}
			note(fmt.Sprintf("late %d", cmd.Process.Pid))
			// A SIGTERM may come before the shell has set its trap.
			if cmd.Wait(); cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() == syscall.SIGTERM {
				note(fmt.Sprintf("term %d", cmd.Process.Pid))
			}
		}()
	}
	var tools []int
	for _, w := range words {
		var attr *syscall.SysProcAttr
		switch w {
		case "orphan":
			cmd := exec.Command(exe)
			cmd.Env = append(os.Environ(), "RUNPROC_HELPER=launch,tool:,"+strings.Join(tool, ","))
			if err := cmd.Run(); err != nil {
				os.Exit(4)
			}
			continue
		case "group":
			attr = &syscall.SysProcAttr{Setpgid: true}
		case "session":
			attr = &syscall.SysProcAttr{Setsid: true}
		default:
			continue
		}
		cmd := exec.Command(exe)
		cmd.Env = append(os.Environ(), "RUNPROC_HELPER=tool,"+strings.Join(tool, ","))
		cmd.SysProcAttr = attr
		if err := cmd.Start(); err != nil {
			os.Exit(4)
		}
		note(fmt.Sprintf("tool %d", cmd.Process.Pid))
		tools = append(tools, cmd.Process.Pid)
	}
	if slices.Contains(words, "exit") {
		// Leave the tools running once they are ready.
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			b, _ := os.ReadFile(notes)
			if !slices.ContainsFunc(tools, func(pid int) bool { return !strings.Contains(string(b), fmt.Sprintf("ready %d\n", pid)) }) {
				break
			}
		}
		note(fmt.Sprintf("ready %d", os.Getpid()))
		os.Exit(0)
	}
	note(fmt.Sprintf("ready %d", os.Getpid()))
	time.Sleep(time.Hour)
}

type helperRun struct {
	t     *testing.T
	notes string
	run   *Run
	cmd   *exec.Cmd
	done  chan error
}

const testGrace = 700 * time.Millisecond

// startHelper runs the helper with words as a Run until ctx ends, and waits
// for it to be ready.
func startHelper(t *testing.T, ctx context.Context, words string) *helperRun {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h := &helperRun{t: t, notes: filepath.Join(t.TempDir(), "notes"), done: make(chan error, 1)}
	h.cmd = exec.CommandContext(ctx, exe)
	// A race-enabled helper otherwise sleeps a second as it exits.
	h.cmd.Env = append(os.Environ(), "RUNPROC_HELPER="+words, "RUNPROC_NOTES="+h.notes, "GORACE=atexit_sleep_ms=0")
	h.run = New(h.cmd, testGrace)
	if err := h.run.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { h.done <- h.run.Wait() }()
	want := strings.Count(words, "group") + strings.Count(words, "session") + strings.Count(words, "orphan")
	deadline := time.Now().Add(10 * time.Second)
	for {
		// The agent and each tool note when they are ready, their
		// signal handling set.
		if len(h.noted("tool")) == want && len(h.noted("ready")) == want+1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the helper never got ready: %q", h.read())
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() {
		// Whatever a failed test left running.
		for _, pid := range h.noted("tool") {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return h
}

func (h *helperRun) read() string {
	b, _ := os.ReadFile(h.notes)
	return string(b)
}

// noted are the PIDs noted with kind.
func (h *helperRun) noted(kind string) []int {
	var pids []int
	for _, line := range strings.Split(h.read(), "\n") {
		if rest, ok := strings.CutPrefix(line, kind+" "); ok {
			pid, _ := strconv.Atoi(rest)
			pids = append(pids, pid)
		}
	}
	return pids
}

func (h *helperRun) wait(within time.Duration) {
	h.t.Helper()
	select {
	case <-h.done:
	case <-time.After(within):
		h.t.Fatalf("the run did not end within %s", within)
	}
}

func alive(_ *testing.T, pid int) bool { return Running(pid) }

func (h *helperRun) expectToolsGone() {
	h.t.Helper()
	for _, pid := range h.noted("tool") {
		// A SIGKILL takes effect at once, but the table may show the
		// process for a moment.
		deadline := time.Now().Add(2 * time.Second)
		for alive(h.t, pid) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if alive(h.t, pid) {
			h.t.Errorf("tool %d still runs after its run ended", pid)
		}
	}
}

// A stop reaches the tools an agent started in process groups and sessions
// of their own, also when they, and the agent, ignore the request to stop.
func TestStopReachesEveryProcess(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	h := startHelper(t, ctx, "ignore-term,group,session,tool:,ignore-term")
	started := time.Now()
	cancel()
	h.wait(testGrace + 5*time.Second)
	if took := time.Since(started); took < testGrace {
		t.Errorf("the run was killed after %s, before its grace period of %s", took, testGrace)
	}
	h.expectToolsGone()
}

// A stop asks first: the agent and its tools get SIGTERM and may end on it,
// before the grace period is over.
func TestStopAsksFirst(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	h := startHelper(t, ctx, "note-term,group,tool:,note-term")
	started := time.Now()
	cancel()
	h.wait(testGrace + 5*time.Second)
	if took := time.Since(started); took >= testGrace {
		t.Errorf("the run took %s to stop on SIGTERM, its whole grace period", took)
	}
	terms := h.noted("term")
	for _, pid := range append(h.noted("ready"), h.noted("tool")...) {
		if !slices.Contains(terms, pid) {
			t.Errorf("process %d was not asked to stop (%q)", pid, h.read())
		}
	}
	h.expectToolsGone()
}

// What an agent leaves running in its session when it exits, without any
// stop, ends with its run. (A tool in a session of its own whose agent has
// exited is out of reach: see the package doc.)
func TestLeftoversEndWithTheRun(t *testing.T) {
	t.Parallel()
	h := startHelper(t, t.Context(), "group,exit,tool:,ignore-term")
	h.wait(testGrace + 5*time.Second)
	h.expectToolsGone()
}

// A process is asked to stop once: the run asks again only processes it
// has not asked, also when the agent exits and what it left is stopped.
func TestStopAsksOnce(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	h := startHelper(t, ctx, "note-term,group,tool:,slow-term")
	cancel()
	h.wait(testGrace + 5*time.Second)
	tool := h.noted("tool")[0]
	if asked := slices.Index(h.noted("term"), tool); asked < 0 || slices.Contains(h.noted("term")[asked+1:], tool) {
		t.Errorf("the tool was not asked to stop exactly once: %q", h.read())
	}
	h.expectToolsGone()
}

// A signal goes to a listed process only while its ID is still that
// process's, also without pidfds.
func TestSendLeavesAnotherProcessAlone(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	procs, err := list()
	if err != nil {
		t.Skip("no process table here:", err)
	}
	i := slices.IndexFunc(procs, func(p proc) bool { return p.pid == cmd.Process.Pid })
	if i < 0 {
		t.Fatal("the process is not listed")
	}
	for _, pidfds := range withAndWithoutPidfds(t) {
		pidfds()
		// The same ID with another start time is another process.
		other := procs[i]
		other.start++
		send(other, syscall.SIGKILL)
		time.Sleep(100 * time.Millisecond)
		if !Running(cmd.Process.Pid) {
			t.Fatal("a signal for a process that had exited reached the one that took its ID")
		}
	}
	send(procs[i], syscall.SIGKILL)
	if err := cmd.Wait(); err == nil {
		t.Error("the listed process was not signalled")
	}
}

// A process found while the run stops, such as a tool started as the agent
// stops, is asked to stop too before it is killed: while the agent runs on,
// and once it has exited, leaving the process's parent behind.
func TestStopAsksProcessesFoundLater(t *testing.T) {
	t.Parallel()
	for _, words := range []string{
		"spawn-on-term",
		"note-term,group,tool:,spawn-on-term",
	} {
		t.Run(words, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			h := startHelper(t, ctx, words)
			cancel()
			h.wait(testGrace + 5*time.Second)
			late := h.noted("late")
			for _, pid := range late {
				t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			}
			if len(late) != 1 {
				t.Fatalf("the late process did not start: %q", h.read())
			}
			if !slices.Contains(h.noted("term"), late[0]) {
				t.Errorf("the late process was killed without being asked to stop: %q", h.read())
			}
		})
	}
}

// A signal still goes through when the pidfd refuses it.
func TestSendWhenThePidfdRefuses(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	procs, err := list()
	if err != nil {
		t.Skip("no process table here:", err)
	}
	i := slices.IndexFunc(procs, func(p proc) bool { return p.pid == cmd.Process.Pid })
	if i < 0 {
		t.Fatal("the process is not listed")
	}
	refusePidfdSignals(t)
	send(procs[i], syscall.SIGKILL)
	for deadline := time.Now().Add(2 * time.Second); Running(cmd.Process.Pid) && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if Running(cmd.Process.Pid) {
		t.Error("the process was not signalled")
	}
}
