package sandbox

import (
	"cmp"
	"encoding/json"
	"errors"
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
			sys.step = func(s string) {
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
	case "run-crash", "unconfirmed-close":
		// owner directory, readable parent, denied path: a run whose
		// command, started, the owner has recorded; then end without
		// closing it (run-crash), or close it unseen to stop, and a
		// second run of the same policy after (unconfirmed-close).
		if args[0] == "unconfirmed-close" {
			sys.waitStopped = func(int, time.Time) bool { return false }
		}
		if err = Recover(args[1]); err != nil {
			break
		}
		policy := &Policy{Read: []string{args[2]}, Deny: []string{args[3] + "/"}}
		var r *Run
		if r, err = policy.Prepare(); err != nil {
			break
		}
		var cmd *exec.Cmd
		if cmd, err = r.Command([]string{"PATH=/usr/bin:/bin"}, "/bin/sleep", "60"); err != nil {
			break
		}
		if err = r.Start(cmd, nil); err != nil {
			break
		}
		if err = waitRecorded(args[1]); err != nil {
			break
		}
		if args[0] == "run-crash" {
			fmt.Println("running")
			os.Exit(0)
		}
		r.Close()
		if r, err = policy.Prepare(); err != nil {
			break
		}
		r.Close()
		j, _ := readJournal(filepath.Join(args[1], "journal.json"))
		if _, serr := os.Lstat(args[3]); serr == nil && len(j.Sandboxes) == 1 && len(j.Placeholders) == 1 {
			fmt.Println("kept")
		}
		os.Exit(0)
	case "recover-unconfirmed":
		sys.recordedGone = func(process, time.Time) bool { return false }
		err = Recover(args[1])
	case "prepare":
		// without Recover
		_, err = (&Policy{Read: []string{args[1]}}).Prepare()
	case "recover":
		err = Recover(args[1])
	case "available":
		// without Recover: a command asks this too
		err = Available()
	case "stress":
		err = stress(args[1:])
	case "recover-check":
		err = recoverCheck(args[1:])
	}
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	fmt.Println("allowed")
	os.Exit(0)
}

// waitRecorded waits for the journal in dir to record a sandbox.
func waitRecorded(dir string) error {
	for range 200 {
		if j, err := readJournal(filepath.Join(dir, "journal.json")); err == nil && len(j.Sandboxes) > 0 {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("no sandbox recorded")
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
// Landlock domain that handles file access refuses every mount. Where the
// system's AppArmor profile refuses it (Ubuntu 26.04), CanNest says so.
func TestNestedInnerBubblewrap(t *testing.T) {
	f := setup(t)
	f.p.Nested = true
	inner := `bwrap --ro-bind / / --dev /dev --unshare-user --unshare-net --unshare-pid sh -c 'echo inner-ok'`
	out, code := sh(t, f.p, inner)
	can, err := CanNest()
	if err != nil {
		t.Fatal(err)
	}
	if !can {
		if systemSetting(usernsRestricted) != "1" || code == 0 {
			t.Fatalf("CanNest is false, and the inner bubblewrap gives %d %s", code, out)
		}
		t.Logf("no inner bubblewrap here: %d %s", code, strings.TrimSpace(out))
		return
	}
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

// TestBwrapRefused: only bubblewrap's own word that the system refuses it
// counts as a refusal, not a trial that fails some other way.
func TestBwrapRefused(t *testing.T) {
	for _, tc := range []struct {
		script string
		want   bool
	}{
		{"echo 'bwrap: loopback: Failed RTM_NEWADDR: Operation not permitted' >&2; exit 1", true},
		{"echo 'bwrap: setting up uid map: Permission denied' >&2; exit 1", true},
		{"echo 'bwrap: No permissions to create a new namespace, likely because the kernel does not allow non-privileged user namespaces.' >&2; exit 1", true},
		{"echo 'bwrap: Creating new namespace failed: Resource temporarily unavailable' >&2; exit 1", false},
		{"echo 'bwrap: Creating new namespace failed: No space left on device' >&2; exit 1", false},
		{"echo 'sh: /usr/bin/bwrap: Permission denied' >&2; exit 126", false},
		{"echo 'bwrap: loopback: Failed RTM_NEWADDR: Operation not permitted' >&2; kill -9 $$", false},
		{"exit 1", false},
		{"exit 0", false},
	} {
		out, err := exec.Command("sh", "-c", tc.script).CombinedOutput()
		if got := bwrapRefused(out, err); got != tc.want {
			t.Errorf("%s: %v", tc.script, got)
		}
	}
}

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
			checkJournalEmpty(t, dir)
		})
	}
}

// TestOnlyTheOwnerPrepares: a process that hasn't claimed the sandbox
// prepares no run, though it may ask whether runs can start here
// (Available), and none claims it while the owner lives.
func TestOnlyTheOwnerPrepares(t *testing.T) {
	need(t)
	out, err := helperCmd("prepare", realDir(t)).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "doesn't own the sandbox") {
		t.Errorf("a process without the sandbox prepared a run: %v %s", err, out)
	}
	if out, err := helperCmd("available").CombinedOutput(); err != nil {
		t.Errorf("Available outside the owner: %v %s", err, out)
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
	if err := os.Mkdir(filepath.Join(dir, "journal.json"), 0o700); err != nil {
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
	if err := r.Start(cmd, nil); err != nil {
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

// checkJournalEmpty fails the test unless the journal in dir records
// nothing.
func checkJournalEmpty(t *testing.T, dir string) {
	t.Helper()
	j, err := readJournal(filepath.Join(dir, "journal.json"))
	if err != nil || len(j.Placeholders) != 0 || len(j.Sandboxes) != 0 {
		t.Errorf("records left: %+v %v", j, err)
	}
}

// TestUnconfirmedStopKeepsThePlaceholder: a run whose sandbox isn't seen
// to stop keeps its placeholder counted, so that no later run's close
// removes it, and recorded; the next start, seeing the sandbox stopped,
// removes it.
func TestUnconfirmedStopKeepsThePlaceholder(t *testing.T) {
	need(t)
	dir, parent := realDir(t), realDir(t)
	data := filepath.Join(parent, "data")
	out, err := helperCmd("unconfirmed-close", dir, parent, data).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "kept") {
		t.Fatalf("the placeholder or its records went: %v %s", err, out)
	}
	if out, err := helperCmd("recover", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Lstat(data); err == nil {
		t.Error("the placeholder stayed after the next start")
	}
	checkJournalEmpty(t, dir)
}

// TestRestartStopsTheLastOwnersSandboxes: an owner that ends with a run's
// command running leaves its sandbox recorded; the next start ends that
// sandbox before it removes the placeholder.
func TestRestartStopsTheLastOwnersSandboxes(t *testing.T) {
	need(t)
	dir, parent := realDir(t), realDir(t)
	data := filepath.Join(parent, "data")
	out, err := helperCmd("run-crash", dir, parent, data).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "running") {
		t.Fatalf("%v: %s", err, out)
	}
	j, err := readJournal(filepath.Join(dir, "journal.json"))
	if err != nil || len(j.Sandboxes) != 1 {
		t.Fatalf("recorded %+v %v", j, err)
	}
	if out, err := helperCmd("recover", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if p := j.Sandboxes[0]; runs(p) {
		t.Errorf("the last owner's sandbox runs after the next start: %+v", p)
	}
	if _, err := os.Lstat(data); err == nil {
		t.Error("the placeholder stayed after the next start")
	}
	checkJournalEmpty(t, dir)
}

// runs says whether the recorded process p runs: it has the pid and has
// not exited (a zombie has).
func runs(p process) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", p.Pid))
	if err != nil {
		return false
	}
	start, err := startTime(p.Pid)
	if err != nil || start != p.Start {
		return false
	}
	i := strings.LastIndexByte(string(b), ')')
	return i < 0 || !strings.HasPrefix(strings.TrimSpace(string(b[i+1:])), "Z")
}

// TestRestartKillsARecordedSandbox: a recorded sandbox that still runs at
// the next start is killed and waited for; one the start can't see stop
// keeps its record, and every recorded placeholder stays.
func TestRestartKillsARecordedSandbox(t *testing.T) {
	need(t)
	dir, parent := realDir(t), realDir(t)
	// A process standing for the sandbox's init.
	sleep := exec.Command("/bin/sleep", "60")
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- sleep.Wait() }()
	t.Cleanup(func() { sleep.Process.Kill() })
	start, err := startTime(sleep.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	boot, err := bootID()
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(parent, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Lstat(data, &st); err != nil {
		t.Fatal(err)
	}
	j := journal{
		Placeholders: []record{{Path: data, Temp: filepath.Join(parent, ".agentiscale-placeholder-0"), ID: &fileID{uint64(st.Dev), st.Ino}}},
		Sandboxes:    []process{{Boot: boot, Pid: sleep.Process.Pid, Start: start}},
	}
	b, _ := json.Marshal(j)
	write(t, filepath.Join(dir, "journal.json"), string(b))

	if out, err := helperCmd("recover-unconfirmed", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Lstat(data); err != nil {
		t.Error("a placeholder went while a recorded sandbox may run")
	}
	if got, _ := readJournal(filepath.Join(dir, "journal.json")); len(got.Sandboxes) != 1 || len(got.Placeholders) != 1 {
		t.Errorf("records went while a recorded sandbox may run: %+v", got)
	}

	if out, err := helperCmd("recover", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("the recorded sandbox still runs after the start")
	}
	if _, err := os.Lstat(data); err == nil {
		t.Error("the placeholder stayed after its sandbox stopped")
	}
	checkJournalEmpty(t, dir)

	// A record whose pid another process has now names a sandbox that
	// has ended: that process is left alone.
	other := exec.Command("/bin/sleep", "60")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Process.Kill(); other.Wait() })
	otherStart, _ := startTime(other.Process.Pid)
	if !stopRecorded(process{Boot: boot, Pid: other.Process.Pid, Start: otherStart + 1}, time.Now().Add(time.Second)) {
		t.Error("a record with another start time wasn't taken as ended")
	}
	if !stopRecorded(process{Boot: "another boot", Pid: other.Process.Pid, Start: otherStart}, time.Now().Add(time.Second)) {
		t.Error("a record of another boot wasn't taken as ended")
	}
	if err := other.Process.Signal(unix.Signal(0)); err != nil {
		t.Errorf("a process that isn't the recorded one was stopped: %v", err)
	}
}

// TestUnansweredSandboxRunsNothing: a sandbox the owner can't identify
// isn't answered, and its program never starts; with nothing of the run's
// started, its placeholder goes at close.
func TestUnansweredSandboxRunsNothing(t *testing.T) {
	need(t)
	parent := realDir(t)
	data, marker := filepath.Join(parent, "data"), filepath.Join(parent, "ran")
	useSys(t, func(s *sysCalls) {
		s.identify = func(int) (process, error) { return process{}, fmt.Errorf("cannot") }
	})
	r, err := (&Policy{Write: []string{parent}, Deny: []string{data + "/"}}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := r.Command([]string{"PATH=/usr/bin:/bin"}, "/bin/touch", marker)
	if err != nil {
		t.Fatal(err)
	}
	out, err := r.CombinedOutput(cmd)
	if err == nil || !strings.Contains(string(out), "didn't take the sandbox") {
		t.Errorf("ran without the owner's answer: %v %s", err, out)
	}
	if _, err := os.Lstat(marker); err == nil {
		t.Error("the program ran in a sandbox the owner didn't answer")
	}
	r.Close()
	if _, err := os.Lstat(data); err == nil {
		t.Error("the placeholder stayed")
	}
}

// TestRollbackKeepsWhatItCannotRemove: a placeholder whose making fails
// and that can't be removed then keeps its record, and a later close
// removes it.
func TestRollbackKeepsWhatItCannotRemove(t *testing.T) {
	need(t)
	parent := realDir(t)
	data := filepath.Join(parent, "data")
	saved := sys
	useSys(t, func(s *sysCalls) {
		s.rmdir = func(string) error { return unix.EBUSY }
		s.step = func(s string) {
			if s == "create-identified" {
				os.WriteFile(data, nil, 0o600) // the rename finds it taken
			}
		}
	})
	if _, err := (&Policy{Read: []string{parent}, Deny: []string{data + "/"}}).Prepare(); err == nil {
		t.Fatal("prepared over a path made meanwhile")
	}
	owner.Lock()
	j, _ := readJournal(journalPath())
	owner.Unlock()
	var temp string
	for _, rec := range j.Placeholders {
		if rec.Path == data {
			temp = rec.Temp
		}
	}
	if temp == "" {
		t.Fatalf("the record of what the rollback couldn't remove went: %+v", j)
	}
	if _, err := os.Lstat(temp); err != nil {
		t.Fatalf("no placeholder left: %v", err)
	}
	sys = saved
	r, err := (&Policy{Read: []string{parent}}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if _, err := os.Lstat(temp); err == nil {
		t.Error("the leftover stayed after a later close")
	}
	owner.Lock()
	j, _ = readJournal(journalPath())
	owner.Unlock()
	for _, rec := range j.Placeholders {
		if rec.Temp == temp {
			t.Errorf("its record stayed: %+v", rec)
		}
	}
}

// TestCloseIsDoneOnce: Close runs once. A Close made while another runs
// returns only once that one has finished, so the placeholder is still
// held while the first waits for its sandbox; a closing run gives no
// command; and a command given before Close fails to start after it.
func TestCloseIsDoneOnce(t *testing.T) {
	need(t)
	parent := realDir(t)
	data := filepath.Join(parent, "data")
	r, err := (&Policy{Read: []string{parent}, Deny: []string{data + "/"}}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := r.Command([]string{"PATH=/usr/bin:/bin"}, "/bin/sleep", "60")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(cmd, nil); err != nil {
		t.Fatal(err)
	}
	go cmd.Wait()
	owner.Lock()
	dir := owner.dir
	owner.Unlock()
	if err := waitRecorded(dir); err != nil {
		t.Fatal(err)
	}
	late, err := r.Command([]string{"PATH=/usr/bin:/bin"}, "/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	useSys(t, func(s *sysCalls) {
		s.waitStopped = func(pidfd int, deadline time.Time) bool {
			close(entered)
			<-release
			return killAndWait(pidfd, deadline)
		}
	})
	first := make(chan struct{})
	go func() { r.Close(); close(first) }()
	<-entered
	second := make(chan struct{})
	go func() { r.Close(); close(second) }()
	if _, err := r.Command(nil, "/bin/true"); !errors.Is(err, errClosed) {
		t.Errorf("a closing run gave a command: %v", err)
	}
	if err := r.Start(late, nil); !errors.Is(err, errClosed) {
		t.Errorf("a closing run started a command it gave before: %v", err)
	}
	select {
	case <-second:
		t.Error("a second Close returned while the first waited for its sandbox")
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := os.Lstat(data); err != nil {
		t.Errorf("the placeholder went while the run's sandbox may run: %v", err)
	}
	close(release)
	<-first
	<-second
	if _, err := os.Lstat(data); err == nil {
		t.Error("the placeholder stayed after Close")
	}
	r.Close() // once more: returns at once
}

// TestNoPlaceholderWithoutAtomicRename: where the file system can't
// rename without replacing, no placeholder is made, rather than one put
// in place by a check and a rename that could replace what was made in
// between.
func TestNoPlaceholderWithoutAtomicRename(t *testing.T) {
	need(t)
	parent := realDir(t)
	data := filepath.Join(parent, "data")
	useSys(t, func(s *sysCalls) {
		s.renameat2 = func(int, string, int, string, uint) error { return unix.EINVAL }
	})
	_, err := (&Policy{Read: []string{parent}, Deny: []string{data + "/"}}).Prepare()
	if err == nil || !strings.Contains(err.Error(), "without replacing") {
		t.Fatalf("prepared without an atomic rename: %v", err)
	}
	if left, _ := os.ReadDir(parent); len(left) != 0 {
		t.Errorf("left on the host: %v", left)
	}
}

// TestNoPlaceholderBeforeItsRecordIsDurable: where the journal's
// directory can't be synced, the record isn't durable, so no placeholder
// is made; and one whose removal can't be made durable keeps its record
// until a later close can.
func TestNoPlaceholderBeforeItsRecordIsDurable(t *testing.T) {
	need(t)
	parent := realDir(t)
	data := filepath.Join(parent, "data")
	saved := sys
	useSys(t, func(s *sysCalls) {
		s.syncDir = func(string) error { return unix.EIO }
	})
	if _, err := (&Policy{Read: []string{parent}, Deny: []string{data + "/"}}).Prepare(); err == nil {
		t.Fatal("prepared with a journal that isn't durable")
	}
	if _, err := os.Lstat(data); err == nil {
		t.Fatal("a placeholder was made without a durable record")
	}
	sys = saved
	r, err := (&Policy{Read: []string{parent}, Deny: []string{data + "/"}}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	sys.syncDir = func(dir string) error {
		if dir == parent {
			return unix.EIO
		}
		return fsyncDir(dir)
	}
	r.Close()
	owner.Lock()
	j, _ := readJournal(journalPath())
	owner.Unlock()
	kept := false
	for _, rec := range j.Placeholders {
		kept = kept || rec.Path == data
	}
	if !kept {
		t.Fatalf("the record went before the removal was durable: %+v", j)
	}
	if _, err := os.Lstat(data); err == nil {
		t.Fatal("the placeholder wasn't removed")
	}
	// A later try finds it gone, but its removal still isn't durable.
	r, err = (&Policy{Read: []string{parent}}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	owner.Lock()
	j, _ = readJournal(journalPath())
	owner.Unlock()
	kept = false
	for _, rec := range j.Placeholders {
		kept = kept || rec.Path == data
	}
	if !kept {
		t.Fatalf("a retry dropped the record of a removal that isn't durable: %+v", j)
	}
	sys = saved
	r, err = (&Policy{Read: []string{parent}}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if _, err := os.Lstat(data); err == nil {
		t.Error("the placeholder stayed after a later close")
	}
	owner.Lock()
	j, _ = readJournal(journalPath())
	owner.Unlock()
	if len(j.Placeholders) != 0 {
		t.Errorf("records left: %+v", j)
	}
}

// TestOnlyStartRunsTheProgram: a command the run gave runs its program
// only when Run.Start starts it, a copy of it too; started on its own, its
// sandbox has no hand-over and runs nothing.
func TestOnlyStartRunsTheProgram(t *testing.T) {
	need(t)
	parent := realDir(t)
	marker := filepath.Join(parent, "ran")
	r, err := (&Policy{Write: []string{parent}}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cmd, err := r.Command([]string{"PATH=/usr/bin:/bin"}, "/bin/touch", marker)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "start the command with Run.Start") {
		t.Errorf("started without Run.Start: %v %s", err, out)
	}
	if _, err := os.Lstat(marker); err == nil {
		t.Fatal("the program ran in a sandbox started without Run.Start")
	}
	cmd, err = r.Command([]string{"PATH=/usr/bin:/bin"}, "/bin/touch", marker)
	if err != nil {
		t.Fatal(err)
	}
	copied := *cmd
	if out, err := r.CombinedOutput(&copied); err != nil {
		t.Fatalf("a copy of the command: %v %s", err, out)
	}
	if _, err := os.Lstat(marker); err != nil {
		t.Fatal("the program didn't run")
	}
}

// TestPanickingLauncherLeavesNothingUntracked: a launcher that panics
// once it has started the command leaves a sandbox the run follows, so
// Close stops it before the placeholder goes.
func TestPanickingLauncherLeavesNothingUntracked(t *testing.T) {
	need(t)
	parent := realDir(t)
	data := filepath.Join(parent, "data")
	r, err := (&Policy{Read: []string{parent}, Deny: []string{data + "/"}}).Prepare()
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := r.Command([]string{"PATH=/usr/bin:/bin"}, "/bin/sleep", "60")
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the launcher's panic was lost")
			}
		}()
		r.Start(cmd, func() error {
			if err := cmd.Start(); err != nil {
				return err
			}
			panic("launcher")
		})
	}()
	if cmd.ExtraFiles != nil {
		t.Error("the command kept the run's hand-over")
	}
	owner.Lock()
	dir := owner.dir
	owner.Unlock()
	if err := waitRecorded(dir); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	r.Close()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close didn't stop the sandbox the launcher started")
	}
	if _, err := os.Lstat(data); err == nil {
		t.Error("the placeholder stayed after Close")
	}
	checkJournalEmpty(t, dir)
}

// Where the sandbox can't start, the message names what to change there: in
// a container its options, not a setting of the host's the owner can't reach.
func TestUsernsFix(t *testing.T) {
	const apparmor, max, clone = "/proc/sys/kernel/apparmor_restrict_unprivileged_userns", "/proc/sys/user/max_user_namespaces", "/proc/sys/kernel/unprivileged_userns_clone"
	on := func(profiles ...string) map[string]string {
		s := map[string]string{apparmor: "1"}
		for _, p := range profiles {
			s[p] = "profile"
		}
		return s
	}
	for _, tc := range []struct {
		name      string
		settings  map[string]string
		bwrap     string // "" for the package's
		container bool
		want, not string
	}{
		{"container", nil, "", true, "seccomp=unconfined", "AppArmor profile"},
		{"container on Ubuntu", on(), "", true, "the container's host has one AppArmor profile", "Linux packages"},
		{"Ubuntu", on(), "", false, "the Linux packages ship it), unless the system has one", "container"},
		{"Ubuntu with its own profile", on(ubuntuProfile), "", false, "apparmor_parser -r " + ubuntuProfile, "install the node's"},
		{"Ubuntu with its own profile disabled", on(ubuntuProfile, "/etc/apparmor.d/disable/bwrap-userns-restrict"), "", false, "install the node's", "apparmor_parser"},
		{"Ubuntu with the node's profile", on(nodeProfile), "", false, "apparmor_parser -r " + nodeProfile, "install the node's"},
		{"Ubuntu with both", on(nodeProfile, ubuntuProfile), "", false, "sudo rm " + nodeProfile, "install the node's"},
		{"Ubuntu with another bubblewrap", on(ubuntuProfile), "/usr/local/bin/bwrap", false, "install the bubblewrap package", "container"},
		{"no namespaces", map[string]string{max: "0", ubuntuProfile: "profile"}, "", false, "user.max_user_namespaces", "AppArmor"},
		{"no unprivileged namespaces", map[string]string{clone: "0"}, "", false, "kernel.unprivileged_userns_clone", "container"},
		{"unknown", nil, "", false, "check that bubblewrap", "container"},
	} {
		got := usernsFix(func(p string) string { return tc.settings[p] }, cmp.Or(tc.bwrap, packagedBwrap), tc.container)
		if !strings.Contains(got, tc.want) || strings.Contains(got, tc.not) {
			t.Errorf("%s: %q", tc.name, got)
		}
	}
}

// packageScript runs a script of the Linux package on the system in root,
// with stand-ins for the programs in its bin folder, and returns what it says.
func packageScript(t *testing.T, script, root string) string {
	t.Helper()
	out, err := packageCommand(t, script, root).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return string(out)
}

// packageCommand is packageScript's command, not yet run.
func packageCommand(t *testing.T, script, root string) *exec.Cmd {
	t.Helper()
	text, err := os.ReadFile("../../packaging/linux/" + script)
	if err != nil {
		t.Fatal(err)
	}
	// Relative paths: root may have a space, which the script's own paths
	// don't.
	here := strings.NewReplacer("/usr/share/agentiscaled/apparmor/agentiscale-bwrap", "profile",
		"/proc/sys/kernel/apparmor_restrict_unprivileged_userns", "restricted",
		`"$kernel/profiles"`, "loaded", `>"$kernel/.remove"`, ">remove",
		"/sys/kernel/security/apparmor/profiles", "loaded", ">/sys/kernel/security/apparmor/.remove", ">remove",
		"/etc/apparmor.d", "apparmor.d", "/usr/bin/bwrap", "bin/bwrap").Replace(string(text))
	cmd := exec.Command("/bin/sh", "-c", here)
	cmd.Dir = root
	cmd.Env = []string{"PATH=" + filepath.Join(root, "bin") + ":/usr/bin:/bin"}
	return cmd
}

// packageSystem makes a system for packageScript, with the files given.
func packageSystem(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("restricted", "1\n")
	write("profile", "ours\n")
	for name, text := range files {
		write(name, text)
	}
	if err := os.MkdirAll(filepath.Join(root, "apparmor.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

// TestPackageKeepsWhatWorks: the Linux package's script, for every way
// bubblewrap and AppArmor can answer it, installs the node's AppArmor profile
// for bubblewrap where only it lets bubblewrap start, leaves it out where
// bubblewrap starts without, and otherwise leaves things as they were, on an
// upgrade as on a new install.
func TestPackageKeepsWhatWorks(t *testing.T) {
	bools := []bool{false, true}
	for _, before := range bools { // the node's profile is there from before
		for _, without := range bools { // bubblewrap starts without it
			for _, with := range bools { // and with it
				for _, passing := range bools { // each first try fails for a moment
					for _, loads := range bools { // apparmor_parser loads it
						for _, unloads := range bools { // and unloads it
							name := fmt.Sprintf("before=%v,without=%v,with=%v,passing=%v,loads=%v,unloads=%v", before, without, with, passing, loads, unloads)
							t.Run(name, func(t *testing.T) {
								t.Parallel()
								files := map[string]string{
									"loaded":        "bwrap (unconfined)\n",
									"remove/folder": "", // the kernel takes no name either
									"bin/bwrap":     "#!/bin/sh\n",
									"bin/sleep":     "#!/bin/sh\n",
									// The list's lines stand for what is loaded.
									"bin/apparmor_parser": fmt.Sprintf(`#!/bin/sh
case "$1" in
-r) %v || exit 1; echo 'agentiscale-bwrap (unconfined)' >> loaded ;;
-R) grep -q agentiscale-bwrap loaded || exit 254; %v || exit 1; echo 'bwrap (unconfined)' > loaded ;;
esac
`, loads, unloads),
									"bin/setpriv": fmt.Sprintf(`#!/bin/sh
if %v && [ ! -e tried ]; then : > tried; exit 1; fi
rm -f tried
if grep -q agentiscale-bwrap loaded; then %v; else %v; fi
`, passing, with, without),
								}
								if before {
									files["apparmor.d/agentiscale-bwrap"] = "ours, older\n"
									files["loaded"] += "agentiscale-bwrap (unconfined)\n"
								}
								root := packageSystem(t, files)
								out := packageScript(t, "postinstall.sh", root)
								text, _ := os.ReadFile(filepath.Join(root, "apparmor.d/agentiscale-bwrap"))
								list, err := os.ReadFile(filepath.Join(root, "loaded"))
								if err != nil {
									t.Fatal(err)
								}
								file, loaded := string(text), strings.Contains(string(list), "agentiscale-bwrap")

								startedBefore := without
								if before {
									startedBefore = with
								}
								starts := without
								if loaded {
									starts = with
								}
								if startedBefore && !starts {
									t.Errorf("bubblewrap started before and doesn't now: %q", out)
								}
								if !starts && out == "" {
									t.Error("bubblewrap doesn't start, and the script says nothing")
								}
								if before && !unloads {
									if file != "ours, older\n" || !loaded {
										t.Errorf("it could not be unloaded, and the file is %q, loaded %v", file, loaded)
									}
									return
								}
								want, wantLoaded := "", false
								switch {
								case before && !loads: // it might not come back
									want, wantLoaded = "ours, older\n", true
								case without:
								case with && loads:
									want, wantLoaded = "ours\n", true
								case before:
									want, wantLoaded = "ours, older\n", true
								default:
									wantLoaded = loads && !unloads
								}
								if file != want || loaded != wantLoaded {
									t.Errorf("the file is %q, loaded %v; want %q, %v", file, loaded, want, wantLoaded)
								}
							})
						}
					}
				}
			}
		}
	}
}

// TestPackageInterrupted: an install that is stopped while it tries
// bubblewrap leaves the node's profile, and its file, as they were.
func TestPackageInterrupted(t *testing.T) {
	for _, before := range []bool{false, true} {
		for _, at := range []int{1, 2} { // without the profile, and with it
			files := map[string]string{
				"loaded": "bwrap (unconfined)\n", "bin/bwrap": "#!/bin/sh\n", "bin/setpriv": "#!/bin/sh\nexit 1\n",
				"bin/apparmor_parser": "#!/bin/sh\ncase \"$1\" in\n-r) echo 'agentiscale-bwrap (unconfined)' >> loaded ;;\n-R) echo 'bwrap (unconfined)' > loaded ;;\nesac\n",
				// Between the two tries of each, in the script's own shell.
				"bin/sleep": fmt.Sprintf("#!/bin/sh\necho >> tries\nif [ $(grep -c '' tries) = %d ]; then cp loaded then; kill -TERM $PPID; fi\n", at),
			}
			if before {
				files["apparmor.d/agentiscale-bwrap"] = "ours, older\n"
				files["loaded"] += "agentiscale-bwrap (unconfined)\n"
			}
			root := packageSystem(t, files)
			out, err := packageCommand(t, "postinstall.sh", root).CombinedOutput()
			if err == nil {
				t.Errorf("ours before %v, stopped at %d: the script succeeds: %s", before, at, out)
			}
			read := func(name string) string {
				b, _ := os.ReadFile(filepath.Join(root, name))
				return string(b)
			}
			if in := strings.Contains(read("then"), "agentiscale-bwrap"); in != (at == 2) {
				t.Errorf("ours before %v, stopped at %d: it was loaded then: %v", before, at, in)
			}
			if in := strings.Contains(read("loaded"), "agentiscale-bwrap"); in != before {
				t.Errorf("ours before %v, stopped at %d: it is loaded: %v", before, at, in)
			}
			if got := read("apparmor.d/agentiscale-bwrap"); got != files["apparmor.d/agentiscale-bwrap"] {
				t.Errorf("ours before %v, stopped at %d: the file is %q", before, at, got)
			}
		}
	}
}

// TestPackageWithNothingToTry: where bubblewrap can't be started, as before
// it is installed or while an image is built, the script goes by the profile
// Ubuntu ships.
func TestPackageWithNothingToTry(t *testing.T) {
	const ubuntus = "apparmor.d/bwrap-userns-restrict"
	for _, tc := range []struct {
		name  string
		files map[string]string
		keeps bool
	}{
		{"no other", nil, true},
		{"Ubuntu's", map[string]string{ubuntus: "theirs"}, false},
		{"Ubuntu's disabled", map[string]string{ubuntus: "theirs", "apparmor.d/disable/bwrap-userns-restrict": "theirs"}, true},
		{"Ubuntu's left behind", map[string]string{ubuntus + ".dpkg-old": "theirs"}, true},
	} {
		for _, image := range []bool{false, true} { // while an image is built, without the kernel's list
			for _, before := range []bool{false, true} {
				files := map[string]string{
					"loaded":              "",
					"bin/apparmor_parser": "#!/bin/sh\ncase \"$1\" in -r) echo 'agentiscale-bwrap (unconfined)' > loaded ;; -R) : > loaded ;; esac\n",
					"bin/setpriv":         "#!/bin/sh\nexit 1\n",
				}
				if before {
					files["apparmor.d/agentiscale-bwrap"] = "ours, older\n"
				}
				if image {
					delete(files, "loaded")
					files["bin/apparmor_parser"] = "#!/bin/sh\nexit 1\n"
					files["bin/bwrap"] = "#!/bin/sh\n"
				}
				for name, text := range tc.files {
					files[name] = text
				}
				root := packageSystem(t, files)
				out := packageScript(t, "postinstall.sh", root)
				text, _ := os.ReadFile(filepath.Join(root, "apparmor.d/agentiscale-bwrap"))
				if kept := string(text) == "ours\n"; kept != tc.keeps || !kept && len(text) > 0 {
					t.Errorf("%s, image %v, ours before %v: the file is %q", tc.name, image, before, text)
				}
				if said := strings.Contains(out, "could not load"); said != (image && tc.keeps) {
					t.Errorf("%s, image %v, ours before %v: it says %q", tc.name, image, before, out)
				}
			}
		}
	}
}

// TestPackageRemovesItsProfile: removing the package removes the node's
// profile, and says how to finish where it stays loaded.
func TestPackageRemovesItsProfile(t *testing.T) {
	const loaded = "bwrap (unconfined)\nagentiscale-bwrap (unconfined)\n"
	for _, tc := range []struct {
		name   string
		remove string // what apparmor_parser -R does
		loaded string // the kernel's list before, "-" for one that can't be read
		byName bool   // the kernel takes a profile's name to unload
		out    bool   // known to be unloaded
	}{
		{"unloaded", "echo 'bwrap (unconfined)' > loaded", loaded, false, true},
		{"never loaded", "exit 254", "bwrap (unconfined)\n", false, true},
		{"refused", "exit 1", loaded, false, false},
		{"still there", "exit 0", loaded, false, false},
		{"still there, by name too", "exit 1", loaded, true, false},
		{"unloaded, no list", "exit 0", "-", false, true},
		{"unloaded by name, no list", "exit 1", "-", true, true},
		{"refused, no list", "exit 1", "-", false, false},
	} {
		files := map[string]string{
			"apparmor.d/agentiscale-bwrap": "ours\n",
			"loaded":                       tc.loaded,
			"bin/apparmor_parser":          "#!/bin/sh\n" + tc.remove + "\n",
		}
		if tc.loaded == "-" {
			delete(files, "loaded")
		}
		if !tc.byName {
			files["remove/folder"] = "" // so that it can't be written
		}
		root := packageSystem(t, files)
		out := packageScript(t, "postremove.sh", root)
		if tc.byName {
			if name, _ := os.ReadFile(filepath.Join(root, "remove")); string(name) != "agentiscale-bwrap" {
				t.Errorf("%s: it unloads %q", tc.name, name)
			}
		}
		if said := strings.Contains(out, "could not unload"); said == tc.out {
			t.Errorf("%s: it says %q", tc.name, out)
		}
		if _, err := os.Stat(filepath.Join(root, "apparmor.d/agentiscale-bwrap")); err == nil {
			t.Errorf("%s: the file is still there", tc.name)
		}
	}
}
