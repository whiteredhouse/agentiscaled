package sandbox

import (
	"context"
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
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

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
	// Run is the run's runID: no two runs' configurations are the same.
	Run      string          `json:"run"`
	Proxy    bool            `json:"proxy,omitempty"`
	Forwards []forwardConfig `json:"forwards,omitempty"`
	Landlock bool            `json:"landlock,omitempty"`
	Nested   bool            `json:"nested,omitempty"`
	Read     []string        `json:"read,omitempty"`
	Write    []string        `json:"write,omitempty"`
}

// Run is one sandbox and what it holds open on the node. Make it with
// Policy.Prepare, start each command Command gives with Start, and Close the run
// once the command has ended or is to be stopped. Its methods may be
// called from any goroutine; see runState for how Close and Start meet.
type Run struct {
	bwrap string
	args  []string
	cfg   initConfig
	// enc is cfg as the init stage takes it, in each command's arguments.
	enc string
	// proxyEnv is what the run needs to reach its proxy.
	proxyEnv []string
	addrs    map[string]string
	conns    conns
	cleanup  []func()
	// placeholders are those the run counts in (placeholders_linux.go).
	placeholders []*placeholder
	// holdsNothing is a run that mounts no path of its own, as
	// Available's: it needs no record of its sandboxes (prepare).
	holdsNothing bool
	life         lifecycle
	// sandboxes are the commands it gave, each its own sandbox; life.mu
	// guards them.
	sandboxes []*sandboxWatch
}

// Addr gives the address the run uses for a Forward target.
func (r *Run) Addr(target string) string { return r.addrs[target] }

// Close ends the run: it stops every process of each command the run
// gave that is still running, its proxy listener, its forwards and every
// connection on them. Once each command's sandbox is seen to stop, it
// removes the placeholders no other run counts; a run whose sandboxes
// may still run keeps them, recorded for the owner's next start
// (sandboxes_linux.go). Close is done once: a later or concurrent call
// returns when the first has finished.
func (r *Run) Close() {
	var sandboxes []*sandboxWatch
	r.life.close(func() {
		sandboxes, r.sandboxes = r.sandboxes, nil
	}, func() {
		r.conns.close()
		stopped := r.stop(sandboxes)
		r.release(stopped)
		for i := len(r.cleanup) - 1; i >= 0; i-- {
			r.cleanup[i]()
		}
		r.cleanup = nil
	})
}

// stop stops each sandbox: whether every one is seen to stop. The record
// of each that is goes.
func (r *Run) stop(sandboxes []*sandboxWatch) bool {
	all := true
	deadline := time.Now().Add(sys.stopWait)
	for _, w := range sandboxes {
		if !w.stop(deadline) {
			all = false
			continue
		}
		if w.proc != nil {
			owner.Lock()
			delete(running, *w.proc)
			writeJournal() // else the record stays: the next start finds it stopped
			owner.Unlock()
		}
	}
	return all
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
		// The owner gets the sandbox before any program of the run
		// starts in it (sandboxes_linux.go).
		if err := handOver(); err != nil {
			fatal(err)
		}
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
	bwrap, err := bwrapPath()
	if err != nil {
		return err
	}
	if landlockABI() < 1 {
		return &Unavailable{
			Reason: "the kernel has no Landlock",
			Fix:    "use Linux 5.13 or later with landlock in the kernel's lsm= list",
		}
	}
	// A run with no path of its own, which any process may start: a
	// command, as agent add, asks this too.
	r, err := (&Policy{}).prepare()
	if err != nil {
		return err
	}
	r.holdsNothing = true
	defer r.Close()
	cmd, err := r.Command([]string{"PATH=/usr/bin:/bin"}, "/bin/true")
	if err != nil {
		return err
	}
	if out, err := r.CombinedOutput(cmd); err != nil {
		return &Unavailable{
			Reason: fmt.Sprintf("a test run failed (%v: %s)", err, strings.TrimSpace(string(out))),
			Fix:    usernsFix(systemSetting, bwrap, bwrapProfiles("/etc/apparmor.d", bwrap), inContainer()),
		}
	}
	return nil
}

// CanNest says whether a program in a run with Policy.Nested can start
// bubblewrap of its own there. Where AppArmor restricts user namespaces, the
// system's profile for bubblewrap may allow the node's and refuse one inside
// it, as Ubuntu 26.04's does; a trial run says so. Elsewhere it can wherever
// a run starts (Available). It answers false only where the system refuses
// the inner one while the run itself starts; a trial that fails any other
// way, as on a machine short of memory, is an error and says neither.
func CanNest() (bool, error) {
	if systemSetting(usernsRestricted) != "1" {
		return true, nil
	}
	bwrap, err := bwrapPath()
	if err != nil {
		return false, err
	}
	out, err := nestedTrial(bwrap, "--unshare-user", "--unshare-net", "--ro-bind", "/", "/", "/bin/true")
	if err == nil {
		return true, nil
	}
	if !bwrapRefused(out, err) {
		return false, fmt.Errorf("a test run failed (%v: %s)", err, strings.TrimSpace(string(out)))
	}
	// The run's own bubblewrap says the same where it is the one refused.
	if out, err := nestedTrial("/bin/true"); err != nil {
		return false, fmt.Errorf("a test run failed (%v: %s)", err, strings.TrimSpace(string(out)))
	}
	return false, nil
}

// nestedTrial runs args in a sandbox of no agent's, with Policy.Nested.
func nestedTrial(args ...string) ([]byte, error) {
	r, err := (&Policy{Nested: true}).prepare()
	if err != nil {
		return nil, err
	}
	r.holdsNothing = true
	defer r.Close()
	cmd, err := r.Command([]string{"PATH=/usr/bin:/bin"}, args...)
	if err != nil {
		return nil, err
	}
	return r.CombinedOutput(cmd)
}

// bwrapRefused says whether bubblewrap ended by itself, for want of a
// permission: out is what it wrote and err how it ended.
func bwrapRefused(out []byte, err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.Exited() && bwrapDenied.Match(out)
}

// bwrapDenied matches bubblewrap's messages for a system call refused with
// EPERM or EACCES.
var bwrapDenied = regexp.MustCompile(`(?m)^bwrap: (No permissions to |.*: (Operation not permitted|Permission denied)$)`)

// usernsRestricted is 1 where AppArmor gives user namespaces no capabilities
// unless a program's profile allows them.
const usernsRestricted = "/proc/sys/kernel/apparmor_restrict_unprivileged_userns"

// containerFix is what lets bubblewrap make its sandbox in a container, whose
// default limits refuse it user namespaces, mounts and a /proc of its own.
const containerFix = "a container's default limits stop bubblewrap; start this one with --security-opt seccomp=unconfined --security-opt systempaths=unconfined --security-opt apparmor=unconfined (see \"In a container\" in the node's Get started guide)"

// inContainer says whether this process runs in a container, as Docker,
// Podman and Kubernetes mark them.
func inContainer() bool {
	for _, p := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return os.Getenv("KUBERNETES_SERVICE_HOST") != ""
}

// nodeProfile is the node's AppArmor profile for bubblewrap, where the Linux
// packages install it.
const nodeProfile = "/etc/apparmor.d/agentiscale-bwrap"

// profileHeader matches the header line of an AppArmor profile that is
// attached to a path, its fourth group. An indented one is a child profile,
// for the program of the profile it is in alone.
var profileHeader = regexp.MustCompile(`(?m)^(profile[ \t]+(("[^"\n]*"|[^\s"]+)[ \t]+)?)?"?([/@][^\s"#]*)"?([ \t][^#\n]*)?[ \t]\{[ \t]*(#.*)?$`)

// attachedPath turns the pattern of paths a profile is attached to, as
// /{usr/,}bin/bwrap, into a regular expression, in which a wildcard matches
// no path (bwrapProfiles).
var attachedPath = strings.NewReplacer("@{bin}", "/(|usr/)(|s)bin", "{", "(", "}", ")", ",", "|", "?", "[^/]",
	".", `\.`, "*", `\*`, "+", `\+`, "(", `\(`, ")", `\)`, "|", `\|`, "^", `\^`, "$", `\$`)

// ignoredProfiles are the endings of the files in its folder that AppArmor
// doesn't load: what packages and editors leave behind (apparmor_parser(8)).
var ignoredProfiles = []string{"~", ".orig", ".rej", ".pacsave", ".pacnew", ".rpmnew", ".rpmsave",
	".dpkg-new", ".dpkg-old", ".dpkg-dist", ".dpkg-bak", ".dpkg-remove"}

// bwrapProfiles are the files in dir, AppArmor's folder of profiles, that
// it loads and that hold a profile for the bubblewrap at bwrap, as close a
// match as one for its path alone. Of the profiles whose pattern matches a
// program AppArmor applies the one that matches more of its path before a
// wildcard, and none where two match as much; so one with a wildcard, unless
// at its end, gives way to the node's. has_profile in
// packaging/linux/postinstall.sh reads them alike.
func bwrapProfiles(dir, bwrap string) []string {
	entries, _ := os.ReadDir(dir)
	var found []string
	for _, e := range entries {
		name, path := e.Name(), filepath.Join(dir, e.Name())
		if name[0] == '.' || name == "README" || slices.ContainsFunc(ignoredProfiles, func(end string) bool { return strings.HasSuffix(name, end) }) {
			continue
		}
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, "disable", name)); err == nil {
			continue
		}
		text, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, header := range profileHeader.FindAllSubmatch(text, -1) {
			paths, err := regexp.Compile("^(?:" + attachedPath.Replace(strings.TrimRight(string(header[4]), "*")) + ")$")
			if err == nil && paths.MatchString(bwrap) {
				found = append(found, path)
				break
			}
		}
	}
	return found
}

// usernsFix names what most likely stops bubblewrap making its sandbox. read
// gives a system setting's file, bwrap is the bubblewrap the node uses,
// profiles are the AppArmor profiles for it here (bwrapProfiles), and
// container says that this is one (inContainer).
func usernsFix(read func(path string) string, bwrap string, profiles []string, container bool) string {
	apparmor := read(usernsRestricted) == "1"
	ours := slices.Contains(profiles, nodeProfile)
	theirs := slices.DeleteFunc(slices.Clone(profiles), func(p string) bool { return p == nodeProfile })
	switch {
	case !container && apparmor && ours && len(theirs) > 0:
		// As after an upgrade of Ubuntu: with two profiles for one program
		// AppArmor applies neither.
		return "the system has its own AppArmor profile for bubblewrap (" + theirs[0] + "), and the node's clashes with it; remove the node's with 'sudo apparmor_parser -R " + nodeProfile + " && sudo rm " + nodeProfile + "'"
	case !container && apparmor && len(theirs) > 1:
		return "the system has more than one AppArmor profile for bubblewrap (" + strings.Join(theirs, ", ") + "), and AppArmor may apply none of them; keep one"
	case !container && apparmor && len(profiles) > 0:
		// The node's next to the system's would stop both.
		return "AppArmor refuses user namespaces to programs without a profile, and " + profiles[0] + " is there for bubblewrap; load it with 'sudo apparmor_parser -r " + profiles[0] + "', and add no second one. If it is loaded, 'sudo journalctl -k --grep apparmor' shows what it refuses"
	case container && apparmor:
		return containerFix + ", and make sure the container's host has one AppArmor profile for /usr/bin/bwrap, its own or the node's"
	case container:
		return containerFix
	case apparmor && bwrap != packagedBwrap:
		return "AppArmor refuses user namespaces to programs without a profile, and has none for " + bwrap + "; install the bubblewrap package, whose " + packagedBwrap + " the node uses first, and the node's AppArmor profile for it (the Linux packages ship it)"
	case apparmor:
		return "AppArmor refuses user namespaces to programs without a profile; install the node's AppArmor profile for /usr/bin/bwrap (the Linux packages ship it)"
	case read("/proc/sys/user/max_user_namespaces") == "0":
		return "user namespaces are off; set the user.max_user_namespaces sysctl above 0"
	case read("/proc/sys/kernel/unprivileged_userns_clone") == "0":
		return "unprivileged user namespaces are off; set the kernel.unprivileged_userns_clone sysctl to 1"
	}
	return "check that bubblewrap can make user namespaces here"
}

// systemSetting reads the setting at path, or "" where there is none.
func systemSetting(path string) string {
	b, _ := os.ReadFile(path)
	return strings.TrimSpace(string(b))
}

// packagedBwrap is the bubblewrap of the system's package, which the node's
// AppArmor profile is for.
const packagedBwrap = "/usr/bin/bwrap"

func bwrapPath() (string, error) {
	// A fixed path, as Codex does: a bwrap earlier in PATH is not trusted.
	for _, p := range []string{packagedBwrap, "/usr/local/bin/bwrap"} {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", &Unavailable{
		Reason: "bubblewrap is not installed",
		Fix:    "install the bubblewrap package (/usr/bin/bwrap)",
	}
}

// Prepare makes the run's sandbox: its mount plan, its placeholders, and
// its network ends on the node.
func (p *Policy) Prepare() (*Run, error) {
	if err := owned(); err != nil {
		return nil, err
	}
	return p.prepare()
}

// prepare is Prepare in any process: only a run that holds no path of its
// own, as Available's, may be prepared outside the owner, and hold
// refuses any other there.
func (p *Policy) prepare() (*Run, error) {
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
	plan, err := r.plan(p, system)
	if err != nil {
		return nil, err
	}
	var remount []string
	for _, m := range plan {
		switch m.kind {
		case ruleRead, ruleProtect:
			args = append(args, "--ro-bind", m.path, m.path)
		case ruleWrite:
			args = append(args, "--bind", m.path, m.path)
		case ruleDeny:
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

	r.cfg = initConfig{Run: runID(), Landlock: !p.Nested || p.landlockNested, Nested: p.Nested, Read: clean(p.Read), Write: clean(p.Write)}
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
				return nil, errClosed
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
	b, _ := json.Marshal(r.cfg)
	r.enc = base64.StdEncoding.EncodeToString(b)
	ok = true
	return r, nil
}

// plan is the run's whole mount tree in one list, parents before
// children, so that each path's rule lands on top of its parent's and
// nothing bound later undoes one bound earlier. It translates the
// policy's rules: read-only and protected paths bound read-only, writable
// ones writable, denied ones hidden, and the pins between protected paths
// and their writable path bound in place. Only then are placeholders made
// for the denied and protected paths that are missing.
func (r *Run) plan(p *Policy, system []string) ([]entry, error) {
	base := newRules(p, system, nil)
	names, err := protectCandidates(p, base)
	if err != nil {
		return nil, err
	}
	rs := newRules(p, system, names)
	for _, e := range rs.list() {
		switch e.kind {
		case ruleDeny:
			// A missing denied path the run could see once it is
			// made: only one the caller names as a directory gets a
			// placeholder, so that whatever is made there stays
			// hidden; any other would take the place of a file or
			// socket a service is to make.
			top, err := r.hold(e.path, true, e.dir)
			if errors.Is(err, errWouldMake) {
				return nil, fmt.Errorf("sandbox: denied %s isn't there, and the run would see it once it is made: deny it as a directory (%s/) to hold its place, or deny what holds it", e.path, e.path)
			}
			if err != nil {
				return nil, fmt.Errorf("sandbox: placeholder for denied %s: %w", e.path, err)
			}
			rs.move(e.path, top)
		case ruleProtect:
			top, err := r.hold(e.path, e.dir, true)
			if err != nil {
				return nil, fmt.Errorf("sandbox: placeholder for %s: %w", e.path, err)
			}
			rs.move(e.path, top)
		}
	}
	for _, m := range rs.pins() {
		rs.set(m, ruleWrite)
	}
	list := rs.list()
	var paths []string
	for _, e := range list {
		paths = append(paths, e.path)
	}
	// A placeholder the run mounts in any way stays until it closes.
	if err := r.countMounts(paths); err != nil {
		return nil, err
	}
	return list, nil
}

// Command gives the command that runs argv inside the run's sandbox, with
// env as its whole environment and the run's proxy variables in place of
// any it has. argv[0] must be an absolute path. Start it with Run.Start:
// started any other way, its sandbox runs no program. A run may give any
// number of commands, one after another or together.
func (r *Run) Command(env []string, argv ...string) (*exec.Cmd, error) {
	return r.CommandContext(context.Background(), env, argv...)
}

// CommandContext is Command, killed as exec.CommandContext kills when ctx
// is done.
func (r *Run) CommandContext(ctx context.Context, env []string, argv ...string) (*exec.Cmd, error) {
	if err := checkArgv(argv); err != nil {
		return nil, err
	}
	if err := r.life.join(func() error { return nil }); err != nil {
		return nil, err
	}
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
	args = append(args, "--", insideInit, initArg, r.enc, "--")
	// bwrap's own environment carries nothing of the node's: --clearenv
	// starts the run from the list above.
	cmd := exec.CommandContext(ctx, r.bwrap, append(args, argv...)...)
	cmd.Env = []string{}
	return cmd, nil
}

// Start starts cmd, a command the run gave, or a copy of one, with
// start, or cmd.Start where start is nil: a launcher that starts cmd its
// own way passes its start, which must not call the run's methods. The
// run follows cmd's sandbox from before start is called, so Close stops
// it whatever start does, a panic included. A run that is closing or
// closed starts none (errClosed), and a Close made while Start runs waits
// for it. A command another run gave is refused (errNotGiven). cmd must
// have no ExtraFiles: the sandbox's first one is the run's (handoffFD).
func (r *Run) Start(cmd *exec.Cmd, start func() error) error {
	if !r.gave(cmd) {
		return errNotGiven
	}
	if len(cmd.ExtraFiles) != 0 {
		return errors.New("sandbox: the command has files of its own past standard error")
	}
	if start == nil {
		start = cmd.Start
	}
	return r.life.join(func() error {
		w, err := newSandboxWatch(!r.holdsNothing)
		if err != nil {
			return err
		}
		r.sandboxes = append(r.sandboxes, w)
		cmd.ExtraFiles = []*os.File{w.child}
		defer func() {
			cmd.ExtraFiles = nil
			// The sandbox has its own copy, if it started: the run's
			// goes, so that the hand-over ends when the sandbox does.
			w.child.Close()
		}()
		return start()
	})
}

// gave says whether cmd is a command the run gave (CommandContext): its
// bubblewrap with the run's mounts and the run's init configuration,
// whatever environment and program it has.
func (r *Run) gave(cmd *exec.Cmd) bool {
	a := cmd.Args
	n := len(r.args)
	if cmd.Path != r.bwrap || len(a) < n+2 || !slices.Equal(a[1:n+1], r.args) || a[n+1] != "--clearenv" {
		return false
	}
	i := n + 2
	for i+2 < len(a) && a[i] == "--setenv" {
		i += 3
	}
	return len(a) > i+4 && a[i] == "--" && a[i+1] == insideInit && a[i+2] == initArg && a[i+3] == r.enc && a[i+4] == "--"
}

// protectCandidates are the paths under the Write paths that match
// ProtectNames when the run starts. Only what the run may write is
// searched: a directory read-only or hidden from it is left unread.
func protectCandidates(p *Policy, rs *rules) ([]planned, error) {
	if len(p.ProtectNames) == 0 {
		return nil, nil
	}
	var out []planned
	for _, w := range rs.write {
		err := filepath.WalkDir(w, func(path string, d fs.DirEntry, err error) error {
			if k, _ := rs.holder(path); k != ruleWrite {
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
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
