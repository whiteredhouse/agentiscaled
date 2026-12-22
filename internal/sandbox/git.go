package sandbox

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// gitNames are the Git files that hold configuration or run commands, as
// ProtectNames patterns: at any depth under a writable directory, so a
// repository the run makes itself is held too where the platform can
// (RT-LVL-3). Git runs what they name (core.fsmonitor, core.hooksPath,
// filter drivers) the next time the owner runs it, even for git status. A
// commondir file points Git at another directory's configuration.
var gitNames = []string{
	".git/config", ".git/config.worktree", ".git/commondir", ".git/hooks", ".git/info",
	".git/worktrees/*/config", ".git/worktrees/*/config.worktree", ".git/worktrees/*/commondir",
	".git/modules/**/config", ".git/modules/**/config.worktree", ".git/modules/**/commondir",
	".git/modules/**/hooks", ".git/modules/**/info",
}

// maxGitDepth bounds how deep GitProtection follows submodule checkouts
// and included files, as Git bounds includes.
const maxGitDepth = 10

// GitProtection gives what a writable dir needs held read-only so that the
// run can't change what Git reads as configuration or runs: the paths for
// Policy.Protect and the patterns for Policy.ProtectNames. It covers the
// repository at dir whether or not it exists yet (a missing .git stays
// missing, so the run can't make one there); its Git directory and the
// common one a linked checkout shares, with every worktree and submodule
// Git directory under either; the .git file of each submodule checkout;
// the hooks directory core.hooksPath names; and each file a configuration
// includes, under any condition (include.path, includeIf). Git's objects,
// refs, index and logs stay writable. home is the owner's home, where "~/"
// in a configuration points and where the owner's own configuration is.
//
// Git itself reads the configuration and finds the Git directories, so
// what is held is what Git would read. Where Git can't say, because it is
// missing or a configuration doesn't parse, GitProtection fails: the run
// must not start with a part of what Git reads left writable.
//
// On macOS, where the names are held at every write, the run can't add a
// worktree or a submodule's Git directory either: a directory renamed in
// under one of these names would bring a configuration with it.
func GitProtection(dir, home string) (protect, names []string, err error) {
	g := &gitScan{home: home, seen: map[string]bool{}}
	if err := g.checkout(dir, 0); err != nil {
		return nil, nil, err
	}
	// The owner's own configuration and the system's, held where they
	// lie under a writable path, and what they include.
	if home != "" {
		xdg := os.Getenv("XDG_CONFIG_HOME")
		if xdg == "" {
			xdg = filepath.Join(home, ".config")
		}
		for _, c := range []string{filepath.Join(home, ".gitconfig"), filepath.Join(xdg, "git", "config")} {
			g.add(c)
			g.configs = append(g.configs, c)
		}
	}
	// A system configuration Git can't read stops Git as well, so there
	// is nothing of it to hold.
	if out, _, err := g.run("config", "--system", "--list", "--show-origin", "--name-only", "-z"); err == nil {
		for _, e := range strings.Split(string(out), "\x00") {
			if c, ok := strings.CutPrefix(e, "file:"); ok && !g.seen[c] {
				g.add(c)
				g.configs = append(g.configs, c)
			}
		}
	}
	if err := g.includes(); err != nil {
		return nil, nil, err
	}
	return g.protect, append([]string{}, gitNames...), nil
}

type gitScan struct {
	home    string
	seen    map[string]bool
	protect []string
	// configs are the configuration files whose includes are followed.
	configs []string
	git     string
}

func (g *gitScan) add(p string) {
	if !g.seen[p] {
		g.seen[p] = true
		g.protect = append(g.protect, p)
	}
}

// run runs Git, as the owner's Git would run, with nothing of this
// process's Git variables and with home as its home. It never reads the
// index, so no fsmonitor or hook can run.
func (g *gitScan) run(args ...string) ([]byte, int, error) {
	if g.git == "" {
		p, err := exec.LookPath("git")
		if err != nil {
			return nil, 0, errors.New("sandbox: Git is needed to find what Git reads in the run's directory: install it")
		}
		g.git = p
	}
	cmd := exec.Command(g.git, args...)
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); !strings.HasPrefix(k, "GIT_") && k != "HOME" {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	if g.home != "" {
		cmd.Env = append(cmd.Env, "HOME="+g.home)
	}
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return out, exit.ExitCode(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, 0, err
}

// gitDir holds a Git directory's own configuration and the files that
// lead Git elsewhere.
func (g *gitScan) gitDir(d string) error {
	for _, n := range []string{"config", "config.worktree", "commondir"} {
		p := filepath.Join(d, n)
		// A commondir file that isn't there stays missing: an empty one
		// would stop Git.
		there, err := present(p)
		if err != nil {
			return err
		}
		if n != "commondir" || there {
			g.add(p)
		}
	}
	g.add(filepath.Join(d, "hooks") + "/")
	g.add(filepath.Join(d, "info") + "/")
	g.configs = append(g.configs, filepath.Join(d, "config"), filepath.Join(d, "config.worktree"))
	return nil
}

// present says whether path is there; any error but its absence is an
// error, since what can't be looked at can't be held.
func present(path string) (bool, error) {
	_, err := os.Lstat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("sandbox: %w", err)
	}
}

// checkout covers the repository whose worktree is dir.
func (g *gitScan) checkout(dir string, depth int) error {
	if depth > maxGitDepth {
		return fmt.Errorf("sandbox: submodules nested over %d deep under %s", maxGitDepth, dir)
	}
	dotgit := filepath.Join(dir, ".git")
	fi, err := os.Lstat(dotgit)
	if err == nil && fi.Mode().IsRegular() && fi.Size() == 0 {
		// An empty .git file, such as another run's placeholder for one:
		// no repository, and Git refuses to look past it. Held, so the
		// run can't point it anywhere.
		g.add(dotgit)
		return nil
	}
	if errors.Is(err, os.ErrNotExist) || (err == nil && emptyEntry(dotgit, fi)) {
		// No repository yet, or an empty .git directory, which Git takes
		// for none, such as another run's placeholder: placeholders keep
		// one from being made.
		return g.gitDir(dotgit)
	} else if err != nil {
		return fmt.Errorf("sandbox: %w", err)
	}
	if !fi.IsDir() {
		// A linked worktree or a submodule checkout: .git is a file
		// naming the real Git directory. The file is held too, else the
		// run could point it at a directory of its own.
		g.add(dotgit)
	}
	out, _, err := g.run("-C", dir, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
	if err != nil {
		return fmt.Errorf("sandbox: can't find the Git directory of %s: %w", dir, err)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 {
		return fmt.Errorf("sandbox: git rev-parse in %s gave %q", dir, out)
	}
	roots := []string{filepath.Clean(lines[0])}
	if c := filepath.Clean(lines[1]); c != roots[0] {
		roots = append(roots, c)
	}
	for _, root := range roots {
		if err := g.gitDir(root); err != nil {
			return err
		}
		if err := g.gitDirsUnder(root); err != nil {
			return err
		}
	}
	// The hooks directory the configuration names, relative to the
	// worktree's top as Git takes it.
	if out, code, err := g.run("-C", dir, "config", "--null", "--type=path", "--get", "core.hooksPath"); err == nil {
		if p := strings.TrimSuffix(string(out), "\x00"); p != "" {
			g.add(resolveFrom(dir, p) + "/")
		}
	} else if code != 1 {
		return fmt.Errorf("sandbox: %w", err)
	}
	// Each submodule checkout's own .git, and what it leads to.
	modules := filepath.Join(dir, ".gitmodules")
	there, err := present(modules)
	if err != nil {
		return err
	}
	if there {
		out, code, err := g.run("config", "--file", modules, "--null", "--get-regexp", `^submodule\..+\.path$`)
		if err != nil && code != 1 {
			return fmt.Errorf("sandbox: %w", err)
		}
		for _, kv := range nullEntries(out) {
			p := resolveFrom(dir, kv)
			if !under(p, dir) || p == dir {
				continue
			}
			sub, err := present(filepath.Join(p, ".git"))
			if err != nil {
				return err
			}
			if sub {
				if err := g.checkout(p, depth+1); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// gitDirsUnder covers every worktree's and submodule's Git directory under
// the Git directory root, at any depth of nested submodules. A directory
// it can't read is an error.
func (g *gitScan) gitDirsUnder(root string) error {
	if err := g.worktrees(root); err != nil {
		return err
	}
	modules := filepath.Join(root, "modules")
	err := filepath.WalkDir(modules, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if p == modules && errors.Is(err, fs.ErrNotExist) {
				return filepath.SkipDir
			}
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if d.Name() == "objects" || d.Name() == "refs" || d.Name() == "logs" {
			return filepath.SkipDir
		}
		head, err := present(filepath.Join(p, "HEAD"))
		if err != nil || !head {
			return err
		}
		if err := g.gitDir(p); err != nil {
			return err
		}
		return g.worktrees(p)
	})
	if err != nil {
		return fmt.Errorf("sandbox: Git directories under %s: %w", root, err)
	}
	return nil
}

// worktrees covers the worktrees' Git directories of the Git directory
// root.
func (g *gitScan) worktrees(root string) error {
	wts, err := os.ReadDir(filepath.Join(root, "worktrees"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("sandbox: %w", err)
	}
	for _, wt := range wts {
		if wt.IsDir() {
			w := filepath.Join(root, "worktrees", wt.Name())
			g.add(filepath.Join(w, "config"))
			g.add(filepath.Join(w, "config.worktree"))
			// A worktree's Git directory has a commondir of its own, and
			// one made by the run could lead Git to another's
			// configuration, so a missing one is held too.
			g.add(filepath.Join(w, "commondir"))
			g.configs = append(g.configs, filepath.Join(w, "config.worktree"))
		}
	}
	return nil
}

// includes follows every include.path and includeIf.<condition>.path of
// the configuration files, whatever the condition, since the run could
// make one true: Git parses each file, and "~/" and "%(prefix)/" are
// resolved as Git resolves them, a relative path from the including file.
// Each included file is held and followed in turn.
func (g *gitScan) includes() error {
	depth := map[string]int{}
	for i := 0; i < len(g.configs); i++ {
		c := g.configs[i]
		there, err := present(c)
		if err != nil {
			return err
		}
		if !there {
			continue
		}
		out, code, err := g.run("config", "--file", c, "--null", "--type=path", "--get-regexp", `^include(if\..*)?\.path$`)
		if err != nil {
			if code == 1 {
				continue // nothing included
			}
			return fmt.Errorf("sandbox: %w", err)
		}
		for _, v := range nullEntries(out) {
			inc := resolveFrom(filepath.Dir(c), v)
			if g.seen[inc] {
				continue
			}
			if depth[c] >= maxGitDepth {
				return fmt.Errorf("sandbox: Git configuration includes nested over %d deep from %s", maxGitDepth, c)
			}
			depth[inc] = depth[c] + 1
			g.add(inc)
			g.configs = append(g.configs, inc)
		}
	}
	return nil
}

// nullEntries are the values of `git config --null --get-regexp` output:
// each entry is the key, a newline and the value, ended by a NUL.
func nullEntries(out []byte) []string {
	var vals []string
	for _, e := range strings.Split(string(out), "\x00") {
		if e == "" {
			continue
		}
		_, v, _ := strings.Cut(e, "\n")
		if v != "" {
			vals = append(vals, v)
		}
	}
	return vals
}

func resolveFrom(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(base, p)
}

// emptyEntry says whether path, as fi, is an empty directory.
func emptyEntry(path string, fi os.FileInfo) bool {
	if !fi.IsDir() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	names, err := f.Readdirnames(1)
	return len(names) == 0 && err != nil
}
