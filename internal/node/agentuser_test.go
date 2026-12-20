package node

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	meshnode "github.com/google/agentmesh/export/node"
	"github.com/whiteredhouse/agentiscaled/internal/runproc"
)

// Agents need a user of their own: not root, not the node's.
func TestLookupAgentUser(t *testing.T) {
	if _, err := lookupAgentUser("no-such-user-agentiscale"); err == nil {
		t.Fatal("found a user that does not exist")
	}
	if _, err := lookupAgentUser("0"); err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("root as the agent user: %v", err)
	}
	if os.Geteuid() != 0 {
		if _, err := lookupAgentUser(strconv.Itoa(os.Geteuid())); err == nil || !strings.Contains(err.Error(), "the user the node runs as") {
			t.Fatalf("the node's own user as the agent user: %v", err)
		}
	}
	// nobody is 65534 on Linux (on macOS, -2).
	if goruntime.GOOS == "linux" && os.Geteuid() != 65534 {
		u, err := lookupAgentUser("nobody")
		if err != nil || u.UID != 65534 || u.Home == "" {
			t.Fatalf("lookupAgentUser(nobody) = %+v, %v", u, err)
		}
	}
}

// useTestAgentUser runs the agents as nobody, with a home in a new
// temporary directory, until the test ends. Only root can.
func useTestAgentUser(t *testing.T) (u runproc.User, dataDir string) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("agents run as another user only from root")
	}
	root := shortTempDir(t)
	// The temporary directory is root's alone; nobody must reach its home.
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	u = runproc.User{Name: "nobody", UID: 65534, GID: 65534, Home: filepath.Join(root, "home")}
	useAgentFSCopy(t)
	dataDir = filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopAgentUser()
		agentUser.Store(nil)
		runproc.RunAsNode()
	})
	if err := useAgentUser(u, dataDir); err != nil {
		t.Fatal(err)
	}
	return u, dataDir
}

// runAsAgent runs script with sh as the agent user, and gives its output
// and whether it succeeded.
func runAsAgent(t *testing.T, script string) (string, bool) {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := runproc.New(cmd, time.Second).Run()
	return out.String(), err == nil
}

// An agent run as a user of its own cannot read or list the node's data
// directory, key and token included, however its files are set, and works
// in its own profile, which lives outside it.
func TestAgentUserCannotReadTheDataDir(t *testing.T) {
	u, dataDir := useTestAgentUser(t)
	if fi, err := os.Stat(dataDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("data directory %v, %v", fi.Mode(), err)
	}
	writeFiles(t, dataDir, map[string]string{meshnode.StoreFile: "key", "api-token": "secret"})
	if err := os.Chmod(filepath.Join(dataDir, "api-token"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, script := range []string{"cat " + filepath.Join(dataDir, meshnode.StoreFile), "cat " + filepath.Join(dataDir, "api-token"), "ls " + dataDir} {
		if out, ok := runAsAgent(t, script); ok || strings.Contains(out, "key") || strings.Contains(out, "secret") {
			t.Fatalf("the agent ran %q: %s", script, out)
		}
	}

	profile := agentProfileDir(dataDir, "reviewer")
	if within(profile, dataDir) || !within(profile, u.Home) {
		t.Fatalf("the profile is at %s", profile)
	}
	if err := makeAgentDir(profile); err != nil {
		t.Fatal(err)
	}
	if out, ok := runAsAgent(t, "echo signed-in > "+filepath.Join(profile, "auth.json")+" && echo $HOME"); !ok || strings.TrimSpace(out) != u.Home {
		t.Fatalf("the agent could not use its profile: %s", out)
	}
}

// A run's own files, handed to the agent, are its to read and write; a copy
// opened to it is its to read only.
func TestAgentUserGetsTheRunsFiles(t *testing.T) {
	useTestAgentUser(t)
	tmp, err := os.MkdirTemp("", "agentiscale-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmp)
	writeFiles(t, tmp, map[string]string{"mcp.json": "{}"})
	if err := handToAgent(tmp); err != nil {
		t.Fatal(err)
	}
	if out, ok := runAsAgent(t, "cat "+filepath.Join(tmp, "mcp.json")+" && echo done > "+filepath.Join(tmp, "last-message.txt")); !ok {
		t.Fatalf("the agent could not use its run's files: %s", out)
	}

	copied, err := os.MkdirTemp("", "agentiscale-pr-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(copied)
	if err := os.WriteFile(filepath.Join(copied, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := openToAgent(copied); err != nil {
		t.Fatal(err)
	}
	if out, ok := runAsAgent(t, "cat "+filepath.Join(copied, "main.go")); !ok || !strings.Contains(out, "package main") {
		t.Fatalf("the agent could not read the copy: %s", out)
	}
	if out, ok := runAsAgent(t, "echo x > "+filepath.Join(copied, "new.go")); ok {
		t.Fatalf("the agent wrote to the copy: %s", out)
	}
}

// The data directory must be the node's: one that belongs to another user
// is refused, and the agent user's home may not hold it.
func TestAgentUserRefusesASharedDataDir(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("agents run as another user only from root")
	}
	t.Cleanup(func() {
		agentUser.Store(nil)
		runproc.RunAsNode()
	})
	root := shortTempDir(t)
	u := runproc.User{Name: "nobody", UID: 65534, GID: 65534, Home: filepath.Join(root, "home")}
	theirs := filepath.Join(root, "theirs")
	if err := os.MkdirAll(theirs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(theirs, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	if err := useAgentUser(u, theirs); err == nil {
		t.Fatal("ran agents beside a data directory of another user's")
	}
	if err := useAgentUser(u, filepath.Join(u.Home, "data")); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("a data directory in the agent's home: %v", err)
	}
	if agentUser.Load() != nil || runproc.RunUser() != nil {
		t.Fatal("a refused agent user is in use")
	}
}

// The node makes the agent's profile as the agent user, so a link the
// agent user left there leads the node nowhere the agent could not go
// itself: a directory through a link to the node's place is not made, and
// what the node made is the agent's without any change of owner.
func TestAgentUserProfileSetupFollowsNoLink(t *testing.T) {
	u, dataDir := useTestAgentUser(t)
	outside := filepath.Join(filepath.Dir(u.Home), "outside")
	writeFiles(t, outside, map[string]string{"sentinel": "node's"})
	if err := os.Chmod(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	profiles := filepath.Join(u.Home, ".agentiscale", "profiles")
	if err := os.Symlink(outside, filepath.Join(profiles, "evil")); err != nil {
		t.Fatal(err)
	}
	if err := makeAgentDir(filepath.Join(profiles, "evil", "sub")); err == nil {
		t.Fatal("made a directory through a link to the node's place")
	}
	if _, err := os.Stat(filepath.Join(outside, "sub")); !os.IsNotExist(err) {
		t.Fatalf("a directory was made in the node's place: %v", err)
	}
	profile := agentProfileDir(dataDir, "reviewer")
	if err := makeAgentDir(profile); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Dir(profiles), profiles, profile} {
		fi, err := os.Lstat(p)
		if err != nil || fi.Sys().(*syscall.Stat_t).Uid != u.UID {
			t.Fatalf("%s is not the agent's: %v", p, err)
		}
	}
}

// With an agent user, the node reads a file the agent could change as the
// agent user: a link to the node's own file reads nothing, and a file over
// the bound fails.
func TestAgentUserReadsFilesAsTheAgent(t *testing.T) {
	u, dataDir := useTestAgentUser(t)
	writeFiles(t, dataDir, map[string]string{"api-token": "secret"})
	run := filepath.Join(u.Home, "run")
	if err := makeAgentDir(run); err != nil {
		t.Fatal(err)
	}
	if out, ok := runAsAgent(t, "echo done > "+filepath.Join(run, "last-message.txt")+" && ln -s "+filepath.Join(dataDir, "api-token")+" "+filepath.Join(run, "link")); !ok {
		t.Fatalf("the agent could not write its run's files: %s", out)
	}
	if b, err := readAgentFile(filepath.Join(run, "last-message.txt"), 100); err != nil || string(b) != "done\n" {
		t.Fatalf("read %q, %v", b, err)
	}
	if b, err := readAgentFile(filepath.Join(run, "link"), 100); err == nil || strings.Contains(string(b), "secret") {
		t.Fatalf("read the node's file through a link: %q, %v", b, err)
	}
	if _, err := readAgentFile(filepath.Join(run, "last-message.txt"), 2); err == nil {
		t.Fatal("read past the bound")
	}
	if _, err := readAgentFile(filepath.Join(run, "missing"), 100); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a missing file: %v", err)
	}
}

// With an agent user, the agents' default configuration directories are in
// the agent user's home, which they run with.
func TestConfigDirIsInTheAgentUsersHome(t *testing.T) {
	u, _ := useTestAgentUser(t)
	dir, err := ownerSettings{"CODEX_HOME": ""}.configDir("CODEX_HOME", ".codex")
	if err != nil || dir != filepath.Join(u.Home, ".codex") {
		t.Fatalf("CODEX_HOME = %s, %v", dir, err)
	}
	dir, err = ownerSettings{"CODEX_HOME": "/srv/codex"}.configDir("CODEX_HOME", ".codex")
	if err != nil || dir != "/srv/codex" {
		t.Fatalf("a set CODEX_HOME = %s, %v", dir, err)
	}
	if dir, err := agyOwnerConfigDir(); err != nil || dir != filepath.Join(u.Home, ".gemini", "antigravity-cli") {
		t.Fatalf("agy's settings = %s, %v", dir, err)
	}
}

// Without an agent user, the node reads only a regular file within a
// bound; a FIFO does not hold it.
func TestReadRegular(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"f": "done", "big": strings.Repeat("x", 11)})
	if b, err := readRegular(filepath.Join(dir, "f"), 10); err != nil || string(b) != "done" {
		t.Fatalf("read %q, %v", b, err)
	}
	if _, err := readRegular(filepath.Join(dir, "big"), 10); err == nil {
		t.Fatal("read past the bound")
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readRegular(filepath.Join(dir, "fifo"), 10); err == nil {
		t.Fatal("read a FIFO")
	}
}

var (
	agentFSCopy     string
	agentFSCopyErr  error
	agentFSCopyOnce sync.Once
)

// useAgentFSCopy has the agent user's helper run a copy of the test
// binary that the agent user can reach: the test binary's own directory is
// root's alone.
func useAgentFSCopy(t *testing.T) {
	t.Helper()
	agentFSCopyOnce.Do(func() {
		self, err := os.Executable()
		if err != nil {
			agentFSCopyErr = err
			return
		}
		dir, err := os.MkdirTemp("", "agentiscaled-helper-")
		if err == nil {
			err = os.Chmod(dir, 0o755)
		}
		if err != nil {
			agentFSCopyErr = err
			return
		}
		agentFSCopy = filepath.Join(dir, "agentiscaled")
		agentFSCopyErr = copyExecutable(self, agentFSCopy)
	})
	if agentFSCopyErr != nil {
		t.Fatal(agentFSCopyErr)
	}
	agentFSExe = func() (string, error) { return agentFSCopy, nil }
	t.Cleanup(func() { agentFSExe = os.Executable })
}

func copyExecutable(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// With an agent user, Codex counts as signed in only if the agent user can
// read its auth.json: one only the node can read is no use to the agent.
func TestAgentUserCodexSignInIsTheAgents(t *testing.T) {
	u, _ := useTestAgentUser(t)
	home := filepath.Join(u.Home, "codex")
	if err := makeAgentDir(home); err != nil {
		t.Fatal(err)
	}
	auth := filepath.Join(home, "auth.json")
	if err := os.WriteFile(auth, []byte("{}"), 0o600); err != nil { // the node's
		t.Fatal(err)
	}
	env := ownerSettings{"CODEX_HOME": home}
	policy := agentPolicy{OwnerConfig: true}
	if codexSignedIn("", "", policy, env) {
		t.Fatal("a sign-in only the node can read counted")
	}
	if err := os.Lchown(auth, int(u.UID), int(u.GID)); err != nil {
		t.Fatal(err)
	}
	if !codexSignedIn("", "", policy, env) {
		t.Fatal("the agent's own sign-in did not count")
	}
}

// A parent another user could change is refused, unless it is sticky.
func TestSafeParent(t *testing.T) {
	// safeParent gives a directory with its links resolved, such as
	// macOS's /var, which is /private/var.
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := safeParent(root); err != nil {
		t.Skipf("the test's own temporary directory is not safe here: %v", err)
	}
	open := filepath.Join(root, "open")
	sticky := filepath.Join(root, "sticky")
	for dir, mode := range map[string]fs.FileMode{open: 0o777, sticky: 0o777 | fs.ModeSticky} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "below"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{open, filepath.Join(open, "below")} {
		if _, err := safeParent(dir); err == nil || !strings.Contains(err.Error(), "may change") {
			t.Fatalf("safeParent(%s) = %v", dir, err)
		}
	}
	for _, dir := range []string{sticky, filepath.Join(sticky, "below")} {
		if got, err := safeParent(dir); err != nil || got != dir {
			t.Fatalf("safeParent(%s) = %s, %v", dir, got, err)
		}
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(open, link); err != nil {
		t.Fatal(err)
	}
	if _, err := safeParent(link); err == nil {
		t.Fatal("a link to a directory others may change is safe")
	}
}

// With the system's temporary directory open to the agent user, a run's
// directory is made where the agent cannot replace it: in the node's runs
// directory, which the agent may pass through but not list or change.
func TestAgentUserRunsDirIsTheNodes(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("agents run as another user only from root")
	}
	shared := shortTempDir(t)
	if err := os.Chmod(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", shared)
	useTestAgentUser(t)
	runs := agentUser.Load().runs
	if within(runs, shared) {
		t.Fatalf("the runs directory %s is in a directory the agent may change", runs)
	}
	fi, err := os.Lstat(runs)
	if err != nil || fi.Mode().Perm() != 0o711 || fi.Sys().(*syscall.Stat_t).Uid != 0 {
		t.Fatalf("runs directory %v, %v", fi, err)
	}
	dir, err := runTempDir("agentiscale-test-")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(dir) != runs {
		t.Fatalf("a run's directory is at %s", dir)
	}
	writeFiles(t, dir, map[string]string{"a": "node"})
	for _, script := range []string{"ls " + runs, "mv " + dir + " " + dir + ".x", "mkdir " + filepath.Join(runs, "x"), "cat " + filepath.Join(dir, "a")} {
		if out, ok := runAsAgent(t, script); ok {
			t.Fatalf("the agent ran %q: %s", script, out)
		}
	}
	if err := handToAgent(dir); err != nil {
		t.Fatal(err)
	}
	if out, ok := runAsAgent(t, "cat "+filepath.Join(dir, "a")); !ok || out != "node" {
		t.Fatalf("the agent could not read its run's file: %s", out)
	}
	stopAgentUser()
	if _, err := os.Lstat(runs); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the runs directory stays: %v", err)
	}
}

// With an agent user, an agent's private profile is in that user's home,
// and its sign-in is that user's to make: the node says so, and the command
// it gives runs as that user.
func TestAgentUserSignInNamesTheAgentUser(t *testing.T) {
	u, dataDir := useTestAgentUser(t)
	bin := shortTempDir(t)
	if err := os.Chmod(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	codex := filepath.Join(bin, "codex")
	if err := writeExecutable(codex, []byte("#!/bin/sh\necho codex-cli 0.0.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	profile := agentProfileDir(dataDir, "reviewer")
	_, err := newCodexRuntime(codex, profile, agentPolicy{}, nil)
	want := "sudo -u nobody -H env CODEX_HOME=" + shellQuote(profile) + " " + shellQuote(codex) + " login"
	if err == nil || !strings.Contains(err.Error(), "the agent user nobody") || !strings.Contains(err.Error(), "before -agent-user") || !strings.HasSuffix(err.Error(), "\n  "+want) {
		t.Fatalf("not signed in: %v", err)
	}
	cmd, shown := codexLogin(context.Background(), codex, profile, agentPolicy{}, nil)
	if shown != want || cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential.Uid != u.UID {
		t.Fatalf("codex login %q, as %+v", shown, cmd.SysProcAttr)
	}
	cmd, shown = claudeLogin(context.Background(), "claude", profile, agentPolicy{}, nil)
	if !strings.HasPrefix(shown, "sudo -u nobody -H env CLAUDE_CONFIG_DIR=") || cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential.Uid != u.UID {
		t.Fatalf("claude login %q, as %+v", shown, cmd.SysProcAttr)
	}
	stopAgentUser()
	agentUser.Store(nil)
	runproc.RunAsNode()
	if _, shown := codexLogin(context.Background(), codex, profile, agentPolicy{}, nil); strings.HasPrefix(shown, "sudo") {
		t.Fatalf("without an agent user, codex login is %q", shown)
	}
}
