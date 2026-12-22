package sandbox

import (
	"time"

	"golang.org/x/sys/unix"
)

// platformCalls are the Linux calls a test replaces.
type platformCalls struct {
	rmdir     func(path string) error
	renameat2 func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error
	// identify says which process a sandbox's pidfd is (identify).
	identify func(pidfd int) (process, error)
	// waitStopped kills a sandbox and says whether it is seen to stop
	// by deadline (killAndWait).
	waitStopped func(pidfd int, deadline time.Time) bool
	// recordedGone stops a sandbox an earlier owner recorded and says
	// whether it is gone (stopRecorded).
	recordedGone func(p process, deadline time.Time) bool
	// syncDir makes the entries of directory dir durable (fsyncDir).
	syncDir func(dir string) error
	// stopWait is how long Close waits for a sandbox to stop.
	stopWait time.Duration
}

func platformDefaults() platformCalls {
	return platformCalls{
		rmdir:        unix.Rmdir,
		renameat2:    unix.Renameat2,
		identify:     identify,
		waitStopped:  killAndWait,
		recordedGone: stopRecorded,
		syncDir:      fsyncDir,
		stopWait:     10 * time.Second,
	}
}
