package sandbox

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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
		// owner directory, readable parent, denied path, then "crash" to
		// end without closing the run, "crash-at:<step>" to end at that
		// step of making the placeholder, or "close" to close it once
		// stdin ends.
		if at, ok := strings.CutPrefix(args[4], "crash-at:"); ok {
			stepHook = func(s string) {
				if s == at {
					os.Exit(3)
				}
			}
		}
		if err = Recover(args[1]); err != nil {
			break
		}
		var r *Run
		if r, err = (&Policy{Read: []string{args[2]}, Deny: []string{args[3] + "/"}}).Prepare(); err != nil {
			break
		}
		fmt.Println("held")
		if args[4] != "close" {
			os.Exit(0)
		}
		io.Copy(io.Discard, os.Stdin)
		r.Close()
	case "prepare":
		// without Recover
		_, err = (&Policy{Read: []string{args[1]}}).Prepare()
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

// TestPlaceholderLeftAtEveryStepIsRemoved: a node that dies at any step of
// making a placeholder, or holding it, leaves nothing the next start
// doesn't remove: no placeholder, no temporary name, no record.
func TestPlaceholderLeftAtEveryStepIsRemoved(t *testing.T) {
	need(t)
	for _, at := range []string{"crash-at:create-recorded", "crash-at:create-made", "crash-at:create-identified", "crash-at:create-renamed", "crash"} {
		t.Run(at, func(t *testing.T) {
			dir, parent := realDir(t), realDir(t)
			data := filepath.Join(parent, "data")
			out, _ := helperCmd("hold-placeholder", dir, parent, data, at).CombinedOutput()
			if at == "crash" && !strings.Contains(string(out), "held") {
				t.Fatalf("%s", out)
			}
			if out, err := helperCmd("recover", dir).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if left, _ := os.ReadDir(parent); len(left) != 0 {
				t.Errorf("left on the host: %v", left)
			}
			b, err := os.ReadFile(filepath.Join(dir, "placeholders.json"))
			if err != nil || string(b) != "[]" {
				t.Errorf("records left: %q %v", b, err)
			}
		})
	}
}

// TestOnlyTheOwnerPrepares: a process that hasn't claimed the sandbox
// prepares no run, and none claims it while the owner lives.
func TestOnlyTheOwnerPrepares(t *testing.T) {
	need(t)
	out, err := helperCmd("prepare", realDir(t)).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "doesn't own the sandbox") {
		t.Errorf("a process without the sandbox prepared a run: %v %s", err, out)
	}
	owner.Lock()
	dir := owner.dir
	owner.Unlock()
	out, err = helperCmd("recover", dir).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "another process owns") {
		t.Errorf("a second owner: %v %s", err, out)
	}
}

// TestUnreadableJournalRefusesOwnership: an owner that can't read what an
// earlier one recorded prepares no run.
func TestUnreadableJournalRefusesOwnership(t *testing.T) {
	dir := realDir(t)
	if err := os.Mkdir(filepath.Join(dir, "placeholders.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := helperCmd("recover", dir).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "journal") {
		t.Errorf("owned with an unreadable journal: %v %s", err, out)
	}
}

// TestEveryMountCountsAPlaceholder: a run that mounts a placeholder in any
// way, here read-only, keeps it after the run that made it closes.
func TestEveryMountCountsAPlaceholder(t *testing.T) {
	need(t)
	parent := realDir(t)
	data := filepath.Join(parent, "data")
	maker, err := (&Policy{Read: []string{parent}, Deny: []string{data + "/"}}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	reader, err := (&Policy{Read: []string{parent, data}}).Prepare()
	if err != nil {
		maker.Close()
		t.Fatal(err)
	}
	maker.Close()
	if _, err := os.Lstat(data); err != nil {
		t.Fatalf("removed under a run that mounts it: %v", err)
	}
	reader.Close()
	if _, err := os.Lstat(data); err == nil {
		t.Error("left after the last run closed")
	}
}

// TestCloseStopsTheRunFirst: Close ends what still runs in the run's
// sandbox before it removes the run's placeholders.
func TestCloseStopsTheRunFirst(t *testing.T) {
	need(t)
	parent := realDir(t)
	data := filepath.Join(parent, "data")
	r, err := (&Policy{Read: []string{parent}, Deny: []string{data + "/"}}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := r.Command(nil, "/bin/sh", "-c", "sleep 60 & sleep 60")
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	r.Close()
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Close took %s", d)
	}
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("the run still runs after Close")
	}
	if _, err := os.Lstat(data); err == nil {
		t.Error("the placeholder stayed after the run stopped")
	}
}
