package node

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// Commands that change the current node's agents say which node that is when
// nothing named it, also when they then fail.
func TestAgentCommandsNameTheCurrentNode(t *testing.T) {
	def := withDefaultDataDir(t)
	t.Setenv(nodestate.DataDirEnv, "")
	t.Setenv(nodestate.ContextEnv, "")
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
		for _, flag := range [][]string{{"-data-dir", dir}, {"-context", "second"}} {
			out.Reset()
			err := RunAgent(context.Background(), append(slices.Clone(args), flag...), &out)
			if strings.Contains(out.String(), "Node: ") {
				t.Errorf("agent %s %s says the node it was given:\n%s", args[0], flag[0], &out)
			}
			if err != nil && strings.Contains(err.Error(), "context") {
				t.Errorf("agent %s %s does not find the node: %v", args[0], flag[0], err)
			}
		}
	}
}
