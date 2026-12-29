package node

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A file this process was started with, as one that isn't marked close on
// exec, is not passed on to what it starts, on any system.
func TestKeepInheritedFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	fd, err := unix.Open(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC != 0 {
		t.Fatalf("the file is not open as an inherited one is: %d, %v", flags, err)
	}
	if err := keepInheritedFiles(); err != nil {
		t.Fatal(err)
	}
	if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Errorf("the file would be passed on: %d, %v", flags, err)
	}
}
