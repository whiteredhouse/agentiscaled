// Package sandbox runs an agent's whole CLI in a sandbox the node makes
// for one run: the CLI process, its built-in file tools, every command it
// starts and its own network traffic. It is the mechanism behind the os
// isolation level of the runtime standard (RT-LVL-1 to RT-LVL-5).
//
// One policy model, two mechanisms:
//
//   - Linux: bubblewrap builds the namespaces and the mount tree, an init
//     (the node's binary, re-executed) bridges the run's network into its
//     network namespace, and a second re-exec applies Landlock and a
//     seccomp filter on the thread that execs the CLI.
//   - macOS: /usr/bin/sandbox-exec with a generated deny-default Seatbelt
//     profile, which the kernel checks at every operation.
//
// The run has no network of its own. It reaches the internet only through
// the proxy the caller serves on the run's own listener (Network.Proxy),
// and the node's servers made for the run only through forwards
// (Network.Forward), each a connection the run owns and Close ends.
package sandbox

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Policy says what one run may reach.
type Policy struct {
	// Read lists paths the run may read and execute. Every other path is
	// invisible (Linux) or refused (macOS), and so is every file created
	// under one later. System directories are added by the platform code.
	Read []string
	// Write lists paths the run may read and change. A read-only run
	// lists its directory under Read instead, so the sandbox holds it
	// read-only whatever the CLI's own settings say.
	Write []string
	// Protect lists paths under Write that stay read-only, such as
	// <dir>/.git/config. A path ending in a slash is a directory. On
	// Linux a path missing at start gets an empty placeholder, held for
	// every run of this process that needs it and removed when the last
	// one closes if it is still empty, so it can't be created either;
	// macOS refuses the path itself at every write.
	Protect []string
	// ProtectNames lists relative path patterns refused for writing under
	// every Write path, at any depth, such as ".git/config". A segment "*"
	// matches one path segment and "**" any number. macOS checks them at
	// every write, also in directories the run creates. Linux holds the
	// ones that exist when the run starts.
	ProtectNames []string
	// Deny lists paths the run may neither read nor write, even where they
	// lie under Read or Write: the node's data folder, its sockets,
	// ~/.ssh. A Read or Write path under a Deny path is visible again;
	// nothing else under it is, a protected path included. A Deny path
	// missing at start stays hidden when it is made during the run: on
	// Linux it is taken as a directory and gets a placeholder as Protect
	// paths do.
	//
	// At the same path the stricter rule wins (Deny, then Read, then
	// Write), and a deeper path's rule wins over its parent's, on both
	// platforms.
	Deny []string
	// Dir is the working directory.
	Dir string
	// Network is how the run reaches anything outside it. Nil means no
	// network at all.
	Network *Network
	// Nested lets the CLI start a sandbox of its own inside this one, as
	// Codex does on Linux. On Linux the run then keeps user namespaces
	// and mounts, and Landlock holds no file rules, because a Landlock
	// domain with file rules refuses every mount. Seatbelt can't nest, so
	// macOS refuses it.
	Nested bool

	// landlockNested keeps Landlock file rules with Nested, for a test
	// that shows they refuse the inner sandbox's mounts.
	landlockNested bool
}

// Network is the run's way out.
type Network struct {
	// Proxy is given the listener the run's HTTP and HTTPS proxy traffic
	// arrives on, made for this run alone: on Linux a socket mounted into
	// this run's sandbox only, on macOS a loopback port only this run's
	// profile may reach. The caller serves its proxy on it, and owns the
	// connections it accepts. Close closes the listener.
	Proxy func(ln net.Listener)
	// Credential is the password of user "run" in the proxy address the
	// run is given. The proxy checks it, so that a connection on a
	// listener is the run's, also where other local processes could
	// reach the port.
	Credential string
	// Forward lists addresses on the node's loopback (host:port) the run
	// may reach directly: the node's servers made for the run, such as
	// its network endpoint. Run.Addr gives the address the run uses for
	// each. NO_PROXY covers them.
	Forward []string
}

// ErrUnsupported says this platform has no sandbox.
var ErrUnsupported = errors.New("sandbox: not supported on this platform")

// Unavailable is why the sandbox can't start on this machine, with what
// would fix it.
type Unavailable struct {
	Reason string
	Fix    string
}

func (e *Unavailable) Error() string {
	if e.Fix == "" {
		return "sandbox: " + e.Reason
	}
	return "sandbox: " + e.Reason + ": " + e.Fix
}

// check refuses a policy the platform code can't hold as written.
func (p *Policy) check() error {
	allowed := clean(append(append([]string{}, p.Read...), p.Write...))
	for _, d := range clean(p.Deny) {
		for _, a := range allowed {
			if a == d {
				return fmt.Errorf("sandbox: %s is both allowed and denied", d)
			}
		}
	}
	for _, n := range p.ProtectNames {
		if n == "" || strings.HasPrefix(n, "/") || strings.Contains(n, "..") {
			return fmt.Errorf("sandbox: protected name %q must be a relative pattern", n)
		}
	}
	if n := p.Network; n != nil && n.Proxy != nil && n.Credential == "" {
		return errors.New("sandbox: a proxy needs a credential")
	}
	return nil
}

// checkArgv refuses a command the run could have swapped.
func checkArgv(argv []string) error {
	if len(argv) == 0 {
		return errors.New("sandbox: no command")
	}
	if !filepath.IsAbs(argv[0]) {
		// The node resolves the CLI once, to a file the run can't write
		// (RT-LVL-2); a name looked up on the run's PATH could be one the
		// run made.
		return fmt.Errorf("sandbox: the command must be an absolute path, not %q", argv[0])
	}
	return nil
}

// proxyEnv is what a run needs to send its traffic to the proxy at
// hostport. Loopback stays direct: inside the run it is the run's own,
// and the forwards are there.
func proxyEnv(credential, hostport string) []string {
	u := "http://run:" + credential + "@" + hostport
	no := "localhost,127.0.0.1,::1"
	return []string{
		"HTTP_PROXY=" + u, "HTTPS_PROXY=" + u, "ALL_PROXY=" + u,
		"http_proxy=" + u, "https_proxy=" + u, "all_proxy=" + u,
		"NO_PROXY=" + no, "no_proxy=" + no,
		// Node's fetch ignores the variables above without this.
		"NODE_USE_ENV_PROXY=1",
	}
}

// withoutKeys drops the variables proxyEnv sets from env, so that the
// run's own can't point around the proxy.
func withoutKeys(env []string, keys []string) []string {
	drop := map[string]bool{}
	for _, k := range keys {
		drop[k] = true
	}
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[k] {
			out = append(out, kv)
		}
	}
	return out
}

var proxyKeys = []string{
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy",
	"NO_PROXY", "no_proxy", "NODE_USE_ENV_PROXY",
}

// protectedUnder keeps the Protect paths that lie at or under a writable
// root (at the same path the stricter rule wins, so one at the root holds
// it read-only):
// the rest are read-only already, and need no placeholder.
func protectedUnder(protect, write []string) []string {
	var out []string
	for _, raw := range protect {
		p := resolveMissing(raw)
		for _, w := range write {
			if under(p, w) {
				if strings.HasSuffix(raw, "/") {
					p += "/"
				}
				out = append(out, p)
				break
			}
		}
	}
	return out
}

// clean resolves symlinks in each path (Seatbelt matches resolved paths,
// and a bind of a symlink binds its target), drops duplicates and sorts
// parents before children, so that a child's rule lands on top of its
// parent's.
func clean(paths []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range paths {
		p = resolveMissing(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sortByDepth(out)
	return out
}

func sortByDepth(paths []string) {
	sort.SliceStable(paths, func(i, j int) bool {
		di, dj := depth(paths[i]), depth(paths[j])
		if di != dj {
			return di < dj
		}
		return paths[i] < paths[j]
	})
}

func depth(p string) int {
	if p == "/" {
		return 0
	}
	return strings.Count(p, "/")
}

// resolveMissing resolves symlinks in the longest existing prefix of p, so
// a path that does not exist yet still names the place it will be created.
func resolveMissing(p string) string {
	p = filepath.Clean(p)
	var rest []string
	for cur := p; ; cur = filepath.Dir(cur) {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(append([]string{r}, rest...)...)
		}
		if cur == filepath.Dir(cur) {
			return p
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
	}
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// under says whether p is root or lies under it.
func under(p, root string) bool {
	return p == root || root == "/" || strings.HasPrefix(p, root+"/")
}

// pins gives the directories between a protected path and the writable
// root it lies in. Each must not be renamed or removed either, else the
// run could move the protected path's parent aside, make a new one under
// the old name and write a fresh file there: Linux makes each a mount
// point (renaming one fails with EBUSY), macOS denies writes to each.
func pins(protected []string, roots []string) []string {
	var out []string
	for _, p := range protected {
		p = filepath.Clean(p)
		var root string
		for _, r := range roots {
			if strings.HasPrefix(p, r+"/") && len(r) > len(root) {
				root = r
			}
		}
		if root == "" {
			continue
		}
		for a := filepath.Dir(p); a != root && len(a) > len(root); a = filepath.Dir(a) {
			out = append(out, a)
		}
	}
	return out
}

// nameRegex turns a ProtectNames pattern into a regular expression over
// the part of a path below a Write root: the name at any depth, and
// everything under it.
func nameRegex(pattern string) string {
	var b strings.Builder
	b.WriteString("(.*/)?")
	for i, seg := range strings.Split(strings.Trim(pattern, "/"), "/") {
		if i > 0 {
			b.WriteString("/")
		}
		switch seg {
		case "*":
			b.WriteString("[^/]+")
		case "**":
			b.WriteString(".+")
		default:
			b.WriteString(regexp.QuoteMeta(seg))
		}
	}
	return b.String()
}

// matchesName says whether rel, a path below a Write root, is a protected
// name itself (not something under it).
func matchesName(rel, pattern string) bool {
	re := regexp.MustCompile("^" + nameRegex(pattern) + "$")
	return re.MatchString(rel)
}
