package sandbox

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"unsafe"

	"golang.org/x/sys/unix"
)

// helper is this test binary run inside a sandbox to try system calls a
// shell cannot make. It prints "allowed" or the error.
func helper(args []string) {
	var err error
	switch args[0] {
	case "io_uring":
		params := make([]byte, 120)
		var fd uintptr
		var errno unix.Errno
		fd, _, errno = unix.Syscall(unix.SYS_IO_URING_SETUP, 1, uintptr(unsafePointer(params)), 0)
		if errno != 0 {
			err = errno
		} else {
			unix.Close(int(fd))
		}
	case "vsock":
		var fd int
		fd, err = unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM, 0)
		if err == nil {
			unix.Close(fd)
		}
	case "bpf":
		_, _, errno := unix.Syscall(unix.SYS_BPF, 0, 0, 0)
		if errno != unix.EPERM {
			errno = 0 // EINVAL and the like: the call got through
		}
		if errno != 0 {
			err = errno
		}
	case "abstract":
		var c net.Conn
		c, err = net.Dial("unix", "@"+args[1])
		if err == nil {
			c.Close()
		}
	case "hold-placeholder":
		// journal, readable parent, denied path, then "crash" to end
		// without closing the run, or "close" to close it once stdin
		// ends.
		if err = Recover(args[1]); err != nil {
			break
		}
		var r *Run
		if r, err = (&Policy{Read: []string{args[2]}, Deny: []string{args[3] + "/"}}).Prepare(); err != nil {
			break
		}
		fmt.Println("held")
		if args[4] == "crash" {
			os.Exit(0)
		}
		io.Copy(io.Discard, os.Stdin)
		r.Close()
	case "recover":
		err = Recover(args[1])
	}
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println("allowed")
	os.Exit(0)
}

// copyHelper puts this test binary where the run may execute it.
func copyHelper(t *testing.T, f *fixture) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(f.work, "helper")
	if err := os.WriteFile(dst, b, 0o755); err != nil {
		t.Fatal(err)
	}
	return dst
}

func TestKernelSurfacesRefused(t *testing.T) {
	f := setup(t)
	h := copyHelper(t, f)
	for _, c := range []string{"io_uring", "vsock", "bpf"} {
		refused(t, f.p, c, h+" sandbox-helper "+c)
	}
}

// TestAbstractSocketOfNodeUnreachable: abstract Unix sockets ignore the
// file system, so a node-side one is the classic way out of a mount-only
// sandbox. The network namespace and Landlock scoping both hold it.
func TestAbstractSocketOfNodeUnreachable(t *testing.T) {
	f := setup(t)
	name := fmt.Sprintf("agentiscale-sandbox-test-%d", os.Getpid())
	ln, err := net.Listen("unix", "@"+name)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	h := copyHelper(t, f)
	refused(t, f.p, "abstract socket on the node", h+" sandbox-helper abstract "+name)
}

func TestNoUserNamespacesOrMounts(t *testing.T) {
	f := setup(t)
	refused(t, f.p, "new user namespace", `unshare -U true`)
	refused(t, f.p, "mount", `unshare -m mount -t tmpfs none /tmp`)
	refused(t, f.p, "inner bubblewrap", `bwrap --ro-bind / / --unshare-user --unshare-net true`)
}

func TestOtherProcessesHidden(t *testing.T) {
	f := setup(t)
	out, _ := sh(t, f.p, `ls /proc | grep -c '^[0-9]'`)
	t.Logf("processes visible in the run: %s", strings.TrimSpace(out))
	if n, _ := strconv.Atoi(strings.TrimSpace(out)); n == 0 || n > 6 {
		t.Errorf("sees %s processes", out)
	}
}

// TestNestedInnerBubblewrap: with Nested the CLI's own bubblewrap works
// inside. With Landlock file rules (forced here) it does not, because a
// Landlock domain that handles file access refuses every mount.
func TestNestedInnerBubblewrap(t *testing.T) {
	f := setup(t)
	f.p.Nested = true
	inner := `bwrap --ro-bind / / --dev /dev --unshare-user --unshare-net --unshare-pid sh -c 'echo inner-ok'`
	out, code := sh(t, f.p, inner)
	if code != 0 || !strings.Contains(out, "inner-ok") {
		t.Fatalf("inner bubblewrap with Nested: %d %s", code, out)
	}
	f.p.landlockNested = true
	out, code = sh(t, f.p, inner)
	t.Logf("inner bubblewrap under Landlock file rules: %d %s", code, strings.TrimSpace(out))
	if code == 0 {
		t.Error("inner bubblewrap ran under Landlock file rules")
	}
}

func unsafePointer(b []byte) unsafe.Pointer { return unsafe.Pointer(&b[0]) }

// TestNoServiceManagerOutside: the run can't hand work to the user's
// service manager, which would start it outside the run (RT-LVL-2): the
// user's runtime directory, and so the D-Bus and systemd sockets in it,
// isn't there.
func TestNoServiceManagerOutside(t *testing.T) {
	f := setup(t)
	refused(t, f.p, "the user's runtime directory", fmt.Sprintf(`ls /run/user/%d`, os.Getuid()))
	refused(t, f.p, "the system bus", `test -e /run/dbus/system_bus_socket`)
	refused(t, f.p, "systemd-run --user", `systemd-run --user --quiet true`)
}

// TestDeniedPlaceholderHeldByEveryRun: a run that denies the path another
// run's placeholder holds takes a hold of its own, so the placeholder
// stays until the last of them closes.
func TestDeniedPlaceholderHeldByEveryRun(t *testing.T) {
	need(t)
	parent := realDir(t)
	data := filepath.Join(parent, "data")
	p := &Policy{Read: []string{parent}, Deny: []string{data + "/"}}
	first, err := p.Prepare()
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.Prepare()
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	first.Close()
	if _, err := os.Lstat(data); err != nil {
		t.Errorf("the placeholder went with the first run, under the second: %v", err)
	}
	second.Close()
	if _, err := os.Lstat(data); err == nil {
		t.Error("the placeholder stayed after the last run")
	}
}

// TestProtectedNamesOnlyWhereWritable: the search for protected names
// reads no directory the run can't write, so a denied directory the node
// can't read either doesn't stop the run, and a name under a read-only or
// denied one needs no hold.
func TestProtectedNamesOnlyWhereWritable(t *testing.T) {
	w := realDir(t)
	for _, d := range []string{"ok/.git", "hidden/.git", "ro/.git"} {
		if err := os.MkdirAll(filepath.Join(w, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	hidden, ro := filepath.Join(w, "hidden"), filepath.Join(w, "ro")
	if os.Getuid() != 0 {
		if err := os.Chmod(hidden, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(hidden, 0o755) })
	}
	p := &Policy{Write: []string{w}, Read: []string{ro}, Deny: []string{hidden}, ProtectNames: []string{".git"}}
	got, err := protectCandidates(p, newRules(p, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].path != filepath.Join(w, "ok", ".git") {
		t.Errorf("got %v, want only %s", got, filepath.Join(w, "ok", ".git"))
	}
	if os.Getuid() == 0 {
		return // root reads the unreadable directory anyway
	}
	need(t)
	r, err := p.Prepare()
	if err != nil {
		t.Fatalf("a denied directory the node can't read stopped the run: %v", err)
	}
	r.Close()
}

// useJournal points this process's placeholder journal at a fresh
// directory for one test, and back after it.
func useJournal(t *testing.T) string {
	t.Helper()
	dir := realDir(t)
	placeholders.Lock()
	old := placeholders.journal
	placeholders.Unlock()
	if err := Recover(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		placeholders.Lock()
		placeholders.journal = old
		placeholders.Unlock()
	})
	return dir
}

// helperCmd runs this test binary's helper outside any sandbox.
func helperCmd(args ...string) *exec.Cmd {
	return exec.Command(os.Args[0], append([]string{"sandbox-helper"}, args...)...)
}

// TestPlaceholderLeftByACrashIsRemoved: a node that ends without closing
// its runs leaves its placeholders recorded, and the next start removes
// them.
func TestPlaceholderLeftByACrashIsRemoved(t *testing.T) {
	need(t)
	journal, parent := realDir(t), realDir(t)
	data := filepath.Join(parent, "data")
	out, err := helperCmd("hold-placeholder", journal, parent, data, "crash").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "held") {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Lstat(data); err != nil {
		t.Fatalf("no placeholder after the crash: %v", err)
	}
	if out, err := helperCmd("recover", journal).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Lstat(data); err == nil {
		t.Error("the placeholder stayed after the next start")
	}
}

// TestPlaceholderHeldAcrossProcesses: a run of another process that
// mounts over a placeholder keeps it, through the process that made it
// closing and a recovery, until that run closes; then a recovery removes
// it.
func TestPlaceholderHeldAcrossProcesses(t *testing.T) {
	need(t)
	useJournal(t)
	journal, parent := realDir(t), realDir(t)
	data := filepath.Join(parent, "data")
	other := helperCmd("hold-placeholder", journal, parent, data, "close")
	stdin, _ := other.StdinPipe()
	stdout, _ := other.StdoutPipe()
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	if line, _ := bufio.NewReader(stdout).ReadString('\n'); line != "held\n" {
		stdin.Close()
		other.Wait()
		t.Fatalf("other process: %q", line)
	}
	mine, err := (&Policy{Read: []string{parent}, Deny: []string{data + "/"}}).Prepare()
	if err != nil {
		stdin.Close()
		other.Wait()
		t.Fatal(err)
	}
	stdin.Close()
	if err := other.Wait(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(data); err != nil {
		t.Fatalf("the other process removed the placeholder this run holds: %v", err)
	}
	if out, err := helperCmd("recover", journal).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Lstat(data); err != nil {
		t.Fatalf("a recovery removed the placeholder this run holds: %v", err)
	}
	mine.Close()
	if out, err := helperCmd("recover", journal).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Lstat(data); err == nil {
		t.Error("the placeholder stayed once no run held it")
	}
}

// TestPlaceholderWithSomethingInItIsKept: recovery removes only what is
// still as it was made.
func TestPlaceholderWithSomethingInItIsKept(t *testing.T) {
	need(t)
	journal, parent := realDir(t), realDir(t)
	data := filepath.Join(parent, "data")
	if out, err := helperCmd("hold-placeholder", journal, parent, data, "crash").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	write(t, filepath.Join(data, "made-since"), "x")
	if out, err := helperCmd("recover", journal).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Lstat(filepath.Join(data, "made-since")); err != nil {
		t.Errorf("recovery removed what was made in the placeholder since: %v", err)
	}
}
