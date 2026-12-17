package node

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	meshnode "github.com/google/agentmesh/export/node"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// `agentiscaled launched` runs a node that the control service started for
// its owner, on a machine that keeps nothing between starts, and stops it
// again once it has no work:
//
//   - It joins with a launch token from the control service, good for one
//     node and a short while, as a new node each time: a fresh key, enrolled
//     for that start alone, which the network removes when the launch
//     expires. No identity is saved, so a copy of the machine's disk holds
//     no credential.
//   - Its agents, and what they keep (their configuration and runtime
//     settings), come from the state archive the control service stores for
//     it (statearchive.go), restored at the start and saved at the end. The
//     control service's answer to the token names the agents, which replace
//     the archive's. Each agent works in a new directory of its own.
//   - With -agent-user, the agents run as a user of their own, which cannot
//     read the node's data directory (agentuser.go).
//   - It stops once no agent has run a task for -idle-exit, before its
//     launch expires, or when told to (SIGTERM), and saves its state.
//   - It takes GitHub events only when the control service reads and posts
//     GitHub for it, so it never holds a GitHub token (relayOnly).
//   - A network that halts it ends it, rather than leaving it waiting.

// launchTokenEnv holds the launch token when -token-path names no file. The
// node clears it at once, so that no agent run inherits it.
const launchTokenEnv = "AGENTISCALE_LAUNCH_TOKEN"

// The launched node's timings.
var (
	// launchIdleExit is how long a launched node waits for a task by
	// default before it stops.
	launchIdleExit = 15 * time.Minute
	// launchExpiryMargin is taken off the launch's end: the node stops by
	// then, while its credential still lets it save its state.
	launchExpiryMargin = 5 * time.Minute
	// launchSaveWait bounds saving the state once the node has stopped.
	launchSaveWait = time.Minute
)

// launchAnswer is the control service's answer to a launch token: the join
// answer, with the node's agents, which replace the archive's when given,
// and the link to read its state archive, none when it has none yet.
type launchAnswer struct {
	joinAnswer
	Agents []agentConfig `json:"agents"`
	State  *stateLink    `json:"state,omitempty"`
}

// RunLaunched is `agentiscaled launched`.
func RunLaunched(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("launched", flag.ContinueOnError)
	control := fs.String("control", defaultControl, "URL of the agentiscale control service")
	tokenPath := fs.String("token-path", "", "File holding the launch token from the control service (default: the "+launchTokenEnv+" variable)")
	dataDir := fs.String("data-dir", flagDataDir(), "Data directory of the node; what it held of a former start is replaced with the saved state")
	agentUserName := fs.String("agent-user", "", "Run the agents as this user, which cannot read the data directory (needs the node to run as root)")
	workDir := fs.String("work-dir", "", "Directory under which each agent gets a new one to work in (default: work in the agent user's home, else in this user's)")
	idle := fs.Duration("idle-exit", launchIdleExit, "Stop once no agent has run a task for this long; 0 never stops for that")
	listen := fs.String("listen", "/ip4/0.0.0.0/udp/5001/quic-v1,/ip4/0.0.0.0/tcp/5002", "Comma-separated libp2p listen addresses")
	logLevel := fs.String("log-level", "info", "Log level (debug, info, warn, error)")
	machineName := fs.String("hostname", defaultMachineName(), "Name of this machine in your network's member list")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("launched takes no arguments, got %q", fs.Args())
	}
	token, err := launchToken(*tokenPath)
	if err != nil {
		return err
	}
	if *agentUserName != "" {
		u, err := lookupAgentUser(*agentUserName)
		if err != nil {
			return err
		}
		if err := useAgentUser(u, *dataDir); err != nil {
			return err
		}
		log.Printf("agents run as %s (uid %d)", u.Name, u.UID)
	} else if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		return err
	}
	if *workDir == "" {
		home, err := os.UserHomeDir()
		if a := agentUser.Load(); a != nil {
			home, err = a.Home, nil
		}
		if err != nil {
			return fmt.Errorf("-work-dir: %w", err)
		}
		*workDir = filepath.Join(home, "work")
	}
	l := launch{control: strings.TrimSuffix(*control, "/"), dataDir: *dataDir, workDir: *workDir, machineName: *machineName}
	priv, answer, err := l.enroll(ctx, token)
	if err != nil {
		return err
	}
	defer l.forgetIdentity()
	dirs := currentStateDirs(l.dataDir)
	if err := restoreState(ctx, answer.State, dirs); err != nil {
		return fmt.Errorf("restore the node's state: %w", err)
	}
	s, err := l.settings(answer, priv, *listen, *logLevel)
	if err != nil {
		return err
	}
	c := s.config(l.dataDir)
	c.idleExit, c.relayOnly, c.haltExits = *idle, true, true
	runCtx := ctx
	if end, err := time.Parse(time.RFC3339, answer.ExpiresAt); err == nil {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithDeadline(ctx, end.Add(-launchExpiryMargin))
		defer cancel()
	}
	runErr := run(runCtx, c)
	// The node has stopped, its agents with it: their state is still.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchSaveWait)
	defer cancel()
	inbox := inboxClient{control: l.control, network: answer.NetworkID, priv: priv, http: httpClient}
	saveErr := saveState(saveCtx, dirs, inbox.stateSaveLink)
	return errors.Join(runErr, saveErr)
}

// launchToken reads the launch token from path, or else from
// launchTokenEnv, which it clears.
func launchToken(path string) (string, error) {
	token := os.Getenv(launchTokenEnv)
	os.Unsetenv(launchTokenEnv)
	if path != "" {
		var err error
		if token, err = readSecret(path); err != nil {
			return "", err
		}
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return "", fmt.Errorf("no launch token: pass -token-path or set %s", launchTokenEnv)
	}
	return token, nil
}

// launch is one start of a launched node.
type launch struct {
	control     string
	dataDir     string
	workDir     string
	machineName string
}

// enroll enrolls the node anew with token: it drops any identity a former
// start left, makes a new key, and has the control service admit it for
// this launch. It returns the key and the control service's answer.
func (l launch) enroll(ctx context.Context, token string) (crypto.PrivKey, launchAnswer, error) {
	if err := l.forgetIdentity(); err != nil {
		return nil, launchAnswer{}, err
	}
	store, err := meshnode.NewStore(l.dataDir)
	if err != nil {
		return nil, launchAnswer{}, fmt.Errorf("open store: %w", err)
	}
	defer store.Close()
	priv := meshnode.GetOrGenerateKey(store)
	peerID, err := peer.IDFromPrivateKey(priv)
	if err != nil {
		return nil, launchAnswer{}, err
	}
	answer, err := enrollLaunch(ctx, l.control, token, peerID.String(), l.machineName)
	if err != nil {
		return nil, launchAnswer{}, err
	}
	log.Printf("launch token accepted for network %s; this node is removed at %s", answer.NetworkID, answer.ExpiresAt)
	c := config{control: l.control, dataDir: l.dataDir, joined: &answer.joinAnswer}
	options, err := nodeOptions(c, store, priv)
	if err != nil {
		return nil, launchAnswer{}, err
	}
	if _, err := enroll(ctx, c, store, priv, options); err != nil {
		return nil, launchAnswer{}, err
	}
	return priv, answer, nil
}

// forgetIdentity removes the node's store, which holds its key and
// credential, and any halt a former start recorded: a launched node keeps
// no identity between starts.
func (l launch) forgetIdentity() error {
	for _, name := range []string{meshnode.StoreFile, haltFile} {
		if err := os.Remove(filepath.Join(l.dataDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("drop the former identity: %w", err)
		}
	}
	return nil
}

// settings are the node's settings for this start, saved: the restored
// ones, with the agents the control service named, if it named any, each
// with a new directory of its own to work in.
func (l launch) settings(answer launchAnswer, priv crypto.PrivKey, listen, logLevel string) (settings, error) {
	s, err := loadSettings(l.dataDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return s, fmt.Errorf("restored settings: %w", err)
	}
	if answer.Agents != nil {
		s.Agents = answer.Agents
	}
	peerID, err := peer.IDFromPrivateKey(priv)
	if err != nil {
		return s, err
	}
	s.Control, s.Listen, s.LogLevel, s.MachineName = l.control, listen, logLevel, l.machineName
	s.BindAddr, s.BindAddrChosen, s.APITokenPath = "", false, ""
	s.PeerID, s.NetworkID, s.MeshURL = peerID.String(), answer.NetworkID, answer.MeshURL
	for i := range s.Agents {
		a := &s.Agents[i]
		a.Name = a.effectiveName()
		if err := agentIDError(a.ID); err != nil {
			return s, fmt.Errorf("agent %s: %w", caller.ShownAgentName(a.Name), err)
		}
		// Workspaces are not kept: each start works from nothing.
		a.Dir = filepath.Join(l.workDir, agentKeyDir(a.stateKey()))
		if err := os.RemoveAll(a.Dir); err != nil {
			return s, err
		}
		if err := os.MkdirAll(a.Dir, 0o700); err != nil {
			return s, err
		}
		if err := handToAgent(a.Dir); err != nil {
			return s, err
		}
	}
	if err := agentsTogether(s.Agents, l.dataDir); err != nil {
		return s, err
	}
	return s, saveSettings(l.dataDir, s)
}

// enrollLaunch asks the control service to admit this node, as peerID, with
// a launch token. The token admits one node only, so the same token is
// sent again, for the same peer, when the answer is lost or the network is
// still starting; the control service then answers as for the first
// request. A refusal is final.
func enrollLaunch(ctx context.Context, control, token, peerID, machineName string) (launchAnswer, error) {
	body := map[string]string{"launch_token": token, "peer_id": peerID}
	if machineName != "" {
		body["machine_name"] = machineName
	}
	deadline := time.Now().Add(enrollWait)
	for {
		var answer launchAnswer
		status, err := postJoinTo(ctx, control+"/v1/enroll/launch", "", body, &answer, &answer.joinAnswer)
		retry := status == 0 || status == http.StatusServiceUnavailable || status >= 500
		if err == nil || !retry || ctx.Err() != nil || time.Now().After(deadline) {
			return answer, err
		}
		log.Printf("enroll: %v; trying again", err)
		select {
		case <-ctx.Done():
			return answer, ctx.Err()
		case <-time.After(enrollRetry):
		}
	}
}

// stateSaveLink asks the control service for a link to save the node's
// state archive, of size bytes with the SHA-256 sum, signed with the node's
// key as the inbox's calls are.
func (c inboxClient) stateSaveLink(ctx context.Context, size int64, sum string) (stateLink, error) {
	var out stateLink
	_, err := c.call(ctx, "/v1/node-state/save", func(pid string, ts int64) []byte {
		return fmt.Appendf(nil, "agentiscale-node-state-save\n%s\n%s\n%d\n%d\n%s", c.network, pid, ts, size, sum)
	}, map[string]any{"size": size, "sha256": sum}, &out)
	if err == nil && out.URL == "" {
		err = errors.New("control service: save answer without a link")
	}
	return out, err
}
