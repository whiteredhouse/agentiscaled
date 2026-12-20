package sandbox

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Stopping a run's sandboxes, so that a placeholder is removed only once
// nothing that mounted it runs (placeholders_linux.go):
//
// Hand-over. Each command's sandbox is a PID namespace whose init is
// bwrap's. When that init has exited, every process of the namespace has,
// nested ones included: the kernel ends the others before the init's exit
// is reported, to its pidfd too. The sandbox's first process, this
// binary's init stage (runInit), opens a pidfd of that init (PID 1 where
// it runs) and hands it to the owner over handoffFD. The owner identifies
// the process (boot, pid, start time), records it in its journal, and only
// then answers; the init stage starts the agent's program only after that
// answer. So no program of the run starts in a sandbox the owner can't
// stop and see stop, after a restart too.
//
// Stopping (Run.Close). The owner ends the hand-over, so that no program
// starts after, kills each sandbox it answered through its pidfd, and
// waits for that pidfd to report the exit. A sandbox it never answered
// ran none of the run's programs. Only when every answered sandbox is
// seen to stop does the run leave its placeholders' counts and its
// records go; else both stay, and the placeholders with them, until the
// owner's next start.
//
// Restart (Recover). For each sandbox the journal records, the new owner
// finds the process again by pid and start time on the same boot, kills
// it and waits for it. A sandbox it can't see stop keeps its record, and
// every placeholder recorded with it stays, held until a later start.

// handoffFD is the file descriptor the sandbox's init stage hands its
// namespace's init over on.
const handoffFD = 3

// process identifies a sandbox's init across the owner's restarts.
type process struct {
	Boot  string `json:"boot"`
	Pid   int    `json:"pid"`
	Start uint64 `json:"start"`
}

// running are the sandboxes answered and not yet seen to stop, by this
// owner or one before it; owner held.
var running = map[process]bool{}

// sandboxWatch follows one command's sandbox.
type sandboxWatch struct {
	fd    int      // the owner's end of the hand-over
	child *os.File // the sandbox's end, which bwrap inherits; Start closes it
	done  chan struct{}
	// set before done closes:
	pidfd    int      // the namespace's init, or -1
	proc     *process // its record, once written
	answered bool     // the sandbox may have started the run's program
	record   bool     // whether to record it before answering
}

// newSandboxWatch follows a command's sandbox, recorded before it is
// answered unless its run mounts no path of its own (record), as
// Available's, which any process may start: none of its paths can be a
// placeholder.
func newSandboxWatch(record bool) (*sandboxWatch, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("sandbox: %w", err)
	}
	w := &sandboxWatch{fd: fds[0], child: os.NewFile(uintptr(fds[1]), "sandbox-handoff"), done: make(chan struct{}), pidfd: -1, record: record}
	go w.receive()
	return w, nil
}

// receive takes the sandbox's init, records it and answers. Unanswered,
// the hand-over ends, and the init stage with it, without the program.
func (w *sandboxWatch) receive() {
	defer close(w.done)
	defer func() {
		if !w.answered {
			unix.Shutdown(w.fd, unix.SHUT_RDWR)
		}
	}()
	oob := make([]byte, unix.CmsgSpace(4))
	var n, oobn int
	var err error
	for {
		n, oobn, _, _, err = unix.Recvmsg(w.fd, make([]byte, 1), oob, unix.MSG_CMSG_CLOEXEC)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil || n == 0 {
		return // ended, or no sandbox: no program started
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(msgs) != 1 {
		return
	}
	fds, err := unix.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) != 1 {
		for _, fd := range fds {
			unix.Close(fd)
		}
		return
	}
	w.pidfd = fds[0]
	proc, err := sys.identify(w.pidfd)
	if err != nil {
		return // unanswered: the sandbox ends without the program
	}
	if w.record {
		owner.Lock()
		if owner.lock == nil {
			err = errNotOwner
		} else {
			running[proc] = true
			if err = writeJournal(); err != nil {
				delete(running, proc)
			}
		}
		owner.Unlock()
		if err != nil {
			return
		}
		w.proc = &proc
		step("sandbox-recorded")
	}
	if _, err := unix.Write(w.fd, []byte{1}); err == nil {
		w.answered = true
	}
}

// stop ends the hand-over, kills the sandbox and waits for it until
// deadline: whether nothing of it can run any more. It leaves the record
// to the caller.
func (w *sandboxWatch) stop(deadline time.Time) bool {
	// No answer after this: the init stage reads the end of the
	// hand-over and exits without the program.
	unix.Shutdown(w.fd, unix.SHUT_RDWR)
	<-w.done
	unix.Close(w.fd)
	if w.pidfd < 0 {
		return true
	}
	defer unix.Close(w.pidfd)
	stopped := sys.waitStopped(w.pidfd, deadline)
	// Unanswered, the sandbox started no program of the run.
	return stopped || !w.answered
}

// killAndWait kills the process of pidfd and waits until deadline for its
// exit: whether it has exited.
func killAndWait(pidfd int, deadline time.Time) bool {
	unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0)
	fds := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
	for {
		ms := max(int(time.Until(deadline).Milliseconds()), 0)
		n, err := unix.Poll(fds, ms)
		switch {
		case err == unix.EINTR:
			continue
		case err != nil:
			return false
		}
		return n == 1
	}
}

// identify is the process of pidfd, which must still run, as the journal
// records it.
func identify(pidfd int) (process, error) {
	boot, err := bootID()
	if err != nil {
		return process{}, err
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", pidfd))
	if err != nil {
		return process{}, err
	}
	pid := -1
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "Pid:"); ok {
			pid, _ = strconv.Atoi(strings.TrimSpace(v))
		}
	}
	if pid <= 0 {
		return process{}, errors.New("sandbox: the sandbox's init isn't in this namespace, or has exited")
	}
	start, err := startTime(pid)
	if err != nil {
		return process{}, err
	}
	// Still running after the read: the start time read was its own, as
	// its pid can't have been reused yet.
	if exited(pidfd) {
		return process{}, errors.New("sandbox: the sandbox's init has exited")
	}
	return process{Boot: boot, Pid: pid, Start: start}, nil
}

// exited says whether the process of pidfd has exited.
func exited(pidfd int) bool {
	fds := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
	for {
		n, err := unix.Poll(fds, 0)
		if err == unix.EINTR {
			continue
		}
		return err != nil || n == 1
	}
}

// stopRecorded stops the recorded sandbox p if it still runs, waiting
// until deadline: whether it is known not to run.
func stopRecorded(p process, deadline time.Time) bool {
	boot, err := bootID()
	if err != nil {
		return false
	}
	if p.Boot != boot {
		return true
	}
	pidfd, err := unix.PidfdOpen(p.Pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return true
	}
	if err != nil {
		return false
	}
	defer unix.Close(pidfd)
	start, err := startTime(p.Pid)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true // no process has the pid now, so not p
	case err != nil:
		return false
	case start != p.Start:
		// Another process has the pid now: p has ended. (Had pidfd
		// been opened on p, p would have had the pid at the read.)
		return true
	}
	return killAndWait(pidfd, deadline)
}

// startTime is the start time of process pid since boot, in clock ticks:
// with the pid, it tells one process from another on a boot.
func startTime(pid int) (uint64, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	// The command name, in parentheses, may hold anything: the fields
	// count from after its last ")".
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return 0, errors.New("sandbox: unreadable /proc stat")
	}
	fields := strings.Fields(string(b[i+1:]))
	// state is field 3; starttime, field 22.
	if len(fields) < 20 {
		return 0, errors.New("sandbox: unreadable /proc stat")
	}
	return strconv.ParseUint(fields[19], 10, 64)
}

var bootID = sync.OnceValues(func() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("sandbox: boot id: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
})

// handOver, in the sandbox's init stage, hands the namespace's init to the
// owner and waits for its answer, before any program of the run starts.
func handOver() error {
	// Only the run's hand-over is a Unix packet socket here: a command
	// started other than by Run.Start has none, and stops.
	if t, err := unix.GetsockoptInt(handoffFD, unix.SOL_SOCKET, unix.SO_TYPE); err != nil || t != unix.SOCK_SEQPACKET {
		return errors.New("no hand-over to the node: start the command with Run.Start")
	}
	if d, err := unix.GetsockoptInt(handoffFD, unix.SOL_SOCKET, unix.SO_DOMAIN); err != nil || d != unix.AF_UNIX {
		return errors.New("no hand-over to the node: start the command with Run.Start")
	}
	pidfd, err := unix.PidfdOpen(1, 0)
	if err != nil {
		return fmt.Errorf("the sandbox's init: %w", err)
	}
	err = unix.Sendmsg(handoffFD, []byte{0}, unix.UnixRights(pidfd), nil, 0)
	unix.Close(pidfd)
	if err != nil {
		return fmt.Errorf("hand the sandbox to the node: %w", err)
	}
	b := make([]byte, 1)
	var n int
	for {
		n, err = unix.Read(handoffFD, b)
		if err != unix.EINTR {
			break
		}
	}
	unix.Close(handoffFD)
	if err != nil || n != 1 {
		return errors.New("the node didn't take the sandbox")
	}
	return nil
}
