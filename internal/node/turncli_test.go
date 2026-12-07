package node

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// In a hosted agent's turn, the network and task commands call the turn's
// network endpoint with the turn's bearer, which the node turns into the
// turn's token: never the node's socket. Once the turn ends they reach
// nothing.
func TestTaskCommandsInATurn(t *testing.T) {
	network, calls := fakeNodeNetworkServer(t)
	access, closeGrant := network.open("turn-token", "caller", network.sentBy("t-1"), time.Now().Add(10*time.Minute))
	t.Setenv(caller.NetworkURLEnv, access.URL)
	t.Setenv(caller.NetworkTokenEnv, access.Token)
	// No node here: a command that took the socket would fail to find it.
	// The data directory's node has halted, which is no matter to a turn
	// of another node's.
	dataDir := t.TempDir()
	halt, _ := json.Marshal(nodestate.Halt{Reason: "credential_refused", Message: "this node has halted"})
	if err := os.WriteFile(filepath.Join(dataDir, nodestate.HaltFile), halt, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	var out, errOut bytes.Buffer
	if err := caller.RunNetwork(ctx, []string{"agent", "list", "-json", "-data-dir", dataDir}, strings.NewReader(""), &out, &errOut); err != nil {
		t.Fatalf("network agent list: %v (%s)", err, errOut.String())
	}
	var list caller.AgentList
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		t.Fatalf("network agent list printed %q: %v", out.String(), err)
	}
	// The turn's own agent is left out.
	if list.PeerID != testSender || len(list.Agents) != 1 || list.Agents[0].Service != "helper" {
		t.Errorf("network agent list in a turn: %+v", list)
	}

	out.Reset()
	errOut.Reset()
	err := caller.RunTaskSend(ctx, []string{"helper", "review this", "-data-dir", dataDir, "-timeout", "20s"}, strings.NewReader(""), &out, &errOut)
	// The stand-in refuses every task, after the node sent it with the
	// turn's token.
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("task send in a turn: %v (%s)", err, errOut.String())
	}
	checkNodeCalls(t, calls(), "turn-token")
	ref := testSender + "/helper/no-such-task"
	for name, run := range map[string]func() error{
		"network agent card": func() error {
			return caller.RunNetwork(ctx, []string{"agent", "card", "helper", "-data-dir", dataDir}, strings.NewReader(""), io.Discard, io.Discard)
		},
		"task wait": func() error {
			return caller.RunTaskWait(ctx, []string{"-data-dir", dataDir, "-timeout", "5s", ref}, io.Discard, io.Discard)
		},
		"task cancel": func() error {
			return caller.RunTaskCancel(ctx, []string{"-data-dir", dataDir, ref}, io.Discard, io.Discard)
		},
	} {
		if err := run(); err != nil && strings.Contains(err.Error(), "halted") {
			t.Errorf("%s in a turn read the data directory's halt: %v", name, err)
		}
	}

	if err := caller.RunNetwork(ctx, []string{"tool", "find", "-data-dir", dataDir}, strings.NewReader(""), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "not open to an agent's task") {
		t.Errorf("network tool in a turn: %v", err)
	}

	closeGrant()
	if err := caller.RunNetwork(ctx, []string{"agent", "list", "-data-dir", dataDir}, strings.NewReader(""), io.Discard, io.Discard); err == nil {
		t.Error("network agent list reached the network after the turn ended")
	}
}

// The commands take only a turn's whole network: both variables, and an
// endpoint on this machine.
func TestTaskCommandsRefuseAPartialTurn(t *testing.T) {
	for _, env := range []struct{ url, token, want string }{
		{"", "secret", "go together"},
		{"http://127.0.0.1:1/mcp", "", "go together"},
		{"http://example.com:80/mcp", "secret", "loopback"},
		{"http://127.0.0.1:1/other", "secret", "network endpoint"},
	} {
		t.Run(env.url+"|"+env.token, func(t *testing.T) {
			t.Setenv(caller.NetworkURLEnv, env.url)
			t.Setenv(caller.NetworkTokenEnv, env.token)
			err := caller.RunNetwork(context.Background(), []string{"agent", "list", "-data-dir", t.TempDir()}, strings.NewReader(""), io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), env.want) {
				t.Errorf("got %v, want an error about %q", err, env.want)
			}
		})
	}
}
