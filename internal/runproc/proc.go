package runproc

// proc is a process as the process table lists it. A negative pid names a
// process group.
type proc struct {
	pid, ppid, sid int
	// start is when the process started, in the platform's own unit: with
	// its pid it names the process alone.
	start  uint64
	zombie bool
}
