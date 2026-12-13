package node

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/agentmesh/api"
	meshnode "github.com/google/agentmesh/export/node"
	"github.com/google/agentmesh/export/standalone"
	"github.com/google/uuid"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"google.golang.org/protobuf/encoding/protojson"
)

// fakeAgentControl stands in for the control service's agent tokens: an
// OpenID issuer with one ES256 key, whose /v1/agent-tokens checks the
// node's signature as the control service does.
type fakeAgentControl struct {
	url, network, audience string
	key                    *ecdsa.PrivateKey

	mu sync.Mutex
	// asked are the agent IDs of each request that the signature let in.
	asked [][]string
	// status, when set, is the answer to every request; notOffered are
	// agents the control service does not see offered yet.
	status     int
	notOffered map[string]bool
	// mode is the network's mode the answer states; empty is "agent".
	mode string
	// off answers 501 agent_tokens_off: the network makes no agent tokens.
	off bool
	ttl time.Duration
	// now is the control service's clock.
	now func() time.Time
}

func newFakeAgentControl(t *testing.T, audience string) *fakeAgentControl {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &fakeAgentControl{network: uuid.NewString(), audience: audience, key: key, ttl: 15 * time.Minute, notOffered: map[string]bool{}, now: time.Now}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": c.url, "jwks_uri": c.url + "/.well-known/jwks.json",
			"id_token_signing_alg_values_supported": []string{"ES256"},
			"subject_types_supported":               []string{"public"},
			"response_types_supported":              []string{"id_token"},
		})
	})
	mux.HandleFunc("GET /.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		pad := func(b []byte) []byte { return append(make([]byte, 32-len(b)), b...) }
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "EC", "crv": "P-256", "alg": "ES256", "use": "sig", "kid": "agents",
			"x": base64.RawURLEncoding.EncodeToString(pad(key.X.Bytes())),
			"y": base64.RawURLEncoding.EncodeToString(pad(key.Y.Bytes())),
		}}})
	})
	mux.HandleFunc("POST "+agentTokensPath, c.agentTokens)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c.url = srv.URL
	return c
}

func (c *fakeAgentControl) agentTokens(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NetworkID   string   `json:"network_id"`
		PeerID      string   `json:"peer_id"`
		AgentIDs    []string `json:"agent_ids"`
		TimestampMs int64    `json:"timestamp_ms"`
		Signature   string   `json:"signature"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	pid, err := peer.Decode(req.PeerID)
	if err != nil {
		http.Error(w, "bad peer", http.StatusBadRequest)
		return
	}
	pub, _ := pid.ExtractPublicKey()
	sig, _ := base64.RawURLEncoding.DecodeString(req.Signature)
	if ok, err := pub.Verify(agentTokensPayload(req.NetworkID, req.PeerID, req.TimestampMs, req.AgentIDs), sig); err != nil || !ok || req.NetworkID != c.network {
		http.Error(w, "bad signature", http.StatusUnauthorized)
		return
	}
	c.mu.Lock()
	c.asked = append(c.asked, req.AgentIDs)
	status, notOffered, exp, mode, off := c.status, maps.Clone(c.notOffered), c.now().Add(c.ttl), c.mode, c.off
	c.mu.Unlock()
	if off {
		w.WriteHeader(http.StatusNotImplemented)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "no agent tokens", "code": agentTokensOffCode})
		return
	}
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	if mode == "node" {
		_ = json.NewEncoder(w).Encode(map[string]any{"mode": "node", "tokens": []any{}})
		return
	}
	type issued struct {
		AgentID string `json:"agent_id"`
		Token   string `json:"token"`
	}
	out := struct {
		Mode       string    `json:"mode"`
		Audience   string    `json:"audience"`
		ExpiresAt  time.Time `json:"expires_at"`
		Tokens     []issued  `json:"tokens"`
		NotOffered []string  `json:"not_offered,omitempty"`
	}{Mode: "agent", Audience: c.audience, ExpiresAt: exp, Tokens: []issued{}}
	for _, id := range req.AgentIDs {
		if notOffered[id] {
			out.NotOffered = append(out.NotOffered, id)
			continue
		}
		out.Tokens = append(out.Tokens, issued{AgentID: id, Token: c.sign("agent:"+req.PeerID+"/"+id, exp)})
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (c *fakeAgentControl) sign(sub string, exp time.Time) string {
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"iss": c.url, "sub": sub, "aud": c.audience,
		"iat": time.Now().Add(-time.Minute).Unix(), "exp": exp.Unix(),
	})
	tok.Header["kid"] = "agents"
	s, err := tok.SignedString(c.key)
	if err != nil {
		panic(err)
	}
	return s
}

func (c *fakeAgentControl) requests() [][]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.asked)
}

func (c *fakeAgentControl) set(f func(c *fakeAgentControl)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(c)
}

// testIdentity is an agentIdentity for agents, asking control, whose
// exchange makes a credential out of the token's subject that lasts as
// long as the token, and whose clock the test moves.
func testIdentity(t *testing.T, control *fakeAgentControl, agents *[]string) (i *agentIdentity, clock *time.Time) {
	t.Helper()
	priv, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := peer.IDFromPrivateKey(priv)
	var mu sync.Mutex
	i = newAgentIdentity(control.url, control.network, priv, pid.String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(*agents)
	}, func(ctx context.Context, token string) (agentCredential, error) {
		claims := jwt.MapClaims{}
		if _, err := jwt.ParseWithClaims(token, claims, func(*jwt.Token) (any, error) { return &control.key.PublicKey, nil }, jwt.WithoutClaimsValidation()); err != nil {
			return agentCredential{}, err
		}
		sub, _ := claims.GetSubject()
		if strings.Contains(sub, "/bad-") {
			return agentCredential{}, errors.New("the mesh refused this agent")
		}
		exp, _ := claims.GetExpirationTime()
		return agentCredential{token: "cred:" + sub, expires: exp.Time}, nil
	})
	now := time.Now()
	clock = &now
	i.now = func() time.Time { return *clock }
	control.set(func(c *fakeAgentControl) { c.now = i.now })
	return i, clock
}

func TestAgentIdentity(t *testing.T) {
	t.Parallel()
	control := newFakeAgentControl(t, "https://mesh.test")
	agents := []string{"b-agent", "a-agent"}
	i, clock := testIdentity(t, control, &agents)
	ctx := t.Context()

	i.renew(ctx)
	if got := control.requests(); len(got) != 1 || !slices.Equal(got[0], []string{"a-agent", "b-agent"}) {
		t.Fatalf("requests %v", got)
	}
	for _, id := range agents {
		c, ok := i.credential(id, *clock)
		if !ok || c.token != "cred:agent:"+i.peer+"/"+id {
			t.Fatalf("credential of %s: %+v %v", id, c, ok)
		}
		if !i.holds(id) {
			t.Fatalf("%s does not call as itself", id)
		}
	}
	if i.holds("other") || i.holds("") {
		t.Fatal("an agent the node does not serve calls as itself")
	}

	// Nothing is asked again until a credential ends within the renewal
	// window; then only the ones that do.
	i.renew(ctx)
	if got := control.requests(); len(got) != 1 {
		t.Fatalf("asked again early: %v", got)
	}
	agents = append(agents, "c-agent")
	i.renew(ctx)
	if got := control.requests(); len(got) != 2 || !slices.Equal(got[1], []string{"c-agent"}) {
		t.Fatalf("a new agent: %v", got)
	}
	*clock = clock.Add(11 * time.Minute)
	i.renew(ctx)
	if got := control.requests(); len(got) != 3 || len(got[2]) != 3 {
		t.Fatalf("renewal: %v", got)
	}

	// A removed agent's credential goes with it.
	agents = []string{"a-agent"}
	i.renew(ctx)
	if i.holds("b-agent") {
		t.Fatal("a removed agent kept its credential")
	}

	// A credential about to end makes no turn's token, but the agent
	// still says it calls as itself: the rules that name it stay.
	*clock = clock.Add(15*time.Minute - 45*time.Second)
	if _, ok := i.credential("a-agent", clock.Add(agentCredentialMinLife)); ok {
		t.Fatal("a credential with 45 seconds left makes a turn's tokens")
	}
	// It still covers the cancels of an ending task, which take less.
	if _, ok := i.credential("a-agent", clock.Add(sentCancelTimeout)); !ok {
		t.Fatal("a credential with 45 seconds left cancels no tasks")
	}
	if !i.holds("a-agent") {
		t.Fatal("the agent stopped saying it calls as itself while its credential is renewed")
	}
}

func TestAgentIdentityWaits(t *testing.T) {
	t.Parallel()
	control := newFakeAgentControl(t, "https://mesh.test")
	agents := []string{"a-agent", "b-agent"}
	i, clock := testIdentity(t, control, &agents)
	ctx := t.Context()

	// Until the control service answers, the agents wait: neither their
	// own credentials nor the node's.
	control.set(func(c *fakeAgentControl) { c.status = http.StatusServiceUnavailable })
	i.renew(ctx)
	if i.usesNode() || i.holds("a-agent") {
		t.Fatal("agents got a credential before the network answered")
	}
	*clock = clock.Add(agentIdentityEvery)
	control.set(func(c *fakeAgentControl) { c.status = 0; c.notOffered["b-agent"] = true })
	i.renew(ctx)
	// An agent the control service does not see yet gets none; the others
	// do.
	if !i.holds("a-agent") || i.holds("b-agent") {
		t.Fatal("an agent not offered yet held up the others")
	}
	control.set(func(c *fakeAgentControl) { c.notOffered = map[string]bool{} })
	*clock = clock.Add(agentIdentityEvery)
	i.renew(ctx)
	if !i.holds("b-agent") {
		t.Fatal("the agent did not get its credential once offered")
	}

	// Failures back off, and a success ends the wait. Meanwhile the
	// agents still say they call as themselves, also once their
	// credentials end.
	*clock = clock.Add(11 * time.Minute)
	control.set(func(c *fakeAgentControl) { c.status = http.StatusServiceUnavailable })

	before := len(control.requests())
	i.renew(ctx)
	i.renew(ctx)
	*clock = clock.Add(agentIdentityEvery)
	i.renew(ctx)
	*clock = clock.Add(agentIdentityEvery)
	i.renew(ctx)
	if got := len(control.requests()) - before; got != 2 {
		t.Fatalf("%d requests while failing; want 2 (the second waits twice as long)", got)
	}
	*clock = clock.Add(5 * time.Minute)
	if _, ok := i.credential("a-agent", *clock); ok || !i.holds("a-agent") || !i.holds("b-agent") {
		t.Fatal("a failing renewal changed what the agents say")
	}
	*clock = clock.Add(-5 * time.Minute)
	control.set(func(c *fakeAgentControl) { c.status = 0 })
	*clock = clock.Add(agentIdentityEvery)
	i.renew(ctx)
	if c, _ := i.credential("a-agent", *clock); !c.expires.After(clock.Add(10 * time.Minute)) {
		t.Fatalf("not renewed after failures: %+v", c)
	}
	// The mode holds for the run: a 404 or 501 later, even one that says
	// the network makes no agent tokens, moves nothing, and the agents
	// wait for their own credentials.
	for _, off := range []func(c *fakeAgentControl){
		func(c *fakeAgentControl) { c.status = http.StatusNotFound },
		func(c *fakeAgentControl) { c.status = http.StatusNotImplemented },
		func(c *fakeAgentControl) { c.off = true },
	} {
		*clock = clock.Add(11 * time.Minute)
		control.set(off)
		i.renew(ctx)
		if i.usesNode() || !i.holds("a-agent") {
			t.Fatal("a later answer moved the agents to the node's credential")
		}
		*clock = clock.Add(agentIdentityMaxWait)
		control.set(func(c *fakeAgentControl) { c.status, c.off = 0, false })
		i.renew(ctx)
	}
}

// Agents the network has not seen yet wait on their own, so they don't
// keep the agents after them out of a full request.
func TestAgentIdentityNotOfferedWaitAlone(t *testing.T) {
	t.Parallel()
	control := newFakeAgentControl(t, "https://mesh.test")
	var agents []string
	for k := range maxAgentTokenRequest + 1 {
		agents = append(agents, fmt.Sprintf("agent-%03d", k))
	}
	i, clock := testIdentity(t, control, &agents)
	control.set(func(c *fakeAgentControl) {
		for _, id := range agents[:maxAgentTokenRequest] {
			c.notOffered[id] = true
		}
	})
	ctx := t.Context()
	i.renew(ctx)
	*clock = clock.Add(agentIdentityEvery / 2)
	i.renew(ctx)
	last := agents[maxAgentTokenRequest]
	if !i.holds(last) {
		t.Fatalf("the agent after %d unreported ones got no credential; requests %v", maxAgentTokenRequest, len(control.requests()))
	}
}

// Agents without a credential come first, so short credentials, which are
// due again at once, don't keep the agents after them out of a request.
func TestAgentIdentityShortCredentialsWaitTheirTurn(t *testing.T) {
	t.Parallel()
	control := newFakeAgentControl(t, "https://mesh.test")
	control.set(func(c *fakeAgentControl) { c.ttl = 2 * time.Minute })
	var agents []string
	for k := range maxAgentTokenRequest + 1 {
		agents = append(agents, fmt.Sprintf("agent-%03d", k))
	}
	i, _ := testIdentity(t, control, &agents)
	ctx := t.Context()
	i.renew(ctx)
	last := agents[maxAgentTokenRequest]
	if i.holds(last) {
		t.Fatal("more agents than one request names")
	}
	i.renew(ctx)
	if got := control.requests(); !i.holds(last) || got[1][0] != last {
		t.Fatalf("the agent without a credential waited behind short ones: %v", got[1][:2])
	}
}

// A control service that says the network makes no agent tokens, as its
// first clear answer, puts the agents on the node's credential for the run:
// the node asks no more. A bare 404 or 501, as from a lost route or a
// proxy, says nothing: the agents wait.
func TestAgentIdentityNodeForTheRun(t *testing.T) {
	t.Parallel()
	control := newFakeAgentControl(t, "https://mesh.test")
	agents := []string{"a-agent"}
	i, clock := testIdentity(t, control, &agents)
	ctx := t.Context()
	for _, status := range []int{http.StatusNotFound, http.StatusNotImplemented} {
		control.set(func(c *fakeAgentControl) { c.status = status })
		i.renew(ctx)
		if i.usesNode() {
			t.Fatalf("a bare HTTP %d put the agents on the node's credential", status)
		}
		*clock = clock.Add(agentIdentityMaxWait)
	}
	control.set(func(c *fakeAgentControl) { c.status, c.off = 0, true })
	i.renew(ctx)
	if !i.usesNode() || i.holds("a-agent") {
		t.Fatal("agents not on the node's credential")
	}
	control.set(func(c *fakeAgentControl) { c.off = false })
	*clock = clock.Add(time.Hour)
	before := len(control.requests())
	i.renew(ctx)
	if len(control.requests()) != before || !i.usesNode() {
		t.Fatal("the mode changed during the run")
	}
}

// The tasks an ended task sent are cancelled once its agent has a
// credential again, if it has none when the task ends.
func TestCancelWaitsForAgentCredential(t *testing.T) {
	saved := []time.Duration{agentIdentityEvery, sentCancelRetry}
	agentIdentityEvery, sentCancelRetry = 50*time.Millisecond, 5*time.Second
	t.Cleanup(func() { agentIdentityEvery, sentCancelRetry = saved[0], saved[1] })
	n, minted, _ := fakeMintingNetwork(t)
	identity := &agentIdentity{creds: map[string]agentCredential{}, now: time.Now, decided: true}
	n.identity = identity
	done := make(chan struct{})
	go func() {
		defer close(done)
		n.cancelTasks("agentiscale-task/1/t-1", "a1", []sentTask{{target: caller.Target{PeerID: "p", Service: "helper"}, messageID: "m-1"}})
	}()
	time.Sleep(200 * time.Millisecond)
	if len(minted()) != 0 {
		t.Fatal("a cancel token without the agent's credential")
	}
	identity.mu.Lock()
	identity.creds["a1"] = agentCredential{token: "cred-1", expires: time.Now().Add(time.Minute)}
	identity.mu.Unlock()
	<-done
	if f := minted(); len(f) != 1 || f[0].Get("subject_token") != "cred-1" {
		t.Fatalf("minted %v", f)
	}
	// A node that stops stops waiting: no credential comes then.
	life, stop := context.WithCancel(t.Context())
	n.life = life
	done = make(chan struct{})
	go func() {
		defer close(done)
		n.cancelTasks("agentiscale-task/1/t-2", "a2", []sentTask{{target: caller.Target{PeerID: "p", Service: "helper"}, messageID: "m-2"}})
	}()
	time.Sleep(100 * time.Millisecond)
	stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the cancels kept waiting for a credential after the node stopped")
	}
}

// An agent whose exchange fails waits on its own; the others get theirs.
func TestAgentIdentityOneFailingAgent(t *testing.T) {
	t.Parallel()
	control := newFakeAgentControl(t, "https://mesh.test")
	agents := []string{"a-agent", "bad-agent", "c-agent"}
	i, clock := testIdentity(t, control, &agents)
	ctx := t.Context()
	// Before the network answers, no agent calls with the node's
	// credential.
	if i.usesNode() {
		t.Fatal("agents call with the node's credential before the network answered")
	}
	i.renew(ctx)
	// Nor after one agent's exchange fails, which holds back that agent
	// alone: it waits for a credential of its own.
	if !i.holds("a-agent") || !i.holds("c-agent") || i.holds("bad-agent") || i.usesNode() {
		t.Fatal("one agent's failed exchange held up the others or moved them to the node's credential")
	}
	// It is asked for again after its own wait, alone.
	*clock = clock.Add(agentIdentityEvery)
	i.renew(ctx)
	if got := control.requests(); len(got) != 2 || !slices.Equal(got[1], []string{"bad-agent"}) {
		t.Fatalf("requests %v", got)
	}
	i.renew(ctx)
	if got := control.requests(); len(got) != 2 {
		t.Fatalf("asked again before the agent's wait: %v", got)
	}
}

func TestAgentIdentityOff(t *testing.T) {
	t.Parallel()
	priv, _, _ := crypto.GenerateEd25519Key(rand.Reader)
	// A node without a control service, such as one on a mesh of its
	// owner's own, has no agent identity: its agents use its credential.
	if i := newAgentIdentity("", uuid.NewString(), priv, "p", nil, nil); i != nil {
		t.Fatal("identity without a control service")
	}
	var i *agentIdentity
	if i.holds("a") {
		t.Fatal("nil identity holds a credential")
	}
	i.run(t.Context())
}

// A turn's token is made from its agent's own credential, renewed before
// it ends from the agent's renewed credential. Without one, the turn's
// calls wait for it, also when the turn begins, and never go out with the
// node's credential. Every token made for the turn is revoked when it ends.
func TestTurnTokenFollowsAgentCredential(t *testing.T) {
	saved := []time.Duration{turnTokenRenew, agentCredentialMinLife, agentIdentityEvery}
	turnTokenRenew, agentCredentialMinLife, agentIdentityEvery = 500*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { turnTokenRenew, agentCredentialMinLife, agentIdentityEvery = saved[0], saved[1], saved[2] })

	ctx := t.Context()
	n, minted, revoked := fakeMintingNetwork(t)
	identity := &agentIdentity{creds: map[string]agentCredential{}, now: time.Now}
	set := func(token string, life time.Duration) {
		identity.mu.Lock()
		identity.creds["a1"] = agentCredential{token: token, expires: time.Now().Add(life)}
		identity.mu.Unlock()
	}
	n.identity = identity

	// No credential yet: the turn opens with no token.
	_, release, err := n.grant(ctx, "caller", "a1", "t-1", 10*time.Second, 1)
	if err != nil {
		t.Fatal(err)
	}
	turn := n.byTask["t-1"].current()
	if token, _ := turn.currentToken(); token != "" || len(minted()) != 0 {
		t.Fatalf("a turn without its agent's credential got token %q (%d minted)", token, len(minted()))
	}
	if _, err := (grantToken{}).RoundTrip(httptest.NewRequestWithContext(context.WithValue(ctx, grantTurnKey{}, turn), "GET", "http://agentiscaled/", nil)); err == nil {
		t.Fatal("a call went out without a token")
	}
	// The credential comes: the turn's calls carry a token made from it.
	set("cred-1", time.Second)
	waitFor(t, func() bool { tok, _ := turn.currentToken(); return strings.HasPrefix(tok, "token-cred-1-") })
	if f := minted()[0]; f.Get("subject_token") != "cred-1" || f.Get("seal") != "true" || !strings.Contains(f.Get("options"), "agentiscale-task/1/t-1") {
		t.Fatalf("minted from %v", f)
	}
	// The agent's credential is renewed: the turn's token follows.
	set("cred-2", 2*time.Second)
	waitFor(t, func() bool { tok, _ := turn.currentToken(); return strings.HasPrefix(tok, "token-cred-2-") })
	// No credential newer than the token: the token ends and nothing
	// takes its place, until the agent's next credential.
	waitFor(t, func() bool { _, ends := turn.currentToken(); return time.Now().After(ends) })
	for _, f := range minted() {
		if f.Get("subject_token") == "" {
			t.Fatal("a token was made from the node's credential")
		}
	}
	set("cred-3", 3*time.Second)
	waitFor(t, func() bool { tok, _ := turn.currentToken(); return strings.HasPrefix(tok, "token-cred-3-") })
	release()
	n.renewing.wait(ctx)
	if got, want := len(revoked()), len(minted()); got != want || want != 3 {
		t.Fatalf("minted %d tokens, revoked %d", want, got)
	}
}

// A turn's token follows the mode of the run: none before the network has
// answered, the node's for the whole turn on a network whose agents call
// with the node's credential, or on a node without agent identity.
func TestTurnTokenFollowsTheMode(t *testing.T) {
	ctx := t.Context()
	n, minted, _ := fakeMintingNetwork(t)
	identity := &agentIdentity{creds: map[string]agentCredential{}, now: time.Now}
	n.identity = identity
	turnOf := func(task a2a.TaskID, agent string) turnToken {
		t.Helper()
		_, release, err := n.grant(ctx, "caller", agent, task, time.Minute, 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		return n.byTask[task].current().held()
	}
	if tok := turnOf("t-1", "a1"); tok.token != "" || len(minted()) != 0 {
		t.Fatalf("a token %q before the network answered", tok.token)
	}
	identity.mu.Lock()
	identity.decide(true, errAgentIdentityOff)
	identity.mu.Unlock()
	if tok := turnOf("t-2", "a1"); !strings.HasPrefix(tok.token, "token--") || time.Until(tok.expires) < 50*time.Second {
		t.Fatalf("node token %+v", tok)
	}
	n.identity = nil
	if tok := turnOf("t-3", "a1"); !strings.HasPrefix(tok.token, "token--") || time.Until(tok.expires) < 50*time.Second {
		t.Fatalf("a node without agent identity made %+v", tok)
	}
	// An agent without an ID gets no token of the node's on a network
	// whose agents call as themselves: its turn runs without the network.
	n.identity = &agentIdentity{creds: map[string]agentCredential{}, now: time.Now, decided: true}
	if _, _, err := n.grant(ctx, "caller", "", "t-4", time.Minute, 1); !errors.Is(err, errNoAgentID) {
		t.Fatalf("an agent without an ID: %v", err)
	}
	n.renewing.wait(ctx)
}

// fakeMintingNetwork is a task network whose node makes tokens named after
// the credential they are made from ("token-<subject>-x..."), and records
// what it made and revoked.
func fakeMintingNetwork(t *testing.T) (n *taskNetwork, minted func() []url.Values, revoked func() []string) {
	t.Helper()
	n, err := serveTaskNetwork(t.Context(), "/nonexistent/node.sock", "/nonexistent/agent.sock", nil)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var made []url.Values
	var gone []string
	n.node = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_ = r.ParseForm()
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/oauth/token":
			made = append(made, r.PostForm)
			body, _ := json.Marshal(map[string]string{"access_token": "token-" + r.PostForm.Get("subject_token") + "-" + strings.Repeat("x", len(made))})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}}, nil
		case "/oauth/revoke":
			gone = append(gone, r.PostForm.Get("token"))
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(nil)), Header: http.Header{}}, nil
		}
		return nil, errors.New("unexpected " + r.URL.Path)
	})}
	return n, func() []url.Values {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(made)
		}, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(gone)
		}
}

// The service metadata says an agent calls as itself only while it does.
func TestIdentityMetadata(t *testing.T) {
	t.Parallel()
	md := agentActivity{ID: "a1", OwnIdentity: true}.serviceMetadata()
	if md[caller.IdentityMetadataKey] != caller.IdentityAgent || md[caller.AgentIDMetadataKey] != "a1" {
		t.Fatalf("metadata %v", md)
	}
	if md := (agentActivity{ID: "a1"}).serviceMetadata(); md[caller.IdentityMetadataKey] != "" {
		t.Fatalf("metadata %v", md)
	}
	// Without an ID nothing could name the agent.
	if md := (agentActivity{OwnIdentity: true}).serviceMetadata(); md[caller.IdentityMetadataKey] != "" {
		t.Fatalf("metadata %v", md)
	}
}

// An agent calls an agent of another node with a credential of its own,
// which the mesh made from the control service's token for it: the mesh's
// rules let the agent's credential through and refuse the node's. The
// agent on the other node keeps the task as the sending task's, as with
// the node's credential.
func TestAgentCallsAsItselfAcrossNodes(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("starts a mesh and two nodes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	const audience = "https://mesh.test"
	control := newFakeAgentControl(t, audience)
	// Nodes may call nothing but the mesh's own services; any agent's own
	// credential may call the helper.
	policy, err := protojson.Marshal(&api.PolicyConfig{
		Roles: []*api.PolicyRole{
			{Name: api.RoleRouter, AllowedServices: []string{"*"}, AllowedTargets: []string{"*"}},
			{Name: api.RoleNode, AllowedServices: []string{"system://*"}, AllowedPublish: []string{"*"}, AllowedTargets: []string{"*"}},
			{Name: "project", AllowedServices: []string{"a2a://helper"}, AllowedTargets: []string{"*"}},
		},
		Bindings: []*api.PolicyBinding{{Role: "project", Members: []string{"user:agent:*"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	policyFile := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(policyFile, policy, 0o600); err != nil {
		t.Fatal(err)
	}
	mesh, err := standalone.New(standalone.Options{BindAddress: "127.0.0.1:0", DataDir: t.TempDir(), PolicyFile: policyFile, WorkloadIssuer: control.url, AllowedAudiences: []string{audience}})
	if err != nil {
		t.Fatal(err)
	}
	if err := mesh.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mesh.Close()
	joinToken := filepath.Join(t.TempDir(), "join-token")
	if err := os.WriteFile(joinToken, []byte(mesh.JoinToken()), 0o600); err != nil {
		t.Fatal(err)
	}

	// B serves the helper: Codex as far as the node knows.
	runs := t.TempDir()
	helper := filepath.Join(t.TempDir(), "codex")
	script := "#!/bin/sh\ncase \"$1\" in --version) echo 'codex-cli 0.169.0'; exit 0;; login) exit 0;; esac\n" +
		"n=$(date +%s%N); printf '%s\\n' \"$@\" > " + shellQuote(runs) + "/$n.args; cat > /dev/null\n" +
		"while [ $# -gt 0 ]; do if [ \"$1\" = --output-last-message ]; then echo '{\"status\":\"done\",\"text\":\"helped\"}' > \"$2\"; fi; shift; done\n" +
		"echo '{\"type\":\"thread.started\",\"thread_id\":\"0199a7e0-0000-7000-8000-000000000001\"}'\n"
	if err := writeExecutable(helper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	codexHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(codexHome, "auth.json"), []byte(`{"OPENAI_API_KEY": "unused"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dirB := shortTempDir(t)
	cB := config{dataDir: dirB, controlPlane: mesh.PublicURL(), bootstrapTokenPath: joinToken, listen: "/ip4/127.0.0.1/tcp/0", logLevel: "info", machineName: "node-b"}
	if _, err := enrollOnly(ctx, cB); err != nil {
		t.Fatal(err)
	}
	writeSettings(t, dirB, settings{Listen: cB.listen, LogLevel: "info", Clients: "none", Foreground: true, MeshURL: mesh.PublicURL(),
		Agents: []agentConfig{{Runtime: "codex", Name: "helper", Dir: t.TempDir(), Command: helper, Env: []string{"CODEX_HOME=" + codexHome}}}})
	pB := startNode(t, dirB)
	pB.waitLog(t, "agentiscaled running", 30*time.Second)
	var info localAgentInfo
	for info.PeerID == "" {
		if resp, err := nodeclient.SocketClient(filepath.Join(dirB, localAgentSocketName)).Get("http://agentiscaled/info"); err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&info)
			resp.Body.Close()
		}
		if ctx.Err() != nil {
			t.Fatalf("node B: %s", pB.output())
		}
		time.Sleep(100 * time.Millisecond)
	}
	peerB := info.PeerID

	// A runs in the test, as the node runs its hosted agents' network.
	dirA := shortTempDir(t)
	cA := config{dataDir: dirA, controlPlane: mesh.PublicURL(), bootstrapTokenPath: joinToken, listen: "/ip4/127.0.0.1/tcp/0", logLevel: "info"}
	if _, err := enrollOnly(ctx, cA); err != nil {
		t.Fatal(err)
	}
	store, err := meshnode.NewStore(dirA)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	priv := meshnode.GetOrGenerateKey(store)
	options, err := nodeOptions(cA, store, priv)
	if err != nil {
		t.Fatal(err)
	}
	cpPub, routers, err := store.LoadMeshConfig()
	if err != nil {
		t.Fatal(err)
	}
	nodeA, err := meshnode.NewAgentMeshNode(options(cpPub, parseAddrs(routers)))
	if err != nil {
		t.Fatal(err)
	}
	if err := nodeA.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer nodeA.Teardown()
	socketA := filepath.Join(dirA, nodeclient.MeshSocketName)
	sidecar, err := meshnode.StartSidecarServer(nodeA, "", socketA, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer sidecar.Shutdown(context.Background())
	peerA := nodeA.Host.ID().String()
	// The helper is caller-1's alone. The mesh copies an agent's roles into
	// its credential when it makes it, so the rule comes first.
	policy, err = protojson.Marshal(&api.PolicyConfig{
		Roles: []*api.PolicyRole{
			{Name: api.RoleRouter, AllowedServices: []string{"*"}, AllowedTargets: []string{"*"}},
			{Name: api.RoleNode, AllowedServices: []string{"system://*"}, AllowedPublish: []string{"*"}, AllowedTargets: []string{"*"}},
			{Name: "project", AllowedServices: []string{"a2a://helper"}, AllowedTargets: []string{"*"}},
		},
		Bindings: []*api.PolicyBinding{{Role: "project", Members: []string{"user:agent:" + peerA + "/caller-1"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, mesh.PublicURL()+"/policies", bytes.NewReader(policy))
	req.Header.Set("Authorization", "Bearer "+mesh.AdminToken())
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("set the mesh policy: HTTP %d", resp.StatusCode)
	}
	// An agent the mesh's rules bind to no role gets a credential that
	// reaches nothing: the node keeps none for it, so it waits and tries
	// again alone, and its node's other agents go on as themselves.
	if _, err := exchangeAgentToken(ctx, nodeA, control.sign("agent:"+peerA+"/loner-1", time.Now().Add(10*time.Minute))); err == nil || errors.Is(err, errAgentIdentityOff) {
		t.Fatalf("an agent bound to no role: %v", err)
	}
	network := &taskNetwork{node: nodeclient.SocketClient(socketA)}
	network.identity = newAgentIdentity(control.url, control.network, priv, peerA, func() []string { return []string{"caller-1"} },
		func(ctx context.Context, token string) (agentCredential, error) {
			return exchangeAgentToken(ctx, nodeA, token)
		})
	network.identity.renew(ctx)
	if !network.identity.holds("caller-1") {
		t.Fatalf("no credential for the agent; control saw %v", control.requests())
	}

	mint := func(id, claim string) string {
		t.Helper()
		token, err := network.mintFor(ctx, id, claim, time.Now().Add(5*time.Minute), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return token.token
	}
	card := func(token string) int {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://agentiscaled/mesh/"+peerB+"/a2a/helper/.well-known/agent-card.json", nil)
		resp, err := meshTokenClient(ctx, socketA, token).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	asAgent := mint("caller-1", "agentiscale-task/1/parent")
	for card(asAgent) != http.StatusOK {
		if ctx.Err() != nil {
			t.Fatal("the agent never reached B's helper")
		}
		time.Sleep(200 * time.Millisecond)
	}
	// The node's own credential may not call the helper, and an agent
	// without a credential of its own gets no token at all.
	nodeToken, err := network.mint(ctx, "agentiscale-task/1/other", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if code := card(nodeToken); code == http.StatusOK {
		t.Fatal("the node's credential reached the helper")
	}
	if _, err := network.mintFor(ctx, "other", "agentiscale-task/1/other", time.Now().Add(time.Minute), time.Now()); !errors.Is(err, errNoAgentCredential) {
		t.Fatalf("an agent without a credential of its own: %v", err)
	}
	target := caller.Target{PeerID: peerB, Service: "helper"}
	as := &caller.Client{Mesh: meshTokenClient(ctx, socketA, asAgent), BaseURL: "http://agentiscaled", Local: meshTokenClient(ctx, filepath.Join(dirA, localAgentSocketName), asAgent)}
	_, sent, err := as.SendTool(ctx, nil, caller.SendInput{Target: target, Text: "help with x"})
	if err != nil {
		t.Fatal(err)
	}
	_, done, err := as.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: target, TaskID: sent.TaskID}, WaitSeconds: 20})
	if err != nil || done.Terminal != "completed" || done.Result != "helped" {
		t.Fatalf("the agent's task: %+v %v", done, err)
	}
	// B keeps it as the sending task's: a later token of the same task,
	// made from the same agent's renewed credential, follows it.
	later := &caller.Client{Mesh: meshTokenClient(ctx, socketA, mint("caller-1", "agentiscale-task/1/parent")), BaseURL: "http://agentiscaled"}
	if _, got, err := later.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: target, TaskID: sent.TaskID}}); err != nil || got.Terminal != "completed" {
		t.Fatalf("a later token of the task: %+v %v", got, err)
	}
}

// The agent a node run with -agent serves keeps one ID in the network over
// restarts, kept in its state directory.
func TestKeptAgentUID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	uid, err := keptAgentUID(dir, "codex")
	if err != nil || !caller.ValidAgentID(uid) {
		t.Fatalf("uid %q: %v", uid, err)
	}
	if again, err := keptAgentUID(dir, "codex"); err != nil || again != uid {
		t.Fatalf("after a restart: %q %v; want %q", again, err, uid)
	}
	if other, _ := keptAgentUID(dir, "claude"); other == uid {
		t.Fatal("two agents share an ID")
	}
	if err := os.WriteFile(filepath.Join(agentStateDir(dir, "codex"), "uid"), []byte("../x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := keptAgentUID(dir, "codex"); err == nil {
		t.Fatal("a broken ID file was taken")
	}
}
