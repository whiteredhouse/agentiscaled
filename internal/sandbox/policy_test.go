package sandbox

import (
	"net"
	"os"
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

func TestGitProtectionCoversWhatGitRuns(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	home := filepath.Join(dir, "home")
	g := filepath.Join(dir, ".git")
	mkfile(t, filepath.Join(g, "HEAD"), "ref: refs/heads/main\n")
	mkfile(t, filepath.Join(g, "config"), "[core]\n\tbare = false\n[include]\n\tpath = extra.cfg ; a comment\n[includeIf \"gitdir:~/src/\"]\n\tpath = ~/work.cfg\n")
	mkfile(t, filepath.Join(g, "extra.cfg"), "[include]\n\tpath = /abs/more.cfg\n")
	mkfile(t, filepath.Join(g, "worktrees", "wt", "HEAD"), "x\n")
	mkfile(t, filepath.Join(g, "modules", "sub", "HEAD"), "x\n")
	mkfile(t, filepath.Join(g, "modules", "sub", "modules", "deep", "HEAD"), "x\n")
	mkfile(t, filepath.Join(g, "modules", "sub", "objects", "ab", "HEAD"), "not a git dir\n")

	protect, names := GitProtection(dir, home)
	for _, want := range []string{
		g + "/config", g + "/config.worktree", g + "/hooks/", g + "/info/",
		g + "/extra.cfg", "/abs/more.cfg", home + "/work.cfg",
		g + "/worktrees/wt/config.worktree",
		g + "/modules/sub/config", g + "/modules/sub/hooks/", g + "/modules/sub/info/",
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
	}
	for _, rel := range []string{".git/config", "a/b/.git/hooks", ".git/modules/x/y/config", ".git/worktrees/w/config.worktree"} {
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
// Git directory, the file and that directory's configuration are held.
func TestGitProtectionLinkedCheckout(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	main := filepath.Join(root, "main", ".git")
	wt := filepath.Join(main, "worktrees", "feature")
	mkfile(t, filepath.Join(wt, "HEAD"), "x\n")
	mkfile(t, filepath.Join(wt, "commondir"), "../..\n")
	checkout := filepath.Join(root, "feature")
	mkfile(t, filepath.Join(checkout, ".git"), "gitdir: "+wt+"\n")

	protect, _ := GitProtection(checkout, "")
	for _, want := range []string{
		checkout + "/.git", wt + "/config", wt + "/config.worktree", wt + "/commondir",
		main + "/config", main + "/hooks/",
	} {
		if !slices.Contains(protect, want) {
			t.Errorf("not protected: %s\n%q", want, protect)
		}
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

func TestProtectedUnderWriteOnly(t *testing.T) {
	got := protectedUnder([]string{"/w/.git/config", "/w/.git/hooks/", "/r/.git/config", "/w"}, []string{"/w"})
	want := []string{"/w/.git/config", "/w/.git/hooks/"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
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
