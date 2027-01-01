package runproc

import (
	"errors"
	"os"
	"sync"
)

// errGone says that a process is no longer in the process table, or that
// this user may not see it there.
var errGone = errors.New("no such process")

// running are the runs of this process that have not been reaped.
var running struct {
	mu sync.Mutex
	// leaders are the agents' PIDs, which are their sessions' IDs too.
	leaders map[int]bool
	// starting counts the runs being started, whose PIDs aren't known yet.
	starting int
}

// startRun starts a run's command with start, which gives its PID, and
// keeps it among the running.
func startRun(start func() error, pid func() int) error {
	running.mu.Lock()
	running.starting++
	running.mu.Unlock()
	err := start()
	running.mu.Lock()
	defer running.mu.Unlock()
	running.starting--
	if err == nil {
		if running.leaders == nil {
			running.leaders = map[int]bool{}
		}
		running.leaders[pid()] = true
	}
	return err
}

// endRun forgets the run whose agent is about to be reaped: its PID may
// then be another process's.
func endRun(pid int) {
	running.mu.Lock()
	defer running.mu.Unlock()
	delete(running.leaders, pid)
}

// Holds says whether process pid is part of a run that this process
// started and has not reaped: it is in a run's cgroup, where runs have one
// (Contain); or in the session of a run's agent, or a descendant of the
// agent or of a member of its session. Without a cgroup it misses a
// process that both left the session and lost its parent.
//
// It fails when a process it has to look at can't be read, such as one
// that has exited, while there is a run it could be part of.
func Holds(pid int) (bool, error) {
	if t := contained.Load(); t != nil && t.holds(pid) {
		return true, nil
	}
	running.mu.Lock()
	defer running.mu.Unlock()
	if len(running.leaders) == 0 && running.starting == 0 {
		return false, nil
	}
	// A parent may exit as it is looked at, which leaves its child to
	// another: look again from the start.
	var held bool
	var err error
	for range 3 {
		if held, err = descendsLocked(pid); err == nil {
			break
		}
	}
	return held, err
}

// descendsLocked looks for a run in pid and the processes it descends from.
func descendsLocked(pid int) (bool, error) {
	self := os.Getpid()
	for range 1024 {
		p, ok := readProc(pid)
		if !ok {
			return false, errGone
		}
		switch {
		case running.leaders[p.pid], running.leaders[p.sid]:
			return true, nil
		case p.pid == self:
			return false, nil
		case p.ppid == self:
			// A run being started has a PID, and may already have
			// processes of its own, before Start knows it.
			return running.starting > 0, nil
		case p.ppid <= 1 || p.ppid == p.pid:
			return false, nil
		}
		pid = p.ppid
	}
	return false, errors.New("too many ancestors")
}
