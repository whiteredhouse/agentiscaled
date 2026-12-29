package node

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/agentmesh/sdk/meshnet"
	"github.com/google/uuid"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/sandbox"
	"golang.org/x/net/http/httpproxy"
)

// The node's rules for isolated agents, which every path that starts an
// agent's CLI, keeps its sign-in or shows its state follows, also when
// they run at once (I6); each test that checks one names it:
//
//   - I1, whole process or none: every process of an os agent's CLI (its
//     turns, resumed sessions, and checks of its version and sign-in)
//     runs in a sandbox the node prepared for it. Where the node can't
//     hold an agent at its level, no process of its CLI starts at all:
//     newRuntime refuses it before any check, and the agent is
//     unavailable. How a check runs comes from that agent's settings for
//     that check alone (agentChecks), never from state another check can
//     change. Only the owner's own sign-in, run in their terminal, is
//     outside.
//   - I2, the node keeps the sign-in: nothing a sandboxed process wrote
//     reaches the agent's profile or its token. A run signs in to
//     the node's relay with a placeholder of its own, and neither it nor a
//     check ever holds the agent's sign-in (provider_relay.go). A sign-in
//     that renews is renewed by the node, outside the sandbox, from the
//     provider. Only the node
//     writes the profile's sign-in, under the profile's lock
//     (lockProfile); the owner's new sign-in goes beside it, never
//     anywhere else (a sign-in whose folder can't be made fails), and the
//     node takes it in, whole as it was read, before it reads the sign-in
//     and after every renewal, done or failed, so the owner's latest
//     always wins, over a renewal and over its error.
//   - I3, shown state is real: an agent the node couldn't start is
//     unavailable, with why, in agent list, the local agent API, its
//     service metadata and catalog status, and network agent list; it is
//     never shown idle, and takes no channel's events.
//   - I4, a task's state lives as long as its task: made at its first
//     turn, removed when it ends or the node stops it, and what the
//     node's last run left is removed as it starts.
//   - I5, one check of the level: isolationRefusal, at agent add and set,
//     as the node starts or reloads an agent, and before each turn.
//   - I6, at once as one at a time: an agent's starts, checks, turns and
//     commands may run at the same time, also two services of one agent
//     during a reload. What they share is either made for each of them
//     and never changed after, or held by one lock for the whole
//     read-decide-write; each rule that shares anything has a test that
//     runs it at once.
//   - I7, a crash brings nothing back: a sign-in, the settings (each
//     agent's level), a definition, a drain or the API token, once
//     replaced or removed, stays so after a crash at any point. A change
//     of an agent takes effect as the settings are saved, its definition
//     with it: the new copy has a name of its own, which only the new
//     settings name (definitionCopyOf). The node changes those files only
//     through the durable steps (durable.go), each synced before the
//     next. A step that fails before its change changes nothing; a sync
//     that fails after its change stops the process, as a crash would,
//     and the node starts again from what the disk holds, so what it runs
//     never differs from what it reads.
//     (TestStateFilesChangeOnlyDurably, TestStateWritesFailWhole, which
//     fails each write at each of its calls in turn, and
//     TestAgentsChangeIsWhole, which does the same to a whole change of
//     the agents, settingsChange.apply)

// The isolation levels of the runtime standard (RT-LVL-1): what enforces
// the boundary around an agent's runs.
const (
	// isolationNone runs the agent as its owner would run its CLI.
	isolationNone = "none"
	// isolationOS runs the agent's whole CLI, and everything it starts, in
	// a sandbox the node makes for each run (internal/sandbox), reaching
	// the network only through the native Agent Mesh gateway proxy.
	isolationOS = "os"
	// isolationVM runs each agent in a microVM of its own. The node makes
	// none: it runs an agent at vm only where whoever started it gave the
	// agent the machine (agentConfig.ownVM), and then without a sandbox.
	isolationVM = "vm"
)

// isolationFlagUsage documents -isolation (agent add, agent set) and
// -agent-isolation (an agent given on the node's command line), whose
// command calls the owner-config flag ownerConfigFlag.
func isolationFlagUsage(ownerConfigFlag string) string {
	return "Isolation level of the agent's runs: none runs its CLI as you would run it; os runs the whole CLI, and everything it starts, in a sandbox the node makes for each run, which reaches the network only through the node's proxy and needs " + ownerConfigFlag + "=false; vm runs the agent in a microVM of its own (default: os with " + ownerConfigFlag + "=false, none with your own configuration)"
}

// checkIsolationLevel checks a level given to flag, such as -isolation.
func checkIsolationLevel(flag, level string) error {
	switch level {
	case isolationNone, isolationOS, isolationVM:
		return nil
	}
	return fmt.Errorf("%s %q: use none, os or vm", flag, level)
}

// checkIsolation is isolationRefusal; tests that add agents but run none of
// their turns replace it, so that they pass on every platform.
var checkIsolation = isolationRefusal

// agentIsolationError is checkIsolation for agent a, naming it, or nil.
func agentIsolationError(a agentConfig) error {
	if err := checkIsolation(a); err != nil {
		return fmt.Errorf("agent %s can't run at -isolation %s: %w", caller.QuotedAgentName(a.effectiveName()), a.isolation(), err)
	}
	return nil
}

// isolation is the agent's level: the one its owner chose, else os for an
// agent with its own configuration and none for one with the owner's.
func (a agentConfig) isolation() string {
	if a.Isolation != "" {
		return a.Isolation
	}
	if a.policy().OwnerConfig {
		return isolationNone
	}
	return isolationOS
}

// isolationManifest is what the node needs to hold a runtime's whole CLI in
// its sandbox: what the run reaches, which of the CLI's state it keeps per
// task, and the variables of the runtime's own it passes on.
type isolationManifest struct {
	// platforms are the systems (GOOS) where the node holds the runtime
	// at os, each one checked by its tests. The runtime standard's status
	// table says the same for each platform.
	platforms []string
	// providerHosts are the model provider's endpoints, which every run
	// reaches through the proxy (RT-LVL-5), for a runtime without relay.
	// Every runtime here has one.
	providerHosts []string
	// stateFiles are the files of the agent's profile a task's state
	// starts from: its configuration and sign-in (RT-LVL-8). Everything
	// else the CLI writes there during the task stays in the task's copy.
	stateFiles []string
	// env names the runtime's own variables that pass into the run, of
	// those the runtime sets.
	env []string
	// fixedEnv are variables every run of the runtime gets.
	fixedEnv []string
	// tmpEnv name variables set to the run's temporary folder.
	tmpEnv []string
	// nestedOn are the systems where the CLI starts a sandbox of its own
	// for the commands it runs inside the node's (sandbox.Policy.Nested),
	// if the machine lets it (nested).
	nestedOn []string
	// homeEnv is the variable that locates the CLI's configuration and
	// sign-in, which a run's and a check's copy of the profile replaces.
	homeEnv string
	// install is what the CLI at exe reads besides itself, such as the
	// files of its install, or nil.
	install func(exe string) []string
	// token, for a runtime that signs in at os with one line, a long-lived
	// token or an API key, is where the node keeps it, apart from the
	// profile a task copies.
	token *tokenSignIn
	// relay, for a runtime whose runs reach its provider only through the
	// node's relay, which keeps the agent's sign-in out of them (rule I2):
	// how it does. Such a runtime needs no providerHosts.
	relay *relaySpec
}

// nested says whether the CLI keeps a sandbox of its own inside the node's
// on this machine. Where it can't, the node's is the only layer, which
// enforces the whole policy (RT-LVL-2).
func (m isolationManifest) nested() bool {
	return slices.Contains(m.nestedOn, goruntime.GOOS) && sandboxCanNest()
}

// sandboxCanNest is sandbox.CanNest, asked until it is sure; tests replace it.
var sandboxCanNest = onceSure(sandbox.CanNest)

// onceSure asks probe until it answers without an error and keeps that
// answer while the node runs, so that agents' runs don't go back and forth
// between one layer and two. While probe fails the answer is true, which
// takes no layer away: if the system does refuse the second, the turn fails.
func onceSure(probe func() (bool, error)) func() bool {
	var mu sync.Mutex
	var sure, can bool
	return func() bool {
		mu.Lock()
		defer mu.Unlock()
		if !sure {
			answer, err := probe()
			if err != nil {
				log.Printf("sandbox: could not tell whether this system lets a CLI start a sandbox of its own inside the node's, so it keeps its own: %v", err)
				return true
			}
			sure, can = true, answer
		}
		return can
	}
}

// oneLayerNote tells the owner of an os agent that its CLI, which keeps a
// sandbox of its own on this system, can't here, why, and what that changes.
// It is "" for any other agent. nested is isolationManifest.nested.
func oneLayerNote(a agentConfig, nested bool) string {
	if nested || a.isolation() != isolationOS || !slices.Contains(isolationManifests[a.Runtime].nestedOn, goruntime.GOOS) {
		return ""
	}
	return fmt.Sprintf("Agent %s runs in the node's sandbox alone: this system's AppArmor rules let %s start no second one inside it for the commands it runs. The node's still holds those commands to the agent's policy, but they can use the agent's model during the turn, though never read its sign-in.", caller.QuotedAgentName(a.effectiveName()), a.Runtime)
}

// agentLayerNote is oneLayerNote for a command that adds or changes a.
func agentLayerNote(a agentConfig) string {
	if a.isolation() != isolationOS {
		return ""
	}
	return oneLayerNote(a, isolationManifests[a.Runtime].nested())
}

// tokenSignIn is where an os agent's sign-in token is kept, and how its CLI
// signs in without it (isolationManifest.token).
type tokenSignIn struct {
	// file is its name in the agent's state directory.
	file string
	// standIn is a credential like token, made from secret, and the
	// variable the CLI takes it from.
	standIn func(token, secret string) (name, credential string)
	// command is the CLI's own command that makes a token, which the
	// owner runs to sign the agent in.
	command []string
}

// isolationManifests are the runtimes the node can hold at os. A runtime
// without one is refused os everywhere.
var isolationManifests = map[string]isolationManifest{
	"claude": {
		platforms: []string{"linux", "darwin"},
		// Anthropic's API, only through the relay: a run's egress allows no
		// provider.
		relay: claudeRelay,
		// No .credentials.json, and on macOS no Keychain item, which a
		// run would refresh: the agent's sign-in is its token.
		stateFiles: []string{".claude.json", "settings.json"},
		token:      claudeToken,
		env:        []string{"CLAUDE_CONFIG_DIR", "CLAUDE_CODE_DISABLE_CLAUDE_MDS", "CLAUDE_CODE_DISABLE_BUNDLED_SKILLS"},
		// No telemetry or update checks: they would only be refused.
		fixedEnv: []string{"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "DISABLE_AUTOUPDATER=1"},
		tmpEnv:   []string{"CLAUDE_CODE_TMPDIR"},
		homeEnv:  "CLAUDE_CONFIG_DIR",
	},
	"codex": {
		platforms: []string{"linux", "darwin"},
		// OpenAI, with an API key or a ChatGPT sign-in, only through the
		// relay: a run's egress allows no provider.
		relay: codexRelay,
		// Its configuration is ignored (--ignore-user-config), so the run
		// needs no file but its placeholder sign-in.
		env: []string{"CODEX_HOME", networkTokenEnv, githubTokenEnv},
		// On Linux Codex holds the commands it runs in its own
		// bubblewrap sandbox, read-only, inside the node's, except where
		// AppArmor refuses it that (Ubuntu 26.04). macOS lets
		// a sandboxed process start no other sandbox, so there the
		// node's is the only layer, for Codex and its commands alike.
		nestedOn: []string{"linux"},
		homeEnv:  "CODEX_HOME",
		install: func(exe string) []string {
			if dir := codexInstallDir(exe); dir != "" {
				return []string{dir}
			}
			return nil
		},
	},
}

// sandboxAvailable says whether the node's sandbox can start here; tests
// replace it.
var sandboxAvailable = sandbox.Available

// isolationRefusal says why agent a can't run at its level on this
// machine, and how to fix it, or nil when it can. The node checks it when
// an agent is added or changed, when it starts the agent and before each
// turn (RT-LVL-1): an agent never runs at a lower level than its own.
func isolationRefusal(a agentConfig) error {
	level := a.isolation()
	switch level {
	case isolationNone:
		return nil
	case isolationVM:
		return vmRefusal(a)
	case isolationOS:
	default:
		return fmt.Errorf("unknown isolation level %q (have none, os, vm)", level)
	}
	if a.policy().OwnerConfig {
		return errors.New("-isolation os needs the agent's own configuration: a run in the sandbox would write yours, which runs outside it later. Use -owner-config=false, or -isolation none")
	}
	if a.runsACP() {
		return fmt.Errorf("this node can't hold an ACP agent's whole process in its sandbox yet: use -isolation none, which runs it without the sandbox")
	}
	m, ok := isolationManifests[a.Runtime]
	if !ok || !slices.Contains(m.platforms, levelSystem) {
		return fmt.Errorf("this node can't hold %s's whole process in its sandbox on %s yet: use -isolation none, which runs it without the sandbox", a.Runtime, levelSystem)
	}
	if err := sandboxAvailable(); err != nil {
		return fmt.Errorf("-isolation os: %w; or use -isolation none, which runs the agent without the sandbox", err)
	}
	return nil
}

// vmRefusal is isolationRefusal at vm: the node makes no VM, so it holds
// the level only where the machine is the agent's own (ownVM), and only for
// a runtime whose own settings hold its runs there (RT-LVL-9).
func vmRefusal(a agentConfig) error {
	switch {
	case !a.ownVM:
		return errors.New("this node can't run an agent at -isolation vm yet: use -isolation os or none")
	case a.policy().OwnerConfig:
		return errors.New("-own-vm needs the agent's own configuration: set the agent's -owner-config=false")
	case a.runsACP():
		return errors.New("-own-vm can't run an ACP agent: nothing would hold its runs read-only")
	case !runtimeMeets(a.Runtime, []string{ruleOwnMachine}):
		return fmt.Errorf("-own-vm can't run %s on %s: without the node's sandbox nothing would hold its runs read-only", a.Runtime, levelSystem)
	}
	return nil
}

// A sandboxedRuntime runs its turns through taskRequest.Sandbox when it is
// set. Only such a runtime runs at os.
type sandboxedRuntime interface {
	// sandboxReads are what its CLI reads besides its own file, such as
	// the files of its install.
	sandboxReads() []string
}

func (*claudeRuntime) sandboxReads() []string { return nil }

// sandboxReads is Codex's install, whose bubblewrap and helpers it starts.
func (r *codexRuntime) sandboxReads() []string {
	exe, _ := r.executable()
	return isolationManifests["codex"].install(exe)
}

// agentIsolation is an os agent's sandbox setup: what each run of it is
// made from, and the state each of its tasks keeps.
type agentIsolation struct {
	agent    agentConfig
	manifest isolationManifest
	dataDir  string
	// profile is the agent's profile, the configuration and sign-in the
	// node keeps; tasks is where its tasks' state goes.
	profile, tasks string
	// forwards are more of the node's loopback addresses its runs reach,
	// for tests: a stand-in model.
	forwards []string
	// egress is the node's egress proxy, which the agent's runs reach the
	// network through.
	egress *nodeEgress
	// relayTransport is the runs' relays' way to the model provider
	// (nodeEgress.relayTransport); tests point it at a stand-in.
	relayTransport func() (*http.Transport, error)
	// oneLayer logs oneLayerNote, before the first run it is true of.
	oneLayer sync.Once

	mu     sync.Mutex
	states map[a2a.TaskID]string
	// undeleted are ended tasks' states that could not be removed, tried
	// again as the next task ends (removeStates).
	undeleted []string
}

// settleSignIn waits, as the agent stops, for a change of its sign-in under
// way (relaySpec.settle).
func (i *agentIsolation) settleSignIn() {
	if spec := i.manifest.relay; spec != nil && spec.settle != nil {
		spec.settle(i.profile)
	}
}

// profileLocks hold each agent profile's sign-in while the node reads,
// installs or renews it (lockProfile).
var profileLocks sync.Map // profile directory -> *sync.Mutex

// lockProfile holds the sign-in of the agent whose profile is profile
// until the returned function is called. Only the node writes a profile's
// sign-in, and always under this lock, whichever of the agent's starts or
// checks does it (rule I2).
func lockProfile(profile string) (unlock func()) {
	v, _ := profileLocks.LoadOrStore(filepath.Clean(profile), new(sync.Mutex))
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// The node's own process alone owns the sandbox: it claims it as it
// starts (claimSandbox), and prepares every run of an agent and every
// sandboxed check of an agent's CLI. Any other process, such as agent add,
// asks the node for those checks (askNodeCheck) and runs none itself.
var sandboxOwner struct {
	sync.Mutex
	dataDir string
	err     error
}

// claimSandbox makes this process, the node running from dataDir, the
// sandbox's owner: it removes what a node that ended without closing its
// runs left, and keeps a record of what each run leaves on the host.
func claimSandbox(dataDir string) error {
	err := sandbox.Recover(filepath.Join(dataDir, "sandbox"))
	sandboxOwner.Lock()
	defer sandboxOwner.Unlock()
	sandboxOwner.dataDir, sandboxOwner.err = dataDir, err
	return err
}

// sandboxOwned says whether this process is the node running from
// dataDir, which owns the sandbox: nil, or why not.
func sandboxOwned(dataDir string) error {
	sandboxOwner.Lock()
	defer sandboxOwner.Unlock()
	switch {
	case sandboxOwner.dataDir != dataDir:
		return errChecksInNode
	case sandboxOwner.err != nil:
		return fmt.Errorf("the node's sandbox: %w", sandboxOwner.err)
	}
	return nil
}

// errChecksInNode refuses a sandboxed check of an agent's CLI in a process
// that isn't the node: the command asks the node for it.
var errChecksInNode = errors.New("an os agent's CLI runs only in the node's sandbox, which only the running node prepares")

func newAgentIsolation(a agentConfig, dataDir string, egress *nodeEgress) *agentIsolation {
	state := agentStateDir(dataDir, a.stateKey())
	iso := &agentIsolation{
		agent:    a,
		manifest: isolationManifests[a.Runtime],
		dataDir:  dataDir,
		profile:  agentProfileDir(dataDir, a.stateKey()),
		tasks:    filepath.Join(state, "tasks"),
		egress:   egress,
		states:   map[a2a.TaskID]string{},

		relayTransport: egress.relayTransport,
	}
	return iso
}

// nested is isolationManifest.nested for the agent's runs. The first time
// they lose the CLI's own sandbox to this system, it says so in the log.
func (iso *agentIsolation) nested() bool {
	nested := iso.manifest.nested()
	if note := oneLayerNote(iso.agent, nested); note != "" {
		iso.oneLayer.Do(func() { log.Printf("sandbox: %s", note) })
	}
	return nested
}

// clearTaskStates removes the task states the node's last run left, of
// every agent: its tasks ended with it. Only the node that has just taken
// the data directory calls it, before any agent starts; an agent made
// later, as for a reload, removes nothing, since the agent it replaces may
// still have tasks (agentService.shutdown removes theirs).
func clearTaskStates(dataDir string) {
	dirs, _ := filepath.Glob(filepath.Join(dataDir, "agents", "*", "tasks"))
	for _, d := range dirs {
		if err := removeRunFiles(d); err != nil {
			log.Printf("the state of tasks from the node's last run is still in %s, which may hold a sign-in: %v; remove it by hand", d, err)
		}
	}
}

// taskState is the task's copy of the agent's state, made at its first
// turn from the profile's state files and kept for its later turns: the
// CLI's sessions, caches and any change to its settings stay in it, and
// go with it when the task ends (endTask). Its sign-in files are the
// node's at every turn: signIn, by name among the runtime's
// (relaySpec.files), over what the task's runs left there.
func (iso *agentIsolation) taskState(task a2a.TaskID, signIn map[string][]byte) (string, error) {
	// A task has one turn at a time, and ends after it (endTask): its
	// state is its turn's alone, and the lock guards only the map (rule
	// I6).
	iso.mu.Lock()
	d, ok := iso.states[task]
	iso.mu.Unlock()
	if ok {
		if err := iso.writeSignIn(d, signIn); err != nil {
			return "", err
		}
		return d, nil
	}
	d = filepath.Join(iso.tasks, fmt.Sprintf("%x", sha256.Sum256([]byte(task)))[:32])
	if err := os.MkdirAll(d, 0o700); err != nil {
		return "", err
	}
	for _, name := range iso.manifest.stateFiles {
		if err := copyRegular(filepath.Join(iso.profile, name), filepath.Join(d, name)); err != nil {
			iso.removeStates(d)
			return "", fmt.Errorf("the task's copy of the agent's %s: %w", name, err)
		}
	}
	if err := iso.writeSignIn(d, signIn); err != nil {
		iso.removeStates(d)
		return "", err
	}
	iso.mu.Lock()
	iso.states[task] = d
	iso.mu.Unlock()
	return d, nil
}

// writeSignIn gives the task's state d the run's sign-in files: its relay's
// placeholder.
func (iso *agentIsolation) writeSignIn(d string, files map[string][]byte) error {
	if iso.manifest.relay == nil {
		return nil
	}
	if err := writeSignInFiles(d, iso.manifest.relay.files, files); err != nil {
		return fmt.Errorf("the run's sign-in with the node's relay: %w", err)
	}
	return nil
}

// writeSignInFiles puts each of files, by name among names, in dir in one
// step, over whatever is there, and removes the names files lacks.
func writeSignInFiles(dir string, names []string, files map[string][]byte) error {
	for _, name := range names {
		dst := filepath.Join(dir, name)
		b, ok := files[name]
		if !ok {
			if err := os.Remove(dst); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			continue
		}
		r := make([]byte, 8)
		rand.Read(r)
		tmp := filepath.Join(dir, ".agentiscale-"+hex.EncodeToString(r))
		if err := os.WriteFile(tmp, b, 0o600); err != nil {
			os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, dst); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	return nil
}

// endTask deletes the task's state.
func (iso *agentIsolation) endTask(task a2a.TaskID) {
	iso.mu.Lock()
	d, ok := iso.states[task]
	delete(iso.states, task)
	iso.mu.Unlock()
	if ok {
		iso.removeStates(d)
	}
}

// removeStates removes the task state d, and those an earlier call could
// not. One that stays is said in the log and tried again as the agent's
// next task ends, and when the node starts (clearTaskStates).
func (iso *agentIsolation) removeStates(d string) {
	iso.mu.Lock()
	dirs := append(iso.undeleted, d)
	iso.undeleted = nil
	iso.mu.Unlock()
	var left []string
	for _, d := range dirs {
		if err := removeRunFiles(d); err != nil {
			log.Printf("agent %s: the state of an ended task is still in %s: %v; the node tries again as the agent's next task ends and when it starts", caller.ShownAgentName(iso.agent.effectiveName()), d, err)
			left = append(left, d)
		}
	}
	iso.mu.Lock()
	iso.undeleted = append(iso.undeleted, left...)
	iso.mu.Unlock()
}

// removeRunFiles removes dir, a folder a run or a check could write, with
// all it holds; tests replace it.
var removeRunFiles = removeWritten

// removeWritten removes dir with all it holds. A process that wrote there
// may have left folders without the owner's write permission, as Go's module
// cache is, which a plain removal stops at: it gives that back and removes
// again. Links are never followed out of dir.
func removeWritten(dir string) error {
	if os.RemoveAll(dir) == nil {
		return nil
	}
	if fi, err := os.Lstat(dir); err == nil && fi.IsDir() {
		_ = os.Chmod(dir, 0o700)
		if root, err := os.OpenRoot(dir); err == nil {
			_ = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return fs.SkipDir
				}
				// Before its entries are read.
				if d.IsDir() {
					_ = root.Chmod(path, 0o700)
				}
				return nil
			})
			root.Close()
		}
	}
	return os.RemoveAll(dir)
}

// dropRunFolder removes a run's or a check's temporary folder.
func dropRunFolder(tmp string) {
	if err := removeRunFiles(tmp); err != nil {
		log.Printf("a run's temporary folder %s could not be removed: %v; remove it by hand", tmp, err)
	}
}

// maxStateFile bounds a profile file a task's state copies.
const maxStateFile = 16 << 20

// copyRegular copies the regular file src, not following a link, to dst;
// a src that isn't there is no error.
func copyRegular(src, dst string) error {
	fi, err := os.Lstat(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", src)
	}
	if fi.Size() > maxStateFile {
		return fmt.Errorf("%s is over %d bytes", src, maxStateFile)
	}
	in, err := openNoFollow(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, io.LimitReader(in, maxStateFile)); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// openNoFollow opens the regular file at path for reading, refusing a
// link in its last part and never waiting on a pipe.
func openNoFollow(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return f, nil
}

// runSandbox is one run's sandbox: its policy made into a sandbox, its
// endpoint on the node's proxy, and its temporary folder. A runtime makes
// its run's processes with command, and gives the run the node's servers
// at the addresses url gives.
type runSandbox struct {
	run          *sandbox.Run
	egress       *meshnet.EgressProxy
	proxySession *meshnet.EgressSession
	stopEgress   func() bool
	// relay is the run's way to its model provider, and relayArgs the CLI's
	// arguments that point it there, for a runtime with one; the variables
	// that do are in extraEnv.
	relay     *providerRelay
	relayArgs []string
	// tmp is the run's temporary folder, state the task's state.
	tmp, state string
	exe        string
	manifest   isolationManifest
	extraEnv   []string
	// nested is whether the CLI keeps a sandbox of its own inside this
	// one (isolationManifest.nestedOn).
	nested bool
}

// nodeEgress is one node's native Agent Mesh egress proxy, which its os
// agents' runs reach the network through. The node that makes it owns it:
// the proxy starts the first time an os agent needs it, which is when the
// node starts that agent (newAgent), so a proxy setting it can't use leaves
// the agent unavailable with why rather than failing each of its turns;
// and it closes when the node stops its agents. Nothing else shares it.
type nodeEgress struct {
	// start is startSandboxEgress; tests replace it.
	start func() (*meshnet.EgressProxy, error)

	mu      sync.Mutex
	started bool
	closed  bool
	p       *meshnet.EgressProxy
	// relayProxy is the proxy the environment named for a URL as the
	// node's egress started, which its runs' relays go through, and
	// relayProxyName the variable it was in.
	relayProxy     func(*url.URL) (*url.URL, error)
	relayProxyName string
	// relayTLS is what the relays check the provider's certificate with
	// (relayTLS), read once too.
	relayTLS *tls.Config
	err      error
}

// errEgressStopped refuses a run once its node has stopped its agents.
var errEgressStopped = errors.New("sandbox egress: the node is stopping")

func newNodeEgress() *nodeEgress {
	return &nodeEgress{start: func() (*meshnet.EgressProxy, error) { return startSandboxEgress(sandboxEgressCeiling()) }}
}

// proxy is the node's egress proxy, started on the first call. A start
// that fails fails every call, with the same error, for the node's life:
// the setting it read does not change until the node starts again.
func (e *nodeEgress) proxy() (*meshnet.EgressProxy, error) {
	if e == nil {
		return nil, errors.New("sandbox egress: no node runs this agent")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, errEgressStopped
	}
	if !e.started {
		e.started = true
		if e.relayProxy, e.relayProxyName, e.err = nodeProxy(); e.err == nil {
			e.relayTLS, e.err = relayTLS()
		}
		if e.err == nil {
			e.p, e.err = e.start()
		}
	}
	return e.p, e.err
}

// relayTransport is the way of one run's relay to the model provider
// (newRelayTransport), through the proxy the environment named when the
// node's egress started: a later change of it holds for neither.
func (e *nodeEgress) relayTransport() (*http.Transport, error) {
	if _, err := e.proxy(); err != nil {
		return nil, err
	}
	return newRelayTransport(e.relayProxy, e.relayProxyName, e.relayTLS), nil
}

// close revokes every run's egress session and waits, up to ctx, until each
// refusal still queued has reached the node's log. Later calls of proxy
// fail with errEgressStopped.
func (e *nodeEgress) close(ctx context.Context) {
	e.mu.Lock()
	e.closed = true
	p := e.p
	e.mu.Unlock()
	if p == nil {
		return
	}
	if err := p.Shutdown(ctx); err != nil {
		log.Printf("sandbox egress: stopping: %v; the log may miss its last refusals", err)
	}
}

// startSandboxEgress starts the node's egress proxy, through the proxy the
// node's environment names for its runs' destinations, hosts, if any.
func startSandboxEgress(hosts []string) (*meshnet.EgressProxy, error) {
	upstream, name, err := sandboxEgressUpstream(hosts)
	if err != nil {
		return nil, err
	}
	p, err := newSandboxEgressGateway(context.Background(), upstream)
	// The error names the variable, never its value, which may hold the
	// proxy's credentials: it is shown wherever the agent's availability is.
	if err != nil && upstream != nil {
		return nil, fmt.Errorf("sandbox egress: the proxy in %s can't be used: %w", name, err)
	}
	if err != nil {
		return nil, fmt.Errorf("sandbox egress: %w", err)
	}
	return p, nil
}

// sandboxEgressUpstream is the proxy the node's environment names for
// hosts, read as Go and curl read it for https: https_proxy or HTTPS_PROXY,
// which may leave out http://, with no_proxy or NO_PROXY exempting hosts.
// It is nil when there is none or every host is exempt. The node's proxy
// has one upstream for every destination, so when only some hosts are
// exempt it goes through the proxy for all of them, and says so in the log.
// name is the variable read; an error names it, never its value, which may
// hold the proxy's credentials.
func sandboxEgressUpstream(hosts []string) (upstream *url.URL, name string, err error) {
	proxyFor, name, err := nodeProxy()
	if err != nil {
		return nil, name, err
	}
	var exempt []string
	for _, h := range hosts {
		u, err := proxyFor(&url.URL{Scheme: "https", Host: strings.TrimPrefix(h, "*.")})
		if err != nil {
			return nil, name, fmt.Errorf("sandbox egress: %s is not a proxy URL: set it to http://host:port", name)
		}
		if u == nil {
			exempt = append(exempt, h)
			continue
		}
		upstream = u
	}
	if upstream != nil && len(exempt) > 0 {
		log.Printf("sandbox egress: NO_PROXY exempts %s, but runs reach every destination through the proxy in %s", strings.Join(exempt, ", "), name)
	}
	return upstream, name, nil
}

// nodeProxy gives the proxy the node's environment names for an https URL,
// nil for none, and the variable it is in, or an error for a value that
// can't be one, which names the variable and never the value.
func nodeProxy() (proxyFor func(*url.URL) (*url.URL, error), name string, err error) {
	name = "HTTPS_PROXY"
	if os.Getenv("https_proxy") != "" {
		name = "https_proxy"
	}
	// httpproxy takes a value it can't parse as no proxy at all, which
	// would send the runs around the proxy the owner set: refuse it.
	if v := os.Getenv(name); v != "" {
		if !strings.Contains(v, "://") {
			v = "http://" + v // host:port alone, as curl and Go take it
		}
		u, err := url.Parse(v)
		if err != nil || u.Host == "" || !slices.Contains([]string{"http", "https", "socks5", "socks5h"}, u.Scheme) {
			return nil, name, fmt.Errorf("sandbox egress: %s is not a proxy URL: set it to http://host:port", name)
		}
	}
	return httpproxy.FromEnvironment().ProxyFunc(), name, nil
}

// sandboxEgressCeiling is every runtime's provider hosts: the most any
// run's session may reach. Each session narrows it to its own manifest. A
// portless entry allows 443 to CONNECT and 80 to plain HTTP, in the session
// as in the ceiling.
func sandboxEgressCeiling() []string {
	var allowed []string
	for _, manifest := range isolationManifests {
		allowed = append(allowed, manifest.providerHosts...)
	}
	slices.Sort(allowed)
	return slices.Compact(allowed)
}

func newSandboxEgressGateway(ctx context.Context, upstream *url.URL) (*meshnet.EgressProxy, error) {
	p := &meshnet.EgressProxy{
		AllowHosts:    sandboxEgressCeiling(),
		UpstreamProxy: upstream,
		// OnDecision gets every refusal (allowed decisions are best
		// effort), and the node's log prints it whatever -log-level is.
		OnDecision: func(d meshnet.EgressDecision) {
			if !d.Allowed {
				log.Printf("egress: run %s agent %s task %s: %s %s (%s) refused: %s", d.Owner, d.Labels["agent"], d.Labels["task"], d.Method, d.Destination, d.Address, d.Reason)
			}
		},
	}
	if err := p.Start(ctx); err != nil {
		return nil, err
	}
	return p, nil
}

// sandboxFor makes the sandbox of one run of a turn in dir, or nothing for
// an agent at none. A runtime that can't run in it, a machine that can't
// make it, or anything missing fails the turn before its prompt
// (RT-LVL-1). end ends the turn, for the relay (openRelay).
func (s *agentService) sandboxFor(ctx context.Context, dir string, req *taskRequest, end context.CancelCauseFunc) (*runSandbox, error) {
	if s.unavailable != nil {
		return nil, unavailableError(s.unavailable)
	}
	iso := s.isolation
	if iso == nil {
		return nil, nil
	}
	srt, ok := s.rt.(sandboxedRuntime)
	if !ok {
		return nil, fmt.Errorf("the %s runtime can't run in the node's sandbox", iso.agent.Runtime)
	}
	if err := isolationRefusal(iso.agent); err != nil {
		return nil, err
	}
	exe, err := s.cliPath()
	if err != nil {
		return nil, err
	}
	rs := &runSandbox{exe: exe, manifest: iso.manifest, nested: iso.nested()}
	ok = false
	defer func() {
		if !ok {
			rs.close()
		}
	}()
	forward := slices.Clone(iso.forwards)
	var signIn map[string][]byte
	if spec := iso.manifest.relay; spec != nil {
		if rs.relay, err = openRelay(ctx, spec, iso.profile, relayLabel(s.name, req.Task), iso.relayTransport, end); err != nil {
			return nil, err
		}
		signIn = rs.relay.placeholder.files
		forward = append(forward, rs.relay.addrs...)
	}
	if rs.state, err = iso.taskState(a2a.TaskID(req.Task), signIn); err != nil {
		return nil, err
	}
	if rs.tmp, err = os.MkdirTemp("", "agentiscale-run-"); err != nil {
		return nil, err
	}
	tmp, err := filepath.EvalSymlinks(rs.tmp)
	if err != nil {
		return nil, err
	}
	rs.tmp = tmp
	for _, u := range []string{networkURL(req.Network), githubURL(req.GitHub)} {
		if h := loopbackHost(u); h != "" {
			forward = append(forward, h)
		}
	}
	read := append([]string{dir, exe}, srt.sandboxReads()...)
	for _, k := range []string{"SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS"} {
		if v := os.Getenv(k); v != "" {
			read = append(read, v)
			rs.extraEnv = append(rs.extraEnv, k+"="+v)
		}
	}
	home, _ := os.UserHomeDir()
	// Both are named as directories, so that a missing one is held by a
	// placeholder rather than refused.
	deny := []string{iso.dataDir + "/"}
	if home != "" {
		deny = append(deny, filepath.Join(home, ".ssh")+"/")
	}
	proxy, err := iso.egress.proxy()
	if err != nil {
		return nil, err
	}
	grant := meshnet.EgressSessionPolicy{
		// The run's id; the decision log reports the agent and task too.
		Owner:  uuid.NewString(),
		Labels: map[string]string{"agent": string(s.name), "task": req.Task},
		// A read-only run reaches its provider and the node's servers
		// for it only (RT-LVL-5).
		AllowHosts: iso.manifest.providerHosts,
	}
	if dl, ok := ctx.Deadline(); ok {
		grant.Deadline = dl
	}
	session, err := proxy.PrepareSession(grant)
	if err != nil {
		return nil, fmt.Errorf("prepare sandbox egress session: %w", err)
	}
	rs.egress, rs.proxySession = proxy, session
	rs.stopEgress = context.AfterFunc(ctx, func() { proxy.RevokeSession(session.ID) })
	var serveErr error
	policy := &sandbox.Policy{
		// Every run at os is read-only (RT-CFG-6): its directory is
		// mounted read-only, and it writes only its temporary folder and
		// its task's state (RT-LVL-3).
		Read:   read,
		Write:  []string{tmp, rs.state},
		Deny:   deny,
		Dir:    dir,
		Nested: rs.nested,
		Network: &sandbox.Network{
			Proxy: func(ln net.Listener) {
				serveErr = proxy.BindSession(session.ID, ln)
			},
			Credential: session.Credential,
			Forward:    forward,
		},
	}
	if rs.run, err = policy.Prepare(); err != nil {
		return nil, err
	}
	if serveErr != nil {
		return nil, serveErr
	}
	if rs.relay != nil {
		var origins []string
		for _, a := range rs.relay.addrs {
			origins = append(origins, rs.url("http://"+a))
		}
		var env []string
		rs.relayArgs, env = rs.relay.point(origins)
		rs.extraEnv = append(append(rs.extraEnv, rs.relay.placeholder.env...), env...)
	}
	ok = true
	return rs, nil
}

// maxToken bounds a sign-in token file.
const maxToken = 4 << 10

// tokenPath is the file an os agent whose profile is profileDir keeps its
// sign-in token in (isolationManifest.token): in its state directory, next
// to the profile, never in a run's or a check's copy.
func tokenPath(profileDir string, t *tokenSignIn) string {
	return filepath.Join(filepath.Dir(profileDir), t.file)
}

// errNoToken is readToken's answer for an agent not signed in.
var errNoToken = errors.New("the agent has no sign-in token")

// readToken is the os agent's sign-in token: one line of a regular file,
// not followed through a link.
func readToken(profileDir string, t *tokenSignIn) (string, error) {
	path := tokenPath(profileDir, t)
	f, err := openNoFollow(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%w: sign it in again", errNoToken)
	}
	if err != nil {
		return "", fmt.Errorf("the agent's sign-in token %s: %w", path, err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxToken+1))
	if err != nil {
		return "", fmt.Errorf("the agent's sign-in token %s: %w", path, err)
	}
	token := strings.TrimSpace(string(b))
	if len(b) > maxToken || token == "" || strings.ContainsAny(token, "\x00\r\n") {
		return "", fmt.Errorf("the agent's sign-in token %s is not one line of a token: sign it in again", path)
	}
	return token, nil
}

// writeToken keeps token as the os agent's sign-in token, readable only by
// the node's user, in place of any before it.
func writeToken(profileDir string, t *tokenSignIn, token string) error {
	token = strings.TrimSpace(token)
	if token == "" || len(token) > maxToken || strings.ContainsAny(token, "\x00\r\n") {
		return errors.New("that is not a token")
	}
	return replaceFileMaking(tokenPath(profileDir, t), []byte(token+"\n"))
}

// levelToken is the token sign-in of the agent at os or vm whose policy is
// policy, or nil for an agent that doesn't sign in so.
func levelToken(policy agentPolicy) *tokenSignIn {
	if c := policy.checks; c != nil && (c.level == isolationOS || c.level == isolationVM) {
		return c.manifest.token
	}
	return nil
}

// cliPath is the agent's CLI, resolved once to the file it is, so that
// only that file runs: a link on the way could be one the run changed.
func (s *agentService) cliPath() (string, error) {
	c, ok := s.rt.(interface{ cli() string })
	if !ok {
		return "", errors.New("the runtime names no CLI")
	}
	p, err := filepath.Abs(c.cli())
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

func (r *claudeRuntime) cli() string { return r.command }

func (r *codexRuntime) cli() string {
	exe, _ := r.executable()
	return exe
}

func networkURL(n *networkAccess) string {
	if n == nil {
		return ""
	}
	return n.URL
}

func githubURL(g *githubAccess) string {
	if g == nil {
		return ""
	}
	return g.URL
}

// loopbackHost is the host:port of an http URL on the node's loopback,
// "" for any other.
func loopbackHost(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Scheme != "http" {
		return ""
	}
	if ip := net.ParseIP(p.Hostname()); ip == nil || !ip.IsLoopback() || p.Port() == "" {
		return ""
	}
	return p.Host
}

// url is u as the run reaches it: a node server made for the run, at its
// forward's address inside the sandbox.
func (rs *runSandbox) url(u string) string {
	h := loopbackHost(u)
	if rs == nil || h == "" {
		return u
	}
	inside := rs.run.Addr(h)
	if inside == "" {
		return u
	}
	p, _ := url.Parse(u)
	p.Host = inside
	return p.String()
}

// coreEnv are the variables of the node's own a run keeps (RT-LVL-4).
var coreEnv = []string{"USER", "LOGNAME", "LANG", "TERM", "TZ"}

// env is the whole environment of a process of the run: the core
// variables, the runtime's own from want (the environment the runtime
// made for its CLI), and the run's own: its home and temporary folder
// (the task's state and the run's folder) and, from the sandbox, its proxy.
// Nothing else of the node's environment, or of want, gets in.
func (rs *runSandbox) env(want []string) []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if slices.Contains(coreEnv, k) || strings.HasPrefix(k, "LC_") {
			env = append(env, kv)
		}
	}
	for _, kv := range want {
		k, _, _ := strings.Cut(kv, "=")
		if slices.Contains(rs.manifest.env, k) {
			env = append(env, kv)
		}
	}
	env = append(env, rs.manifest.fixedEnv...)
	env = append(env, rs.extraEnv...)
	for _, k := range rs.manifest.tmpEnv {
		env = append(env, k+"="+rs.tmp)
	}
	return append(env,
		// What the node's own commands check to act for a turn, not
		// as the owner (caller.InTurn).
		caller.AgentRunEnv+"=1",
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME="+rs.state,
		"TMPDIR="+rs.tmp,
		"SHELL=/bin/sh",
	)
}

// command makes cmd into the same command inside the run's sandbox: its
// program must be the agent's CLI, and its environment is made anew
// (env). Its input, output, directory and context stay cmd's. Run it with
// runAgent, which starts it through the run.
func (rs *runSandbox) command(ctx context.Context, cmd *exec.Cmd) (*exec.Cmd, error) {
	path, err := filepath.EvalSymlinks(cmd.Path)
	if err != nil || path != rs.exe {
		return nil, fmt.Errorf("the run may start only the agent's CLI %s, not %s", rs.exe, cmd.Path)
	}
	out, err := rs.run.CommandContext(ctx, rs.env(cmd.Env), append([]string{rs.exe}, cmd.Args[1:]...)...)
	if err != nil {
		return nil, err
	}
	out.Dir = cmd.Dir
	out.Stdin, out.Stdout, out.Stderr = cmd.Stdin, cmd.Stdout, cmd.Stderr
	return out, nil
}

// runAgent runs cmd through the common launcher (newAgentRun), and,
// where sb is set, cmd being one sb.command made, starts it through the
// run's sandbox (sandbox.Run.Start), which then follows it.
func runAgent(cmd *exec.Cmd, grace time.Duration, sb *runSandbox) error {
	ar := newAgentRun(cmd, grace)
	var err error
	if sb != nil {
		err = sb.run.Start(cmd, ar.Start)
	} else {
		err = ar.Start()
	}
	if err != nil {
		return err
	}
	return ar.Wait()
}

// close ends the run's hold on the node: its relay, its proxy endpoint and
// every connection under them, its forwards and its temporary folder.
func (rs *runSandbox) close() {
	if rs == nil {
		return
	}
	rs.relay.close()
	if rs.stopEgress != nil {
		rs.stopEgress()
	}
	if rs.egress != nil && rs.proxySession != nil {
		rs.egress.RevokeSession(rs.proxySession.ID)
	}
	if rs.run != nil {
		rs.run.Close()
	}
	if rs.tmp != "" {
		dropRunFolder(rs.tmp)
	}
}

// The node's checks of an os agent's CLI, its version and sign-in, run in
// a sandbox too (RT-LVL-2): the CLI's file, resolved once, with a copy of
// the agent's profile it may change, no network, and nothing else of the
// home folder.

// agentChecks says how the checks of one agent's CLI run: made from that
// agent's settings for each start of it and each command that checks it
// (agentConfig.checkedPolicy), carried in the policy that start or command
// passes on, and never changed or shared after, so that two checks of one
// profile, at two levels, never see each other's (rule I1). A policy
// without it checks nothing.
type agentChecks struct {
	level    string
	manifest isolationManifest
	dataDir  string
	profile  string
	// refused, when set, is why the node can't hold the agent at its
	// level: every check of its CLI is refused with it.
	refused error
}

// vmEnv are the variables that a run and a check of the CLI get at vm of
// those the node's sandbox gives them at os: the runtime's fixed ones and
// the agent's sign-in token.
func (c *agentChecks) vmEnv() ([]string, error) {
	env := slices.Clone(c.manifest.fixedEnv)
	if t := c.manifest.token; t != nil {
		token, err := readToken(c.profile, t)
		if err != nil {
			return nil, err
		}
		// In the variable of its kind, where os has a stand-in.
		name, _ := t.standIn(token, "")
		env = append(env, name+"="+token)
	}
	return env, nil
}

// checkedPolicy is the agent's policy with how its CLI is checked; refused
// is why the node can't hold it at its level (agentIsolationError), or nil.
func (a agentConfig) checkedPolicy(dataDir string, refused error) agentPolicy {
	p := a.policy()
	p.checks = &agentChecks{level: a.isolation(), manifest: isolationManifests[a.Runtime], dataDir: dataDir, profile: agentProfileDir(dataDir, a.stateKey()), refused: refused}
	return p
}

// errNoChecks refuses a check of a CLI without the settings of the agent it
// is checked for (agentChecks).
var errNoChecks = errors.New("the node checks an agent's CLI only with that agent's settings")

// checkInSandbox runs a check of an os agent's CLI in the node's sandbox
// (sandboxedCheck); tests replace it.
var checkInSandbox = sandboxedCheck

// sandboxedProbe gives how to run cmd, bound by ctx, a check of the CLI
// of the agent whose policy is policy, for its output, as exec.Cmd.Output
// does: as cmd is for an agent at none, the same with the agent's sign-in
// token at vm, else in the node's sandbox, or not at all. done ends the
// sandbox once the check has run.
func sandboxedProbe(ctx context.Context, policy agentPolicy, cmd *exec.Cmd) (output func() ([]byte, error), done func(), err error) {
	c := policy.checks
	switch {
	case c == nil:
		return nil, nil, errNoChecks
	case c.level == isolationNone:
		return cmd.Output, func() {}, nil
	case c.refused != nil:
		return nil, nil, c.refused
	case c.level == isolationVM:
		// On the agent's own machine a check runs as a run does: with
		// the same variables, none other of the executor's, and with
		// the agent's sign-in token. One not signed in yet goes without.
		own, err := c.vmEnv()
		if errors.Is(err, errNoToken) {
			own = c.manifest.fixedEnv
		} else if err != nil {
			return nil, nil, err
		}
		env := processEnv(cmd.Environ())
		if c.manifest.homeEnv != "" {
			profile, err := filepath.Abs(c.profile)
			if err != nil {
				return nil, nil, err
			}
			env = append(env, c.manifest.homeEnv+"="+profile)
		}
		cmd.Env = append(env, own...)
		return cmd.Output, func() {}, nil
	}
	return checkInSandbox(ctx, c, cmd)
}

// sandboxedCheck runs cmd, a check of the CLI of the os agent c is for, in
// the node's sandbox (sandboxedProbe).
func sandboxedCheck(ctx context.Context, ps *agentChecks, cmd *exec.Cmd) (output func() ([]byte, error), done func(), err error) {
	if err := sandboxOwned(ps.dataDir); err != nil {
		return nil, nil, err
	}
	exe, err := filepath.EvalSymlinks(cmd.Path)
	if err != nil {
		return nil, nil, err
	}
	tmp, err := os.MkdirTemp("", "agentiscale-check-")
	if err != nil {
		return nil, nil, err
	}
	if tmp, err = filepath.EvalSymlinks(tmp); err != nil {
		dropRunFolder(tmp)
		return nil, nil, err
	}
	state := filepath.Join(tmp, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		dropRunFolder(tmp)
		return nil, nil, err
	}
	for _, name := range ps.manifest.stateFiles {
		if err := copyRegular(filepath.Join(ps.profile, name), filepath.Join(state, name)); err != nil {
			dropRunFolder(tmp)
			return nil, nil, fmt.Errorf("the check's copy of the agent's %s: %w", name, err)
		}
	}
	read := []string{exe}
	if ps.manifest.install != nil {
		read = append(read, ps.manifest.install(exe)...)
	}
	deny := []string{ps.dataDir + "/"}
	if home, _ := os.UserHomeDir(); home != "" {
		deny = append(deny, filepath.Join(home, ".ssh")+"/")
	}
	policy := &sandbox.Policy{Read: read, Write: []string{tmp}, Deny: deny, Dir: tmp,
		Nested: ps.manifest.nested()}
	run, err := policy.Prepare()
	if err != nil {
		dropRunFolder(tmp)
		return nil, nil, err
	}
	done = func() {
		run.Close()
		dropRunFolder(tmp)
	}
	rs := &runSandbox{run: run, tmp: tmp, state: state, exe: exe, manifest: ps.manifest}
	// A check, which has no network, gets a credential like the agent's
	// that is worth nothing anywhere; of an agent not signed in yet, none,
	// and finds it signed out.
	if t := ps.manifest.token; t != nil {
		if token, err := readToken(ps.profile, t); err == nil {
			name, credential := t.standIn(token, "agentiscale-check")
			rs.extraEnv = append(rs.extraEnv, name+"="+credential)
		}
	}
	want := cmd.Env
	if ps.manifest.homeEnv != "" {
		want = append(withoutEnv(want, []string{ps.manifest.homeEnv}), ps.manifest.homeEnv+"="+state)
	}
	out, err := run.CommandContext(ctx, rs.env(want), append([]string{exe}, cmd.Args[1:]...)...)
	if err != nil {
		done()
		return nil, nil, err
	}
	out.Dir = tmp
	out.Stdin, out.Stdout, out.Stderr = cmd.Stdin, cmd.Stdout, cmd.Stderr
	return func() ([]byte, error) { return run.Output(out) }, done, nil
}
