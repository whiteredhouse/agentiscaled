package node

import "golang.org/x/sys/unix"

// hideMemory keeps other processes of this process's user, such as an agent
// that no sandbox holds, from reading its memory and environment or
// attaching to it as a debugger: the kernel then allows that only with
// CAP_SYS_PTRACE. It also leaves no core dump. The programs this process
// starts are not hidden: an exec starts them afresh.
func hideMemory() error {
	return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}
