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

	"golang.org/x/sys/unix"
)

// Placeholders are the empty directories and files made to hold a
// missing path a run mounts over, so that it can't be made during the
// run either. Only the sandbox's owner (owner_unix.go), the node, makes
// them, and it keeps to one lifecycle:
//
// Counting. Each placeholder counts the runs that mount it, as a denied
// or protected path, or as any other path a run mounts (read-only,
// writable or pinned). It is removed only when the count is back to zero
// and every run that mounted it has stopped (Run.Close), and only while
// it is still as made: empty, and the same file.
//
// Recording. The owner's journal, placeholders.json in its directory,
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
// A failed step undoes the ones before it; what it can't undo, the record
// still names.
//
// Recovering. Recover, at the owner's start, removes what each record
// names that is still as made, and keeps the record of any it can't, for
// the next close or start. A record whose file is gone, replaced or has
// something in it names no placeholder any more and goes.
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

// stepHook, for tests, is called at each step of the lifecycle above.
var stepHook func(step string)

func step(name string) {
	if stepHook != nil {
		stepHook(name)
	}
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
	if err := claim(dir); err != nil {
		return err
	}
	clear(placeholders)
	recs, err := readJournal(journalPath())
	if err != nil {
		// What is on the host is unknown: no run until it is readable.
		owner.lock.Close()
		owner.dir, owner.lock = "", nil
		return err
	}
	for _, rec := range recs {
		if settle(rec) != settled {
			placeholders[rec.Temp] = &placeholder{rec: rec}
		}
	}
	return writeJournal()
}

func journalPath() string { return filepath.Join(owner.dir, "placeholders.json") }

func readJournal(name string) ([]record, error) {
	b, err := os.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("sandbox: placeholder journal: %w", err)
	}
	var recs []record
	if err := json.Unmarshal(b, &recs); err != nil {
		return nil, fmt.Errorf("sandbox: placeholder journal %s: %w", name, err)
	}
	return recs, nil
}

// writeJournal replaces the journal with the placeholders recorded:
// written aside, then renamed over it; owner held.
func writeJournal() error {
	recs := []record{}
	for _, ph := range placeholders {
		recs = append(recs, ph.rec)
	}
	b, _ := json.Marshal(recs)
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
		return fmt.Errorf("sandbox: placeholder journal: %w", err)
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
		os.Remove(ph.rec.Temp)
		delete(placeholders, ph.rec.Temp)
		writeJournal() // else the record stays, naming nothing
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
// anything there.
func renameNoReplace(from, to string) error {
	err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		// A file system without it: the owner alone makes placeholders,
		// so only something else made since could be there.
		if exists(to) {
			return fs.ErrExist
		}
		return os.Rename(from, to)
	}
	return err
}

// release takes the run out of its placeholders' counts and, where the
// run's processes are known to have stopped, removes each nobody counts,
// and any other recorded one left over.
func (r *Run) release(stopped bool) {
	owner.Lock()
	defer owner.Unlock()
	for _, ph := range r.placeholders {
		ph.runs--
	}
	r.placeholders = nil
	if !stopped {
		return // recorded, for a later close or start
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
// or, at a temporary name only a record uses, without one.
func remove(path string, id *fileID) outcome {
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
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		err = unix.Rmdir(path)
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
