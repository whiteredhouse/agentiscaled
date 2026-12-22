package node

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"
)

// The node's changes to the files whose older contents must never come
// back, the agent's sign-in (the profile's auth.json, the owner's new
// sign-in beside it, the Claude token) and what the node keeps of its own
// state (the settings, which hold each agent's isolation level, the
// agents' definitions and drains, the node API token), go only through
// the steps below (rule I7):
//
//   - A file's bytes are synced before it is renamed into place, and each
//     change to a folder's entries (a rename, a link, a removal, a new
//     folder) is synced into that folder before the next step, so a crash
//     at any point leaves files the node reads correctly when it starts
//     again.
//   - A step that fails before it changes anything reports the error and
//     has changed nothing.
//   - A sync that fails after its change stops the process (syncFailed),
//     as a crash would: what the disk then holds is unknown, and no undo
//     written to that disk could be trusted to last either. The node
//     starts again from what the disk holds, so the agents it runs never
//     differ from the settings it reads, and nothing runs on a change the
//     disk may not have kept. Databases do the same on a failed fsync.
//
// TestStateFilesChangeOnlyDurably and TestStateWritesFailWhole check them.

// fileSteps are the operating system's calls under the steps; tests
// record them.
var fileSteps = struct {
	rename  func(oldpath, newpath string) error
	link    func(oldpath, newpath string) error
	remove  func(path string) error
	mkdir   func(path string, perm os.FileMode) error
	syncDir func(dir string) error
}{os.Rename, os.Link, os.Remove, os.Mkdir, syncDirOS}

// syncFailed stops the process after a sync that failed, or when a node
// can't put its settings back after a change of its agents that failed
// (inPlace.takeBack); tests replace it.
var syncFailed = func(err error) {
	log.Fatalf("agentiscaled: stopping: the disk failed to keep a change (%v); the next start reads what it holds", err)
}

// synced syncs dir after a change made in it, and stops the process when
// that fails (rule I7).
func synced(dir string) {
	if err := fileSteps.syncDir(dir); err != nil {
		syncFailed(fmt.Errorf("sync %s: %w", dir, err))
	}
}

// durableRename renames oldpath to newpath and syncs the folders of both.
func durableRename(oldpath, newpath string) error {
	if err := fileSteps.rename(oldpath, newpath); err != nil {
		return err
	}
	synced(filepath.Dir(newpath))
	if from := filepath.Dir(oldpath); from != filepath.Dir(newpath) {
		synced(from)
	}
	return nil
}

// durableLink links newpath to oldpath's file and syncs newpath's folder.
func durableLink(oldpath, newpath string) error {
	if err := fileSteps.link(oldpath, newpath); err != nil {
		return err
	}
	synced(filepath.Dir(newpath))
	return nil
}

// durableRemove removes path and syncs its folder, so the file can't come
// back after a crash. A file already gone is no error.
func durableRemove(path string) error {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := fileSteps.remove(path); err != nil {
		return err
	}
	synced(filepath.Dir(path))
	return nil
}

// durableMkdirAll makes dir and any missing parent, readable only by the
// node's user, syncing each new folder into its parent.
func durableMkdirAll(dir string) error {
	_, err := makeFolders(dir)
	return err
}

// replaceFileMaking is replaceFile into a folder it makes where missing;
// when the write fails, the folders it made go again.
func replaceFileMaking(path string, b []byte) error {
	made, err := makeFolders(filepath.Dir(path))
	if err != nil {
		return err
	}
	if err := replaceFile(path, b); err != nil {
		return errors.Join(err, removeFolders(made))
	}
	return nil
}

// makeFolders is durableMkdirAll, giving the folders it made, parents
// first; when one fails, those it made go again.
func makeFolders(dir string) ([]string, error) {
	var missing []string
	for d := dir; ; d = filepath.Dir(d) {
		if fi, err := os.Stat(d); err == nil {
			if !fi.IsDir() {
				return nil, fmt.Errorf("%s is not a folder", d)
			}
			break
		}
		missing = append(missing, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	var made []string
	for i := len(missing) - 1; i >= 0; i-- {
		d := missing[i]
		if err := fileSteps.mkdir(d, 0o700); err != nil {
			if os.IsExist(err) {
				continue
			}
			return nil, errors.Join(err, removeFolders(made))
		}
		made = append(made, d)
		synced(filepath.Dir(d))
	}
	return made, nil
}

// removeFolders removes the folders made, children first, each synced
// out of its parent.
func removeFolders(made []string) error {
	for i := len(made) - 1; i >= 0; i-- {
		if err := durableRemove(made[i]); err != nil {
			return fmt.Errorf("remove the folder it made: %w", err)
		}
	}
	return nil
}

// replaceFile puts b at path in one step, readable only by the node's
// user, and makes it last: written, synced, renamed over path, and the
// folder synced, since a renewal spends the refresh token it replaces.
func replaceFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+newMark+"*")
	if err != nil {
		return err
	}
	// A file being written that a crash left is never read: it needs no
	// sync, and the node drops it when it starts (dropLeftovers).
	defer dropTemp(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return durableRename(f.Name(), path)
}

// dropTemp removes a file being written that was never renamed into place.
func dropTemp(path string) { os.Remove(path) }

// syncDirOS makes the last changes to dir's entries last.
func syncDirOS(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// newMark names the files replaceFile writes before it renames them into
// place.
const newMark = ".agentiscale-new-"

// leftoverAge is how long since a file being written last changed before
// the node takes it for one a crash left, so that it never drops one a
// command is still writing: each write of such a file changes its time.
const leftoverAge = 10 * time.Minute

// dropLeftovers removes the files being written that a crash left, in the
// folders the steps write: such a file is never read, but may hold an old
// sign-in. Only the node that has just taken the data directory calls it.
func dropLeftovers(dataDir string) {
	agents := filepath.Join(dataDir, "agents", "*")
	for _, dir := range []string{dataDir, agents, filepath.Join(agents, "profile"), filepath.Join(agents, "sign-in")} {
		names, _ := filepath.Glob(filepath.Join(dir, ".*"+newMark+"*"))
		for _, name := range names {
			if fi, err := os.Lstat(name); err == nil && fi.Mode().IsRegular() && time.Since(fi.ModTime()) > leftoverAge {
				os.Remove(name)
			}
		}
	}
}
