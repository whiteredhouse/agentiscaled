package node

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
)

// A hosted agent calls other agents as itself, not as its node. For each
// agent it serves, the node asks the control service for a short-lived
// token that names the agent (signed with the node's key, as it asks about
// its membership), and exchanges the token at its mesh for a credential of
// the agent's own (RFC 8693 token exchange): one the mesh binds to this
// node and to that agent. A turn's token is then narrowed from the agent's
// credential instead of the node's, so the network's access rules can name
// the agent: an agent in a project reaches its project's agents, and
// another agent of the same node does not.
//
// A control service or mesh that does not make them, or a mesh whose rules
// give an agent's credential no access, leaves every agent on its node's
// credential, and the network's rules name the node. Otherwise an agent
// calls only with its own: while it has none, as when the node has just
// started or a renewal fails, its turns wait for one rather than call with
// the node's credential, which the network's rules may let reach agents
// that the agent's own may not, such as those of a project the owner made
// this node a caller of. Rules name an agent once the node says it calls as
// itself (agentIdentity.holds).
//
// Once an agent has had a credential, the node goes on saying it calls as
// itself, also while a renewal fails, until the network says it makes no
// agent credentials or the agent goes: the network's rules follow what the
// node says, and would otherwise move the agent's access back and forth
// with each failure.

// agentTokensPath is the control service's route for agent tokens.
const agentTokensPath = "/v1/agent-tokens"

var (
	// agentIdentityEvery is how often the node looks for agents whose
	// credentials are missing or end soon.
	agentIdentityEvery = 30 * time.Second
	// agentCredentialRenew is how long before its end a credential is
	// renewed; a turn's token renews its own (grantTurn.renew) this long
	// before it ends too, so a turn never waits for a credential.
	agentCredentialRenew = 5 * time.Minute
	// agentIdentityOffWait is how long the node waits to ask again after
	// the control service or the mesh said it makes no agent credentials.
	agentIdentityOffWait = 15 * time.Minute
	// agentIdentityMaxWait bounds the wait after failures.
	agentIdentityMaxWait = 15 * time.Minute
	// agentCredentialMinLife is the least time a credential must have
	// left for a turn's token to be made from it.
	agentCredentialMinLife = time.Minute
)

// maxAgentTokenRequest is the most agents one request names.
const maxAgentTokenRequest = 64

// agentCredential is an agent's own credential: a Biscuit in base64, as the
// node's token endpoint takes it as a subject token.
type agentCredential struct {
	token   string
	expires time.Time
}

// errAgentIdentityOff says that the control service or the mesh makes no
// agent credentials for this network.
var errAgentIdentityOff = errors.New("this network issues no agent credentials")

// errNoAgentCredential says that the agent has no credential of its own now
// on a network that makes them: its turns wait for one.
var errNoAgentCredential = errors.New("the agent's own credential is not ready; its network calls wait for it")

// agentIdentity keeps a credential for each agent the node serves.
type agentIdentity struct {
	control, network string
	priv             crypto.PrivKey
	peer             string
	// agents lists the IDs of the agents the node serves now.
	agents func() []string
	// exchange trades an agent token for the agent's credential at the
	// mesh.
	exchange func(ctx context.Context, token string) (agentCredential, error)
	client   *http.Client
	now      func() time.Time

	mu    sync.Mutex
	creds map[string]agentCredential
	// own are the agents that have had a credential, which say they call
	// as themselves (holds).
	own map[string]bool
	// wait is when the node may ask again, after failures or a refusal.
	wait     time.Time
	failures int
	// agentWait and agentFailures hold back an agent whose own exchange
	// failed, so that it holds up no other agent.
	agentWait     map[string]time.Time
	agentFailures map[string]int
	// off says the network makes no agent credentials, so the agents call
	// with the node's credential. Until the network has answered, it is
	// false: no agent calls with the node's credential before then.
	off bool
}

// usesNode says the agents call with the node's credential: on a node
// without agent identity, or on a network that makes no agent credentials.
func (i *agentIdentity) usesNode() bool {
	if i == nil {
		return true
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.off
}

// newAgentIdentity is nil, and so off, without a control service or a
// network to ask.
func newAgentIdentity(control, network string, priv crypto.PrivKey, peer string, agents func() []string, exchange func(context.Context, string) (agentCredential, error)) *agentIdentity {
	if control == "" || network == "" || priv == nil {
		return nil
	}
	return &agentIdentity{
		control: strings.TrimSuffix(control, "/"), network: network, priv: priv, peer: peer,
		agents: agents, exchange: exchange, client: httpClient, now: time.Now,
		creds: map[string]agentCredential{}, own: map[string]bool{},
		agentWait: map[string]time.Time{}, agentFailures: map[string]int{},
	}
}

// credential is the agent's own credential when the node holds one that
// lasts at least agentCredentialMinLife more, for a turn's token to narrow.
func (i *agentIdentity) credential(id string) (agentCredential, bool) {
	if i == nil || id == "" {
		return agentCredential{}, false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	c, ok := i.creds[id]
	if !ok || !i.now().Add(agentCredentialMinLife).Before(c.expires) {
		return agentCredential{}, false
	}
	return c, true
}

// holds says whether the agent calls as itself, which its service metadata
// says (caller.IdentityMetadataKey): from its first credential on, until
// the network makes none or the agent goes.
func (i *agentIdentity) holds(id string) bool {
	if i == nil || id == "" {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.own[id]
}

// run keeps the agents' credentials until ctx ends.
func (i *agentIdentity) run(ctx context.Context) {
	if i == nil {
		return
	}
	ticker := time.NewTicker(agentIdentityEvery)
	defer ticker.Stop()
	for {
		i.renew(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// renew gets credentials for the agents that have none or whose credential
// ends within agentCredentialRenew, unless the node must wait.
func (i *agentIdentity) renew(ctx context.Context) {
	now := i.now()
	served := i.agents()
	i.mu.Lock()
	for id := range i.creds {
		if !slices.Contains(served, id) {
			delete(i.creds, id)
		}
	}
	for id := range i.own {
		if !slices.Contains(served, id) {
			delete(i.own, id)
		}
	}
	for id := range i.agentWait {
		if !slices.Contains(served, id) {
			delete(i.agentWait, id)
			delete(i.agentFailures, id)
		}
	}
	var due []string
	for _, id := range served {
		if now.Before(i.agentWait[id]) {
			continue
		}
		if c, ok := i.creds[id]; !ok || !now.Add(agentCredentialRenew).Before(c.expires) {
			due = append(due, id)
		}
	}
	waiting := now.Before(i.wait)
	i.mu.Unlock()
	if len(due) == 0 || waiting {
		return
	}
	slices.Sort(due)
	due = due[:min(len(due), maxAgentTokenRequest)]
	tokens, notOffered, err := i.ask(ctx, due)
	got := 0
	if err == nil {
		for _, t := range tokens {
			c, xerr := i.exchange(ctx, t.Token)
			if errors.Is(xerr, errAgentIdentityOff) {
				// The mesh's answer holds for every agent.
				err = xerr
				break
			}
			i.mu.Lock()
			if xerr != nil {
				// This agent alone waits; the others go on.
				i.agentFailures[t.AgentID]++
				wait := min(agentIdentityEvery<<min(i.agentFailures[t.AgentID]-1, 8), agentIdentityMaxWait)
				i.agentWait[t.AgentID] = now.Add(wait)
				i.mu.Unlock()
				log.Printf("agent %s: exchange its token at the mesh: %v; next try in %s", t.AgentID, xerr, wait)
				continue
			}
			had := i.own[t.AgentID]
			i.creds[t.AgentID] = c
			i.own[t.AgentID] = true
			delete(i.agentWait, t.AgentID)
			delete(i.agentFailures, t.AgentID)
			i.mu.Unlock()
			got++
			if !had {
				log.Printf("agent %s calls other agents as itself until %s, and on with renewed credentials", t.AgentID, c.expires.Format(time.RFC3339))
			}
		}
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	switch {
	case errors.Is(err, errAgentIdentityOff):
		if !i.off {
			log.Printf("agents call other agents with this node's credential: %v", err)
		}
		i.off = true
		clear(i.own)
		clear(i.creds)
		i.failures = 0
		i.wait = now.Add(agentIdentityOffWait)
	case err != nil:
		i.failures++
		wait := min(agentIdentityEvery<<min(i.failures-1, 8), agentIdentityMaxWait)
		i.wait = now.Add(wait)
		log.Printf("agent credentials: %v; next try in %s", err, wait)
	default:
		i.off = false
		i.failures = 0
		i.wait = time.Time{}
		if len(notOffered) > 0 && got == 0 {
			// The network has not seen these agents yet: the node's
			// next report shows them.
			i.wait = now.Add(2 * agentIdentityEvery)
		}
	}
}

type issuedAgentToken struct {
	AgentID string `json:"agent_id"`
	Token   string `json:"token"`
}

// ask asks the control service for tokens for the agents ids names.
func (i *agentIdentity) ask(ctx context.Context, ids []string) (tokens []issuedAgentToken, notOffered []string, err error) {
	ts := i.now().UnixMilli()
	sig, err := i.priv.Sign(agentTokensPayload(i.network, i.peer, ts, ids))
	if err != nil {
		return nil, nil, err
	}
	body, _ := json.Marshal(map[string]any{
		"network_id": i.network, "peer_id": i.peer, "agent_ids": ids,
		"timestamp_ms": ts, "signature": base64.RawURLEncoding.EncodeToString(sig),
	})
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, i.control+agentTokensPath, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := i.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, nil, err
	}
	var answer struct {
		Tokens     []issuedAgentToken `json:"tokens"`
		NotOffered []string           `json:"not_offered"`
		Error      string             `json:"error"`
		Code       string             `json:"code"`
	}
	_ = json.Unmarshal(raw, &answer)
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNotFound && answer.Code == "":
		// A control service without agent tokens.
		return nil, nil, fmt.Errorf("%w: the control service makes no agent tokens", errAgentIdentityOff)
	case resp.StatusCode == http.StatusNotImplemented:
		return nil, nil, fmt.Errorf("%w: %s", errAgentIdentityOff, answer.Error)
	default:
		reason := answer.Error
		if reason == "" {
			reason = http.StatusText(resp.StatusCode)
		}
		return nil, nil, fmt.Errorf("the control service refused agent tokens: HTTP %d %s", resp.StatusCode, reason)
	}
	for _, t := range answer.Tokens {
		if !slices.Contains(ids, t.AgentID) || t.Token == "" {
			return nil, nil, fmt.Errorf("the control service answered with a token for agent %q, which the node did not ask for", t.AgentID)
		}
	}
	return answer.Tokens, answer.NotOffered, nil
}

// agentTokensPayload is what the node signs to ask for agent tokens.
func agentTokensPayload(network, peerID string, unixMs int64, ids []string) []byte {
	return fmt.Appendf(nil, "agentiscale-agent-tokens\n%s\n%s\n%d\n%s", network, peerID, unixMs, strings.Join(ids, ","))
}
