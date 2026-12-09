package runproc

import (
	"sync"
	"sync/atomic"
)

// contained is the tree once Contain found one; nil before, and where
// there is none.
var contained atomic.Pointer[tree]

var (
	containOnce sync.Once
	containErr  error
)

// Contain, where it can, gives each run started from now on a cgroup of
// its own (Linux, cgroup v2): a stop then reaches every process the run
// started, whatever session it is in or whichever parent it lost, and the
// kill at the end of the grace period is the kernel's, of the whole cgroup
// at once. It needs a cgroup that the service manager delegated to this
// process, such as systemd's for a unit with Delegate=yes, and moves the
// process into a leaf of it. Elsewhere it says why not, and runs are
// stopped as the package doc tells. Only the first call counts.
func Contain() error {
	containOnce.Do(func() {
		t, err := contain()
		if err != nil {
			containErr = err
			return
		}
		contained.Store(t)
	})
	return containErr
}

// CgroupDir is the cgroup under which runs get theirs, once Contain found
// one, else "".
func CgroupDir() string {
	if t := contained.Load(); t != nil {
		return t.dir()
	}
	return ""
}
