package runproc

import (
	"testing"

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
