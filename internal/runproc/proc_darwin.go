package runproc

import "golang.org/x/sys/unix"

// szomb is the state of a process that has exited and not been reaped
// (sys/proc.h).
const szomb = 5

// list reads the process table (sysctl kern.proc.all) and each process's
// session.
func list() ([]proc, error) {
	kinfo, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	procs := make([]proc, 0, len(kinfo))
	for _, k := range kinfo {
		if k.Proc.P_pid > 0 {
			procs = append(procs, procOf(&k))
		}
	}
	return procs, nil
}

func procOf(k *unix.KinfoProc) proc {
	pid := int(k.Proc.P_pid)
	sid, err := unix.Getsid(pid)
	if err != nil {
		sid = -1
	}
	return proc{
		pid: pid, ppid: int(k.Eproc.Ppid), sid: sid,
		start:  startOf(k),
		zombie: k.Proc.P_stat == szomb,
	}
}

// readProc reads process pid, if it is in the process table.
func readProc(pid int) (proc, bool) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(k.Proc.P_pid) != pid {
		return proc{}, false
	}
	return procOf(k), true
}

func startOf(k *unix.KinfoProc) uint64 {
	t := k.Proc.P_starttime
	return uint64(t.Sec)*1_000_000 + uint64(t.Usec)
}

// send sends sig to p if p is still the process that was listed. macOS has
// no pidfd: the ID is checked just before the signal (see the package doc).
func send(p proc, sig unix.Signal) {
	if p.pid < 0 || same(p) {
		_ = unix.Kill(p.pid, sig)
	}
}

// same says whether p's ID still names p, which started at p.start.
func same(p proc) bool {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", p.pid)
	return err == nil && int(k.Proc.P_pid) == p.pid && startOf(k) == p.start
}
