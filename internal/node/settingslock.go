package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The commands that change a node's settings (up, agent add, set, rename
// and remove, client connect and disconnect, reset) each read them, may
// stop to ask or sign in, and write them back, and some restart the node.
// Two at once would each write what they read, losing the other's change,
// or act on checks the other made stale. So each holds the node's
// settings lock from before it reads the settings it changes until it has
// written them and restarted the node: one waits for the other.

// settingsLockFile is the file in a node's data directory whose lock the
// commands that change its settings hold.
const settingsLockFile = "agentiscaled.lock"

// settingsLockWait is how long a command waits for another to finish
// changing the node's settings, and settingsLockEvery how often it tries.
var (
	settingsLockWait  = 2 * time.Minute
	settingsLockEvery = 100 * time.Millisecond
)

// errSettingsLocked is what tryLockFile says when another holds the lock.
var errSettingsLocked = errors.New("locked")

// lockSettings takes the settings lock of the node in dataDir, waiting for
// a command that holds it, and says so on out once. unlock gives it back.
// With create, as for `up`, which sets a node up, a data directory that
// does not exist yet is made, so that two first `up`s take turns too;
// without, one that does not exist has no settings to change, and is left
// so.
func lockSettings(ctx context.Context, dataDir string, out io.Writer, create bool) (unlock func(), err error) {
	if create {
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return nil, err
		}
	} else if _, err := os.Stat(dataDir); errors.Is(err, os.ErrNotExist) {
		return func() {}, nil
	}
	path := filepath.Join(dataDir, settingsLockFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open the settings lock: %w", err)
	}
	deadline := time.Now().Add(settingsLockWait)
	said := false
	for {
		err := tryLockFile(f)
		if err == nil {
			return func() {
				unlockFile(f)
				f.Close()
			}, nil
		}
		if !errors.Is(err, errSettingsLocked) {
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		if !said && out != nil {
			fmt.Fprintln(out, "Waiting for another agentiscaled command that is changing this node's settings to finish…")
			said = true
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("another agentiscaled command has been changing this node's settings for %s; run this one again once it has finished", settingsLockWait)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(settingsLockEvery):
		}
	}
}

// tryLockSettings takes the settings lock of the node in dataDir if no
// command holds it, without waiting; ok is false when one does.
func tryLockSettings(dataDir string) (unlock func(), ok bool, err error) {
	path := filepath.Join(dataDir, settingsLockFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("open the settings lock: %w", err)
	}
	if err := tryLockFile(f); err != nil {
		f.Close()
		if errors.Is(err, errSettingsLocked) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() {
		unlockFile(f)
		f.Close()
	}, true, nil
}

// once gives back unlock that gives the lock back the first time it is
// called and does nothing after, for a command that gives its lock up
// before it returns (agentEdit.unlock).
func once(unlock func()) func() {
	var o sync.Once
	return func() { o.Do(unlock) }
}
