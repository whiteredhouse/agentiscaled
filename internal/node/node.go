package node

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/agentmesh/api"
	meshnode "github.com/google/agentmesh/export/node"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
	"github.com/whiteredhouse/agentiscaled/internal/runproc"
)

type config struct {
	controlPlane       string
	bootstrapTokenPath string
	control            string
	joinCodePath       string
	// oidcTokenPath holds an OIDC token from a workload the owner trusts
	// (a GitHub Actions job or an AWS IAM role), which enrolls a node into
	// networkID.
	oidcTokenPath string
	dataDir       string
	configFile    string
	bindAddr      string
	apiTokenPath  string
	listen        string
	logLevel      string
	// agents are the agents the node offers to the network, each under
	// its own name.
	agents      []agentConfig
	machineName string
	// networkID is the network the node joined, which it asks the control
	// service about when it cannot reach it.
	networkID string

	// agentsFromSettings says agents are the ones of the node's settings
	// ('agentiscaled run'), which a reload changes, and not ones given on
	// the command line (-agent).
	agentsFromSettings bool

	// signInToken is the owner's access token during `agentiscaled up`.
	// It lives in memory for enrollment only and is never stored.
	signInToken string

	// Options of `agentiscaled run` for a node on a machine that runs it
	// only while there is work. idleExit stops the node once none of its
	// agents has run a task, and the trigger inbox has held no event, for
	// that long; 0 never does. relayOnly takes GitHub events only when the
	// control service reads and posts GitHub for the node
	// (triggerInbox.relayOnly). haltExits ends the node when its network
	// halts it, rather than waiting halted for its owner to reset it.
	idleExit  time.Duration
	relayOnly bool
	haltExits bool
}

// halt records h and, for a node that exits when halted (haltExits),
// returns it as the error; else waits as a halted node.
func (c config) halt(ctx context.Context, h nodeHalt) error {
	if !c.haltExits {
		return halt(ctx, c.dataDir, h)
	}
	if err := saveHalt(c.dataDir, h); err != nil {
		log.Printf("save %s: %v", haltFile, err)
	}
	return errors.New(h.Message)
}

// defaultControl is agentiscale's hosted control service.
const defaultControl = "https://control.agentiscale.net"

// ReleaseVersion is the version reported by the node to agent runtimes.
var ReleaseVersion = "dev"

// RunForeground starts the node using the original top-level flags.
func RunForeground(ctx context.Context) error {
	var c config
	fs := flag.CommandLine
	agent := foregroundFlags(fs, &c)
	flag.Parse()
	if err := cli.ResolveFlags(fs); err != nil {
		return err
	}
	if a, err := agent(); err != nil {
		return err
	} else if a != nil {
		c.agents = []agentConfig{*a}
	}
	// A join code is redeemed at a control service, the hosted one unless
	// told otherwise. Without one, a node given --control-plane and
	// --bootstrap-token-path talks to its mesh alone.
	if c.control == "" && (c.joinCodePath != "" || c.oidcTokenPath != "") {
		c.control = defaultControl
	}
	return run(ctx, c)
}

// foregroundFlags registers the flags of a node run without a command.
func foregroundFlags(fs *flag.FlagSet, c *config) (agent func() (*agentConfig, error)) {
	nodeFlags(fs, c)
	agent = agentFlags(fs)
	fs.StringVar(&c.controlPlane, "control-plane", "", "https URL of the network's mesh (agentmesh-one)")
	fs.StringVar(&c.bootstrapTokenPath, "bootstrap-token-path", "", "File holding the bootstrap token; used only when the node has no identity yet")
	fs.StringVar(&c.control, "control", "", "URL of the agentiscale control service (default with --join-code-path or --oidc-token-path: "+defaultControl+")")
	return agent
}

// nodeFlags registers the flags that configure a running node, shared by the
// foreground mode and `agentiscaled up`.
func nodeFlags(fs *flag.FlagSet, c *config) {
	fs.StringVar(&c.joinCodePath, "join-code-path", "", "File holding a join code from your network; used only when the node has no identity yet")
	fs.StringVar(&c.oidcTokenPath, "oidc-token-path", "", "File holding an OIDC token whose audience is the control service URL followed by /networks/ and the --network ID, from a GitHub Actions workflow or AWS IAM role your network trusts; used only when the node has no identity yet")
	fs.StringVar(&c.networkID, "network", "", "ID of the network to join: the one an --oidc-token-path token is for, or, when you sign in, one of your networks other than your first")
	nodestate.DataDirFlagsVar(fs, &c.dataDir, "Directory for the node's key, identity and socket")
	fs.StringVar(&c.configFile, "config", "", "Optional agentmesh-node.yaml (static services, labels)")
	fs.StringVar(&c.bindAddr, "bind-addr", "", "Local TCP address, such as "+legacyBindAddr+", on which the node also serves its API and MCP over Streamable HTTP (default: only its Unix socket)")
	fs.StringVar(&c.apiTokenPath, "api-token-path", "", "File holding the bearer token for the TCP node API (default <data-dir>/api-token, generated if missing)")
	fs.StringVar(&c.listen, "listen", "/ip4/0.0.0.0/udp/5001/quic-v1,/ip4/0.0.0.0/tcp/5002", "Comma-separated libp2p listen addresses")
	fs.StringVar(&c.logLevel, "log-level", "info", "Log level (debug, info, warn, error)")
	fs.StringVar(&c.machineName, "hostname", defaultMachineName(), "Name of this machine in your network's member list")
}

// agentConfig is an agent the node offers: what `agent add` saves for it.
type agentConfig struct {
	// Runtime runs the agent's tasks (codex, claude).
	Runtime string `json:"runtime"`
	// Name is the agent's service name in the network, a2a://<name>,
	// which `agent set -name` changes.
	Name string `json:"name"`
	// ID keys the node's state of the agent (agentStateDir): its private
	// profile, definition copy, drain and delivery history. `agent add`
	// picks it once (newAgentID) and it never changes, so a rename keeps
	// the agent's state where it is. An agent saved before IDs has none
	// and its name for key (stateKey) until `agent set` saves that as its
	// ID.
	ID string `json:"id,omitempty"`
	// UID is the agent's ID in the network, which the node publishes with
	// it (caller.AgentIDMetadataKey) and the network's access rules name:
	// random, made when `agent add` adds the agent or sets it up anew
	// (-replace), and kept by `agent set` and renames. Unlike ID, which an
	// agent added later under the same name takes again so that it finds
	// that name's state, no other agent ever gets it, so access given to
	// this agent never passes to another. An agent saved before UIDs gets
	// one when the node next starts (saveAgentUIDs) or `up` or `agent set`
	// saves it.
	UID string `json:"uid,omitempty"`
	// Dir is the directory the agent works in.
	Dir string `json:"dir"`
	// Command is the agent CLI, as an absolute path once checked.
	Command string `json:"command,omitempty"`
	// Args are the arguments Command takes, for an acp agent, which starts
	// on stdio with them.
	Args []string `json:"args,omitempty"`
	// Description replaces the runtime's on the agent's card.
	Description string `json:"description,omitempty"`
	// Definition is the node's copy of the subagent definition the agent
	// was given (agentDefinition), which `agent add` takes. The node reads
	// it only from the agent's state (definitionCopy), whatever directory
	// this names.
	Definition string `json:"definition,omitempty"`
	// Model is the model the agent asks its runtime for (-model), which
	// wins over its definition's; empty for the definition's or the
	// runtime's default. An acp agent chooses it in each session by its
	// model configuration option (acpRuntime.chooseModel).
	Model string `json:"model,omitempty"`
	// ACP runs the runtime's CLI as its own ACP agent (-acp), such as
	// grok's `grok agent stdio`, on the acp runtime: Command and Args are
	// that command line, and the agent keeps its runtime's name and
	// configuration of the owner (ownerVars), such as GROK_HOME.
	ACP bool `json:"acp,omitempty"`
	// What the agent may not take from Dir or the owner; it takes all when
	// these are unset (agentPolicy).
	IgnoreDirInstructions bool `json:"ignore_dir_instructions,omitempty"`
	IgnoreDirSkills       bool `json:"ignore_dir_skills,omitempty"`
	OwnConfig             bool `json:"own_config,omitempty"`
	// NoNetwork keeps the agent's tasks from calling the network's other
	// agents: the node gives its runs no agentiscale-network server and no
	// token (-network=false). Other agents can still call it.
	NoNetwork bool `json:"no_network,omitempty"`
	// Isolation is the level the owner chose for the agent (-isolation):
	// none, os or vm; "" for the default (agentConfig.isolation).
	Isolation string `json:"isolation,omitempty"`
	// Env locates the owner's configuration of the agent's runtime, such
	// as CODEX_HOME, as `agent add` found it (agentOwnerEnv).
	Env []string `json:"env,omitempty"`
}

// newRuntime makes the agent's runtime, which checks that it can run, with
// the agent's own configuration of it (env, agentConfig.ownerVars).
func (a agentConfig) newRuntime(ctx context.Context, dataDir string, env ownerSettings) (runtime, error) {
	// No process of the agent's CLI starts, not even a check of its
	// version, unless the node can hold the agent at its level (rule
	// I1, isolation.go).
	if err := agentIsolationError(a); err != nil {
		return nil, err
	}
	if a.runsACP() {
		return newACPRuntime(ctx, a, dataDir, "", env)
	}
	if a.Runtime == "opencode" {
		return newOpencodeRuntime(ctx, a.Command, a.Dir, a.policy())
	}
	if a.Runtime == "grok" {
		return newGrokRuntime(ctx, a.Command, a.Dir, a.policy(), !a.NoNetwork, env)
	}
	// An os agent's CLI is checked in its sandbox (sandboxedProbe).
	return runtimes[a.Runtime].new(a.Command, agentProfileDir(dataDir, a.stateKey()), a.checkedPolicy(dataDir, nil), env)
}

// runsACP reports whether the agent runs on the acp runtime: an acp agent,
// or one of another runtime run as its CLI's ACP agent (ACP).
func (a agentConfig) runsACP() bool { return a.Runtime == "acp" || a.ACP }

// acpFlagUsage is -acp's usage in agent add and agent set.
const acpFlagUsage = "Run the runtime's CLI as its own ACP agent, on the acp runtime, instead of its headless runs: grok runs \"grok agent stdio\", which can take -model (-command replaces that line)"

// runtimeACPCommand is the command line that runs runtime rt's CLI as its
// ACP agent (-acp), or the error for a runtime whose CLI has none.
func runtimeACPCommand(rt string) (string, error) {
	if line := runtimes[rt].acpCommand; line != "" {
		return line, nil
	}
	if rt == "acp" {
		return "", errors.New("-acp: an acp agent runs on ACP already")
	}
	var have []string
	for _, name := range runtimeNames() {
		if runtimes[name].acpCommand != "" {
			have = append(have, name)
		}
	}
	return "", fmt.Errorf("-acp: %s has no ACP agent of its own (only %s has); run another ACP agent on acp: agentiscaled agent add acp -command \"my-agent acp\"", rt, strings.Join(have, ", "))
}

// shownRuntime is the agent's runtime as agent list shows it: an agent run
// as its CLI's ACP agent says so, such as "grok (acp)".
func (a agentConfig) shownRuntime() string {
	if a.ACP && a.Runtime != "acp" {
		return a.Runtime + " (acp)"
	}
	return a.Runtime
}

// modelRuntimeOf is the runtime whose rules a model the owner gives an
// agent of runtime rt follows (checkModel): acp's for one run as its CLI's
// ACP agent (acp), else rt's.
func modelRuntimeOf(rt string, acp bool) string {
	if acp {
		return "acp"
	}
	return rt
}

// modelRuntime is the runtime whose rules the model the owner gives a
// follows, wherever it is checked: agent add and set, the node's start and
// agent list (modelRuntimeOf).
func (a agentConfig) modelRuntime() string { return modelRuntimeOf(a.Runtime, a.ACP) }

// splitCommand splits the -command line of an agent that runs on the acp
// runtime (runsACP) into Command and Args; other agents take Command as it
// is.
func (a *agentConfig) splitCommand() error {
	if !a.runsACP() || len(a.Args) > 0 {
		return nil
	}
	program, args, err := splitACPCommand(a.Command)
	if err != nil {
		return err
	}
	a.Command, a.Args = program, args
	return nil
}

// effectiveName is the agent's name: its own, else the one the node gives
// an agent of its runtime and command (runtimeDefaultName). Everything that
// starts, checks or shows a saved agent uses this name.
func (a agentConfig) effectiveName() string {
	if a.Name != "" {
		return a.Name
	}
	if _, ok := runtimes[a.Runtime]; !ok {
		return ""
	}
	// Saved ACP agents keep the program apart from its arguments, so
	// Command is the program's whole path, spaces and all.
	return runtimeDefaultName(a.Runtime, a.Command)
}

// stateKey keys the agent's state in the node's data directory: its ID,
// or, for an agent with none, such as one of `run -agent`, its name.
func (a agentConfig) stateKey() string {
	if a.ID != "" {
		return a.ID
	}
	return a.effectiveName()
}

// keptAgentUID is the ID in the network of the agent a node run in the
// foreground without `up` serves (agentFlags), which has no settings to
// keep one in: kept in the agent's state directory, made at its first run,
// so that the agent keeps its ID, and its credentials and projects with it,
// over restarts.
func keptAgentUID(dataDir, key string) (string, error) {
	dir := agentStateDir(dataDir, key)
	path := filepath.Join(dir, "uid")
	if b, err := os.ReadFile(path); err == nil {
		if uid := strings.TrimSpace(string(b)); caller.ValidAgentID(uid) {
			return uid, nil
		}
		return "", fmt.Errorf("%s holds no agent ID; remove it for a new one", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	uid := newAgentUID()
	if err := os.WriteFile(path, []byte(uid+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("keep the agent's ID in the network: %w", err)
	}
	return uid, nil
}

// newAgentUID is a new agent's ID in the network (agentConfig.UID): 128
// random bits in hex.
func newAgentUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand.Read never fails
	}
	return hex.EncodeToString(b)
}

// newAgentID is the ID of a new agent named name next to agents: the name
// itself, so that its state reads as it did before IDs and an add retried
// after a sign-in finds the profile it signed in, unless another agent's
// state already has that key, such as one renamed from that name; then the
// name with the first free -2, -3 and so on.
func newAgentID(name string, agents []agentConfig) string {
	taken := map[string]bool{}
	for _, a := range agents {
		taken[a.stateKey()] = true
	}
	if !taken[name] {
		return name
	}
	for i := 2; ; i++ {
		suffix := fmt.Sprintf("-%d", i)
		base := name
		if len(base)+len(suffix) > 63 {
			base = strings.TrimRight(base[:63-len(suffix)], "-")
		}
		if id := base + suffix; !taken[id] {
			return id
		}
	}
}

func (a agentConfig) policy() agentPolicy {
	return agentPolicy{DirInstructions: !a.IgnoreDirInstructions, DirSkills: !a.IgnoreDirSkills, OwnerConfig: !a.OwnConfig}
}

func (a *agentConfig) setPolicy(p agentPolicy) {
	a.IgnoreDirInstructions, a.IgnoreDirSkills, a.OwnConfig = !p.DirInstructions, !p.DirSkills, !p.OwnerConfig
}

// agentFlags are the flags of the one agent a node run in the foreground
// without `up` may offer. The returned function gives that agent after the
// flags are parsed, or nil without -agent, or the error of an ACP command
// line it can't split.
func agentFlags(fs *flag.FlagSet) func() (*agentConfig, error) {
	var a agentConfig
	var policy agentPolicy
	fs.StringVar(&a.Runtime, "agent", "", "Serve an A2A agent to the network, run by this runtime ("+strings.Join(runtimeNames(), ", ")+"); empty serves none")
	fs.StringVar(&a.Dir, "agent-dir", "", "Directory the agent works in")
	fs.StringVar(&a.Command, "agent-command", "", "Command of the agent CLI (default: the runtime's, e.g. codex)")
	fs.StringVar(&a.Name, "agent-name", "", "Service name of the agent in the network (default: the runtime's)")
	fs.StringVar(&a.Description, "agent-description", "", "What the agent does, as other agents see it on its card (default: the runtime's)")
	fs.BoolVar(&policy.DirInstructions, "agent-dir-instructions", true, "Let the agent load the instruction files (AGENTS.md, CLAUDE.md) of -agent-dir; =false ignores them")
	fs.BoolVar(&policy.DirSkills, "agent-dir-skills", true, "Let the agent load the skills of -agent-dir; =false turns them off")
	fs.BoolVar(&policy.OwnerConfig, "agent-owner-config", true, "Run the agent with your own configuration of its runtime (sign-in, skills, plugins, MCP servers, settings and permissions); =false uses an isolated read-only configuration in -data-dir")
	fs.StringVar(&a.Isolation, "agent-isolation", "", isolationFlagUsage("-agent-owner-config"))
	network := fs.Bool("agent-network", true, networkFlagUsage("-agent-owner-config"))
	return func() (*agentConfig, error) {
		if a.Runtime == "" {
			return nil, nil
		}
		if a.Isolation != "" {
			if err := checkIsolationLevel("-agent-isolation", a.Isolation); err != nil {
				return nil, err
			}
		}
		a.setPolicy(policy)
		a.NoNetwork = !*network
		// It runs with the owner's configuration as this shell has it,
		// such as its CODEX_HOME (agentConfig.ownerVars).
		if _, ok := runtimes[a.Runtime]; ok {
			a.Env = agentOwnerEnv(a.Runtime, policy)
		}
		if a.Runtime == "acp" {
			// An empty command fails when the agent is checked.
			if err := a.splitCommand(); err != nil {
				return nil, fmt.Errorf("-agent-command: %w", err)
			}
		}
		a.Name = a.effectiveName()
		return &a, nil
	}
}

// defaultMachineName is the host name, without macOS's ".local".
func defaultMachineName() string {
	name, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(name, ".local")
}

// agentDirApart refuses an agent directory that contains the node's data
// directory or lies inside it. The agent's commands may read the whole agent
// directory, and the data directory holds the node's key, its API token and
// the agent's own sign-in.
func agentDirApart(agentDir, dataDir string) error {
	a, d := realAbs(agentDir), realAbs(dataDir)
	if within(d, a) || within(a, d) {
		return fmt.Errorf("-agent-dir %s and -data-dir %s overlap: the agent could read the node's key and the agent's sign-in. Keep the data directory outside the agent directory", agentDir, dataDir)
	}
	return nil
}

// realAbs is nodestate.RealAbs.
func realAbs(path string) string { return nodestate.RealAbs(path) }

// within says whether path is dir or inside it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// hostedAgent is an agent the node serves, with where it serves it.
type hostedAgent struct {
	agentConfig
	svc    *agentService
	target string
}

// agentsTogether checks what the node's agents must agree on, as the node
// checks it when it starts and the commands that change them before they
// save: each a name and ID of its own, and, when any runs with the owner's
// configuration, an agent.env the node can read, which only those agents
// take (agentConfig.ownerVars). The owner's configuration each takes is its
// own, so agents may differ in it.
func agentsTogether(agents []agentConfig, dataDir string) error {
	names := map[string]bool{}
	keys := map[string]bool{}
	uids := map[string]bool{}
	for _, a := range agents {
		name := a.effectiveName()
		if names[name] {
			return fmt.Errorf("two agents are named %s; each agent needs a name of its own", caller.QuotedAgentName(name))
		}
		names[name] = true
		if err := agentIDError(a.ID); err != nil {
			return fmt.Errorf("agent %s: %w; %s", caller.ShownAgentName(name), err, fixInSettings(dataDir))
		}
		if keys[a.stateKey()] {
			return fmt.Errorf("two agents have the id %s; each agent needs an id of its own: %s", caller.ShownAgentName(a.stateKey()), fixInSettings(dataDir))
		}
		keys[a.stateKey()] = true
		if a.UID == "" {
			continue
		}
		if !caller.ValidAgentID(a.UID) {
			return fmt.Errorf("agent %s: uid %q is not 1 to 128 letters, digits and ._- starting with a letter or digit; %s", caller.ShownAgentName(name), a.UID, fixInSettings(dataDir))
		}
		if uids[a.UID] {
			return fmt.Errorf("two agents have the uid %s; each agent needs a uid of its own: %s", a.UID, fixInSettings(dataDir))
		}
		uids[a.UID] = true
	}
	if slices.ContainsFunc(agents, func(a agentConfig) bool { return a.policy().OwnerConfig }) {
		if _, err := pinnedOwnerVars(dataDir); err != nil {
			return err
		}
	}
	return nil
}

// newAgents checks the agents' configuration before the node starts: each
// callable service needs a runtime that can run and a name of its own.
func newAgents(ctx context.Context, c *config, egress *nodeEgress) ([]*hostedAgent, error) {
	if len(c.agents) == 0 {
		return nil, nil
	}
	for i := range c.agents {
		c.agents[i].Name = c.agents[i].effectiveName()
	}
	if err := agentsTogether(c.agents, c.dataDir); err != nil {
		return nil, err
	}
	// agent.env pins a variable for every agent, over the one each was
	// saved with (ownerVars).
	pinned := map[string]string{}
	if slices.ContainsFunc(c.agents, func(a agentConfig) bool { return a.policy().OwnerConfig }) {
		if err := ownerEnv(ctx, c.dataDir); err != nil {
			return nil, err
		}
		var err error
		if pinned, err = pinnedOwnerVars(c.dataDir); err != nil {
			return nil, err
		}
	}
	var agents []*hostedAgent
	for i := range c.agents {
		svc, err := newAgent(ctx, &c.agents[i], c.dataDir, pinned, egress)
		if err != nil && ctx.Err() != nil {
			return nil, err // the node is stopping, not the agent failing
		}
		if err != nil {
			// One agent that can't start, such as one whose runtime
			// isn't signed in, leaves the node's other agents to start.
			log.Print(err)
			if svc, err = unavailableAgent(&c.agents[i], c.dataDir, err); err != nil {
				return nil, err
			}
		}
		agents = append(agents, &hostedAgent{agentConfig: c.agents[i], svc: svc})
	}
	return agents, nil
}

// unavailableAgent is the service of an agent the node couldn't start
// (newAgent) for why: it stays on the network under its name and ID,
// takes no channel's events, and fails each task with why, until the node
// starts again with that fixed.
func unavailableAgent(a *agentConfig, dataDir string, why error) (*agentService, error) {
	name, err := caller.ParseAgentName(a.effectiveName())
	if err != nil {
		return nil, err
	}
	s, err := newAgentService(a.Dir, unavailableRuntime{why: why}, dataDir, name, a.stateKey())
	if err != nil {
		return nil, err
	}
	s.id = a.UID
	s.runtimeName = a.Runtime
	s.isolationLevel = a.isolation()
	s.description = a.Description
	s.unavailable = why
	return s, nil
}

// unavailableRuntime runs no turn: each fails with why the agent couldn't
// start (agentService.unavailable fails it first, before its prompt).
type unavailableRuntime struct{ why error }

func (unavailableRuntime) Describe(card *a2a.AgentCard) {
	card.Description = "An agent its node couldn't start: each task fails with why, until the node starts again with that fixed."
}

func (r unavailableRuntime) Run(context.Context, string, taskRequest) (turnResult, error) {
	return turnResult{}, unavailableError(r.why)
}

// unavailableError is the failure of each task of an agent the node
// couldn't start, for why.
func unavailableError(why error) error {
	return fmt.Errorf("the agent couldn't start when its node did: %w; restart the node once that is fixed", why)
}

// newAgent makes the service of one agent, whose runtime must be able to
// run. The node's environment is set up already (newAgents); the runtime
// is made with the agent's own owner configuration, pinned's over the one
// saved with it (ownerVars).
// newAgent makes agent a's service; an os agent's runs reach the network
// through egress, the node's egress proxy.
func newAgent(ctx context.Context, a *agentConfig, dataDir string, pinned map[string]string, egress *nodeEgress) (*agentService, error) {
	if _, ok := runtimes[a.Runtime]; !ok {
		return nil, fmt.Errorf("agent %s: unknown runtime %q (have %s)", caller.ShownAgentName(a.Name), a.Runtime, strings.Join(runtimeNames(), ", "))
	}
	a.Name = a.effectiveName()
	name, err := caller.ParseAgentName(a.Name)
	if err != nil {
		return nil, err
	}
	if a.Dir == "" {
		return nil, fmt.Errorf("agent %s has no directory to work in", a.Name)
	}
	dir, err := filepath.Abs(a.Dir)
	if err != nil {
		return nil, err
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("agent %s: %s is not a directory", a.Name, dir)
	}
	if err := agentDirApart(dir, dataDir); err != nil {
		return nil, err
	}
	a.Dir = dir
	// An os agent's runs reach the network only through the node's egress
	// proxy. Starting it with the agent makes a setting it can't use stop
	// the agent here, before its CLI runs, rather than fail each turn. An
	// agent the node can't hold at os at all is refused by newRuntime.
	if a.isolation() == isolationOS && checkIsolation(*a) == nil {
		if _, err := egress.proxy(); err != nil {
			return nil, fmt.Errorf("agent %s can't run at -isolation os: %w", caller.QuotedAgentName(a.Name), err)
		}
	}
	rt, err := a.newRuntime(ctx, dataDir, a.ownerVars(pinned))
	if err != nil {
		return nil, fmt.Errorf("agent %s: %w", a.Name, err)
	}
	var def *agentDefinition
	if a.Definition != "" {
		if def, err = applyDefinition(rt, definitionCopy(dataDir, a.stateKey(), a.Definition)); err != nil {
			return nil, fmt.Errorf("agent %s: %w", a.Name, err)
		}
	}
	if a.Model != "" {
		if !validModelChoice(a.modelRuntime(), a.Model) {
			return nil, fmt.Errorf("agent %s: %w", a.Name, errModelChoice(a.modelRuntime(), a.Model))
		}
		mr, ok := rt.(modelRuntime)
		if !ok {
			return nil, fmt.Errorf("agent %s: %w", a.Name, errNoModel(a.Runtime))
		}
		mr.setModel(a.Model)
	}
	s, err := newAgentService(dir, rt, dataDir, name, a.stateKey())
	if err != nil {
		return nil, err
	}
	s.id = a.UID
	if a.isolation() != isolationNone {
		s.isolation = newAgentIsolation(*a, dataDir, egress)
		s.isolation.nested() // tells the owner now rather than at the first turn
	}
	s.triggers = triggersOf(*a)
	s.runtimeName = a.Runtime
	s.model = runModel(a.Model, def, a.Runtime)
	s.isolationLevel = a.isolation()
	s.description = a.Description
	if s.description == "" && def != nil {
		s.description = def.Description
	}
	return s, nil
}

func runtimeNames() []string {
	names := make([]string, 0, len(runtimes))
	for name := range runtimes {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// defaultDataDir is the default node's data directory. A node elsewhere has
// its own service and client entry, and its printed commands pass
// -data-dir.
func defaultDataDir() string {
	return nodestate.DefaultDataDir()
}

// currentDataDir is the data directory of the client's current node
// (nodestate.CurrentDataDir), which a client entry without -data-dir
// reaches: the default node's when the client's settings cannot be read.
func currentDataDir() string {
	dir, _ := nodestate.CurrentDataDir()
	return dir
}

// loggingSetup serializes meshnode.SetupLogging: it reads and writes
// go-log's process-wide config without a lock, and tests run nodes in
// parallel in one process.
var loggingSetup sync.Mutex

func run(ctx context.Context, c config) error {
	loggingSetup.Lock()
	meshnode.SetupLogging(meshnode.LoggingOptions{Level: c.logLevel, Format: "text", RingBuffer: true})
	loggingSetup.Unlock()

	if err := os.MkdirAll(c.dataDir, 0o700); err != nil {
		return err
	}
	if !c.agentsFromSettings {
		for i, a := range c.agents {
			if a.UID != "" {
				continue
			}
			uid, err := keptAgentUID(c.dataDir, a.stateKey())
			if err != nil {
				return fmt.Errorf("agent %s: %w", caller.ShownAgentName(a.effectiveName()), err)
			}
			c.agents[i].UID = uid
		}
	}
	if h, err := loadHalt(c.dataDir); err != nil {
		return err
	} else if h != nil {
		// A node that exits on a halt exits on one it saved before, too.
		if c.haltExits {
			return errors.New(h.Message)
		}
		return waitHalted(ctx, *h)
	}
	if err := runproc.Contain(); err != nil {
		log.Printf("agent runs: no cgroup of their own (%v); a stop finds their processes by session instead", err)
	} else {
		log.Printf("agent runs: each in a cgroup of its own under %s", runproc.CgroupDir())
	}
	store, err := meshnode.NewStore(c.dataDir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer store.Close()
	// This node, which holds the store, alone owns the sandbox. An os
	// agent's checks and runs fail closed without it (sandboxOwned).
	if err := claimSandbox(c.dataDir); err != nil {
		log.Print(err)
	}
	// It alone holds the agents' task states too: those its last run
	// left ended with it.
	clearTaskStates(c.dataDir)
	// And the files a crash left mid-write (rule I7).
	dropLeftovers(c.dataDir)

	// The agents as saved, which a reload compares with (agentHost).
	savedAgents := slices.Clone(c.agents)
	// The node's own egress proxy, for its os agents' runs. Stopping the
	// agents closes it; this covers a start that fails before they run.
	egress := newNodeEgress()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		egress.close(ctx)
	}()
	agents, err := newAgents(ctx, &c, egress)
	if err != nil {
		return err
	}

	nodeConfig, err := meshnode.LoadNodeConfig(c.configFile)
	if err != nil {
		return fmt.Errorf("load node config: %w", err)
	}
	// The node refuses a TCP API without a token, so settle it before enrolling.
	var apiToken string
	if c.bindAddr != "" {
		if apiToken, err = apiTokenFor(c); err != nil {
			return err
		}
	}

	priv := meshnode.GetOrGenerateKey(store)
	options, err := nodeOptions(c, store, priv)
	if err != nil {
		return err
	}

	identity, _ := store.LoadIdentity()
	if len(identity) == 0 {
		if _, err := enroll(ctx, c, store, priv, options); err != nil {
			return err
		}
	} else if stored, _ := store.LoadControlPlaneURL(); stored == "" && c.controlPlane != "" {
		// An earlier enrollment may have stored its credential and then
		// failed before the URL was saved.
		if err := store.SaveControlPlaneURL(c.controlPlane); err != nil {
			return fmt.Errorf("save control plane URL: %w", err)
		}
	}

	cpPub, routers, err := store.LoadMeshConfig()
	if err != nil {
		return fmt.Errorf("load mesh config: %w", err)
	}
	if len(cpPub) == 0 {
		return errors.New("stored identity has no control plane key; remove the data directory and enroll again")
	}
	node, err := meshnode.NewAgentMeshNode(options(cpPub, parseAddrs(routers)))
	if err != nil {
		return fmt.Errorf("create node: %w", err)
	}
	diag := diagnosis{dataDir: c.dataDir, control: c.control, network: c.networkID, priv: priv}
	if diag.network == "" {
		meshURL, _ := store.LoadControlPlaneURL()
		diag.network = networkFromMeshURL(meshURL)
	}
	if err := syncForDiagnosis(ctx, node); err != nil {
		log.Printf("control plane sync before start failed, using stored config: %v", err)
		if meshAnswerOf(err).suspect() {
			if h := diag.check(ctx, err); h != nil {
				return c.halt(ctx, *h)
			}
		}
	}
	// The node runs until ctx ends or its network turns out to be gone.
	nodeCtx, stopNode := context.WithCancel(ctx)
	defer stopNode()
	if h, err := startMeshNode(ctx, nodeCtx, node, diag); err != nil {
		return err
	} else if h != nil {
		node.Teardown()
		return c.halt(ctx, *h)
	} else if ctx.Err() != nil {
		return nil
	}
	var teardown sync.Once
	defer teardown.Do(func() { node.Teardown() })

	if nodeConfig != nil && len(nodeConfig.Services) > 0 {
		if err := node.RegisterStaticServices(ctx, nodeConfig.Services); err != nil {
			return fmt.Errorf("register services: %w", err)
		}
	}
	var host *agentHost
	// gate counts the node's work for its idle stop, if it has one.
	var gate *workGate
	if c.idleExit > 0 {
		gate = newWorkGate(time.Now())
	}
	// stopAgents stops the hosted agents, and lets the tasks they sent be
	// cancelled while the node can still reach them.
	stopAgents := func() {}
	// recheck asks the network watch to ask the control service now: the
	// trigger inbox was refused as from a node the network no longer
	// admits, and a halt stops every agent, their tasks with them.
	recheck := make(chan struct{}, 1)
	if len(agents) > 0 {
		// The agents' tasks reach the network's other agents through the
		// node's API and the local agent API, both started below.
		network, err := serveTaskNetwork(nodeCtx, filepath.Join(c.dataDir, nodeclient.MeshSocketName), filepath.Join(c.dataDir, localAgentSocketName),
			func(ctx context.Context) ([]*api.DiscoveredProvider, error) {
				return node.DiscoverRemoteServices(ctx, api.ServiceType_SERVICE_TYPE_A2A, "")
			})
		if err != nil {
			return fmt.Errorf("start the agents' network API: %w", err)
		}
		// Each agent calls as itself where the network makes agents
		// credentials of their own; the node's otherwise.
		network.identity = newAgentIdentity(diag.control, diag.network, priv, node.Host.ID().String(), func() []string {
			var ids []string
			for _, s := range host.services() {
				if s.network != nil && caller.ValidAgentID(s.id) {
					ids = append(ids, s.id)
				}
			}
			return ids
		}, func(ctx context.Context, token string) (agentCredential, error) {
			return exchangeAgentToken(ctx, node, token)
		})
		// Trigger tasks read GitHub through the node, with its access.
		github, err := serveGitHubGrants(nodeCtx)
		if err != nil {
			return fmt.Errorf("start the agents' GitHub reads API: %w", err)
		}
		host = &agentHost{ctx: nodeCtx, dataDir: c.dataDir, egress: egress, registry: node, network: network, github: github, gate: gate, fromSettings: c.agentsFromSettings, ownerEnvRead: slices.ContainsFunc(c.agents, func(a agentConfig) bool { return a.policy().OwnerConfig })}
		host.started = func(ctx context.Context, a *hostedAgent) {
			// Each agent's skills are read on their own, first right
			// away, so that a slow directory never holds up the node or
			// the activity reports. Until then the metadata lists none.
			go refreshSkillsEvery(ctx, []*agentService{a.svc})
			log.Printf("serving a2a://%s: %s agent in %s", a.Name, a.Runtime, a.Dir)
			go warnDuplicateAgent(ctx, node.Host.ID().String(), a.Name, func(ctx context.Context) ([]*api.DiscoveredProvider, error) {
				return node.DiscoverRemoteServices(ctx, api.ServiceType_SERVICE_TYPE_A2A, a.Name)
			})
		}
		stopAgents = sync.OnceFunc(func() {
			// Cancel every service before joining any of them, including
			// when startup fails after a service has begun accepting tasks.
			stopNode()
			host.mu.RLock()
			running := slices.Clone(host.running)
			host.mu.RUnlock()
			ctx, cancel := context.WithTimeout(context.Background(), agentsStopWait)
			defer cancel()
			for _, r := range running {
				<-r.done
			}
			// A service is done before its last turns are, as is one a
			// reload took away: each turn ends its task, which cancels
			// the tasks it sent to other agents, which would go on
			// working for no one.
			network.settle(ctx)
			// The runs are over: closing the egress proxy delivers the
			// refusals it still holds to the log before the node exits.
			egressCtx, cancelEgress := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancelEgress()
			egress.close(egressCtx)
		})
		defer stopAgents()
		if err := host.start(agents, savedAgents); err != nil {
			return err
		}
		go network.identity.run(nodeCtx)
		// The catalog reports say what each agent is doing, for the owner's
		// console; never what a task asks or returns.
		go reportActivity(nodeCtx, host.services, host.whileServed, func(name string, status *api.ServiceStatus) {
			// The times are the node's clock, which JSON can always render;
			// a refusal would mean a clock past year 9999.
			if err := node.SetServiceStatus(api.ServiceType_SERVICE_TYPE_A2A, name, status); err != nil {
				log.Printf("agent %s: status not reported: %v", name, err)
			}
		}, func(name string, metadata map[string]string) {
			// The drain's value always fits (drainMark.Metadata).
			if err := node.SetServiceMetadata(api.ServiceType_SERVICE_TYPE_A2A, name, metadata); err != nil {
				log.Printf("agent %s: drain not published: %v", name, err)
			}
		})
	}
	node.StartRenewalLoop(nodeCtx, "", "", "", "")

	srv, err := startNodeAPI(node, c, apiToken)
	if err != nil {
		return fmt.Errorf("start node API: %w", err)
	}
	defer srv.Close()
	// inboxDone closes once the trigger inbox, if any, has ended its events.
	var inboxDone chan struct{}
	// inboxRefused is set once the control service refused the inbox as
	// from a node the network no longer admits.
	var inboxRefused atomic.Bool
	if host != nil {
		localAPI, err := serveLocalHost(nodeCtx, node, nodeConfig, host, c.dataDir)
		if err != nil {
			return fmt.Errorf("start local agent API: %w", err)
		}
		defer localAPI.Close()
		// Agents set to take a trigger get its events from the control
		// service's inbox.
		if c.control != "" && diag.network != "" {
			inbox := &triggerInbox{
				gone: func() {
					inboxRefused.Store(true)
					select {
					case recheck <- struct{}{}:
					default:
					}
				},
				inbox:  inboxClient{control: c.control, network: diag.network, priv: priv, http: inboxHTTPClient},
				agents: host.triggerAgents,
				runner: callerRunner{client: &caller.Client{
					Mesh:    nodeclient.SocketClient(filepath.Join(c.dataDir, nodeclient.MeshSocketName)),
					BaseURL: "http://agentiscaled",
					Local:   nodeclient.SocketClient(filepath.Join(c.dataDir, localAgentSocketName)),
				}},
				github:    githubAPI{http: githubHTTPClient},
				grants:    host.github,
				relayOnly: c.relayOnly,
				gate:      gate,
			}
			inboxDone = make(chan struct{})
			go func() {
				defer close(inboxDone)
				inbox.run(nodeCtx)
			}()
		}
	}
	log.Printf("agentiscaled running")

	// idle closes once the node has been idle for c.idleExit, if set.
	var idle <-chan struct{}
	if c.idleExit > 0 {
		idle = watchIdle(nodeCtx, gate, c.idleExit, idleCheckEvery)
	}
	halts := watchNetwork(nodeCtx, node, diag, recheck)
	halted, idled := waitForStop(ctx, halts, idle)
	if idled {
		log.Printf("no task for %s; stopping the node", c.idleExit)
		if inboxDone != nil {
			halted = awaitInboxEnd(ctx, inboxDone, halts, inboxHTTPClient.Timeout+giveBackTimeout+5*time.Second, inboxRefused.Load, func(ctx context.Context) *nodeHalt { return diag.check(ctx, nil) })
		}
	}
	stopNode()
	stopAgents()
	if inboxDone != nil {
		// The inbox's events end before the node does: each says how its
		// run ended, as a post recorded but never sent must, or a later
		// lease would skip the review.
		select {
		case <-inboxDone:
		case <-time.After(triggerFinishTimeout + 5*time.Second):
			log.Printf("triggers: events still ending at shutdown; not waiting longer")
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("node API shutdown: %v", err)
	}
	if halted == nil {
		return nil
	}
	teardown.Do(func() { node.Teardown() })
	return c.halt(ctx, *halted)
}

// startNodeAPI requires the owned Unix listener: the CLI, `agentiscale mcp`,
// local agent calls and `status` all reach the node there, so a node on TCP
// alone, which Mesh would otherwise fall back to when the socket is blocked,
// would run where none of them could see it.
//
// A TCP address that cannot be bound, typically a port another program
// holds, only costs the node its Streamable HTTP: every local client reaches
// it on the socket, and a node that exited instead would be restarted into
// the same failure by its background service, again and again.
func startNodeAPI(node *meshnode.AgentMeshNode, c config, token string) (*http.Server, error) {
	socket := filepath.Join(c.dataDir, nodeclient.MeshSocketName)
	server, err := meshnode.StartSidecarServer(node, c.bindAddr, socket, token, "", "", "")
	var listenErr *net.OpError
	var notServed string
	if err != nil && c.bindAddr != "" && errors.As(err, &listenErr) && listenErr.Op == "listen" {
		notServed = listenReason(listenErr)
		log.Printf("Streamable HTTP is off: cannot listen on %s: %s. The node API is on its Unix socket only.", c.bindAddr, notServed)
		server, err = meshnode.StartSidecarServer(node, "", socket, token, "", "", "")
	}
	if err != nil {
		return nil, err
	}
	if node.BoundSocketPath != socket {
		server.Close()
		return nil, fmt.Errorf("cannot serve the node API on its Unix socket at %s; see the log for why", socket)
	}
	st := httpAPIState{Addr: c.bindAddr, Error: notServed}
	if notServed == "" {
		st.Bound = node.BoundHTTPAddr
	}
	saveHTTPAPIState(c.dataDir, st)
	return server, nil
}

// nodeOptions builds the embedded node's options for its mesh's control plane
// key and routers, which a node learns when it enrolls.
func nodeOptions(c config, store *meshnode.Store, priv crypto.PrivKey) (func([]byte, []multiaddr.Multiaddr) meshnode.Options, error) {
	nodeConfig, err := meshnode.LoadNodeConfig(c.configFile)
	if err != nil {
		return nil, fmt.Errorf("load node config: %w", err)
	}
	return func(cpPub []byte, routers []multiaddr.Multiaddr) meshnode.Options {
		announcePrivate := true
		return meshnode.Options{
			PrivKey:                  priv,
			ControlPlanePubKey:       cpPub,
			RouterAddrs:              routers,
			Store:                    store,
			DiscoveryInterval:        meshnode.DefaultDiscoveryInterval,
			ListenAddrs:              splitList(c.listen),
			NodeConfig:               nodeConfig,
			KeyGracePeriod:           24 * time.Hour,
			AnnouncePrivateAddrs:     &announcePrivate,
			Reachability:             meshnode.ReachabilityPrivate,
			Routers:                  meshnode.DefaultRouters,
			MonitorBootstrap:         2 * time.Minute,
			MonitorInterval:          time.Minute,
			AutoRelayMinInterval:     30 * time.Second,
			AutoRelayBackoff:         3 * time.Second,
			RouterConnectTimeout:     meshnode.DefaultRouterConnectTimeout,
			RequiredRole:             api.RoleNode,
			ControlPlaneSyncInterval: meshnode.DefaultControlPlaneSyncInterval,
			BootstrapTokenPath:       c.bootstrapTokenPath,
			SecretsDir:               meshnode.DefaultSecretsDir,
		}
	}, nil
}

// enrollOnly enrolls a node that has no identity yet and stops, for
// `agentiscaled up`, which then hands the node to its background service.
func enrollOnly(ctx context.Context, c config) (networkID string, err error) {
	store, err := meshnode.NewStore(c.dataDir)
	if err != nil {
		return "", fmt.Errorf("open store: %w", err)
	}
	defer store.Close()
	priv := meshnode.GetOrGenerateKey(store)
	options, err := nodeOptions(c, store, priv)
	if err != nil {
		return "", err
	}
	return enroll(ctx, c, store, priv, options)
}

// enroll joins the network on first start: with a join code, which the
// control service exchanges for a bootstrap token on the network's mesh,
// or with a bootstrap token directly, the way agentmesh-node run
// --bootstrap-token-path does.
func enroll(ctx context.Context, c config, store *meshnode.Store, priv crypto.PrivKey, options func([]byte, []multiaddr.Multiaddr) meshnode.Options) (networkID string, err error) {
	var token string
	if c.joinCodePath != "" && c.oidcTokenPath != "" {
		return "", errors.New("pass --join-code-path or --oidc-token-path, not both")
	}
	switch {
	case c.oidcTokenPath != "":
		if c.control == "" || c.networkID == "" {
			return "", errors.New("--oidc-token-path needs --network, the ID of the network that trusts the workflow or role, and --control")
		}
		idToken, err := readSecret(c.oidcTokenPath)
		if err != nil {
			return "", err
		}
		if idToken == "" {
			return "", fmt.Errorf("%s is empty", c.oidcTokenPath)
		}
		peerID, err := peer.IDFromPrivateKey(priv)
		if err != nil {
			return "", err
		}
		joined, err := enrollOIDC(ctx, c.control, idToken, c.networkID, peerID.String(), c.machineName)
		if err != nil {
			return "", err
		}
		c.controlPlane, token, networkID = joined.MeshURL, joined.BootstrapToken, joined.NetworkID
		log.Printf("OIDC token accepted for network %s; this node is removed at %s", joined.NetworkID, joined.ExpiresAt)
	case c.joinCodePath != "":
		if c.control == "" {
			return "", errors.New("--join-code-path needs --control, the control service URL")
		}
		code, err := readSecret(c.joinCodePath)
		if err != nil {
			return "", err
		}
		peerID, err := peer.IDFromPrivateKey(priv)
		if err != nil {
			return "", err
		}
		joined, err := redeemJoinCode(ctx, c.control, code, peerID.String(), c.machineName)
		if err != nil {
			return "", err
		}
		c.controlPlane, token, networkID = joined.MeshURL, joined.BootstrapToken, joined.NetworkID
		log.Printf("join code accepted for network %s", joined.NetworkID)
	case c.signInToken != "":
		peerID, err := peer.IDFromPrivateKey(priv)
		if err != nil {
			return "", err
		}
		joined, err := enrollSignedIn(ctx, c.control, c.signInToken, c.networkID, peerID.String(), c.machineName)
		if err != nil {
			return "", err
		}
		c.controlPlane, token, networkID = joined.MeshURL, joined.BootstrapToken, joined.NetworkID
	case c.controlPlane != "" && c.bootstrapTokenPath != "":
		var err error
		if token, err = readSecret(c.bootstrapTokenPath); err != nil {
			return "", err
		}
	default:
		return "", errors.New("no identity yet: pass --join-code-path, --oidc-token-path with --network, or --control-plane and --bootstrap-token-path, to enroll")
	}
	// EnrollBootstrap stores the credential before it joins a router, so
	// save the URL first: a failed join must not leave a credential without it.
	if err := store.SaveControlPlaneURL(c.controlPlane); err != nil {
		return "", fmt.Errorf("save control plane URL: %w", err)
	}
	enrollCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	node, err := meshnode.NewAgentMeshNode(options(nil, nil))
	if err != nil {
		return "", fmt.Errorf("create node for enrollment: %w", err)
	}
	if err := node.Start(enrollCtx); err != nil {
		return "", fmt.Errorf("start node for enrollment: %w", err)
	}
	defer node.Teardown()
	if err := node.EnrollBootstrap(enrollCtx, c.controlPlane, token); err != nil {
		return "", fmt.Errorf("enroll: %w", err)
	}
	return networkID, nil
}

type joinAnswer struct {
	NetworkID      string `json:"network_id"`
	MeshURL        string `json:"mesh_url"`
	BootstrapToken string `json:"bootstrap_token"`
	// ExpiresAt is when a workflow's node is removed.
	ExpiresAt string `json:"expires_at,omitempty"`
}

// enrollOIDC asks the control service to admit this node with an OIDC
// token from a GitHub Actions workflow or AWS IAM role the owner trusts. The token admits one node only, so the same token is
// sent again, for the same peer, when the answer is lost or the network is
// still starting; the control service then answers as for the first
// request. A refusal is final.
func enrollOIDC(ctx context.Context, control, idToken, networkID, peerID, machineName string) (joinAnswer, error) {
	body := map[string]string{"id_token": idToken, "peer_id": peerID, "network_id": networkID}
	if machineName != "" {
		body["machine_name"] = machineName
	}
	deadline := time.Now().Add(enrollWait)
	for {
		answer, status, err := postJoin(ctx, strings.TrimSuffix(control, "/")+"/v1/enroll/oidc", "", body)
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

// redeemJoinCode asks the control service to admit this node to the code's
// network.
func redeemJoinCode(ctx context.Context, control, code, peerID, machineName string) (joinAnswer, error) {
	body := map[string]string{"code": code, "peer_id": peerID}
	if machineName != "" {
		body["machine_name"] = machineName
	}
	answer, _, err := postJoin(ctx, strings.TrimSuffix(control, "/")+"/v1/join", "", body)
	return answer, err
}

// postJoin sends a join or enrollment request to the control service. On a
// refusal it returns the status code with the error, so a caller can tell a
// network that is still starting (503) from a final answer.
func postJoin(ctx context.Context, url, bearer string, body map[string]string) (joinAnswer, int, error) {
	var answer joinAnswer
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return answer, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return answer, 0, fmt.Errorf("join: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		return answer, resp.StatusCode, fmt.Errorf("join refused: %s (%s)", e.Error, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return answer, resp.StatusCode, fmt.Errorf("join: %w", err)
	}
	if answer.MeshURL == "" || answer.BootstrapToken == "" {
		return answer, resp.StatusCode, errors.New("join: the control service answered without a mesh URL or token")
	}
	return answer, resp.StatusCode, nil
}

// httpClient bounds every call to the control service and the identity provider.
var httpClient = &http.Client{Timeout: 30 * time.Second}

// apiTokenFor returns the TCP API token from --api-token-path, or from
// <data-dir>/api-token, generating that file on first start.
func apiTokenFor(c config) (string, error) {
	if c.apiTokenPath != "" {
		token, err := readSecret(c.apiTokenPath)
		if err == nil && token == "" {
			err = fmt.Errorf("%s is empty", c.apiTokenPath)
		}
		return token, err
	}
	path := filepath.Join(c.dataDir, "api-token")
	if token, err := readSecret(path); err == nil && token != "" {
		return token, nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	token := hex.EncodeToString(b)
	// A new file replaces whatever is there, so the token never inherits
	// looser permissions from an existing empty file.
	if err := replaceFile(path, []byte(token+"\n")); err != nil {
		return "", fmt.Errorf("write API token: %w", err)
	}
	log.Printf("generated the node API token in %s", path)
	return token, nil
}

func readSecret(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func parseAddrs(addrs []string) []multiaddr.Multiaddr {
	out := make([]multiaddr.Multiaddr, 0, len(addrs))
	for _, s := range addrs {
		ma, err := multiaddr.NewMultiaddr(s)
		if err != nil {
			log.Printf("ignoring stored router address %q: %v", s, err)
			continue
		}
		out = append(out, ma)
	}
	return out
}

// exchangeAgentToken trades an agent token from the control service for the
// agent's own credential at the node's mesh. A mesh without the exchange,
// or whose rules give the credential no role, makes no agent credentials.
func exchangeAgentToken(ctx context.Context, node *meshnode.AgentMeshNode, token string) (agentCredential, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	resp, err := node.ExchangeSubjectJWT(ctx, token, api.TokenTypeJWT, nil, false)
	if errors.Is(err, meshnode.ErrControlPlaneNotFound) {
		return agentCredential{}, errors.New("the mesh has no token exchange")
	}
	if err != nil {
		return agentCredential{}, err
	}
	if len(resp.GetBiscuitToken()) == 0 || !resp.GetExpireTime().IsValid() {
		return agentCredential{}, errors.New("the mesh answered without a credential")
	}
	// A credential of no role reaches nothing, as when the mesh has not
	// taken the network's latest rules yet: the agent waits and tries
	// again, alone (agentIdentity.renew).
	claims, err := node.VerifyLocalBiscuit(resp.GetBiscuitToken())
	if err != nil {
		return agentCredential{}, fmt.Errorf("the mesh's agent credential: %w", err)
	}
	if len(claims.Roles) == 0 {
		return agentCredential{}, errors.New("the mesh's rules give the agent's credential no access yet")
	}
	return agentCredential{token: base64.StdEncoding.EncodeToString(resp.GetBiscuitToken()), expires: resp.GetExpireTime().AsTime()}, nil
}

// waitForStop waits until ctx ends, the network halts the node (halts) or
// the node has been idle long enough (idle), and says which: the halt, or
// idled. A halt ready together with the idle stop wins, so that the node
// records it, and with haltExits exits with its error.
func waitForStop(ctx context.Context, halts <-chan nodeHalt, idle <-chan struct{}) (halted *nodeHalt, idled bool) {
	select {
	case <-ctx.Done():
		return nil, false
	case h := <-halts:
		return &h, false
	case <-idle:
		select {
		case h := <-halts:
			return &h, false
		default:
			return nil, true
		}
	}
}

// awaitInboxEnd waits, once the node has decided to stop for being idle,
// for its trigger inbox to end (done) before the node stops: the inbox
// pulls no more then, and ends after the pull it has made, giving back what
// that leased, where ending the pull could lose a lease. limit must exceed
// the longest a pull and the giving back can take. It returns a halt that
// comes meanwhile (halts). When the control service refused the inbox as
// from a node the network no longer admits (refused), its answer (check)
// decides before the node stops, which would end the network watch's own
// check of it.
func awaitInboxEnd(ctx context.Context, done <-chan struct{}, halts <-chan nodeHalt, limit time.Duration, refused func() bool, check func(context.Context) *nodeHalt) *nodeHalt {
	select {
	case <-done:
	case h := <-halts:
		return &h
	case <-ctx.Done():
		return nil
	case <-time.After(limit):
		log.Printf("triggers: the inbox's last pull has not ended; not waiting longer")
	}
	select {
	case h := <-halts:
		return &h
	default:
	}
	if !refused() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, haltCheckTimeout)
	defer cancel()
	if h := check(ctx); h != nil {
		return h
	}
	// The watch may have found the halt while the check ran.
	select {
	case h := <-halts:
		return &h
	default:
		return nil
	}
}

// haltCheckTimeout bounds the control service's answer that awaitInboxEnd
// waits for.
const haltCheckTimeout = 30 * time.Second

// idleCheckEvery is how often a node that stops when idle (idleExit) looks
// at whether it is busy.
var idleCheckEvery = 10 * time.Second

// watchIdle closes the channel it returns once gate has had no work for
// idle, looking every check, and closes gate to new work then; or never,
// once ctx ends.
func watchIdle(ctx context.Context, gate *workGate, idle, check time.Duration) <-chan struct{} {
	done := make(chan struct{})
	gate.restart(time.Now())
	go func() {
		tick := time.NewTicker(check)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tick.C:
				if gate.stopIfIdle(idle, now) {
					close(done)
					return
				}
			}
		}
	}()
	return done
}
