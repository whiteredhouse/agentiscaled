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
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Inside the run, the init lives here and the proxy socket next to it.
const (
	insideInit   = "/run/agentiscale/init"
	insideSocket = "/run/agentiscale/proxy.sock"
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

type initConfig struct {
	Proxy    bool     `json:"proxy,omitempty"`
	Landlock bool     `json:"landlock,omitempty"`
	Nested   bool     `json:"nested,omitempty"`
	Read     []string `json:"read,omitempty"`
	Write    []string `json:"write,omitempty"`
}

// Run is one sandboxed command and what it holds open on the node.
type Run struct {
	Cmd     *exec.Cmd
	cleanup []func()
}

// Close stops the run's proxy and removes the placeholders the run left
// empty. Call it after Cmd has ended.
func (r *Run) Close() {
	for i := len(r.cleanup) - 1; i >= 0; i-- {
		r.cleanup[i]()
	}
	r.cleanup = nil
}

// Main runs the sandbox's own stages when this process is one, and never
// returns then. A binary that makes runs calls it first thing in main (or
// TestMain), because the stages are this binary re-executed.
func Main() {
	if len(os.Args) < 4 || os.Args[3] != "--" {
		return
	}
	var cfg initConfig
	b, err := base64.StdEncoding.DecodeString(os.Args[2])
	if err == nil {
		err = json.Unmarshal(b, &cfg)
	}
	switch os.Args[1] {
	case initArg:
		if err != nil {
			fatal(err)
		}
		runInit(cfg, os.Args[2], os.Args[4:])
	case applyArg:
		if err != nil {
			fatal(err)
		}
		runApply(cfg, os.Args[4:])
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "agentiscale sandbox:", err)
	os.Exit(126)
}

// Available says whether runs can start here, by starting a trivial one.
// The node would call it at start and refuse the os level when it fails,
// rather than run agents without the sandbox.
func Available() error {
	if _, err := bwrapPath(); err != nil {
		return err
	}
	if landlockABI() < 1 {
		return errors.New("sandbox: the kernel has no Landlock (Linux 5.13 or later with landlock in the LSM list)")
	}
	r, err := (&Policy{Env: []string{"PATH=/usr/bin:/bin"}}).Command("true")
	if err != nil {
		return err
	}
	defer r.Close()
	if out, err := r.Cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("sandbox: a test run failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func bwrapPath() (string, error) {
	// A fixed path, as Codex does: a bwrap earlier in PATH is not trusted.
	for _, p := range []string{"/usr/bin/bwrap", "/usr/local/bin/bwrap"} {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", errors.New("sandbox: bubblewrap is not installed (/usr/bin/bwrap)")
}

// Command prepares argv to run inside the sandbox. The caller starts
// r.Cmd, waits for it, then calls r.Close.
func (p *Policy) Command(argv ...string) (*Run, error) {
	if len(argv) == 0 {
		return nil, errors.New("sandbox: no command")
	}
	bwrap, err := bwrapPath()
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	r := &Run{}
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
		// A new session: the run cannot push input into the node's
		// terminal (TIOCSTI).
		"--new-session",
	}
	if !p.Nested {
		args = append(args, "--disable-userns")
	}
	args = append(args, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp")
	for _, s := range systemRead {
		fi, err := os.Lstat(s)
		switch {
		case err != nil:
		case fi.Mode()&fs.ModeSymlink != 0:
			t, _ := os.Readlink(s)
			args = append(args, "--symlink", t, s)
		default:
			args = append(args, "--ro-bind", s, s)
		}
	}

	read, write := clean(p.Read), clean(p.Write)
	writable := map[string]bool{}
	for _, w := range write {
		writable[w] = true
	}
	for _, m := range clean(append(append([]string{}, read...), write...)) {
		if writable[m] {
			args = append(args, "--bind", m, m)
		} else {
			args = append(args, "--ro-bind", m, m)
		}
	}

	protect, err := r.protect(p, write)
	if err != nil {
		return nil, err
	}
	for _, m := range clean(pins(protect, write)) {
		args = append(args, "--bind", m, m)
	}
	for _, m := range protect {
		args = append(args, "--ro-bind", m, m)
	}

	cfg := initConfig{Landlock: !p.Nested || p.landlockNested, Nested: p.Nested, Read: read, Write: write}
	env := append([]string{}, p.Env...)
	if p.Proxy != nil {
		dir, err := os.MkdirTemp("", "agentiscale-run-")
		if err != nil {
			return nil, err
		}
		r.cleanup = append(r.cleanup, func() { os.RemoveAll(dir) })
		sock := filepath.Join(dir, "proxy.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			return nil, err
		}
		if p.Proxy.Token == "" {
			p.Proxy.Token = token()
		}
		srv := p.Proxy.Serve(ln)
		r.cleanup = append(r.cleanup, func() { srv.Close() })
		args = append(args, "--ro-bind", sock, insideSocket)
		cfg.Proxy = true
		env = append(env, p.Proxy.Env(fmt.Sprintf("127.0.0.1:%d", insidePort))...)
	}
	args = append(args, "--ro-bind", exe, insideInit, "--clearenv")
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		args = append(args, "--setenv", k, v)
	}
	if p.Dir != "" {
		args = append(args, "--chdir", p.Dir)
	}
	b, _ := json.Marshal(cfg)
	enc := base64.StdEncoding.EncodeToString(b)
	args = append(args, "--", insideInit, initArg, enc, "--")
	args = append(args, argv...)

	r.Cmd = exec.Command(bwrap, args...)
	ok = true
	return r, nil
}

// protect gives the paths to bind read-only on top of the writable ones.
// A Protect path that does not exist yet gets an empty placeholder (its
// highest missing ancestor, so a missing .git stays missing as a whole),
// removed by Close if the run left it empty. ProtectNames are matched
// only against what exists now.
func (r *Run) protect(p *Policy, write []string) ([]string, error) {
	var out []string
	for _, raw := range p.Protect {
		dir := strings.HasSuffix(raw, "/")
		path := resolveMissing(raw)
		if exists(path) {
			out = append(out, path)
			continue
		}
		top := path
		for !exists(filepath.Dir(top)) {
			top = filepath.Dir(top)
		}
		var err error
		if top != path || dir {
			err = os.Mkdir(top, 0o755)
		} else {
			var f *os.File
			if f, err = os.OpenFile(top, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644); err == nil {
				f.Close()
			}
		}
		if err != nil {
			return nil, fmt.Errorf("sandbox: placeholder for %s: %w", raw, err)
		}
		r.cleanup = append(r.cleanup, func() { removeIfEmpty(top) })
		out = append(out, top)
	}
	if len(p.ProtectNames) > 0 {
		for _, w := range write {
			filepath.WalkDir(w, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				for _, n := range p.ProtectNames {
					if strings.HasSuffix(path, "/"+n) {
						out = append(out, path)
					}
				}
				return nil
			})
		}
	}
	return clean(out), nil
}

func removeIfEmpty(p string) {
	fi, err := os.Lstat(p)
	if err != nil {
		return
	}
	if fi.IsDir() || fi.Size() == 0 {
		os.Remove(p) // fails, as it should, on a directory that is not empty
	}
}

func token() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// runInit is the run's first process inside bwrap. It serves the proxy on
// the run's loopback, bridged to the node's socket, and starts the apply
// stage, which becomes the CLI.
func runInit(cfg initConfig, enc string, argv []string) {
	if cfg.Proxy {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", insidePort))
		if err != nil {
			fatal(err)
		}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go bridge(c)
			}
		}()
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

func bridge(c net.Conn) {
	defer c.Close()
	u, err := net.Dial("unix", insideSocket)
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
	if err := landlock(cfg); err != nil {
		fatal(err)
	}
	if err := seccomp(cfg.Nested); err != nil {
		fatal(err)
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		fatal(err)
	}
	fatal(syscall.Exec(path, argv, os.Environ()))
}
