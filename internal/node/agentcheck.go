package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
)

// An os agent's CLI runs only in the node's sandbox, its checks too, and
// only the running node prepares that sandbox (claimSandbox). So a
// command that checks such an agent, as agent add does before it saves
// it, asks the node to run the checks (checkPath). With no node to ask,
// the node runs them as it starts the agent.

// checkPath is where the node checks an agent's CLI for a command.
const checkPath = "/agents/check/v1"

// maxCheckRequest bounds the body of a check request.
const maxCheckRequest = 1 << 20

// checkTimeout bounds a check the command asks for: the CLI's version and
// sign-in, each bounded by the runtime.
var checkTimeout = 2 * time.Minute

// checkRequest is the agent a command asks the node to check, as the
// command would save it.
type checkRequest struct {
	Agent agentConfig `json:"agent"`
}

// agentCheck is what the node found: Err, why the agent's runtime can't
// run, and whether the agent is signed in.
type agentCheck struct {
	Err      string `json:"err,omitempty"`
	SignedIn bool   `json:"signed_in"`
}

// checkedInNode says whether a command checks agent a through the node:
// a runs at os, which this node can hold, and this process is not the
// node.
func checkedInNode(a agentConfig, dataDir string) bool {
	return a.isolation() == isolationOS && checkIsolation(a) == nil && sandboxOwned(dataDir) != nil
}

// checkHere checks agent a's runtime and sign-in, in this node's sandbox
// for an os agent, as the node does when it starts a, with the node's egress
// proxy. Only the running node checks an os agent (checkedInNode).
func checkHere(ctx context.Context, a agentConfig, dataDir string, egress *nodeEgress) agentCheck {
	spec, ok := runtimes[a.Runtime]
	if !ok {
		return agentCheck{Err: fmt.Sprintf("agent runtime %q: unknown", a.Runtime)}
	}
	pinned, err := agentPins(a, dataDir)
	if err != nil {
		return agentCheck{Err: err.Error()}
	}
	env := a.ownerVars(pinned)
	// newRuntime refuses an agent the node can't hold at its level before
	// any check of its CLI runs; then nothing else is checked either.
	if err := agentIsolationError(a); err != nil {
		return agentCheck{Err: err.Error()}
	}
	// An os agent's runs need the node's egress proxy: the check asks the
	// node's own, which its runs would use, so the two never disagree.
	if a.isolation() == isolationOS {
		if _, err := egress.proxy(); err != nil {
			return agentCheck{Err: fmt.Sprintf("agent %s can't run at -isolation os: %v", caller.QuotedAgentName(a.effectiveName()), err)}
		}
	}
	var check agentCheck
	if _, err := a.newRuntime(ctx, dataDir, env); err != nil {
		check.Err = err.Error()
	}
	check.SignedIn = spec.signedIn == nil || spec.signedIn(a.Command, agentProfileDir(dataDir, a.stateKey()), a.checkedPolicy(dataDir, nil), env)
	return check
}

// serveCheck answers POST checkPath: 200 with the agentCheck, or 400 when
// the request can't be read.
func serveCheck(w http.ResponseWriter, r *http.Request, check func(context.Context, agentConfig) agentCheck) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxCheckRequest+1))
	if err != nil || len(body) > maxCheckRequest {
		http.Error(w, "the node cannot read the check", http.StatusBadRequest)
		return
	}
	var req checkRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "the node cannot read the check: "+err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(check(r.Context(), req.Agent))
}

// errNoNodeToCheck is askNodeCheck's answer when no node took the check.
var errNoNodeToCheck = errors.New("no node running from this data directory to check the agent's CLI")

// askNodeCheck asks the node running from dataDir to check agent a, whose
// command is the CLI's absolute path. Its error is errNoNodeToCheck when
// no node took the request.
func askNodeCheck(ctx context.Context, dataDir string, a agentConfig) (agentCheck, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	client := nodeclient.SocketClient(filepath.Join(dataDir, localAgentSocketName))
	defer client.CloseIdleConnections()
	body, err := json.Marshal(checkRequest{Agent: a})
	if err != nil {
		return agentCheck{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://agentiscaled"+checkPath, bytes.NewReader(body))
	if err != nil {
		return agentCheck{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" || noNodeListens(err) || errors.Is(err, os.ErrPermission) {
			return agentCheck{}, errNoNodeToCheck
		}
		return agentCheck{}, fmt.Errorf("the node's check of the agent's CLI: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		// A node that checks no agent for a command, as one from before
		// these checks: it checks the agent as it starts it.
		return agentCheck{}, errNoNodeToCheck
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return agentCheck{}, fmt.Errorf("the node's check of the agent's CLI: %s: %s", resp.Status, bytes.TrimSpace(msg))
	}
	var check agentCheck
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&check); err != nil {
		return agentCheck{}, fmt.Errorf("the node's check of the agent's CLI: %w", err)
	}
	return check, nil
}
