package sandbox

import (
	"os"
	"testing"
)

func TestTrial(t *testing.T) {
	label, _ := os.ReadFile("/proc/self/attr/current")
	p, _ := bwrapPath()
	t.Logf("label %s, bwrap %s", label, p)
	t.Logf("available: %v", Available())
	for _, inner := range []string{"/usr/bin/bwrap", "/usr/lib/agentiscaled/bwrap", "/usr/local/bin/other-bwrap"} {
		if _, err := os.Stat(inner); err != nil {
			continue
		}
		out, err := nestedTrial(inner, "--unshare-user", "--unshare-net", "--ro-bind", "/", "/", "/bin/cat", "/proc/self/attr/current")
		t.Logf("inner %s: %v %s", inner, err, out)
	}
}
