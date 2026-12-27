package node

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// Commands that change the current node's agents say which node that is when
// nothing named it, also when they then fail.
func TestAgentCommandsNameTheCurrentNode(t *testing.T) {
	def := withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, "")
	dir := filepath.Join(filepath.Dir(def), "agentiscale-second")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSettings(t, dir, settings{})
	if _, _, err := nodestate.UseNode(dir); err != nil {
		t.Fatal(err)
	}
	note := "Node: " + dir + ` (the current node, context "second").`
	for _, args := range [][]string{
		{"add", "codex", "-y"}, {"set", "a", "-model", "m"}, {"rename", "a", "b"},
		{"remove", "a"}, {"drain"}, {"undrain"},
	} {
		var out bytes.Buffer
		_ = RunAgent(context.Background(), args, &out)
		if strings.Count(out.String(), note) != 1 {
			t.Errorf("agent %s does not say once which node it changes:\n%s", args[0], &out)
		}
		out.Reset()
		_ = RunAgent(context.Background(), append(args, "-data-dir", dir), &out)
		if strings.Contains(out.String(), "Node: ") {
			t.Errorf("agent %s -data-dir says the node it was given:\n%s", args[0], &out)
		}
	}
}
