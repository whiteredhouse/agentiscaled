package caller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A hosted agent's run that may call the network's other agents gets the
// network of its turn in these variables: the turn's network endpoint on
// its node, on a loopback address, and the turn's token for it. With both
// set, the network and task commands call the network through them, with
// the turn's limits, and never through the node's socket, which acts with
// the node owner's credential.
const (
	NetworkURLEnv   = "AGENTISCALE_NETWORK_URL"
	NetworkTokenEnv = "AGENTISCALE_NETWORK_TOKEN"
)

// AgentRunEnv marks a hosted agent's run: the node starts each one with it,
// whether or not the run may call the network, and agentiscale and
// agentiscaled look for it in their own environment and in the processes
// they descend from, since a runtime may leave it out of what it starts
// (Codex's MCP servers). Found, they keep to the turn: they never serve the owner's MCP server
// (such as the one an agentiscale plugin of the owner's configuration
// starts), nor act on the node with the owner's credential. The node
// refuses its runs on its sockets as well, also where the marker is lost
// (refuseAgentRun in internal/node). Both keep a task's ordinary commands
// from acting as the owner, and are no boundary against an agent that sets
// out to with the owner's configuration;
// -owner-config=false is.
const AgentRunEnv = "AGENTISCALE_AGENT_RUN"

// agentNetwork is how the network and task commands reach the network: the
// node's socket (Client), or a hosted agent's turn (turnNetwork).
type agentNetwork interface {
	// localAgents is what the node says about itself and the agents it
	// hosts.
	localAgents(ctx context.Context) (LocalInfo, error)
	// remoteAgents lists the agents of other nodes than self, all of them,
	// or those named name.
	remoteAgents(ctx context.Context, name AgentName, self string) ([]AgentRow, error)
	Card(ctx context.Context, target Target) ([]byte, error)
	Send(ctx context.Context, target Target, text, taskID string) (Task, error)
	Watch(ctx context.Context, target Target, id a2a.TaskID, wait time.Duration, notify func(string)) (Task, error)
	Cancel(ctx context.Context, target Target, id string) (Task, error)
	Close() error
}

func (t *Client) localAgents(ctx context.Context) (LocalInfo, error) { return t.LocalInfo(ctx) }

func (t *Client) remoteAgents(ctx context.Context, name AgentName, self string) ([]AgentRow, error) {
	found, err := readDiscovery(ctx, t.Mesh, t.BaseURL, name.String())
	if err != nil {
		return nil, err
	}
	return ListedAgents(LocalInfo{PeerID: self}, "", found).Agents, nil
}

// Close closes nothing: the socket's clients hold no connection of their
// own.
func (t *Client) Close() error { return nil }

// openNetwork opens the network for a command: the hosted agent's turn
// when its variables are set, else the node with dataDir's socket.
func openNetwork(ctx context.Context, dataDir string) (agentNetwork, error) {
	endpoint, token := os.Getenv(NetworkURLEnv), os.Getenv(NetworkTokenEnv)
	if endpoint == "" && token == "" {
		if agentRun() {
			return nil, errors.New("this agent's run has no network of its own here: call other agents with the agentiscale-network MCP server's tools, where the run has them")
		}
		return openClient(ctx, dataDir)
	}
	if endpoint == "" || token == "" {
		return nil, fmt.Errorf("%s and %s go together: this run has only one of them", NetworkURLEnv, NetworkTokenEnv)
	}
	return openTurnNetwork(ctx, endpoint, token)
}

// inTurn says whether the commands run in a hosted agent's turn.
func inTurn() bool {
	return os.Getenv(NetworkURLEnv) != "" || os.Getenv(NetworkTokenEnv) != "" || agentRun()
}

// InTurn says whether agentiscale or agentiscaled runs in a hosted agent's
// turn (AgentRunEnv, NetworkURLEnv, NetworkTokenEnv, or AgentRunEnv in a
// process it descends from), whose commands must keep to the turn.
func InTurn() bool { return inTurn() }

// TurnCommand checks that args, agentiscale's arguments, are a command a
// hosted agent's turn may run: one that calls the network through the
// turn (network agent list|card, task send|wait|cancel), or version or
// help. The others act with the node owner's credential (network tool,
// skill install) or serve the node's owner tools (mcp), which a turn must
// not do even when a runtime lets it run agentiscale without asking
// (grok's allow rule). agentiscaled keeps its own commands from a turn
// (node.TurnCommand).
func TurnCommand(args []string) error {
	at := func(i int) string {
		if i < len(args) {
			return args[i]
		}
		return ""
	}
	switch {
	case at(0) == "version", at(0) == "help":
		return nil
	case at(0) == "network" && at(1) == "agent" && (at(2) == "list" || at(2) == "card"):
		return nil
	case at(0) == "task" && (at(1) == "send" || at(1) == "wait" || at(1) == "cancel"):
		return nil
	}
	command := strings.TrimSpace("agentiscale " + strings.Join(args[:min(len(args), 3)], " "))
	return fmt.Errorf("%s is not open to an agent's task: its run may use agentiscale network agent list|card and task send|wait|cancel only", command)
}

// LoopbackEndpoint checks that endpoint is a node's network endpoint for a
// run, on a loopback address, so that the run's credential never leaves
// the machine.
func LoopbackEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.Path != "/mcp" {
		return fmt.Errorf("%q is not a node's network endpoint", endpoint)
	}
	host, _, err := net.SplitHostPort(u.Host)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%q is not on a loopback address", endpoint)
	}
	return nil
}

// turnNetwork reaches the network through a hosted agent's turn: the
// node's network server for the turn, which acts with the turn's token and
// keeps its limits (the agents it may call, how deep a call may go, the
// tasks it may follow).
type turnNetwork struct {
	session *mcp.ClientSession

	mu       sync.Mutex
	notify   map[string]func(string)
	progress atomic.Int64
}

func openTurnNetwork(ctx context.Context, endpoint, token string) (*turnNetwork, error) {
	if err := LoopbackEndpoint(endpoint); err != nil {
		return nil, fmt.Errorf("%s: %w", NetworkURLEnv, err)
	}
	t := &turnNetwork{notify: map[string]func(string){}}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // The node is on this machine.
	httpClient := &http.Client{
		Transport: bearer{token: token, next: transport},
		// The token goes to the turn's endpoint only.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "agentiscale", Version: "0.1.0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			key := fmt.Sprint(req.Params.ProgressToken)
			t.mu.Lock()
			notify := t.notify[key]
			t.mu.Unlock()
			if notify != nil {
				notify(req.Params.Message)
			}
		},
	})
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: httpClient}, nil)
	if err != nil {
		return nil, fmt.Errorf("reach this run's network at %s (it works only while the run's task runs): %w", endpoint, err)
	}
	t.session = session
	return t, nil
}

func (t *turnNetwork) Close() error { return t.session.Close() }

// call calls the turn's tool name with args, and reads its answer into out
// unless out is nil, returning the answer's text. notify, when set, gets
// the agent's steps that the tool reports while it waits.
func (t *turnNetwork) call(ctx context.Context, name string, args any, out any, notify func(string)) (string, error) {
	params := &mcp.CallToolParams{Name: name, Arguments: args}
	if notify != nil {
		key := strconv.FormatInt(t.progress.Add(1), 10)
		params.SetProgressToken(key)
		t.mu.Lock()
		t.notify[key] = notify
		t.mu.Unlock()
		defer func() {
			t.mu.Lock()
			delete(t.notify, key)
			t.mu.Unlock()
		}()
	}
	res, err := t.session.CallTool(ctx, params)
	if err != nil {
		return "", err
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	if res.IsError {
		msg := strings.TrimSpace(text.String())
		if msg == "" {
			msg = name + " failed"
		}
		return "", errors.New(msg)
	}
	if out != nil {
		raw, err := json.Marshal(res.StructuredContent)
		if res.StructuredContent == nil || err != nil {
			raw = []byte(text.String())
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return "", fmt.Errorf("read the answer of %s: %w", name, err)
		}
	}
	return text.String(), nil
}

// agents lists the agents the turn may call, this node's and the others'. A
// node from before every row had a peer ID, which runs on after an upgrade
// until it restarts, leaves out its own on its agents' rows.
func (t *turnNetwork) agents(ctx context.Context) (AgentList, error) {
	var list AgentList
	if _, err := t.call(ctx, "list_agents", map[string]any{}, &list, nil); err != nil {
		return AgentList{}, err
	}
	for i := range list.Agents {
		if list.Agents[i].PeerID == "" {
			list.Agents[i].PeerID = list.PeerID
		}
	}
	return list, nil
}

func (t *turnNetwork) localAgents(ctx context.Context) (LocalInfo, error) {
	list, err := t.agents(ctx)
	if err != nil {
		return LocalInfo{}, err
	}
	info := LocalInfo{PeerID: list.PeerID}
	for _, row := range list.Agents {
		if row.PeerID != list.PeerID {
			continue
		}
		info.Services = append(info.Services, row.Service)
		if row.Draining != nil {
			if info.Draining == nil {
				info.Draining = map[AgentName]Drain{}
			}
			info.Draining[row.Service] = *row.Draining
		}
		if row.Unavailable != "" {
			if info.Unavailable == nil {
				info.Unavailable = map[AgentName]string{}
			}
			info.Unavailable[row.Service] = row.Unavailable
		}
		if row.Runtime != "" {
			if info.Runtimes == nil {
				info.Runtimes = map[AgentName]string{}
			}
			info.Runtimes[row.Service] = row.Runtime
		}
		if row.Model != nil {
			if info.Models == nil {
				info.Models = map[AgentName]string{}
			}
			info.Models[row.Service] = *row.Model
		}
		if row.Isolation != "" {
			if info.Isolations == nil {
				info.Isolations = map[AgentName]string{}
			}
			info.Isolations[row.Service] = row.Isolation
		}
	}
	return info, nil
}

func (t *turnNetwork) remoteAgents(ctx context.Context, name AgentName, self string) ([]AgentRow, error) {
	list, err := t.agents(ctx)
	if err != nil {
		return nil, err
	}
	var rows []AgentRow
	for _, row := range list.Agents {
		if row.PeerID != self && (name == "" || row.Service == name) {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func (t *turnNetwork) Card(ctx context.Context, target Target) ([]byte, error) {
	text, err := t.call(ctx, "get_agent_card", target, nil, nil)
	if err != nil {
		return nil, err
	}
	if !json.Valid([]byte(text)) {
		return nil, errors.New("the agent's card is not JSON")
	}
	return []byte(text), nil
}

func (t *turnNetwork) Send(ctx context.Context, target Target, text, taskID string) (Task, error) {
	var task Task
	_, err := t.call(ctx, "send_task", SendInput{Target: target, Text: text, TaskID: taskID}, &task, nil)
	return task, err
}

// Watch reads task id, waiting up to wait, in turns of at most what
// get_task waits, for it to end or ask a question.
func (t *turnNetwork) Watch(ctx context.Context, target Target, id a2a.TaskID, wait time.Duration, notify func(string)) (Task, error) {
	deadline := time.Now().Add(wait)
	for {
		seconds := int(min(time.Until(deadline), maxWait).Seconds())
		var task Task
		_, err := t.call(ctx, "get_task", GetInput{TaskInput: TaskInput{Target: target, TaskID: string(id)}, WaitSeconds: max(seconds, 0)}, &task, notify)
		if err != nil || task.Terminal != "" || task.State == StateName(a2a.TaskStateInputRequired) || time.Until(deadline) < time.Second {
			return task, err
		}
	}
}

func (t *turnNetwork) Cancel(ctx context.Context, target Target, id string) (Task, error) {
	var task Task
	_, err := t.call(ctx, "cancel_task", TaskInput{Target: target, TaskID: id}, &task, nil)
	return task, err
}

// bearer adds the turn's token to each request.
type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}
