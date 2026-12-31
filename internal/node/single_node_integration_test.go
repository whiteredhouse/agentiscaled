package node

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/agentmesh/api"
	meshnode "github.com/google/agentmesh/export/node"
	"github.com/google/uuid"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-msgio"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/multiformats/go-multiaddr"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"google.golang.org/protobuf/proto"
)

// Use the daemon's real saved configuration, socket, MCP discovery and A2A
// task handlers. Only the runtime and hosted enrollment service are fixtures.
func TestSingleNodeTasksSurviveRestartAndReset(t *testing.T) {
	dir := shortTempDir(t)
	mesh := newStandInMesh(t, "fine")
	routerAddr := standInRouter(t, mesh.key)
	mint := func() string {
		pid := seedNode(t, dir, mesh.srv.URL, mesh.key)
		store, err := meshnode.NewStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		id, _ := peer.Decode(pid)
		token, err := meshnode.MintBootstrapBiscuitToken(mesh.key, id, api.RoleNode, time.Now().Add(time.Hour), []*api.PolicyRole{{Name: api.RoleNode, AllowedServices: []string{"*"}, AllowedTargets: []string{"*"}, AllowedPublish: []string{"*"}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SaveIdentity(token); err != nil {
			t.Fatal(err)
		}
		return pid
	}
	pid := mint()
	writeSettings(t, dir, settings{Control: "https://control.test", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "error", Agents: []agentConfig{{Runtime: "codex", Dir: t.TempDir(), Name: "helper", OwnConfig: true, Isolation: isolationNone}}, PeerID: pid, NetworkID: uuid.NewString(), MeshURL: mesh.srv.URL})
	spec := runtimes["codex"]
	old := spec
	fix := newFixture()
	spec.new = func(string, string, agentPolicy, ownerSettings) (runtime, error) { return fix, nil }
	runtimes["codex"] = spec
	t.Cleanup(func() { runtimes["codex"] = old })

	exercise := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		saved, err := loadSettings(dir)
		if err != nil {
			t.Fatal(err)
		}
		c := saved.config(dir)
		a := &c.agents[0]
		agent, err := newAgent(ctx, a, dir, nil, testEgress(t))
		if err != nil {
			t.Fatal(err)
		}
		store, err := meshnode.NewStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		node, err := meshnode.NewAgentMeshNode(meshnode.Options{PrivKey: meshnode.GetOrGenerateKey(store), Store: store, ControlPlanePubKey: mesh.key.Public().(ed25519.PublicKey), ListenAddrs: []string{"/ip4/127.0.0.1/tcp/0"}, RouterAddrs: []multiaddr.Multiaddr{routerAddr}, AllowLoopback: true, NodeConfig: &meshnode.NodeConfigComplete{}})
		if err != nil {
			t.Fatal(err)
		}
		defer node.Teardown()
		if err := node.Start(ctx); err != nil {
			t.Fatal(err)
		}
		targetURL, _, err := serveAgent(ctx, agent, a.Name)
		if err != nil {
			t.Fatal(err)
		}
		if err := node.RegisterService(ctx, &api.RegisterServiceRequest{Service: &api.ServiceInfo{Type: api.ServiceType_SERVICE_TYPE_A2A, Name: a.Name}, Backend: &api.RegisterServiceRequest_TargetUrl{TargetUrl: targetURL}}); err != nil {
			t.Fatal(err)
		}
		sidecar, err := meshnode.StartSidecarServer(node, "", filepath.Join(dir, nodeclient.MeshSocketName), "", "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		defer sidecar.Shutdown(context.Background())
		for !node.IsConnected() {
			select {
			case <-time.After(10 * time.Millisecond):
			case <-ctx.Done():
				t.Fatal("router not admitted")
			}
		}
		client := nodeclient.SocketClient(filepath.Join(dir, nodeclient.MeshSocketName))
		toBridge, fromClient := io.Pipe()
		toClient, fromBridge := io.Pipe()
		bridged := make(chan error, 1)
		go func() {
			bridged <- caller.BridgeMCP(ctx, &mcp.IOTransport{Reader: toBridge, Writer: fromBridge}, dir)
		}()
		session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, &mcp.IOTransport{Reader: toClient, Writer: fromClient}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			session.Close()
			select {
			case err := <-bridged:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(3 * time.Second):
				t.Error("MCP bridge did not stop")
			}
		}()
		// The real node's tools, plus the bridge's A2A task tools.
		tools, err := session.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tool := range tools.Tools {
			names = append(names, tool.Name)
		}
		if want := []string{"call_remote_tool", "cancel_task", "describe_remote_tool", "discover_remote_services", "find_remote_tools", "get_agent_card", "get_mesh_info", "get_task", "list_contexts", "list_local_services", "send_task"}; !slices.Equal(names, want) {
			t.Fatalf("tools: %v, want %v", names, want)
		}
		// The bridge defines these tools itself (caller.NodeTools), with
		// the node's input schemas and mostly shorter descriptions. When
		// agentmesh changes one, this fails: take its new schema into
		// nodetools.json, check that the description there still says what
		// the tool does, then take agentmesh's new text here.
		direct, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, &mcp.StreamableClientTransport{Endpoint: "http://agentiscaled/mcp", HTTPClient: client}, nil)
		if err != nil {
			t.Fatal(err)
		}
		nodeTools, err := direct.ListTools(ctx, nil)
		direct.Close()
		if err != nil {
			t.Fatal(err)
		}
		upstream := map[string]string{
			"discover_remote_services": "Discover remote services in the mesh. Provide only `type` to browse every reachable service of that type (returns name + description for each); add `name` to target a specific service. For `type: inference`, each result's `local_proxy_url` is called directly over HTTP (NOT via call_remote_tool) — the response includes a usage hint with the exact headers required. For `type: a2a`, `local_proxy_url` is the agent's base URL for any stock A2A client.",
			"find_remote_tools":        "Discover MCP tools available on hosted services across the mesh. Returns name + description per tool, plus the provider's declared labels (e.g. region) when known. Optionally narrow by peer_id, service_name, or tool_name (exact tool name; fastest — served from mesh announcements when available). intent ranks by matching words in names and descriptions, retaining nonmatching tools; tool_name takes precedence.",
			"describe_remote_tool":     "Return the description, input schema, and output schema for a specific aggregated tool on a specific peer. peer_id and tool_name are both required; tool_name must be a namespaced 'scheme://service/tool' name as returned by find_remote_tools.",
			"call_remote_tool":         "Call an MCP tool on a remote agent",
			"get_mesh_info":            "Get information about the mesh network",
			"list_local_services":      "List services registered on the local node. Optionally filter by type.",
		}
		bridgeTools := map[string]*mcp.Tool{}
		for _, tool := range caller.NodeTools() {
			bridgeTools[tool.Name] = tool
		}
		for _, tool := range nodeTools.Tools {
			mine := bridgeTools[tool.Name]
			if mine == nil {
				t.Errorf("the node serves %s, which the MCP bridge does not offer: add it to nodetools.json", tool.Name)
				continue
			}
			delete(bridgeTools, tool.Name)
			if want := upstream[tool.Name]; tool.Description != want {
				t.Errorf("agentmesh changed the description of %s, which the MCP bridge replaces: check the bridge's, then update this test.\ngot:  %q\nwant: %q", tool.Name, tool.Description, want)
			}
			if got, want := asJSONValue(t, mine.InputSchema), asJSONValue(t, tool.InputSchema); !reflect.DeepEqual(got, want) {
				t.Errorf("nodetools.json has another input schema for %s than the node.\ngot:  %v\nwant: %v", tool.Name, got, want)
			}
		}
		for name := range bridgeTools {
			t.Errorf("the node no longer serves %s, which the MCP bridge offers", name)
		}
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "discover_remote_services", Arguments: map[string]any{"type": "a2a", "name": "helper"}})
		if err != nil || result.IsError {
			t.Fatalf("discovery: %+v, %v", result, err)
		}
		var rows []*api.DiscoveredProvider
		if err := json.Unmarshal([]byte(result.Content[0].(*mcp.TextContent).Text), &rows); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 0 {
			t.Fatalf("remote discovery included this node: %+v", rows)
		}
		local, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_local_services", Arguments: map[string]any{"type": "a2a"}})
		if err != nil || local.IsError {
			t.Fatalf("local inventory: %+v %v", local, err)
		}
		var services []*api.ServiceInfo
		if err := json.Unmarshal([]byte(local.Content[0].(*mcp.TextContent).Text), &services); err != nil {
			t.Fatal(err)
		}
		if len(services) != 1 || services[0].Name != "helper" {
			t.Fatalf("local services: %+v", services)
		}
		localAPI, err := serveLocalAgent(ctx, node, &meshnode.NodeConfigComplete{}, map[caller.AgentName]string{caller.AgentName(a.Name): targetURL}, dir, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer localAPI.Close()
		cardResult, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "get_agent_card", Arguments: map[string]any{"service": "helper"}})
		if err != nil || cardResult.IsError {
			t.Fatalf("local get_agent_card through MCP: %+v %v", cardResult, err)
		}
		tasks := &caller.Client{Mesh: client, BaseURL: "http://agentiscaled", Local: nodeclient.SocketClient(filepath.Join(dir, localAgentSocketName))}
		target := caller.Target{PeerID: pid, Service: "helper"}
		fix.release <- "completed locally"
		// Omitting peer_id must work through the real bridge and its tool schema.
		sentResult, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "send_task", Arguments: map[string]any{"service": "helper", "text": "review locally"}})
		if err != nil || sentResult.IsError {
			t.Fatalf("local send_task through MCP: %+v %v", sentResult, err)
		}
		var sent caller.Task
		if err := json.Unmarshal([]byte(sentResult.Content[0].(*mcp.TextContent).Text), &sent); err != nil {
			t.Fatal(err)
		}
		select {
		case <-fix.prompts:
		case <-ctx.Done():
			t.Fatal("runtime did not start")
		}
		_, got, err := tasks.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: target, TaskID: sent.TaskID}, WaitSeconds: 5})
		if err != nil || got.Terminal != "completed" || got.Result != "completed locally" {
			t.Fatalf("task: %+v %v", got, err)
		}
		// The agent's question and the answer go through the same tools.
		fix.ask <- "Which file?"
		_, asking, err := tasks.SendTool(ctx, nil, caller.SendInput{Target: target, Text: "review a file"})
		if err != nil {
			t.Fatal(err)
		}
		<-fix.prompts
		_, asked, err := tasks.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: target, TaskID: asking.TaskID}, WaitSeconds: 5})
		if err != nil || asked.State != "input_required" || asked.Message != "Which file?" || asked.Terminal != "" {
			t.Fatalf("question: %+v %v", asked, err)
		}
		fix.release <- "reviewed main.go"
		if _, _, err := tasks.SendTool(ctx, nil, caller.SendInput{Target: target, Text: "main.go", TaskID: asking.TaskID}); err != nil {
			t.Fatal(err)
		}
		if p := <-fix.prompts; p.Session != "session-review a file" || p.Text != "main.go" {
			t.Fatalf("answer reached the runtime as %+v", p)
		}
		_, answered, err := tasks.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: target, TaskID: asking.TaskID}, WaitSeconds: 5})
		if err != nil || answered.Terminal != "completed" || answered.Result != "reviewed main.go" {
			t.Fatalf("answered task: %+v %v", answered, err)
		}
		// Local task controls and delegation limits use the ordinary agent
		// handler: a token whose task is too deep is refused.
		deepToken, err := (&taskNetwork{node: client}).mint(ctx, fmt.Sprintf("%s%d/t-1", taskClaimPrefix, maxDelegationDepth+1), time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		deep := &caller.Client{Mesh: meshTokenClient(ctx, filepath.Join(dir, nodeclient.MeshSocketName), deepToken), BaseURL: "http://agentiscaled", Local: meshTokenClient(ctx, filepath.Join(dir, localAgentSocketName), deepToken)}
		_, rejected, err := deep.SendTool(ctx, nil, caller.SendInput{Target: target, Text: "nested"})
		if err != nil {
			t.Fatal(err)
		}
		_, rejection, err := deep.GetTool(ctx, nil, caller.GetInput{TaskInput: caller.TaskInput{Target: target, TaskID: rejected.TaskID}, WaitSeconds: 5})
		if err != nil || rejection.Terminal != "rejected" || !strings.Contains(rejection.Message, "delegation depth") {
			t.Fatalf("nested delegation: %+v %v", rejection, err)
		}
		_, pending, err := tasks.SendTool(ctx, nil, caller.SendInput{Target: target, Text: "cancel locally"})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-fix.prompts:
		case <-ctx.Done():
			t.Fatal("runtime did not start")
		}
		_, stopped, err := tasks.CancelTool(ctx, nil, caller.TaskInput{Target: target, TaskID: pending.TaskID})
		if err != nil || stopped.Terminal != "cancelled" {
			t.Fatalf("cancellation: %+v %v", stopped, err)
		}

	}
	exercise()
	exercise() // the same identity and settings after restart
	oldEnroll := enrollNew
	enrollNew = func(context.Context, config) (string, error) { pid = mint(); return uuid.NewString(), nil }
	t.Cleanup(func() { enrollNew = oldEnroll })
	if err := RunReset(context.Background(), []string{"-data-dir", dir}, io.Discard); err != nil {
		t.Fatal(err)
	}
	// `up` joins the reset node again; its part that enrolls is ensureJoined.
	saved, err := loadSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := saved.config(dir)
	if _, err := ensureJoined(context.Background(), &c, newFakeIdP(t, "").config(), io.Discard); err != nil {
		t.Fatal(err)
	}
	// The control plane's key is unchanged; the node identity has been replaced.
	exercise()
}

// standInRouter admits any node with a router credential signed by key and
// answers every directory request with an empty directory.
func standInRouter(t *testing.T, key ed25519.PrivateKey) multiaddr.Multiaddr {
	t.Helper()
	router, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { router.Close() })
	routerToken, err := meshnode.MintBootstrapBiscuitToken(key, router.ID(), api.RoleRouter, time.Now().Add(time.Hour), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	router.SetStreamHandler(api.AuthProtocolID, func(s network.Stream) {
		defer s.Close()
		reader := msgio.NewVarintReaderSize(s, 65536)
		frame, err := reader.ReadMsg()
		if err != nil {
			return
		}
		reader.ReleaseMsg(frame)
		response, _ := proto.Marshal(&api.AuthResponse{Success: true, Biscuit: routerToken})
		_ = msgio.NewVarintWriter(s).WriteMsg(response)
	})
	router.SetStreamHandler(api.DirectoryProtocolID, func(s network.Stream) {
		defer s.Close()
		reader := msgio.NewVarintReaderSize(s, 65536)
		frame, err := reader.ReadMsg()
		if err != nil {
			return
		}
		reader.ReleaseMsg(frame)
		response, _ := proto.Marshal(&api.DirectoryResponse{})
		_ = msgio.NewVarintWriter(s).WriteMsg(response)
	})
	routerAddr, err := multiaddr.NewMultiaddr(router.Addrs()[0].String() + "/p2p/" + router.ID().String())
	if err != nil {
		t.Fatal(err)
	}
	return routerAddr
}

func asJSONValue(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
