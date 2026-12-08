package runproc

import "golang.org/x/sys/unix"

// WaitExit waits for the child pid to exit without reaping it, so that cmd.Wait
// still can, and says whether it saw the exit.
func WaitExit(pid int) bool {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err != unix.EINTR {
			return err == nil
		}
	}
}
