package sandbox

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// gitNames are the Git files that hold configuration or run commands, as
// ProtectNames patterns: at any depth under a writable directory, so a
// repository the run makes itself is held too where the platform can
// (RT-LVL-3). Git runs what they name (core.fsmonitor, core.hooksPath,
// filter drivers) the next time the owner runs it, even for git status.
var gitNames = []string{
	".git/config", ".git/config.worktree", ".git/hooks", ".git/info",
	".git/worktrees/*/config", ".git/worktrees/*/config.worktree",
	".git/modules/**/config", ".git/modules/**/config.worktree",
	".git/modules/**/hooks", ".git/modules/**/info",
}

// GitProtection gives what a writable dir needs held read-only so that the
// run can't change what Git reads as configuration or runs: the paths for
// Policy.Protect and the patterns for Policy.ProtectNames. It covers the
// repository at dir whether or not it exists yet (a missing .git stays
// missing, so the run can't make one there), its worktrees and submodules,
// and each file a Git configuration includes (include.path, includeIf).
// Git's objects, refs, index and logs stay writable. home resolves "~/" in
// include paths.
//
// On macOS, where the names are held at every write, the run can't add a
// worktree or a submodule's Git directory either: a directory renamed in
// under one of these names would bring a configuration with it.
func GitProtection(dir, home string) (protect, names []string) {
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			protect = append(protect, p)
		}
	}
	var configs []string
	gitDir := func(g string) {
		add(filepath.Join(g, "config"))
		add(filepath.Join(g, "config.worktree"))
		add(filepath.Join(g, "hooks") + "/")
		add(filepath.Join(g, "info") + "/")
		configs = append(configs, filepath.Join(g, "config"), filepath.Join(g, "config.worktree"))
	}

	dotgit := filepath.Join(dir, ".git")
	gd := dotgit
	if b, err := os.ReadFile(dotgit); err == nil {
		// A worktree or submodule checkout: .git is a file naming the
		// real Git directory. The file is protected too, else the run
		// could point it at a directory of its own.
		add(dotgit)
		if p, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:"); ok {
			gd = abs(dir, strings.TrimSpace(p))
		}
	}
	gitDir(gd)
	if b, err := os.ReadFile(filepath.Join(gd, "commondir")); err == nil {
		add(filepath.Join(gd, "commondir"))
		gitDir(abs(gd, strings.TrimSpace(string(b))))
	}
	for _, root := range []string{gd} {
		if wts, err := os.ReadDir(filepath.Join(root, "worktrees")); err == nil {
			for _, wt := range wts {
				if wt.IsDir() {
					w := filepath.Join(root, "worktrees", wt.Name())
					add(filepath.Join(w, "config.worktree"))
					add(filepath.Join(w, "config"))
					add(filepath.Join(w, "commondir"))
					configs = append(configs, filepath.Join(w, "config.worktree"))
				}
			}
		}
		filepath.WalkDir(filepath.Join(root, "modules"), func(p string, d os.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			if d.Name() == "objects" || d.Name() == "refs" || d.Name() == "logs" {
				return filepath.SkipDir
			}
			if exists(filepath.Join(p, "HEAD")) {
				gitDir(p)
			}
			return nil
		})
	}

	// Included files, followed as Git follows them.
	for i := 0; i < len(configs); i++ {
		for _, inc := range includes(configs[i], home) {
			if !seen[inc] {
				add(inc)
				configs = append(configs, inc)
			}
		}
	}
	return protect, append([]string{}, gitNames...)
}

func abs(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(base, p)
}

// includes reads the include.path and includeIf.<condition>.path values
// of a Git configuration file, resolved as Git resolves them: "~/" from
// home, a relative path from the including file's directory.
func includes(config, home string) []string {
	f, err := os.Open(config)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	inInclude := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			sect := strings.ToLower(strings.TrimSpace(strings.Trim(strings.SplitN(line, "]", 2)[0], "[")))
			name, _, _ := strings.Cut(sect, " ")
			inInclude = name == "include" || name == "includeif"
			if _, rest, ok := strings.Cut(line, "]"); ok {
				line = strings.TrimSpace(rest)
			} else {
				continue
			}
			if line == "" {
				continue
			}
		}
		if !inInclude {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "path") {
			continue
		}
		v = strings.TrimSpace(v)
		if c := strings.IndexAny(v, "#;"); c >= 0 && !strings.HasPrefix(v, `"`) {
			v = strings.TrimSpace(v[:c])
		}
		v = strings.Trim(v, `"`)
		switch {
		case v == "":
			continue
		case strings.HasPrefix(v, "~/"):
			if home == "" {
				continue
			}
			v = filepath.Join(home, v[2:])
		case !filepath.IsAbs(v):
			v = filepath.Join(filepath.Dir(config), v)
		}
		out = append(out, filepath.Clean(v))
	}
	return out
}
