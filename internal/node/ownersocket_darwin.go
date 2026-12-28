package node

import (
	"errors"
	"net"

	"golang.org/x/sys/unix"
)

// peerPID is the process at the other end of c, a Unix socket's
// (LOCAL_PEERPID in sys/un.h).
func peerPID(c net.Conn) (int, error) {
	var pid int
	err := peerSocket(c, func(fd int) (err error) {
		pid, err = unix.GetsockoptInt(fd, unix.SOL_LOCAL, unix.LOCAL_PEERPID)
		return err
	})
	if err == nil && pid <= 0 {
		err = errors.New("the system names no process")
	}
	return pid, err
}
