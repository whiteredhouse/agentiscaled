package runproc

import (
	"bytes"
	"errors"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// list reads the process table from /proc.
func list() ([]proc, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var procs []proc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if p, ok := readStat(pid); ok {
			procs = append(procs, p)
		}
	}
	return procs, nil
}

// readStat reads one process's /proc/<pid>/stat: proc(5).
func readStat(pid int) (proc, bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return proc{}, false
	}
	// The command name, in parentheses, may hold anything but ends at
	// the last ')'.
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return proc{}, false
	}
	f := bytes.Fields(b[i+1:])
	// state ppid pgrp session ... starttime is field 22, the 20th here.
	if len(f) < 20 {
		return proc{}, false
	}
	ppid, err1 := strconv.Atoi(string(f[1]))
	sid, err2 := strconv.Atoi(string(f[3]))
	start, err3 := strconv.ParseUint(string(f[19]), 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return proc{}, false
	}
	return proc{pid: pid, ppid: ppid, sid: sid, start: start, zombie: f[0][0] == 'Z' || f[0][0] == 'X'}, true
}

// send sends sig to p if p is still the process that was listed: through
// a pidfd, which names that process alone once its start time is checked,
// where the kernel has them.
func send(p proc, sig unix.Signal) {
	if p.pid < 0 {
		_ = unix.Kill(p.pid, sig)
		return
	}
	fd, err := unix.PidfdOpen(p.pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return // Gone.
	}
	if err != nil {
		// No pidfds here (an older kernel, or a filter that refuses
		// them): the ID was p's when listed.
		_ = unix.Kill(p.pid, sig)
		return
	}
	defer unix.Close(fd)
	if now, ok := readStat(p.pid); !ok || now.start != p.start {
		return // Another process has the ID now.
	}
	_ = unix.PidfdSendSignal(fd, sig, nil, 0)
}
