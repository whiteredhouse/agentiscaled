package node

import (
	"testing"

	meshnode "github.com/google/agentmesh/export/node"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
)

// The caller commands find the mesh socket by nodeclient's name for it,
// which must be the one the node listens on.
func TestMeshSocketNameMatchesTheMeshNode(t *testing.T) {
	if nodeclient.MeshSocketName != meshnode.DefaultSocketName {
		t.Fatalf("nodeclient.MeshSocketName = %q, mesh node listens on %q", nodeclient.MeshSocketName, meshnode.DefaultSocketName)
	}
}
