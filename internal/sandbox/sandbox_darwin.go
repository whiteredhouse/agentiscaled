package sandbox

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"regexp"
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

// Run is one sandboxed command and what it holds open on the node.
type Run struct {
	Cmd     *exec.Cmd
	Profile string
	cleanup []func()
}

// Close stops the run's proxy. Call it after Cmd has ended.
func (r *Run) Close() {
	for i := len(r.cleanup) - 1; i >= 0; i-- {
		r.cleanup[i]()
	}
	r.cleanup = nil
}

// Main has nothing to do on macOS: sandbox-exec applies the profile.
func Main() {}

// Available says whether runs can start here. It fails when this process
// already runs under Seatbelt, because a sandboxed process can apply no
// other profile (sandbox_apply fails, sandbox-exec exits 71).
func Available() error {
	if _, err := os.Stat(sandboxExec); err != nil {
		return errors.New("sandbox: " + sandboxExec + " is missing")
	}
	out, err := exec.Command(sandboxExec, "-p", "(version 1)(allow default)", "/usr/bin/true").CombinedOutput()
	if err != nil {
		return fmt.Errorf("sandbox: this process already runs in a sandbox (%v: %s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Command prepares argv to run under sandbox-exec. The caller starts
// r.Cmd, waits for it, then calls r.Close.
func (p *Policy) Command(argv ...string) (*Run, error) {
	if len(argv) == 0 {
		return nil, errors.New("sandbox: no command")
	}
	if p.Nested {
		return nil, errors.New("sandbox: Seatbelt cannot nest; leave the CLI's own sandbox as the only layer")
	}
	r := &Run{}
	env := append([]string{}, p.Env...)
	port := 0
	if p.Proxy != nil {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		if p.Proxy.Token == "" {
			p.Proxy.Token = token()
		}
		srv := p.Proxy.Serve(ln)
		r.cleanup = append(r.cleanup, func() { srv.Close() })
		port = ln.Addr().(*net.TCPAddr).Port
		env = append(env, p.Proxy.Env(ln.Addr().String())...)
	}
	r.Profile = p.profile(port)
	r.Cmd = exec.Command(sandboxExec, append([]string{"-p", r.Profile, "--"}, argv...)...)
	r.Cmd.Env = env
	r.Cmd.Dir = p.Dir
	return r, nil
}

func token() string {
	b := make([]byte, 16)
	f, err := os.Open("/dev/urandom")
	if err == nil {
		f.Read(b)
		f.Close()
	}
	return fmt.Sprintf("%x", b)
}

func sbplString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// profile is a (deny default) profile: start from nothing, as Pillar's
// Antigravity escape showed an allow-default one cannot be closed.
// Seatbelt checks every rule at every operation, so a file created after
// the run starts is held like any other; for writes the last matching rule
// wins, so the protect denies come after the write allows.
func (p *Policy) profile(port int) string {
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
	w(`(allow file-read* file-write* file-ioctl (literal "/dev/ptmx") (regex #"^/dev/ttys[0-9]+$"))`)
	w(`(allow file-write-data (literal "/dev/null") (literal "/dev/zero") (literal "/dev/dtracehelper"))`)
	w(`(allow file-ioctl (literal "/dev/dtracehelper"))`)
	// What a TLS client and the user database lookup need. Apple's curl
	// checks certificates it cannot place with TrustEvaluationAgent, and
	// fails silently (no violation report) without it.
	w(`(allow mach-lookup (global-name "com.apple.SecurityServer") (global-name "com.apple.securityd.xpc") (global-name "com.apple.SystemConfiguration.configd") (global-name "com.apple.SystemConfiguration.DNSConfiguration") (global-name "com.apple.networkd") (global-name "com.apple.trustd") (global-name "com.apple.trustd.agent") (global-name "com.apple.ocspd") (global-name "com.apple.TrustEvaluationAgent") (global-name "com.apple.system.opendirectoryd.libinfo") (global-name "com.apple.system.notification_center") (global-name "com.apple.logd") (global-name "com.apple.diagnosticd") (global-name "com.apple.sysmond") (global-name "com.apple.PowerManagement.control"))`)
	w("(deny file-mount file-unmount)")
	w(`(deny mach-lookup (global-name "com.apple.coreservices.appleevents") (global-name "com.apple.lsd.mapdb"))`)

	read := clean(append(append([]string{}, systemRead...), p.Read...))
	for _, r := range read {
		w("(allow file-read* (subpath %s))", sbplString(r))
	}
	write := clean(p.Write)
	for _, r := range write {
		w("(allow file-read* file-write* (subpath %s))", sbplString(r))
	}
	var protect []string
	for _, r := range p.Protect {
		protect = append(protect, strings.TrimSuffix(resolveMissing(r), "/"))
	}
	for _, r := range protect {
		w("(deny file-write* (subpath %s))", sbplString(r))
	}
	for _, a := range clean(pins(protect, write)) {
		w("(deny file-write* (literal %s))", sbplString(a))
	}
	for _, n := range p.ProtectNames {
		parts := strings.Split(strings.Trim(n, "/"), "/")
		for _, root := range write {
			// The name itself and every prefix of it: creating, removing or
			// renaming .git, or .git/hooks, is refused too, else a whole
			// directory could be swapped in or out under the name.
			for i := range parts {
				re := "^" + regexp.QuoteMeta(root) + "/(.*/)?" + regexp.QuoteMeta(strings.Join(parts[:i+1], "/"))
				if i == len(parts)-1 {
					re += "(/.*)?$"
				} else {
					re += "$"
				}
				w("(deny file-write* (regex %s))", sbplRegex(re))
			}
		}
	}
	if port > 0 {
		w(`(allow network-outbound (remote ip "localhost:%d"))`, port)
	}
	return b.String()
}

func sbplRegex(re string) string {
	return `#"` + strings.ReplaceAll(re, `"`, `\"`) + `"`
}
