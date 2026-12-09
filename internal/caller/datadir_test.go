package caller

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

func TestClientDataDirPrecedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("APPDATA", home)
	t.Setenv(NetworkURLEnv, "")
	t.Setenv(NetworkTokenEnv, "")

	// A different halt message in each directory makes the command report
	// which node it selected without opening a socket or sending a task.
	platformDir := nodestate.DefaultDataDir()
	envDir := filepath.Join(home, "environment node")
	flagDir := filepath.Join(home, "explicit node")
	for dir, message := range map[string]string{
		platformDir: "platform node",
		envDir:      "environment node",
		flagDir:     "explicit node",
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, nodestate.HaltFile), []byte(`{"message":"`+message+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ref := testPeer + "/helper/a-1"
	for _, command := range []struct {
		name        string
		subcommand  []string
		positionals []string
		run         func(context.Context, []string) error
	}{
		{"agent list", []string{"agent", "list"}, nil, func(ctx context.Context, args []string) error {
			return RunNetwork(ctx, args, nil, io.Discard, io.Discard)
		}},
		{"tool find", []string{"tool", "find"}, nil, func(ctx context.Context, args []string) error {
			return RunNetwork(ctx, args, nil, io.Discard, io.Discard)
		}},
		{"task send", nil, []string{"helper", "request"}, func(ctx context.Context, args []string) error {
			return RunTaskSend(ctx, args, nil, io.Discard, io.Discard)
		}},
		{"task wait", nil, []string{ref}, func(ctx context.Context, args []string) error {
			return RunTaskWait(ctx, args, io.Discard, io.Discard)
		}},
		{"task cancel", nil, []string{ref}, func(ctx context.Context, args []string) error {
			return RunTaskCancel(ctx, args, io.Discard, io.Discard)
		}},
		{"mcp", nil, nil, RunMCP},
	} {
		t.Run(command.name, func(t *testing.T) {
			for _, tc := range []struct {
				name  string
				env   string
				flags []string
				want  string
			}{
				{"platform default", "", nil, "platform node"},
				{"environment", envDir, nil, "environment node"},
				{"explicit flag", envDir, []string{"-data-dir", flagDir}, "explicit node"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Setenv("AGENTISCALE_DATA_DIR", tc.env)
					args := slices.Concat(command.subcommand, tc.flags, command.positionals)
					if err := command.run(t.Context(), args); err == nil || err.Error() != tc.want {
						t.Fatalf("selected node: got %v, want %q", err, tc.want)
					}
				})
			}
		})
	}
}

func TestTaskFollowUpKeepsExplicitPlatformDataDir(t *testing.T) {
	t.Setenv("AGENTISCALE_DATA_DIR", filepath.Join(t.TempDir(), "another node"))
	dir := nodestate.DefaultDataDir()
	o := taskSendOptions{dataDir: dir}
	ref := TaskRef{Target{PeerID: testPeer, Service: "helper"}, "a-1"}
	want := "-data-dir " + cli.ShellQuote(dir)
	for _, command := range []string{answerCommand(o, ref), waitCommand(o, ref)} {
		if !strings.Contains(command, want) {
			t.Errorf("%q does not keep the selected directory %q", command, dir)
		}
	}
}
