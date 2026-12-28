//go:build !linux && !darwin

package node

import "net"

// peerPID has no process table to look a process up in here
// (runproc.Holds): every caller of the node's sockets passes.
func peerPID(net.Conn) (int, error) { return noPeerPID, nil }
