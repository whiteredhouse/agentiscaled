package node

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/whiteredhouse/agentiscaled/internal/runproc"
)

// A node may run its agents as a user of their own (-agent-user), apart
// from the user the node runs as: an agent then cannot read the node's data
// directory, which holds its key, its credential and its API token, however
// its task tells it to try. The system's permissions keep it out: the data
// directory is the node's alone (0700), and the agent works only in what
// the node hands it, each run's own files and the agent's own profile,
// which lives in the agent user's home instead of the data directory
// (agentProfileDir). Only a node run as root can do this: it starts each
// run as the agent user and hands it files.

// agentAccount is the agent user the node's agents run as, with where their
// profiles live; nil while they run as the node.
type agentAccount struct {
	runproc.User
	// profiles holds each agent's profile, by state key, in place of the
	// data directory.
	profiles string
}

var agentUser atomic.Pointer[agentAccount]

// lookupAgentUser finds the user named name (or numbered, as a decimal
// ID) for agents to run as: one with a home directory, other than root and
// the user the node runs as.
func lookupAgentUser(name string) (runproc.User, error) {
	u, err := user.Lookup(name)
	if err != nil {
		var unknown user.UnknownUserError
		if !errors.As(err, &unknown) {
			return runproc.User{}, fmt.Errorf("-agent-user %s: %w", name, err)
		}
		if u, err = user.LookupId(name); err != nil {
			return runproc.User{}, fmt.Errorf("-agent-user %s: no such user", name)
		}
	}
	uid, err1 := strconv.ParseUint(u.Uid, 10, 32)
	gid, err2 := strconv.ParseUint(u.Gid, 10, 32)
	if err1 != nil || err2 != nil {
		return runproc.User{}, fmt.Errorf("-agent-user %s: IDs %s:%s are not numbers", name, u.Uid, u.Gid)
	}
	switch {
	case uid == 0:
		return runproc.User{}, fmt.Errorf("-agent-user %s is root: agents need a user of their own", name)
	case int(uid) == os.Geteuid():
		return runproc.User{}, fmt.Errorf("-agent-user %s is the user the node runs as: agents need a user of their own", name)
	case u.HomeDir == "" || !filepath.IsAbs(u.HomeDir):
		return runproc.User{}, fmt.Errorf("-agent-user %s has no home directory", name)
	}
	return runproc.User{Name: u.Username, UID: uint32(uid), GID: uint32(gid), Home: u.HomeDir}, nil
}

// useAgentUser makes the node run its agents as u from now on. The node must
// run as root, to start runs as u and hand it files; its data directory is
// kept its own (0700, owned by the node), and u's profiles directory is
// made in u's home.
func useAgentUser(u runproc.User, dataDir string) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("-agent-user %s: the node must run as root to run agents as another user", u.Name)
	}
	if err := keepDataDirOwn(dataDir); err != nil {
		return err
	}
	if fi, err := os.Stat(u.Home); err != nil || !fi.IsDir() {
		if err := os.MkdirAll(u.Home, 0o700); err != nil {
			return fmt.Errorf("-agent-user %s: make its home: %w", u.Name, err)
		}
		if err := os.Lchown(u.Home, int(u.UID), int(u.GID)); err != nil {
			return fmt.Errorf("-agent-user %s: hand it its home: %w", u.Name, err)
		}
	}
	a := &agentAccount{User: u, profiles: filepath.Join(u.Home, ".agentiscale", "profiles")}
	if within(realAbs(u.Home), realAbs(dataDir)) || within(realAbs(dataDir), realAbs(u.Home)) {
		return fmt.Errorf("-agent-user %s: its home %s and the data directory %s overlap: the agent could read the node's key", u.Name, u.Home, dataDir)
	}
	agentUser.Store(a)
	if err := makeAgentDir(a.profiles); err != nil {
		agentUser.Store(nil)
		return err
	}
	runproc.RunAs(u)
	return nil
}

// keepDataDirOwn makes the data directory the node's alone: owned by the
// user the node runs as and closed to every other (0700).
func keepDataDirOwn(dataDir string) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	fi, err := os.Stat(dataDir)
	if err != nil {
		return err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("the data directory %s belongs to user %d, not to the node's: agents running as another user could reach it", dataDir, st.Uid)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dataDir, 0o700); err != nil {
			return fmt.Errorf("close the data directory %s to other users: %w", dataDir, err)
		}
	}
	return nil
}

// handToAgent gives the agent user, if any, paths and everything under
// them: a run's own files, which the node made and the agent reads and
// writes. Without an agent user it does nothing.
func handToAgent(paths ...string) error {
	a := agentUser.Load()
	if a == nil {
		return nil
	}
	for _, p := range paths {
		if err := giveTo(&a.User, p); err != nil {
			return err
		}
	}
	return nil
}

// giveTo makes u the owner of path and everything under it. Links are
// changed, not followed.
func giveTo(u *runproc.User, path string) error {
	return filepath.WalkDir(path, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := os.Lchown(p, int(u.UID), int(u.GID)); err != nil {
			return fmt.Errorf("hand %s to the agent user: %w", p, err)
		}
		return nil
	})
}

// openToAgent lets the agent user, if any, read dir, which the node made
// for a run and the agent must not change, such as the copy of a
// repository: dir's group becomes the agent user's, with read and search
// (0750). What dir holds must be readable by others already. Without an
// agent user it does nothing.
func openToAgent(dir string) error {
	a := agentUser.Load()
	if a == nil {
		return nil
	}
	if err := os.Lchown(dir, -1, int(a.GID)); err != nil {
		return fmt.Errorf("open %s to the agent user: %w", dir, err)
	}
	return os.Chmod(dir, 0o750)
}

// The agent user owns its home, so the node never follows a path there as
// root: a link the agent made could lead the node's writes, ownership
// changes or reads to the node's own files. What the node does in the
// agent user's home goes through an os.Root opened at that home, which
// refuses any path that leaves it.

// makeAgentDir makes dir and any missing parent, as directories the agent
// user owns, when dir is in the agent user's home; a part of the path that
// is a link, or not a directory, fails. A dir elsewhere, or with no agent
// user, is made as the node's (os.MkdirAll).
func makeAgentDir(dir string) error {
	a := agentUser.Load()
	rel, ok := inAgentHome(a, dir)
	if !ok {
		return os.MkdirAll(dir, 0o700)
	}
	root, err := os.OpenRoot(a.Home)
	if err != nil {
		return err
	}
	defer root.Close()
	parts := strings.Split(rel, string(filepath.Separator))
	for i := range parts {
		p := filepath.Join(parts[:i+1]...)
		fi, err := root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			if err := root.Mkdir(p, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
		} else if err != nil {
			return err
		} else if !fi.IsDir() {
			return fmt.Errorf("%s in the agent user's home is not a directory", p)
		}
		if err := giveNodeMade(root, p, a); err != nil {
			return err
		}
	}
	return nil
}

// handAgentTree gives the agent user what the node made under dir, in the
// agent user's home: each directory and single-linked regular file there
// that the node owns. A link is neither followed nor changed. With no
// agent user, or a dir elsewhere, it does nothing.
func handAgentTree(dir string) error {
	a := agentUser.Load()
	rel, ok := inAgentHome(a, dir)
	if !ok {
		return nil
	}
	root, err := os.OpenRoot(a.Home)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), filepath.ToSlash(rel), func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return giveNodeMade(root, filepath.FromSlash(p), a)
	})
}

// giveNodeMade gives the agent user name, in root, if the node owns it and
// it is a directory or a regular file with no other link: it opens name
// without following a link and changes the open file, so name cannot be
// swapped between the check and the change.
func giveNodeMade(root *os.Root, name string, a *agentAccount) error {
	if fi, err := root.Lstat(name); err != nil {
		return err
	} else if !fi.IsDir() && !fi.Mode().IsRegular() {
		return nil // a link, socket or the like
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil // a link
	}
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() {
		return nil
	}
	if !fi.IsDir() && !(fi.Mode().IsRegular() && st.Nlink == 1) {
		return nil
	}
	if err := f.Chown(int(a.UID), int(a.GID)); err != nil {
		return fmt.Errorf("hand %s to the agent user: %w", name, err)
	}
	return nil
}

// inAgentHome is path relative to the agent user's home, if a is set and
// path is inside that home (not the home itself).
func inAgentHome(a *agentAccount, path string) (string, bool) {
	if a == nil {
		return "", false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(a.Home, abs)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", false
	}
	return rel, true
}

// readRunFile reads the regular file name in dir, a run's directory that
// the agent user could write: it opens it without following a link out of
// dir, or at name itself, and reads at most limit bytes.
func readRunFile(dir, name string, limit int64) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Join(dir, name))
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", filepath.Join(dir, name), limit)
	}
	return b, nil
}

// agentHomeDir is the home directory the agents run with: the agent user's,
// or the node's own.
func agentHomeDir() (string, error) {
	if a := agentUser.Load(); a != nil {
		return a.Home, nil
	}
	return os.UserHomeDir()
}
