package sandbox

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// Placeholders are the empty directories and files made to hold a
// missing path a run mounts over, so that it can't be made during the
// run either. Only the sandbox's owner (owner_unix.go), the node, makes
// them, and it keeps to one lifecycle:
//
// Counting. Each placeholder counts the runs that mount it, as a denied
// or protected path, or as any other path a run mounts (read-only,
// writable or pinned). A run leaves the counts only once each of its
// sandboxes is seen to stop (sandboxes_linux.go); a run that isn't keeps
// its counts. A placeholder is removed only when nobody counts it, and
// only while it is still as made: empty, and the same file.
//
// Recording. The owner's journal, journal.json in its directory,
// records each placeholder it makes: the path it holds, the temporary name
// it is made under and, once made, its file identity. The journal is
// replaced whole (written aside, then renamed), so it is the old one or
// the new one. Making one at P, and what is on disk if the process dies
// right after each step:
//
//  1. record P and a temporary name T beside it: a record of nothing yet.
//  2. make T: T, recorded by its name, which only this record uses.
//  3. record T's identity: T, recorded by name and identity.
//  4. rename T to P, never over anything: P, recorded by identity.
//
// A failed step undoes the ones before it. Its record goes only once
// nothing it names is left as made; else it stays, for a later close or
// start.
//
// Recovering. Recover, at the owner's start, first stops the sandboxes
// the journal records (sandboxes_linux.go). Once none runs, it removes
// what each placeholder record names that is still as made, and keeps
// the record of any it can't, for the next close or start; while one may
// still run, it removes nothing and holds every recorded placeholder. A
// record whose file is gone, replaced or has something in it names no
// placeholder any more and goes.
var placeholders = map[string]*placeholder{} // by temporary name; owner held

type placeholder struct {
	rec  record
	runs int
}

// fileID tells one file from another made later at the same path.
type fileID struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

// record is one placeholder the journal names.
type record struct {
	// Path is where it holds; Temp, the name it is made under.
	Path string `json:"path"`
	Temp string `json:"temp"`
	// ID is its identity, once made.
	ID *fileID `json:"id,omitempty"`
}

// Recover makes this process the sandbox's owner, with its state in dir,
// and removes the placeholders an earlier owner there left when it ended
// without closing its runs. Only the owner prepares runs. The node calls
// it at start, before any run.
func Recover(dir string) error {
	owner.Lock()
	defer owner.Unlock()
	if owner.lock != nil && owner.dir == dir {
		return nil
	}
	for _, ph := range placeholders {
		if ph.runs > 0 {
			return fmt.Errorf("sandbox: runs still hold placeholders recorded in %s", owner.dir)
		}
	}
	if len(running) > 0 {
		return fmt.Errorf("sandbox: sandboxes recorded in %s may still run", owner.dir)
	}
	if err := claim(dir); err != nil {
		return err
	}
	clear(placeholders)
	j, err := readJournal(journalPath())
	if err != nil {
		// What is on the host is unknown: no run until it is readable.
		owner.lock.Close()
		owner.dir, owner.lock = "", nil
		return err
	}
	deadline := time.Now().Add(sys.stopWait)
	for _, p := range j.Sandboxes {
		if !sys.recordedGone(p, deadline) {
			running[p] = true
		}
	}
	for _, rec := range j.Placeholders {
		switch {
		case len(running) > 0:
			// A sandbox that may mount it still runs: held, for a
			// later start.
			placeholders[rec.Temp] = &placeholder{rec: rec, runs: 1}
		case settle(rec) != settled:
			placeholders[rec.Temp] = &placeholder{rec: rec}
		}
	}
	if err := writeJournal(); err != nil {
		// What it found isn't recorded: no run until it can be.
		clear(placeholders)
		clear(running)
		owner.lock.Close()
		owner.dir, owner.lock = "", nil
		return err
	}
	return nil
}

func journalPath() string { return filepath.Join(owner.dir, "journal.json") }

// journal is what the owner records in its directory.
type journal struct {
	Placeholders []record  `json:"placeholders"`
	Sandboxes    []process `json:"sandboxes"`
}

func readJournal(name string) (journal, error) {
	var j journal
	b, err := os.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return j, nil
	}
	if err != nil {
		return j, fmt.Errorf("sandbox: journal: %w", err)
	}
	if err := json.Unmarshal(b, &j); err != nil {
		return j, fmt.Errorf("sandbox: journal %s: %w", name, err)
	}
	return j, nil
}

// writeJournal replaces the journal with the placeholders and sandboxes
// recorded: written aside, then renamed over it; owner held.
func writeJournal() error {
	if owner.lock == nil {
		return errNotOwner
	}
	j := journal{Placeholders: []record{}, Sandboxes: []process{}}
	for _, ph := range placeholders {
		j.Placeholders = append(j.Placeholders, ph.rec)
	}
	for p := range running {
		j.Sandboxes = append(j.Sandboxes, p)
	}
	b, _ := json.Marshal(j)
	name := journalPath()
	tmp := name + ".tmp"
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
		err = os.Rename(tmp, name)
	}
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("sandbox: journal: %w", err)
	}
	// The rename is durable only once the directory is: until then a
	// crash of the machine could bring back the journal before it, which
	// may lack the record of a placeholder made next.
	if err := sys.syncDir(filepath.Dir(name)); err != nil {
		return fmt.Errorf("sandbox: journal: %w", err)
	}
	return nil
}

// fsyncDir makes the entries of directory dir durable. A file system
// that can't sync a directory (EINVAL) gives no more than its writes.
func fsyncDir(dir string) error {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.Fsync(fd); err != nil && !errors.Is(err, unix.EINVAL) {
		return err
	}
	return nil
}

// placeholderAt is the placeholder at path, if one is; owner held.
func placeholderAt(path string) (*placeholder, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, nil
		}
		return nil, err
	}
	id := fileID{uint64(st.Dev), st.Ino}
	for _, ph := range placeholders {
		if ph.rec.Path == path && ph.rec.ID != nil && *ph.rec.ID == id {
			return ph, nil
		}
	}
	return nil, nil
}

// errWouldMake is hold's answer for a missing path it may not make.
var errWouldMake = errors.New("missing")

// hold is the path to mount over to hold path, counted for the run: path
// itself if it is there, else its highest missing ancestor, made empty (a
// directory, or a file where path is the leaf and not dir). A
// placeholder counts as missing, so runs share one. Where path is missing
// and mayMake is false, it makes nothing and returns errWouldMake.
func (r *Run) hold(path string, dir, mayMake bool) (string, error) {
	owner.Lock()
	defer owner.Unlock()
	if owner.lock == nil {
		return "", errNotOwner
	}
	missing := func(q string) (bool, error) {
		ph, err := placeholderAt(q)
		if err != nil {
			return false, err
		}
		return ph != nil || !exists(q), nil
	}
	gone, err := missing(path)
	if err != nil {
		return "", err
	}
	if !gone {
		return path, nil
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
	ph, err := placeholderAt(top)
	if err != nil {
		return "", err
	}
	if ph == nil {
		if ph, err = makePlaceholder(top, top != path || dir); err != nil {
			return "", err
		}
	}
	r.count(ph)
	return top, nil
}

// count adds the run to the placeholder's runs, once; owner held.
func (r *Run) count(ph *placeholder) {
	for _, have := range r.placeholders {
		if have == ph {
			return
		}
	}
	ph.runs++
	r.placeholders = append(r.placeholders, ph)
}

// countMounts counts the run in every placeholder among the paths it
// mounts.
func (r *Run) countMounts(paths []string) error {
	owner.Lock()
	defer owner.Unlock()
	for _, p := range paths {
		ph, err := placeholderAt(p)
		if err != nil {
			return err
		}
		if ph != nil {
			r.count(ph)
		}
	}
	return nil
}

// makePlaceholder makes an empty directory (or file) at top in the steps
// above; owner held.
func makePlaceholder(top string, dir bool) (*placeholder, error) {
	b := make([]byte, 8)
	rand.Read(b)
	ph := &placeholder{rec: record{Path: top, Temp: filepath.Join(filepath.Dir(top), ".agentiscale-placeholder-"+hex.EncodeToString(b))}}
	undo := func(err error) (*placeholder, error) {
		if settle(ph.rec) == settled {
			delete(placeholders, ph.rec.Temp)
			writeJournal() // else the record stays, naming nothing
		} // else it stays, for a later close or start
		return nil, err
	}
	placeholders[ph.rec.Temp] = ph
	if err := writeJournal(); err != nil {
		delete(placeholders, ph.rec.Temp)
		return nil, err
	}
	step("create-recorded")
	var err error
	if dir {
		err = os.Mkdir(ph.rec.Temp, 0o700)
	} else {
		var f *os.File
		if f, err = os.OpenFile(ph.rec.Temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); err == nil {
			err = f.Close()
		}
	}
	if err != nil {
		return undo(err)
	}
	step("create-made")
	var st unix.Stat_t
	if err := unix.Lstat(ph.rec.Temp, &st); err != nil {
		return undo(err)
	}
	ph.rec.ID = &fileID{uint64(st.Dev), st.Ino}
	if err := writeJournal(); err != nil {
		return undo(err)
	}
	step("create-identified")
	if err := renameNoReplace(ph.rec.Temp, top); err != nil {
		return undo(fmt.Errorf("sandbox: placeholder for %s: %w", top, err))
	}
	step("create-renamed")
	return ph, nil
}

// renameNoReplace renames from to to, failing rather than replace
// anything there. A file system that can't refuse to replace in the
// rename itself gets no placeholder: a check before a plain rename would
// leave a moment in which something made at to is replaced.
func renameNoReplace(from, to string) error {
	err := sys.renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		return fmt.Errorf("the file system can't rename without replacing (%w): no placeholder can be made there", err)
	}
	return err
}

// release takes the run out of its placeholders' counts where each of
// its sandboxes is seen to stop (stopped), and then removes each
// placeholder nobody counts, any other recorded one left over included.
// A run whose sandboxes may still run keeps its counts.
func (r *Run) release(stopped bool) {
	owner.Lock()
	defer owner.Unlock()
	held := r.placeholders
	r.placeholders = nil
	if !stopped {
		return // counted and recorded, for a later start
	}
	for _, ph := range held {
		ph.runs--
	}
	changed := false
	for t, ph := range placeholders {
		if ph.runs == 0 && settle(ph.rec) == settled {
			delete(placeholders, t)
			changed = true
		}
	}
	if changed {
		writeJournal() // else the records stay, for a later close or start
	}
}

// outcome is what settling a record came to.
type outcome int

const (
	settled outcome = iota // removed, or no placeholder any more: the record goes
	failed                 // it couldn't be looked at or removed
)

// settle removes what rec names, at its temporary name and at its path,
// where it is still as made.
func settle(rec record) outcome {
	o := remove(rec.Temp, rec.ID)
	if rec.ID != nil {
		if p := remove(rec.Path, rec.ID); p > o {
			o = p
		}
	}
	return o
}

// remove removes the placeholder at path if it is still as made: as id,
// or, at a temporary name only a record uses, without one. Whatever it
// finds there, it settles only once the directory holding path is
// durable: a removal, its own or an earlier try's whose sync failed,
// could else come back after a crash of the machine, with no record
// naming it.
func remove(path string, id *fileID) outcome {
	if removeAt(path, id) == failed || syncParent(path) != nil {
		return failed
	}
	return settled
}

// removeAt is remove without the sync.
func removeAt(path string, id *fileID) outcome {
	var st unix.Stat_t
	err := unix.Lstat(path, &st)
	if errors.Is(err, unix.ENOENT) {
		return settled
	}
	if err != nil {
		return failed
	}
	if id != nil && *id != (fileID{uint64(st.Dev), st.Ino}) {
		return settled // another file now
	}
	if sys.removing != nil {
		sys.removing(path)
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		err = sys.rmdir(path)
		if errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST) {
			return settled // something put in it: no placeholder any more
		}
	case unix.S_IFREG:
		if st.Size != 0 {
			return settled
		}
		err = unix.Unlink(path)
	default:
		return settled
	}
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return failed
	}
	return settled
}

// syncParent syncs the nearest directory above path that is there: where
// the parent is gone too, syncing what held it makes that removal, and
// so the ones inside it, durable.
func syncParent(path string) error {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		err := sys.syncDir(dir)
		if !errors.Is(err, unix.ENOENT) || dir == "/" {
			return err
		}
	}
}
