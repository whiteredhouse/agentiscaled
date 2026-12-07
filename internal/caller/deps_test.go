package caller

import (
	"os/exec"
	"strings"
	"testing"
)

// The caller commands talk to a running node through its sockets, so they
// need the mesh's API types but never the mesh node itself. Keeping it out
// keeps a build of these commands without the node a third of the size.
func TestCallerDoesNotLinkTheMeshNode(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for _, pkg := range strings.Fields(string(out)) {
		if strings.HasPrefix(pkg, "github.com/google/agentmesh/") && pkg != "github.com/google/agentmesh/api" {
			t.Errorf("caller depends on %s; only github.com/google/agentmesh/api may be used here", pkg)
		}
	}
}
