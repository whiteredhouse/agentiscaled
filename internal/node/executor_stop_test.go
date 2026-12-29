package node

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/agentmesh/api"
	meshnode "github.com/google/agentmesh/export/node"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
)

// startExec runs the executor in the background until the test ends, and
// waits until its link is open.
func startExec(t *testing.T, ctx context.Context, c execConfig, f *farEnd) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- runExec(ctx, c, f.dial(t)) }()
	select {
	case <-f.opened:
	case err := <-done:
		t.Fatalf("exec ended before its link opened: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("the link never opened")
	}
	return done
}

// discoverOver asks the node API on dataDir's socket for the network's agents.
func discoverOver(ctx context.Context, dataDir string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://agentiscaled/mesh/service/discover", nil)
	if err != nil {
		return err
	}
	resp, err := nodeclient.SocketClient(filepath.Join(dataDir, nodeclient.MeshSocketName)).Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	return nil
}

// skilledSender is a sendingRuntime that loads one skill.
type skilledSender struct{ *sendingRuntime }

func (skilledSender) Skills(string) []a2a.AgentSkill {
	return []a2a.AgentSkill{{ID: "review", Name: "review"}}
}

// An executor that stops while its agent's task waits on a task it sent
// to another agent cancels that task, and revokes the turn's token,
// through the node API, which it keeps until both are done.
func TestExecStopCancelsTheTasksItsAgentSent(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// The other agent, on another node, works on what it gets until it is
	// cancelled.
	key, _, err := crypto.GenerateEd25519Key(nil)
	if err != nil {
		t.Fatal(err)
	}
	remote, err := peer.IDFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	helper := &hangingRuntime{started: make(chan string, 1), stopped: make(chan string, 1)}
	hsvc, err := newAgentService(t.TempDir(), helper, shortTempDir(t), "helper", "helper")
	if err != nil {
		t.Fatal(err)
	}
	target, _, err := serveAgent(ctx, hsvc, "helper")
	if err != nil {
		t.Fatal(err)
	}
	toHelper, err := localAgentProxy(target)
	if err != nil {
		t.Fatal(err)
	}

	dataDir, _ := execFixtureAs(t, func(a *agentConfig) { a.Name, a.NoNetwork = "caller", false })
	f := newFarEnd(t, "caller")
	f.providers = []*api.DiscoveredProvider{{PeerId: remote.String(), SrvName: "helper"}}
	prefix := "/mesh/" + remote.String() + "/a2a/helper"
	f.mesh = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok {
			http.NotFound(w, r)
			return
		}
		r.URL.Path = "/" + strings.TrimPrefix(rest, "/")
		r.Header.Set(api.HeaderPeerID, f.info.PeerID)
		toHelper.ServeHTTP(w, r)
	})

	sender := &sendingRuntime{sending: make(chan string, 1), sent: make(chan string, 1), peer: remote.String()}
	run, stop := context.WithCancel(ctx)
	defer stop()
	done := startExec(t, run, execConfig{dataDir: dataDir, agent: "caller", idleExit: time.Hour, runtime: skilledSender{sender}}, f)

	// The caller's task sends one to the helper and waits.
	go func() {
		for ctx.Err() == nil {
			c := a2aClient(t, "http://agent", f.agent(testSender).Transport)
			res, err := c.SendMessage(ctx, &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("stay"))})
			if err == nil {
				if task, ok := res.(*a2a.Task); ok && task.Status.State != a2a.TaskStateCanceled {
					t.Logf("the caller's task: %s %s", task.Status.State, caller.MessageText(task.Status.Message))
				}
				return
			}
			select {
			case <-sender.sending:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	recv := func(what string, ch chan string) string {
		t.Helper()
		select {
		case v := <-ch:
			return v
		case <-time.After(20 * time.Second):
			t.Fatalf("waiting for %s", what)
			return ""
		}
	}
	recv("the caller's send", sender.sent)
	recv("the helper's task", helper.started)

	// The agent is listed with the skills it loads, as a node lists it,
	// once they have been looked at.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		f.mu.Lock()
		listed := false
		for _, s := range f.services {
			md, _ := s["metadata"].(map[string]any)
			listed = listed || md[caller.SkillsMetadataKey] != nil
		}
		services := f.services
		f.mu.Unlock()
		if listed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("listings %v", services)
		}
	}

	// The executor is told to stop, as by SIGTERM.
	stop()
	if got := recv("the helper's task to be cancelled", helper.stopped); got != "stay" {
		t.Fatalf("the helper stopped %q", got)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exec = %v", err)
		}
	case <-time.After(45 * time.Second):
		t.Fatal("the executor did not stop")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.minted == 0 || !slices.Contains(f.revoked, "turn-token-1") {
		t.Errorf("minted %d, revoked %q", f.minted, f.revoked)
	}
}

// An executor starts only in a data directory no node or other executor
// runs from, and leaves what it finds there as it was: their sockets keep
// answering, and a file in a socket's place stays.
func TestExecLeavesARunningNodeAlone(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dataDir, _ := execFixture(t)
	socket := filepath.Join(dataDir, nodeclient.MeshSocketName)

	t.Run("another executor", func(t *testing.T) {
		run, stop := context.WithCancel(ctx)
		defer stop()
		first := newFarEnd(t, "helper")
		done := startExec(t, run, execConfig{dataDir: dataDir, idleExit: time.Hour}, first)
		// Its node API comes up just after the link.
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			err := discoverOver(ctx, dataDir)
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the first executor's node API: %v", err)
			}
		}
		second := newFarEnd(t, "helper")
		err := runExec(ctx, execConfig{dataDir: dataDir, idleExit: time.Hour}, second.dial(t))
		if ExecExitCode(err) != ExecExitSetup || !strings.Contains(err.Error(), "running from") {
			t.Fatalf("second exec = %v", err)
		}
		if len(second.opened) != 0 {
			t.Error("the second executor opened its link")
		}
		if err := discoverOver(ctx, dataDir); err != nil {
			t.Fatalf("the first executor's node API after the second's try: %v", err)
		}
		stop()
		if err := <-done; err != nil {
			t.Fatalf("first exec = %v", err)
		}
	})

	t.Run("a node", func(t *testing.T) {
		store, err := meshnode.NewStore(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		f := newFarEnd(t, "helper")
		err = runExec(ctx, execConfig{dataDir: dataDir, idleExit: time.Hour}, f.dial(t))
		if ExecExitCode(err) != ExecExitSetup || !strings.Contains(err.Error(), "running from") {
			t.Fatalf("exec = %v", err)
		}
		if len(f.opened) != 0 {
			t.Error("the executor opened its link")
		}
	})

	t.Run("a socket someone listens on", func(t *testing.T) {
		ln, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() { _ = http.Serve(ln, http.NotFoundHandler()) }()
		err = runExec(ctx, execConfig{dataDir: dataDir, idleExit: time.Hour}, newFarEnd(t, "helper").dial(t))
		if ExecExitCode(err) != ExecExitSetup || !strings.Contains(err.Error(), "listening on") {
			t.Fatalf("exec = %v", err)
		}
		conn, err := net.Dial("unix", socket)
		if err != nil {
			t.Fatalf("the listener went: %v", err)
		}
		conn.Close()
	})

	t.Run("a file", func(t *testing.T) {
		if err := os.WriteFile(socket, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := runExec(ctx, execConfig{dataDir: dataDir, idleExit: time.Hour}, newFarEnd(t, "helper").dial(t))
		if ExecExitCode(err) != ExecExitSetup || !strings.Contains(err.Error(), "not a socket") {
			t.Fatalf("exec = %v", err)
		}
		if b, err := os.ReadFile(socket); err != nil || string(b) != "keep" {
			t.Fatalf("the file = %q, %v", b, err)
		}
	})
}
