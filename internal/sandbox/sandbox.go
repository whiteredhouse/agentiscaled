// Package sandbox is a feasibility spike of the node's own sandbox for a
// whole agent CLI: the CLI process, its file tools, every command it starts
// and its own network traffic. Nothing in the node uses it yet.
//
// One policy model, two mechanisms:
//
//   - Linux: bubblewrap builds the namespaces and the mount tree, then an
//     init (this binary, re-executed) bridges the egress proxy into the
//     run's network namespace, and a second re-exec applies Landlock and a
//     seccomp filter on the thread that execs the CLI.
//   - macOS: /usr/bin/sandbox-exec with a generated (deny default) Seatbelt
//     profile, checked by the kernel at every file operation.
//
// The run reaches the network only through Proxy, an HTTP proxy the node
// owns, which allows listed hosts and refuses private addresses.
package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Policy says what one run may reach.
type Policy struct {
	// Read lists paths the run may read and execute. Every other path is
	// invisible (Linux) or refused (macOS), and so is every file created
	// under one later. System directories are added by the platform code.
	Read []string
	// Write lists paths the run may read and change.
	Write []string
	// Protect lists paths under Write that stay read-only, such as
	// <dir>/.git/config and <dir>/.git/hooks. A path ending in a slash is a
	// directory. The kernel checks them at every write on both platforms,
	// also when they do not exist when the run starts.
	Protect []string
	// ProtectNames lists path suffixes, such as ".git/config", refused for
	// writing at any depth under Write, including in directories the run
	// creates. macOS checks them at every write. Linux can only hold the
	// ones that exist when the run starts (see Gaps).
	ProtectNames []string
	// Env is the run's whole environment. The proxy variables are added.
	Env []string
	// Dir is the working directory.
	Dir string
	// Proxy carries the run's HTTP and HTTPS traffic. Nil means no
	// network at all.
	Proxy *Proxy
	// Nested lets the CLI start a sandbox of its own inside this one, as
	// Codex does on Linux. On Linux the run then keeps user namespaces
	// and mounts, and Landlock holds no file rules, because a Landlock
	// domain with file rules refuses every mount. Seatbelt cannot nest at
	// all (see Gaps), so macOS refuses it.
	Nested bool

	// landlockNested keeps Landlock file rules with Nested, for a test
	// that shows they refuse the inner sandbox's mounts.
	landlockNested bool
}

// ErrUnsupported says this platform has no sandbox here.
var ErrUnsupported = errors.New("sandbox: not supported on this platform")

// clean resolves symlinks in each path (Seatbelt matches resolved paths, and
// a bind of a symlink binds its target), drops duplicates and sorts parents
// before children, so that a child's bind lands on top of its parent's.
func clean(paths []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range paths {
		p = filepath.Clean(p)
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		di, dj := strings.Count(out[i], "/"), strings.Count(out[j], "/")
		if di != dj {
			return di < dj
		}
		return out[i] < out[j]
	})
	return out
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
