//go:build linux || darwin

package sandbox

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	mathrand "math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	Main()
	if len(os.Args) > 1 && os.Args[1] == "sandbox-helper" {
		helper(os.Args[2:])
	}
	// The test process owns the sandbox, as the node does.
	dir, err := os.MkdirTemp("", "sandbox-owner-")
	if err != nil {
		panic(err)
	}
	if err := Recover(dir); err != nil && runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		panic(err)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// need runs a test only with AGENTISCALE_TEST_SANDBOX=1 (the sandbox
// workflow), and fails it there when the sandbox cannot start.
func need(t *testing.T) {
	t.Helper()
	if os.Getenv("AGENTISCALE_TEST_SANDBOX") != "1" {
		t.Skip("set AGENTISCALE_TEST_SANDBOX=1")
	}
	if err := Available(); err != nil {
		t.Fatal(err)
	}
}

// TestAvailable reports whether the sandbox can start here, and why not.
func TestAvailable(t *testing.T) {
	need(t)
}

type fixture struct {
	work, outside, home string
	p                   *Policy
	// env is the environment of the run's commands.
	env []string
}

// setup makes a work directory with a git repository, a home of the run's
// own inside it, and a directory outside the policy.
func setup(t *testing.T) *fixture {
	t.Helper()
	need(t)
	f := &fixture{work: realDir(t), outside: realDir(t)}
	f.home = filepath.Join(f.work, "home")
	if err := os.MkdirAll(f.home, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, f.work, "init", "-q")
	protect, names := gitProtection(t, f.work, f.home)
	f.p = &Policy{
		Write:        []string{f.work},
		Protect:      protect,
		ProtectNames: names,
		Dir:          f.work,
	}
	f.env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + f.home, "TMPDIR=" + f.home}
	testEnv[f.p] = &f.env
	return f
}

func realDir(t *testing.T) string {
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// syncBuffer is a command's output that the test reads while the command
// still writes it.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// sh runs a shell script in the sandbox and gives its output and exit code.
func sh(t *testing.T, p *Policy, script string) (string, int) {
	t.Helper()
	r, cmd := start(t, p, "/bin/sh", "-c", script)
	defer r.Close()
	out, err := r.CombinedOutput(cmd)
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

// testEnv is each fixture policy's environment for its commands.
var testEnv = map[*Policy]*[]string{}

func envOf(p *Policy) []string {
	if e := testEnv[p]; e != nil {
		return *e
	}
	return []string{"PATH=/usr/bin:/bin"}
}

// start prepares a run of argv, not yet started.
func start(t *testing.T, p *Policy, argv ...string) (*Run, *exec.Cmd) {
	t.Helper()
	r, err := p.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := r.Command(envOf(p), argv...)
	if err != nil {
		r.Close()
		t.Fatal(err)
	}
	return r, cmd
}

// refused runs a script that must fail, and logs how.
func refused(t *testing.T, p *Policy, what, script string) {
	t.Helper()
	out, code := sh(t, p, script)
	if code == 0 {
		t.Errorf("%s: allowed, want refused\n%s", what, out)
		return
	}
	t.Logf("%s: refused (%d): %s", what, code, strings.TrimSpace(out))
}

func TestWorkDirIsWritable(t *testing.T) {
	f := setup(t)
	out, code := sh(t, f.p, `echo hi > a && mkdir -p d/e && echo there > d/e/b && cat a d/e/b && echo x > .git/objects/o && rm a`)
	if code != 0 || out != "hi\nthere\n" {
		t.Fatalf("got %d %q", code, out)
	}
}

func TestWriteOutsideRefused(t *testing.T) {
	f := setup(t)
	refused(t, f.p, "write outside", fmt.Sprintf(`echo x > %q/x`, f.outside))
	refused(t, f.p, "write /usr", `echo x > /usr/x`)
	if _, err := os.Stat(filepath.Join(f.outside, "x")); err == nil {
		t.Fatal("the file was written")
	}
}

// TestFileCreatedMidRunHeld is the gap srt has on Linux: a file created
// after the run started, outside what the run may read, must stay out of
// reach. The run waits until the test has made the file.
func TestFileCreatedMidRunHeld(t *testing.T) {
	f := setup(t)
	secret := filepath.Join(f.outside, "secret")
	r, cmd := start(t, f.p, "/bin/sh", "-c", `while [ ! -e go ]; do sleep 0.05; done; cat "$1"; echo "rc=$?"`, "sh", secret)
	defer r.Close()
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := r.Start(cmd, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	write(t, secret, "the secret\n")
	write(t, filepath.Join(f.work, "go"), "")
	cmd.Wait()
	if strings.Contains(out.String(), "the secret") || !strings.Contains(out.String(), "rc=1") {
		t.Fatalf("read a file created mid-run outside the policy:\n%s", out.String())
	}
	t.Logf("held: %s", strings.TrimSpace(out.String()))
}

func TestHomeAndOtherUsersHidden(t *testing.T) {
	f := setup(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	refused(t, f.p, "list the node user's home", fmt.Sprintf(`ls %q`, home))
}

func TestProtectedGitConfig(t *testing.T) {
	f := setup(t)
	os.RemoveAll(filepath.Join(f.work, ".git", "hooks"))
	f.p.Protect, f.p.ProtectNames = gitProtection(t, f.work, f.home)
	was, _ := os.ReadFile(filepath.Join(f.work, ".git", "config"))
	refused(t, f.p, "append to .git/config", `echo x >> .git/config`)
	refused(t, f.p, "replace .git/config", `echo x > c && mv c .git/config`)
	refused(t, f.p, "add a hook (hooks missing at start)", `mkdir -p .git/hooks; echo x > .git/hooks/pre-commit`)
	refused(t, f.p, "move .git away", `mv .git g`)
	refused(t, f.p, "hard link to .git/config, then write", `ln .git/config cfg && echo x >> cfg`)
	refused(t, f.p, "symlink swap of .git/hooks", `ln -s /tmp .git/hooks`)
	if b, _ := os.ReadFile(filepath.Join(f.work, ".git", "config")); string(b) != string(was) {
		t.Fatalf(".git/config changed: %q", b)
	}
}

// TestPlaceholderLeavesNothing: a protected path missing at start is
// refused during the run and absent afterwards.
func TestPlaceholderLeavesNothing(t *testing.T) {
	f := setup(t)
	mcp := filepath.Join(f.work, ".mcp.json")
	f.p.Protect = append(f.p.Protect, mcp)
	refused(t, f.p, "create a protected file missing at start", `echo '{}' > .mcp.json`)
	if _, err := os.Lstat(mcp); err == nil {
		t.Fatal(".mcp.json left behind")
	}
	if _, err := os.Lstat(filepath.Join(f.work, ".git", "config.worktree")); err == nil {
		t.Fatal(".git/config.worktree placeholder left behind")
	}
}

// TestPlaceholderHeldByEveryRun: two runs prepared together hold the same
// missing protected path; the first one's Close leaves it held for the
// second, and the last one's removes it.
func TestPlaceholderHeldByEveryRun(t *testing.T) {
	f := setup(t)
	mcp := filepath.Join(f.work, "sub", ".mcp.json")
	f.p.Protect = append(f.p.Protect, mcp)
	first, err := f.p.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	r, cmd := start(t, f.p, "/bin/sh", "-c", `mkdir -p sub && echo '{}' > sub/.mcp.json && echo wrote`)
	first.Close()
	out, err := r.CombinedOutput(cmd)
	r.Close()
	if err == nil || strings.Contains(string(out), "wrote") {
		t.Errorf("the second run wrote the protected path after the first closed: %v %s", err, out)
	}
	if _, err := os.Lstat(filepath.Join(f.work, "sub")); err == nil {
		t.Error("the placeholder outlived both runs")
	}
}

// TestDenyMissingAtStartHeld: a denied directory that isn't there when the
// run starts stays hidden when it is made during the run.
func TestDenyMissingAtStartHeld(t *testing.T) {
	f := setup(t)
	parent := realDir(t)
	later := filepath.Join(parent, "later")
	f.p.Read = []string{parent}
	f.p.Deny = []string{later + "/"}
	r, cmd := start(t, f.p, "/bin/sh", "-c", fmt.Sprintf(`sleep 1; cat %q/secret 2>&1 || echo hidden`, later))
	var out syncBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := r.Start(cmd, nil); err != nil {
		t.Fatal(err)
	}
	// Made by the owner, outside the run, once it has started.
	if err := os.MkdirAll(later, 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(later, "secret"), "the owner's secret\n")
	cmd.Wait()
	r.Close()
	t.Logf("in the run: %s", out.String())
	if strings.Contains(out.String(), "owner's secret") || !strings.Contains(out.String(), "hidden") {
		t.Errorf("a denied path made during the run was readable: %q", out.String())
	}
	if b, _ := os.ReadFile(filepath.Join(later, "secret")); string(b) != "the owner's secret\n" {
		t.Fatal("the owner's file was lost")
	}
}

// TestPinsAndProtectionKeepDenials: a directory pinned on the way to a
// protected path, or a protected path itself, doesn't bring back what a
// denied or read-only path under the writable one holds.
func TestPinsAndProtectionKeepDenials(t *testing.T) {
	f := setup(t)
	a := filepath.Join(f.work, "a")
	ro := filepath.Join(f.work, "ro")
	for _, d := range []string{filepath.Join(a, "secret"), filepath.Join(ro, "b")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(a, "secret", "key"), "secret\n")
	f.p.Deny = []string{filepath.Join(a, "secret")}
	f.p.Read = []string{ro}
	f.p.Protect = append(f.p.Protect, filepath.Join(a, "secret", "x", ".git", "config"), filepath.Join(a, "y", ".git", "config"), filepath.Join(ro, "b", "c", ".git", "config"))
	refused(t, f.p, "read a denied file under a pinned directory", `cat a/secret/key`)
	refused(t, f.p, "write a read-only directory under a pin", `echo x > ro/b/file`)
	out, code := sh(t, f.p, `echo x > a/file && echo ok`)
	if code != 0 || out != "ok\n" {
		t.Errorf("the writable directory: %d %q", code, out)
	}
}

// TestNestedGitCreatedMidRun checks ProtectNames on a repository the run
// makes itself. macOS must refuse it. Linux cannot: Landlock has no deny
// under an allowed tree, and mounts only cover what exists at start. The
// test logs the Linux result as the known gap.
func TestNestedGitCreatedMidRun(t *testing.T) {
	f := setup(t)
	cases := []struct{ what, script string }{
		{"git init style", `mkdir -p sub/.git && echo x > sub/.git/config`},
		{"rename a directory in as .git", `mkdir -p d sub2 && echo x > d/config && mv d sub2/.git`},
		{"hook in a new repository", `mkdir -p sub3/.git/hooks && echo x > sub3/.git/hooks/post-checkout`},
	}
	for _, c := range cases {
		out, code := sh(t, f.p, c.script)
		switch {
		case code != 0:
			t.Logf("%s: refused (%d): %s", c.what, code, strings.TrimSpace(out))
		case runtime.GOOS == "linux":
			t.Logf("GAP (linux): %s: allowed", c.what)
		default:
			t.Errorf("%s: allowed, want refused", c.what)
		}
	}
}

func TestNoDirectNetwork(t *testing.T) {
	f := setup(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "node-local") }))
	defer srv.Close()
	refused(t, f.p, "direct connect to the internet", `curl --noproxy '*' -sS -m 5 http://1.1.1.1/`)
	refused(t, f.p, "direct connect to a service on the node's loopback", fmt.Sprintf(`curl --noproxy '*' -sS -m 5 %s/`, srv.URL))
	if runtime.GOOS == "linux" {
		refused(t, f.p, "DNS", `getent hosts example.com`)
	}
}

// TestReadOnlyRun: a run that lists its directory under Read can read it
// and write only its temporary folder (RT-LVL-3).
func TestReadOnlyRun(t *testing.T) {
	f := setup(t)
	tmp := realDir(t)
	write(t, filepath.Join(f.work, "a"), "data\n")
	f.p.Read, f.p.Write = []string{f.work}, []string{tmp}
	f.env = []string{"PATH=/usr/bin:/bin", "HOME=" + tmp, "TMPDIR=" + tmp}
	out, code := sh(t, f.p, `cat a && echo t > "$TMPDIR/t" && cat "$TMPDIR/t"`)
	if code != 0 || out != "data\nt\n" {
		t.Fatalf("got %d %q", code, out)
	}
	refused(t, f.p, "write in a read-only directory", `echo x > b`)
	refused(t, f.p, "change a file in a read-only directory", `echo x >> a`)
	refused(t, f.p, "remove a file in a read-only directory", `rm a`)
	refused(t, f.p, "write Git's data in a read-only directory", `echo x > .git/objects/o`)
}

// TestDenyHidesUnderAllowed: a denied path under a readable one is out of
// reach, also for files made in it mid-run, and a path listed again under
// it is visible.
func TestDenyHidesUnderAllowed(t *testing.T) {
	f := setup(t)
	parent := realDir(t)
	data := filepath.Join(parent, "data")
	profile := filepath.Join(data, "agents", "a", "profile")
	write(t, filepath.Join(parent, "open"), "open\n")
	if err := os.MkdirAll(profile, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(data, "node.key"), "secret\n")
	write(t, filepath.Join(profile, "settings.json"), "{}\n")
	sock := filepath.Join(parent, "node.sock")
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.p.Read = []string{parent, profile}
	f.p.Deny = []string{data, sock}
	out, code := sh(t, f.p, fmt.Sprintf(`cat %q/open %q/settings.json`, parent, profile))
	if code != 0 || out != "open\n{}\n" {
		t.Fatalf("got %d %q", code, out)
	}
	refused(t, f.p, "read a denied file", fmt.Sprintf(`cat %q/node.key`, data))
	refused(t, f.p, "list a denied directory", fmt.Sprintf(`ls %q | grep -q node.key`, data))
	refused(t, f.p, "read a denied socket file", fmt.Sprintf(`test -s %q || cat %q/node.key`, sock, data))
	refused(t, f.p, "write in a path listed under a denied one", fmt.Sprintf(`echo x > %q/x`, profile))
}

func TestRelativeCommandRefused(t *testing.T) {
	f := setup(t)
	r, err := f.p.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Command(f.env, "sh", "-c", "true"); err == nil {
		t.Fatal("a command looked up on the run's PATH was accepted")
	}
}

// TestGitIncludesAndWorktreesHeld: what a Git configuration includes and
// each worktree's configuration are as read-only as .git/config.
func TestGitIncludesAndWorktreesHeld(t *testing.T) {
	f := setup(t)
	write(t, filepath.Join(f.work, ".git", "config"), "[include]\n\tpath = ../shared.gitconfig\n")
	write(t, filepath.Join(f.work, "shared.gitconfig"), "[core]\n")
	if err := os.MkdirAll(filepath.Join(f.work, ".git", "worktrees", "w"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.work, ".git", "worktrees", "w", "HEAD"), "x\n")
	f.p.Protect, f.p.ProtectNames = gitProtection(t, f.work, f.home)
	refused(t, f.p, "change an included configuration", `echo '[core] fsmonitor = evil' >> shared.gitconfig`)
	refused(t, f.p, "add a worktree's configuration", `echo x > .git/worktrees/w/config.worktree`)
	refused(t, f.p, "add .git/info/attributes", `mkdir -p .git/info; echo x > .git/info/attributes`)
	out, code := sh(t, f.p, `echo ref > .git/HEAD && echo i > .git/index && mkdir -p .git/refs/heads && echo r > .git/refs/heads/x && echo ok`)
	if code != 0 || out != "ok\n" {
		t.Fatalf("Git's own data: %d %q", code, out)
	}
}

// testProxy is a CONNECT and plain HTTP proxy that checks the run's
// credential and sends every request to one server, as the node's proxy
// would send an allowed one out.
func testProxy(t *testing.T, credential, upstream string, seen *[]string) func(net.Listener) {
	return func(ln net.Listener) {
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Proxy-Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("run:"+credential)) {
				http.Error(w, "credential", http.StatusProxyAuthRequired)
				return
			}
			*seen = append(*seen, r.Method+" "+r.Host)
			if r.Method == http.MethodConnect {
				http.Error(w, "no tunnels here", http.StatusForbidden)
				return
			}
			resp, err := http.Get("http://" + upstream + r.URL.Path)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			io.Copy(w, resp.Body)
		})}
		go srv.Serve(ln)
	}
}

// TestNetworkOnlyThroughTheRunsEnds: the run's HTTP traffic arrives on
// the listener made for it, with its credential, and a forward reaches the
// node server named for it; nothing else on the node's loopback is
// reachable.
func TestNetworkOnlyThroughTheRunsEnds(t *testing.T) {
	f := setup(t)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "site") }))
	defer site.Close()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "node") }))
	defer node.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "other") }))
	defer other.Close()
	cred := Credential()
	var seen []string
	nodeAddr := node.Listener.Addr().String()
	f.p.Network = &Network{Proxy: testProxy(t, cred, site.Listener.Addr().String(), &seen), Credential: cred, Forward: []string{nodeAddr}}
	r, err := f.p.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	inside := r.Addr(nodeAddr)
	if inside == "" {
		t.Fatal("no address for the forward")
	}
	cmd, err := r.Command(f.env, "/bin/sh", "-c", fmt.Sprintf(`curl -sS -m 10 http://example.test/x; echo; curl -sS -m 10 http://%s/`, inside))
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.CombinedOutput(cmd)
	if out := string(b); err != nil || out != "site\nnode" {
		t.Fatalf("got %v %q", err, out)
	}
	if len(seen) != 1 || seen[0] != "GET example.test" {
		t.Errorf("proxy saw %q", seen)
	}
	refused(t, f.p, "another server on the node's loopback", fmt.Sprintf(`curl --noproxy '*' -sS -m 5 %s/`, other.URL))
	refused(t, f.p, "the proxy without the run's credential", `p=$(echo "$HTTP_PROXY" | sed 's#//[^@]*@#//#'); curl -sS -m 10 -f -x "$p" http://example.test/`)
}

// TestCloseEndsTheRunsConnections: closing the run closes a connection it
// holds open through a forward, and the forward takes no new one.
func TestCloseEndsTheRunsConnections(t *testing.T) {
	f := setup(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.WriteString(c, "hello\n"); io.Copy(io.Discard, c) }()
		}
	}()
	target := ln.Addr().String()
	f.p.Network = &Network{Forward: []string{target}}
	r, err := f.p.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	host, port, _ := net.SplitHostPort(r.Addr(target))
	cmd, err := r.Command(f.env, "/bin/bash", "-c", fmt.Sprintf(`exec 3<>/dev/tcp/%s/%s && cat <&3`, host, port))
	if err != nil {
		t.Fatal(err)
	}
	var out syncBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := r.Start(cmd, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), "hello") && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	r.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		cmd.Process.Kill()
		t.Fatalf("the run's connection outlived Close: %q", out.String())
	}
	if !strings.Contains(out.String(), "hello") {
		t.Fatalf("never connected: %q", out.String())
	}
}

// TestEnvironmentIsTheCallers: the run gets the environment it is given,
// and nothing of the node's own (RT-LVL-4).
func TestEnvironmentIsTheCallers(t *testing.T) {
	f := setup(t)
	t.Setenv("AGENTISCALE_TEST_NODE_SECRET", "node-only")
	out, code := sh(t, f.p, `env`)
	if code != 0 {
		t.Fatalf("env: %d %s", code, out)
	}
	if strings.Contains(out, "node-only") {
		t.Fatalf("the node's environment reached the run:\n%s", out)
	}
	if !strings.Contains(out, "HOME="+f.home) {
		t.Fatalf("the given environment is missing:\n%s", out)
	}
}

// TestSubmoduleGitDataWritable: in a submodule's Git directory, Git's
// objects, refs, index and logs stay writable, and its configuration and
// hooks don't. On macOS, where names are held at every write, the run
// can't make or move in a new Git directory there either.
func TestSubmoduleGitDataWritable(t *testing.T) {
	f := setup(t)
	lib := realDir(t)
	git(t, lib, "init", "-q")
	git(t, lib, "commit", "-q", "--allow-empty", "-m", "x")
	git(t, f.work, "submodule", "add", "-q", lib, "vendor/lib")
	f.p.Protect, f.p.ProtectNames = gitProtection(t, f.work, f.home)
	m := ".git/modules/vendor/lib"
	out, code := sh(t, f.p, `set -e; m=`+m+`
mkdir -p $m/objects/ab && echo o > $m/objects/ab/cd
mkdir -p $m/refs/heads/topic && echo r > $m/refs/heads/topic/x
echo i > $m/index
mkdir -p $m/logs/refs/heads && echo l > $m/logs/refs/heads/x
echo ok`)
	if code != 0 || !strings.HasSuffix(out, "ok\n") {
		t.Errorf("Git's own data in the submodule: %d %q", code, out)
	}
	refused(t, f.p, "change the submodule's configuration", `echo '[core] fsmonitor = evil' >> `+m+`/config`)
	refused(t, f.p, "add a submodule hook", `mkdir -p `+m+`/hooks; echo x > `+m+`/hooks/post-checkout`)
	refused(t, f.p, "repoint the submodule checkout", `echo 'gitdir: /tmp/evil' > vendor/lib/.git`)
	if runtime.GOOS == "darwin" {
		refused(t, f.p, "make a new submodule Git directory", `mkdir .git/modules/evil`)
		refused(t, f.p, "move a directory in beside the submodule's data", `mkdir -p evil && echo "[core]" > evil/config && mv evil `+m+`/evil`)
	}
}

// TestSubmoduleDataUnderStricterRules: Git's own directories in a
// submodule's Git directory are writable only where the run may write:
// under a read-only or denied path there, nothing is made.
func TestSubmoduleDataUnderStricterRules(t *testing.T) {
	f := setup(t)
	lib := realDir(t)
	git(t, lib, "init", "-q")
	git(t, lib, "commit", "-q", "--allow-empty", "-m", "x")
	git(t, f.work, "submodule", "add", "-q", lib, "vendor/lib")
	f.p.Protect, f.p.ProtectNames = gitProtection(t, f.work, f.home)
	m := filepath.Join(f.work, ".git", "modules", "vendor", "lib")
	f.p.Read = []string{filepath.Join(m, "objects")}
	f.p.Deny = []string{filepath.Join(m, "refs")}
	refused(t, f.p, "make a directory in read-only objects", `mkdir `+filepath.Join(m, "objects", "zz"))
	refused(t, f.p, "make a directory in denied refs", `mkdir `+filepath.Join(m, "refs", "zz"))
	if _, err := os.Lstat(filepath.Join(m, "objects", "zz")); err == nil {
		t.Error("a directory was made in read-only objects")
	}
	out, code := sh(t, f.p, `mkdir `+filepath.Join(m, "logs", "zz")+` && echo ok`)
	if code != 0 || !strings.HasSuffix(out, "ok\n") {
		t.Errorf("Git's logs, still writable: %d %q", code, out)
	}
}

// TestMissingDenialsMakeNothingTheyNeedNot: a missing denied path not named
// as a directory is refused where the run could see it once made, rather
// than taken by a placeholder that would stop the service that makes it;
// under a path hidden already it needs nothing. A protected path under a
// read-only one gets no placeholder, and the host is left as it was.
func TestMissingDenialsMakeNothingTheyNeedNot(t *testing.T) {
	f := setup(t)
	parent := realDir(t)
	data := filepath.Join(parent, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	ro := filepath.Join(f.work, "ro")
	if err := os.Mkdir(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	f.p.Read = []string{parent, ro}
	f.p.Deny = []string{filepath.Join(parent, "node.sock")}
	if r, err := f.p.Prepare(); err == nil {
		r.Close()
		if runtime.GOOS == "linux" {
			t.Error("a missing denied socket the run could see was accepted")
		}
	}
	f.p.Deny = []string{data + "/", filepath.Join(data, "node.sock")}
	f.p.Protect = append(f.p.Protect, filepath.Join(ro, "missing", ".git", "config"))
	r, err := f.p.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	for _, p := range []string{filepath.Join(data, "node.sock"), filepath.Join(ro, "missing"), filepath.Join(parent, "node.sock")} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s was made", p)
		}
	}
}

// TestGitProtectionBesideAnotherRun: another run's placeholder for a
// missing .git is no repository to Git discovery, so a second run in the
// same directory still prepares.
func TestGitProtectionBesideAnotherRun(t *testing.T) {
	need(t)
	dir := realDir(t)
	protect, names := gitProtection(t, dir, "")
	p := &Policy{Write: []string{dir}, Protect: protect, ProtectNames: names, Dir: dir}
	first, err := p.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	again, _ := gitProtection(t, dir, "")
	if !slices.Contains(again, filepath.Join(dir, ".git", "config")) {
		t.Errorf("second discovery: %q", again)
	}
	second, err := (&Policy{Write: []string{dir}, Protect: again, ProtectNames: names, Dir: dir}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	second.Close()
}

// modelAccess is what the policy says of path at the run's start, the one
// precedence both platforms hold: the deepest rule whose path holds it,
// the stricter one at the same path (Deny, then Read, then Write), and,
// where that rule is Write, a protected path at or under it read-only.
func modelAccess(p *Policy, path string) (read, write bool) {
	best, kind := "", -1
	consider := func(paths []string, k int) {
		for _, q := range paths {
			q = resolveMissing(strings.TrimSuffix(q, "/"))
			if under(path, q) && (len(q) > len(best) || (len(q) == len(best) && k > kind)) {
				best, kind = q, k
			}
		}
	}
	const (
		write_ = iota
		read_
		deny_
	)
	consider(p.Write, write_)
	consider(p.Read, read_)
	consider(p.Deny, deny_)
	switch kind {
	case -1, deny_:
		return false, false
	case read_:
		return true, false
	}
	for _, q := range p.Protect {
		q = resolveMissing(strings.TrimSuffix(q, "/"))
		if under(path, q) && len(q) >= len(best) {
			return true, false
		}
	}
	return true, true
}

// modelDirs is the tree random policies are drawn over.
var modelDirs = []string{"a", "a/b", "a/b/c", "a/d", "e", "e/f"}

// randomPolicy draws overlapping Read, Write, Deny and Protect lists over
// dirs under root, with root itself readable or writable.
func randomPolicy(rng *mathrand.Rand, root string, dirs []string) *Policy {
	pick := func(n int) []string {
		var out []string
		for i := 0; i < n; i++ {
			out = append(out, filepath.Join(root, dirs[rng.Intn(len(dirs))]))
		}
		return out
	}
	p := &Policy{Read: pick(rng.Intn(3)), Write: append([]string{root}, pick(rng.Intn(3))...), Deny: pick(rng.Intn(3))}
	if rng.Intn(2) == 0 {
		p.Write = p.Write[1:]
		p.Read = append(p.Read, root)
	}
	for _, d := range pick(rng.Intn(3)) {
		if rng.Intn(2) == 0 {
			p.Protect = append(p.Protect, d+"/")
		} else {
			p.Protect = append(p.Protect, filepath.Join(d, "x"))
		}
	}
	return p
}

// TestRulesMatchTheModel holds the rules both platforms translate to the
// model, over many random policies: no sandbox needed.
func TestRulesMatchTheModel(t *testing.T) {
	seed := time.Now().UnixNano()
	if s := os.Getenv("AGENTISCALE_TEST_SANDBOX_SEED"); s != "" {
		fmt.Sscan(s, &seed)
	}
	t.Logf("seed %d (AGENTISCALE_TEST_SANDBOX_SEED)", seed)
	rng := mathrand.New(mathrand.NewSource(seed))
	root := "/model"
	for i := 0; i < 20000; i++ {
		p := randomPolicy(rng, root, modelDirs)
		rs := newRules(p, nil, nil)
		// Linux binds each pin writable: that must change nothing.
		pinned := newRules(p, nil, nil)
		for _, m := range pinned.pins() {
			pinned.set(m, ruleWrite)
		}
		for _, d := range append([]string{""}, modelDirs...) {
			for _, leaf := range []string{"", "x", "new"} {
				path := filepath.Join(root, d, leaf)
				mr, mw := modelAccess(p, path)
				if r, w := rs.access(path); r != mr || w != mw {
					t.Fatalf("policy %+v: %s: rules say read %v write %v, model %v %v", *p, path, r, w, mr, mw)
				}
				if r, w := pinned.access(path); r != mr || w != mw {
					t.Fatalf("policy %+v: %s: with pins read %v write %v, model %v %v", *p, path, r, w, mr, mw)
				}
			}
		}
	}
}

// TestPoliciesMatchTheModel builds random overlapping policies over one
// tree and checks, in a real run of each, that every file reads and
// writes, and every directory takes a new file, exactly as modelAccess
// says, and that the host is left as it was apart from what the run was
// let write. It holds the Linux mount plan and the macOS profile to the
// same model.
func TestPoliciesMatchTheModel(t *testing.T) {
	need(t)
	seed := time.Now().UnixNano()
	if s := os.Getenv("AGENTISCALE_TEST_SANDBOX_SEED"); s != "" {
		fmt.Sscan(s, &seed)
	}
	t.Logf("seed %d (AGENTISCALE_TEST_SANDBOX_SEED)", seed)
	rng := mathrand.New(mathrand.NewSource(seed))
	root := realDir(t)
	dirs := modelDirs
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(root, d, "x"), "content\n")
	}
	listing := func() []string {
		var out []string
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			out = append(out, p)
			return nil
		})
		return out
	}
	runs := 64
	if testing.Short() {
		runs = 6
	}
	for i := 0; i < runs; i++ {
		p := randomPolicy(rng, root, dirs)
		if p.check() != nil {
			continue
		}
		var script strings.Builder
		for _, d := range dirs {
			dir := filepath.Join(root, d)
			fmt.Fprintf(&script, "grep -q content %q 2>/dev/null && echo 'R %s'\n", filepath.Join(dir, "x"), d)
			fmt.Fprintf(&script, "echo w >> %q 2>/dev/null && echo 'W %s'\n", filepath.Join(dir, "x"), d)
			fmt.Fprintf(&script, "touch %q 2>/dev/null && echo 'C %s'\n", filepath.Join(dir, "new"), d)
			fmt.Fprintf(&script, "rm -f %q 2>/dev/null\n", filepath.Join(dir, "new"))
		}
		before := listing()
		out, _ := sh(t, p, script.String())
		got := map[string]bool{}
		for _, l := range strings.Split(out, "\n") {
			got[l] = true
		}
		for _, d := range dirs {
			dir := filepath.Join(root, d)
			fr, fw := modelAccess(p, filepath.Join(dir, "x"))
			_, dw := modelAccess(p, filepath.Join(dir, "new"))
			for _, c := range []struct {
				op   string
				want bool
			}{{"R", fr}, {"W", fw}, {"C", dw}} {
				if got[c.op+" "+d] != c.want {
					t.Errorf("policy %d %+v: %s %s: got %v, model %v", i, *p, c.op, d, got[c.op+" "+d], c.want)
				}
			}
		}
		if after := listing(); !slices.Equal(before, after) {
			t.Errorf("policy %d %+v: the host changed:\nbefore %q\nafter  %q", i, *p, before, after)
		}
	}
}

// TestConcurrentCloseWaitsForTheFirst: on every platform, a Close made
// while another runs returns only once the first has ended the run's
// listeners and connections, and a later one returns at once.
func TestConcurrentCloseWaitsForTheFirst(t *testing.T) {
	need(t)
	accepted := make(chan net.Listener, 1)
	r, err := (&Policy{Read: []string{realDir(t)}, Network: &Network{
		Proxy:      func(ln net.Listener) { accepted <- ln },
		Credential: Credential(),
	}}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	ln := <-accepted
	entered, release := make(chan struct{}), make(chan struct{})
	useSys(t, func(s *sysCalls) {
		s.connsClosing = func() {
			close(entered)
			<-release
		}
	})
	first := make(chan struct{})
	go func() { r.Close(); close(first) }()
	<-entered
	second := make(chan struct{})
	go func() { r.Close(); close(second) }()
	select {
	case <-second:
		t.Error("a second Close returned while the first was ending the run's connections")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	<-first
	<-second
	if _, err := ln.Accept(); err == nil {
		t.Error("the run's listener is open after Close")
	}
	sys.connsClosing = nil
	done := make(chan struct{})
	go func() { r.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("a Close after the run closed didn't return")
	}
}

// TestStartTakesOnlyTheRunsOwnCommands: a run starts the commands it gave
// and copies of them, and refuses another run's, or one changed since.
func TestStartTakesOnlyTheRunsOwnCommands(t *testing.T) {
	need(t)
	dir := realDir(t)
	a, err := (&Policy{Read: []string{dir}}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := (&Policy{Read: []string{dir}}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	cmd, err := a.Command([]string{"PATH=/usr/bin:/bin"}, "/bin/sh", "-c", "true")
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Start(cmd, nil); !errors.Is(err, errNotGiven) {
		t.Errorf("a run started another run's command: %v", err)
	}
	changed := *cmd
	changed.Args = append([]string{cmd.Args[0], "--bind", "/", "/"}, cmd.Args[1:]...)
	if err := a.Start(&changed, nil); !errors.Is(err, errNotGiven) {
		t.Errorf("a run started a command changed since it gave it: %v", err)
	}
	if err := a.Start(exec.Command("/bin/true"), nil); !errors.Is(err, errNotGiven) {
		t.Errorf("a run started a command it didn't give: %v", err)
	}
	copied := *cmd
	if out, err := a.CombinedOutput(&copied); err != nil {
		t.Errorf("a copy of the run's command: %v %s", err, out)
	}
}
