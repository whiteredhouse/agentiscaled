package node

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Where the agent would hold a capability that reads the executor's memory
// all the same, as root's processes do on a plain VM, exec -own-vm does not
// start, and leaves the link's credential where it is (RT-LVL-9).
func TestExecOwnVMRefusesRootThatReadsMemory(t *testing.T) {
	files := t.TempDir()
	tokenPath, caPath := filepath.Join(files, "token"), filepath.Join(files, "ca.pem")
	f := newFarEnd(t, "helper")
	writeFiles(t, files, map[string]string{"token": f.token, "ca.pem": string(f.ca())})
	cmd := execProcess(t, t.TempDir(), f.srv.URL, tokenPath, caPath)
	if memoryStaysHidden() == nil {
		// Root of a user namespace of its own holds every capability there.
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  syscall.CLONE_NEWUSER,
			UidMappings: []syscall.SysProcIDMap{{HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{HostID: os.Getgid(), Size: 1}},
		}
	}
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		t.Skipf("no user namespace here: %v", err)
	}
	if code := cmd.ProcessState.ExitCode(); code != ExecExitSetup || !strings.Contains(string(out), "CAP_SYS_PTRACE") {
		t.Errorf("exec exited %d:\n%s", code, out)
	}
	if _, err := os.Stat(tokenPath); err != nil {
		t.Errorf("the token is gone: %v", err)
	}
}
