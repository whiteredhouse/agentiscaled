package caller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// meshInfoTool is the node's MCP tool that says its peer ID.
const meshInfoTool = "get_mesh_info"

// nodeInfoTimeout bounds how long a node may take to say its peer ID before
// the others are used without it.
const nodeInfoTimeout = 5 * time.Second

// clientNodes are the nodes the MCP bridge uses: the default one, in dataDir,
// and those of the client's contexts, which are read for each call, so that a
// node that `up` adds is used at once. The default stays the same while the
// bridge runs, whatever `agentiscale context use` does.
//
// A call names a peer and a service there, not a node. Peer IDs are unique
// across networks, so a node that reaches that service is one to call it
// through. That is asked for each call and not remembered: two nodes on one
// network can be allowed different services of a peer, and access changes.
// Only the node that sent a task is remembered, since no other is shown it.
type clientNodes struct {
	dataDir string
	// only leaves out every other node than the default one.
	only bool
	// startBy is until when a call waits for the default node to start.
	startBy time.Time

	mu      sync.Mutex
	clients map[string]*Client // by data directory
	tasks   map[taskKey]string // the data directory that sent a task
}

// taskKey tells tasks apart by the agent they were sent to, as the call named
// it: each agent chooses its tasks' IDs, so two can give the same one.
type taskKey struct {
	Target
	id string
}

func newClientNodes(dataDir string, only bool, startWait time.Duration) *clientNodes {
	return &clientNodes{dataDir: dataDir, only: only, startBy: time.Now().Add(startWait),
		clients: map[string]*Client{}, tasks: map[taskKey]string{}}
}

// clientNode is a running node.
type clientNode struct {
	// name is its context's name, or its directory when it has none.
	name   string
	dir    string
	client *Client
	// peerID is set when the client has several nodes.
	peerID string
}

// foundNodes are the client's nodes as one call finds them.
type foundNodes struct {
	// running has the default node first, if it runs, and at least one.
	running []*clientNode
	// stopped says of each other node, by its context, why it can't be used.
	stopped []string
	// defaultProblem is why the default node can't be used, if it can't.
	defaultProblem error
}

func (f *foundNodes) several() bool { return len(f.running)+len(f.stopped) > 1 }

// find looks for the nodes that run. When none does, it waits for the
// default one until startBy, and then fails with why that one doesn't.
func (c *clientNodes) find(ctx context.Context) (*foundNodes, error) {
	found, err := c.look(ctx)
	if err != nil || len(found.running) > 0 {
		return found, err
	}
	if err := checkNode(ctx, c.dataDir, time.Until(c.startBy)); err != nil {
		if len(found.stopped) > 1 {
			return nil, errors.New("none of your nodes can be used:\n" + strings.Join(found.stopped, "\n"))
		}
		return nil, err
	}
	if found, err = c.look(ctx); err == nil && len(found.running) == 0 {
		err = found.defaultProblem
	}
	return found, err
}

func (c *clientNodes) look(ctx context.Context) (*foundNodes, error) {
	// The default node needs no context, so that one named by -data-dir works
	// without the client's settings.
	s, err := nodestate.LoadClientSettings()
	if err != nil {
		s = nodestate.ClientSettings{}
	}
	def := &clientNode{name: s.NameOf(c.dataDir), dir: c.dataDir}
	nodes := []*clientNode{def}
	for _, name := range s.Names() {
		if c.only || name == def.name {
			continue
		}
		// A context whose directory is gone has no node any more. The one
		// named "default" is always there: until it is saved, only a socket
		// shows that it ever had a node.
		saved, _ := s.Context(name)
		sign := saved.DataDir
		if _, ok := s.Contexts[name]; !ok {
			sign = filepath.Join(sign, nodeclient.MeshSocketName)
		}
		if _, err := os.Stat(sign); err != nil {
			continue
		}
		nodes = append(nodes, &clientNode{name: name, dir: saved.DataDir})
	}
	if def.name == "" {
		def.name = c.dataDir
	}
	problems := make([]error, len(nodes))
	var wg sync.WaitGroup
	for i, n := range nodes {
		n.client = c.client(n.dir)
		wg.Go(func() {
			if problems[i] = checkNode(ctx, n.dir, 0); problems[i] == nil && len(nodes) > 1 {
				n.peerID, problems[i] = n.askPeerID(ctx)
			}
		})
	}
	wg.Wait()
	found := &foundNodes{defaultProblem: problems[0]}
	for i, n := range nodes {
		if problems[i] != nil {
			found.stopped = append(found.stopped, fmt.Sprintf("context %s: %v", n.name, problems[i]))
		} else {
			found.running = append(found.running, n)
		}
	}
	return found, nil
}

func (c *clientNodes) client(dir string) *Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	client := c.clients[dir]
	if client == nil {
		client = socketClient(dir)
		c.clients[dir] = client
	}
	return client
}

// sent records that n sent the task to target.
func (c *clientNodes) sent(target Target, taskID string, n *clientNode) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tasks[taskKey{target, taskID}] = n.dir
}

// sender is the running node known to have sent the task to target, or nil.
func (c *clientNodes) sender(found *foundNodes, target Target, taskID string) *clientNode {
	c.mu.Lock()
	dir, known := c.tasks[taskKey{target, taskID}]
	c.mu.Unlock()
	if known {
		for _, n := range found.running {
			if n.dir == dir {
				return n
			}
		}
	}
	return nil
}

// remoteNode is the node to call a service of a peer through: the first for
// which probe, a read of that service, succeeds.
func (c *clientNodes) remoteNode(ctx context.Context, found *foundNodes, probe func(context.Context, *clientNode) error) (*clientNode, error) {
	if !found.several() {
		return found.running[0], nil
	}
	n, err := firstNode(ctx, found.running, probe)
	if err == nil {
		return n, nil
	}
	if !errors.Is(err, a2a.ErrTaskNotFound) && len(found.running) > 1 {
		var names []string
		for _, n := range found.running {
			names = append(names, n.name)
		}
		err = fmt.Errorf("none of your running nodes (%s) reaches it: %w", strings.Join(names, ", "), err)
	}
	if len(found.stopped) > 0 {
		err = fmt.Errorf("%w\nIt may be on a network whose node can't be used now:\n%s", err, strings.Join(found.stopped, "\n"))
	}
	return nil, err
}

// agentNode is the node to call the agent target through. A call about a task
// goes through the node that sent it.
func (c *clientNodes) agentNode(ctx context.Context, found *foundNodes, target Target, taskID string) (*clientNode, error) {
	if !found.several() {
		return found.running[0], nil
	}
	if taskID != "" {
		if n := c.sender(found, target, taskID); n != nil {
			return n, nil
		}
		// Such as after a restart of the client.
		knows := func(ctx context.Context, n *clientNode) error {
			_, err := n.client.Watch(ctx, target, a2a.TaskID(taskID), 0, nil)
			return err
		}
		if target.PeerID != "" {
			n, err := c.remoteNode(ctx, found, knows)
			if err == nil {
				c.sent(target, taskID, n)
			}
			return n, err
		}
		if n := onlyNode(ctx, found.running, knows); n != nil {
			c.sent(target, taskID, n)
			return n, nil
		}
	}
	if target.PeerID == "" {
		return c.localAgent(ctx, found, target.Service)
	}
	// The agent's own node comes before another on its network, which would
	// call it as any other peer does.
	for _, n := range found.running {
		if n.peerID == target.PeerID {
			return n, nil
		}
	}
	return c.remoteNode(ctx, found, func(ctx context.Context, n *clientNode) error {
		_, err := n.client.Card(ctx, target)
		return err
	})
}

// earlierWait is how long a node that reaches a service waits for the ones
// before it to say whether they do. One that can't usually says so at once.
const earlierWait = time.Second

// firstNode is the first of nodes, in their order, for which probe succeeds,
// so that two nodes that reach the same service are not used by turns. When none does,
// the error is the one that says most: that an agent doesn't know the task,
// or else the first node's.
func firstNode(ctx context.Context, nodes []*clientNode, probe func(context.Context, *clientNode) error) (*clientNode, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		i   int
		err error
	}
	answers := make(chan answer, len(nodes))
	for i, n := range nodes {
		go func() { answers <- answer{i, probe(ctx, n)} }()
	}
	errs := make([]error, len(nodes))
	answered := make([]bool, len(nodes))
	best := len(nodes)
	var waited <-chan time.Time
	for slices.Contains(answered[:best], false) {
		select {
		case a := <-answers:
			answered[a.i], errs[a.i] = true, a.err
			if a.err == nil && a.i < best {
				best = a.i
				if waited == nil {
					waited = time.After(earlierWait)
				}
			}
		case <-waited:
			return nodes[best], nil
		}
	}
	if best < len(nodes) {
		return nodes[best], nil
	}
	for _, err := range errs {
		if errors.Is(err, a2a.ErrTaskNotFound) {
			return nil, err
		}
	}
	return nil, errs[0]
}

// onlyNode is the one of nodes for which probe succeeds, or nil when none or
// several do.
func onlyNode(ctx context.Context, nodes []*clientNode, probe func(context.Context, *clientNode) error) *clientNode {
	errs := make([]error, len(nodes))
	var wg sync.WaitGroup
	for i, n := range nodes {
		wg.Go(func() { errs[i] = probe(ctx, n) })
	}
	wg.Wait()
	var only *clientNode
	for i, n := range nodes {
		if errs[i] == nil {
			if only != nil {
				return nil
			}
			only = n
		}
	}
	return only
}

// localAgent is the node for a call that names an agent without a peer ID:
// the one node that hosts it. Agents of one name on several nodes are not
// guessed between, nor is another node's taken for one of the default node
// while that doesn't run.
func (c *clientNodes) localAgent(ctx context.Context, found *foundNodes, name AgentName) (*clientNode, error) {
	var hosts []*clientNode
	var where []string
	for _, n := range found.running {
		// A node without agents has no socket for them.
		if info, err := n.client.LocalInfo(ctx); err == nil {
			for _, s := range info.Services {
				if s == name {
					hosts = append(hosts, n)
					where = append(where, fmt.Sprintf("peer_id %s (context %s)", n.peerID, n.name))
				}
			}
		}
	}
	switch {
	case found.defaultProblem != nil && len(hosts) > 0:
		return nil, fmt.Errorf("%w\nTo call the agent %s of another node, pass its %s", found.defaultProblem, name, strings.Join(where, " or "))
	case found.defaultProblem != nil:
		return nil, found.defaultProblem
	case len(hosts) > 1:
		return nil, fmt.Errorf("several of your nodes host an agent %s: pass %s", name, strings.Join(where, " or "))
	case len(hosts) == 1:
		return hosts[0], nil
	}
	return found.running[0], nil
}

// askPeerID asks the node for its peer ID, which it answers once it is
// connected.
func (n *clientNode) askPeerID(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, nodeInfoTimeout)
	defer cancel()
	res, err := n.callTool(ctx, meshInfoTool, nil)
	if err != nil {
		return "", err
	}
	var info struct {
		PeerID string `json:"peer_id"`
	}
	if err := json.Unmarshal([]byte(resultText(res)), &info); err != nil || info.PeerID == "" {
		return "", errors.New("the node did not say its peer ID")
	}
	return info.PeerID, nil
}

// callToolRaw calls a tool of the node's MCP server. It opens a session for
// each call: one kept open would not outlive a restart of the node.
func (n *clientNode) callToolRaw(ctx context.Context, name string, args any) (*mcp.CallToolResult, error) {
	session, err := connectNode(ctx, n.client.Mesh)
	if err != nil {
		return nil, err
	}
	defer session.Close()
	if args == nil {
		args = map[string]any{}
	}
	return session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
}

// callTool is callToolRaw with a result that the tool marks as an error as
// the error.
func (n *clientNode) callTool(ctx context.Context, name string, args any) (*mcp.CallToolResult, error) {
	res, err := n.callToolRaw(ctx, name, args)
	if err == nil && res.IsError {
		err = errors.New(resultText(res))
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}
