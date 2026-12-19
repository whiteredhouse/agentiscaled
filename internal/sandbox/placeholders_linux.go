package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// placeholders are the empty directories and files this process made to
// hold a missing path, with how many prepared runs hold each.
//
// Every run that mounts over a path, a placeholder or not, keeps a
// shared lock on it until it closes, in any process. A placeholder is
// removed only by the one that can then take the lock alone, so no run's
// mount is taken from under it: on Linux, removing a mount point detaches
// the mounts on it in every other namespace. The locks go with a process
// that dies, and the journal Recover reads names what a dead one left, so
// the next start removes it.
var placeholders = struct {
	sync.Mutex
	held map[string]*placeholder
	// journal is this process's own record of its placeholders, locked
	// while the process lives.
	journal     string
	journalLock *os.File
}{held: map[string]*placeholder{}}

type placeholder struct {
	runs int
	lock *os.File
	id   fileID
}

// fileID tells one file from another made later at the same path.
type fileID struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

type journalEntry struct {
	Path string `json:"path"`
	fileID
}

// heldPlaceholder says whether path is a placeholder a run of this
// process holds: to the runs, a path that isn't there.
func heldPlaceholder(path string) bool {
	placeholders.Lock()
	defer placeholders.Unlock()
	return placeholders.held[path] != nil
}

// Recover makes dir the place this process records its placeholders,
// and removes those that processes which recorded them there left when
// they ended without closing their runs, where they are still as made
// and no run holds them. Each process records into a file of its own,
// locked while it lives, so a recovery reads only the records of a
// process that has ended. The node calls it at start, before any run.
func Recover(dir string) error {
	placeholders.Lock()
	defer placeholders.Unlock()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("sandbox: placeholder journal: %w", err)
	}
	own, err := os.CreateTemp(dir, "placeholders-*.json")
	if err != nil {
		return fmt.Errorf("sandbox: placeholder journal: %w", err)
	}
	if err := flock(own, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		own.Close()
		os.Remove(own.Name())
		return fmt.Errorf("sandbox: placeholder journal: %w", err)
	}
	// What this process recorded so far moves with it.
	carried, err := readJournal()
	if err != nil {
		carried = nil
	}
	if placeholders.journalLock != nil {
		os.Remove(placeholders.journal)
		placeholders.journalLock.Close()
	}
	placeholders.journal, placeholders.journalLock = own.Name(), own
	others, _ := filepath.Glob(filepath.Join(dir, "placeholders-*.json"))
	for _, name := range others {
		if name == own.Name() {
			continue
		}
		f, err := os.Open(name)
		if err != nil {
			continue
		}
		if flock(f, unix.LOCK_EX|unix.LOCK_NB) != nil {
			f.Close()
			continue // its process lives
		}
		// One cut short as its process ended names nothing for sure.
		entries, _ := readJournalFile(name)
		for _, e := range entries {
			if placeholders.held[e.Path] != nil || !removePlaceholder(e.Path, e.fileID) {
				carried = append(carried, e) // a run still holds it: try again later
			}
		}
		os.Remove(name)
		f.Close()
	}
	return writeJournal(carried)
}

func readJournal() ([]journalEntry, error) {
	if placeholders.journal == "" {
		return nil, nil
	}
	return readJournalFile(placeholders.journal)
}

func readJournalFile(name string) ([]journalEntry, error) {
	b, err := os.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) || len(b) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("sandbox: placeholder journal: %w", err)
	}
	var entries []journalEntry
	if err := json.Unmarshal(b, &entries); err != nil {
		return nil, fmt.Errorf("sandbox: placeholder journal %s: %w", name, err)
	}
	return entries, nil
}

// writeJournal rewrites this process's journal in place: its lock is on
// that file.
func writeJournal(entries []journalEntry) error {
	f := placeholders.journalLock
	if f == nil {
		return nil
	}
	if entries == nil {
		entries = []journalEntry{}
	}
	b, _ := json.Marshal(entries)
	if err := f.Truncate(0); err != nil {
		return fmt.Errorf("sandbox: placeholder journal: %w", err)
	}
	if _, err := f.WriteAt(b, 0); err != nil {
		return fmt.Errorf("sandbox: placeholder journal: %w", err)
	}
	return nil
}

// record adds or drops path in the journal.
func record(path string, id fileID, add bool) error {
	entries, err := readJournal()
	if err != nil {
		return err
	}
	var out []journalEntry
	for _, e := range entries {
		if e.Path != path {
			out = append(out, e)
		}
	}
	if add {
		out = append(out, journalEntry{path, id})
	}
	return writeJournal(out)
}

// errWouldMake is hold's answer for a missing path it may not make.
var errWouldMake = errors.New("missing")

// errGone is lockShared's answer for a path removed while it waited.
var errGone = errors.New("gone")

// hold is the path to mount over to hold path, which the run then holds
// until Close: path itself if it is there, else its highest missing
// ancestor, made empty (a directory, or a file where path is the leaf and
// not dir). Another run's placeholder in this process counts as missing,
// so both runs hold the same one; one another process made is there, and
// the run's lock on it keeps that process from removing it. Where path is
// missing and mayMake is false, it makes nothing and returns
// errWouldMake. Whether path is there and taking the hold are one step,
// under the lock every run of this process takes.
func (r *Run) hold(path string, dir, mayMake bool) (string, error) {
	placeholders.Lock()
	defer placeholders.Unlock()
	there := func(q string) (bool, error) {
		ok, err := present(q)
		return ok && placeholders.held[q] == nil, err
	}
	for attempt := 0; attempt < 5; attempt++ {
		switch ok, err := there(path); {
		case err != nil:
			return "", err
		case ok:
			f, err := lockShared(path)
			if errors.Is(err, errGone) {
				continue
			}
			if err != nil {
				return "", err
			}
			if f != nil {
				r.cleanup = append(r.cleanup, func() { f.Close() })
			}
			return path, nil
		case !mayMake:
			return "", errWouldMake
		}
		missing := func(q string) bool { ok, err := there(q); return !ok && err == nil }
		top := path
		for missing(filepath.Dir(top)) && filepath.Dir(top) != top {
			top = filepath.Dir(top)
		}
		if ph := placeholders.held[top]; ph != nil {
			ph.runs++
			r.cleanup = append(r.cleanup, func() { release(top) })
			return top, nil
		}
		var err error
		if top != path || dir {
			err = os.Mkdir(top, 0o700)
		} else {
			var f *os.File
			if f, err = os.OpenFile(top, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); err == nil {
				f.Close()
			}
		}
		if errors.Is(err, fs.ErrExist) {
			continue // made meanwhile by another process: there now
		}
		if err != nil {
			return "", err
		}
		f, err := lockShared(top)
		if err == nil && f == nil {
			err = errors.New("not a directory or file")
		}
		if err != nil {
			os.Remove(top)
			return "", fmt.Errorf("sandbox: lock on placeholder %s: %w", top, err)
		}
		id, _ := idOf(f)
		if err := record(top, id, true); err != nil {
			f.Close()
			os.Remove(top)
			return "", err
		}
		placeholders.held[top] = &placeholder{runs: 1, lock: f, id: id}
		r.cleanup = append(r.cleanup, func() { release(top) })
		return top, nil
	}
	return "", fmt.Errorf("sandbox: %s keeps changing", path)
}

// release drops one run's hold on a placeholder this process made, and
// removes it after the last, unless a run of another process holds it
// too. Then the journal keeps it, for a later Recover.
func release(top string) {
	placeholders.Lock()
	defer placeholders.Unlock()
	ph := placeholders.held[top]
	if ph.runs--; ph.runs > 0 {
		return
	}
	delete(placeholders.held, top)
	ph.lock.Close()
	if removePlaceholder(top, ph.id) {
		record(top, ph.id, false)
	}
}

// lockShared opens path and takes a shared lock on it, held until the file
// is closed. It is nil for what can't be a placeholder (not a directory
// or regular file, or one this process can't open), and errGone if path
// was removed or replaced while it waited.
func lockShared(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errGone
	}
	if err != nil {
		return nil, nil
	}
	fi, err := f.Stat()
	if err != nil || !(fi.IsDir() || fi.Mode().IsRegular()) {
		f.Close()
		return nil, nil
	}
	if err := flock(f, unix.LOCK_SH); err != nil {
		f.Close()
		return nil, err
	}
	if !samePath(f, path) {
		f.Close()
		return nil, errGone
	}
	return f, nil
}

// removePlaceholder removes the placeholder at path, made as id, if no
// run holds it and it is still empty. It says whether path is no longer
// one to remove: removed, gone, or no longer the one made (replaced, or
// something put in it).
func removePlaceholder(path string, id fileID) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP)
	}
	defer f.Close()
	if got, err := idOf(f); err != nil || got != id {
		return true
	}
	if err := flock(f, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return false // a run holds it
	}
	if !samePath(f, path) {
		return true
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	if fi.IsDir() || fi.Size() == 0 {
		os.Remove(path) // fails, as it should, on a directory with something in it
	}
	return true
}

func flock(f *os.File, how int) error {
	for {
		err := unix.Flock(int(f.Fd()), how)
		if err != unix.EINTR {
			return err
		}
	}
}

func idOf(f *os.File) (fileID, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return fileID{}, err
	}
	return fileID{uint64(st.Dev), st.Ino}, nil
}

// samePath says whether path still names the file f has open.
func samePath(f *os.File, path string) bool {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return false
	}
	id, err := idOf(f)
	return err == nil && id == fileID{uint64(st.Dev), st.Ino}
}
