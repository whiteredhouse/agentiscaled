package node

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// The node's changes to the files whose older contents must never come
// back, the agent's sign-in (the profile's auth.json, the owner's new
// sign-in beside it, the Claude token) and what the node keeps of its own
// state (the settings, which hold each agent's isolation level, the
// agents' definitions and drains, the node API token), go only through
// the steps below, so that a crash at any point
// leaves files the node reads correctly when it starts again (rule I7):
// each change to a folder's entries (a rename, a link, a removal, a new
// folder) is synced into that folder before the step that relies on it,
// and a file's bytes are synced before it is renamed into place.
// TestStateFilesChangeOnlyDurably checks both.

// fileSteps are the operating system's calls under the steps; tests
// record them.
var fileSteps = struct {
	rename  func(oldpath, newpath string) error
	link    func(oldpath, newpath string) error
	remove  func(path string) error
	mkdir   func(path string, perm os.FileMode) error
	syncDir func(dir string) error
}{os.Rename, os.Link, os.Remove, os.Mkdir, syncDirOS}

// Each step either happens whole or, when any part of it fails, its
// folder sync included, is undone before it returns the error, so a caller
// that sees an error finds the files as they were (rule I7). A step that
// replaces or removes a file first keeps the old file under a hidden name
// beside it (keepAside), which it drops once the step has lasted; one left
// by a crash is never read.

// durableRename renames oldpath to newpath and syncs the folders of both.
func durableRename(oldpath, newpath string) error {
	kept, err := keepAside(newpath)
	if err != nil {
		return err
	}
	defer dropTemp(kept)
	if err := fileSteps.rename(oldpath, newpath); err != nil {
		return err
	}
	err = fileSteps.syncDir(filepath.Dir(newpath))
	if from := filepath.Dir(oldpath); err == nil && from != filepath.Dir(newpath) {
		err = fileSteps.syncDir(from)
	}
	if err != nil {
		return errors.Join(err, undo(func() error {
			if err := fileSteps.rename(newpath, oldpath); err != nil {
				return err
			}
			if kept != "" {
				return fileSteps.rename(kept, newpath)
			}
			return nil
		}))
	}
	return nil
}

// durableLink links newpath to oldpath's file and syncs newpath's folder.
func durableLink(oldpath, newpath string) error {
	if err := fileSteps.link(oldpath, newpath); err != nil {
		return err
	}
	if err := fileSteps.syncDir(filepath.Dir(newpath)); err != nil {
		return errors.Join(err, undo(func() error { return fileSteps.remove(newpath) }))
	}
	return nil
}

// durableRemove removes path and syncs its folder, so the file can't come
// back after a crash. A file already gone is no error.
func durableRemove(path string) error {
	kept, err := keepAside(path)
	if err != nil || kept == "" {
		return err
	}
	defer dropTemp(kept)
	if err := fileSteps.remove(path); err != nil {
		return err
	}
	if err := fileSteps.syncDir(filepath.Dir(path)); err != nil {
		return errors.Join(err, undo(func() error { return fileSteps.rename(kept, path) }))
	}
	return nil
}

// durableMkdirAll makes dir and any missing parent, readable only by the
// node's user, syncing each new folder into its parent; when one fails,
// the folders it made go again.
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
		return errors.Join(err, undo(func() error { return removeFolders(made) }))
	}
	return nil
}

// makeFolders is durableMkdirAll, giving the folders it made, parents
// first.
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
		err := fileSteps.mkdir(d, 0o700)
		if os.IsExist(err) {
			continue
		}
		if err == nil {
			made = append(made, d)
			err = fileSteps.syncDir(filepath.Dir(d))
		}
		if err != nil {
			return nil, errors.Join(err, undo(func() error { return removeFolders(made) }))
		}
	}
	return made, nil
}

// removeFolders removes the folders made, children first.
func removeFolders(made []string) error {
	var errs []error
	for i := len(made) - 1; i >= 0; i-- {
		errs = append(errs, fileSteps.remove(made[i]))
	}
	return errors.Join(errs...)
}

// keepAside links the file at path to a new hidden name beside it and
// gives that name, or "" when there is no file at path.
func keepAside(path string) (string, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	for {
		b := make([]byte, 8)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		name := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+keptMark+hex.EncodeToString(b))
		err := os.Link(path, name)
		if !errors.Is(err, os.ErrExist) {
			if err != nil {
				return "", fmt.Errorf("keep %s aside: %w", path, err)
			}
			return name, nil
		}
	}
}

// undo takes a failed step back; its own failure joins the step's error.
func undo(back func() error) error {
	if err := back(); err != nil {
		return fmt.Errorf("and taking the change back failed: %w", err)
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
	// A temporary file left by a crash is never read: it needs no sync.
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

// dropTemp removes a temporary or kept-aside file, which is never read, so
// it needs no sync; "" is none.
func dropTemp(path string) {
	if path != "" {
		os.Remove(path)
	}
}

// syncDirOS makes the last changes to dir's entries last.
func syncDirOS(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// newMark and keptMark name the files the steps make beside the ones they
// change: a file being written, and an old one kept aside.
const (
	newMark  = ".agentiscale-new-"
	keptMark = ".agentiscale-kept-"
)

// leftoverAge is how old a file a step made must be before the node takes
// it for one a crash left, so that it never drops one a command is still
// writing.
const leftoverAge = 10 * time.Minute

// dropLeftovers removes the files that durable steps made and a crash
// left, in the folders they write: such a file is never read, but may hold
// an old sign-in. Only the node that has just taken the data directory
// calls it.
func dropLeftovers(dataDir string) {
	agents := filepath.Join(dataDir, "agents", "*")
	for _, dir := range []string{dataDir, agents, filepath.Join(agents, "profile"), filepath.Join(agents, "sign-in")} {
		for _, mark := range []string{newMark, keptMark} {
			names, _ := filepath.Glob(filepath.Join(dir, ".*"+mark+"*"))
			for _, name := range names {
				if fi, err := os.Lstat(name); err == nil && fi.Mode().IsRegular() && time.Since(fi.ModTime()) > leftoverAge {
					os.Remove(name)
				}
			}
		}
	}
}
