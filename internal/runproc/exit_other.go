//go:build !linux && !darwin

package runproc

// WaitExit cannot wait without reaping here: it says it saw no exit, and the
// caller reaps the child without first stopping what it left running.
func WaitExit(int) bool { return false }
