package caller

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

const Instructions = `agentiscale: use list_local_services (type "a2a") to find agents hosted on this node; read their card with get_agent_card and call send_task with their name as service, omitting peer_id in both calls. Use discover_remote_services (type "a2a") to find agents on other nodes; inspect their current card with get_agent_card using peer_id and srv_name as service, then call send_task with the same target. Follow tasks with get_task until terminal (completed, rejected, cancelled, timeout or failed); while a task is working, its message is the agent's latest step. cancel_task stops them. A task in state input_required waits for your answer to the agent's question (its message): answer with send_task, giving the task's task_id and your answer as text, then follow the task again. Use the same target for send/get/cancel. Do not use the a2a CLI or hand-written requests. An offline remote node cannot be reached and nothing is queued.`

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
		Description: "Read the current card of an A2A agent. For a local agent use its service name and omit peer_id; for a remote agent use its discovered peer_id and service name (srv_name). Remote reads use the encrypted mesh connection. An unavailable or refused service returns an error; this does not send a task.",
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
	mcp.AddTool(server, cardTool, t.CardTool)
	mcp.AddTool(server, sendTool, t.SendTool)
	mcp.AddTool(server, getTool, t.GetTool)
	mcp.AddTool(server, cancelTool, t.CancelTool)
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

func toolResult[T any](out T, err error) (*mcp.CallToolResult, T, error) {
	if err != nil {
		var none T
		return nil, none, err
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

This machine can have nodes on several networks, each named by a context. list_contexts lists them and marks the one used when context is omitted; every other tool takes context to use another. Agents, tools, peer IDs and tasks belong to one context: pass the same context to every call about them. When you don't find the agent or tool that the person means, look in the other running contexts before you say that it isn't there.`

// ContextInput is the argument by which each of the bridge's tools picks a
// node.
type ContextInput struct {
	Context string `json:"context,omitempty" jsonschema:"The node to use, by its name from list_contexts. Omit for the default one."`
}

// ContextTask is a task as the bridge's tools return it.
type ContextTask struct {
	// Context names the node that sent the task, which every later call
	// about it needs; empty when that node has no context.
	Context string `json:"context,omitempty"`
	Task
}

// ContextRow is one of the client's nodes, as list_contexts returns it.
type ContextRow struct {
	// Name is empty for a node that -data-dir or DataDirEnv named and that
	// has no context: calls reach it by leaving context out.
	Name    string `json:"name,omitempty"`
	DataDir string `json:"data_dir"`
	// Default marks the node that calls without a context reach.
	Default bool `json:"used_when_omitted"`
	Running bool `json:"running"`
	// Problem says why a node that isn't running can't be used.
	Problem string `json:"problem,omitempty"`
}

type ContextList struct {
	Contexts []ContextRow `json:"contexts"`
}

// bridge is the owner's MCP server. Each call reaches one of the client's
// nodes: the one its context names, or else the one in dataDir, which stays
// the same while the server runs, so that a client that sends a task without
// naming a context finds it again after `agentiscale context use`.
type bridge struct {
	dataDir string
	// startBy is until when a call to dataDir's node waits for it to start.
	startBy time.Time

	mu      sync.Mutex
	clients map[string]*Client // by data directory
}

func newBridge(dataDir string, startWait time.Duration) *bridge {
	return &bridge{dataDir: dataDir, startBy: time.Now().Add(startWait), clients: map[string]*Client{}}
}

// node answers the node that contextName names, once it accepts
// connections, and the name of its context.
func (b *bridge) node(ctx context.Context, contextName string) (*Client, string, error) {
	dir, name, wait := b.dataDir, contextName, time.Duration(0)
	if contextName == "" {
		name, wait = contextOf(dir), time.Until(b.startBy)
	} else {
		var err error
		if dir, err = nodestate.ContextDataDir(contextName); err != nil {
			return nil, "", err
		}
	}
	if err := checkNode(ctx, dir, wait); err != nil {
		return nil, "", err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	client := b.clients[dir]
	if client == nil {
		client = socketClient(dir)
		b.clients[dir] = client
	}
	return client, name, nil
}

// contextOf is the name of the context for the node in dir, or "" when it
// has none or the client's settings can't be read.
func contextOf(dir string) string {
	s, err := nodestate.LoadClientSettings()
	if err != nil {
		return ""
	}
	return s.NameOf(dir)
}

func (b *bridge) listContexts(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ContextList, error) {
	s, err := nodestate.LoadClientSettings()
	if err != nil {
		return nil, ContextList{}, err
	}
	def := s.NameOf(b.dataDir)
	var list ContextList
	add := func(name, dir string) {
		row := ContextRow{Name: name, DataDir: dir, Default: name == def}
		if err := checkNode(ctx, dir, 0); err != nil {
			row.Problem = err.Error()
		} else {
			row.Running = true
		}
		list.Contexts = append(list.Contexts, row)
	}
	if def == "" {
		add("", b.dataDir)
	}
	for _, name := range s.Names() {
		c, _ := s.Context(name)
		add(name, c.DataDir)
	}
	return toolResult(list, nil)
}

// addNodeTools adds the node's own tools, each with a context argument that
// the bridge takes out before it passes the call on.
func (b *bridge) addNodeTools(server *mcp.Server) error {
	in, err := jsonschema.For[ContextInput](nil)
	if err != nil {
		return err
	}
	for _, tool := range NodeTools() {
		schema := tool.InputSchema.(*jsonschema.Schema)
		if schema.Properties == nil {
			schema.Properties = map[string]*jsonschema.Schema{}
		}
		maps.Copy(schema.Properties, in.Properties)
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
	return nil
}

func (b *bridge) callNodeTool(ctx context.Context, name string, arguments json.RawMessage) (*mcp.CallToolResult, error) {
	var in ContextInput
	var args map[string]json.RawMessage
	if len(arguments) > 0 {
		if err := errors.Join(json.Unmarshal(arguments, &args), json.Unmarshal(arguments, &in)); err != nil {
			return nil, fmt.Errorf("arguments: %w", err)
		}
		delete(args, "context")
	}
	if args == nil { // none, or a null
		args = map[string]json.RawMessage{}
	}
	client, _, err := b.node(ctx, in.Context)
	if err != nil {
		return nil, err
	}
	// A session for each call: one kept open would not outlive a restart of
	// its node.
	node, err := connectNode(ctx, client.Mesh)
	if err != nil {
		return nil, err
	}
	defer node.Close()
	return node.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
}

// addTaskTools adds the A2A task tools of AddTools with a context argument.
func (b *bridge) addTaskTools(server *mcp.Server) {
	mcp.AddTool(server, cardTool, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ContextInput
		Target
	}) (*mcp.CallToolResult, any, error) {
		client, _, err := b.node(ctx, in.Context)
		if err != nil {
			return nil, nil, err
		}
		return client.CardTool(ctx, req, in.Target)
	})
	mcp.AddTool(server, sendTool, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ContextInput
		SendInput
	}) (*mcp.CallToolResult, ContextTask, error) {
		return b.task(ctx, in.Context, func(client *Client) (*mcp.CallToolResult, Task, error) {
			return client.SendTool(ctx, req, in.SendInput)
		})
	})
	mcp.AddTool(server, getTool, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ContextInput
		GetInput
	}) (*mcp.CallToolResult, ContextTask, error) {
		return b.task(ctx, in.Context, func(client *Client) (*mcp.CallToolResult, Task, error) {
			return client.GetTool(ctx, req, in.GetInput)
		})
	})
	mcp.AddTool(server, cancelTool, func(ctx context.Context, req *mcp.CallToolRequest, in struct {
		ContextInput
		TaskInput
	}) (*mcp.CallToolResult, ContextTask, error) {
		return b.task(ctx, in.Context, func(client *Client) (*mcp.CallToolResult, Task, error) {
			return client.CancelTool(ctx, req, in.TaskInput)
		})
	})
}

// task calls a task tool on the node that contextName names.
func (b *bridge) task(ctx context.Context, contextName string, call func(*Client) (*mcp.CallToolResult, Task, error)) (*mcp.CallToolResult, ContextTask, error) {
	client, name, err := b.node(ctx, contextName)
	if err != nil {
		return nil, ContextTask{}, err
	}
	_, task, err := call(client)
	return toolResult(ContextTask{Context: name, Task: task}, err)
}

// BridgeMCP serves an MCP server on the client transport that offers every
// tool of the node's MCP server, plus the A2A task tools, on each of the
// client's nodes, until the client closes. A call that names no context
// reaches the node in dataDir. No node has to be running for it to start: a
// call to one that isn't says so.
func BridgeMCP(ctx context.Context, client mcp.Transport, dataDir string) error {
	server, err := newBridge(dataDir, nodeStartWait).server()
	if err != nil {
		return err
	}
	return ServeUntilClosed(ctx, server, client)
}

// server is the MCP server with b's tools.
func (b *bridge) server() (*mcp.Server, error) {
	server := mcp.NewServer(&mcp.Implementation{Name: "agentiscale", Version: "0.1.0"},
		&mcp.ServerOptions{Instructions: BridgeInstructions})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_contexts",
		Description: "List the agentiscale nodes this machine can use, each named by a context and joined to a network: whether it is running, and which one a call without context reaches (used_when_omitted). Pass a name as context to the other tools.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, b.listContexts)
	if err := b.addNodeTools(server); err != nil {
		return nil, err
	}
	b.addTaskTools(server)
	return server, nil
}
