package nodestate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// errLocked is what tryLockFile says when another holds the lock.
var errLocked = errors.New("locked")

// ErrLockHeld is what WaitLock says when another command held the lock for
// all of the time it was to wait.
var ErrLockHeld = errors.New("another command holds the lock")

// TryLock takes the exclusive lock of the file at path, which it creates if
// need be, without waiting; ok is false while another holds it, in this
// process too.
func TryLock(path string) (unlock func(), ok bool, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := tryLockFile(f); err != nil {
		f.Close()
		if errors.Is(err, errLocked) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() {
		unlockFile(f)
		f.Close()
	}, true, nil
}

// WaitLock is TryLock, trying again every so often until another gives the
// lock back, ctx is done, or it has waited for wait (ErrLockHeld). It calls
// waiting once if it has to wait.
func WaitLock(ctx context.Context, path string, wait, every time.Duration, waiting func()) (unlock func(), err error) {
	deadline := time.Now().Add(wait)
	for first := true; ; first = false {
		unlock, ok, err := TryLock(path)
		if err != nil || ok {
			return unlock, err
		}
		if first {
			waiting()
		}
		if time.Now().After(deadline) {
			return nil, ErrLockHeld
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(every):
		}
	}
}
