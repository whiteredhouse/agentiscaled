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
// Whether a network's agents call as themselves is decided once per run of
// the node, by the control service's first clear answer, and never changes
// until the node restarts: agent tokens (the mode "agent"), or no agent
// tokens from the control service or for the network's mesh, which it says
// in a 501 of its own (agentTokensOffCode) and which puts the agents on the
// node's credential for the run, as the network's rules then name nodes.
// Until that answer, as on any other failure, such as a bare 404, or when the
// control service can't be reached, the agents wait. An exchange the mesh
// refuses, or a credential of no role, holds back that agent alone. In
// "agent" mode an agent calls only with its own credential: while it has
// none, as when a renewal fails, its turns wait for one rather than call
// with the node's credential, which the network's rules may let reach
// agents that the agent's own may not, such as those of a project the
// owner made this node a caller of.
//
// Once an agent has had a credential, the node goes on saying it calls as
// itself (agentIdentity.holds), also while a renewal fails, until the
// agent goes: the network's rules follow what
// the node says, and would otherwise move the agent's access back and
// forth with each failure.

// agentTokensPath is the control service's route for agent tokens.
const agentTokensPath = "/v1/agent-tokens"

// agentTokensOffCode is the code of the control service's 501 that says
// the network's agents call with their nodes' credentials.
const agentTokensOffCode = "agent_tokens_off"

var (
	// agentIdentityEvery is how often the node looks for agents whose
	// credentials are missing or end soon.
	agentIdentityEvery = 30 * time.Second
	// agentCredentialRenew is how long before its end a credential is
	// renewed; a turn's token renews its own (grantTurn.renew) this long
	// before it ends too, so a turn never waits for a credential.
	agentCredentialRenew = 5 * time.Minute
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

// errAgentIdentityOff says that the control service or the network's mesh
// makes no agent tokens: its agents call with the node's credential.
var errAgentIdentityOff = errors.New("this network's agents call with their node's credential")

// errNoAgentCredential says that the agent has no credential of its own now
// on a network that makes them: its turns wait for one.
var errNoAgentCredential = errors.New("the agent's own credential is not ready; its network calls wait for it")

// errNoAgentID says that an agent without an ID in the network can't get a
// credential of its own, on a network whose agents call as themselves.
var errNoAgentID = errors.New("the agent has no ID in the network, so it gets no credential of its own; restart the node to give it one")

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
	// decided says the control service has answered clearly, and node
	// what: the agents call with the node's credential for this run. Both
	// are set once and never change.
	decided, node bool
}

// usesNode says the agents call with the node's credential: on a node
// without agent identity, or on a network whose control service or mesh
// makes no agent tokens. Before the control service has answered, it is
// false, and the agents wait.
func (i *agentIdentity) usesNode() bool {
	if i == nil {
		return true
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.decided && i.node
}

// decide settles the mode for this run, unless it is settled. i.mu is
// held.
func (i *agentIdentity) decide(node bool, why error) {
	if i.decided {
		return
	}
	i.decided, i.node = true, node
	if node {
		log.Printf("agents call other agents with this node's credential until it restarts: %v", why)
	} else {
		log.Printf("agents call other agents as themselves, with credentials of their own")
	}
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
// lasts past until, for a token that ends then to narrow.
func (i *agentIdentity) credential(id string, until time.Time) (agentCredential, bool) {
	if i == nil || id == "" {
		return agentCredential{}, false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	c, ok := i.creds[id]
	if !ok || !until.Before(c.expires) {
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
	waiting := now.Before(i.wait) || i.decided && i.node
	i.mu.Unlock()
	if len(due) == 0 || waiting {
		return
	}
	// Agents without a credential first, then those whose credential
	// ends soonest: an agent that has one never keeps one without out of a
	// full request, also when every credential is short, as near the
	// node's access deadline.
	i.mu.Lock()
	slices.SortFunc(due, func(a, b string) int {
		ca, oka := i.creds[a]
		cb, okb := i.creds[b]
		switch {
		case oka != okb:
			if !oka {
				return -1
			}
			return 1
		case oka && !ca.expires.Equal(cb.expires):
			return ca.expires.Compare(cb.expires)
		}
		return strings.Compare(a, b)
	})
	i.mu.Unlock()
	due = due[:min(len(due), maxAgentTokenRequest)]
	tokens, notOffered, err := i.ask(ctx, due)
	if err == nil {
		i.mu.Lock()
		i.decide(false, nil)
		i.mu.Unlock()
		for _, t := range tokens {
			c, xerr := i.exchange(ctx, t.Token)
			i.mu.Lock()
			if xerr != nil {
				// This agent alone waits, and calls with no credential
				// meanwhile; the others go on.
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
			if !had {
				log.Printf("agent %s calls other agents as itself until %s, and on with renewed credentials", t.AgentID, c.expires.Format(time.RFC3339))
			}
		}
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if errors.Is(err, errAgentIdentityOff) && !i.decided {
		i.decide(true, err)
		return
	}
	switch {
	case err != nil:
		// Also a 501 that says the network makes no agent tokens after
		// the agents got credentials of their own, such as from a
		// control service rolled back: the mode stays, and the agents
		// wait.
		i.failures++
		wait := min(agentIdentityEvery<<min(i.failures-1, 8), agentIdentityMaxWait)
		i.wait = now.Add(wait)
		log.Printf("agent credentials: %v; next try in %s", err, wait)
	default:
		i.failures = 0
		i.wait = time.Time{}
		for _, id := range notOffered {
			// The network has not seen this agent yet, which the node's
			// next report shows; it waits on its own, so the next
			// request names the agents after it.
			i.agentFailures[id]++
			i.agentWait[id] = now.Add(min(agentIdentityEvery<<min(i.agentFailures[id]-1, 8), agentIdentityMaxWait))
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
		Mode       string             `json:"mode"`
		Tokens     []issuedAgentToken `json:"tokens"`
		NotOffered []string           `json:"not_offered"`
		Error      string             `json:"error"`
		Code       string             `json:"code"`
	}
	_ = json.Unmarshal(raw, &answer)
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNotImplemented && answer.Code == agentTokensOffCode:
		// Said, by a control service without agent tokens or for a
		// mesh that exchanges none. A bare 404 or 501, as from a lost
		// route or a proxy, says nothing: the agents wait.
		return nil, nil, fmt.Errorf("%w: %s", errAgentIdentityOff, answer.Error)
	default:
		reason := answer.Error
		if reason == "" {
			reason = http.StatusText(resp.StatusCode)
		}
		return nil, nil, fmt.Errorf("the control service refused agent tokens: HTTP %d %s", resp.StatusCode, reason)
	}
	switch answer.Mode {
	case "agent":
	default:
		return nil, nil, fmt.Errorf("the control service answered agent tokens in an unknown mode %q", answer.Mode)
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
