package caller

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/google/agentmesh/api"
	"github.com/libp2p/go-libp2p/core/peer"
)

type AgentRow struct {
	Service     AgentName `json:"service"`
	PeerID      string    `json:"peer_id"`
	Description string    `json:"description,omitempty"`
	// Draining, when set, says that the agent finishes the tasks it has
	// but takes no new ones, and why.
	Draining *Drain `json:"draining,omitempty"`
	// Unavailable, when set, says that the agent's node couldn't start it,
	// so that each task sent to it fails, and why (UnavailableText).
	Unavailable string `json:"unavailable,omitempty"`
	// Runtime is what runs the agent (codex, claude, acp), as its node
	// says; empty when the node does not say (one older than it).
	Runtime string `json:"runtime,omitempty"`
	// Model is the model the agent asks its runtime for, as its node says:
	// "" when it runs its runtime's default. Nil when the node does not say
	// (one older than it).
	Model *string `json:"model,omitempty"`
	// Isolation is the isolation level the agent's node says it runs the
	// agent at (none, os, vm); empty when the node does not say (one older
	// than it), which is not none.
	Isolation string `json:"isolation,omitempty"`
}

type AgentList struct {
	// PeerID is this node's peer ID, which its agents' rows have too; empty
	// when the node did not say.
	PeerID string     `json:"peer_id,omitempty"`
	Agents []AgentRow `json:"agents"`
}

// ListedAgents combines local services and the remote mesh catalog. Each
// (name, peer) is separately addressable, even when peers share a name.
func ListedAgents(info LocalInfo, self AgentName, providers []*api.DiscoveredProvider) AgentList {
	out := AgentList{PeerID: info.PeerID, Agents: []AgentRow{}}
	seen := make(map[Target]bool)
	add := func(row AgentRow) {
		target := Target{Service: row.Service, PeerID: row.PeerID}
		if !seen[target] {
			out.Agents = append(out.Agents, row)
			seen[target] = true
		}
	}
	for _, name := range info.Services {
		if name != self {
			row := AgentRow{Service: name, PeerID: info.PeerID, Runtime: info.Runtimes[name], Isolation: info.Isolations[name]}
			if m, ok := info.Models[name]; ok {
				row.Model = &m
			}
			if d, ok := info.Draining[name]; ok {
				row.Draining = &d
			}
			if why, ok := info.Unavailable[name]; ok {
				row.Unavailable = UnavailableText(why)
			}
			add(row)
		}
	}
	for _, p := range providers {
		id := p.GetPeerId()
		if id == info.PeerID {
			continue
		}
		if _, err := peer.Decode(id); err != nil {
			continue
		}
		// A peer's name is parsed on its own: one that breaks the rule
		// hides only itself.
		name, err := ParseAgentName(p.GetSrvName())
		if err != nil {
			continue
		}
		md := p.GetSrvMetadata()
		row := AgentRow{Service: name, PeerID: id, Description: p.GetSrvDescription(), Draining: DrainFromMetadata(md),
			Runtime: RuntimeFromMetadata(md), Isolation: IsolationFromMetadata(md)}
		if m, ok := ModelFromMetadata(md); ok {
			row.Model = &m
		}
		if why, ok := UnavailableFromMetadata(md); ok {
			row.Unavailable = why
		}
		add(row)
	}
	out.sort()
	return out
}

// sort puts the agents in the order of their names, and of those of one name
// this node's first.
func (l AgentList) sort() {
	other := func(r AgentRow) int {
		if r.PeerID == l.PeerID {
			return 0
		}
		return 1
	}
	slices.SortFunc(l.Agents, func(a, b AgentRow) int {
		return cmp.Or(cmp.Compare(a.Service, b.Service), cmp.Compare(other(a), other(b)), cmp.Compare(a.PeerID, b.PeerID))
	})
}

// The mesh rebuilds the provider list for each request in the order peers
// respond. Walking offsets across such lists can skip peers or count them
// twice. Request one complete snapshot and bound the bytes read from it.
func readDiscovery(ctx context.Context, client *http.Client, base, name string) ([]*api.DiscoveredProvider, error) {
	q := url.Values{"type": {"a2a"}, "limit": {strconv.Itoa(math.MaxInt)}}
	if name != "" {
		q.Set("name", name)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/mesh/service/discover?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	const maxBytes = 16 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBytes {
		return nil, errors.New("agent discovery exceeds 16 MiB")
	}
	var providers []*api.DiscoveredProvider
	if err := json.Unmarshal(body, &providers); err != nil {
		return nil, err
	}
	return providers, nil
}

// Discover lists the A2A agents of the network that the node API at base
// knows, named name ("" for all), as one snapshot.
func Discover(ctx context.Context, client *http.Client, base, name string) ([]*api.DiscoveredProvider, error) {
	return readDiscovery(ctx, client, base, name)
}
