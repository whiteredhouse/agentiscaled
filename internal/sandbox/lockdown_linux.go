package sandbox

import (
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// landlockABI asks the kernel which Landlock ABI it speaks; 0 means none.
// The ABI, not the kernel version, says what can be held: distributions
// backport it and can turn it off.
func landlockABI() int {
	v, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		return 0
	}
	return int(v)
}

// rulesetAttr is struct landlock_ruleset_attr up to the scoped field (ABI
// 6). The size passed to the kernel follows the ABI.
type rulesetAttr struct {
	fs, net, scoped uint64
}

const (
	llRead = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_READ_DIR
	// llFile is what a rule on a file, not a directory, may hold.
	llFile = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE | unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
)

func landlockFS(abi int) uint64 {
	var a uint64 = 0x1fff // ABI 1: execute .. make_sym
	if abi >= 2 {
		a |= unix.LANDLOCK_ACCESS_FS_REFER
	}
	if abi >= 3 {
		a |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	if abi >= 5 {
		a |= unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	}
	return a
}

// landlock restricts this thread. File rules mirror the mounts, as a
// second layer under them: Landlock holds even where a mount is changed
// later, and it is what survives into a sandbox the CLI starts itself.
// With cfg.Nested it holds no file rules, because a domain with file
// rules refuses every mount and so every inner bubblewrap; only scoping
// stays (no abstract Unix sockets or signals outside the run).
//
// Landlock cannot refuse a path under one it allows, so .git/config in a
// writable directory is the mounts' job alone.
func landlock(cfg initConfig) error {
	abi := landlockABI()
	if abi < 1 {
		return errors.New("the kernel has no Landlock")
	}
	attr := rulesetAttr{}
	size := unsafe.Sizeof(attr.fs)
	if cfg.Landlock {
		attr.fs = landlockFS(abi)
	}
	if abi >= 6 {
		attr.scoped = unix.LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET | unix.LANDLOCK_SCOPE_SIGNAL
		size = unsafe.Sizeof(attr)
	} else if abi >= 4 {
		size = 2 * unsafe.Sizeof(attr.fs)
	}
	if attr.fs == 0 && attr.scoped == 0 {
		return nil
	}
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), size, 0)
	if errno != 0 {
		return fmt.Errorf("landlock_create_ruleset: %w", errno)
	}
	defer unix.Close(int(fd))
	if attr.fs != 0 {
		rules := map[string]uint64{"/proc": llRead | unix.LANDLOCK_ACCESS_FS_WRITE_FILE, "/dev": attr.fs, "/tmp": attr.fs}
		for _, p := range append(append([]string{}, systemRead...), cfg.Read...) {
			rules[p] |= llRead
		}
		for _, p := range cfg.Write {
			rules[p] |= attr.fs
		}
		for p, access := range rules {
			if err := addRule(int(fd), p, access&attr.fs); err != nil {
				return err
			}
		}
	}
	runtime.KeepAlive(attr)
	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0); errno != 0 {
		return fmt.Errorf("landlock_restrict_self: %w", errno)
	}
	return nil
}

func addRule(ruleset int, path string, access uint64) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil // not in this run's tree
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err == nil && st.Mode&unix.S_IFMT != unix.S_IFDIR {
		access &= llFile
	}
	attr := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(fd)}
	if _, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(ruleset), unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&attr)), 0, 0, 0); errno != 0 {
		return fmt.Errorf("landlock_add_rule %s: %w", path, errno)
	}
	return nil
}

// seccomp installs a filter that refuses, with EPERM, the kernel surfaces
// a coding agent has no use for and that sandbox escapes and kernel bugs
// keep coming through: io_uring (which bypasses seccomp for its own
// operations), bpf, perf, userfaultfd, kexec, the keyring and vsock
// sockets (a way out to a VM host). Without nested it also refuses
// mounts. User namespaces are bwrap's --disable-userns.
func seccomp(nested bool) error {
	deny := []uintptr{
		unix.SYS_IO_URING_SETUP, unix.SYS_IO_URING_ENTER, unix.SYS_IO_URING_REGISTER,
		unix.SYS_BPF, unix.SYS_PERF_EVENT_OPEN, unix.SYS_USERFAULTFD,
		unix.SYS_KEXEC_LOAD, unix.SYS_KEXEC_FILE_LOAD,
		unix.SYS_KEYCTL, unix.SYS_ADD_KEY, unix.SYS_REQUEST_KEY,
	}
	if !nested {
		deny = append(deny,
			unix.SYS_MOUNT, unix.SYS_UMOUNT2, unix.SYS_PIVOT_ROOT, unix.SYS_MOVE_MOUNT,
			unix.SYS_OPEN_TREE, unix.SYS_FSOPEN, unix.SYS_FSMOUNT, unix.SYS_FSPICK,
			unix.SYS_FSCONFIG, unix.SYS_MOUNT_SETATTR)
	}
	var arch uint32
	switch runtime.GOARCH {
	case "amd64":
		arch = unix.AUDIT_ARCH_X86_64
	case "arm64":
		arch = unix.AUDIT_ARCH_AARCH64
	default:
		return fmt.Errorf("no seccomp filter for %s", runtime.GOARCH)
	}
	const (
		ld  = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		jeq = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		jge = unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K
		ret = unix.BPF_RET | unix.BPF_K
	)
	eperm := uint32(unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM))
	prog := []unix.SockFilter{
		{Code: ld, K: 4}, // seccomp_data.arch
		{Code: jeq, Jt: 1, Jf: 0, K: arch},
		{Code: ret, K: unix.SECCOMP_RET_KILL_PROCESS},
		{Code: ld, K: 0}, // seccomp_data.nr
	}
	if runtime.GOARCH == "amd64" {
		// x32 system calls carry this bit and would miss every check.
		prog = append(prog, unix.SockFilter{Code: jge, Jt: 0, Jf: 1, K: 0x40000000}, unix.SockFilter{Code: ret, K: eperm})
	}
	for _, nr := range deny {
		prog = append(prog, unix.SockFilter{Code: jeq, Jt: 0, Jf: 1, K: uint32(nr)}, unix.SockFilter{Code: ret, K: eperm})
	}
	prog = append(prog,
		unix.SockFilter{Code: jeq, Jt: 0, Jf: 3, K: unix.SYS_SOCKET},
		unix.SockFilter{Code: ld, K: 16}, // low half of args[0], the family
		unix.SockFilter{Code: jeq, Jt: 0, Jf: 1, K: unix.AF_VSOCK},
		unix.SockFilter{Code: ret, K: eperm},
		unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW},
	)
	fp := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	if _, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, 0, uintptr(unsafe.Pointer(&fp))); errno != 0 {
		return fmt.Errorf("seccomp: %w", errno)
	}
	runtime.KeepAlive(prog)
	return nil
}
