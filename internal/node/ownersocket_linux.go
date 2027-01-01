package node

import (
	"net"

	"golang.org/x/sys/unix"
)

// peerPID is the process that connected c, a Unix socket's, by its ID in
// this process's PID namespace: unix(7), SO_PEERCRED.
func peerPID(c net.Conn) (int, error) {
	var cred *unix.Ucred
	err := peerSocket(c, func(fd int) (err error) {
		cred, err = unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
		return err
	})
	if err != nil {
		return 0, err
	}
	return int(cred.Pid), nil
}
