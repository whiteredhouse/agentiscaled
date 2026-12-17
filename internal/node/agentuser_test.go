package node

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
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
	dataDir = filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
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

// Setting up an agent's profile never follows a link the agent user made
// in its home, and gives it only what the node made there: a link out of
// the home, a directory reached through one, and a file linked twice stay
// the node's.
func TestAgentUserProfileSetupFollowsNoLink(t *testing.T) {
	u, dataDir := useTestAgentUser(t)
	outside := filepath.Join(filepath.Dir(u.Home), "outside")
	writeFiles(t, outside, map[string]string{"sentinel": "node's"})
	profiles := filepath.Join(u.Home, ".agentiscale", "profiles")
	if err := os.Symlink(outside, filepath.Join(profiles, "evil")); err != nil {
		t.Fatal(err)
	}
	if err := makeAgentDir(filepath.Join(profiles, "evil", "sub")); err == nil {
		t.Fatal("made a directory through a link")
	}
	if _, err := os.Stat(filepath.Join(outside, "sub")); !os.IsNotExist(err) {
		t.Fatalf("a directory was made outside the agent's home: %v", err)
	}

	profile := agentProfileDir(dataDir, "reviewer")
	if err := makeAgentDir(profile); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, profile, map[string]string{"settings.json": "{}"})
	if err := os.Symlink(filepath.Join(outside, "sentinel"), filepath.Join(profile, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(outside, "sentinel"), filepath.Join(profile, "hardlink")); err != nil {
		t.Fatal(err)
	}
	if err := handAgentTree(profiles); err != nil {
		t.Fatal(err)
	}
	owner := func(p string) uint32 {
		t.Helper()
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Sys().(*syscall.Stat_t).Uid
	}
	if owner(filepath.Join(outside, "sentinel")) != 0 || owner(outside) != 0 {
		t.Fatal("a file outside the agent's home was given to the agent")
	}
	if owner(profile) != u.UID || owner(filepath.Join(profile, "settings.json")) != u.UID {
		t.Fatal("the agent did not get what the node made for it")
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
}

// The node reads a run's file only as a regular file in the run's
// directory, within a bound: not through a link the agent user made.
func TestReadRunFileFollowsNoLink(t *testing.T) {
	t.Parallel()
	dir, outside := t.TempDir(), t.TempDir()
	writeFiles(t, outside, map[string]string{"secret": "node's"})
	writeFiles(t, dir, map[string]string{"last-message.txt": "done", "big": strings.Repeat("x", 11)})
	if b, err := readRunFile(dir, "last-message.txt", 10); err != nil || string(b) != "done" {
		t.Fatalf("read %q, %v", b, err)
	}
	if _, err := readRunFile(dir, "big", 10); err == nil {
		t.Fatal("read past the bound")
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if b, err := readRunFile(dir, "link", 10); err == nil {
		t.Fatalf("read through a link: %q", b)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := readRunFile(dir, "sub", 10); err == nil {
		t.Fatal("read a directory")
	}
}
