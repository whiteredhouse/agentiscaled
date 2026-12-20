package node

import (
	"os"
	"path/filepath"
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

// durableRename renames oldpath to newpath and syncs the folders of both.
func durableRename(oldpath, newpath string) error {
	if err := fileSteps.rename(oldpath, newpath); err != nil {
		return err
	}
	if err := fileSteps.syncDir(filepath.Dir(newpath)); err != nil {
		return err
	}
	if from := filepath.Dir(oldpath); from != filepath.Dir(newpath) {
		return fileSteps.syncDir(from)
	}
	return nil
}

// durableLink links newpath to oldpath's file and syncs newpath's folder.
func durableLink(oldpath, newpath string) error {
	if err := fileSteps.link(oldpath, newpath); err != nil {
		return err
	}
	return fileSteps.syncDir(filepath.Dir(newpath))
}

// durableRemove removes path and syncs its folder, so the file can't come
// back after a crash. A file already gone is no error.
func durableRemove(path string) error {
	if err := fileSteps.remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return fileSteps.syncDir(filepath.Dir(path))
}

// durableMkdirAll makes dir and any missing parent, readable only by the
// node's user, syncing each new folder into its parent.
func durableMkdirAll(dir string) error {
	if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
		return nil
	}
	parent := filepath.Dir(dir)
	if parent != dir {
		if err := durableMkdirAll(parent); err != nil {
			return err
		}
	}
	if err := fileSteps.mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return err
	}
	return fileSteps.syncDir(parent)
}

// replaceFile puts b at path in one step, readable only by the node's
// user, and makes it last: written, synced, renamed over path, and the
// folder synced, since a renewal spends the refresh token it replaces.
func replaceFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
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

// dropTemp removes a temporary file that was never renamed into place.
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
