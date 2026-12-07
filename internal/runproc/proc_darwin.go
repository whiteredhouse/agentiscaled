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
		pid := int(k.Proc.P_pid)
		if pid <= 0 {
			continue
		}
		sid, err := unix.Getsid(pid)
		if err != nil {
			sid = -1
		}
		t := k.Proc.P_starttime
		procs = append(procs, proc{
			pid: pid, ppid: int(k.Eproc.Ppid), sid: sid,
			start:  uint64(t.Sec)*1_000_000 + uint64(t.Usec),
			zombie: k.Proc.P_stat == szomb,
		})
	}
	return procs, nil
}

// send sends sig to p. macOS has no pidfd: the ID was p's when listed.
func send(p proc, sig unix.Signal) { _ = unix.Kill(p.pid, sig) }
