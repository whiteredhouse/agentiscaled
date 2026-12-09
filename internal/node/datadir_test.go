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

// The node's own commands take their -data-dir default from
// AGENTISCALE_DATA_DIR, as the client commands do, so an exported variable
// never splits the node from its clients.
func TestDataDirFromEnvironment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("APPDATA", home)
	platformDir := nodestate.DefaultDataDir()
	envDir := filepath.Join(home, "environment node")
	flagDir := filepath.Join(home, "explicit node")
	for dir, name := range map[string]string{platformDir: "platform-agent", envDir: "environment-agent", flagDir: "explicit-agent"} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeSettings(t, dir, settings{Agents: []agentConfig{{Runtime: "codex", Name: name, Dir: home}}})
	}
	for _, tc := range []struct {
		name string
		env  string
		args []string
		want string
	}{
		{"platform default", "", nil, "platform-agent"},
		{"environment", envDir, nil, "environment-agent"},
		{"explicit flag", envDir, []string{"-data-dir", flagDir}, "explicit-agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(nodestate.DataDirEnv, tc.env)
			var out bytes.Buffer
			if err := RunAgent(context.Background(), append([]string{"list"}, tc.args...), &out); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("agent list shows another node's agents, want %s:\n%s", tc.want, out.String())
			}
		})
	}
}

// A node in the variable's directory is still not the default node: its
// service, client entry and printed commands name its directory, so they
// work from a shell without the variable.
func TestDataDirFromEnvironmentIsNotDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("APPDATA", home)
	envDir := filepath.Join(home, "environment node")
	t.Setenv(nodestate.DataDirEnv, envDir)
	if got := upCommand(envDir); !strings.Contains(got, "-data-dir") {
		t.Errorf("upCommand(%q) = %q, want -data-dir", envDir, got)
	}
	if serviceSuffix(envDir) == "" {
		t.Errorf("serviceSuffix(%q) is the default node's", envDir)
	}
	if e := mcpEntryFor("/x/agentiscaled", envDir); len(e.Args) < 3 || e.Args[2] != envDir {
		t.Errorf("mcpEntryFor(%q) = %v, want -data-dir", envDir, e.Args)
	}
	if got := clientEntryName(envDir); got == "agentiscale" {
		t.Errorf("clientEntryName(%q) is the default node's", envDir)
	}
}
