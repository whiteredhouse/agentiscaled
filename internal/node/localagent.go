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
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/eclipse-biscuit/biscuit-go/v2"
	"github.com/eclipse-biscuit/biscuit-go/v2/datalog"
	"github.com/google/agentmesh/api"
	meshnode "github.com/google/agentmesh/export/node"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
)

const localAgentSocketName = nodeclient.AgentSocketName

type localAgentInfo = caller.LocalInfo

// localAgentsActivity is what the local agent API says the node's agents
// are doing now (GET /agents).
type localAgentsActivity struct {
	Agents []agentActivity `json:"agents"`
}

type agentSocketContextKey struct{}

// serveLocalAgent is agentiscaled's owner API, separate from Agent Mesh's
// network routes. Both paths proxy to the same agent handler and task store.
// targets maps each agent's name to where serveAgent serves it, and
// activity, when set, says what each agent is doing now (GET /agents), and
// drains, when set, are the agents whose drains POST /agents/drain/wait
// waits on.
func serveLocalAgent(ctx context.Context, node *meshnode.AgentMeshNode, cfg *meshnode.NodeConfigComplete, targets map[caller.AgentName]string, dataDir string, activity func() []agentActivity, drains []*agentService) (*http.Server, error) {
	proxies := map[caller.AgentName]*httputil.ReverseProxy{}
	for name, target := range targets {
		proxy, err := localAgentProxy(target)
		if err != nil {
			return nil, fmt.Errorf("%v for %s", err, name)
		}
		proxies[name] = proxy
	}
	names := slices.Sorted(maps.Keys(proxies))
	src := localAgentSource{
		proxy:    func(name caller.AgentName) *httputil.ReverseProxy { return proxies[name] },
		names:    func() []caller.AgentName { return names },
		activity: activity,
	}
	if drains != nil {
		src.drains = func() []*agentService { return drains }
	}
	return serveLocalAgentFrom(ctx, node.Host.ID().String(), nodeAuthorizer(ctx, node, cfg, dataDir), src, dataDir)
}

// serveLocalHost serves the local agent API for the agents host serves,
// which a reload changes (POST reloadPath).
func serveLocalHost(ctx context.Context, node *meshnode.AgentMeshNode, cfg *meshnode.NodeConfigComplete, host *agentHost, dataDir string) (*http.Server, error) {
	return serveLocalAgentFrom(ctx, node.Host.ID().String(), nodeAuthorizer(ctx, node, cfg, dataDir), localAgentSource{
		proxy:    host.proxy,
		names:    host.names,
		activity: func() []agentActivity { return agentsActivity(host.services()) },
		drains:   host.services,
		reload:   host.reload,
		check: func(ctx context.Context, a agentConfig) agentCheck {
			return checkHere(ctx, a, dataDir, host.egress)
		},
	}, dataDir)
}

// localAgentSource is what the local agent API serves: how it reaches each
// agent, their names, what they do, the ones a drain waits for, and how
// the node reloads them and checks an agent for a command; a nil one is
// not served.
type localAgentSource struct {
	proxy    func(caller.AgentName) *httputil.ReverseProxy
	names    func() []caller.AgentName
	activity func() []agentActivity
	drains   func() []*agentService
	reload   func(reloadRequest) (reloadAnswer, error)
	check    func(context.Context, agentConfig) agentCheck
}

// reloadRequest asks the node to serve Agents and save them as its
// settings' agents (agentHost.reload).
type reloadRequest struct {
	// Agents are all the agents the node is to serve, as saved.
	Agents []agentConfig `json:"agents"`
	// Definitions are, by agent ID, the definition files the node copies
	// into those agents' state for them, as the copies that the agents'
	// Definition names (definitionCopyOf).
	Definitions map[string]string `json:"definitions,omitempty"`
	// Base is the revision of the agents' settings the change was made
	// from (agentsRevision): the node refuses a change made from settings
	// that have changed since, as by a reload that went on after the
	// command that asked for it gave up waiting.
	Base string `json:"base"`
	// Force stops an agent that has a task running or waiting for an
	// answer, which the stop cancels.
	Force bool `json:"force,omitempty"`
}

// localAuthorizer decides whether the local agent API lets a call to the
// agent name (method and path, as the agent serves them) through: with the
// node's own credential, or with callerToken, a task's token, when set. It
// returns the name of the task callerToken is for.
type localAuthorizer func(ctx context.Context, name, method, path, callerToken string) (task string, err error)

// nodeAuthorizer authorizes local agent calls with the node's identity and
// policy (authorizeLocalAgent).
func nodeAuthorizer(ctx context.Context, node *meshnode.AgentMeshNode, cfg *meshnode.NodeConfigComplete, dataDir string) localAuthorizer {
	authorization := nodeclient.SocketClient(filepath.Join(dataDir, nodeclient.MeshSocketName))
	authorization.Timeout = 5 * time.Second
	authorization.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	go func() { <-ctx.Done(); authorization.CloseIdleConnections() }()
	return func(ctx context.Context, name, method, path, callerToken string) (string, error) {
		return authorizeLocalAgent(ctx, node, cfg, name, method, path, authorization, callerToken)
	}
}

// serveLocalAgentFrom serves the local agent API of the node peerID, for
// the agents src names, letting through the calls authorize allows.
func serveLocalAgentFrom(ctx context.Context, peerID string, authorize localAuthorizer, src localAgentSource, dataDir string) (*http.Server, error) {
	activity := src.activity
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if local, _ := r.Context().Value(agentSocketContextKey{}).(bool); !local {
			http.Error(w, "Unix socket required", http.StatusForbidden)
			return
		}
		info := localAgentInfo{PeerID: peerID, Services: src.names()}
		if r.Method == http.MethodGet && r.URL.Path == "/info" {
			if activity != nil {
				for _, a := range activity() {
					name, err := caller.ParseAgentName(a.Name)
					if err != nil {
						continue
					}
					if caller.ValidRuntime(a.Runtime) {
						if info.Runtimes == nil {
							info.Runtimes = map[caller.AgentName]string{}
						}
						info.Runtimes[name] = a.Runtime
					}
					if caller.ValidModel(a.Model) {
						if info.Models == nil {
							info.Models = map[caller.AgentName]string{}
						}
						info.Models[name] = a.Model
					}
					if caller.ValidIsolation(a.Isolation) {
						if info.Isolations == nil {
							info.Isolations = map[caller.AgentName]string{}
						}
						info.Isolations[name] = a.Isolation
					}
					if a.Drain != nil {
						if info.Draining == nil {
							info.Draining = map[caller.AgentName]drainMark{}
						}
						info.Draining[name] = *a.Drain
					}
					if a.State == activityUnavailable {
						if info.Unavailable == nil {
							info.Unavailable = map[caller.AgentName]string{}
						}
						info.Unavailable[name] = a.Unavailable
					}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(info)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/agents/drain/wait" && src.drains != nil {
			serveDrainWait(w, r, src.drains(), dataDir)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == reloadPath && src.reload != nil {
			serveReload(w, r, src.reload)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == checkPath && src.check != nil {
			serveCheck(w, r, src.check)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/agents" && activity != nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(localAgentsActivity{Agents: activity()})
			return
		}
		// /a2a/<peer>/<name>[/.well-known/agent-card.json]
		rest, ok := strings.CutPrefix(r.URL.Path, "/a2a/"+info.PeerID+"/")
		segment, sub, _ := strings.Cut(rest, "/")
		name, err := caller.ParseAgentName(segment)
		var proxy *httputil.ReverseProxy
		if err == nil {
			proxy = src.proxy(name)
		}
		backendPath, allowedMethod := "/", http.MethodPost
		switch {
		case !ok || proxy == nil:
			http.NotFound(w, r)
			return
		case sub == "":
		case sub == ".well-known/agent-card.json":
			backendPath, allowedMethod = "/.well-known/agent-card.json", http.MethodGet
		default:
			http.NotFound(w, r)
			return
		}
		if r.Method != allowedMethod {
			w.Header().Set("Allow", allowedMethod)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// A hosted agent's call carries its task's token (taskNetwork),
		// which the node checks in place of its own credential.
		var callerToken string
		if v := r.Header.Get(api.HeaderMeshAuthentication); v != "" {
			bearer, ok := strings.CutPrefix(v, "Bearer ")
			if !ok || strings.TrimSpace(bearer) == "" {
				http.Error(w, "local agent authorization failed", http.StatusForbidden)
				return
			}
			callerToken = strings.TrimSpace(bearer)
		}
		task, err := authorize(r.Context(), name.String(), r.Method, backendPath, callerToken)
		if err != nil {
			log.Printf("local agent %s refused: %v", name, err)
			http.Error(w, "local agent authorization failed", http.StatusForbidden)
			return
		}
		// Socket permissions establish the owner; caller-controlled peer/biscuit
		// headers are never an identity source for this API.
		req := r.Clone(r.Context())
		for key := range req.Header {
			lower := strings.ToLower(key)
			if lower == "authorization" || lower == "cookie" || lower == strings.ToLower(api.HeaderPeerID) || strings.HasPrefix(lower, "x-mesh-") {
				req.Header.Del(key)
			}
		}
		req.Header.Set(api.HeaderPeerID, info.PeerID)
		// As the node does for a call from another node: the task the
		// caller's token is for, which the agent takes the delegation depth
		// from (senderOf).
		if task != "" {
			req.Header.Set(api.HeaderMeshTask, task)
		}
		req.URL.Path = backendPath
		req.URL.RawPath = ""
		proxy.ServeHTTP(w, req)
	})
	listener, err := listenAgentSocket(filepath.Join(dataDir, localAgentSocketName))
	if err != nil {
		return nil, err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second, ConnContext: func(ctx context.Context, c net.Conn) context.Context {
		return context.WithValue(ctx, agentSocketContextKey{}, c.LocalAddr().Network() == "unix")
	}}
	refuseAgentRuns(server, "local agent API")
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("local agent API: %v", err)
		}
	}()
	go func() { <-ctx.Done(); _ = server.Close() }()
	return server, nil
}

// reloadPath is where a node takes a reload. It names the version of the
// request: a node takes only requests whose every setting it knows
// (serveReload), and nodes from before that check took /agents/reload, so
// a command never sends one of them a change it would save in part. Nodes
// that took /agents/reload/v2 copy a definition to a fixed name, whatever
// the agent's settings name (definitionCopyOf).
const reloadPath = "/agents/reload/v3"

// maxReloadRequest bounds the body of a reload request.
const maxReloadRequest = 1 << 20

// serveReload answers POST reloadPath: 200 with what the node did, or
// with a reloadError, 400 when the request cannot be read and 413 when it
// is too large (refused: nothing for a restart to fix), 409 when an agent
// it would stop is busy, 422 when a check failed or the request has a
// setting the node does not know (the node changed nothing in any of
// these) and 500 when it is partly changed.
func serveReload(w http.ResponseWriter, r *http.Request, reload func(reloadRequest) (reloadAnswer, error)) {
	refuse := func(status int, kind, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(reloadError{Kind: kind, Err: msg})
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxReloadRequest+1))
	switch {
	case err != nil:
		refuse(http.StatusBadRequest, reloadRefused, "the node cannot read the change: "+err.Error())
		return
	case len(body) > maxReloadRequest:
		refuse(http.StatusRequestEntityTooLarge, reloadRefused, "the change is too large for the node")
		return
	}
	var req reloadRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	// A setting the node does not know would be left out of what it saves
	// and serves: it refuses the change, and the command restarts it with
	// the settings instead. Only that answer leads to a restart.
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if strings.HasPrefix(err.Error(), "json: unknown field ") {
			refuse(http.StatusUnprocessableEntity, reloadUnsupported, "the node does not know a setting in the change: "+err.Error())
		} else {
			refuse(http.StatusBadRequest, reloadRefused, "the node cannot read the change: "+err.Error())
		}
		return
	}
	if dec.More() {
		refuse(http.StatusBadRequest, reloadRefused, "the node cannot read the change: more than one value")
		return
	}
	answer, err := reload(req)
	if errors.Is(err, errReloadNotHere) {
		// As a node from before reloads: the command restarts it.
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	var rerr *reloadError
	switch {
	case err == nil:
		_ = json.NewEncoder(w).Encode(answer)
		return
	case !errors.As(err, &rerr):
		rerr = &reloadError{Kind: reloadPartial, Err: err.Error()}
	}
	status := map[string]int{reloadBusy: http.StatusConflict, reloadRefused: http.StatusUnprocessableEntity}[rerr.Kind]
	if status == 0 {
		status = http.StatusInternalServerError
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(rerr)
}

// authorizeLocalAgent checks the provider with public policy primitives, then
// asks the existing Mesh sidecar to evaluate invocation policy. No self-dial or
// internal Mesh types are needed. The request is built from trusted inputs only,
// and the caller's credential is the node's own unless callerToken, a task's
// token, narrows it: the sidecar then refuses a token that is revoked, expired
// or does not allow the call. It returns the name of the task callerToken
// is for, which the sidecar has verified with it.
func authorizeLocalAgent(ctx context.Context, node *meshnode.AgentMeshNode, cfg *meshnode.NodeConfigComplete, name, method, path string, authorization *http.Client, callerToken string) (task string, err error) {
	token := node.GetIdentity()
	claims, err := node.VerifyLocalBiscuit(token)
	if err != nil {
		return "", err
	}
	if claims.NodePeerID != node.Host.ID().String() || !slices.Contains(claims.Roles, api.RoleNode) {
		return "", fmt.Errorf("local credential is not this node's identity")
	}
	// Bound this adapter's evaluation as well as the sidecar request. Mesh's
	// verifier above validates the credential and its attenuation blocks first.
	timeout := node.BiscuitTimeout
	if timeout <= 0 {
		timeout = time.Second
	}
	newAuthorizer := func() (biscuit.Authorizer, error) {
		return claims.Biscuit.Authorizer(claims.VerifyingKey, biscuit.WithWorldOptions(
			datalog.WithMaxDuration(timeout), datalog.WithMaxFacts(1000), datalog.WithMaxIterations(100),
		))
	}
	auth, err := newAuthorizer()
	if err != nil {
		return "", err
	}
	auth.AddFact(api.PublishFact(api.ServiceTypeStringA2A, name))
	node.MeshPolicyMu.RLock()
	for _, rule := range node.MeshPolicyRules {
		auth.AddRule(rule)
	}
	node.MeshPolicyMu.RUnlock()
	for _, policy := range api.PublishPolicies {
		auth.AddPolicy(policy)
	}
	if err := auth.Authorize(); err != nil {
		return "", fmt.Errorf("local provider lacks publish permission: %w", err)
	}
	if cfg != nil && len(cfg.EgressRequireLabels) > 0 {
		check, err := api.LabelCheck(cfg.EgressRequireLabels)
		if err != nil {
			return "", err
		}
		// The floor checks credential-attested labels, separately from rules
		// that the current mesh policy may derive for publish permission.
		labels, err := newAuthorizer()
		if err != nil {
			return "", err
		}
		labels.AddCheck(check)
		labels.AddPolicy(api.AllowIfTruePolicy)
		if err := labels.Authorize(); err != nil {
			return "", fmt.Errorf("local provider does not meet the configured label floor: %w", err)
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, "http://agentmesh/ext_authz"+path, nil)
	if err != nil {
		return "", err
	}
	credential := base64.StdEncoding.EncodeToString(token)
	if callerToken != "" {
		credential = callerToken
	}
	req.Header.Set(api.HeaderMeshBiscuit, credential)
	req.Header.Set(api.HeaderMeshTargetService, "a2a://"+name)
	response, err := authorization.Do(req)
	if err != nil {
		return "", fmt.Errorf("local invocation authorization unavailable: %w", err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("local invocation authorization refused: HTTP %d", response.StatusCode)
	}
	if callerToken == "" {
		return "", nil
	}
	raw, err := decodeToken(callerToken)
	if err != nil {
		return "", err
	}
	caller, err := node.VerifyLocalBiscuit(raw)
	if err != nil {
		return "", err
	}
	return caller.InnermostTaskName(), nil
}

// decodeToken reads a token as the node hands it out: a Biscuit in base64.
func decodeToken(token string) ([]byte, error) {
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		if raw, err := enc.DecodeString(token); err == nil && len(raw) > 0 {
			return raw, nil
		}
	}
	return nil, errors.New("the token is not base64")
}

// listenAgentSocket listens on the local agent API's socket at path.
func listenAgentSocket(path string) (net.Listener, error) { return listenSocket(path, "agent API") }

// listenSocket listens on the Unix socket at path, only for this node's
// user. A socket left there by a process that ended makes way; anything
// else there, a socket another process listens on (what names its API) or
// a file that is no socket, is left as it is and refused.
func listenSocket(path, what string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			conn.Close()
			return nil, fmt.Errorf("another %s is listening on %s", what, path)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("check the socket at %s: %w", path, err)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

// duplicateAgentChecks are the delays before each look for another node
// serving the same agent name; the first look may run before the mesh has
// heard from other nodes.
var duplicateAgentChecks = []time.Duration{15 * time.Second, 2 * time.Minute}

// warnDuplicateAgent logs once when another node on the network also serves
// an agent named name, such as a separate agent node left from an earlier
// setup. Callers then reach whichever node discovery returns first.
func warnDuplicateAgent(ctx context.Context, self, name string, discover func(context.Context) ([]*api.DiscoveredProvider, error)) {
	for _, delay := range duplicateAgentChecks {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		lookCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		providers, err := discover(lookCtx)
		cancel()
		if err != nil {
			continue
		}
		var others []string
		for _, p := range providers {
			if p.GetSrvName() == name && p.GetPeerId() != self && !slices.Contains(others, p.GetPeerId()) {
				others = append(others, p.GetPeerId())
			}
		}
		if len(others) > 0 {
			log.Printf("warning: another node on your network also serves a2a://%s (peer %s); stop it with 'agentiscaled down -data-dir <its directory>' or give this agent another name with 'agentiscaled agent rename %s NEW'", name, strings.Join(others, ", "), name)
			return
		}
	}
}
