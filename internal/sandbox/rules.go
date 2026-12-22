package sandbox

import (
	"path/filepath"
	"sort"
	"strings"
)

// ruleKind is what a path's own rule lets the run do there. At the same
// path the stricter one wins, in this order.
type ruleKind int

const (
	ruleWrite   ruleKind = iota // read and change
	ruleProtect                 // read only, under a path the run may write
	ruleRead                    // read only
	ruleDeny                    // neither
)

// rules is a policy's effective rule for every path it names, the one
// precedence both platforms hold: a path's own rule over its parent's,
// and at the same path the stricter one. The platform code only
// translates it, into a mount tree on Linux and a Seatbelt profile on
// macOS.
//
// What it leaves out holds by the rules it keeps: a denial nothing makes
// visible, or under a path hidden already, and a protected path under
// one the run can't write.
type rules struct {
	kinds map[string]ruleKind
	// dirs are the Deny and Protect paths the caller named as
	// directories, with a trailing slash.
	dirs map[string]bool
	// write is the Write list, resolved.
	write []string
}

// planned is a path a rule names, and whether the caller named it as a
// directory (a trailing slash).
type planned struct {
	path string
	dir  bool
}

// newRules resolves p over the system's read-only directories. names are
// the protected paths found for ProtectNames, where the platform finds
// them on disk.
func newRules(p *Policy, system []string, names []planned) *rules {
	r := &rules{kinds: map[string]ruleKind{}, dirs: map[string]bool{}, write: clean(p.Write)}
	for _, q := range clean(system) {
		r.set(q, ruleRead)
	}
	for _, q := range clean(p.Read) {
		r.set(q, ruleRead)
	}
	for _, q := range r.write {
		r.set(q, ruleWrite)
	}
	for _, d := range named(p.Deny) {
		if k, seen := r.holder(d.path); !seen || k == ruleDeny {
			continue // invisible, or hidden already
		}
		r.set(d.path, ruleDeny)
		r.dirs[d.path] = r.dirs[d.path] || d.dir
	}
	// Parents first, each set as it is taken, so that a protected path
	// under another is left out.
	protect := append(named(p.Protect), names...)
	sort.SliceStable(protect, func(i, j int) bool { return depth(protect[i].path) < depth(protect[j].path) })
	for _, c := range protect {
		if k, _ := r.holder(c.path); k != ruleWrite {
			continue // read-only or hidden already
		}
		r.set(c.path, ruleProtect)
		r.dirs[c.path] = r.dirs[c.path] || c.dir
	}
	return r
}

// named resolves a Deny or Protect list, parents first, each once.
func named(raw []string) []planned {
	var out []planned
	seen := map[string]int{}
	for _, s := range raw {
		p := resolveMissing(s)
		dir := strings.HasSuffix(s, "/")
		if i, ok := seen[p]; ok {
			out[i].dir = out[i].dir || dir
			continue
		}
		seen[p] = len(out)
		out = append(out, planned{p, dir})
	}
	sort.SliceStable(out, func(i, j int) bool { return depth(out[i].path) < depth(out[j].path) })
	return out
}

func (r *rules) set(path string, kind ruleKind) {
	if old, ok := r.kinds[path]; !ok || kind > old {
		r.kinds[path] = kind
	}
}

// holder is the rule that holds path: its own, or its nearest ruled
// ancestor's; false where nothing makes it visible.
func (r *rules) holder(path string) (ruleKind, bool) {
	best, kind := "", ruleKind(-1)
	for q, k := range r.kinds {
		if under(path, q) && (len(q) > len(best) || kind < 0) {
			best, kind = q, k
		}
	}
	return kind, kind >= 0
}

// access is what the run may do at path when it starts.
func (r *rules) access(path string) (read, write bool) {
	switch k, seen := r.holder(path); {
	case !seen || k == ruleDeny:
		return false, false
	case k == ruleWrite:
		return true, true
	}
	return true, false
}

// move puts the rule at from on to instead: a placeholder for a missing
// path may be an ancestor of it.
func (r *rules) move(from, to string) {
	if from == to {
		return
	}
	k := r.kinds[from]
	delete(r.kinds, from)
	r.set(to, k)
}

// entry is one path's rule.
type entry struct {
	path string
	kind ruleKind
	dir  bool
}

// list is every rule, parents first, so that each lands on top of its
// parent's.
func (r *rules) list() []entry {
	var paths []string
	for p := range r.kinds {
		paths = append(paths, p)
	}
	sortByDepth(paths)
	out := make([]entry, len(paths))
	for i, p := range paths {
		out[i] = entry{p, r.kinds[p], r.dirs[p]}
	}
	return out
}

// pins are the directories between each protected path and the writable
// path that holds it, that have no rule of their own: each is writable
// already, so a pin changes what the run may do nowhere. Each must not be
// renamed or removed either, else the run could move the protected
// path's parent aside, make a new one under the old name and write a
// fresh file there: Linux makes each a mount point (renaming one fails
// with EBUSY), macOS denies writes to each.
func (r *rules) pins() []string {
	seen := map[string]bool{}
	var out []string
	for p, k := range r.kinds {
		if k != ruleProtect {
			continue
		}
		for a := filepath.Dir(p); a != p && !seen[a]; a = filepath.Dir(a) {
			if _, ruled := r.kinds[a]; ruled {
				break // the writable path that holds it, or a rule within
			}
			if k, _ := r.holder(a); k != ruleWrite {
				break // above the writable path, which it replaced
			}
			seen[a] = true
			out = append(out, a)
			if a == filepath.Dir(a) {
				break
			}
		}
	}
	sortByDepth(out)
	return out
}
