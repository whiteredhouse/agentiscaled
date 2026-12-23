package sandbox

import (
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func mkfile(t *testing.T, path, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// git runs Git for a test, as the test's user, without this process's Git
// variables.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "protocol.file.allow=always", "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main"}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func gitProtection(t *testing.T, dir, home string) (protect, names []string) {
	t.Helper()
	protect, names, err := GitProtection(dir, home)
	if err != nil {
		t.Fatal(err)
	}
	return protect, names
}

func TestGitProtectionCoversWhatGitRuns(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	home := filepath.Join(dir, "home")
	git(t, dir, "init", "-q")
	g := filepath.Join(dir, ".git")
	// Git's own grammar: a quoted value with a comment, a continued line,
	// a condition no run state meets yet, and "~/".
	mkfile(t, filepath.Join(g, "config"), "[core]\n\tbare = false\n\trepositoryformatversion = 0\n\thooksPath = .husky\n[include]\n\tpath = \"extra.cfg\" ; a comment\n[includeIf \"onbranch:never\"]\n\tpath = ~/work.cfg\n[include] path = cont\\\ninued.cfg\n")
	mkfile(t, filepath.Join(g, "extra.cfg"), "[include]\n\tpath = /abs/more.cfg\n")
	mkfile(t, filepath.Join(home, ".gitconfig"), "[include]\n\tpath = ~/global-extra.cfg\n")
	mkfile(t, filepath.Join(g, "worktrees", "wt", "HEAD"), "x\n")
	mkfile(t, filepath.Join(g, "modules", "sub", "HEAD"), "x\n")
	mkfile(t, filepath.Join(g, "modules", "sub", "modules", "deep", "HEAD"), "x\n")
	mkfile(t, filepath.Join(g, "modules", "sub", "objects", "ab", "HEAD"), "not a git dir\n")
	mkfile(t, filepath.Join(g, "modules", "sub", "commondir"), "../../elsewhere\n")

	protect, names := gitProtection(t, dir, home)
	for _, want := range []string{
		g + "/config", g + "/config.worktree", g + "/hooks/", g + "/info/",
		g + "/extra.cfg", "/abs/more.cfg", home + "/work.cfg", g + "/continued.cfg",
		home + "/.gitconfig", home + "/global-extra.cfg", dir + "/.husky/",
		g + "/worktrees/wt/config.worktree", g + "/worktrees/wt/commondir",
		g + "/modules/sub/config", g + "/modules/sub/hooks/", g + "/modules/sub/info/", g + "/modules/sub/commondir",
		g + "/modules/sub/modules/deep/config",
	} {
		if !slices.Contains(protect, want) {
			t.Errorf("not protected: %s", want)
		}
	}
	for _, p := range protect {
		if strings.Contains(p, "/objects/") {
			t.Errorf("protected inside objects: %s", p)
		}
		if p == g+"/commondir" {
			t.Errorf("a missing commondir gets a placeholder, which would stop Git")
		}
	}
	for _, rel := range []string{".git/config", "a/b/.git/hooks", ".git/modules/x/y/config", ".git/worktrees/w/config.worktree", ".git/commondir", ".git/modules/x/commondir"} {
		ok := false
		for _, n := range names {
			ok = ok || matchesName(rel, n)
		}
		if !ok {
			t.Errorf("no protected name matches %s", rel)
		}
	}
	for _, rel := range []string{".git/objects/ab/cd", ".git/refs/heads/main", ".git/index", "config", "src/config"} {
		for _, n := range names {
			if matchesName(rel, n) {
				t.Errorf("%s matches %s, but Git's own data must stay writable", rel, n)
			}
		}
	}
}

// TestGitProtectionLinkedCheckout: where .git is a file naming the real
// Git directory, the file, that directory's configuration and the common
// directory's, with its other worktrees and submodules, are held.
func TestGitProtectionLinkedCheckout(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	repo := filepath.Join(root, "main")
	os.Mkdir(repo, 0o755)
	git(t, repo, "init", "-q")
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "x")
	checkout := filepath.Join(root, "feature")
	git(t, repo, "worktree", "add", "-q", checkout)
	git(t, repo, "worktree", "add", "-q", filepath.Join(root, "other"))
	main := filepath.Join(repo, ".git")
	mkfile(t, filepath.Join(main, "modules", "s", "HEAD"), "x\n")
	wt := filepath.Join(main, "worktrees", "feature")

	protect := mustProtect(t, checkout)
	for _, want := range []string{
		checkout + "/.git", wt + "/config.worktree", wt + "/commondir",
		main + "/config", main + "/hooks/",
		main + "/worktrees/other/config.worktree", main + "/modules/s/config",
	} {
		if !slices.Contains(protect, want) {
			t.Errorf("not protected: %s\n%q", want, protect)
		}
	}
}

func mustProtect(t *testing.T, dir string) []string {
	t.Helper()
	p, _ := gitProtection(t, dir, "")
	return p
}

// TestGitProtectionSubmoduleCheckouts: each submodule checkout's .git file
// is held, and the submodule's Git directory.
func TestGitProtectionSubmoduleCheckouts(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root, _ := filepath.EvalSymlinks(t.TempDir())
	lib := filepath.Join(root, "lib")
	os.Mkdir(lib, 0o755)
	git(t, lib, "init", "-q")
	git(t, lib, "commit", "-q", "--allow-empty", "-m", "x")
	app := filepath.Join(root, "app")
	os.Mkdir(app, 0o755)
	git(t, app, "init", "-q")
	git(t, app, "submodule", "add", "-q", lib, "vendor/lib")
	protect := mustProtect(t, app)
	for _, want := range []string{app + "/vendor/lib/.git", app + "/.git/modules/vendor/lib/config", app + "/.git/modules/vendor/lib/hooks/"} {
		if !slices.Contains(protect, want) {
			t.Errorf("not protected: %s\n%q", want, protect)
		}
	}
}

// TestGitProtectionFailsClosed: a configuration Git can't parse stops
// the run's preparation, rather than leaving what it includes writable.
func TestGitProtectionFailsClosed(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	git(t, dir, "init", "-q")
	mkfile(t, filepath.Join(dir, ".git", "extra.cfg"), "[broken\n")
	f, _ := os.OpenFile(filepath.Join(dir, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("[include]\n\tpath = extra.cfg\n")
	f.Close()
	if _, _, err := GitProtection(dir, ""); err == nil {
		t.Error("an unparsable included configuration was accepted")
	}
	t.Setenv("PATH", t.TempDir())
	if _, _, err := GitProtection(dir, ""); err == nil || !strings.Contains(err.Error(), "install") {
		t.Errorf("without Git: %v", err)
	}
	// With no repository, nothing needs Git: the placeholders keep one
	// from being made.
	empty := t.TempDir()
	if p, _, err := GitProtection(empty, ""); err != nil || !slices.Contains(p, filepath.Join(empty, ".git", "config")) {
		t.Errorf("no repository: %q %v", p, err)
	}
}

func TestPolicyCheck(t *testing.T) {
	d := t.TempDir()
	for _, c := range []struct {
		what string
		p    Policy
	}{
		{"allowed and denied", Policy{Read: []string{d}, Deny: []string{d}}},
		{"absolute protected name", Policy{ProtectNames: []string{"/etc/passwd"}}},
		{"protected name going up", Policy{ProtectNames: []string{"../x"}}},
		{"proxy without a credential", Policy{Network: &Network{Proxy: func(net.Listener) {}}}},
	} {
		if err := c.p.check(); err == nil {
			t.Errorf("%s: accepted", c.what)
		}
	}
	if err := checkArgv([]string{"sh"}); err == nil {
		t.Error("a command looked up on PATH was accepted")
	}
	if err := (&Policy{Read: []string{d}, Deny: []string{filepath.Join(d, "x")}}).check(); err != nil {
		t.Errorf("a denied path under a read one: %v", err)
	}
}

func TestRulesKeepOnlyWhatHolds(t *testing.T) {
	p := &Policy{
		Read:    []string{"/r"},
		Write:   []string{"/w", "/r/w"},
		Deny:    []string{"/w/d", "/w/d/deeper", "/nowhere/d"},
		Protect: []string{"/w/.git/config", "/w/.git/hooks/", "/r/.git/config", "/w", "/w/d/.git/config", "/w/.git/hooks/x"},
	}
	got := map[string]ruleKind{}
	dirs := map[string]bool{}
	for _, e := range newRules(p, nil, []planned{{"/r/w/.git", true}}).list() {
		got[e.path] = e.kind
		dirs[e.path] = e.dir
	}
	want := map[string]ruleKind{
		"/r": ruleRead, "/w": ruleProtect, "/r/w": ruleWrite, "/w/d": ruleDeny, "/r/w/.git": ruleProtect,
	}
	if !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if !dirs["/r/w/.git"] {
		t.Error("a protected directory lost its slash")
	}
	p.Protect = []string{"/w/a/b/c/x", "/w/a/b/"}
	rs := newRules(p, nil, nil)
	if pins := rs.pins(); !slices.Equal(pins, []string{"/w/a"}) {
		t.Errorf("pins %q, want only /w/a: /w/a/b holds what is under it", pins)
	}
}

func TestProxyEnvReplacesTheRunsOwn(t *testing.T) {
	env := append(withoutKeys([]string{"HTTPS_PROXY=http://evil", "no_proxy=*", "HOME=/h"}, proxyKeys), proxyEnv("c", "127.0.0.1:1")...)
	for _, kv := range env {
		if strings.Contains(kv, "evil") || kv == "no_proxy=*" {
			t.Errorf("kept %s", kv)
		}
	}
	if !slices.Contains(env, "HOME=/h") || !slices.Contains(env, "HTTPS_PROXY=http://run:c@127.0.0.1:1") {
		t.Errorf("got %q", env)
	}
}

// TestEmptyGitIsNoRepository: an empty .git, such as another process's
// placeholder, is no repository to Git, so discovery holds the place
// instead of failing.
func TestEmptyGitIsNoRepository(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	protect, _ := gitProtection(t, dir, t.TempDir())
	if !slices.Contains(protect, filepath.Join(dir, ".git", "config")) {
		t.Errorf("not held: %q", protect)
	}
	file := t.TempDir()
	if err := os.WriteFile(filepath.Join(file, ".git"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	protect, _ = gitProtection(t, file, t.TempDir())
	if !slices.Contains(protect, filepath.Join(file, ".git")) {
		t.Errorf("an empty .git file not held: %q", protect)
	}
}
