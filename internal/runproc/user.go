package runproc

import (
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
)

// User is an account of its own that agents run as (RunAs), apart from the
// node's: its files, the node's key among them, are then out of an agent's
// reach by the system's own permissions.
type User struct {
	Name string
	UID  uint32
	GID  uint32
	// Home is the user's home directory, which a run as the user gets for
	// HOME in place of the node's.
	Home string
}

// runAs is the user runs start as, nil for the node's own.
var runAs atomic.Pointer[User]

// RunAs makes every run started from now on, and every command given to
// AsRunUser, run as u, with u's group and no supplementary groups. Starting
// a process as another user takes the privilege to change user (root, or
// CAP_SETUID and CAP_SETGID).
func RunAs(u User) { runAs.Store(&u) }

// RunAsNode makes runs started from now on run as the node's own user
// again, as before RunAs.
func RunAsNode() { runAs.Store(nil) }

// RunUser is the user runs start as (RunAs), nil while they run as the node.
func RunUser() *User { return runAs.Load() }

// AsRunUser readies cmd, which must not have started, to run as the user
// runs start as, if any: with that user's ID, group and no supplementary
// groups, and, where its environment names the node's own home directory or
// user, the run user's instead (HOME, USER, LOGNAME). A variable the command
// sets to something else, such as a runtime's own HOME, stays.
func AsRunUser(cmd *exec.Cmd) {
	u := runAs.Load()
	if u == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Credential = &syscall.Credential{Uid: u.UID, Gid: u.GID, Groups: []uint32{}}
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = userEnv(env, *u, os.Getenv("HOME"), os.Getenv("USER"), os.Getenv("LOGNAME"))
}

// userEnv is env for a run as u: HOME, USER and LOGNAME that are the node's
// own (home, user, logname) become u's.
func userEnv(env []string, u User, home, user, logname string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		switch {
		case k == "HOME" && v == home && u.Home != "":
			kv = "HOME=" + u.Home
		case k == "USER" && v == user && u.Name != "":
			kv = "USER=" + u.Name
		case k == "LOGNAME" && v == logname && u.Name != "":
			kv = "LOGNAME=" + u.Name
		}
		out = append(out, kv)
	}
	return out
}
