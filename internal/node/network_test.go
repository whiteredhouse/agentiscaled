package node

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/agentmesh/api"
	meshnode "github.com/google/agentmesh/export/node"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/multiformats/go-multiaddr"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
)

// A hosted Claude Code run gets the network as an MCP server whose
// configuration, token included, is in an owner-only file that is gone when
// the run ends, and may use its tools. The token is the run's own, revoked
// when the run ends, not the task's.
func TestClaudeRuntimeNetwork(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	command, record := fakeClaude(t, dir, fakeOutput{Out: claudeTurn("done", false)})
	for _, policy := range []agentPolicy{{}, {OwnerConfig: true}} {
		access, revoked := runBearerAccess("http://127.0.0.1:1234/mcp", "task-token", "run-token")
		rt := &claudeRuntime{command: command, config: filepath.Join(dir, "cfg"), policy: policy}
		if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Network: access}); err != nil {
			t.Fatal(err)
		}
		if !*revoked {
			t.Error("the run's token outlived the run")
		}
		args := " " + strings.ReplaceAll(readRecord(t, record+".args"), "\n", " ")
		if !strings.Contains(args, " --allowedTools mcp__agentiscale-network ") || strings.Contains(args, "task-token") || strings.Contains(args, "run-token") {
			t.Errorf("claude arguments %q", args)
		}
		var config struct {
			MCPServers map[string]struct {
				Type, URL string
				Headers   map[string]string
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(readRecord(t, record+".mcp")), &config); err != nil {
			t.Fatal(err)
		}
		server := config.MCPServers[networkServerName]
		if len(config.MCPServers) != 1 || server.Type != "http" || server.URL != access.URL || server.Headers["Authorization"] != "Bearer run-token" {
			t.Errorf("MCP configuration %+v", config)
		}
		if mode := readRecord(t, record+".mode"); !strings.HasPrefix(mode, "-rw-------") {
			t.Errorf("MCP configuration file mode %q", mode)
		}
		if path := strings.TrimSpace(readRecord(t, record+".path")); strings.HasPrefix(path, dir) {
			t.Errorf("MCP configuration %s is in the agent's directory", path)
		} else if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("MCP configuration %s left after the run: %v", path, err)
		}
	}

	// Without the network, no MCP configuration.
	rt := &claudeRuntime{command: command, config: filepath.Join(dir, "cfg")}
	if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if args := readRecord(t, record+".args"); strings.Contains(args, "--mcp-config") || strings.Contains(args, "--allowedTools") {
		t.Errorf("claude arguments without the network %q", args)
	}
}

// A hosted Codex run gets the network as an MCP server whose token is only in
// Codex's environment, never on its command line. The token is the run's
// own, revoked when the run ends, not the task's.
func TestCodexRuntimeNetwork(t *testing.T) {
	dir := t.TempDir()
	command, record := fakeCodex(t, dir, fakeOutput{Out: codexThreadStarted, Final: "done"})
	t.Setenv(networkTokenEnv, "previous-task-token-7e1c")
	for _, policy := range []agentPolicy{{}, {OwnerConfig: true}} {
		access, revoked := runBearerAccess("http://127.0.0.1:1234/mcp", "task-token", "run-token")
		rt := &codexRuntime{command: command, home: filepath.Join(dir, "home"), policy: policy}
		if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Network: access}); err != nil {
			t.Fatal(err)
		}
		if !*revoked {
			t.Error("the run's token outlived the run")
		}
		args := strings.ReplaceAll(readRecord(t, record+".args"), "\n", " ")
		for _, want := range []string{`-c mcp_servers.agentiscale-network.url="http://127.0.0.1:1234/mcp"`, `-c mcp_servers.agentiscale-network.bearer_token_env_var="AGENTISCALE_NETWORK_TOKEN"`, `-c shell_environment_policy.inherit="core"`, `-c mcp_servers.agentiscale-network.default_tools_approval_mode="approve"`} {
			if !strings.Contains(args, want) {
				t.Errorf("codex arguments %q lack %q", args, want)
			}
		}
		if strings.Contains(args, "task-token") || strings.Contains(args, "run-token") {
			t.Errorf("the token is on the command line: %q", args)
		}
		// The task's token is no variable's value; the runner's own
		// variables, such as a branch name, may hold the words.
		env := readRecord(t, record+".env")
		if !strings.Contains(env, networkTokenEnv+"=run-token\n") || strings.Contains(env, "=task-token\n") || strings.Contains(env, "previous-task-token-7e1c") {
			t.Errorf("codex environment %q", env)
		}
	}
}

// runBearerAccess is a network whose runs get bearer, not the task's token;
// *revoked tells whether bearer was revoked.
func runBearerAccess(url, token, bearer string) (access *networkAccess, revoked *bool) {
	revoked = new(bool)
	return &networkAccess{URL: url, Token: token, turnBearer: func() (string, func(), error) {
		*revoked = false
		return bearer, func() { *revoked = true }, nil
	}}, revoked
}

// A Codex or Claude Code run is not started with the task's own token when
// its network has no bearer for the run.
func TestRunNeedsItsOwnBearer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	command := filepath.Join(dir, "agent")
	if err := os.WriteFile(command, []byte("#!/bin/sh\ntouch "+started+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	access := &networkAccess{URL: "http://127.0.0.1:1234/mcp", Token: "task-token"}
	for name, rt := range map[string]runtime{
		"codex":  &codexRuntime{command: command, home: filepath.Join(dir, "home")},
		"claude": &claudeRuntime{command: command, config: filepath.Join(dir, "cfg")},
	} {
		if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x", Network: access}); err == nil || !strings.Contains(err.Error(), "no bearer for a run") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := os.Stat(started); !errors.Is(err, os.ErrNotExist) {
		t.Error("a run started with the task's token")
	}
}

// callingRuntime is a hosted agent's runtime that calls another agent through the
// network it gets, as a Claude Code or Codex run would through its MCP
// client.
type callingRuntime struct {
	helper *fixture
	tokens chan string
}

func (c *callingRuntime) Describe(card *a2a.AgentCard) { card.Description = "caller" }

func (c *callingRuntime) Run(ctx context.Context, _ string, req taskRequest) (turnResult, error) {
	if req.Network == nil {
		return turnResult{}, errors.New("no network")
	}
	c.tokens <- req.Network.Token
	session, err := networkSession(ctx, req.Network)
	if err != nil {
		return turnResult{}, err
	}
	defer session.Close()
	call := func(name string, args map[string]any, out any) error {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			return err
		}
		if res.IsError {
			return errors.New(res.Content[0].(*mcp.TextContent).Text)
		}
		return json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), out)
	}
	var agents listAgentsOut
	if err := call("list_agents", nil, &agents); err != nil {
		return turnResult{}, err
	}
	if len(agents.Agents) != 1 || agents.PeerID == "" || agents.Agents[0] != (agentRow{Service: "helper", PeerID: agents.PeerID}) {
		return turnResult{}, errors.New("list_agents: " + jsonString(agents))
	}
	var self caller.Task
	if err := call("send_task", map[string]any{"service": "caller", "peer_id": agents.PeerID, "text": "loop"}, &self); err == nil || !strings.Contains(err.Error(), "cannot send tasks to itself") {
		return turnResult{}, errors.New("sending a task to itself: " + jsonString(self))
	}
	var sent, done caller.Task
	if err := call("send_task", map[string]any{"service": "helper", "peer_id": agents.PeerID, "text": "help with " + req.Text}, &sent); err != nil {
		return turnResult{}, err
	}
	c.helper.release <- "helped"
	if err := call("get_task", map[string]any{"service": "helper", "peer_id": agents.PeerID, "task_id": sent.TaskID, "wait_seconds": 10}, &done); err != nil {
		return turnResult{}, err
	}
	if done.Terminal != "completed" {
		return turnResult{}, errors.New("helper task: " + jsonString(done))
	}
	return turnResult{Text: "caller got: " + done.Result, Session: "s"}, nil
}

func jsonString(v any) string { b, _ := json.Marshal(v); return string(b) }

// networkSession connects to a run's network as its runtime would.
func networkSession(ctx context.Context, n *networkAccess) (*mcp.ClientSession, error) {
	client := &http.Client{Transport: bearer{http.DefaultTransport, n.Token}}
	return mcp.NewClient(&mcp.Implementation{Name: "runtime", Version: "1"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: n.URL, HTTPClient: client}, nil)
}

type bearer struct {
	next  http.RoundTripper
	token string
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

// A hosted agent calls another agent with its task's sealed token, which
// the node checks, and which nothing accepts once the task has ended. The
// agent it calls works at the delegation bound, so without the network.
// localMesh is a node joined to a stand-in mesh, hosting agents that reach
// each other through its network API (taskNetwork), as on a real node.
type localMesh struct {
	pid, socket, agentSocket string
	network                  *taskNetwork
	// owner is the node owner's client.
	owner *caller.Client
}

// newLocalMesh starts a node hosting runtimes until ctx ends. front, if
// set, may put a server of its own in front of each agent: it takes the
// agent's URL and gives the one the node is to use.
func newLocalMesh(t *testing.T, ctx context.Context, runtimes map[caller.AgentName]runtime, front func(caller.AgentName, string) string) *localMesh {
	t.Helper()
	dir := shortTempDir(t)
	mesh := newStandInMesh(t, "fine")
	routerAddr := standInRouter(t, mesh.key)
	pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
	store, err := meshnode.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	id, _ := peer.Decode(pid)
	token, err := meshnode.MintBootstrapBiscuitToken(mesh.key, id, api.RoleNode, time.Now().Add(time.Hour), []*api.PolicyRole{{Name: api.RoleNode, AllowedServices: []string{"*"}, AllowedTargets: []string{"*"}, AllowedPublish: []string{"*"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveIdentity(token); err != nil {
		t.Fatal(err)
	}
	node, err := meshnode.NewAgentMeshNode(meshnode.Options{PrivKey: meshnode.GetOrGenerateKey(store), Store: store, ControlPlanePubKey: mesh.key.Public().(ed25519.PublicKey), ListenAddrs: []string{"/ip4/127.0.0.1/tcp/0"}, RouterAddrs: []multiaddr.Multiaddr{routerAddr}, AllowLoopback: true, NodeConfig: &meshnode.NodeConfigComplete{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Teardown() })
	if err := node.Start(ctx); err != nil {
		t.Fatal(err)
	}
	socket, agentSocket := filepath.Join(dir, nodeclient.MeshSocketName), filepath.Join(dir, localAgentSocketName)
	network, err := serveTaskNetwork(ctx, socket, agentSocket, func(ctx context.Context) ([]*api.DiscoveredProvider, error) {
		return node.DiscoverRemoteServices(ctx, api.ServiceType_SERVICE_TYPE_A2A, "")
	})
	if err != nil {
		t.Fatal(err)
	}
	// Every call served, and every cancel of a sent task, has returned
	// before the test ends.
	t.Cleanup(func() {
		network.wait()
		network.cancelling.wait(context.Background())
	})
	targets := map[caller.AgentName]string{}
	for name, rt := range runtimes {
		svc, err := newAgentService(t.TempDir(), rt, dir, name, string(name))
		if err != nil {
			t.Fatal(err)
		}
		svc.network = network
		if targets[name], _, err = serveAgent(ctx, svc, name.String()); err != nil {
			t.Fatal(err)
		}
		if front != nil {
			targets[name] = front(name, targets[name])
		}
		if err := node.RegisterService(ctx, &api.RegisterServiceRequest{Service: &api.ServiceInfo{Type: api.ServiceType_SERVICE_TYPE_A2A, Name: name.String()}, Backend: &api.RegisterServiceRequest_TargetUrl{TargetUrl: targets[name]}}); err != nil {
			t.Fatal(err)
		}
	}
	sidecar, err := meshnode.StartSidecarServer(node, "", socket, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sidecar.Shutdown(context.Background()) })
	localAPI, err := serveLocalAgent(ctx, node, &meshnode.NodeConfigComplete{}, targets, dir, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { localAPI.Close() })
	for !node.IsConnected() {
		select {
		case <-time.After(10 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal("router not admitted")
		}
	}
	owner := &caller.Client{Mesh: nodeclient.SocketClient(socket), BaseURL: "http://agentiscaled", Local: nodeclient.SocketClient(agentSocket)}
	return &localMesh{pid: pid, socket: socket, agentSocket: agentSocket, network: network, owner: owner}
}

func TestHostedAgentCallsAnotherAgent(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	helperRT := newFixture()
	callerRT := &callingRuntime{helper: helperRT, tokens: make(chan string, 1)}
	m := newLocalMesh(t, ctx, map[caller.AgentName]runtime{"helper": helperRT, "caller": callerRT}, nil)
	pid, socket, agentSocket, network := m.pid, m.socket, m.agentSocket, m.network

	// The owner asks the caller, which asks the helper.
	owner := m.owner
	_, sent, err := owner.SendTool(ctx, nil, caller.SendInput{Target: caller.Target{Service: "caller"}, Text: "x"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-helperRT.prompts:
		if p.Text != "help with x" || p.Network != nil {
			t.Fatalf("the helper got %+v; at the delegation bound it has no network", p)
		}
	case <-ctx.Done():
		_, state, err := owner.GetTool(context.Background(), nil, caller.GetInput{TaskInput: caller.TaskInput{Target: caller.Target{Service: "caller"}, TaskID: sent.TaskID}})
		t.Fatalf("the helper never got the caller's task; the caller's task: %+v %v", state, err)
	}
	_, done, err := owner.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: caller.Target{Service: "caller"}, TaskID: sent.TaskID}, WaitSeconds: 10})
	if err != nil || done.Terminal != "completed" || done.Result != "caller got: helped" {
		t.Fatalf("caller task: %+v %v", done, err)
	}
	taskToken := <-callerRT.tokens

	// The task has ended: its token opens nothing.
	if _, err := networkSession(ctx, &networkAccess{URL: network.url, Token: taskToken}); err == nil {
		t.Error("the network API took the token of an ended task")
	}
	expectRefused := func(what string, c *http.Client, method, target string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, method, target, strings.NewReader("{}"))
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s with the ended task's token: HTTP %d, want 403", what, resp.StatusCode)
		}
	}
	expectRefused("local agent", meshTokenClient(ctx, agentSocket, taskToken), http.MethodPost, "http://agentiscaled/a2a/"+pid+"/helper")
	expectRefused("remote agent", meshTokenClient(ctx, socket, taskToken), http.MethodGet, "http://agentiscaled/mesh/"+pid+"/a2a/helper/.well-known/agent-card.json")

	// A running task's token allows only A2A calls, and is sealed.
	live, err := network.mint(ctx, "agentiscale-task/1/live", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	authorize := func(service string) int {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://agentiscaled/ext_authz/", nil)
		req.Header.Set(api.HeaderMeshBiscuit, live)
		req.Header.Set(api.HeaderMeshTargetService, service)
		resp, err := nodeclient.SocketClient(socket).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := authorize("a2a://helper"); code != http.StatusOK {
		t.Errorf("an A2A call with a running task's token: HTTP %d", code)
	}
	for _, service := range []string{"mcp://tools", "egress://api.example.com"} {
		if code := authorize(service); code != http.StatusForbidden {
			t.Errorf("a call to %s with a task's token: HTTP %d, want 403", service, code)
		}
	}
	form := url.Values{"grant_type": {api.GrantTypeTokenExchange}, "subject_token": {live}, "scope": {"a2a://helper"}}
	if _, err := network.post(ctx, "/oauth/token", form); err == nil {
		t.Error("a sealed task token was narrowed further")
	}

	// The tasks a hosted agent sent are its task's, over all its turns and
	// their tokens; no other task of the node's is.
	toolCall := func(session *mcp.ClientSession, name string, args map[string]any) (caller.Task, error) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			return caller.Task{}, err
		}
		if res.IsError {
			return caller.Task{}, errors.New(res.Content[0].(*mcp.TextContent).Text)
		}
		var out caller.Task
		return out, json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out)
	}
	// mintFor mints a token for a turn of task, as grant does.
	mintFor := func(task a2a.TaskID) string {
		t.Helper()
		claim, err := taskClaim(1, task)
		if err != nil {
			t.Fatal(err)
		}
		token, err := network.mint(ctx, claim, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	turn := func(parent a2a.TaskID) (*mcp.ClientSession, func()) {
		access, closeGrant := network.open(mintFor(parent), "caller", network.sentBy(parent), time.Now().Add(time.Minute))
		session, err := networkSession(ctx, access)
		if err != nil {
			t.Fatal(err)
		}
		// The grant ends first, as when a turn ends while its runtime is
		// still connected.
		return session, func() { closeGrant(); session.Close() }
	}
	// Each read of the helper's next turn, and each wait for a helper's task
	// to settle, ends with the test's deadline.
	nextPrompt := func() taskRequest {
		t.Helper()
		select {
		case p := <-helperRT.prompts:
			return p
		case <-ctx.Done():
			t.Fatal("the helper did not start")
			return taskRequest{}
		}
	}
	// asTask calls as a turn of task would, without the record of what it
	// sent: what the helper itself allows.
	asTask := func(task a2a.TaskID) *caller.Client {
		token := mintFor(task)
		return &caller.Client{Mesh: meshTokenClient(ctx, socket, token), BaseURL: "http://agentiscaled", Local: meshTokenClient(ctx, agentSocket, token)}
	}
	parent := asTask("parent")
	settle := func(by *caller.Client, id, want string) {
		t.Helper()
		_, got, err := by.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: caller.Target{Service: "helper"}, TaskID: id}, WaitSeconds: 10})
		if err != nil || got.State != want {
			t.Fatalf("helper task %s: %+v %v, want %s", id, got, err, want)
		}
	}
	first, endFirst := turn("parent")
	helperRT.ask <- "Which file?"
	child, err := toolCall(first, "send_task", map[string]any{"service": "helper", "peer_id": pid, "text": "child"})
	if err != nil {
		t.Fatal(err)
	}
	nextPrompt()
	settle(parent, child.TaskID, "input_required")
	endFirst()
	next, endNext := turn("parent")
	defer endNext()
	if got, err := toolCall(next, "get_task", map[string]any{"service": "helper", "peer_id": pid, "task_id": child.TaskID}); err != nil || got.State != "input_required" {
		t.Fatalf("the task's next turn following its own task: %+v %v", got, err)
	}
	other, endOther := turn("other")
	defer endOther()
	_, owners, err := owner.SendTool(ctx, nil, caller.SendInput{Target: caller.Target{Service: "helper"}, Text: "the owner's"})
	if err != nil {
		t.Fatal(err)
	}
	nextPrompt()
	for _, id := range []string{child.TaskID, owners.TaskID} {
		for _, call := range []struct {
			tool string
			args map[string]any
		}{
			{"get_task", map[string]any{"service": "helper", "peer_id": pid, "task_id": id}},
			{"cancel_task", map[string]any{"service": "helper", "peer_id": pid, "task_id": id}},
			{"send_task", map[string]any{"service": "helper", "peer_id": pid, "task_id": id, "text": "an answer"}},
		} {
			if _, err := toolCall(other, call.tool, call.args); err == nil || !strings.Contains(err.Error(), "not one you sent") {
				t.Errorf("%s on task %s of another: %v", call.tool, id, err)
			}
		}
	}

	// The helper itself refuses another task's token, and the node's own
	// credential, the tasks the parent sent: they are not theirs.
	for name, by := range map[string]*caller.Client{"another task": asTask("other"), "the node": owner} {
		if _, _, err := by.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: caller.Target{Service: "helper"}, TaskID: child.TaskID}}); err == nil {
			t.Errorf("the helper gave %s the parent's task", name)
		}
	}
	if _, _, err := parent.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: caller.Target{Service: "helper"}, TaskID: owners.TaskID}}); err == nil {
		t.Error("the helper gave a hosted agent's task the node's task")
	}

	helperRT.release <- "done"
	settle(owner, owners.TaskID, "completed")

	// A call in flight ends with its grant, without waiting for the peer:
	// here a get_task that would wait 40 seconds for a busy helper.
	slow, err := toolCall(next, "send_task", map[string]any{"service": "helper", "peer_id": pid, "text": "slow"})
	if err != nil {
		t.Fatal(err)
	}
	nextPrompt()
	stuck := make(chan error, 1)
	go func() {
		_, err := toolCall(next, "get_task", map[string]any{"service": "helper", "peer_id": pid, "task_id": slow.TaskID, "wait_seconds": 40})
		stuck <- err
	}()
	time.Sleep(300 * time.Millisecond)
	start := time.Now()
	endNext()
	select {
	case <-stuck:
		if waited := time.Since(start); waited > 5*time.Second {
			t.Errorf("a call in flight held its grant's end for %s", waited)
		}
	case <-ctx.Done():
		t.Fatal("a call in flight outlived its grant")
	}
	helperRT.release <- "done"
	settle(parent, slow.TaskID, "completed")

	// Only the task that sent it answers the helper's question, and the
	// delegated task resumes without the network.
	if _, _, err := owner.SendTool(ctx, nil, caller.SendInput{Target: caller.Target{Service: "helper"}, Text: "main.go", TaskID: child.TaskID}); err == nil {
		t.Error("the node answered its hosted agent's task")
	}
	if _, _, err := parent.SendTool(ctx, nil, caller.SendInput{Target: caller.Target{Service: "helper"}, Text: "main.go", TaskID: child.TaskID}); err != nil {
		t.Fatal(err)
	}
	if p := nextPrompt(); p.Text != "main.go" || p.Network != nil {
		t.Fatalf("the delegated task resumed as %+v; it has no network", p)
	}
	helperRT.release <- "reviewed"
	settle(parent, child.TaskID, "completed")
	// A task from a person does get the network.
	_, fromOwner, err := owner.SendTool(ctx, nil, caller.SendInput{Target: caller.Target{Service: "helper"}, Text: "from the owner"})
	if err != nil {
		t.Fatal(err)
	}
	if p := nextPrompt(); p.Network == nil {
		t.Fatalf("a task from a person ran without the network: %+v", p)
	}
	helperRT.release <- "done"
	settle(owner, fromOwner.TaskID, "completed")
}

// No more tasks go out than the bound allows, however many sends run at
// once; a send that never went out gives its place back, and one that went
// out without an answer keeps it.
func TestSentTasksBound(t *testing.T) {
	t.Parallel()
	helper := caller.Target{Service: "helper"}
	s := newSentTasks()
	var wg sync.WaitGroup
	var mu sync.Mutex
	reserved := 0
	ids := map[string]bool{}
	for i := range maxSentTasks + 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, sent, _, err := s.Reserve(helper)
			if err != nil {
				return
			}
			mu.Lock()
			reserved++
			ids[id] = true
			mu.Unlock()
			sent(fmt.Sprint(i))
		}()
	}
	wg.Wait()
	if reserved != maxSentTasks || len(s.tasks) != maxSentTasks || len(ids) != maxSentTasks {
		t.Fatalf("%d sends went out with %d message IDs, %d recorded; the bound is %d", reserved, len(ids), len(s.tasks), maxSentTasks)
	}
	if _, _, _, err := s.Reserve(helper); err == nil {
		t.Fatal("a send went out past the bound")
	}
	s = newSentTasks()
	for range maxSentTasks {
		_, _, unsent, err := s.Reserve(helper)
		if err != nil {
			t.Fatal(err)
		}
		unsent()
		unsent() // once only
	}
	if _, _, _, err := s.Reserve(helper); err != nil || len(s.sends) != 1 {
		t.Fatalf("sends that never went out kept their places: %v, %d recorded", err, len(s.sends))
	}
	s = newSentTasks()
	for range maxSentTasks {
		if _, _, _, err := s.Reserve(helper); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, _, err := s.Reserve(helper); err == nil {
		t.Fatal("sends without answers gave their places back")
	}

	// Two agents may give their tasks the same ID: both stay the sender's,
	// each with its own agent, and both count.
	s = newSentTasks()
	a, b := caller.Target{Service: "a"}, caller.Target{Service: "b", PeerID: testSender}
	for _, target := range []caller.Target{a, b} {
		_, sent, _, err := s.Reserve(target)
		if err != nil {
			t.Fatal(err)
		}
		sent("1")
	}
	if s.Check("1", a) != nil || s.Check("1", b) != nil || len(s.tasks) != 2 {
		t.Fatalf("tasks with one ID at two agents: %v", s.tasks)
	}
	if s.Check("1", caller.Target{Service: "c"}) == nil || s.Check("2", a) == nil {
		t.Fatal("a task not sent passed the check")
	}
}

// A task's grant keeps its bearer and MCP session over its turns, as an
// agent's process kept for an answer does: each turn's calls carry that
// turn's token, and between turns and after the task nothing is admitted.
func TestNetworkGrantSpansTurns(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	network, calls := fakeNodeNetworkServer(t)
	g, err := network.grantFor("caller", "t-1")
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := network.grantFor("caller", "t-1"); again != g {
		t.Fatal("a task's second turn got another grant")
	}
	access := &networkAccess{URL: network.url, Token: g.bearer}
	end := g.begin(ctx, "turn-one-token", time.Now().Add(time.Minute))
	session, err := networkSession(ctx, access)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	list := func() error {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_agents"})
		if err == nil && res.IsError {
			err = errors.New(res.Content[0].(*mcp.TextContent).Text)
		}
		return err
	}
	if err := list(); err != nil {
		t.Fatal(err)
	}
	end()
	if err := list(); err == nil {
		t.Error("a call between turns was admitted")
	}
	end = g.begin(ctx, "turn-two-token", time.Now().Add(time.Minute))
	if err := list(); err != nil {
		t.Fatalf("the next turn on the same session: %v", err)
	}
	end()
	got := calls()
	if !strings.Contains(got, "GET /info Bearer turn-one-token") || !strings.Contains(got, "GET /info Bearer turn-two-token") || strings.Count(got, "GET /info") != 2 {
		t.Errorf("the node got %q", got)
	}
	network.forget("t-1")
	defer g.begin(ctx, "late-token", time.Now().Add(time.Minute))()
	if err := list(); err == nil {
		t.Error("a call after the task ended was admitted")
	}
}

// A call keeps the token of the turn that admitted it, also once a later
// turn holds the grant; a request made for no turn is not sent.
func TestGrantTokenIsTheAdmittingTurns(t *testing.T) {
	t.Parallel()
	var seen []string
	rt := grantToken{roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.Header.Get(api.HeaderMeshAuthentication))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	g := &networkGrant{}
	end := g.begin(t.Context(), "turn-one", time.Now().Add(time.Minute))
	first := g.current()
	req := httptest.NewRequest(http.MethodGet, "http://agentiscaled/info", nil)
	ofFirst := req.WithContext(context.WithValue(context.Background(), grantTurnKey{}, first))
	resp, err := rt.RoundTrip(ofFirst)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	// Once the turn has ended, its calls send nothing, also while a later
	// turn holds the grant.
	end()
	if _, err := rt.RoundTrip(ofFirst); err == nil {
		t.Error("a request of an ended turn was sent")
	}
	defer g.begin(t.Context(), "turn-two", time.Now().Add(time.Minute))()
	if _, err := rt.RoundTrip(ofFirst); err == nil {
		t.Error("a request of an ended turn was sent during the next turn")
	}
	if len(seen) != 1 || seen[0] != "Bearer turn-one" {
		t.Errorf("sent %q", seen)
	}
	if _, err := rt.RoundTrip(req); err == nil {
		t.Error("a request made for no turn was sent")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The service cancels runCtx before the runtime finishes shutting down and
// releases the grant. Both new requests and an open response follow runCtx.
func TestNetworkGrantEndsWithRunContext(t *testing.T) {
	t.Parallel()
	network, _ := fakeNodeNetworkServer(t)
	network.node = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := ""
		if r.URL.Path == "/oauth/token" {
			body = `{"access_token":"turn-token"}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, release, err := network.grant(runCtx, "caller", "", "t-1", time.Minute, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	g, err := network.grantFor("caller", "t-1")
	if err != nil {
		t.Fatal(err)
	}
	turn := g.current()
	if turn == nil {
		t.Fatal("the running turn has no grant")
	}
	reqCtx := context.WithValue(t.Context(), grantTurnKey{}, turn)
	req := httptest.NewRequestWithContext(reqCtx, http.MethodGet, "http://agentiscaled/info", nil)
	var outbound context.Context
	transport := grantToken{roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if outbound != nil {
			t.Fatal("the transport received another request after cancellation")
		}
		outbound = r.Context()
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("stream"))}, nil
	})}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := outbound.Err(); err != nil {
		t.Fatalf("the outbound request ended while the turn was running: %v", err)
	}
	cancel()
	select {
	case <-outbound.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("an outbound response remained open after cancellation")
	}
	if g.current() != nil {
		t.Error("a cancelled turn still admits tool calls")
	}
	if _, err := transport.RoundTrip(req); err == nil {
		t.Error("a request from the cancelled turn was sent")
	}
}

// A turn that gets no token still gets its task's endpoint, whose tools
// fail until a later turn of the task gets one.
func TestGrantGivesTheEndpointWithoutAToken(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	network, calls := fakeNodeNetworkServer(t)
	network.node = nodeclient.SocketClient(filepath.Join(shortTempDir(t), "missing.sock"))
	access, release, err := network.grant(ctx, "caller", "", "t-1", time.Minute, 1)
	if err == nil || access == nil {
		t.Fatalf("grant without a node to mint: %v %v", access, err)
	}
	release()
	session, err := networkSession(ctx, access)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_agents"})
	if err == nil && !res.IsError {
		t.Fatal("a tool ran with no token")
	}
	g, _ := network.grantFor("caller", "t-1")
	if g.bearer != access.Token {
		t.Fatal("the task's next turn would get another endpoint")
	}
	end := g.begin(ctx, "later-token", time.Now().Add(time.Minute))
	defer end()
	if res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_agents"}); err != nil || res.IsError {
		t.Fatalf("the later turn's call: %v %v", res, err)
	}
	if !strings.Contains(calls(), "GET /info Bearer later-token") {
		t.Errorf("the node got %q", calls())
	}
}

// A turn's own bearer (turnBearer) reaches the task's grant only until it
// is revoked at the turn's end: the next turn of the task opens the grant
// to the task's bearer and its own, never to an earlier turn's.
func TestTurnBearerEndsWithItsTurn(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	network, calls := fakeNodeNetworkServer(t)
	g, err := network.grantFor("caller", "t-1")
	if err != nil {
		t.Fatal(err)
	}
	list := func(token string) error {
		session, err := networkSession(ctx, &networkAccess{URL: network.url, Token: token})
		if err != nil {
			return err
		}
		defer session.Close()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_agents"})
		if err == nil && res.IsError {
			err = errors.New(res.Content[0].(*mcp.TextContent).Text)
		}
		return err
	}
	end := g.begin(ctx, "turn-one-token", time.Now().Add(time.Minute))
	first, revoke, err := network.access(g).turnBearer()
	if err != nil {
		t.Fatal(err)
	}
	if first == g.bearer {
		t.Fatal("the turn's bearer is the task's")
	}
	if err := list(first); err != nil {
		t.Fatalf("the turn's bearer in its turn: %v", err)
	}
	revoke()
	end()
	end = g.begin(ctx, "turn-two-token", time.Now().Add(time.Minute))
	defer end()
	if err := list(first); err == nil {
		t.Error("an earlier turn's bearer reached the next turn")
	}
	second, revoke, err := network.access(g).turnBearer()
	if err != nil {
		t.Fatal(err)
	}
	defer revoke()
	if second == first {
		t.Fatal("two turns got one bearer")
	}
	if err := list(second); err != nil {
		t.Fatalf("the next turn's own bearer: %v", err)
	}
	if got := calls(); strings.Count(got, "GET /info") != 2 {
		t.Errorf("the node got %q", got)
	}
	network.forget("t-1")
	if _, _, err := network.access(g).turnBearer(); err == nil {
		t.Error("a bearer for a task that has ended")
	}
}
