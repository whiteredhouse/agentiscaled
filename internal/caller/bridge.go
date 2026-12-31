package caller

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const Instructions = `agentiscale: use list_local_services (type "a2a") to find agents hosted on this machine, and discover_remote_services (type "a2a") to find agents on other nodes. Read an agent's current card with get_agent_card, giving the row's peer_id and, as service, its name (srv_name for an agent on another node), then call send_task with the same target. Follow tasks with get_task until terminal (completed, rejected, cancelled, timeout or failed); while a task is working, its message is the agent's latest step. cancel_task stops them. A task in state input_required waits for your answer to the agent's question (its message): answer with send_task, giving the task's task_id and your answer as text, then follow the task again. Use the same target for send/get/cancel. Do not use the a2a CLI or hand-written requests. An offline remote node cannot be reached and nothing is queued.`

// maxWait bounds how long get_task holds one tool call, below the timeouts
// MCP clients put on a call.
const maxWait = 50 * time.Second

type SendInput struct {
	Target
	Text string `json:"text" jsonschema:"the request for the agent: what you want it to do; or, with task_id, your answer to its question"`
	// TaskID answers the question of a task in state input_required.
	TaskID string `json:"task_id,omitempty" jsonschema:"only to answer the question of a task in state input_required: that task's ID. Omit to send a new task."`
}

type TaskInput struct {
	Target
	TaskID string `json:"task_id" jsonschema:"the task ID send_task returned"`
}

type GetInput struct {
	TaskInput
	WaitSeconds int `json:"wait_seconds,omitempty" jsonschema:"wait up to this many seconds (at most 50) for the task to end or ask a question; 0 answers at once"`
}

// The A2A task tools' definitions, which a run's network server (AddTools)
// and the owner's bridge (bridge.addTaskTools) share.
var (
	cardTool = &mcp.Tool{
		Name:        "get_agent_card",
		Description: "Read the current card of an A2A agent. Give the peer_id of the agent's row and its service name (srv_name for an agent on another node). Remote reads use the encrypted mesh connection. An unavailable or refused service returns an error; this does not send a task.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}
	sendTool = &mcp.Tool{
		Name:        "send_task",
		Description: "Send one task to an A2A agent on this node or another node of your agentiscale network, or with task_id answer the question of a task in state input_required. Remote calls use the network's end-to-end encrypted connection. Returns at once with the task ID and state; follow it with get_task.",
	}
	getTool = &mcp.Tool{
		Name:        "get_task",
		Description: "Get the state and result of a task sent with send_task, optionally waiting for it to end or to ask you a question (state input_required, the question in message). While the task is working, message is the agent's latest step, such as the program it runs or the file it edits. Once it ends or asks, usage says what it took: its time, and its tokens and estimated cost when the agent's runtime reports them.",
	}
	cancelTool = &mcp.Tool{
		Name:        "cancel_task",
		Description: "Cancel a task sent with send_task. The answer says whether the agent had already started on it.",
	}
)

// AddTools adds the A2A task tools to server, each acting through t.
func AddTools(server *mcp.Server, t *Client) {
	addTaskTool(server, cardTool, t.CardTool)
	addTaskTool(server, sendTool, t.SendTool)
	addTaskTool(server, getTool, t.GetTool)
	addTaskTool(server, cancelTool, t.CancelTool)
}

// addTaskTool adds a tool whose input has a Target, and refuses a call with
// an empty peer_id as it does one without: each call names its agent's node.
func addTaskTool[In, Out any](server *mcp.Server, tool *mcp.Tool, handler mcp.ToolHandlerFor[In, Out]) {
	schema, err := jsonschema.For[In](nil)
	if err != nil {
		panic(fmt.Sprintf("input of %s: %v", tool.Name, err))
	}
	schema.Properties["peer_id"].MinLength = jsonschema.Ptr(1)
	t := *tool
	t.InputSchema = schema
	mcp.AddTool(server, &t, handler)
}

func (t *Client) CardTool(ctx context.Context, _ *mcp.CallToolRequest, target Target) (*mcp.CallToolResult, any, error) {
	data, err := t.Card(ctx, target)
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}, nil, nil
}

func (t *Client) SendTool(ctx context.Context, _ *mcp.CallToolRequest, in SendInput) (*mcp.CallToolResult, Task, error) {
	return toolResult(t.Send(ctx, in.Target, in.Text, in.TaskID))
}

func (t *Client) CancelTool(ctx context.Context, _ *mcp.CallToolRequest, in TaskInput) (*mcp.CallToolResult, Task, error) {
	return toolResult(t.Cancel(ctx, in.Target, in.TaskID))
}

// get reads a task, waiting as asked. While it waits, each new step of
// the agent goes to the client as a progress notification, for clients that
// asked for them (a progress token) and show them.
func (t *Client) GetTool(ctx context.Context, req *mcp.CallToolRequest, in GetInput) (*mcp.CallToolResult, Task, error) {
	var notify func(string)
	if req != nil && req.Session != nil && req.Params != nil {
		if token := req.Params.GetProgressToken(); token != nil {
			n := 0
			notify = func(step string) {
				n++
				_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{ProgressToken: token, Progress: float64(n), Message: step})
			}
		}
	}
	wait := min(time.Duration(max(in.WaitSeconds, 0))*time.Second, maxWait)
	return toolResult(t.Watch(ctx, in.Target, a2a.TaskID(in.TaskID), wait, notify))
}

func toolResult(out Task, err error) (*mcp.CallToolResult, Task, error) {
	if err != nil {
		return nil, Task{}, err
	}
	b, _ := json.MarshalIndent(out, "", "  ")
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, out, nil
}

// nodeToolsJSON defines the node's own MCP tools as the bridge offers them:
// with the input schemas the node serves, and descriptions that are shorter
// than some of the node's. The bridge knows them without asking a node, so
// that it offers the same tools whichever of the client's nodes are running.
// TestSingleNodeTasksSurviveRestartAndReset fails when they differ from the
// tools of the agentmesh version in go.mod.
//
//go:embed nodetools.json
var nodeToolsJSON []byte

// NodeTools are the node's own MCP tools as nodeToolsJSON defines them.
func NodeTools() []*mcp.Tool {
	var defs []struct {
		Name        string             `json:"name"`
		Description string             `json:"description"`
		InputSchema *jsonschema.Schema `json:"inputSchema"`
	}
	if err := json.Unmarshal(nodeToolsJSON, &defs); err != nil {
		panic(fmt.Sprintf("nodetools.json: %v", err))
	}
	var tools []*mcp.Tool
	for _, d := range defs {
		tools = append(tools, &mcp.Tool{Name: d.Name, Description: d.Description, InputSchema: d.InputSchema})
	}
	return tools
}

// BridgeInstructions are the bridge's server instructions. They replace the
// node's own, which also cover the node's HTTP API, its tokens and its
// diagnostics, none of which a client of this server uses.
const BridgeInstructions = Instructions + `

MCP tools that services on other nodes offer: find them with find_remote_tools, read one's input schema with describe_remote_tool, then call it with call_remote_tool, giving its peer_id, its namespaced tool_name (mcp://service/tool) and arguments matching that schema. get_mesh_info reports this node's connection to the network.

This machine can have nodes on several networks. Then each list covers all of them that are running, and context names the node that a row was found through. The peer_id you pass picks the network. When the person names a network, use the rows of that context; when agents of the same name are on several and nothing says which one they mean, ask.`

// bridge is the owner's MCP server. It covers all of the client's nodes
// (clientNodes): lists join what each running node answers, and a call goes
// to a node that reaches what it names.
type bridge struct {
	nodes *clientNodes
}

// listTools are the node's tools that list what a node knows, by whether
// each row is of the node itself. A bridge with several nodes joins their
// answers.
var listTools = map[string]struct {
	local bool
	// key names the fields that tell a row found through two nodes, as when
	// both are on one network.
	key []string
}{
	"list_local_services":      {local: true},
	"discover_remote_services": {key: []string{"peer_id", "srv_name"}},
	findRemoteTools:            {key: []string{"peer_id", "tool_name"}},
	meshInfoTool:               {local: true},
}

// addNodeTools adds the node's own tools.
func (b *bridge) addNodeTools(server *mcp.Server) {
	for _, tool := range NodeTools() {
		server.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			res, err := b.callNodeTool(ctx, tool.Name, req.Params.Arguments)
			if err != nil {
				// The model reads a tool's error, such as a node that
				// isn't running, but not always a protocol error.
				res = &mcp.CallToolResult{}
				res.SetError(err)
			}
			return res, nil
		})
	}
}

func (b *bridge) callNodeTool(ctx context.Context, name string, args json.RawMessage) (*mcp.CallToolResult, error) {
	var in struct {
		PeerID   string `json:"peer_id"`
		ToolName string `json:"tool_name"`
	}
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage("{}")
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, fmt.Errorf("arguments: %w", err)
	}
	found, err := b.nodes.find(ctx)
	if err != nil {
		return nil, err
	}
	if _, list := listTools[name]; list {
		return b.list(ctx, found, name, args, in.PeerID != "")
	}
	node, err := b.nodes.remoteNode(ctx, found, func(ctx context.Context, n *clientNode) error {
		_, err := n.callTool(ctx, describeRemoteTool, map[string]any{"peer_id": in.PeerID, "tool_name": in.ToolName})
		return err
	})
	if err != nil {
		return nil, err
	}
	return node.callToolRaw(ctx, name, args)
}

// list answers the list tool name with the rows of the running nodes. The
// rows of a node itself get its peer_id, which a call to one of its agents
// names. When the client has several nodes, each row also gets the context it
// was found through, and a node that isn't running or fails is named after
// the rows, except that with onePeer, when args ask for one peer's rows, most
// nodes fail to reach it.
func (b *bridge) list(ctx context.Context, found *foundNodes, name string, args json.RawMessage, onePeer bool) (*mcp.CallToolResult, error) {
	tool := listTools[name]
	if !found.several() {
		n := found.running[0]
		if !tool.local || name == meshInfoTool {
			return n.callToolRaw(ctx, name, args)
		}
		var err error
		if n.peerID, err = n.askPeerID(ctx); err != nil {
			return nil, err
		}
	}
	answers := make([]*mcp.CallToolResult, len(found.running))
	errs := make([]error, len(found.running))
	var wg sync.WaitGroup
	for i, n := range found.running {
		wg.Go(func() { answers[i], errs[i] = n.callTool(ctx, name, args) })
	}
	wg.Wait()
	rows := []map[string]json.RawMessage{}
	seen := map[string]bool{}
	var more []mcp.Content
	var failed []string
	for i, n := range found.running {
		var got []map[string]json.RawMessage
		if errs[i] == nil {
			got, errs[i] = readRows(answers[i])
		}
		if errs[i] != nil {
			failed = append(failed, fmt.Sprintf("context %s: %v", n.name, errs[i]))
			continue
		}
		for _, row := range got {
			if tool.key != nil {
				var id string
				for _, k := range tool.key {
					id += string(row[k]) + " "
				}
				if seen[id] {
					continue
				}
				seen[id] = true
			}
			if found.several() {
				row["context"], _ = json.Marshal(n.name)
			}
			if tool.local {
				row["peer_id"], _ = json.Marshal(n.peerID)
			}
			rows = append(rows, row)
		}
		// What a node says beside its rows, such as how to call an
		// inference service, is the same for all.
		if len(more) == 0 && len(got) > 0 {
			more = answers[i].Content[1:]
		}
	}
	if !found.several() && errs[0] != nil {
		return nil, errs[0]
	}
	if len(failed) == len(found.running) {
		return nil, errors.New(strings.Join(append(failed, found.stopped...), "\n"))
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return nil, err
	}
	content := append([]mcp.Content{&mcp.TextContent{Text: string(data)}}, more...)
	missing := append(failed, found.stopped...)
	if len(missing) > 0 && !(onePeer && len(rows) > 0) {
		content = append(content, &mcp.TextContent{Text: "Not included:\n" + strings.Join(missing, "\n")})
	}
	return &mcp.CallToolResult{Content: content}, nil
}

// readRows reads a node's answer to a list tool: a JSON array, or the one
// object of get_mesh_info.
func readRows(res *mcp.CallToolResult) ([]map[string]json.RawMessage, error) {
	var text string
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*mcp.TextContent); ok {
			text = tc.Text
		}
	}
	var rows []map[string]json.RawMessage
	if strings.HasPrefix(text, "{") {
		text = "[" + text + "]"
	}
	if err := json.Unmarshal([]byte(text), &rows); err != nil {
		return nil, fmt.Errorf("read the node's answer: %w", err)
	}
	return rows, nil
}

// addTaskTools adds the A2A task tools of AddTools, each acting through the
// node that reaches its agent.
func (b *bridge) addTaskTools(server *mcp.Server) {
	addTaskTool(server, cardTool, func(ctx context.Context, req *mcp.CallToolRequest, in Target) (*mcp.CallToolResult, any, error) {
		n, err := b.agentNode(ctx, in, "")
		if err != nil {
			return nil, nil, err
		}
		return n.client.CardTool(ctx, req, in)
	})
	addTaskTool(server, sendTool, func(ctx context.Context, req *mcp.CallToolRequest, in SendInput) (*mcp.CallToolResult, Task, error) {
		n, err := b.agentNode(ctx, in.Target, in.TaskID)
		if err != nil {
			return nil, Task{}, err
		}
		res, task, err := n.client.SendTool(ctx, req, in)
		if err == nil {
			b.nodes.sent(in.Target, task.TaskID, n)
		}
		return res, task, err
	})
	addTaskTool(server, getTool, func(ctx context.Context, req *mcp.CallToolRequest, in GetInput) (*mcp.CallToolResult, Task, error) {
		n, err := b.agentNode(ctx, in.Target, in.TaskID)
		if err != nil {
			return nil, Task{}, err
		}
		return n.client.GetTool(ctx, req, in)
	})
	addTaskTool(server, cancelTool, func(ctx context.Context, req *mcp.CallToolRequest, in TaskInput) (*mcp.CallToolResult, Task, error) {
		n, err := b.agentNode(ctx, in.Target, in.TaskID)
		if err != nil {
			return nil, Task{}, err
		}
		return n.client.CancelTool(ctx, req, in)
	})
}

// agentNode is the node to reach the agent target through, or, with a
// taskID, the one that sent that task to it.
func (b *bridge) agentNode(ctx context.Context, target Target, taskID string) (*clientNode, error) {
	found, err := b.nodes.find(ctx)
	if err != nil {
		return nil, err
	}
	return b.nodes.agentNode(ctx, found, target, taskID)
}

// BridgeMCP serves an MCP server on the client transport that offers the
// tools of the node's MCP server, plus the A2A task tools, until the client
// closes: over all of the client's nodes, the one in dataDir first, or over
// that one only. No node has to be running for it to start: a call to one
// that isn't says so.
func BridgeMCP(ctx context.Context, client mcp.Transport, dataDir string, only bool) error {
	return ServeUntilClosed(ctx, newBridge(dataDir, only, nodeStartWait).server(), client)
}

// newBridge is the bridge of a client whose default node is in dataDir. For
// startWait from now, its calls wait for a node to start when none runs.
func newBridge(dataDir string, only bool, startWait time.Duration) *bridge {
	return &bridge{nodes: newClientNodes(dataDir, only, startWait)}
}

// server is the MCP server with b's tools.
func (b *bridge) server() *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "agentiscale", Version: "0.1.0"},
		&mcp.ServerOptions{Instructions: BridgeInstructions})
	b.addNodeTools(server)
	b.addTaskTools(server)
	return server
}
