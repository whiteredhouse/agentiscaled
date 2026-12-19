package sandbox

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"unsafe"

	"github.com/landlock-lsm/go-landlock/landlock"
	ll "github.com/landlock-lsm/go-landlock/landlock/syscall"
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

// landlockVersions are go-landlock's configurations by ABI, oldest first.
var landlockVersions = []landlock.Config{
	landlock.V1, landlock.V2, landlock.V3, landlock.V4, landlock.V5, landlock.V6,
	landlock.V7, landlock.V8, landlock.V9, landlock.V10, landlock.V11,
}

// landlockConfig is the newest configuration the kernel holds, for files
// and scoping only: the run's network is its own namespace, and its
// loopback is where the proxy and the forwards are. go-landlock is strict
// with it: a rule the kernel can't hold is an error, never a quiet
// downgrade.
func landlockConfig(abi int) landlock.Config {
	v := landlockVersions[min(abi, len(landlockVersions))-1]
	return landlock.Config{HandledAccessFS: v.HandledAccessFS, Scoped: v.Scoped}
}

// applyLandlock restricts this process. File rules mirror the mounts, as a
// second layer under them: Landlock holds even where a mount is changed
// later, and it is what survives into a sandbox the CLI starts itself.
// With cfg.Nested it holds no file rules, because a domain with file
// rules refuses every mount and so every inner bubblewrap; only scoping
// stays (no abstract Unix sockets or signals outside the run).
//
// Landlock can't refuse a path under one it allows, so .git/config in a
// writable directory, and a denied path under a readable one, are the
// mounts' job alone.
func applyLandlock(cfg initConfig) error {
	abi := landlockABI()
	if abi < 1 {
		return errors.New("the kernel has no Landlock")
	}
	c := landlockConfig(abi)
	if !cfg.Landlock {
		c.HandledAccessFS = 0
	}
	if c.HandledAccessFS == 0 && c.Scoped == 0 {
		return nil
	}
	var rules []landlock.Rule
	if c.HandledAccessFS != 0 {
		has := func(a landlock.AccessFSSet) bool { return c.HandledAccessFS&a == a }
		rw := func(paths ...string) landlock.FSRule {
			r := landlock.RWDirs(paths...)
			if has(ll.AccessFSRefer) {
				// Renames and links across directories of the run's
				// own, which Git and most tools make.
				r = r.WithRefer()
			}
			if has(ll.AccessFSResolveUnix) {
				// Unix sockets the run makes for itself, such as a
				// language server's in its temporary folder.
				r = r.WithResolveUnix()
			}
			return r.IgnoreIfMissing()
		}
		var roDirs, roFiles, rwDirs, rwFiles []string
		split := func(paths []string, dirs, files *[]string) {
			for _, p := range paths {
				if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
					*files = append(*files, p)
				} else {
					*dirs = append(*dirs, p)
				}
			}
		}
		split(append(append([]string{}, systemRead...), cfg.Read...), &roDirs, &roFiles)
		split(cfg.Write, &rwDirs, &rwFiles)
		dev := landlock.RWDirs("/dev")
		if has(ll.AccessFSIoctlDev) {
			dev = dev.WithIoctlDev()
		}
		rules = append(rules,
			landlock.RODirs(roDirs...).IgnoreIfMissing(),
			landlock.ROFiles(roFiles...).IgnoreIfMissing(),
			rw(append(rwDirs, "/tmp")...),
			landlock.RWFiles(rwFiles...).IgnoreIfMissing(),
			dev,
			landlock.PathAccess(c.HandledAccessFS&(ll.AccessFSExecute|ll.AccessFSReadFile|ll.AccessFSReadDir|ll.AccessFSWriteFile), "/proc"),
		)
	}
	return c.Restrict(rules...)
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
