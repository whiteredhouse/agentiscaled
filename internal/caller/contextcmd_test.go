package caller

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

func TestContextCommands(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv(nodestate.DataDirEnv, "")
	t.Setenv(nodestate.ContextEnv, "")
	run := func(args ...string) (string, string, error) {
		var out, errOut bytes.Buffer
		err := RunContext(args, &out, &errOut)
		return out.String(), errOut.String(), err
	}

	if out, _, err := run(); err != nil || out != "default\n" {
		t.Fatalf("show without settings: %q, %v", out, err)
	}
	second := filepath.Join(home, "agentiscale-second")
	if _, _, err := nodestate.UseNode(second); err != nil {
		t.Fatal(err)
	}
	if out, _, _ := run("show"); out != "second\n" {
		t.Fatalf("show after up: %q", out)
	}
	out, _, err := run("list")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[2], "*") || !strings.Contains(lines[2], "second") || strings.HasPrefix(lines[1], "*") {
		t.Fatalf("list does not mark the current context:\n%s", out)
	}

	if _, _, err := run("use", "nope"); err == nil || !strings.Contains(err.Error(), "default, second") {
		t.Fatalf("use of an unknown context: %v", err)
	}
	if out, _, err := run("use", "default"); err != nil || !strings.Contains(out, "default") {
		t.Fatalf("use default: %q, %v", out, err)
	}
	if dir, _ := nodestate.CurrentDataDir(); dir != nodestate.DefaultDataDir() {
		t.Fatalf("current node after use default: %s", dir)
	}

	out, _, err = run("list", "-json")
	if err != nil {
		t.Fatal(err)
	}
	var list []struct {
		Name    string `json:"name"`
		DataDir string `json:"data_dir"`
		Current bool   `json:"current"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(list) != 2 || list[0].Name != "default" || !list[0].Current || list[1].DataDir != second || list[1].Current {
		t.Fatalf("list -json: %+v", list)
	}

	if _, _, err := run("use", "second"); err != nil {
		t.Fatal(err)
	}
	if out, _, err := run("remove", "second"); err != nil || !strings.Contains(out, "default node again") {
		t.Fatalf("remove the current context: %q, %v", out, err)
	}
	if out, _, _ := run("show"); out != "default\n" {
		t.Fatalf("show after removing the current context: %q", out)
	}
	if _, _, err := run("remove", "default"); err == nil {
		t.Fatal("removed the default context")
	}

	if _, err := nodestate.AddNode(second); err != nil {
		t.Fatal(err)
	}
	t.Setenv(nodestate.ContextEnv, "second")
	if out, errOut, err := run("show"); err != nil || out != "second\n" || !strings.Contains(errOut, "AGENTISCALE_CONTEXT is set") {
		t.Fatalf("show with AGENTISCALE_CONTEXT: %q, %q, %v", out, errOut, err)
	}
	t.Setenv(nodestate.ContextEnv, "nope")
	if _, _, err := run("show"); err == nil {
		t.Fatal("show accepts an unknown AGENTISCALE_CONTEXT")
	}
	t.Setenv(nodestate.ContextEnv, "")
	t.Setenv(nodestate.DataDirEnv, filepath.Join(home, "elsewhere"))
	if _, errOut, _ := run("show"); !strings.Contains(errOut, "AGENTISCALE_DATA_DIR is set") {
		t.Fatalf("show does not say the variable overrides it: %q", errOut)
	}
}

// A hosted agent's turn may not switch the owner's node.
func TestContextIsNotOpenToATurn(t *testing.T) {
	if err := TurnCommand([]string{"context", "use", "default"}); err == nil {
		t.Fatal("a turn may switch the current node")
	}
}

// A current node that runs no node says it is the current one, and how to
// switch back.
func TestNoNodeAtTheCurrentNode(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv(nodestate.DataDirEnv, "")
	t.Setenv(nodestate.ContextEnv, "")
	gone := filepath.Join(home, "agentiscale-gone")
	if _, _, err := nodestate.UseNode(gone); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	err := readySocket(ctx, gone, nodeStartWait)
	if err == nil || !strings.Contains(err.Error(), `the current node, context "gone"`) || !strings.Contains(err.Error(), "agentiscale context use default") {
		t.Fatalf("no node at the current node: %v", err)
	}
	t.Setenv(nodestate.DataDirEnv, gone)
	if err := readySocket(ctx, gone, nodeStartWait); err == nil || strings.Contains(err.Error(), "context use") {
		t.Fatalf("a node the variable names is not the current one: %v", err)
	}
}
