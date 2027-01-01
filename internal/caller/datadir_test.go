package caller

import (
	"cmp"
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
	contextDir := filepath.Join(home, "context node")
	envDir := filepath.Join(home, "environment node")
	flagDir := filepath.Join(home, "explicit node")
	for dir, message := range map[string]string{
		platformDir: "platform node",
		contextDir:  "context node",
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
		{"mcp", nil, nil, func(ctx context.Context, args []string) error {
			// The server starts whatever its node's state; its calls say it.
			dir, only, err := mcpNode(args)
			if err != nil {
				return err
			}
			found, err := newBridge(dir, only, 0).nodes.look(ctx)
			if err != nil {
				return err
			}
			return found.defaultProblem
		}},
	} {
		t.Run(command.name, func(t *testing.T) {
			for _, tc := range []struct {
				name       string
				current    string
				env        string
				contextEnv string
				flags      []string
				want       string
			}{
				{"platform default", "", "", "", nil, "platform node"},
				{"current node", contextDir, "", "", nil, "context node"},
				{"context from the environment", "", "", "context-node", nil, "context node"},
				{"environment", contextDir, envDir, "default", nil, "environment node"},
				{"explicit flag", contextDir, envDir, "", []string{"-data-dir", flagDir}, "explicit node"},
				{"explicit context", "", envDir, "", []string{"-context", "context-node"}, "context node"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					current := cmp.Or(tc.current, platformDir)
					if _, err := nodestate.AddNode(contextDir); err != nil {
						t.Fatal(err)
					}
					if _, _, err := nodestate.UseNode(current); err != nil {
						t.Fatal(err)
					}
					t.Setenv("AGENTISCALE_DATA_DIR", tc.env)
					t.Setenv(nodestate.ContextEnv, tc.contextEnv)
					args := slices.Concat(command.subcommand, tc.flags, command.positionals)
					if err := command.run(t.Context(), args); err == nil || err.Error() != tc.want {
						t.Fatalf("selected node: got %v, want %q", err, tc.want)
					}
				})
			}
		})
	}
}

func TestTaskFollowUpKeepsSelectedDataDir(t *testing.T) {
	t.Setenv(NetworkURLEnv, "")
	t.Setenv(NetworkTokenEnv, "")
	platformDir := nodestate.DefaultDataDir()
	envDir := filepath.Join(t.TempDir(), "another node")
	ref := TaskRef{Target{PeerID: testPeer, Service: "helper"}, "a-1"}
	for _, tc := range []struct {
		name string
		env  string
		dir  string
	}{
		{"platform default", "", platformDir},
		{"directory from the environment", envDir, envDir},
		{"flag overrides the environment", envDir, platformDir},
		{"relative directory", "", "relative node"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENTISCALE_DATA_DIR", tc.env)
			o := taskSendOptions{dataDir: tc.dir}
			dir, err := filepath.Abs(tc.dir)
			if err != nil {
				t.Fatal(err)
			}
			want := "-data-dir " + cli.ShellQuote(dir)
			for _, command := range []string{answerCommand(o, ref), waitCommand(o, ref), taskCommand("cancel", o, ref)} {
				if !strings.Contains(command, want) {
					t.Errorf("%q does not keep the selected directory %q", command, dir)
				}
			}
		})
	}
}

func TestHostedTaskFollowUpUsesTurnNetwork(t *testing.T) {
	t.Setenv(NetworkURLEnv, "http://127.0.0.1:12345")
	t.Setenv(NetworkTokenEnv, "turn-token")
	dir := t.TempDir()
	t.Setenv("AGENTISCALE_DATA_DIR", dir)
	ref := TaskRef{Target{PeerID: testPeer, Service: "helper"}, "a-1"}
	if got, want := waitCommand(taskSendOptions{dataDir: dir}, ref), "agentiscale task wait "+ref.String(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A halt an older version saved names a bare 'agentiscaled reset'. The
// first client command after an upgrade shows the fix for the node it
// asked, by directory, not one the shell's AGENTISCALE_DATA_DIR would
// reset.
func TestClientShowsLegacyHaltWithItsDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("APPDATA", home)
	t.Setenv(NetworkURLEnv, "")
	t.Setenv(NetworkTokenEnv, "")
	def := nodestate.DefaultDataDir()
	t.Setenv("AGENTISCALE_DATA_DIR", filepath.Join(home, "second node"))
	if err := os.MkdirAll(def, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := `{"reason":"removed","network":"net-1","message":"This node stopped: it was removed from network net-1. Run 'agentiscaled reset', then 'agentiscaled up', to join again as a new node."}`
	if err := os.WriteFile(filepath.Join(def, nodestate.HaltFile), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	err := RunNetwork(t.Context(), []string{"agent", "list", "-data-dir", def}, nil, io.Discard, io.Discard)
	want := nodestate.QuoteCommand(nodestate.ResetCommand(def))
	if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "'agentiscaled reset'") {
		t.Fatalf("got %v, want the fix %s", err, want)
	}
	if b, _ := os.ReadFile(filepath.Join(def, nodestate.HaltFile)); string(b) != legacy {
		t.Errorf("the client rewrote the halt:\n%s", b)
	}
}
