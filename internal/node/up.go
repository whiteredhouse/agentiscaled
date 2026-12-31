package node

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	meshnode "github.com/google/agentmesh/export/node"
	"github.com/google/uuid"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/clients"
	"github.com/whiteredhouse/agentiscaled/internal/nodeclient"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// settings is what `agentiscaled up` keeps in <data-dir>/agentiscaled.json for
// the background service's `agentiscaled run`, and for `status`.
// It holds no secret: the node's key and credential stay in its store, and the
// owner's sign-in is never written.
type settings struct {
	Control    string `json:"control"`
	ConfigFile string `json:"config,omitempty"`
	BindAddr   string `json:"bind_addr"`
	// BindAddrChosen says the owner gave BindAddr with -bind-addr, rather
	// than the node keeping the default it once had (legacyBindAddr).
	BindAddrChosen bool   `json:"bind_addr_chosen,omitempty"`
	APITokenPath   string `json:"api_token_path,omitempty"`
	Listen         string `json:"listen"`
	LogLevel       string `json:"log_level"`
	// Agents are the agents the node offers, which `agent add` and
	// `agent remove` change.
	Agents      []agentConfig `json:"agents,omitempty"`
	MachineName string        `json:"machine_name,omitempty"`
	// PATH for the service, captured at `up`, since launchd and systemd
	// start services with a minimal one and an agent CLI may need more.
	Path string `json:"path,omitempty"`
	// The owner's choice of running in the foreground, which a later `up`
	// keeps unless given again.
	Foreground bool `json:"foreground,omitempty"`
	// Clients is the choice of agent clients that releases up to 0.35 saved
	// with each node, kept as it was: it counts until the owner has one for
	// all of their nodes (clients.Saved).
	Clients string `json:"clients,omitempty"`
	// Service is the background service last selected for the node, by the
	// name that systemd or launchd knows it by. It is saved before the
	// service is installed and started, which can still fail, and stays when
	// the service is removed or the directory is copied. So it does not say
	// that there is such a service: one found by it has to be checked to run
	// this node. An older version saves none. Nothing reads it yet: once
	// nodes have it, the search for a service by its data directory
	// (findSystemdService) can go.
	Service string `json:"service,omitempty"`
	// NoSkill is the owner's no to installing the agentiscale skill, so
	// that a later `up` does not ask again.
	NoSkill bool `json:"no_skill,omitempty"`

	// What the node joined, shown by `status`.
	PeerID    string `json:"peer_id,omitempty"`
	NetworkID string `json:"network_id,omitempty"`
	MeshURL   string `json:"mesh_url,omitempty"`
}

const settingsFile = nodestate.SettingsFile

func loadSettings(dataDir string) (settings, error) {
	s, _, err := loadSettingsToChange(dataDir)
	return s, err
}

// loadSettingsToChange is loadSettings for a change that may have to be
// taken back: restore puts the settings file back as it was read here, in
// one step. It comes from the same read as the settings, so a change that
// has them can be taken back. For a node without settings yet, restore comes
// with os.ErrNotExist, and removes those saved since.
func loadSettingsToChange(dataDir string) (s settings, restore func() error, err error) {
	path := filepath.Join(dataDir, settingsFile)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, func() error { return durableRemove(path) }, err
	} else if err != nil {
		return s, nil, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, nil, err
	}
	// An agent saved without a name has the one the node gives it, for
	// every command that reads the settings.
	for i := range s.Agents {
		s.Agents[i].Name = s.Agents[i].effectiveName()
	}
	return s, func() error {
		if now, err := os.ReadFile(path); err == nil && bytes.Equal(now, b) {
			return nil
		}
		return replaceFile(path, b)
	}, nil
}

// stateKeyOf is the state key (agentConfig.stateKey) of the saved agent
// named name, or name itself for one not saved, which has no other.
func (s settings) stateKeyOf(name string) string {
	for _, a := range s.Agents {
		if a.Name == name {
			return a.stateKey()
		}
	}
	return name
}

func saveSettings(dataDir string, s settings) error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	// The settings hold each agent's isolation level: a crash must never
	// bring back older ones (rule I7).
	return replaceFile(filepath.Join(dataDir, settingsFile), append(b, '\n'))
}

func (s settings) config(dataDir string) config {
	return config{
		control:      s.Control,
		dataDir:      dataDir,
		configFile:   s.ConfigFile,
		bindAddr:     s.BindAddr,
		apiTokenPath: s.APITokenPath,
		listen:       s.Listen,
		logLevel:     s.LogLevel,
		agents:       s.Agents,
		machineName:  s.MachineName,
		networkID:    s.network(),

		agentsFromSettings: true,
	}
}

// network is the network the node joined.
func (s settings) network() string {
	if s.NetworkID != "" {
		return s.NetworkID
	}
	return networkFromMeshURL(s.MeshURL)
}

// networkFromMeshURL reads the network ID from a hosted mesh URL, whose first
// host label is the ID. It names the network of a node that joined before `up`
// recorded it.
func networkFromMeshURL(meshURL string) string {
	u, err := url.Parse(meshURL)
	if err != nil {
		return ""
	}
	id, _, _ := strings.Cut(u.Hostname(), ".")
	if _, err := uuid.Parse(id); err != nil {
		return ""
	}
	return id
}

// RunSaved is `agentiscaled run`, what the background service starts: the
// node in the foreground with the settings `up` saved. Its other options
// suit a machine that runs the node only while there is work, such as a
// container started on demand: a stop once idle, GitHub events only
// through the control service, and an exit when
// the network halts the node.
func RunSaved(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	dataDir, idleExit, relayOnly, exitOnHalt := runFlags(fs)
	if err := cli.Parse(fs, args); err != nil {
		return err
	}
	if *idleExit < 0 {
		return errors.New("-idle-exit must not be negative")
	}
	s, err := loadSettings(*dataDir)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no settings in %s: run %s first", *dataDir, quoteCommand(upCommand(*dataDir)))
	} else if err != nil {
		return err
	}
	if s, err = saveAgentUIDs(*dataDir, s); err != nil {
		return err
	}
	c := s.config(*dataDir)
	c.idleExit, c.relayOnly, c.haltExits = *idleExit, *relayOnly, *exitOnHalt
	return run(ctx, c)
}

func runFlags(fs *flag.FlagSet) (dataDir *string, idleExit *time.Duration, relayOnly, exitOnHalt *bool) {
	dataDir = nodestate.DataDirFlags(fs, "Data directory of the node")
	idleExit = fs.Duration("idle-exit", 0, "Stop once no agent has run a task, and no trigger event has been held, for this long; 0 never stops for that")
	relayOnly = fs.Bool("github-relay-only", false, "Take GitHub events only when the control service reads and posts GitHub for the node, which then never holds a GitHub token")
	exitOnHalt = fs.Bool("exit-on-halt", false, "Exit with an error when the network removes the node or refuses its credential, instead of waiting for a reset")
	return dataDir, idleExit, relayOnly, exitOnHalt
}

// saveAgentUIDs gives each of the saved agents that has no ID in the
// network (agentConfig.UID), saved before UIDs, a new one and saves it,
// so that an updated node names all its agents to the network without an
// `agent set` for each. It returns the settings as the node then serves
// them. While a command changes the settings, which may wait for this
// node to start, it changes nothing: those agents get their IDs at a
// later start.
func saveAgentUIDs(dataDir string, s settings) (settings, error) {
	if !slices.ContainsFunc(s.Agents, func(a agentConfig) bool { return a.UID == "" }) {
		return s, nil
	}
	unlock, ok, err := tryLockSettings(dataDir)
	if err != nil {
		return s, err
	}
	if !ok {
		log.Printf("agents without an ID in the network get one at the node's next start: another agentiscaled command is changing the settings")
		return s, nil
	}
	defer unlock()
	now, err := loadSettings(dataDir)
	if err != nil {
		return s, err
	}
	if !giveAgentUIDs(now.Agents) {
		return now, nil
	}
	// An ID the node did not save would change at every start.
	if err := saveSettings(dataDir, now); err != nil {
		log.Printf("agents without an ID in the network keep none for now: save settings: %v", err)
		return s, nil
	}
	return now, nil
}

// giveAgentUIDs gives each agent of agents without a UID a new one, and
// reports whether any had none.
func giveAgentUIDs(agents []agentConfig) bool {
	gave := false
	for i := range agents {
		if agents[i].UID == "" {
			agents[i].UID = newAgentUID()
			gave = true
		}
	}
	return gave
}

// RunUp is `agentiscaled up`: it signs the owner in through the
// browser if the node has no identity yet and joins the node to their
// network, then, in a terminal, asks which agent clients to connect, whether
// to install the agentiscale skill and whether to offer an agent, as
// `agentiscale client connect`, `agentiscale skill install` and `agent add` do
// on their own. Last it saves the node's settings and (re)starts it as a
// per-user background service.
func RunUp(ctx context.Context, args []string, out io.Writer) error {
	return bringUp(ctx, machineServices, args, out, upOptions{askClients: true, askAgent: true, skill: true})
}

// upOptions are what differs between `up` and the tests that bring a node
// up.
type upOptions struct {
	// askClients and askAgent let the wizard ask which clients to connect
	// and whether to offer an agent.
	askClients, askAgent bool
	// skill installs the agentiscale skill when asked to, and keeps an
	// installed one current.
	skill bool
}

// agentChange is what bringUp's addAgent may do to the saved agents, as
// they are when it reads them, which may be after another command changed
// them since the one that called it read them.
type agentChange int

const (
	// agentNew adds a new agent: no saved one may have its name or ID
	// (`agent add`, the wizard of `up`).
	agentNew agentChange = iota
	// agentReplace puts it in place of the saved one with its ID or, with
	// none, its name, or adds it (`agent add -replace`).
	agentReplace
	// agentUpdate puts it in place of the saved one with its ID, which
	// must still be there (`agent set`).
	agentUpdate
)

// replaces tells whether the change of agent a puts it in place of the
// saved agent o: one with its ID, or without one its name.
func (k agentChange) replaces(a, o agentConfig) bool {
	if k == agentNew {
		return false
	}
	if a.ID != "" {
		return o.stateKey() == a.ID
	}
	return o.Name == a.Name
}

func bringUp(ctx context.Context, services *serviceManager, args []string, out io.Writer, opts upOptions) error {
	var c config
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	nodeFlags(fs, &c)
	fs.StringVar(&c.control, "control", defaultControl, "URL of the agentiscale control service")
	var auth authConfig
	fs.StringVar(&auth.issuer, "auth-issuer", defaultAuth.issuer, "OIDC issuer that signs you in")
	fs.StringVar(&auth.clientID, "auth-client-id", defaultAuth.clientID, "Public client ID agentiscaled signs in with")
	fs.StringVar(&auth.audience, "auth-audience", defaultAuth.audience, "API audience the sign-in is for")
	noService := fs.Bool("foreground", false, "Do not install a background service; join and exit, then run 'agentiscaled run' yourself")
	assumeYes := fs.Bool("y", false, "Ask nothing; take every default, as when 'up' runs without a terminal")
	clientChoice := fs.String("clients", clients.Auto, "Agent clients to connect to agentiscale, as 'agentiscale client connect' does: auto (every installed one), none (leave them as they are), or a list of "+clients.Names())
	useNode := fs.Bool("use", false, "Make this node the current one, which agentiscale commands use; -use=false keeps the current one (default: when nothing usable is current, or when you say so in a terminal)")
	installSkill := fs.Bool("skill", false, "Install the agentiscale skill for Claude Code and Codex; -skill=false leaves it as it is (default: ask in a terminal, and update it where it is installed)")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	var ask *wizard
	if !*assumeYes && interactive() {
		ask = &wizard{in: bufio.NewReader(os.Stdin), out: out}
	}
	dataDir, err := filepath.Abs(c.dataDir)
	if err != nil {
		return err
	}
	c.dataDir = dataDir
	if !set["data-dir"] && !set["context"] {
		// A current node whose directory has no node any more, such as a
		// test node since deleted, is not one to set up again unasked.
		if err := checkCurrentNodeThere(services, c.dataDir); err != nil {
			return err
		}
		noteCurrentNode(out, c.dataDir)
	}
	unlock, err := lockSettings(ctx, c.dataDir, out, true)
	if err != nil {
		return err
	}
	defer unlock()
	saved, restore, err := loadSettingsToChange(c.dataDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("load settings: %w", err)
	}
	haveSaved := err == nil
	if err == nil {
		values := map[string]string{
			"control": saved.Control, "config": saved.ConfigFile, "bind-addr": saved.BindAddr,
			"api-token-path": saved.APITokenPath, "listen": saved.Listen, "log-level": saved.LogLevel,
			"hostname":   saved.MachineName,
			"foreground": strconv.FormatBool(saved.Foreground),
		}
		for name, value := range values {
			if !set[name] {
				if err := fs.Set(name, value); err != nil {
					return err
				}
			}
		}
		c.agents = slices.Clone(saved.Agents)
		// Nodes once served Streamable HTTP on 127.0.0.1:8080 by default,
		// and kept it in their settings. Nothing of agentiscale's own uses
		// it, and when another program holds the port it only gets in the
		// way, so `up` turns it off unless asked for it again.
		if saved.BindAddr == legacyBindAddr && !saved.BindAddrChosen && !set["bind-addr"] {
			c.bindAddr = ""
			fmt.Fprintf(out, "Streamable HTTP on %s is now off; agentiscale mcp and the CLI use the node's Unix socket. To turn it back on, run %s.\n", legacyBindAddr, quoteCommand(upCommand(c.dataDir)+" -bind-addr "+legacyBindAddr))
		}
	}
	// A second node on the machine must not take the first one's ports, so
	// unless told otherwise it listens on free ones.
	if c.dataDir != defaultDataDir() && errors.Is(err, os.ErrNotExist) && !set["listen"] {
		c.listen = "/ip4/0.0.0.0/udp/0/quic-v1,/ip4/0.0.0.0/tcp/0"
	}
	for i := range c.agents {
		if err := checkKeptAgent(ctx, &c.agents[i], c.dataDir, !*noService, out); err != nil {
			return err
		}
	}
	// What the node would refuse to start with is refused before anything
	// else is asked or done.
	if err := agentsTogether(c.agents, c.dataDir); err != nil {
		return err
	}
	// The owner chose their clients once, for every node. Settings that cannot
	// be read count as no choice here, and nextSteps leaves the clients then.
	savedClients, err := clients.Saved(c.dataDir)
	askClients := ask != nil && opts.askClients && !set["clients"] && savedClients == "" && err == nil
	if !set["clients"] && savedClients != "" {
		*clientChoice = savedClients
	}
	if err := clients.Check(*clientChoice); err != nil {
		return fmt.Errorf("agent clients: %w", err)
	}

	// A new node signs in and joins first, before the wizard asks anything:
	// a failed sign-in then costs the owner no answers, and what the wizard
	// sets up is for a node already in their network. A joined node, or one
	// with a background service installed, joins as before, after the
	// wizard, once its service is stopped.
	var joined *joinedNode
	svc, err := services.newService(ctx, c.dataDir)
	if err != nil {
		if !*noService {
			return err
		}
		// The owner runs the node; it does not start while a service does.
		fmt.Fprintf(out, "Note: %v\n", err)
	}
	if (svc == nil || !svc.installed()) && !hasIdentity(c.dataDir) {
		j, err := ensureJoined(ctx, &c, auth, out)
		if err != nil {
			return err
		}
		joined = &j
		fmt.Fprintf(out, "This node is %s in network %s.\n", j.peerID, j.networkID)
	}

	// Gather and validate changes while the existing node remains available.
	// Runtime login or an invalid workspace must not stop a working service.
	if askClients {
		if *clientChoice, err = ask.chooseClients(clients.Installed()); err != nil {
			return err
		}
	}
	// Chosen in this run, rather than before.
	choseClients := set["clients"] || askClients
	var skill *skillStep
	noSkill := saved.NoSkill
	if opts.skill {
		skill = newSkillStep(ctx, *clientChoice)
		switch {
		case set["skill"]:
			// -skill=false is for this run only; -skill also
			// takes back an earlier no.
			skill.install, skill.leave = *installSkill, !*installSkill
			if *installSkill {
				noSkill = false
			}
		case ask != nil && !noSkill && len(skill.missing()) > 0:
			if skill.install, err = skill.offer(ask); err != nil {
				return err
			}
			noSkill = !skill.install
		}
	}
	if ask != nil {
		if opts.askAgent && len(c.agents) == 0 {
			offer, err := ask.offerAgent()
			if err != nil {
				return err
			}
			if offer != nil {
				offer.dataDir = c.dataDir
				offer.id = newAgentID(offer.name, c.agents)
				if err := ask.prepareAgent(ctx, offer); err != nil {
					return err
				}
				if err := addAgent(ctx, &c, offer.config(), !*noService, false, agentNew); err != nil {
					return err
				}
				if note := agentLayerNote(offer.config()); note != "" {
					fmt.Fprintf(out, "\n%s\n", note)
				}
			}
		}
	}

	// Whether this node becomes the current one: asked with the rest, and
	// done once the node is up.
	use, err := chooseCurrent(services, ask, c.dataDir, set["use"], *useNode, joined != nil)
	if err != nil {
		return err
	}

	// Ctrl-C during the wizard ends here, before its answers are saved or
	// the service starts: a node that joined first stays joined, and the
	// next `up` asks again without signing in.
	if err := ctx.Err(); err != nil {
		return err
	}

	after := settings{
		Control:    c.control,
		ConfigFile: c.configFile,
		BindAddr:   c.bindAddr,
		// An address given now, or kept from one given before.
		BindAddrChosen: c.bindAddr != "" && (set["bind-addr"] || haveSaved && saved.BindAddrChosen),
		APITokenPath:   c.apiTokenPath,
		Listen:         c.listen,
		LogLevel:       c.logLevel,
		Agents:         c.agents,
		MachineName:    c.machineName,
		Path:           os.Getenv("PATH"),
		Foreground:     *noService,
		Clients:        saved.Clients,
		Service:        saved.Service,
		NoSkill:        noSkill,
	}
	// Asked again, since the questions may have taken a while.
	if svc, err = services.newService(ctx, c.dataDir); err != nil && !*noService {
		return err
	}
	by := &withUp{serviceChange: serviceChange{dataDir: c.dataDir, out: out, svc: svc}, ctx: ctx, foreground: *noService, haveSaved: haveSaved}
	// The node joins once its service, which holds its store, is stopped.
	by.join = func() (joinedNode, error) {
		if joined != nil {
			return *joined, nil
		}
		j, err := ensureJoined(ctx, &c, auth, out)
		if err == nil {
			fmt.Fprintf(out, "This node is %s in network %s.\n", j.peerID, j.networkID)
		}
		return j, err
	}
	change := settingsChange{dataDir: c.dataDir, before: saved, restore: restore, after: after,
		warn: func(format string, args ...any) { fmt.Fprintf(out, format+"\n", args...) }}
	if err := change.apply(by); err != nil {
		// One that waits for the node's store has it once the service stops.
		printServiceNotes(out, svc)
		return err
	}
	// The change is made: what fails from here on, such as Ctrl-C while
	// connecting a client, leaves the node as it is.
	if *noService || svc == nil {
		if !*noService {
			fmt.Fprintln(out, "No background service on this system; run the node yourself:")
		} else {
			fmt.Fprintln(out, "Run the node with:")
		}
		fmt.Fprintf(out, "  %s run -data-dir %s\n", shellQuote(by.exe), shellQuote(c.dataDir))
		applyCurrent(out, c.dataDir, use)
		if opts.askClients || *clientChoice != clients.None {
			return nextSteps(ctx, out, ask, choseClients, *clientChoice, c, skill)
		}
		return nil
	}
	fmt.Fprintf(out, "Started the background service %s; it starts again when you log in.\n", svc.name())
	if hint := svc.hint(); hint != "" {
		fmt.Fprintln(out, hint)
	}
	printServiceNotes(out, svc)
	if err := waitReady(ctx, c.dataDir, 30*time.Second); err != nil {
		fmt.Fprintf(out, "The node has not connected to the mesh yet (%v). See 'agentiscaled status' and %s.\n", err, filepath.Join(c.dataDir, logFile))
	} else {
		fmt.Fprintln(out, "Connected to the mesh.")
	}
	applyCurrent(out, c.dataDir, use)
	if opts.askClients || *clientChoice != clients.None {
		return nextSteps(ctx, out, ask, choseClients, *clientChoice, c, skill)
	}
	return nil
}

// checkCurrentNodeThere refuses dataDir when a command took it from the
// current context, other than the default one, and it holds no node: no
// saved settings, identity or background service.
func checkCurrentNodeThere(services *serviceManager, dataDir string) error {
	name := nodestate.NamedCurrent(dataDir)
	if name == "" || nodeThere(services, dataDir) {
		return nil
	}
	return fmt.Errorf("the current node, context %q, has no node in %s any more. Run 'agentiscale context use %s' to go back to the default node, or %s to set up a new node there", name, dataDir, nodestate.DefaultContext, quoteCommand(upCommand(dataDir)))
}

// nodeThere tells whether dataDir holds a node: saved settings, an
// identity or a background service, or one that can't be ruled out.
func nodeThere(services *serviceManager, dataDir string) bool {
	if exists(filepath.Join(dataDir, settingsFile)) || hasIdentity(dataDir) {
		return true
	}
	svc, err := services.newService(context.Background(), dataDir)
	return err != nil || svc != nil && svc.installed()
}

// currentChoice is whether `up` makes its node the current one, decided
// with the rest of its questions and done once the node is up, and the
// current context it decided from, if it could be read.
type currentChoice struct {
	use  bool
	from *string
}

// chooseCurrent tells whether `up` makes the node in dataDir the current
// one, which every agentiscale command and agent app without -data-dir
// reaches. It does when the node is current already, as -use says when
// given, and when the current node is not usable (no node in its
// directory, as before the first `up`). Otherwise it would take the agent
// apps away from a working node, so it asks in a terminal, yes by default
// for a node that has just joined, and with nobody to ask (-y, no
// terminal, as in CI) it does not. An unreadable setting answers yes, so
// that makeCurrent says why it cannot.
func chooseCurrent(services *serviceManager, ask *wizard, dataDir string, given, use, newNode bool) (currentChoice, error) {
	cs, err := nodestate.LoadClientSettings()
	if err != nil {
		return currentChoice{use: true}, nil
	}
	name := cs.CurrentName()
	choice := func(use bool) currentChoice { return currentChoice{use: use, from: &name} }
	current, _ := cs.Context(name)
	switch {
	case realAbs(current.DataDir) == realAbs(dataDir):
		return choice(true), nil
	case given:
		return choice(use), nil
	case !nodeThere(services, current.DataDir):
		return choice(true), nil
	case ask == nil:
		return choice(false), nil
	}
	yes, err := ask.yesNo(fmt.Sprintf("\nagentiscale commands use the node %q (%s). Make this node the one they use instead?", name, cli.HomeRelative(current.DataDir)), newNode)
	return choice(yes), ignoreEOF(err)
}

// applyCurrent makes the node current when the choice says so, and
// otherwise adds it as a context to switch to later, and says how.
func applyCurrent(out io.Writer, dataDir string, c currentChoice) {
	if c.use {
		makeCurrent(out, dataDir, c.from)
		return
	}
	name, err := nodestate.AddNode(dataDir)
	if err != nil {
		fmt.Fprintf(out, "Could not add this node to agentiscale's nodes (%v); agentiscale reaches it with -data-dir %s.\n", err, shellQuote(dataDir))
		return
	}
	fmt.Fprintf(out, "Your agent apps reach this node beside the current one. agentiscale commands still use the current node; to use this one, pass -context %s, or run 'agentiscale context use %s' to make it current.\n", name, name)
}

// noteCurrentNode says which node a command acts on when it took the
// current context's rather than the default node, and no -data-dir named it.
func noteCurrentNode(out io.Writer, dataDir string) {
	if name := nodestate.NamedCurrent(dataDir); name != "" {
		fmt.Fprintf(out, "Node: %s (the current node, context %q).\n", dataDir, name)
	}
}

// dataDirGiven tells whether fs was given -data-dir.
func dataDirGiven(fs *flag.FlagSet) bool {
	given := false
	fs.Visit(func(f *flag.Flag) { given = given || f.Name == "data-dir" || f.Name == "context" })
	return given
}

// makeCurrent makes the node that `up` brought up the client's current one
// (nodestate.UseNode), so that agentiscale, in a shell or as an agent
// client's MCP server, reaches it without -data-dir, and says so when that
// changed which node the client reaches. With from, the current context
// `up` decided from, it switches only while that is still current: a
// switch made meanwhile, as with 'agentiscale context use' while the node
// started, is kept. A failure leaves the current node as it was, and says
// so.
func makeCurrent(out io.Writer, dataDir string, from *string) {
	var name, other string
	var changed bool
	var err error
	if from != nil {
		name, changed, other, err = nodestate.UseNodeIf(dataDir, *from)
	} else {
		name, changed, err = nodestate.UseNode(dataDir)
	}
	switch {
	case err != nil:
		fmt.Fprintf(out, "Could not make this node agentiscale's current node (%v); agentiscale reaches it with -data-dir %s.\n", err, shellQuote(dataDir))
	case other != "":
		fmt.Fprintf(out, "The current node changed to %q while this node started, so it stays current; to reach this one, %q, instead, run 'agentiscale context use %s'.\n", other, name, name)
	case changed:
		fmt.Fprintf(out, "agentiscale now reaches this node: it is the current node, %q. Switch with 'agentiscale context use NAME'.\n", name)
	}
}

// withUp serves the settings that `up` saves with the node's background
// service, which it installs where there is none yet. With foreground, or on
// a system without such a service, the owner runs the node.
type withUp struct {
	serviceChange
	ctx        context.Context
	foreground bool
	// haveSaved says that the node has settings to go back to.
	haveSaved bool
	// join joins the node to its network, if it has not yet.
	join func() (joinedNode, error)
}

// prepare stops the service, if one is installed, and joins the node.
func (u *withUp) prepare(c *settingsChange) error {
	giveAgentUIDs(c.after.Agents)
	var err error
	if u.exe, err = cli.StableExecutable(); err != nil {
		return err
	}
	if err := u.ctx.Err(); err != nil {
		return err
	}
	if u.svc != nil {
		_, running, err := u.svc.state(u.ctx)
		if err != nil {
			return err
		}
		u.running = running && u.haveSaved
		// An installed service is stopped also between the system's
		// attempts to start it.
		if u.svc.installed() {
			if err := u.stop(c); err != nil {
				return err
			}
		}
	}
	joined, err := u.join()
	if err != nil {
		return u.startAgain(c, err)
	}
	c.after.PeerID, c.after.NetworkID, c.after.MeshURL = joined.peerID, joined.networkID, joined.meshURL
	if u.svc != nil && !u.foreground {
		c.after.Service = u.svc.id()
	}
	return nil
}

func (u *withUp) serve(c *settingsChange) error {
	if u.foreground || u.svc == nil {
		return nil
	}
	if u.running {
		return u.serviceChange.serve(c)
	}
	// No node ran that taking the change back would bring back: what the
	// owner set up stays, for them to run.
	if err := u.start(c.after); err != nil {
		return &standsError{fmt.Errorf("start the background service: %w\nThe node has joined; run it yourself with:\n  %s run -data-dir %s", err, shellQuote(u.exe), shellQuote(u.dataDir))}
	}
	return nil
}

// checkSavedAgent checks an agent with the owner's configuration that the
// node starts it with: as saved with it, under what the node's agent.env
// pins, which may differ from this shell's (agentConfig.ownerVars). Client
// setup and interactive questions use the invoking shell's configuration.
func checkSavedAgent(ctx context.Context, a *agentConfig, dataDir string, service bool) error {
	pinned, err := agentPins(*a, dataDir)
	if err != nil {
		return err
	}
	return checkAgent(ctx, a, dataDir, service, a.ownerVars(pinned))
}

// checkKeptAgent is checkSavedAgent for a saved agent that a command leaves
// as it is while it starts the node (`up`) or restarts it with a change of
// another agent (saveAndRestart). One that can't start is no reason to keep
// the node down or to refuse the change: the node starts it unavailable and
// its other agents as usual (newAgents). It is left as saved, and out says
// why. It fails only for what stops the node
// from starting at all: a name it can't serve, or an agent.env it can't read.
func checkKeptAgent(ctx context.Context, a *agentConfig, dataDir string, service bool, out io.Writer) error {
	checked := *a
	err := checkSavedAgent(ctx, &checked, dataDir, service)
	if err == nil {
		*a = checked
		return nil
	}
	if ctx.Err() != nil {
		return err
	}
	if nameErr := agentNameError(a.effectiveName()); nameErr != nil {
		return nameErr
	}
	if _, pinErr := agentPins(*a, dataDir); pinErr != nil {
		return pinErr
	}
	fmt.Fprintf(out, "Agent %s has a problem, and its tasks will fail until it is fixed and the node restarted; the node's other agents are not affected: %v\n", caller.ShownAgentName(a.effectiveName()), err)
	return nil
}

// addAgent checks a new or changed agent, with the owner's configuration as
// this shell has it, or with savedEnv as it was saved with a, and puts it
// among the node's agents as change allows: in place of the one with its
// ID, or without an ID of its name, or next to them. No other agent may
// have its name or ID.
func addAgent(ctx context.Context, c *config, a agentConfig, service, savedEnv bool, change agentChange) error {
	// The agent keeps the owner's configuration saved with it, or takes
	// this shell's, and is checked as the node starts it with that.
	if !savedEnv {
		a.Env = agentOwnerEnv(a.Runtime, a.policy())
	}
	// An agent this node can't hold at its level is refused before it is
	// saved; one saved earlier refuses its tasks instead (newAgent).
	if err := agentIsolationError(a); err != nil {
		return err
	}
	if err := checkSavedAgent(ctx, &a, c.dataDir, service); err != nil {
		return err
	}
	// A new agent, or one set up anew, gets an ID in the network no agent
	// had; a changed one keeps its own, and one saved before UIDs gets one.
	if a.UID == "" {
		a.UID = newAgentUID()
	}
	if a.ID == "" {
		if i := slices.IndexFunc(c.agents, func(o agentConfig) bool { return o.Name == a.Name }); i >= 0 {
			a.ID = c.agents[i].stateKey()
		} else {
			a.ID = newAgentID(a.Name, c.agents)
		}
	}
	// The saved agents may have changed since the command read them, such
	// as by another command run meanwhile; change says what is allowed.
	replaced := slices.ContainsFunc(c.agents, func(o agentConfig) bool { return o.stateKey() == a.ID })
	switch {
	case change == agentNew && slices.ContainsFunc(c.agents, func(o agentConfig) bool { return o.Name == a.Name }):
		return fmt.Errorf("this machine already offers an agent named %s: change it with 'agentiscaled agent set %s -FLAG VALUE', or set it up anew with 'agentiscaled agent add -replace'", caller.QuotedAgentName(a.Name), a.Name)
	case change == agentNew && replaced:
		return fmt.Errorf("another agent took the id %s while this command ran: run it again", caller.ShownAgentName(a.ID))
	case change == agentUpdate && !replaced:
		return fmt.Errorf("agent %s was removed or changed while this command ran: see 'agentiscaled agent list' and run it again", caller.QuotedAgentName(a.Name))
	}
	agents := slices.DeleteFunc(slices.Clone(c.agents), func(o agentConfig) bool { return o.stateKey() == a.ID })
	for _, o := range agents {
		if o.Name == a.Name {
			return fmt.Errorf("this machine already offers an agent named %s", caller.QuotedAgentName(a.Name))
		}
	}
	for i := range c.agents {
		if c.agents[i].stateKey() == a.ID {
			c.agents[i] = a
			return nil
		}
	}
	c.agents = append(c.agents, a)
	return nil
}

// connectClients adds choice to saved, the owner's choice of agent clients,
// and connects them with the agentiscale next to this agentiscaled, or prints
// how to. It answers which runtimes it tried to give the agentiscale plugin,
// with its skill.
func connectClients(ctx context.Context, out io.Writer, ask *wizard, saved, choice string) (brings map[string]bool, err error) {
	if err := nodestate.SetAgentClients(clients.Add(saved, choice)); err != nil {
		return nil, err
	}
	exe, err := clientExecutable()
	switch {
	case err != nil:
		fmt.Fprintf(out, "\nAgent clients: %v. Then connect them with 'agentiscale client connect'.\n", err)
	case choice == clients.None:
		clients.PrintSteps(out, exe)
	default:
		var in *bufio.Reader
		if ask != nil {
			in = ask.in
		}
		brings = clients.BringsPlugin(ctx, choice)
		clients.Connect(ctx, out, in, choice, exe, false)
	}
	return brings, nil
}

// nextSteps connects the agent clients (connectClients), takes the skill step,
// if any, and says what the owner can do next. A choice of clients not made in
// this run (chose) gives way to the owner's as it is now: another command may
// have changed it since this one started. None changes the clients until the
// skill step is done, which goes by the plugins they have. It answers ctx's
// error when it was stopped, as with Ctrl-C, while waiting for the owner.
func nextSteps(ctx context.Context, out io.Writer, ask *wizard, chose bool, choice string, c config, skill *skillStep) error {
	var brings map[string]bool
	saved, done, err := clients.Begin(ctx, out, c.dataDir)
	if err == nil {
		defer done()
		if !chose {
			choice = cmp.Or(saved, choice)
		}
		brings, err = connectClients(ctx, out, ask, saved, choice)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	} else if err != nil {
		fmt.Fprintf(out, "\nLeft every agent client as it is: %v.\n", err)
	}
	if skill != nil {
		skill.connecting = brings
		if err := skill.run(ctx, out); err != nil {
			return err
		}
	}
	fmt.Fprintln(out, "\nConnect or disconnect agent clients later with 'agentiscale client connect' or 'agentiscale client disconnect'.")
	if len(c.agents) == 0 {
		fmt.Fprintln(out, "Offer an agent from this machine with 'agentiscaled agent add'.")
	}
	return nil
}

// checkAgent checks an agent's settings before anything is enrolled or
// started, so a background service does not restart forever on a bad
// setting, and fixes its name to the runtime's default when it has none and
// its command to an absolute path that the service finds. env is the
// agent's own configuration of its runtime (agentConfig.ownerVars).
func checkAgent(ctx context.Context, a *agentConfig, dataDir string, service bool, env ownerSettings) error {
	spec, ok := runtimes[a.Runtime]
	if !ok {
		return fmt.Errorf("agent runtime %q: unknown (have %s)", a.Runtime, strings.Join(runtimeNames(), ", "))
	}
	a.Name = a.effectiveName()
	if err := agentNameError(a.Name); err != nil {
		return err
	}
	// An agent run as its CLI's ACP agent without a command line of its
	// own runs the runtime's.
	if a.ACP && a.Runtime != "acp" {
		line, err := runtimeACPCommand(a.Runtime)
		if err != nil {
			return fmt.Errorf("agent %s: %w; %s", a.Name, err, fixInSettings(dataDir))
		}
		if a.Command == "" {
			if a.Command, a.Args, err = splitACPCommand(line); err != nil {
				return err
			}
		}
	}
	if err := agentIDError(a.ID); err != nil {
		return fmt.Errorf("agent %s: %w; %s", a.Name, err, fixInSettings(dataDir))
	}
	if a.Dir == "" {
		return fmt.Errorf("agent %s has no directory to work in", a.Name)
	}
	dir, err := filepath.Abs(a.Dir)
	if err != nil {
		return err
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("agent %s: %s is not a directory", a.Name, dir)
	}
	a.Dir = dir
	if err := agentDirApart(dir, dataDir); err != nil {
		return err
	}
	command := a.Command
	if command == "" {
		command = spec.defaultCommand
	}
	if command == "" {
		return fmt.Errorf("agent %s: the %s runtime needs the agent's command", a.Name, a.Runtime)
	}
	if path, err := exec.LookPath(command); err == nil {
		if abs, err := filepath.Abs(path); err == nil {
			a.Command = abs
		}
	} else {
		return fmt.Errorf("agent command %q not found: %w", command, err)
	}
	// How the agent's CLI is checked here: never outside the sandbox for
	// an agent the node can't hold (rule I1).
	policy := a.checkedPolicy(dataDir, agentIsolationError(*a))
	if a.Definition != "" {
		if _, err := loadDefinition(definitionCopy(dataDir, a.stateKey(), a.Definition)); err != nil {
			return fmt.Errorf("agent %s: its definition: %w; give it again with 'agentiscaled agent set %s -definition FILE'", a.Name, err, a.Name)
		}
	}
	profileDir := agentProfileDir(dataDir, a.stateKey())
	// The runtime checks the rest, such as the agent's own sign-in: the
	// node does, for an os agent, in its sandbox.
	signedIn := func() bool {
		return spec.signedIn == nil || spec.signedIn(a.Command, profileDir, policy, env)
	}
	if checkedInNode(*a, dataDir) {
		check, err := askNodeCheck(ctx, dataDir, *a)
		switch {
		case errors.Is(err, errNoNodeToCheck):
			// The node checks it as it starts it.
			return nil
		case err != nil:
			return err
		case check.Err != "":
			return errors.New(check.Err)
		}
		signedIn = func() bool { return check.SignedIn }
	} else if _, err = a.newRuntime(ctx, dataDir, env); err != nil {
		return err
	}
	// A credential in this shell's environment does not reach the
	// background service.
	if service && !signedIn() {
		_, shown, err := spec.login(context.Background(), a.Command, profileDir, policy, env)
		if err != nil {
			return err
		}
		return fmt.Errorf("%s is signed in only through this shell's environment, which the background service does not get: run\n  %s\nor use -foreground and start 'agentiscaled run' from this shell", a.Runtime, shown)
	}
	return nil
}

// checkJoined says when the node's settings name a peer whose identity is
// gone, as after an interrupted reset: a command that does not join, such
// as `agent add`, stops then. A node that runs holds its store, and has
// joined.
func checkJoined(dataDir string) error {
	store, err := meshnode.NewStore(dataDir)
	if err != nil && strings.Contains(err.Error(), "file lock") {
		return nil
	} else if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer store.Close()
	identity, _ := store.LoadIdentity()
	meshURL, _ := store.LoadControlPlaneURL()
	if len(identity) == 0 || meshURL == "" {
		return notJoinedError(dataDir)
	}
	return nil
}

// enrollNew enrolls the node with its new key; tests stand in for the mesh.
var enrollNew = enrollOnly

type joinedNode struct {
	peerID    string
	networkID string
	meshURL   string
}

// hasIdentity tells whether the node in dataDir has joined a network,
// without waiting for its store. A store another agentiscaled holds counts
// as joined: a node is running there, and ensureJoined decides for it once
// that one is stopped.
func hasIdentity(dataDir string) bool {
	joined, err := meshnode.HasIdentity(dataDir)
	return joined || err != nil
}

// ensureJoined enrolls the node unless it already has an identity: with a
// join code or an OIDC token if one is given, otherwise on the
// owner's sign-in through the browser. A joined node is left as it is.
func ensureJoined(ctx context.Context, c *config, auth authConfig, out io.Writer) (joinedNode, error) {
	if err := os.MkdirAll(c.dataDir, 0o700); err != nil {
		return joinedNode{}, err
	}
	store, err := meshnode.NewStore(c.dataDir)
	if storeHeld(err) {
		return joinedNode{}, fmt.Errorf("another agentiscaled is using %s; stop it first", c.dataDir)
	} else if err != nil {
		return joinedNode{}, fmt.Errorf("open store: %w", err)
	}
	identity, _ := store.LoadIdentity()
	meshURL, _ := store.LoadControlPlaneURL()
	priv := meshnode.GetOrGenerateKey(store)
	store.Close()
	pid, err := peer.IDFromPrivateKey(priv)
	if err != nil {
		return joinedNode{}, err
	}
	if len(identity) > 0 && meshURL != "" {
		if h, err := loadHalt(c.dataDir); err != nil {
			return joinedNode{}, err
		} else if h != nil {
			return joinedNode{}, errors.New(h.Message)
		}
		network := networkFromMeshURL(meshURL)
		if s, err := loadSettings(c.dataDir); err == nil && s.NetworkID != "" {
			network = s.NetworkID
		}
		if c.networkID != "" && network != "" && c.networkID != network {
			return joinedNode{}, fmt.Errorf("this node is in network %s; to move it to network %s, run %s, then %s", network, c.networkID, quoteCommand(resetCommand(c.dataDir)), quoteCommand(upCommand(c.dataDir)+" -network "+c.networkID))
		}
		fmt.Fprintln(out, "This node has already joined; keeping its identity.")
		return joinedNode{peerID: pid.String(), networkID: network, meshURL: meshURL}, nil
	}
	if c.joinCodePath == "" && c.oidcTokenPath == "" {
		token, err := deviceLogin(ctx, auth, out)
		if err != nil {
			return joinedNode{}, err
		}
		c.signInToken = token
		defer func() { c.signInToken = "" }()
	}
	// A stop recorded for an identity the node no longer has, as after
	// `reset`, does not apply to the new one. Clear it before enrolling: an
	// enrollment that saves its credential and then fails to reach a router
	// is retried as an already joined node, which a stale stop would block.
	if err := os.Remove(filepath.Join(c.dataDir, haltFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return joinedNode{}, err
	}
	network, err := enrollNew(ctx, *c)
	if err != nil {
		return joinedNode{}, err
	}
	store, err = meshnode.NewStore(c.dataDir)
	if err != nil {
		return joinedNode{}, fmt.Errorf("open store: %w", err)
	}
	defer store.Close()
	meshURL, _ = store.LoadControlPlaneURL()
	return joinedNode{peerID: pid.String(), networkID: network, meshURL: meshURL}, nil
}

// enrollSignedIn asks the control service to admit this node to one of the
// signed-in owner's networks: networkID, or their first when it is empty. A
// network whose mesh is still starting, as on a first sign-in, answers 503,
// so it asks again for up to five minutes.
func enrollSignedIn(ctx context.Context, control, token, networkID, peerID, machineName string) (joinAnswer, error) {
	body := map[string]string{"peer_id": peerID}
	if machineName != "" {
		body["machine_name"] = machineName
	}
	if networkID != "" {
		body["network_id"] = networkID
	}
	deadline := time.Now().Add(enrollWait)
	told := false
	for {
		answer, status, err := postJoin(ctx, strings.TrimSuffix(control, "/")+"/v1/enroll", token, body)
		if status == http.StatusForbidden && err != nil && strings.Contains(err.Error(), "scheduled for deletion") {
			// Account management is in the console, not in agentiscaled.
			return answer, fmt.Errorf("%w; restore your account in the console (%s), then try again", err, consoleURL)
		}
		if status != http.StatusServiceUnavailable || time.Now().After(deadline) {
			return answer, err
		}
		if !told {
			log.Printf("your network is starting; waiting for it (this takes about a minute the first time)")
			told = true
		}
		select {
		case <-ctx.Done():
			return answer, ctx.Err()
		case <-time.After(enrollRetry):
		}
	}
}

// consoleURL is where owners manage their account and network.
const consoleURL = "https://console.agentiscale.net"

var (
	enrollWait  = 5 * time.Minute
	enrollRetry = 5 * time.Second
)

// RunDown is `agentiscaled down`: it stops the background service and removes
// it, so it does not start at login; the node's identity and settings stay,
// and `up` starts it again without signing in.
func RunDown(args []string, out io.Writer) error { return takeDown(machineServices, args, out) }

func takeDown(services *serviceManager, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("down", flag.ContinueOnError)
	dataDir := nodestate.DataDirFlags(fs, "Data directory of the node")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}
	dir, err := filepath.Abs(*dataDir)
	if err != nil {
		return err
	}
	if !dataDirGiven(fs) {
		noteCurrentNode(out, dir)
	}
	svc, err := services.newService(context.Background(), dir)
	if err != nil {
		return err
	}
	if svc == nil {
		return errors.New("no background service on this system")
	}
	installed := svc.installed()
	if err := svc.remove(); err != nil {
		return err
	}
	// The service may not have been all that starts the node.
	runs, err := nodeRuns(dir)
	if runs {
		err = fmt.Errorf("the node in %s still runs: stop its 'agentiscaled run' process, or what starts that", dir)
	}
	if err != nil {
		printServiceNotes(out, svc)
		if installed {
			return fmt.Errorf("stopped %s, but %w", svc.name(), err)
		}
		return fmt.Errorf("no background service is installed for this node, but %w", err)
	}
	if installed {
		fmt.Fprintf(out, "Stopped %s. The node keeps its identity; %s starts it again.\n", svc.name(), quoteCommand(upCommand(dir)))
	} else {
		fmt.Fprintf(out, "The node in %s has no background service installed; %s installs it.\n", dir, quoteCommand(upCommand(dir)))
	}
	printServiceNotes(out, svc)
	return nil
}

func printServiceNotes(out io.Writer, svc service) {
	for _, note := range serviceNotes(svc) {
		fmt.Fprintf(out, "Note: %s\n", note)
	}
}

// RunStatus is `agentiscaled status`.
func RunStatus(ctx context.Context, args []string, out io.Writer) error {
	return showStatus(ctx, machineServices, args, out)
}

func showStatus(ctx context.Context, services *serviceManager, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	dataDir := nodestate.DataDirFlags(fs, "Data directory of the node")
	if err := cli.Parse(fs, args); err != nil {
		return err
	}
	dir, err := filepath.Abs(*dataDir)
	if err != nil {
		return err
	}
	s, err := loadSettings(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	saved := err == nil
	h, err := loadHalt(dir)
	if err != nil {
		return err
	}
	// Nodes started directly with flags have an enrollment (and, while they
	// run, a socket) but no saved settings. With neither there is no node here.
	if !saved && h == nil && !exists(filepath.Join(dir, meshnode.StoreFile)) &&
		!exists(filepath.Join(dir, nodeclient.MeshSocketName)) {
		fmt.Fprintf(out, "No node set up in %s.%s Run %s to set one up there.\n", dir, nodestate.CurrentNote(dir), quoteCommand(upCommand(dir)))
		return nil
	}
	fmt.Fprintf(out, "Data:     %s\n", dir)
	fmt.Fprintf(out, "Context:  %s\n", contextStatus(dir))
	serviceRuns := false
	if saved {
		serviceRuns = printSavedNodeStatus(services, out, dir, s)
	}
	if h != nil {
		fmt.Fprintf(out, "Mesh connection: %s\n", h.Message)
		return nil
	}
	switch err := nodeReady(ctx, dir); {
	case err == nil:
		fmt.Fprintln(out, "Mesh connection: connected")
	case serviceRuns && errors.Is(err, errNodeNotRunning):
		// The node opens its socket once it has reached its network.
		fmt.Fprintf(out, "Mesh connection: node starting; see %s\n", filepath.Join(dir, logFile))
	default:
		fmt.Fprintf(out, "Mesh connection: %v\n", err)
	}
	return nil
}

// contextStatus says whether the node in dir is agentiscale's current
// node, and how to make it so when it is not.
func contextStatus(dir string) string {
	cs, err := nodestate.LoadClientSettings()
	if err != nil {
		return fmt.Sprintf("unknown (%v)", err)
	}
	name, current := cs.NameOf(dir), cs.CurrentName()
	switch {
	case name == current:
		return name + ", the current node"
	case name == "":
		return fmt.Sprintf("none; the current node is %s, and %s makes this one current", current, quoteCommand(upCommand(dir)))
	default:
		return fmt.Sprintf("%s; the current node is %s, and 'agentiscale context use %s' switches", name, current, name)
	}
}

func printSavedNodeStatus(services *serviceManager, out io.Writer, dir string, s settings) bool {
	if s.PeerID == "" {
		fmt.Fprintf(out, "Node:     not joined (%s)\n", s.MachineName)
		fmt.Fprint(out, rejoinSteps(dir, true))
	} else {
		fmt.Fprintf(out, "Node:     %s (%s)\n", s.PeerID, s.MachineName)
		fmt.Fprintf(out, "Network:  %s\n", s.network())
		fmt.Fprintf(out, "Mesh:     %s\n", s.MeshURL)
	}
	for _, a := range s.Agents {
		name := a.effectiveName()
		if agentNameError(name) != nil {
			fmt.Fprintf(out, "Agent:    %s (%s) in %s, %s\n", caller.ShownAgentName(name), a.Runtime, a.Dir, invalidNameState(dir))
			continue
		}
		fmt.Fprintf(out, "Agent:    %s (%s) in %s\n", name, a.Runtime, a.Dir)
	}
	fmt.Fprintf(out, "HTTP API: %s\n", httpAPIStatus(dir, s.BindAddr, nodeListening(dir)))
	svc, err := services.newService(context.Background(), dir)
	if err != nil {
		fmt.Fprintf(out, "Service:  %v\n", err)
	} else if svc != nil {
		state, serviceRuns, err := svc.state(context.Background())
		if err != nil {
			state += fmt.Sprintf(" (%v)", err)
		}
		fmt.Fprintf(out, "Service:  %s, %s\n", svc.name(), state)
		printServiceNotes(out, svc)
		return serviceRuns
	}
	return false
}

var errNodeNotRunning = errors.New("node not running")

// exists reports whether path is there; an error other than its absence
// counts as there, so status goes on to say what it can.
func exists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, os.ErrNotExist)
}

// nodeReady asks the running node, over its Unix socket, whether it holds an
// authenticated connection to its network's router.
func nodeReady(ctx context.Context, dataDir string) error {
	socket := filepath.Join(dataDir, nodeclient.MeshSocketName)
	if _, err := os.Stat(socket); err != nil {
		return errNodeNotRunning
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://node/readyz", nil)
	if err != nil {
		return err
	}
	resp, err := nodeclient.SocketClient(socket).Do(req)
	if err != nil {
		return errNodeNotRunning
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("not connected to the mesh")
	}
	return nil
}

func waitReady(ctx context.Context, dataDir string, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		err := nodeReady(ctx, dataDir)
		if err == nil || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// shellQuote quotes s for a POSIX shell when it needs it.
func shellQuote(s string) string {
	return cli.ShellQuote(s)
}
