//go:build !linux && !darwin

package runproc

import (
	"errors"

	"golang.org/x/sys/unix"
)

// list has no process table to read here: a stop reaches the agent's group.
func list() ([]proc, error) { return nil, errors.ErrUnsupported }

func readProc(int) (proc, bool) { return proc{}, false }

func send(p proc, sig unix.Signal) { _ = unix.Kill(p.pid, sig) }
