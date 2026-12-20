//go:build linux || darwin

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// owner is this process's claim to the sandbox. One process at a time,
// the node, prepares runs and owns what they leave on the host: an
// exclusive lock on owner.lock in its directory, held while it lives.
// Another process's commands that need the sandbox ask the node.
var owner = struct {
	sync.Mutex
	dir  string
	lock *os.File
}{}

var errNotOwner = errors.New("sandbox: this process doesn't own the sandbox (Recover): only the node prepares runs")

// claim makes this process the sandbox's owner in dir; owner held.
func claim(dir string) error {
	if owner.lock != nil && owner.dir == dir {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("sandbox: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "owner.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("sandbox: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("sandbox: another process owns the sandbox in %s: only the node runs agents in it", dir)
		}
		return fmt.Errorf("sandbox: %w", err)
	}
	if owner.lock != nil {
		owner.lock.Close()
	}
	owner.dir, owner.lock = dir, f
	return nil
}

// owned refuses a process that isn't the sandbox's owner.
func owned() error {
	owner.Lock()
	defer owner.Unlock()
	if owner.lock == nil {
		return errNotOwner
	}
	return nil
}
