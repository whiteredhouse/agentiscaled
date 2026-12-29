package node

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// hideMemory keeps other processes of this process's user, such as an agent
// that no sandbox holds, from reading its memory and environment or
// attaching to it as a debugger: the kernel then allows that only with a
// capability (memoryReaders). It also leaves no core dump. The programs this
// process starts are not hidden: an exec starts them afresh.
func hideMemory() error {
	return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}

// memoryReaders are the capabilities that let a process read the memory or
// the environment of one that hid them (hideMemory): the last two only its
// environment.
var memoryReaders = []struct {
	name string
	bit  int
}{
	{"CAP_SYS_PTRACE", unix.CAP_SYS_PTRACE},
	{"CAP_SYS_ADMIN", unix.CAP_SYS_ADMIN},
	{"CAP_PERFMON", unix.CAP_PERFMON},
}

// memoryStaysHidden is an error when what this process starts would hold a
// capability that hideMemory doesn't stop (memoryReaders), as root does on
// a machine that takes none from it. A container's root usually has none.
func memoryStaysHidden() error {
	var data [2]unix.CapUserData
	if err := unix.Capget(&unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}, &data[0]); err != nil {
		return fmt.Errorf("read this process's capabilities: %w", err)
	}
	var held []string
	for _, c := range memoryReaders {
		has := data[c.bit/32].Effective&(1<<(c.bit%32)) != 0
		if !has && os.Geteuid() == 0 {
			// What root starts gets the whole bounding set back. A kernel
			// that doesn't know the capability answers with an error.
			v, err := unix.PrctlRetInt(unix.PR_CAPBSET_READ, uintptr(c.bit), 0, 0, 0)
			has = err == nil && v == 1
		}
		if has {
			held = append(held, c.name)
		}
	}
	if len(held) > 0 {
		return fmt.Errorf("the agent would run with %s, which reads any process: run the executor as a user other than root, or in a container without it", strings.Join(held, ", "))
	}
	return nil
}
