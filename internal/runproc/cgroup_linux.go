package runproc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// cgroupFS is where the cgroup v2 hierarchy is mounted. A test build on a
// host that mounts it elsewhere, such as a hybrid one's
// /sys/fs/cgroup/unified, may set it with -ldflags -X.
var cgroupFS = "/sys/fs/cgroup"

// cgroupGone bounds how long removing a run's cgroup waits for its
// processes to be gone once killed.
const cgroupGone = 2 * time.Second

// instancePrefix names the cgroup each node process makes for itself in the
// delegated one, which other processes, such as another node started in
// the same scope, may share.
const instancePrefix = "agentiscaled-"

// tree is where runs get their cgroups: in the cgroup delegated to this
// process, a cgroup of this process's own (self), which holds node/, the
// leaf this process moved into, and runs/, the runs' cgroups.
type tree struct {
	base, self, runs string
}

// contain finds the cgroup delegated to this process, moves the process
// into a leaf of a cgroup of its own there, ends what node processes that
// have exited left, and checks that a process can start straight into a
// cgroup there.
func contain() (*tree, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(cgroupFS, &st); err != nil || st.Type != unix.CGROUP2_SUPER_MAGIC {
		return nil, errors.New("no cgroup v2 hierarchy at " + cgroupFS)
	}
	own, err := ownCgroup()
	if err != nil {
		return nil, err
	}
	if own == "/" {
		return nil, errors.New("the node runs in the root cgroup")
	}
	dir := filepath.Join(cgroupFS, own)
	if !delegated(dir, own) {
		return nil, fmt.Errorf("cgroup %s was not delegated to the node (the service that 'agentiscaled up' installs has one)", own)
	}
	if _, err := os.Stat(filepath.Join(dir, "cgroup.kill")); err != nil {
		return nil, errors.New("the kernel has no cgroup.kill (Linux 5.14 or later has it)")
	}
	// A cgroup with children holds no processes once a controller is
	// enabled below it, so the node keeps to a leaf. The leaf is in a
	// cgroup of this process's own, so that another node in the same
	// delegated cgroup keeps its runs apart, and can tell, by this leaf
	// being populated, that this process still runs.
	t := &tree{base: dir, self: filepath.Join(dir, instancePrefix+randomID())}
	t.runs = filepath.Join(t.self, "runs")
	leaf := filepath.Join(t.self, "node")
	for _, d := range []string{t.self, leaf, t.runs} {
		if err := os.Mkdir(d, 0o755); err != nil {
			removeCgroup(t.self)
			return nil, fmt.Errorf("create cgroup %s: %w", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(leaf, "cgroup.procs"), []byte(strconv.Itoa(os.Getpid())), 0); err != nil {
		removeCgroup(t.self)
		return nil, fmt.Errorf("move the node into cgroup %s: %w", leaf, err)
	}
	t.sweep()
	if err := t.probe(); err != nil {
		return nil, err
	}
	return t, nil
}

// ownCgroup is this process's cgroup in the v2 hierarchy, from
// /proc/self/cgroup: cgroups(7).
func ownCgroup() (string, error) {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return path, nil
		}
	}
	return "", errors.New("the node has no cgroup v2")
}

// delegated says whether the service manager delegated cgroup dir, at path
// in the hierarchy, to this process. systemd 251 and later mark such a
// cgroup with an extended attribute; earlier ones are asked about the unit.
func delegated(dir, path string) bool {
	buf := make([]byte, 8)
	for _, attr := range []string{"trusted.delegate", "user.delegate"} {
		if n, err := unix.Getxattr(dir, attr, buf); err == nil && string(buf[:n]) == "1" {
			return true
		}
	}
	unit := filepath.Base(path)
	if !strings.HasSuffix(unit, ".service") && !strings.HasSuffix(unit, ".scope") {
		return false
	}
	args := []string{"show", "--property=Delegate", "--value", unit}
	if strings.Contains(path, "/user@") {
		args = append([]string{"--user"}, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", args...).Output()
	return err == nil && strings.TrimSpace(string(out)) == "yes"
}

// sweep ends the runs that node processes which have exited, such as one
// that crashed, left in the delegated cgroup, and removes their cgroups. A
// node process's cgroup whose node/ leaf still holds a process belongs to
// a node that runs: it is left alone.
func (t *tree) sweep() {
	entries, err := os.ReadDir(t.base)
	if err != nil {
		return
	}
	for _, e := range entries {
		dir := filepath.Join(t.base, e.Name())
		if !e.IsDir() || !strings.HasPrefix(e.Name(), instancePrefix) || dir == t.self {
			continue
		}
		if populated(filepath.Join(dir, "node")) {
			continue
		}
		removeCgroup(dir)
	}
}

// probe starts a process into a run's cgroup, as each run is started: a
// seccomp filter, such as a container's, may refuse clone3, which that
// needs. The process is a program that does not exist, so that it ends
// as it starts.
func (t *tree) probe() error {
	cg, err := t.newRun()
	if err != nil {
		return err
	}
	defer cg.remove()
	cmd := exec.Command(filepath.Join(cg.dir, "no-such-program"))
	cmd.SysProcAttr = &syscall.SysProcAttr{}
	cg.attach(cmd.SysProcAttr)
	err = cmd.Start()
	cg.started()
	if err == nil {
		_ = cmd.Wait()
		return nil
	}
	if errors.Is(err, syscall.ENOENT) {
		// The child started in the cgroup, and found no program.
		return nil
	}
	return fmt.Errorf("the kernel does not start processes straight into a cgroup here: %w", err)
}

// runCgroup is the cgroup of one run.
type runCgroup struct {
	dir string
	// fd is the cgroup's directory while the run starts.
	fd *os.File
}

// randomID names a cgroup apart from its siblings.
func randomID() string {
	var id [8]byte
	_, _ = rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func (t *tree) newRun() (*runCgroup, error) {
	dir := filepath.Join(t.runs, "run-"+randomID())
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create cgroup %s: %w", dir, err)
	}
	f, err := os.Open(dir)
	if err != nil {
		_ = os.Remove(dir)
		return nil, err
	}
	return &runCgroup{dir: dir, fd: f}, nil
}

// newRunCgroup is a cgroup for a run about to start, or nil where runs get
// none, since Contain has not found a tree. Once it has, a run that cannot
// have a cgroup, such as one past the delegated cgroup's
// cgroup.max.descendants, does not start: started without one, what it
// left could outlive it.
func newRunCgroup() (*runCgroup, error) {
	t := contained.Load()
	if t == nil {
		return nil, nil
	}
	return t.newRun()
}

// attach makes the process attr starts begin in the cgroup.
func (c *runCgroup) attach(attr *syscall.SysProcAttr) {
	attr.UseCgroupFD = true
	attr.CgroupFD = int(c.fd.Fd())
}

// started lets go of the cgroup's directory once the run has started, or
// failed to.
func (c *runCgroup) started() {
	if c.fd != nil {
		c.fd.Close()
		c.fd = nil
	}
}

// members are the live processes in the cgroup and in the cgroups below
// it, which a process of the run may make: cgroup.procs lists only a
// cgroup's own. Each read of a process's start time comes after a cgroup
// listed it, so a process that took the ID of one that left since is not
// in the cgroup and is not signalled: send checks the start time again.
func (c *runCgroup) members() []proc {
	var live []proc
	for _, dir := range subtree(c.dir) {
		b, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
		if err != nil {
			continue
		}
		for _, f := range bytes.Fields(b) {
			pid, err := strconv.Atoi(string(f))
			if err != nil {
				continue
			}
			if p, ok := readStat(pid); ok && !p.zombie && inCgroup(pid, c.dir) {
				live = append(live, p)
			}
		}
	}
	return live
}

// subtree is cgroup dir and the cgroups below it, each before those below
// it.
func subtree(dir string) []string {
	var dirs []string
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	})
	return dirs
}

// inCgroup says whether process pid is in cgroup dir, or one below it, now.
func inCgroup(pid int, dir string) bool {
	b, err := os.ReadFile(procDir + "/" + strconv.Itoa(pid) + "/cgroup")
	if err != nil {
		return false
	}
	want := "0::" + strings.TrimPrefix(dir, cgroupFS)
	for _, line := range strings.Split(string(b), "\n") {
		if line == want || strings.HasPrefix(line, want+"/") {
			return true
		}
	}
	return false
}

// kill kills every process in the cgroup and those below it, also those
// forking as it does.
func (c *runCgroup) kill() { killCgroup(c.dir) }

func killCgroup(dir string) {
	_ = os.WriteFile(filepath.Join(dir, "cgroup.kill"), []byte("1"), 0)
}

// populated says whether any process is left in cgroup dir or below it.
func populated(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
	if err != nil {
		return false
	}
	return bytes.Contains(b, []byte("populated 1"))
}

// remove kills what is left in the cgroup and removes it.
func (c *runCgroup) remove() {
	c.started()
	removeCgroup(c.dir)
}

// removeCgroup kills what is left in cgroup dir and below it, and removes
// them, those below first.
func removeCgroup(dir string) {
	deadline := time.Now().Add(cgroupGone)
	for {
		if populated(dir) {
			killCgroup(dir)
		}
		dirs := subtree(dir)
		for i := len(dirs) - 1; i >= 0; i-- {
			_ = os.Remove(dirs[i])
		}
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) || time.Now().After(deadline) {
			return
		}
		time.Sleep(pollEvery)
	}
}

func (t *tree) dir() string { return t.self }
