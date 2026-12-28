// Package runproc runs an agent's command so that stopping it stops every
// process it started, not only those left in its process group.
//
// Agents run their tools in process groups of their own (grok), or detach
// them into sessions of their own, so a signal to the agent's group misses
// them. A run here is a session of its own (setsid): every process it
// starts stays in that session unless it starts a session itself, and the
// session's ID, the agent's PID, is not given to another process while any
// member is left. Stopping a run signals each member of its session, and
// each descendant of the agent found while the agent still ran, whatever
// session it is in.
//
// A stop asks first (SIGTERM, so that an agent can stop its own tools) and
// kills (SIGKILL) whatever is left after the grace period. Over the grace
// period it looks for processes again, and asks those it finds first, such
// as a tool started while the agent stops, so that none is killed unasked. The agent's exit
// is observed without reaping it, and whatever it left running is stopped
// the same way before it is reaped, so that no signal can reach a process
// that took a freed ID.
//
// A process gets SIGTERM once: a second one could end it before its grace
// period is over, such as one whose handler for the first restores the
// default while it saves its state.
//
// A signal goes to a process by its ID once its start time shows that the
// ID is still the listed process's: on Linux through a pidfd, which then
// names that process alone. Where there are no pidfds (macOS, or Linux
// kernels without them), the ID could pass to another process between that
// check and the signal: the listed process would have to exit, be reaped by
// its parent, and the ID come round again, all within that moment.
//
// A process that both starts a session of its own and outlives its parent
// before the run is stopped is out of reach of all this. Where the node has
// a cgroup to give each run (Contain), the run's cgroup is what holds its
// processes instead: the kernel puts each process a run starts in it, the
// agent starts in it, and nothing a process does to its session or parent
// takes it out. A stop then asks each process in the cgroup once, as above,
// and the kill at the end of the grace period is the kernel's, of the whole
// cgroup at once (cgroup.kill), so that a process forked as it happens is
// killed too. A process in the cgroup stays listed until it exits, so the
// run's processes are found, and their IDs checked, also after the agent
// has been reaped.
package runproc

import (
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// pollEvery is how often a stop checks whether the run's processes are gone.
const pollEvery = 50 * time.Millisecond

// Run is a command whose processes stop together.
type Run struct {
	cmd   *exec.Cmd
	grace time.Duration
	// cg, once the run has started, is its cgroup, if it has one.
	cg *runCgroup

	mu sync.Mutex
	// seen are the run's processes found while the agent still ran, by
	// PID, with their start times, for those that left its session.
	seen map[int]uint64
	// asked are the processes sent SIGTERM, by PID and start time.
	asked map[proc]bool
	// deadline, once a stop has begun, is when what is left is killed.
	deadline time.Time
	// over is set once the agent is about to be reaped: from then on its
	// ID, and its session's, may be another's.
	over bool
}

// New readies cmd, which must not have started, to run in a session of its
// own. For a cmd made with exec.CommandContext, a cancel of the context
// stops the run (Stop). Use Run, or Start and Wait, in place of cmd's own;
// or, to watch for the agent's exit yourself (WaitExit), EndLeftovers and
// then Reap.
func New(cmd *exec.Cmd, grace time.Duration) *Run {
	r := &Run{cmd: cmd, grace: grace, seen: map[int]uint64{}, asked: map[proc]bool{}}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if cmd.Cancel != nil {
		cmd.Cancel = func() error {
			r.Stop()
			return nil
		}
	}
	// A backstop for a process holding the run's output that no stop
	// found: os/exec stops waiting for it.
	cmd.WaitDelay = 2 * grace
	return r
}

// Run starts the command and waits for it.
func (r *Run) Run() error {
	if err := r.Start(); err != nil {
		return err
	}
	return r.Wait()
}

// Start starts the command, in a cgroup of its own where Contain found
// where to make one.
func (r *Run) Start() error {
	cg, err := newRunCgroup()
	if err != nil {
		return fmt.Errorf("give the run a cgroup of its own: %w", err)
	}
	pid := func() int { return r.cmd.Process.Pid }
	if cg == nil {
		return startRun(r.cmd.Start, pid)
	}
	cg.attach(r.cmd.SysProcAttr)
	// Set first: a cancel of the command's context may stop the run as
	// soon as it has started.
	r.mu.Lock()
	r.cg = cg
	r.mu.Unlock()
	err = startRun(r.cmd.Start, pid)
	cg.started()
	if err != nil {
		r.mu.Lock()
		r.cg = nil
		r.mu.Unlock()
		cg.remove()
	}
	return err
}

// Wait waits for the agent to exit, stops what it left running, and then
// reaps it, returning what cmd.Wait does.
func (r *Run) Wait() error {
	if WaitExit(r.cmd.Process.Pid) {
		r.EndLeftovers()
	}
	return r.Reap()
}

// Reap reaps the agent, once it has exited (cmd.Wait). Without a cgroup,
// no signal goes to the run's processes from then on, since their IDs may
// be others'. With one, whatever is still in it is stopped as leftovers
// are, and the cgroup removed.
func (r *Run) Reap() error {
	r.end()
	if r.cmd.Process != nil {
		endRun(r.cmd.Process.Pid)
	}
	err := r.cmd.Wait()
	r.mu.Lock()
	cg := r.cg
	r.mu.Unlock()
	if cg != nil {
		r.EndLeftovers()
		cg.remove()
	}
	return err
}

// Stop asks the run's processes to stop, also those found later, and kills
// what is left of them after the grace period. Only the first stop counts.
func (r *Run) Stop() {
	r.mu.Lock()
	if !r.reachableLocked() || !r.deadline.IsZero() {
		r.mu.Unlock()
		return
	}
	r.deadline = time.Now().Add(r.grace)
	deadline := r.deadline
	r.signalLocked(syscall.SIGTERM)
	r.mu.Unlock()
	go r.ask(deadline)
}

// ask asks the run's processes found from now on to stop, until deadline,
// and then kills what is left: until no process is left, or the agent is
// about to be reaped. It says whether it had to kill.
func (r *Run) ask(deadline time.Time) bool {
	for {
		r.mu.Lock()
		if !r.reachableLocked() {
			r.mu.Unlock()
			return false
		}
		left := r.signalLocked(syscall.SIGTERM)
		r.mu.Unlock()
		if left == 0 {
			return false
		}
		if !time.Now().Before(deadline) {
			r.Kill()
			return true
		}
		time.Sleep(min(pollEvery, time.Until(deadline)))
	}
}

// Kill kills the run's processes now.
func (r *Run) Kill() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reachableLocked() {
		r.signalLocked(syscall.SIGKILL)
	}
}

// EndLeftovers stops what the agent, which has exited and not been reaped,
// left running: once the grace period of a stop that has begun is over,
// else after a grace period of their own from now, it kills what has not
// stopped when asked.
func (r *Run) EndLeftovers() {
	r.mu.Lock()
	if !r.reachableLocked() {
		r.mu.Unlock()
		return
	}
	deadline := r.deadline
	if deadline.IsZero() {
		deadline = time.Now().Add(r.grace)
		r.deadline = deadline
	}
	r.mu.Unlock()
	r.ask(deadline)
}

// reachableLocked says whether a signal may go to the run's processes: with
// a cgroup always, else until the agent is about to be reaped.
func (r *Run) reachableLocked() bool { return r.cg != nil || !r.over }

// end marks the agent as about to be reaped.
func (r *Run) end() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.over = true
}

// signalLocked sends sig to each of the run's live processes, the agent
// included while it runs, and says how many there were. SIGTERM goes only
// to those not asked to stop before: a second one could end a process
// before its grace period is over.
func (r *Run) signalLocked(sig syscall.Signal) int {
	members := r.membersLocked()
	left := len(members)
	if r.cg != nil && left == 0 && r.cg.populated() {
		// A process the scan missed, such as one that moved into a
		// cgroup below the run's as the scan read them, is still there:
		// it counts, so that a stop looks again until its grace period
		// is over.
		left = 1
	}
	if sig == syscall.SIGKILL && r.cg != nil {
		r.cg.kill()
		return left
	}
	for _, p := range members {
		if sig == syscall.SIGTERM {
			key := proc{pid: p.pid, start: p.start}
			if r.asked[key] {
				continue
			}
			r.asked[key] = true
		}
		send(p, sig)
	}
	return left
}

// membersLocked finds the run's live processes: those in its cgroup, if it
// has one. Else the members of its session, the processes seen before that
// are still the same, and the descendants of all of these. It remembers
// them, so that one that leaves the session and loses its parent is still
// found.
func (r *Run) membersLocked() []proc {
	if r.cmd.Process == nil {
		return nil
	}
	if r.cg != nil {
		return r.cg.members()
	}
	leader := r.cmd.Process.Pid
	procs, err := list()
	if err != nil {
		// Without a process table, the agent's own group is all there is
		// to reach.
		return []proc{{pid: -leader}}
	}
	in := map[int]bool{}
	children := map[int][]int{}
	byPID := map[int]proc{}
	for _, p := range procs {
		byPID[p.pid] = p
		children[p.ppid] = append(children[p.ppid], p.pid)
		if start, ok := r.seen[p.pid]; p.sid == leader || ok && start == p.start {
			in[p.pid] = true
		}
	}
	queue := make([]int, 0, len(in))
	for pid := range in {
		queue = append(queue, pid)
	}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		for _, c := range children[pid] {
			if !in[c] {
				in[c] = true
				queue = append(queue, c)
			}
		}
	}
	var live []proc
	for pid := range in {
		p := byPID[pid]
		if p.zombie {
			continue
		}
		r.seen[pid] = p.start
		live = append(live, p)
	}
	return live
}

// Running says whether pid is a process that has not exited: a zombie, which
// a container's init may never reap, is not.
func Running(pid int) bool {
	procs, err := list()
	if err != nil {
		return false
	}
	for _, p := range procs {
		if p.pid == pid {
			return !p.zombie
		}
	}
	return false
}
