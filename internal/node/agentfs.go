package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A node that runs its agents as a user of their own runs as root, and
// never works as root in a place the agent user can change: its home, its
// profiles and a run's directory once handed over. A path there is the
// agent's to change at any moment, so no check the node makes on it holds
// by the time it acts. Instead such work runs in a helper process, this
// binary again (AgentFSHelperIfAsked), as the agent user: whatever a path
// leads to, the helper can do only what the agent user could do itself.

const (
	agentFSOpEnv    = "AGENTISCALED_AGENT_FS"
	agentFSPathEnv  = "AGENTISCALED_AGENT_FS_PATH"
	agentFSLimitEnv = "AGENTISCALED_AGENT_FS_LIMIT"
	// agentFSNotExist is the helper's exit code for a path that does not
	// exist.
	agentFSNotExist = 3
	agentFSWait     = 30 * time.Second
)

// agentFSExe is the binary the helper runs; the agent user must be able to
// run it.
var agentFSExe = os.Executable

// AgentFSHelperIfAsked is the first thing agentiscaled's main does: when
// the node started it as the agent user's helper, it does the one thing
// asked, mkdir, check (that a regular file opens) or read, and exits; otherwise it returns. It refuses to run
// as root, which would make it no helper.
func AgentFSHelperIfAsked() {
	op := os.Getenv(agentFSOpEnv)
	if op == "" {
		return
	}
	if os.Geteuid() == 0 || os.Getuid() == 0 {
		fmt.Fprintln(os.Stderr, "the agent user's helper does not run as root")
		os.Exit(2)
	}
	path := os.Getenv(agentFSPathEnv)
	var err error
	switch op {
	case "mkdir":
		err = os.MkdirAll(path, 0o700)
	case "check":
		var f *os.File
		if f, err = os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
			var fi os.FileInfo
			if fi, err = f.Stat(); err == nil && !fi.Mode().IsRegular() {
				err = fmt.Errorf("%s is not a regular file", path)
			}
			f.Close()
		}
	case "read":
		limit, _ := strconv.ParseInt(os.Getenv(agentFSLimitEnv), 10, 64)
		var b []byte
		if b, err = readRegular(path, limit); err == nil {
			_, err = os.Stdout.Write(b)
		}
	default:
		err = fmt.Errorf("unknown operation %q", op)
	}
	if errors.Is(err, fs.ErrNotExist) {
		os.Exit(agentFSNotExist)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// asAgent runs the helper as the agent user a for op on path, and gives
// what it wrote, at most limit bytes.
func asAgent(a *agentAccount, op, path string, limit int64) ([]byte, error) {
	exe, err := agentFSExe()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), agentFSWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe)
	cmd.Dir = "/"
	cmd.Env = []string{agentFSOpEnv + "=" + op, agentFSPathEnv + "=" + path, agentFSLimitEnv + "=" + strconv.FormatInt(limit, 10), "HOME=" + a.Home}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: a.UID, Gid: a.GID, Groups: []uint32{}}}
	var out, stderr bytes.Buffer
	cmd.Stdout = &cappedBuffer{b: &out, left: limit}
	cmd.Stderr = &cappedBuffer{b: &stderr, left: 1 << 10}
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit) && exit.ExitCode() == agentFSNotExist:
		return nil, fmt.Errorf("%s: %w", path, fs.ErrNotExist)
	case ctx.Err() != nil:
		return nil, fmt.Errorf("%s %s as the agent user: no answer within %s", op, path, agentFSWait)
	case err != nil:
		return nil, fmt.Errorf("%s %s as the agent user: %v: %s", op, path, err, strings.TrimSpace(stderr.String()))
	}
	return out.Bytes(), nil
}

// cappedBuffer keeps at most left bytes and drops the rest.
type cappedBuffer struct {
	b    *bytes.Buffer
	left int64
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	c.b.Write(p)
	c.left -= int64(len(p))
	return n, nil
}

// makeAgentDir makes dir and any missing parent: with an agent user, as
// that user (dirs the agents use are theirs, and the node makes nothing in
// the agent user's places as root); else as the node.
func makeAgentDir(dir string) error {
	if a := agentUser.Load(); a != nil {
		_, err := asAgent(a, "mkdir", dir, 0)
		return err
	}
	return os.MkdirAll(dir, 0o700)
}

// readAgentFile reads the regular file at path, at most limit bytes: with
// an agent user, as that user, since the agent could have made path lead
// anywhere; else as the node.
func readAgentFile(path string, limit int64) ([]byte, error) {
	if a := agentUser.Load(); a != nil {
		b, err := asAgent(a, "read", path, limit+1)
		if err == nil && int64(len(b)) > limit {
			err = fmt.Errorf("%s is larger than %d bytes", path, limit)
		}
		return b, err
	}
	return readRegular(path, limit)
}

// agentCanRead says whether the agents can read the regular file at path:
// with an agent user, checked as that user, since a file only the node can
// read is no use to an agent; else whether it is there.
func agentCanRead(path string) bool {
	if a := agentUser.Load(); a != nil {
		_, err := asAgent(a, "check", path, 0)
		return err == nil
	}
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// readRegular reads path, which must be a regular file of at most limit
// bytes. It opens it without blocking, so that a FIFO cannot hold it.
func readRegular(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, limit)
	}
	return b, nil
}
