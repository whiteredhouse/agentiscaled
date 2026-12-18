package caller

import (
	"bytes"
	"encoding/binary"
	"errors"

	"golang.org/x/sys/unix"
)

// parentPID is pid's parent, from the kern.proc.pid sysctl.
func parentPID(pid int) (int, error) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, err
	}
	return int(k.Eproc.Ppid), nil
}

// processEnviron is the environment pid was started with, from the
// kern.procargs2 sysctl (as ps -E reads it): argc, the executable's path,
// padding, argc arguments, then the environment, each NUL-terminated.
func processEnviron(pid int) ([]string, error) {
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, err
	}
	if len(b) < 4 {
		return nil, errors.New("short kern.procargs2")
	}
	argc := int(binary.NativeEndian.Uint32(b))
	b = b[4:]
	// The executable's path, then the NULs that pad it.
	i := bytes.IndexByte(b, 0)
	if i < 0 {
		return nil, errors.New("malformed kern.procargs2")
	}
	b = b[i:]
	for len(b) > 0 && b[0] == 0 {
		b = b[1:]
	}
	var env []string
	for n := 0; len(b) > 0; n++ {
		i := bytes.IndexByte(b, 0)
		if i < 0 {
			i = len(b)
		}
		s := string(b[:i])
		b = b[min(i+1, len(b)):]
		if n < argc {
			continue
		}
		if s == "" {
			break
		}
		env = append(env, s)
	}
	return env, nil
}
