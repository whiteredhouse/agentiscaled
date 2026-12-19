package sandbox

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// Inside the run, the init lives here and the run's sockets next to it.
const (
	insideDir    = "/run/agentiscale"
	insideInit   = insideDir + "/init"
	insideSocket = insideDir + "/proxy.sock"
	// insidePort is where the init serves the proxy on the run's own
	// loopback, the only network interface the run has.
	insidePort = 3128
)

// The two re-exec stages are told apart by their first argument.
const (
	initArg  = "agentiscale-sandbox-init"
	applyArg = "agentiscale-sandbox-apply"
)

// systemRead is what every run may read: programs, libraries and /etc
// (users, certificates, resolver settings).
var systemRead = []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32", "/etc"}

type forwardConfig struct {
	Port   int    `json:"port"`
	Socket string `json:"socket"`
}

type initConfig struct {
	Proxy    bool            `json:"proxy,omitempty"`
	Forwards []forwardConfig `json:"forwards,omitempty"`
	Landlock bool            `json:"landlock,omitempty"`
	Nested   bool            `json:"nested,omitempty"`
	Read     []string        `json:"read,omitempty"`
	Write    []string        `json:"write,omitempty"`
}

// Run is one sandbox and what it holds open on the node. Make it with
// Policy.Prepare, start the command Command gives, and Close the run
// once the command has ended or is to be stopped.
type Run struct {
	bwrap string
	args  []string
	cfg   initConfig
	// proxyEnv is what the run needs to reach its proxy.
	proxyEnv []string
	addrs    map[string]string
	conns    conns
	cleanup  []func()
}

// Addr gives the address the run uses for a Forward target.
func (r *Run) Addr(target string) string { return r.addrs[target] }

// Close ends the run's hold on the node: its proxy listener, its forwards
// and every connection on them, and the placeholders the run left empty.
// It doesn't stop the run's processes; the launcher does.
func (r *Run) Close() {
	r.conns.close()
	for i := len(r.cleanup) - 1; i >= 0; i-- {
		r.cleanup[i]()
	}
	r.cleanup = nil
}

// Main runs the sandbox's own stages when this process is one, and never
// returns then. A binary that makes runs calls it first thing in main (or
// TestMain), because the stages are this binary re-executed.
func Main() {
	if len(os.Args) < 4 || os.Args[3] != "--" || (os.Args[1] != initArg && os.Args[1] != applyArg) {
		return
	}
	var cfg initConfig
	b, err := base64.StdEncoding.DecodeString(os.Args[2])
	if err == nil {
		err = json.Unmarshal(b, &cfg)
	}
	if err != nil {
		fatal(err)
	}
	if os.Args[1] == initArg {
		runInit(cfg, os.Args[2], os.Args[4:])
	}
	runApply(cfg, os.Args[4:])
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "agentiscale sandbox:", err)
	os.Exit(126)
}

// Available says whether runs can start here, by starting a trivial one,
// and if not, why and what would fix it. The node refuses the os level
// where it fails, rather than run agents without the sandbox.
func Available() error {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return &Unavailable{Reason: "no seccomp filter for " + runtime.GOARCH}
	}
	if _, err := bwrapPath(); err != nil {
		return err
	}
	if landlockABI() < 1 {
		return &Unavailable{
			Reason: "the kernel has no Landlock",
			Fix:    "use Linux 5.13 or later with landlock in the kernel's lsm= list",
		}
	}
	r, err := (&Policy{}).Prepare()
	if err != nil {
		return err
	}
	defer r.Close()
	cmd, err := r.Command([]string{"PATH=/usr/bin:/bin"}, "/bin/true")
	if err != nil {
		return err
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return &Unavailable{
			Reason: fmt.Sprintf("a test run failed (%v: %s)", err, strings.TrimSpace(string(out))),
			Fix:    usernsFix(),
		}
	}
	return nil
}

// usernsFix names the setting that most likely stops bubblewrap making a
// user namespace.
func usernsFix() string {
	read := func(p string) string {
		b, _ := os.ReadFile(p)
		return strings.TrimSpace(string(b))
	}
	switch {
	case read("/proc/sys/kernel/apparmor_restrict_unprivileged_userns") == "1":
		return "AppArmor refuses user namespaces to programs without a profile; install the node's AppArmor profile for /usr/bin/bwrap (the Linux packages ship it)"
	case read("/proc/sys/user/max_user_namespaces") == "0":
		return "user namespaces are off; set the user.max_user_namespaces sysctl above 0"
	case read("/proc/sys/kernel/unprivileged_userns_clone") == "0":
		return "unprivileged user namespaces are off; set the kernel.unprivileged_userns_clone sysctl to 1"
	}
	return "check that bubblewrap can make user namespaces here (it can't in most unprivileged containers)"
}

func bwrapPath() (string, error) {
	// A fixed path, as Codex does: a bwrap earlier in PATH is not trusted.
	for _, p := range []string{"/usr/bin/bwrap", "/usr/local/bin/bwrap"} {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", &Unavailable{
		Reason: "bubblewrap is not installed",
		Fix:    "install the bubblewrap package (/usr/bin/bwrap)",
	}
}

// A mount plan entry's kind. At the same path the stricter one wins: a
// denial over a read-only bind over a writable one.
const (
	mountWrite = iota
	mountRead
	mountDeny
)

type mount struct {
	path string
	kind int
}

// Prepare makes the run's sandbox: its mount plan, its placeholders, and
// its network ends on the node.
func (p *Policy) Prepare() (*Run, error) {
	if err := p.check(); err != nil {
		return nil, err
	}
	bwrap, err := bwrapPath()
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	r := &Run{bwrap: bwrap, addrs: map[string]string{}}
	ok := false
	defer func() {
		if !ok {
			r.Close()
		}
	}()

	args := []string{
		"--unshare-user", "--unshare-ipc", "--unshare-pid", "--unshare-net",
		"--unshare-uts", "--unshare-cgroup-try",
		"--die-with-parent",
		// A new session: the run can't push input into the node's
		// terminal (TIOCSTI).
		"--new-session",
	}
	if !p.Nested {
		args = append(args, "--disable-userns")
	}
	args = append(args, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp")
	var system []string
	for _, s := range systemRead {
		fi, err := os.Lstat(s)
		switch {
		case err != nil:
		case fi.Mode()&fs.ModeSymlink != 0:
			t, _ := os.Readlink(s)
			args = append(args, "--symlink", t, s)
		default:
			system = append(system, s)
		}
	}
	read, write := clean(p.Read), clean(p.Write)
	plan, err := r.plan(p, system, read, write)
	if err != nil {
		return nil, err
	}
	var remount []string
	for _, m := range plan {
		switch m.kind {
		case mountRead:
			args = append(args, "--ro-bind", m.path, m.path)
		case mountWrite:
			args = append(args, "--bind", m.path, m.path)
		case mountDeny:
			if fi, err := os.Stat(m.path); err == nil && fi.IsDir() {
				// An empty directory in its place, read-only once
				// whatever is visible again under it is bound in.
				args = append(args, "--perms", "0555", "--tmpfs", m.path)
				remount = append(remount, m.path)
			} else {
				args = append(args, "--ro-bind", "/dev/null", m.path)
			}
		}
	}
	for _, m := range remount {
		args = append(args, "--remount-ro", m)
	}

	r.cfg = initConfig{Landlock: !p.Nested || p.landlockNested, Nested: p.Nested, Read: read, Write: write}
	if n := p.Network; n != nil && (n.Proxy != nil || len(n.Forward) > 0) {
		dir, err := os.MkdirTemp("", "agentiscale-run-")
		if err != nil {
			return nil, err
		}
		r.cleanup = append(r.cleanup, func() { os.RemoveAll(dir) })
		if n.Proxy != nil {
			sock := filepath.Join(dir, "proxy.sock")
			ln, err := net.Listen("unix", sock)
			if err != nil {
				return nil, err
			}
			if !r.conns.listen(ln) {
				return nil, errors.New("sandbox: closed")
			}
			n.Proxy(ln)
			args = append(args, "--ro-bind", sock, insideSocket)
			r.cfg.Proxy = true
			r.proxyEnv = proxyEnv(n.Credential, fmt.Sprintf("127.0.0.1:%d", insidePort))
		}
		for i, target := range n.Forward {
			_, port, err := net.SplitHostPort(target)
			if err != nil {
				return nil, fmt.Errorf("sandbox: forward %q: %w", target, err)
			}
			pn, err := strconv.Atoi(port)
			if err != nil || pn <= 0 || pn > 65535 || pn == insidePort {
				return nil, fmt.Errorf("sandbox: forward %q: the run can't use that port", target)
			}
			sock := filepath.Join(dir, fmt.Sprintf("forward-%d.sock", i))
			ln, err := net.Listen("unix", sock)
			if err != nil {
				return nil, err
			}
			r.conns.forward(ln, target)
			inside := fmt.Sprintf("%s/forward-%d.sock", insideDir, i)
			args = append(args, "--ro-bind", sock, inside)
			r.cfg.Forwards = append(r.cfg.Forwards, forwardConfig{Port: pn, Socket: inside})
			r.addrs[target] = fmt.Sprintf("127.0.0.1:%d", pn)
		}
	}
	args = append(args, "--ro-bind", exe, insideInit)
	if p.Dir != "" {
		args = append(args, "--chdir", p.Dir)
	}
	r.args = args
	ok = true
	return r, nil
}

// plan is the run's whole mount tree in one list, parents before
// children, so that each path's rule lands on top of its parent's and
// nothing bound later undoes one bound earlier: the system's directories
// and Read read-only, Write writable, Deny hidden (a Read or Write path
// under it visible again), and, under each writable path, the protected
// paths read-only and the directories between them and it pinned. The
// plan is filtered before anything is made on the host: a denial under a
// path hidden already, and a protected path or pin under one that is
// read-only or hidden, are left out, and only then do the paths left that
// are missing get placeholders.
func (r *Run) plan(p *Policy, system, read, write []string) ([]mount, error) {
	kinds := map[string]int{}
	set := func(path string, kind int) {
		if old, ok := kinds[path]; !ok || kind > old {
			kinds[path] = kind
		}
	}
	for _, m := range system {
		set(m, mountRead)
	}
	for _, m := range read {
		set(m, mountRead)
	}
	for _, m := range write {
		set(m, mountWrite)
	}
	// holder is the rule that holds a path: its nearest planned
	// ancestor's, or its own; false where nothing makes it visible.
	holder := func(path string) (int, bool) {
		best, kind := "", -1
		for q, k := range kinds {
			if under(path, q) && len(q) >= len(best) {
				best, kind = q, k
			}
		}
		return kind, kind >= 0
	}
	for _, d := range denied(p.Deny) {
		if k, seen := holder(d.path); !seen || k == mountDeny {
			continue // invisible, or hidden already
		}
		// A missing denied path the run could see once it is made:
		// only one the caller names as a directory gets a
		// placeholder, so that whatever is made there stays hidden;
		// any other would take the place of a file or socket a
		// service is to make. Another run's placeholder is missing
		// too, and this run holds it as well.
		top, err := r.hold(d.path, true, d.dir)
		if errors.Is(err, errWouldMake) {
			return nil, fmt.Errorf("sandbox: denied %s isn't there, and the run would see it once it is made: deny it as a directory (%s/) to hold its place, or deny what holds it", d.path, d.path)
		}
		if err != nil {
			return nil, fmt.Errorf("sandbox: placeholder for denied %s: %w", d.path, err)
		}
		set(top, mountDeny)
	}
	candidates, err := protectCandidates(p, write, holder)
	if err != nil {
		return nil, err
	}
	// Parents first, each set as it is taken, so that a protected path
	// under another is left out, and a pin is checked against them all.
	sort.SliceStable(candidates, func(i, j int) bool { return depth(candidates[i].path) < depth(candidates[j].path) })
	var protect []string
	for _, c := range candidates {
		if k, _ := holder(c.path); k != mountWrite {
			continue // read-only or hidden already
		}
		top, err := r.hold(c.path, c.dir, true)
		if err != nil {
			return nil, fmt.Errorf("sandbox: placeholder for %s: %w", c.path, err)
		}
		protect = append(protect, top)
		set(top, mountRead)
	}
	for _, m := range clean(pins(clean(protect), write)) {
		if _, planned := kinds[m]; planned {
			continue // a rule of its own already
		}
		if k, _ := holder(m); k == mountWrite {
			set(m, mountWrite)
		}
	}
	var paths []string
	for path := range kinds {
		paths = append(paths, path)
	}
	sortByDepth(paths)
	out := make([]mount, len(paths))
	for i, path := range paths {
		out[i] = mount{path, kinds[path]}
	}
	return out, nil
}

// planned is a path the plan holds, and whether the caller named it as a
// directory (a trailing slash).
type planned struct {
	path string
	dir  bool
}

// denied is the Deny list resolved, parents first.
func denied(deny []string) []planned {
	var out []planned
	seen := map[string]bool{}
	for _, raw := range deny {
		p := resolveMissing(raw)
		if !seen[p] {
			seen[p] = true
			out = append(out, planned{p, strings.HasSuffix(raw, "/")})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return depth(out[i].path) < depth(out[j].path) })
	return out
}

// Command gives the command that runs argv inside the run's sandbox, with
// env as its whole environment and the run's proxy variables in place of
// any it has. argv[0] must be an absolute path. A run may give any number
// of commands, one after another or together.
func (r *Run) Command(env []string, argv ...string) (*exec.Cmd, error) {
	if err := checkArgv(argv); err != nil {
		return nil, err
	}
	b, _ := json.Marshal(r.cfg)
	enc := base64.StdEncoding.EncodeToString(b)
	args := append(append([]string{}, r.args...), "--clearenv")
	if r.proxyEnv != nil {
		env = append(withoutKeys(env, proxyKeys), r.proxyEnv...)
	}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		args = append(args, "--setenv", k, v)
	}
	args = append(args, "--", insideInit, initArg, enc, "--")
	// bwrap's own environment carries nothing of the node's: --clearenv
	// starts the run from the list above.
	cmd := exec.Command(r.bwrap, append(args, argv...)...)
	cmd.Env = []string{}
	return cmd, nil
}

// protectCandidates are the paths to hold read-only on top of the
// writable ones: the Protect paths under a writable root, and what exists
// now under one that a ProtectNames pattern matches. Nothing is made yet:
// a missing Protect path gets its placeholder from plan, once plan has
// kept it. A directory the walk can't read is an error, since a name in it
// could not be held.
func protectCandidates(p *Policy, write []string, holder func(string) (int, bool)) ([]planned, error) {
	var out []planned
	for _, raw := range protectedUnder(p.Protect, write) {
		out = append(out, planned{strings.TrimSuffix(raw, "/"), strings.HasSuffix(raw, "/")})
	}
	if len(p.ProtectNames) == 0 {
		return out, nil
	}
	for _, w := range write {
		err := filepath.WalkDir(w, func(path string, d fs.DirEntry, err error) error {
			if path != w {
				// Only what the run may write needs holding: a directory
				// read-only or hidden from it is left unread.
				if k, _ := holder(path); k != mountWrite {
					if d != nil && d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil // gone since it was listed
				}
				return err
			}
			if path == w {
				return nil
			}
			rel := strings.TrimPrefix(path, w+"/")
			for _, n := range p.ProtectNames {
				if matchesName(rel, n) {
					out = append(out, planned{path, d.IsDir()})
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("sandbox: protected names under %s: %w", w, err)
		}
	}
	return out, nil
}

// placeholders are the empty files and directories this process's runs
// made to hold a missing path, with how many prepared runs hold each. One
// is removed only when the last run holding it closes, so that no run's
// mount is taken from under it: on Linux, removing a mount point detaches
// the mounts on it in every other namespace.
var placeholders = struct {
	sync.Mutex
	held map[string]int
}{held: map[string]int{}}

// heldPlaceholder says whether path is a placeholder a run of this
// process holds: to the runs, a path that isn't there.
func heldPlaceholder(path string) bool {
	placeholders.Lock()
	defer placeholders.Unlock()
	return placeholders.held[path] > 0
}

// errWouldMake is hold's answer for a missing path it may not make.
var errWouldMake = errors.New("missing")

// hold is the path to mount over to hold path, which the run then holds
// until Close: path itself if it is there, else its highest missing
// ancestor, made empty (a directory, or a file where path is the leaf and
// not dir). Another run's placeholder counts as missing, so both runs
// hold the same one. Where path is missing and mayMake is false, it makes
// nothing and returns errWouldMake. Whether path is there and taking the
// hold are one step, under the lock every run takes.
func (r *Run) hold(path string, dir, mayMake bool) (string, error) {
	placeholders.Lock()
	defer placeholders.Unlock()
	there := func(q string) (bool, error) {
		ok, err := present(q)
		return ok && placeholders.held[q] == 0, err
	}
	switch ok, err := there(path); {
	case err != nil:
		return "", err
	case ok:
		return path, nil
	case !mayMake:
		return "", errWouldMake
	}
	missing := func(q string) bool { ok, err := there(q); return !ok && err == nil }
	top := path
	for missing(filepath.Dir(top)) && filepath.Dir(top) != top {
		top = filepath.Dir(top)
	}
	if placeholders.held[top] == 0 {
		var err error
		if top != path || dir {
			err = os.Mkdir(top, 0o700)
		} else {
			var f *os.File
			if f, err = os.OpenFile(top, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); err == nil {
				f.Close()
			}
		}
		if err != nil {
			return "", err
		}
	}
	placeholders.held[top]++
	r.cleanup = append(r.cleanup, func() {
		placeholders.Lock()
		defer placeholders.Unlock()
		if placeholders.held[top]--; placeholders.held[top] > 0 {
			return
		}
		delete(placeholders.held, top)
		removeIfEmpty(top)
	})
	return top, nil
}

// removeIfEmpty removes a placeholder the runs left as it was made.
func removeIfEmpty(p string) {
	fi, err := os.Lstat(p)
	if err != nil {
		return
	}
	if fi.IsDir() || (fi.Mode().IsRegular() && fi.Size() == 0) {
		os.Remove(p) // fails, as it should, on a directory that is not empty
	}
}

// Credential makes a random proxy credential for one run.
func Credential() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// runInit is the run's first process inside bwrap. It serves the proxy and
// the forwards on the run's loopback, each bridged to its socket on the
// node, and starts the apply stage, which becomes the CLI.
func runInit(cfg initConfig, enc string, argv []string) {
	serve := func(port int, sock string) {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			fatal(err)
		}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go bridge(c, sock)
			}
		}()
	}
	if cfg.Proxy {
		serve(insidePort, insideSocket)
	}
	for _, f := range cfg.Forwards {
		serve(f.Port, f.Socket)
	}
	cmd := exec.Command("/proc/self/exe", append([]string{applyArg, enc, "--"}, argv...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	if err := cmd.Start(); err != nil {
		fatal(err)
	}
	go func() {
		for s := range sigs {
			cmd.Process.Signal(s)
		}
	}()
	err := cmd.Wait()
	var ee *exec.ExitError
	switch {
	case err == nil:
		os.Exit(0)
	case errors.As(err, &ee):
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			os.Exit(128 + int(ws.Signal()))
		}
		os.Exit(ee.ExitCode())
	default:
		fatal(err)
	}
}

func bridge(c net.Conn, sock string) {
	defer c.Close()
	u, err := net.Dial("unix", sock)
	if err != nil {
		return
	}
	defer u.Close()
	go func() { io.Copy(u, c); u.(*net.UnixConn).CloseWrite() }()
	io.Copy(c, u)
}

// runApply locks itself down on this thread and execs the CLI from it,
// so the CLI and everything it starts inherit Landlock and seccomp. The
// other Go threads end at exec.
func runApply(cfg initConfig, argv []string) {
	runtime.LockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		fatal(err)
	}
	if err := applyLandlock(cfg); err != nil {
		fatal(err)
	}
	if err := seccomp(cfg.Nested); err != nil {
		fatal(err)
	}
	fatal(syscall.Exec(argv[0], argv, os.Environ()))
}
