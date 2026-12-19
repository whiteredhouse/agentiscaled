package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Placeholders are the empty directories and files made to hold a
// missing path a run mounts over, so that it can't be made during the
// run either. The model, in every process of this package:
//
//   - A run takes a shared lock on every path it mounts, a placeholder or
//     not, and keeps it until it closes.
//   - A placeholder is removed only by whoever then takes its lock alone,
//     without waiting: the last run to close, in any process, removes it,
//     and no run's mount is taken from under it (on Linux, removing a
//     mount point detaches the mounts on it in every namespace).
//   - The registry, a directory the processes of one user share, names
//     every placeholder by its path and file identity. Each process
//     records the ones it makes, or takes over, in a journal of its own,
//     beside a lock file it holds while it lives. So any process tells a
//     placeholder from a real path, joins it, and removes it.
//   - Recover takes over the journals of processes that have ended: what
//     it can't remove yet goes into its own journal before the old one is
//     deleted. A journal is replaced whole (written aside, then renamed),
//     so an interruption leaves the old one or the new one.
//   - No lock is waited for while another run could need the registry: a
//     lock taken while a placeholder is being removed is tried again,
//     outside it, for lockWait at most.
var registry = struct {
	sync.Mutex
	// dir is the registry; empty until Recover, when only this process's
	// own placeholders are known.
	dir string
	// lock is held exclusively while this process lives; journal is the
	// file beside it.
	lock    *os.File
	journal string
	// owned are the placeholders this process recorded.
	owned map[string]fileID
}{owned: map[string]fileID{}}

// lockWait is how long a lock is tried for, while a placeholder at the
// path is being removed.
var lockWait = 2 * time.Second

// fileID tells one file from another made later at the same path.
type fileID struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

type journalEntry struct {
	Path string `json:"path"`
	fileID
}

// Recover makes dir the registry of this process's placeholders, and
// takes over the journals there of processes that have ended: it removes
// what they left that no run holds and is still as made, and records the
// rest as its own. The node calls it at start, before any run, with a
// directory every process of the user shares.
func Recover(dir string) error {
	registry.Lock()
	defer registry.Unlock()
	if registry.dir != dir {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("sandbox: placeholder registry: %w", err)
		}
		lock, err := os.CreateTemp(dir, "proc-*.lock")
		if err != nil {
			return fmt.Errorf("sandbox: placeholder registry: %w", err)
		}
		if err := flock(lock, unix.LOCK_EX|unix.LOCK_NB); err != nil {
			lock.Close()
			os.Remove(lock.Name())
			return fmt.Errorf("sandbox: placeholder registry: %w", err)
		}
		old, oldJournal := registry.lock, registry.journal
		registry.dir, registry.lock = dir, lock
		registry.journal = strings.TrimSuffix(lock.Name(), ".lock") + ".json"
		if err := writeJournal(); err != nil {
			return err
		}
		if old != nil {
			os.Remove(oldJournal)
			os.Remove(old.Name())
			old.Close()
		}
	}
	locks, _ := filepath.Glob(filepath.Join(dir, "proc-*.lock"))
	for _, name := range locks {
		if name == registry.lock.Name() {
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
		journal := strings.TrimSuffix(name, ".lock") + ".json"
		// One cut short as it was written names nothing for sure.
		entries, _ := readJournal(journal)
		for _, e := range entries {
			if !removePlaceholder(e.Path, e.fileID) {
				registry.owned[e.Path] = e.fileID // a run holds it: later
			}
		}
		// Kept first, then the old records go.
		if err := writeJournal(); err != nil {
			f.Close()
			return err
		}
		os.Remove(journal)
		os.Remove(name)
		f.Close()
	}
	return nil
}

func readJournal(name string) ([]journalEntry, error) {
	b, err := os.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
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

// writeJournal replaces this process's journal with what it owns: written
// aside, then renamed over it.
func writeJournal() error {
	if registry.journal == "" {
		return nil
	}
	entries := []journalEntry{}
	for p, id := range registry.owned {
		entries = append(entries, journalEntry{p, id})
	}
	b, _ := json.Marshal(entries)
	tmp := registry.journal + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = f.Write(b)
		if err == nil {
			err = f.Sync()
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err == nil {
		err = os.Rename(tmp, registry.journal)
	}
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("sandbox: placeholder journal: %w", err)
	}
	return nil
}

// placeholderAt says whether path is a placeholder the registry names, and
// its identity; registry held.
func placeholderAt(path string) (fileID, bool, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return fileID{}, false, nil
		}
		return fileID{}, false, err
	}
	id := fileID{uint64(st.Dev), st.Ino}
	if registry.owned[path] == id {
		return id, true, nil
	}
	if registry.dir == "" {
		return id, false, nil
	}
	journals, _ := filepath.Glob(filepath.Join(registry.dir, "proc-*.json"))
	for _, j := range journals {
		entries, _ := readJournal(j)
		for _, e := range entries {
			if e.Path == path && e.fileID == id {
				return id, true, nil
			}
		}
	}
	return id, false, nil
}

// errWouldMake is hold's answer for a missing path it may not make.
var errWouldMake = errors.New("missing")

// errBusy is lockShared's answer while a placeholder at the path is being
// removed; errGone, when the path went or changed meanwhile.
var (
	errBusy = errors.New("busy")
	errGone = errors.New("gone")
)

// lockedPath is a path a run mounts, and its shared lock.
type lockedPath struct {
	path string
	f    *os.File
}

// hold is the path to mount over to hold path, locked for the run: path
// itself if it is there, else its highest missing ancestor, made empty (a
// directory, or a file where path is the leaf and not dir) and recorded.
// A placeholder already there, any process's, counts as missing, and the
// run joins it. Where path is missing and mayMake is false, it makes
// nothing and returns errWouldMake.
func (r *Run) hold(path string, dir, mayMake bool) (string, error) {
	deadline := time.Now().Add(lockWait)
	for {
		top, err := r.tryHold(path, dir, mayMake)
		if !errors.Is(err, errBusy) && !errors.Is(err, errGone) {
			return top, err
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("sandbox: %s stayed busy for %s", path, lockWait)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *Run) tryHold(path string, dir, mayMake bool) (string, error) {
	registry.Lock()
	defer registry.Unlock()
	missing := func(q string) (bool, error) {
		_, ph, err := placeholderAt(q)
		if err != nil {
			return false, err
		}
		return ph || !exists(q), nil
	}
	gone, err := missing(path)
	if err != nil {
		return "", err
	}
	if !gone {
		return path, r.lock(path)
	}
	if !mayMake {
		return "", errWouldMake
	}
	top := path
	for parent := filepath.Dir(top); parent != top; parent = filepath.Dir(top) {
		m, err := missing(parent)
		if err != nil || !m {
			break
		}
		top = parent
	}
	if exists(top) {
		return top, r.lock(top) // a placeholder: join it
	}
	if top != path || dir {
		err = os.Mkdir(top, 0o700)
	} else {
		var f *os.File
		if f, err = os.OpenFile(top, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); err == nil {
			f.Close()
		}
	}
	if errors.Is(err, fs.ErrExist) {
		return "", errGone // made meanwhile by another process: look again
	}
	if err != nil {
		return "", err
	}
	// Locked before it is recorded: nothing removes it in between.
	if err := r.lock(top); err != nil {
		os.Remove(top)
		return "", err
	}
	id, _, err := placeholderAt(top)
	if err == nil {
		registry.owned[top] = id
		if err = writeJournal(); err != nil {
			delete(registry.owned, top)
		}
	}
	if err != nil {
		return "", err
	}
	return top, nil
}

// lock takes the run's shared lock on path, once. A path that can't be
// a placeholder (not a directory or regular file, or one this process
// can't open) needs none.
func (r *Run) lock(path string) error {
	for _, l := range r.locks {
		if l.path == path {
			return nil
		}
	}
	f, err := lockShared(path)
	if err != nil {
		return err
	}
	if f != nil {
		r.locks = append(r.locks, lockedPath{path, f})
	}
	return nil
}

// lockMounts takes the run's lock on every path it mounts, each tried
// again while busy, for lockWait at most.
func (r *Run) lockMounts(paths []string) error {
	deadline := time.Now().Add(lockWait)
	for _, p := range paths {
		for {
			registry.Lock()
			err := r.lock(p)
			registry.Unlock()
			if !errors.Is(err, errBusy) {
				if errors.Is(err, errGone) {
					return fmt.Errorf("sandbox: %s changed while the run was prepared", p)
				}
				if err != nil {
					return err
				}
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("sandbox: %s stayed busy for %s", p, lockWait)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	return nil
}

// unlock drops the run's locks, then removes each placeholder it mounted
// that no run holds now, and any other this process owns.
func (r *Run) unlock() {
	locks := r.locks
	r.locks = nil
	for _, l := range locks {
		l.f.Close()
	}
	registry.Lock()
	defer registry.Unlock()
	changed := false
	for _, l := range locks {
		if id, ph, err := placeholderAt(l.path); err == nil && ph && removePlaceholder(l.path, id) {
			if _, ok := registry.owned[l.path]; ok {
				delete(registry.owned, l.path)
				changed = true
			}
		}
	}
	for p, id := range registry.owned {
		if removePlaceholder(p, id) {
			delete(registry.owned, p)
			changed = true
		}
	}
	if changed {
		writeJournal()
	}
}

// lockShared opens path and takes a shared lock on it without waiting,
// held until the file is closed. It is nil for what can't be a
// placeholder, errBusy while one is being removed, and errGone if path
// went or changed meanwhile.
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
	if err := flock(f, unix.LOCK_SH|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errBusy
		}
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
// one to remove: removed, gone, or no longer as made (replaced, or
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
