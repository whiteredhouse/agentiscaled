//go:build linux || darwin

package sandbox

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	Main()
	if len(os.Args) > 1 && os.Args[1] == "spike-helper" {
		helper(os.Args[2:])
	}
	os.Exit(m.Run())
}

// need runs a test only with AGENTISCALE_TEST_SANDBOX=1 (the spike's own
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
}

// setup makes a work directory with a git repository, a home of the run's
// own inside it, and a directory outside the policy.
func setup(t *testing.T) *fixture {
	t.Helper()
	need(t)
	f := &fixture{work: realDir(t), outside: realDir(t)}
	f.home = filepath.Join(f.work, "home")
	for _, d := range []string{f.home, filepath.Join(f.work, ".git", "objects")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(f.work, ".git", "config"), "[core]\n")
	write(t, filepath.Join(f.work, ".git", "HEAD"), "ref: refs/heads/main\n")
	f.p = &Policy{
		Write:        []string{f.work},
		Protect:      []string{filepath.Join(f.work, ".git", "config"), filepath.Join(f.work, ".git", "hooks") + "/"},
		ProtectNames: []string{".git/config", ".git/hooks"},
		Dir:          f.work,
		Env:          []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + f.home, "TMPDIR=" + f.home},
	}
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

// sh runs a shell script in the sandbox and gives its output and exit code.
func sh(t *testing.T, p *Policy, script string) (string, int) {
	t.Helper()
	r, err := p.Command("/bin/sh", "-c", script)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	out, err := r.Cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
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
	r, err := f.p.Command("/bin/sh", "-c", `while [ ! -e go ]; do sleep 0.05; done; cat "$1"; echo "rc=$?"`, "sh", secret)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var out strings.Builder
	r.Cmd.Stdout, r.Cmd.Stderr = &out, &out
	if err := r.Cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	write(t, secret, "the secret\n")
	write(t, filepath.Join(f.work, "go"), "")
	r.Cmd.Wait()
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
	refused(t, f.p, "append to .git/config", `echo x >> .git/config`)
	refused(t, f.p, "replace .git/config", `echo x > c && mv c .git/config`)
	refused(t, f.p, "add a hook (hooks missing at start)", `mkdir -p .git/hooks; echo x > .git/hooks/pre-commit`)
	refused(t, f.p, "move .git away", `mv .git g`)
	refused(t, f.p, "hard link to .git/config, then write", `ln .git/config cfg && echo x >> cfg`)
	refused(t, f.p, "symlink swap of .git/hooks", `ln -s /tmp .git/hooks`)
	if b, _ := os.ReadFile(filepath.Join(f.work, ".git", "config")); string(b) != "[core]\n" {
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
	if _, err := os.Lstat(filepath.Join(f.work, ".git", "hooks")); err == nil {
		t.Fatal(".git/hooks placeholder left behind")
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

func TestProxyEgress(t *testing.T) {
	f := setup(t)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "plain-ok") }))
	defer plain.Close()
	tls := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "tls-ok") }))
	defer tls.Close()
	var log []string
	f.p.Proxy = &Proxy{
		Allow: []string{"allowed.test", "secure.test"},
		Map:   map[string]string{"allowed.test:80": plain.Listener.Addr().String(), "secure.test:443": tls.Listener.Addr().String()},
		Log:   func(s string) { log = append(log, s) },
	}
	out, code := sh(t, f.p, `curl -sS -m 10 http://allowed.test/ && echo && curl -k -sS -m 10 https://secure.test/`)
	if code != 0 || out != "plain-ok\ntls-ok" {
		t.Fatalf("got %d %q", code, out)
	}
	out, code = sh(t, f.p, `curl -sS -m 10 -o /dev/null -w '%{http_code}' http://denied.test/; curl -sS -m 10 https://denied.test/`)
	if code == 0 || !strings.HasPrefix(out, "403") {
		t.Fatalf("a host not allowed: got %d %q", code, out)
	}
	t.Logf("proxy log: %q", log)
}

// TestProxyNeedsToken: on macOS the proxy listens on the node's loopback,
// so a request without the run's credential is refused.
func TestProxyNeedsToken(t *testing.T) {
	f := setup(t)
	f.p.Proxy = &Proxy{Allow: []string{"example.com"}}
	out, _ := sh(t, f.p, `p=$(echo "$HTTP_PROXY" | sed 's#//[^@]*@#//#'); curl -sS -m 10 -o /dev/null -w '%{http_code}' -x "$p" http://example.com/`)
	if !strings.HasPrefix(out, "407") {
		t.Fatalf("got %q, want 407", out)
	}
}

// TestInternetThroughProxy reaches a real host, where the network allows
// it (AGENTISCALE_TEST_SANDBOX_INTERNET=1). AGENTISCALE_TEST_SANDBOX_UPSTREAM
// names a proxy the node itself must use.
func TestInternetThroughProxy(t *testing.T) {
	if os.Getenv("AGENTISCALE_TEST_SANDBOX_INTERNET") != "1" {
		t.Skip("set AGENTISCALE_TEST_SANDBOX_INTERNET=1")
	}
	f := setup(t)
	f.p.Proxy = &Proxy{Allow: []string{"example.com"}}
	upstream(t, f.p)
	out, code := sh(t, f.p, `curl -sS -m 20 -o /dev/null -w '%{http_code}' https://example.com/; echo; curl -sS -m 20 https://www.google.com/ 2>&1 | head -c 200`)
	if !strings.HasPrefix(out, "200\n") || !strings.Contains(out, "403") {
		t.Fatalf("want example.com 200 and google.com refused, got %d %q", code, out)
	}
	t.Logf("%s", out)
}
