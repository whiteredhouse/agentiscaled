package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// sandboxExec is fixed, as in Codex: one earlier in PATH is not trusted.
const sandboxExec = "/usr/bin/sandbox-exec"

// systemRead is what every run may read. Seatbelt matches resolved paths,
// so /etc, /tmp and /var appear as /private/....
var systemRead = []string{
	"/usr", "/bin", "/sbin", "/System", "/Library", "/private/etc",
	"/private/var/db/timezone", "/private/var/db/dyld", "/dev",
	// The Security framework's message store, which TLS trust checks read.
	"/private/var/db/mds",
	"/opt/homebrew", "/usr/local",
}

// Run is one sandbox and what it holds open on the node. Make it with
// Policy.Prepare, start each command Command gives with Start, and Close the run
// once the command has ended or is to be stopped. Its methods may be
// called from any goroutine; see runState for how Close and Start meet.
type Run struct {
	// Profile is the run's Seatbelt profile.
	Profile string
	// id is the run's runID.
	id string
	// proxyEnv is what the run needs to reach its proxy.
	proxyEnv []string
	dir      string
	addrs    map[string]string
	conns    conns
	life     lifecycle
}

// Addr gives the address the run uses for a Forward target.
func (r *Run) Addr(target string) string { return r.addrs[target] }

// Close ends the run's hold on the node: its proxy listener, its forwards
// and every connection on them, and the run gives no command after. It
// doesn't stop the run's processes; the launcher does. macOS needs no
// placeholders, so nothing waits on them. Close may be called more than
// once, from any goroutine: as on Linux, the first does the work, one
// made meanwhile returns once it has finished, and a later one at once.
func (r *Run) Close() {
	r.life.close(nil, r.conns.close)
}

// Main has nothing to do on macOS: sandbox-exec applies the profile.
func Main() {}

// Available says whether runs can start here. It fails when this process
// already runs under Seatbelt, because a sandboxed process can apply no
// other profile (sandbox_apply fails, sandbox-exec exits 71).
func Available() error {
	if _, err := os.Stat(sandboxExec); err != nil {
		return &Unavailable{Reason: sandboxExec + " is missing"}
	}
	out, err := exec.Command(sandboxExec, "-p", "(version 1)(allow default)", "/usr/bin/true").CombinedOutput()
	if err != nil {
		return &Unavailable{
			Reason: fmt.Sprintf("this process already runs in a sandbox (%v: %s)", err, strings.TrimSpace(string(out))),
			Fix:    "run the node outside any sandbox; macOS lets a sandboxed process start no other",
		}
	}
	return nil
}

// CanNest is false: a process in Seatbelt can start no other sandbox.
func CanNest() (bool, error) { return false, nil }

// Prepare makes the run's profile and its network ends on the node.
func (p *Policy) Prepare() (*Run, error) {
	if err := owned(); err != nil {
		return nil, err
	}
	if err := p.check(); err != nil {
		return nil, err
	}
	if p.Nested {
		return nil, errors.New("sandbox: Seatbelt can't nest; leave the CLI's own sandbox off")
	}
	r := &Run{dir: p.Dir, addrs: map[string]string{}, id: runID()}
	ok := false
	defer func() {
		if !ok {
			r.Close()
		}
	}()
	var ports []int
	if n := p.Network; n != nil {
		if n.Proxy != nil {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			if !r.conns.listen(ln) {
				return nil, errClosed
			}
			n.Proxy(ln)
			ports = append(ports, ln.Addr().(*net.TCPAddr).Port)
			r.proxyEnv = proxyEnv(n.Credential, ln.Addr().String())
		}
		for _, target := range n.Forward {
			if _, _, err := net.SplitHostPort(target); err != nil {
				return nil, fmt.Errorf("sandbox: forward %q: %w", target, err)
			}
			// A port of the run's own, so that its connections are the
			// run's and Close ends them, rather than the server's own.
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return nil, err
			}
			r.conns.forward(ln, target)
			ports = append(ports, ln.Addr().(*net.TCPAddr).Port)
			r.addrs[target] = ln.Addr().String()
		}
	}
	r.Profile = p.profile(ports)
	ok = true
	return r, nil
}

// Command gives the command that runs argv inside the run's sandbox, with
// env as its whole environment and the run's proxy variables in place of
// any it has. argv[0] must be an absolute path. A run may give any number
// of commands, one after another or together.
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
	if r.proxyEnv != nil {
		env = append(withoutKeys(env, proxyKeys), r.proxyEnv...)
	}
	cmd := exec.CommandContext(ctx, sandboxExec, append(r.sandboxArgs(), argv...)...)
	cmd.Env = append([]string{}, env...)
	cmd.Dir = r.dir
	return cmd, nil
}

// Start starts cmd, a command the run gave, or a copy of one, with
// start, or cmd.Start where start is nil, as on Linux: a run that is
// closing or closed starts none (errClosed), a Close made while Start
// runs waits for it, and a command another run gave is refused
// (errNotGiven).
func (r *Run) Start(cmd *exec.Cmd, start func() error) error {
	if !r.gave(cmd) {
		return errNotGiven
	}
	if start == nil {
		start = cmd.Start
	}
	return r.life.join(start)
}

// sandboxArgs are sandbox-exec's arguments before the program: the run's
// profile, and its runID as a parameter the profile doesn't read, which
// makes each run's commands its own.
func (r *Run) sandboxArgs() []string {
	return []string{"-D", "AGENTISCALE_RUN=" + r.id, "-p", r.Profile, "--"}
}

// gave says whether cmd is a command the run gave (CommandContext).
func (r *Run) gave(cmd *exec.Cmd) bool {
	want := r.sandboxArgs()
	return cmd.Path == sandboxExec && len(cmd.Args) > len(want) && slices.Equal(cmd.Args[1:len(want)+1], want)
}

// Credential makes a random proxy credential for one run.
func Credential() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func sbplString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// profile is a (deny default) profile: start from nothing, as Pillar's
// Antigravity escape showed an allow-default one cannot be closed.
// Seatbelt checks every rule at every operation, so a file created after
// the run starts is held like any other; for writes the last matching rule
// wins, so the protect denies come after the write allows.
func (p *Policy) profile(ports []int) string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	w("(version 1)")
	w("(deny default)")
	w("(allow process-exec process-fork)")
	w("(allow signal (target same-sandbox))")
	w("(allow process-info* (target same-sandbox))")
	// Names and sizes of any path, so a program can walk to a file it may
	// read (realpath, module lookup); not the contents.
	w("(allow file-read-metadata)")
	// Every process opens / itself at start and aborts if refused; that
	// lists the top-level names, not what is under them.
	w(`(allow file-read-data (literal "/"))`)
	w("(allow sysctl-read)")
	// dyld writes this one at every exec on Apple silicon (Codex allows it).
	w(`(allow sysctl-write (sysctl-name "kern.grade_cputype"))`)
	w(`(allow iokit-open (iokit-registry-entry-class "RootDomainUserClient"))`)
	w("(allow user-preference-read)")
	w("(allow ipc-posix-sem ipc-posix-shm)")
	w("(allow pseudo-tty)")
	// What a TLS client and the user database lookup need. Apple's curl
	// checks certificates it cannot place with TrustEvaluationAgent, and
	// fails silently (no violation report) without it.
	w(`(allow mach-lookup (global-name "com.apple.SecurityServer") (global-name "com.apple.securityd.xpc") (global-name "com.apple.SystemConfiguration.configd") (global-name "com.apple.SystemConfiguration.DNSConfiguration") (global-name "com.apple.networkd") (global-name "com.apple.trustd") (global-name "com.apple.trustd.agent") (global-name "com.apple.ocspd") (global-name "com.apple.TrustEvaluationAgent") (global-name "com.apple.system.opendirectoryd.libinfo") (global-name "com.apple.system.notification_center") (global-name "com.apple.logd") (global-name "com.apple.diagnosticd") (global-name "com.apple.sysmond") (global-name "com.apple.PowerManagement.control"))`)
	w("(deny file-mount file-unmount)")
	w(`(deny mach-lookup (global-name "com.apple.coreservices.appleevents") (global-name "com.apple.lsd.mapdb"))`)

	// The policy's rules, parents first: for the same operation the last
	// matching rule wins, so a path's rule holds over its parent's, as a
	// mount does on Linux. A read-only or protected path refuses writes
	// too, else a writable parent's allow would still hold under it.
	rs := newRules(p, systemRead, nil)
	write := rs.write
	list := rs.list()
	var paths []string
	for _, e := range list {
		paths = append(paths, e.path)
	}
	var denied []string
	for _, e := range list {
		r := e.path
		switch e.kind {
		case ruleRead, ruleProtect:
			w("(allow file-read* (subpath %s))", sbplString(r))
			w("(deny file-write* (subpath %s))", sbplString(r))
		case ruleWrite:
			w("(allow file-read* file-write* (subpath %s))", sbplString(r))
			// Refinements of this path's own rule. Each leaves out every
			// deeper path with a rule of its own, so that the deeper rule
			// holds there alone: a later rule doesn't override an earlier,
			// more specific one in Seatbelt.
			var deeper strings.Builder
			for _, q := range paths {
				if strings.HasPrefix(q, r+"/") {
					fmt.Fprintf(&deeper, " (require-not (subpath %s))", sbplString(q))
				}
			}
			for _, base := range doubleStarBases(p.ProtectNames) {
				re := "^" + regexp.QuoteMeta(r) + "/" + nameRegex(base) + "/"
				// Under a "**" prefix, such as .git/modules/**, Git's
				// objects, refs, index and logs stay writable: what is
				// refused is making or moving in a directory, which could
				// bring a configuration with it, except inside objects,
				// refs and logs, where Git makes its own.
				w("(deny file-write-create (require-all (regex %s) (vnode-type DIRECTORY)%s))", sbplRegex(re+".+$"), deeper.String())
				w("(allow file-write-create (require-all (regex %s) (vnode-type DIRECTORY)%s))", sbplRegex(re+"(.+/)?(objects|refs|logs)/.+$"), deeper.String())
			}
		case ruleDeny:
			w("(deny file-read* file-write* (subpath %s))", sbplString(r))
			denied = append(denied, r)
		}
		// A path visible again under a denied one: its ancestors up to the
		// denied one keep their names, so that a program can walk to it.
		for _, d := range denied {
			if e.kind != ruleDeny && strings.HasPrefix(r, d+"/") {
				for a := filepath.Dir(r); len(a) >= len(d); a = filepath.Dir(a) {
					w("(allow file-read-metadata (literal %s))", sbplString(a))
				}
			}
		}
	}
	// The devices a program writes, after the read-only /dev.
	w(`(allow file-read* file-write* file-ioctl (literal "/dev/ptmx") (regex #"^/dev/ttys[0-9]+$"))`)
	w(`(allow file-write-data (literal "/dev/null") (literal "/dev/zero") (literal "/dev/dtracehelper"))`)
	w(`(allow file-ioctl (literal "/dev/dtracehelper"))`)
	for _, a := range rs.pins() {
		w("(deny file-write* (literal %s))", sbplString(a))
	}
	for _, n := range p.ProtectNames {
		parts := strings.Split(strings.Trim(n, "/"), "/")
		for _, root := range write {
			// The name itself and every prefix of it: creating, removing or
			// renaming .git, or .git/hooks, is refused too, else a whole
			// directory could be swapped in or out under the name.
			for i := range parts {
				if parts[i] == "**" {
					continue // held with the writable path's rule
				}
				re := "^" + regexp.QuoteMeta(root) + "/" + nameRegex(strings.Join(parts[:i+1], "/"))
				if i == len(parts)-1 {
					re += "(/.*)?$"
				} else {
					re += "$"
				}
				w("(deny file-write* (regex %s))", sbplRegex(re))
			}
		}
	}
	for _, port := range ports {
		w(`(allow network-outbound (remote ip "localhost:%d"))`, port)
	}
	return b.String()
}

// doubleStarBases are the prefixes of the ProtectNames patterns that end
// before a "**" segment, such as .git/modules, each once.
func doubleStarBases(names []string) []string {
	var out []string
	for _, n := range names {
		parts := strings.Split(strings.Trim(n, "/"), "/")
		for i, part := range parts {
			if part == "**" && i > 0 {
				if b := strings.Join(parts[:i], "/"); !slices.Contains(out, b) {
					out = append(out, b)
				}
			}
		}
	}
	return out
}

func sbplRegex(re string) string {
	return `#"` + strings.ReplaceAll(re, `"`, `\"`) + `"`
}

// Recover makes this process the sandbox's owner, with its state in dir.
// Only the owner prepares runs. macOS makes no placeholders, so there is
// nothing to recover.
func Recover(dir string) error {
	owner.Lock()
	defer owner.Unlock()
	return claim(dir)
}
