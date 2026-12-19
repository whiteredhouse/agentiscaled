package node

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Handing a run's tree to the agent changes each directory's owner after
// everything in it, the tree's top last: until then the agent cannot
// change what the node is still handing over.
func TestAgentUserGetsTheTreeTopLast(t *testing.T) {
	useTestAgentUser(t)
	tmp, err := os.MkdirTemp("", "agentiscale-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmp)
	writeFiles(t, tmp, map[string]string{"a/b/c.txt": "x", "d.txt": "y"})
	if err := handToAgent(tmp); err != nil {
		t.Fatal(err)
	}
	changed := func(p string) int64 {
		t.Helper()
		fi, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		return st.Ctim.Nano()
	}
	top := changed(tmp)
	for _, p := range []string{"a", "a/b", "a/b/c.txt", "d.txt"} {
		if c := changed(filepath.Join(tmp, p)); c > top {
			t.Fatalf("%s changed owner after the top of the tree", p)
		}
	}
	if changed(filepath.Join(tmp, "a", "b", "c.txt")) > changed(filepath.Join(tmp, "a", "b")) {
		t.Fatal("a file changed owner after its directory")
	}
}
