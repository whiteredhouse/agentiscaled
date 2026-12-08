package runproc

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// withAndWithoutPidfds gives a func that leaves pidfds as they are, and one
// that takes them away for the rest of the test.
func withAndWithoutPidfds(t *testing.T) []func() {
	return []func(){
		func() {},
		func() {
			pidfdOpen = func(int, int) (int, error) { return -1, unix.ENOSYS }
			t.Cleanup(func() { pidfdOpen = unix.PidfdOpen })
		},
	}
}

// refusePidfdSignals makes signals through pidfds fail, as a filter that
// lets pidfds be opened but not signalled through does.
func refusePidfdSignals(t *testing.T) {
	pidfdSendSignal = func(int, unix.Signal, *unix.Siginfo, int) error { return unix.EPERM }
	t.Cleanup(func() { pidfdSendSignal = unix.PidfdSendSignal })
}

// A signal that the pidfd refused goes by kill only if the ID is still the
// listed process's once the refusal is back: the refusal may wait (on a
// seccomp supervisor) while the process exits and its ID is taken.
func TestSendRechecksAfterThePidfdRefuses(t *testing.T) {
	cmd := startSleep(t)
	p, ok := readStat(cmd.Process.Pid)
	if !ok {
		t.Fatal("the process is not listed")
	}
	pidfdSendSignal = func(int, unix.Signal, *unix.Siginfo, int) error {
		// While the refusal waits, the ID passes to another process,
		// one that started later.
		standInProc(t, p.pid, p.start+1)
		return unix.EPERM
	}
	t.Cleanup(func() { pidfdSendSignal = unix.PidfdSendSignal })
	send(p, syscall.SIGKILL)
	procDir = "/proc"
	time.Sleep(100 * time.Millisecond)
	if !Running(cmd.Process.Pid) {
		t.Error("the signal for a process whose ID was taken during the refusal went to the ID")
	}
}

func startSleep(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

// standInProc makes the process table, for the rest of the test, list pid
// as a process that started at start.
func standInProc(t *testing.T, pid int, start uint64) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.LastIndexByte(b, ')')
	f := bytes.Fields(b[i+1:])
	f[19] = []byte(strconv.FormatUint(start, 10))
	stat := append(append(b[:i+1:i+1], ' '), bytes.Join(f, []byte(" "))...)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, strconv.Itoa(pid)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(pid), "stat"), stat, 0o600); err != nil {
		t.Fatal(err)
	}
	procDir = dir
	t.Cleanup(func() { procDir = "/proc" })
}
