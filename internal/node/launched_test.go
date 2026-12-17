package node

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	meshnode "github.com/google/agentmesh/export/node"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

// A launched node sends its launch token and new peer ID, and the same
// token again when the answer is lost or the network is starting; the
// answer names its agents and the link to its state.
func TestEnrollLaunchRetriesWithTheSameToken(t *testing.T) {
	old := enrollRetry
	enrollRetry = 10 * time.Millisecond
	defer func() { enrollRetry = old }()

	var got []map[string]string
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/enroll/launch" || r.Header.Get("Authorization") != "" {
			http.Error(w, `{"error":"wrong route"}`, http.StatusNotFound)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body)
		if len(got) == 1 {
			http.Error(w, `{"error":"network is not ready yet"}`, http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"network_id":"n1","mesh_url":"https://n1.mesh.test","bootstrap_token":"bt","expires_at":"2026-12-17T20:00:00Z",
			"agents":[{"runtime":"claude","name":"reviewer","id":"reviewer","uid":"u1","own_config":true,"no_network":true}],
			"state":{"url":"https://state.test/a","headers":{"x-k":"v"},"sha256":"ab"}}`))
	}))
	defer control.Close()

	answer, err := enrollLaunch(context.Background(), control.URL, "LAUNCH-TOKEN", "12D3KooWPeer", "cloud-1")
	if err != nil || answer.BootstrapToken != "bt" || answer.ExpiresAt == "" {
		t.Fatalf("enrollLaunch = %+v, %v", answer, err)
	}
	if len(answer.Agents) != 1 || answer.Agents[0].UID != "u1" || !answer.Agents[0].OwnConfig || answer.State == nil || answer.State.Headers["x-k"] != "v" {
		t.Fatalf("answer %+v", answer)
	}
	if len(got) != 2 {
		t.Fatalf("%d requests, want 2", len(got))
	}
	for _, b := range got {
		if b["launch_token"] != "LAUNCH-TOKEN" || b["peer_id"] != "12D3KooWPeer" || b["machine_name"] != "cloud-1" {
			t.Fatalf("request %v", b)
		}
	}
}

// A refused launch token is final.
func TestEnrollLaunchRefusalIsFinal(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, `{"error":"launch token expired"}`, http.StatusForbidden)
	}))
	defer control.Close()
	_, err := enrollLaunch(context.Background(), control.URL, "T", "p", "")
	if err == nil || !strings.Contains(err.Error(), "launch token expired") || calls.Load() != 1 {
		t.Fatalf("refused launch: %v after %d calls", err, calls.Load())
	}
}

// The token comes from -token-path, else from the environment, which the
// node clears so that no agent run inherits it.
func TestLaunchToken(t *testing.T) {
	t.Setenv(launchTokenEnv, " from-env \n")
	if tok, err := launchToken(""); err != nil || tok != "from-env" {
		t.Fatalf("launchToken = %q, %v", tok, err)
	}
	if v, ok := os.LookupEnv(launchTokenEnv); ok {
		t.Fatalf("%s still set to %q", launchTokenEnv, v)
	}
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(launchTokenEnv, "from-env")
	if tok, err := launchToken(path); err != nil || tok != "from-file" {
		t.Fatalf("launchToken(path) = %q, %v", tok, err)
	}
	if _, err := launchToken(""); err == nil {
		t.Fatal("started without a token")
	}
}

// A start drops whatever identity and halt a former one left.
func TestLaunchForgetsTheFormerIdentity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{meshnode.StoreFile: "old key", haltFile: "{}", settingsFile: "{}"})
	if err := (launch{dataDir: dir}).forgetIdentity(); err != nil {
		t.Fatal(err)
	}
	if got := filesUnder(t, dir); len(got) != 1 || got[settingsFile] != "{}" {
		t.Fatalf("left %v", got)
	}
}

// The agents the control service names replace the restored ones, each in
// a new, empty directory of its own; without any named, the restored ones
// run. The settings name this start's peer and network.
func TestLaunchSettings(t *testing.T) {
	t.Parallel()
	data, work := t.TempDir(), t.TempDir()
	writeSettings(t, data, settings{Control: "https://old.test", Agents: []agentConfig{{Runtime: "codex", Name: "old", ID: "old", Dir: "/somewhere"}}})
	writeFiles(t, work, map[string]string{"reviewer/left-over": "x"})
	priv, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := peer.IDFromPrivateKey(priv)
	l := launch{control: "https://control.test", dataDir: data, workDir: work, machineName: "cloud-1"}
	answer := launchAnswer{joinAnswer: joinAnswer{NetworkID: "n1", MeshURL: "https://n1.mesh.test"}, Agents: []agentConfig{{Runtime: "claude", Name: "reviewer", ID: "reviewer", UID: "u1", Dir: "/etc", OwnConfig: true, NoNetwork: true}}}
	s, err := l.settings(answer, priv, "/ip4/127.0.0.1/tcp/0", "error")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := loadSettings(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Agents) != 1 || saved.Agents[0].Name != "reviewer" || saved.Control != "https://control.test" || saved.NetworkID != "n1" || saved.PeerID != pid.String() || saved.MachineName != "cloud-1" {
		t.Fatalf("saved %+v", saved)
	}
	dir := filepath.Join(work, "reviewer")
	if s.Agents[0].Dir != dir || saved.Agents[0].Dir != dir {
		t.Fatalf("agent works in %s, want %s", s.Agents[0].Dir, dir)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("the agent's directory holds %v (%v)", entries, err)
	}

	answer.Agents = nil
	s, err = l.settings(answer, priv, "/ip4/127.0.0.1/tcp/0", "error")
	if err != nil || len(s.Agents) != 1 || s.Agents[0].Name != "reviewer" {
		t.Fatalf("restored agents %+v, %v", s.Agents, err)
	}
}

// The link to save the state is asked for with the archive's size and sum,
// signed with the node's key.
func TestStateSaveLinkIsSigned(t *testing.T) {
	t.Parallel()
	priv, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			NetworkID   string `json:"network_id"`
			PeerID      string `json:"peer_id"`
			TimestampMs int64  `json:"timestamp_ms"`
			Signature   string `json:"signature"`
			Size        int64  `json:"size"`
			SHA256      string `json:"sha256"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		pid, err := peer.Decode(req.PeerID)
		if err != nil || r.URL.Path != "/v1/node-state/save" {
			http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
			return
		}
		pub, _ := pid.ExtractPublicKey()
		sig, _ := base64.RawURLEncoding.DecodeString(req.Signature)
		payload := []byte("agentiscale-node-state-save\n" + req.NetworkID + "\n" + req.PeerID + "\n" + jsonNumber(req.TimestampMs) + "\n" + jsonNumber(req.Size) + "\n" + req.SHA256)
		if ok, _ := pub.Verify(payload, sig); !ok || req.NetworkID != testNetwork || req.Size != 42 || req.SHA256 != "abc" {
			http.Error(w, `{"error":"bad signature"}`, http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(stateLink{URL: "https://state.test/put", Headers: map[string]string{"x-k": "v"}})
	}))
	defer control.Close()
	c := inboxClient{control: control.URL, network: testNetwork, priv: priv, http: http.DefaultClient}
	link, err := c.stateSaveLink(context.Background(), 42, "abc")
	if err != nil || link.URL != "https://state.test/put" || link.Headers["x-k"] != "v" {
		t.Fatalf("stateSaveLink = %+v, %v", link, err)
	}
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// An idle node stops after its idle time with no task, counted from its
// last busy look; a busy one doesn't.
func TestWatchIdle(t *testing.T) {
	t.Parallel()
	var busy atomic.Bool
	busy.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idle := watchIdle(ctx, 50*time.Millisecond, 5*time.Millisecond, busy.Load)
	select {
	case <-idle:
		t.Fatal("stopped while busy")
	case <-time.After(150 * time.Millisecond):
	}
	busy.Store(false)
	start := time.Now()
	select {
	case <-idle:
		if waited := time.Since(start); waited < 40*time.Millisecond {
			t.Fatalf("stopped %s after the last task", waited)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an idle node did not stop")
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	never := watchIdle(ctx2, time.Hour, time.Millisecond, func() bool { return false })
	cancel2()
	select {
	case <-never:
		t.Fatal("stopped before its idle time")
	case <-time.After(20 * time.Millisecond):
	}
}

// A launched node that its network halts ends, saying why, instead of
// waiting halted.
func TestHaltExits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := config{dataDir: dir, haltExits: true}
	err := c.halt(context.Background(), newHalt(haltRemoved, "n1", dir))
	if err == nil || !strings.Contains(err.Error(), "removed") {
		t.Fatalf("halt = %v", err)
	}
	if h, _ := loadHalt(dir); h == nil {
		t.Fatal("the halt is not recorded")
	}
}

// A node that takes GitHub events only through the control service drops
// one the control service does not read and post for, asking for no token;
// one it does is reviewed as before.
func TestRelayOnlyDropsEventsWithAToken(t *testing.T) {
	h := newTriggerHarness(t)
	h.t.relayOnly = true
	h.t.handleAll(context.Background(), []inboxEvent{prEvent(1, nil)})
	if h.inbox.tokens != 0 || len(h.runner.tasks) != 0 || len(h.inbox.ackedLeases()) != 1 || !slices.Equal(h.inbox.endedRuns(), []string{"failed:relay_required"}) {
		t.Fatalf("tokens %d tasks %d acked %v ended %v", h.inbox.tokens, len(h.runner.tasks), h.inbox.ackedLeases(), h.inbox.endedRuns())
	}

	r := newRelayHarness(t, giveReview(t))
	r.t.relayOnly = true
	r.t.handleAll(context.Background(), []inboxEvent{readingEvent(1)})
	if r.inbox.tokens != 0 || len(r.inbox.githubPosts) != 1 || len(r.inbox.ackedLeases()) != 1 {
		t.Fatalf("tokens %d posts %d acked %v", r.inbox.tokens, len(r.inbox.githubPosts), r.inbox.ackedLeases())
	}
}
