package node

import (
	"os"
	goruntime "runtime"
	"strconv"

	"golang.org/x/sys/unix"
)

// keepInheritedFiles keeps the files this process was started with, other
// than its standard ones, from the programs it starts: a credential handed
// over as an open file, such as /dev/fd/3, stays open here after its file
// is deleted. Go opens its own files so already.
func keepInheritedFiles() error {
	dir := "/dev/fd"
	if goruntime.GOOS == "linux" {
		dir = "/proc/self/fd" // a container may have no /dev/fd
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	// The names alone: os.ReadDir also looks at each file, and macOS
	// refuses that for the kqueue Go keeps open.
	open, err := d.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, name := range open {
		if fd, err := strconv.Atoi(name); err == nil && fd > 2 {
			unix.CloseOnExec(fd)
		}
	}
	return nil
}
