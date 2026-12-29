package node

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"
	"github.com/google/agentmesh/api"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// networkFlagUsage is the help of -network (agent add, agent set) and
// -agent-network (an agent given on the node's command line), whose
// command calls the owner-config flag ownerConfigFlag.
func networkFlagUsage(ownerConfigFlag string) string {
	return "Give the agent's tasks the node's way to your network's other agents: a token of their own and the agentiscale-network MCP server. =false gives them neither; other agents can still call it. It does not stop a runtime that reaches the network another way, such as through an agentiscale MCP server or shell commands your own configuration allows: claude, codex and agy agents leave your configuration out with " + ownerConfigFlag + "=false, an acp agent only if it declares that it enforces that, and opencode and grok cannot"
}

// The bounds on hosted agents' tasks.
const (
	// taskDeadline bounds a task's running time, over all its turns.
	taskDeadline = caller.DefaultTaskDeadline
	// defaultAnswerWait bounds the time a caller has to answer a question.
	defaultAnswerWait = time.Hour
	// maxQuestions bounds the questions the agent may ask in one task.
	maxQuestions = 5
	// maxWaiting bounds an agent's tasks that wait for an answer.
	maxWaiting = 16
	// maxDelegationDepth bounds how far a task may have been delegated: a
	// person's client sends at depth 0, and a hosted agent working on such a
	// task may call other agents (taskNetwork), at depth 1, which its
	// token names (senderOf). A task at the bound runs without the
	// network, so it cannot delegate further, and a deeper one is refused.
	maxDelegationDepth = 1
)

// Metadata keys agentiscale reads and writes on A2A messages and tasks.
const (
	// metaTerminal names why a task ended, since A2A 1.0 has no timed-out
	// state: completed, rejected, cancelled, timeout or failed.
	metaTerminal = caller.MetaTerminal
	// metaExecutionBegun says whether the runtime had started when a task
	// was cancelled.
	metaExecutionBegun = caller.MetaExecutionBegun
	metaSender         = "agentiscale.sender_peer_id"
	// metaProgress marks a working status whose message is the agent's
	// latest step.
	metaProgress    = "agentiscale.progress"
	metaDuplicateOf = "agentiscale.duplicate_of"
	// metaFence on a message asks which task an earlier message with its
	// ID, from the same sender, made, and fences that ID if none: the
	// answer is a refusal with metaDuplicateOf, or with metaFence when the
	// earlier message never came, which is refused from then on
	// (taskNetwork.cancelSent).
	metaFence = "agentiscale.fence"
)

// runtime runs the tasks of a hosted agent with one agent CLI. The agent
// service around it keeps the A2A contract and the bounds, so supporting
// another agent CLI means adding a runtime.
type runtime interface {
	// Describe says on the agent card what the agent does. The card's
	// skills come from skillLister, not from Describe.
	Describe(card *a2a.AgentCard)
	// Run performs one turn of a task in dir: the task itself or, with
	// req.Session, the caller's answer to the question the turn before it
	// asked, in that turn's session. It must stop when ctx ends.
	Run(ctx context.Context, dir string, req taskRequest) (turnResult, error)
}

// A tokenReporter is a runtime whose turns report their tokens
// (turnResult.Usage) when they end with a result: a turn of it with none was
// stopped before it could, and the task's count is partial.
type tokenReporter interface {
	reportsTokens()
}

func (*claudeRuntime) reportsTokens() {}
func (*codexRuntime) reportsTokens()  {}
func (*agyRuntime) reportsTokens()    {}

// countsTokens says whether a turn's tokens, u, count: those it reported,
// and a turn without them of a runtime that reports them.
func (s *agentService) countsTokens(u *turnUsage) bool {
	_, ok := s.rt.(tokenReporter)
	return u != nil || ok
}

// taskRequest is one remote request, as the runtime gets it. Text is
// untrusted.
type taskRequest struct {
	Sender string // peer ID the mesh authenticated
	Text   string
	// Session is the runtime's session of the task's turn before, which
	// ended in a question; Text is then the caller's answer. It is empty
	// for a new task.
	Session string
	// Progress, if set, takes the turn's steps as they happen, as short
	// lines (progressLine). It is called from one goroutine at a time and
	// must not block.
	Progress func(string)
	// Task is the node's ID of the task, the same over its turns.
	Task string
	// Network, if set, is the turn's way to the network's other agents,
	// which the runtime offers the agent as an MCP server. It works only
	// while the turn runs.
	Network *networkAccess
	// GitHub, if set, is a trigger task's reads of GitHub, which the
	// runtime offers the agent as an MCP server, and the run's directory
	// is the repository's copy it names: one whose instruction files and
	// skills came with the pull request, so the run loads none of them.
	GitHub *githubAccess
	// Sandbox, if set, is the run's sandbox (an agent at -isolation os):
	// the runtime starts its CLI only through it, gives the CLI the
	// node's servers at the addresses it gives, and keeps the CLI's state
	// in the task's state it names.
	Sandbox *runSandbox
}

func (r taskRequest) progress(line string) {
	if r.Progress != nil {
		r.Progress(line)
	}
}

// turnResult is how one turn of a task ended.
type turnResult struct {
	// Text is the agent's result or, with Question, its question to the
	// caller.
	Text     string
	Question bool
	// Session is the runtime's session of the turn, which the next turn
	// resumes.
	Session string
	// Usage is the turn's tokens, as its runtime reported them, nil when it
	// reports none. A runtime may report them with an error too, for a
	// turn that failed after it used them.
	Usage *turnUsage
}

// agentPolicy is what the agent may take from the directory it works in,
// beyond its files. Each is on, as in any run of the agent there, unless the
// owner turns it off, such as for code from someone else.
type agentPolicy struct {
	// DirInstructions loads the directory's instruction files, such as
	// AGENTS.md or CLAUDE.md (-agent-dir-instructions).
	DirInstructions bool
	// DirSkills loads the directory's skills (-agent-dir-skills).
	DirSkills bool
	// OwnerConfig runs the agent with the owner's own configuration of its
	// runtime: their sign-in, skills, plugins, MCP servers, settings and permissions
	// (-agent-owner-config). Without it the agent has its own, in the node's
	// data directory, and signs in on its own.
	OwnerConfig bool
	// checks says how the node checks the agent's CLI, for the start or
	// command that made it (agentConfig.checkedPolicy); nil checks
	// nothing.
	checks *agentChecks
}

// agentStateDir is the node's state for one hosted service, by its key
// (agentConfig.stateKey). Ordinary keys are already safe path components.
// Other accepted ones, the names of agents saved before IDs, can differ
// only by case or be dot names; hashing the exact key keeps them distinct
// even on a case-insensitive filesystem.
func agentStateDir(dataDir, key string) string {
	if !validAgentName(key) {
		key = fmt.Sprintf("~%x", sha256.Sum256([]byte(key)))
	}
	return filepath.Join(dataDir, "agents", key)
}

// agentProfileDir holds the runtime's private configuration and sign-in.
func agentProfileDir(dataDir, key string) string {
	return filepath.Join(agentStateDir(dataDir, key), "profile")
}

// profileDataDir is the node's data directory of an agent's profile
// directory (agentProfileDir).
func profileDataDir(profileDir string) string {
	return filepath.Dir(filepath.Dir(filepath.Dir(profileDir)))
}

// agentIDError tells why a saved ID cannot key an agent's state; none
// (empty) can. An ID follows the rule for names (caller.ValidAgentName),
// which the names that keyed agents saved before IDs follow too.
func agentIDError(id string) error {
	if id == "" || caller.ValidAgentName(id) {
		return nil
	}
	return fmt.Errorf("invalid id %s", caller.ShownAgentName(id))
}

// agentNameError tells why a name cannot be an agent's service name in the
// network (caller.ParseAgentName).
func agentNameError(name string) error {
	_, err := caller.ParseAgentName(name)
	return err
}

// runtimes defines each runtime's default service name, command and sign-in
// behavior. Callers pass the named service's private profile directory.
// With OwnerConfig enabled, the runtime uses the owner's configuration.
var runtimes = map[string]struct {
	new            func(command, profileDir string, policy agentPolicy, env ownerSettings) (runtime, error)
	defaultName    string
	defaultCommand string
	ownerConfigDir func() (string, error)
	// signedIn and login are for a runtime whose agent signs in: whether
	// it has, in a way the background service also sees, and the command
	// that signs it in, with how to show that command. A runtime may also
	// accept a credential in the environment (envSignedIn), which only a
	// node run from the owner's shell gets. Each takes the agent's own
	// configuration of the runtime (env).
	signedIn    func(command, profileDir string, policy agentPolicy, env ownerSettings) bool
	envSignedIn func(policy agentPolicy) bool
	login       func(ctx context.Context, command, profileDir string, policy agentPolicy, env ownerSettings) (*exec.Cmd, string, error)
	// ownerEnv names the variables that locate the owner's configuration
	// of the runtime. `up` keeps their values for the background service,
	// which starts without the owner's shell, so that with
	// agentPolicy.OwnerConfig the agent finds the same configuration.
	ownerEnv []string
	// ownerPolicyOnly is for a runtime that runs only as the owner's own
	// would (agentPolicy all true), so that `agent add` does not ask.
	ownerPolicyOnly bool
	// dirPolicyOnly is for a runtime that always takes the directory's
	// instruction files and skills, so that `agent add` asks only about the
	// owner's configuration.
	dirPolicyOnly bool
	// acpCommand is the command line that starts the runtime's CLI as an
	// ACP agent on stdio, for an agent that runs it so (agentConfig.ACP,
	// -acp); "" for a runtime whose CLI has none.
	acpCommand string
}{
	"codex": {newCodexRuntime, "codex", "codex", codexOwnerConfigDir, codexSignedIn, codexEnvSignedIn, codexLogin, codexOwnerEnv, false, false, ""},
	// acp agents are made from their command and arguments
	// (agentConfig.newRuntime).
	"acp": {},
	// agy runs with the owner's configuration or the agent's own, always
	// with the directory's instruction files and skills (newAgyRuntime).
	"agy":    {new: newAgyRuntime, defaultName: "agy", defaultCommand: "agy", ownerConfigDir: agyOwnerConfigDir, signedIn: agySignedIn, login: agyLogin, dirPolicyOnly: true},
	"claude": {newClaudeRuntime, "claude", "claude", claudeOwnerConfigDir, claudeSignedIn, claudeEnvSignedIn, claudeLogin, claudeOwnerEnv, false, false, ""},
	// opencode runs only with the owner's configuration. It is
	// checked in the agent's directory (agentConfig.newRuntime).
	"opencode": {defaultName: "opencode", defaultCommand: "opencode", ownerConfigDir: opencodeOwnerConfigDir, ownerPolicyOnly: true},
	// grok, like opencode, runs only with the owner's configuration and is
	// checked in the agent's directory, with the agent's own GROK_HOME. With
	// -acp it runs Grok Build's own ACP agent instead of headless runs.
	"grok": {defaultName: "grok", defaultCommand: "grok", ownerConfigDir: grokOwnerConfigDir, ownerEnv: grokOwnerEnv, ownerPolicyOnly: true, acpCommand: "grok agent stdio"},
}

// ownerSettings is an agent's own value of each variable that locates the
// owner's configuration of its runtime (runtimeSpec.ownerEnv), such as
// CODEX_HOME, "" for none, so that the runtime's default applies
// (agentConfig.ownerVars). The runtime, its checks and the commands it runs
// take them from here, never from the node's environment, which its agents
// share. A variable it does not name, and every one of a nil ownerSettings,
// is as this process's environment has it.
type ownerSettings map[string]string

// get is the value of the variable name.
func (s ownerSettings) get(name string) string {
	if v, ok := s[name]; ok {
		return v
	}
	return os.Getenv(name)
}

// configDir is the owner's configuration directory that variable names,
// else defaultDir in the home directory.
func (s ownerSettings) configDir(variable, defaultDir string) (string, error) {
	return nodestate.RuntimeConfigDirOf(s.get(variable), defaultDir)
}

// environ is environ with each of s's variables as s has it, and no other
// value of them.
func (s ownerSettings) environ(environ []string) []string {
	names := slices.Sorted(maps.Keys(s))
	env := withoutEnv(environ, names)
	for _, name := range names {
		if s[name] != "" {
			env = append(env, name+"="+s[name])
		}
	}
	return env
}

// shown is how a command line shows s: NAME=value prefixes, each followed
// by a space, for the variables s sets.
func (s ownerSettings) shown() string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(s)) {
		if s[name] != "" {
			b.WriteString(name + "=" + shellQuote(s[name]) + " ")
		}
	}
	return b.String()
}

// probe runs path with args, such as --version, as a runtime checks its
// CLI, with the agent's configuration env, which a command that wraps the
// CLI may read, and gives its output, as the agent's policy says
// (sandboxedProbe).
func probe(env ownerSettings, policy agentPolicy, path string, args ...string) ([]byte, error) {
	cmd := exec.Command(path, args...)
	cmd.Env = env.environ(os.Environ())
	// An os agent's CLI is checked in its sandbox, with the profile it
	// runs with (sandboxedProbe).
	output, done, err := sandboxedProbe(context.Background(), policy, cmd)
	if err != nil {
		return nil, err
	}
	defer done()
	return output()
}

// agentOwnerEnv is what `up` keeps of the runtime's ownerEnv: each variable
// set in its environment, as NAME=value.
func agentOwnerEnv(agent string, policy agentPolicy) []string {
	if !policy.OwnerConfig {
		return nil
	}
	var env []string
	for _, name := range runtimes[agent].ownerEnv {
		if v := os.Getenv(name); v != "" {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// ownerVars is the value of each variable that locates the owner's
// configuration of a's runtime (its ownerEnv) for a, "" for none, so that
// the runtime's default applies: pinned's (the node's agent.env, which wins
// for all its agents), else the one a has (agentConfig.Env: as `agent add`
// found it, or for the agent of a node run in the foreground with -agent,
// as its shell has it). Each agent has its own, which its runtime takes
// from here (ownerSettings). An agent without the owner's configuration
// has none.
func (a agentConfig) ownerVars(pinned map[string]string) ownerSettings {
	if !a.policy().OwnerConfig {
		return nil
	}
	vars := ownerSettings{}
	for _, name := range runtimes[a.Runtime].ownerEnv {
		vars[name] = ""
		for _, kv := range a.Env {
			if k, v, _ := strings.Cut(kv, "="); k == name {
				vars[name] = v
			}
		}
		if v, ok := pinned[name]; ok {
			vars[name] = v
		}
	}
	return vars
}

// agentService is the receiving side of a task: an A2A 1.0 agent that runs
// each task with its runtime in one configured directory.
type agentService struct {
	dir string
	// gate counts the agent's tasks for the node's idle stop; nil counts
	// none.
	gate *workGate
	rt   runtime
	// description, when set, replaces the runtime's on the card
	// (-agent-description).
	description string
	deadline    time.Duration
	answerWait  time.Duration
	// progressEvery is the least time between two progress messages of a
	// task.
	progressEvery time.Duration
	// maxStream bounds how long the agent streams a task's events to one
	// request. The mesh does not pass a caller's hang-up on to the agent: a
	// stream the caller left stays open on the agent's side until its next
	// event. Ended on time, it closes all the way through the mesh. A caller
	// that still wants the events subscribes again (SubscribeToTask).
	maxStream time.Duration
	// life ends when the node stops, and with it any task still running.
	life context.Context
	// name is the agent's service name, and network, when set, opens the
	// network to each turn of its tasks that may delegate.
	name    caller.AgentName
	network *taskNetwork
	// github serves trigger tasks' GitHub reads, which a task the node's
	// trigger inbox sent claims (caller.TriggerGrantMetadataKey).
	github *githubGrants
	// isolation, for an agent at -isolation os, makes each run's
	// sandbox.
	isolation *agentIsolation
	// unavailable, when set, is why the node couldn't start the agent
	// (unavailableAgent): it ran no process of the agent's CLI, every
	// turn fails with it before its prompt, and every list shows the
	// agent unavailable with it.
	unavailable error

	mu      sync.Mutex
	current *agentRun
	// closing is set when the node is about to stop the agent to change
	// it (beginClose): it takes no new task and no answer from then on.
	closing bool
	// waiting holds the tasks whose agent asked the caller a question,
	// until the answer comes.
	waiting map[a2a.TaskID]*waitingTask
	// updates publishes the agent's own updates to its tasks, outside a
	// request (handler): the timeout of a question nobody answered (lapse).
	updates a2asrv.TaskUpdater
	// tasks holds the agent's tasks and their results for as long as the
	// agent lives: an agent served again, as when a change of the node's
	// agents is taken back, keeps them (handler).
	tasks *taskstore.InMemory
	// ending holds terminal updates until the task store records them.
	// It belongs to the agent, so a replacement listener can retry them.
	ending map[a2a.TaskID]*taskEnd
	// delivered holds every request that started a task, so that a delivery
	// retry never runs a task twice.
	delivered *deliveries
	// drainFile holds the owner's drain of the agent (agentiscaled agent
	// drain), which the node reads for each new task.
	drainFile string
	// runtimeName is what runs the agent's tasks, as its settings name it
	// (codex, claude, acp), for callers and the owner's console.
	runtimeName string
	// model is the model the agent asks its runtime for, "" for the
	// runtime's default (agentDefinition.modelOn), for callers and the
	// owner's console.
	model string
	// isolationLevel is the agent's isolation level (agentConfig.isolation),
	// for callers and the owner's console.
	isolationLevel string
	// skills names the skills the agent's card listed when the node last
	// looked (refreshSkills), for its service metadata.
	skills []string
	// id is the agent's ID in the network (agentConfig.UID), which a
	// rename keeps, for its service metadata; "" for none.
	id string
	// triggers are the trigger sources whose events the node lets the
	// agent take (triggersOf): it starts a task that says it comes from a
	// trigger (caller.TriggerMetadataKey) only of one of them.
	triggers []string
}

type agentRun struct {
	taskID a2a.TaskID
	cancel context.CancelCauseFunc
	// begun says the task has executed, in an earlier turn or this one,
	// turnBegun that this turn has reached the runtime, and turnEnded that
	// the runtime has returned it, its tokens counted in clock.
	begun, turnBegun, turnEnded bool
	started                     time.Time
	// release ends the network's count of the turn (holdRun).
	release func()
	// github is the trigger task's GitHub access, claimed when it was
	// admitted.
	github *githubAccess
	// clock is the task's time up to this turn, which began at started.
	clock taskClock
}

// usageAt is the task's usage when its run is cancelled at now, nil when
// the task never executed. Every state of the run's turn is here, under
// the service's lock, so that the cancel and the turn's own end cannot
// count it twice:
//   - Not yet at the runtime (an answer that just came): the task's
//     earlier turns, its wait lasting until now.
//   - At the runtime: one more turn, stopped without counts, which makes
//     the tokens partial when reports says the runtime reports them.
//   - Returned by the runtime: its counts are in clock already.
func (r *agentRun) usageAt(now time.Time, reports bool) *caller.Usage {
	var clock taskClock
	switch {
	case !r.begun:
		return nil
	case !r.turnBegun:
		clock = r.clock
		clock.turns--
		clock.waited += max(now.Sub(r.started), 0)
	case !r.turnEnded:
		clock = r.clock.ended(r.started, now)
		if reports {
			clock = clock.counted(nil)
		}
	default:
		clock = r.clock.ended(r.started, now)
	}
	u := clock.usage(now)
	return &u
}

// waitingTask is a task that waits for the caller's answer to its agent's
// question.
type waitingTask struct {
	sender   string
	session  string
	question string
	since    time.Time
	// clock is the task's time up to the question, and questions the
	// questions its agent has asked.
	clock     taskClock
	questions int
	// depth is how far the task had been delegated when it came, which
	// its answers cannot change.
	depth int
	// timer ends the task when its answer has not come in time.
	timer *time.Timer
	// contextID is the task's A2A context, which the timeout names (lapse).
	contextID string
}

var (
	errCancelledByCaller = errors.New("cancelled by the caller")
)

// newAgentService keeps the named agent's delivery history in its state
// directory, by its key (agentConfig.stateKey). All agents on the node
// share the owner's stop file.
func newAgentService(dir string, rt runtime, dataDir string, name caller.AgentName, key string) (*agentService, error) {
	state := agentStateDir(dataDir, key)
	if err := os.MkdirAll(state, 0o700); err != nil {
		return nil, err
	}
	delivered, err := loadDeliveries(filepath.Join(state, "tasks-delivered.jsonl"))
	if err != nil {
		return nil, err
	}
	return &agentService{dir: dir, rt: rt, name: name, deadline: taskDeadline, answerWait: defaultAnswerWait, progressEvery: 3 * time.Second, maxStream: 2 * time.Minute, life: context.Background(), delivered: delivered, waiting: map[a2a.TaskID]*waitingTask{}, drainFile: drainPath(dataDir, key)}, nil
}

// takesTriggerOf reports whether the agent may start a task whose message
// has metadata md: one that says it comes from a trigger only when the
// agent takes trigger events and is the agent the task names by its ID,
// not another that took its name in a reload.
func (s *agentService) takesTriggerOf(md map[string]any) bool {
	if _, ok := md[caller.TriggerMetadataKey]; !ok {
		return true
	}
	id, _ := md[caller.TriggerAgentMetadataKey].(string)
	trigger, _ := md[caller.TriggerMetadataKey].(string)
	source, _, _ := strings.Cut(trigger, ":")
	return slices.Contains(s.triggers, source) && s.id != "" && id == s.id
}

// busy reports whether the agent runs a task, so it refuses a new one.
func (s *agentService) busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current != nil
}

// drain is the owner's drain of the agent, or nil while it takes new tasks.
func (s *agentService) drain() *drainMark {
	if s.drainFile == "" {
		return nil
	}
	return loadDrain(s.drainFile)
}

// deliveries records the requests that started a task, keyed by the sender
// the mesh authenticated and the message ID, in an append-only file that
// outlives the node process. Message IDs are the sender's, so one sender
// cannot use up another's.
type deliveries struct {
	path string
	seen map[deliveryKey]a2a.TaskID
}

type deliveryKey struct{ sender, messageID string }

type deliveryRecord struct {
	Sender    string     `json:"sender"`
	MessageID string     `json:"message_id"`
	TaskID    a2a.TaskID `json:"task_id"`
}

func loadDeliveries(path string) (*deliveries, error) {
	d := &deliveries{path: path, seen: map[deliveryKey]a2a.TaskID{}}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return d, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	reader := bufio.NewReader(f)
	var offset int64
	for {
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return nil, readErr
		}
		if len(line) == 0 {
			return d, nil
		}
		complete := line[len(line)-1] == '\n'
		var record deliveryRecord
		if err := json.Unmarshal(line, &record); err != nil {
			if complete {
				// This may include an action that already ran. Never discard
				// completed, corrupt history and silently allow its retry.
				return nil, fmt.Errorf("invalid delivery log %s at byte %d: %w", path, offset, err)
			}
			// A torn final append did not authorize execution. Remove it and
			// sync the repair before a later append may authorize new work.
			if err := f.Truncate(offset); err != nil {
				return nil, err
			}
			if err := f.Sync(); err != nil {
				return nil, err
			}
			return d, nil
		}
		if record.Sender == "" || record.MessageID == "" || record.TaskID == "" {
			return nil, fmt.Errorf("invalid delivery log %s at byte %d: missing identity fields", path, offset)
		}
		d.seen[deliveryKey{record.Sender, record.MessageID}] = record.TaskID
		offset += int64(len(line))
		if !complete {
			// Preserve a valid record missing only its separator. Otherwise
			// the next append would turn both records into one invalid line.
			if _, err := f.Seek(0, io.SeekEnd); err != nil {
				return nil, err
			}
			if _, err := f.Write([]byte{'\n'}); err != nil {
				return nil, err
			}
			if err := f.Sync(); err != nil {
				return nil, err
			}
			return d, nil
		}
	}
}

// reloadDeliveries reads the agent's delivery record again, for a service
// made while another of the same agent still served and may have recorded
// a task since.
func (s *agentService) reloadDeliveries() error {
	d, err := loadDeliveries(s.delivered.path)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.delivered = d
	s.mu.Unlock()
	return nil
}

func (d *deliveries) first(sender, messageID string) (a2a.TaskID, bool) {
	id, ok := d.seen[deliveryKey{sender, messageID}]
	return id, ok
}

// record writes the delivery to disk, synced, before the task may start.
func (d *deliveries) record(sender, messageID string, task a2a.TaskID) error {
	line, err := json.Marshal(deliveryRecord{sender, messageID, task})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(d.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(append(line, '\n')); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	d.seen[deliveryKey{sender, messageID}] = task
	return nil
}

// Execute runs one turn of a task: a new task, or the caller's answer on a
// task whose agent asked a question (input-required), which carries on in
// the runtime's session of the turn before.
func (s *agentService) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	s.mu.Lock()
	life := s.life
	s.mu.Unlock()
	return s.execute(ctx, execCtx, life)
}

// servedExecutor runs the requests one listener of the agent accepted, in
// that listener's life (serveAgent). A2A runs a request on its own, apart
// from its connection, so one accepted just before the agent stopped can
// reach admit after the node served the agent again (a reload taken back):
// it is refused, since its life has ended, and never runs in the new one.
type servedExecutor struct {
	*agentService
	life context.Context
}

func (e servedExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return e.execute(ctx, execCtx, e.life)
}

func (s *agentService) execute(ctx context.Context, execCtx *a2asrv.ExecutorContext, life context.Context) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		from, fromErr := senderOf(execCtx.ServiceParams)
		sender := from.String()
		answer := execCtx.StoredTask != nil
		if !answer {
			task := a2a.NewSubmittedTask(execCtx, execCtx.Message)
			if from.peer != "" {
				task.SetMeta(metaSender, from.peer)
			}
			if !yield(task, nil) {
				return
			}
		}
		end := func(state a2a.TaskState, terminal, reason string, meta map[string]any) {
			ev := a2a.NewStatusUpdateEvent(execCtx, state, agentText(execCtx, reason))
			ev.Metadata = map[string]any{metaTerminal: terminal}
			for k, v := range meta {
				ev.Metadata[k] = v
			}
			yield(ev, nil)
		}
		// The run outlives the request that started it (the caller polls),
		// but not the listener that accepted it.
		runCtx, cancel := context.WithCancelCause(life)
		defer cancel(nil)
		request := messageText(execCtx.Message)
		run, waiting, why, meta := s.admit(life, execCtx, from, fromErr, request, cancel)
		if run == nil {
			switch {
			case !answer:
				end(a2a.TaskStateRejected, "rejected", why, meta)
			case waiting == nil:
				s.mu.Lock()
				pending := s.ending[execCtx.TaskID]
				s.mu.Unlock()
				if pending != nil {
					yield(pending.event(), nil)
					return
				}
				end(a2a.TaskStateFailed, "timeout", why, map[string]any{metaExecutionBegun: true})
			default:
				yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateInputRequired, agentText(execCtx,
					why+"\n\nThe question still waits for your answer: "+waiting.question)), nil)
			}
			return
		}
		var prior waitingTask
		depth := from.depth
		if waiting != nil {
			prior = *waiting
			depth = prior.depth
		}
		defer run.release()
		defer s.finish(run)
		// From here the task either asks the caller a question, and waits
		// for the answer, or ends: on every other path, whatever it holds
		// over its turns goes (endTask).
		waits := false
		defer func() {
			if !waits {
				s.endTask(execCtx.TaskID)
			}
		}()

		if !yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil), nil) {
			return
		}
		runCtx, stopDeadline := context.WithTimeoutCause(runCtx, s.deadline-run.clock.active, context.DeadlineExceeded)
		defer stopDeadline()

		s.mu.Lock()
		run.begun, run.turnBegun = true, true
		s.mu.Unlock()
		started := run.started
		// spent is the task's time once this turn has ended, as the
		// metadata of the status that says so.
		spent := func(meta map[string]any) map[string]any {
			if meta == nil {
				meta = map[string]any{}
			}
			now := time.Now()
			meta[metaUsage] = usageMeta(run.clock.ended(started, now).usage(now))
			return meta
		}
		// The run reports its steps while it works; the latest goes to the
		// caller as the message of the working status, at most one every
		// progressEvery and maxProgress in a turn, since each one stays in
		// the task's history.
		progress := make(chan string, 1)
		done := make(chan runOutcome, 1)
		req := taskRequest{Sender: from.peer, Text: request, Session: prior.session, Task: string(execCtx.TaskID), Progress: func(line string) {
			select {
			case <-progress:
			default:
			}
			progress <- line
		}}
		// The turn may call other agents with a token of its own, which ends
		// with the turn: revoked when it ends, expired when its time is up.
		release := func() {}
		if s.network != nil && depth < maxDelegationDepth {
			left := s.deadline - run.clock.active
			access, revoke, err := s.network.grant(runCtx, s.name, s.id, execCtx.TaskID, left, depth+1)
			if err != nil {
				log.Printf("agent %s: this turn of task %s runs without the network: %v", s.name, execCtx.TaskID, err)
			}
			if access != nil {
				req.Network, release = access, revoke
			}
		}
		dir := s.dir
		if run.github != nil {
			// Never the agent's own directory: the grant has one.
			req.GitHub, dir = run.github, run.github.Dir
		}
		go func() {
			out, err := s.runTurn(runCtx, dir, req)
			release()
			done <- runOutcome{out, err}
		}()
		var res runOutcome
		var last time.Time
		sent := 0
	follow:
		for {
			select {
			case res = <-done:
				break follow
			case line := <-progress:
				if sent >= maxProgress {
					continue
				}
				if wait := s.progressEvery - time.Since(last); wait > 0 {
					select {
					case res = <-done:
						break follow
					case <-time.After(wait):
					}
					select {
					case line = <-progress:
					default:
					}
				}
				last = time.Now()
				sent++
				ev := a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, agentText(execCtx, line))
				ev.Metadata = map[string]any{metaProgress: true}
				if !yield(ev, nil) {
					cancel(nil)
					<-done
					return
				}
			}
		}
		out, err := res.out, res.err
		// The turn's tokens count however it ended.
		s.mu.Lock()
		if s.countsTokens(out.Usage) {
			run.clock = run.clock.counted(out.Usage)
		}
		run.turnEnded = true
		s.mu.Unlock()

		switch cause := context.Cause(runCtx); {
		case errors.Is(cause, errCancelledByCaller):
			// Cancel has already ended the task.
			return
		case errors.Is(cause, context.Canceled):
			end(a2a.TaskStateCanceled, "cancelled", "cancelled: the node is shutting down", spent(map[string]any{metaExecutionBegun: true}))
			return
		case errors.Is(cause, context.DeadlineExceeded):
			end(a2a.TaskStateFailed, "timeout", fmt.Sprintf("timed out after %s", s.deadline), spent(nil))
			return
		}
		if err != nil {
			var meta map[string]any
			if errors.Is(err, errEmptyQuestion) {
				meta = map[string]any{caller.MetaFailure: caller.FailureEmptyQuestion}
			}
			end(a2a.TaskStateFailed, "failed", "task failed: "+err.Error(), spent(meta))
			return
		}
		if out.Question {
			id := execCtx.TaskID
			asked := time.Now()
			clock := run.clock.ended(started, asked)
			question, why := s.wait(runCtx, id, waitingTask{sender: sender, session: out.Session, question: out.Text, since: asked,
				clock: clock, questions: prior.questions + 1, depth: depth, contextID: execCtx.ContextID})
			if why != "" {
				end(a2a.TaskStateFailed, "failed", "task failed: "+why, spent(nil))
				return
			}
			// The wait owns the session now. Free the running slot before the
			// caller learns of the question, so the answer finds it free.
			waits = true
			s.finish(run)
			ask := a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateInputRequired, agentText(execCtx, out.Text))
			ask.Metadata = map[string]any{metaUsage: usageMeta(clock.usage(asked))}
			if !yield(ask, nil) {
				s.mu.Lock()
				if s.waiting[id] == question {
					s.endWaitLocked(id, a2a.TaskStateCanceled, "cancelled: the question could not be delivered", "cancelled")
				}
				s.mu.Unlock()
			}
			return
		}
		artifact := a2a.NewArtifactEvent(execCtx, a2a.NewTextPart(out.Text))
		artifact.Artifact.Name = "result"
		if !yield(artifact, nil) {
			return
		}
		ev := a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil)
		ev.Metadata = spent(map[string]any{metaTerminal: "completed"})
		yield(ev, nil)
	}
}

// maxProgress is the most progress messages in one turn.
const maxProgress = 100

type runOutcome struct {
	out turnResult
	err error
}

// A sessionKeeper retains a session between turns. At shutdown releaseAll
// also stops active runs and waits for the runtime's processes to exit.
type sessionKeeper interface {
	release(task string)
	releaseAll()
}

// runTurn runs one turn in dir. An agent at os runs in a sandbox made for this
// run, or not at all. A turn whose agent gets another account meanwhile fails,
// whatever its CLI made of it.
func (s *agentService) runTurn(ctx context.Context, dir string, req taskRequest) (turnResult, error) {
	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)
	sb, err := s.sandboxFor(ctx, dir, &req, end)
	if err != nil {
		return turnResult{}, err
	}
	req.Sandbox = sb
	out, err := s.rt.Run(ctx, dir, req)
	sb.close()
	if context.Cause(ctx) == errAccountChanged {
		return turnResult{Usage: out.Usage}, errAccountChanged
	}
	return out, err
}

// release lets the runtime go of what it keeps for task.
func (s *agentService) release(task a2a.TaskID) {
	if k, ok := s.rt.(sessionKeeper); ok && task != "" {
		go k.release(string(task))
	}
}

// beginClose readies the agent to be stopped for a change: unless force,
// it refuses when the agent has a task running or waiting for an answer,
// which the stop would cancel, and gives busy true; otherwise the agent
// takes no new task or answer from now on (admit), in the same critical
// section as the check, so none can start before the stop. endClose takes
// that back when the change does not go ahead.
func (s *agentService) beginClose(force bool) (busy bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !force && (s.current != nil || len(s.waiting) > 0) {
		return true
	}
	s.closing = true
	return false
}

// endClose lets an agent that beginClose readied take tasks again.
func (s *agentService) endClose() {
	s.mu.Lock()
	s.closing = false
	s.mu.Unlock()
}

// shutdown runs after the service context is cancelled.
func (s *agentService) shutdown() {
	s.mu.Lock()
	for id := range s.waiting {
		s.queueWaitEndLocked(id, a2a.TaskStateCanceled,
			"cancelled: the agent was stopped while the task waited for an answer", "cancelled")
		s.network.forget(id)
		// Its state goes with it, as at any other end of a wait
		// (endWaitLocked): the agent may next be removed or change its
		// level, and nothing would remove it then.
		if s.isolation != nil {
			s.isolation.endTask(id)
		}
	}
	ends := slices.Collect(maps.Values(s.ending))
	updates := s.updates
	s.mu.Unlock()
	// Try to settle the pending ends before the agent is served again.
	// Any unacknowledged ends stay queued if the flush is interrupted.
	for _, end := range ends {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		s.publishEnd(ctx, updates, end)
		cancel()
	}
	if k, ok := s.rt.(sessionKeeper); ok {
		k.releaseAll()
	}
	if s.isolation != nil {
		s.isolation.settleSignIn()
	}
}

// endTask lets go of everything the task under id holds over its turns:
// its wait for an answer, what its runtime keeps for it (its agent's
// process) and its network (the grant and the tasks it sent). Every way a
// task ends comes here, and coming again does nothing more.
func (s *agentService) endTask(id a2a.TaskID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endTaskLocked(id)
}

func (s *agentService) endTaskLocked(id a2a.TaskID) {
	s.removeWaitLocked(id)
	s.release(id)
	s.network.forget(id)
	if s.isolation != nil {
		s.isolation.endTask(id)
	}
}

func (s *agentService) removeWaitLocked(id a2a.TaskID) {
	w, ok := s.waiting[id]
	if w != nil && w.timer != nil {
		w.timer.Stop()
	}
	delete(s.waiting, id)
	if ok {
		s.gate.end()
	}
}

// expireLocked releases an unanswered task and publishes its timeout once
// the task store can accept the update.
func (s *agentService) expireLocked(id a2a.TaskID) {
	s.endWaitLocked(id, a2a.TaskStateFailed, s.answerTimeoutReason(), "timeout")
}

func (s *agentService) endWaitLocked(id a2a.TaskID, state a2a.TaskState, text, terminal string) {
	end := s.queueWaitEndLocked(id, state, text, terminal)
	if end == nil {
		return
	}
	s.release(id)
	s.network.forget(id)
	if s.isolation != nil {
		s.isolation.endTask(id)
	}
	go s.publishEnd(s.life, s.updates, end)
}

type taskEnd struct {
	task     a2a.TaskInfo
	state    a2a.TaskState
	text     string
	terminal string
	// usage is the time the task took, when it is known.
	usage *caller.Usage
}

func (end *taskEnd) event() *a2a.TaskStatusUpdateEvent {
	event := a2a.NewStatusUpdateEvent(end.task, end.state, agentText(end.task, end.text))
	event.Metadata = map[string]any{metaTerminal: end.terminal, metaExecutionBegun: true}
	if end.usage != nil {
		event.Metadata[metaUsage] = usageMeta(*end.usage)
	}
	return event
}

// queueWaitEndLocked replaces a live wait with its terminal update. Both
// changes happen under mu so shutdown cannot miss a question as it expires.
func (s *agentService) queueWaitEndLocked(id a2a.TaskID, state a2a.TaskState, text, terminal string) *taskEnd {
	wait := s.waiting[id]
	if wait == nil {
		return nil
	}
	task := a2a.TaskInfo{TaskID: id, ContextID: wait.contextID}
	end := s.queueTaskEndLocked(task, state, text, terminal)
	if wait.clock.turns > 0 {
		now := time.Now()
		usage := wait.clock.waitedUntil(wait.since, now).usage(now)
		end.usage = &usage
	}
	s.removeWaitLocked(id)
	return end
}

func (s *agentService) queueTaskEndLocked(task a2a.TaskInfo, state a2a.TaskState, text, terminal string) *taskEnd {
	end := &taskEnd{task: task, state: state, text: text, terminal: terminal}
	if s.ending == nil {
		s.ending = make(map[a2a.TaskID]*taskEnd)
	}
	s.ending[task.TaskID] = end
	return end
}

// publishEnd uses the context and updater of one listener. Only a confirmed
// terminal update removes the entry, so an interrupted publisher cannot
// lose the transition on shutdown or rollback.
func (s *agentService) publishEnd(life context.Context, updates a2asrv.TaskUpdater, end *taskEnd) {
	if updates == nil {
		return
	}
	retry := 25 * time.Millisecond
	logged := false
	for life.Err() == nil {
		s.mu.Lock()
		pending := s.ending[end.task.TaskID] == end
		s.mu.Unlock()
		if !pending {
			return
		}
		ctx, cancel := context.WithTimeout(life, 10*time.Second)
		_, err := updates.UpdateTask(ctx, end.event())
		cancel()
		switch {
		case err == nil, errors.Is(err, a2asrv.ErrUpdateStored), errors.Is(err, a2a.ErrUnsupportedOperation):
			// The store recorded the update or the task was already terminal.
			s.mu.Lock()
			if s.ending[end.task.TaskID] == end {
				delete(s.ending, end.task.TaskID)
			}
			s.mu.Unlock()
			return
		case errors.Is(err, context.Canceled):
			return
		case errors.Is(err, a2asrv.ErrTaskActive):
			// The task may still be publishing its question.
		default:
			if !logged {
				log.Printf("agent %s: publish the end (%s) of task %s: %v", s.name, end.terminal, end.task.TaskID, err)
				logged = true
			}
		}
		select {
		case <-life.Done():
			return
		case <-time.After(retry):
			retry = min(2*retry, time.Second)
		}
	}
}

// resumeTaskEnds retries any terminal updates that the previous listener
// did not finish recording.
func (s *agentService) resumeTaskEnds(life context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, end := range s.ending {
		go s.publishEnd(life, s.updates, end)
	}
}

func (s *agentService) answerTimeoutReason() string {
	return fmt.Sprintf("timed out: no answer came within %s of the question", s.answerWait)
}

// wait keeps a task whose agent asked a question until the answer comes,
// or says why it cannot wait.
func (s *agentService) wait(turn context.Context, id a2a.TaskID, w waitingTask) (*waitingTask, string) {
	switch {
	case w.session == "":
		return nil, "the agent asked a question, but its runtime cannot carry on the task"
	case w.questions > maxQuestions:
		return nil, fmt.Sprintf("the agent asked more than %d questions", maxQuestions)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if turn.Err() != nil || s.life.Err() != nil {
		return nil, "the task can no longer wait for an answer"
	}
	for other, o := range s.waiting {
		if time.Since(o.since) >= s.answerWait {
			s.expireLocked(other)
		}
	}
	if len(s.waiting) >= maxWaiting {
		return nil, fmt.Sprintf("the agent asked a question, but %d tasks already wait for answers", maxWaiting)
	}
	// A task whose answer does not come in time ends then, not only when
	// someone next looks.
	wp := &w
	wp.timer = time.AfterFunc(time.Until(w.since.Add(s.answerWait)), func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.waiting[id] == wp {
			s.expireLocked(id)
		}
	})
	// A task waiting for an answer is work: the node does not stop idle
	// while one can still resume.
	if _, ok := s.waiting[id]; !ok {
		s.gate.add()
	}
	s.waiting[id] = wp
	return wp, ""
}

// admit takes the running slot and, for an answer, its waiting session in
// the same critical section as expiry. A refused answer returns its pending
// question if the caller can still retry. life is the life of the listener
// that accepted the request: one that has ended takes nothing, even when
// the agent is served again.
func (s *agentService) admit(life context.Context, execCtx *a2asrv.ExecutorContext, from taskSender, fromErr error, request string, cancel context.CancelCauseFunc) (run *agentRun, prior *waitingTask, reason string, metadata map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A drained agent finishes its tasks, answers to its questions
	// included, but takes no new one. The drain is read in the same
	// critical section that takes the running slot, so once agent drain
	// saved it and saw the agent idle, no new task can still start.
	var drained *drainMark
	if execCtx.StoredTask == nil {
		drained = s.drain()
	}
	if execCtx.StoredTask != nil {
		prior = s.waiting[execCtx.TaskID]
		if prior == nil || time.Since(prior.since) >= s.answerWait {
			s.expireLocked(execCtx.TaskID)
			return nil, nil, s.answerTimeoutReason(), nil
		}
	}
	sender := from.String()
	switch {
	case life.Err() != nil || s.life.Err() != nil:
		return nil, prior, "refused: the node is shutting down", nil
	case s.closing:
		return nil, prior, "refused: " + s.name.String() + " is being changed on its node; try again in a moment", nil
	case fromErr != nil:
		return nil, prior, "refused: " + fromErr.Error(), nil
	case prior != nil && prior.sender != sender:
		return nil, prior, "refused: only the task's sender can answer", nil
	case from.depth > maxDelegationDepth:
		return nil, prior, fmt.Sprintf("refused: delegation depth above %d", maxDelegationDepth), nil
	case prior == nil && execCtx.Message.Metadata[metaFence] == true:
		why, meta := s.fenceLocked(sender, execCtx)
		return nil, prior, why, meta
	case strings.TrimSpace(request) == "":
		return nil, prior, "refused: the request has no text", nil
	case prior == nil && !s.takesTriggerOf(execCtx.Message.Metadata):
		return nil, prior, "refused: " + s.name.String() + " takes no trigger events, or is not the agent the task names", nil
	}
	if first, ok := s.delivered.first(sender, execCtx.Message.ID); ok {
		return nil, prior, fmt.Sprintf("refused: message %s was already delivered as task %s", execCtx.Message.ID, first), map[string]any{metaDuplicateOf: string(first)}
	}
	if drained != nil {
		return nil, prior, "refused: " + s.name.String() + " " + drained.Text() + "; it takes no new tasks", nil
	}
	if s.current != nil {
		return nil, prior, "refused: a task is already running; try again when it ends", nil
	}
	// The node counts the task for its idle stop, and takes none once it
	// has decided to stop.
	if !s.gate.begin() {
		return nil, prior, "refused: the node is stopping; try again", nil
	}
	counted := true
	defer func() {
		if counted {
			s.gate.end()
		}
	}()
	// A trigger task runs with the GitHub access its node made for it, or
	// not at all: never in the agent's own directory instead of the
	// repository's copy.
	var github *githubAccess
	if id, ok := execCtx.Message.Metadata[caller.TriggerGrantMetadataKey]; ok && prior == nil {
		grant, _ := id.(string)
		access, err := s.github.claim(grant, s.id)
		if err != nil {
			return nil, prior, "refused: " + err.Error(), nil
		}
		github = access
	}
	// Without the record a retry after a restart could run the task again,
	// so a task that cannot be recorded does not start.
	if err := s.delivered.record(sender, execCtx.Message.ID, execCtx.TaskID); err != nil {
		log.Printf("agent service: record delivery: %v", err)
		return nil, prior, "refused: the node could not record the request", nil
	}
	if prior != nil {
		s.removeWaitLocked(execCtx.TaskID)
	}
	// An answer continues a task that already executed its previous turn.
	// The node waits for the turn until its task lets go of what it holds
	// over its turns (endTask), which cancels what the task sent.
	now := time.Now()
	s.current = &agentRun{taskID: execCtx.TaskID, cancel: cancel, begun: prior != nil, started: now, clock: nextTurn(prior, now), release: s.network.holdRun(), github: github}
	counted = false // finish ends it
	return s.current, prior, "", nil
}

// fenceLocked answers a fence (metaFence): it names the task an earlier
// message with the fence's ID made, or records the ID as taken by the
// fence, so that the earlier message, should it still come, is refused as
// delivered.
func (s *agentService) fenceLocked(sender string, execCtx *a2asrv.ExecutorContext) (string, map[string]any) {
	id := execCtx.Message.ID
	if first, ok := s.delivered.first(sender, id); ok {
		return fmt.Sprintf("refused: message %s was already delivered as task %s", id, first), map[string]any{metaDuplicateOf: string(first)}
	}
	if err := s.delivered.record(sender, id, execCtx.TaskID); err != nil {
		log.Printf("agent service: record a fence: %v", err)
		return "refused: the node could not record the fence", nil
	}
	return fmt.Sprintf("refused: message %s never came, and will be refused if it does", id), map[string]any{metaFence: true}
}

// agentActivity is what an agent is doing now, as `agentiscaled agent
// list` shows it.
type agentActivity struct {
	Name string `json:"name"`
	// State is busy while a turn of a task runs, unavailable for an
	// agent the node couldn't start, and idle otherwise.
	State string `json:"state"`
	// Unavailable, for an unavailable agent, is why: one line, at most
	// caller.MaxUnavailableBytes.
	Unavailable string `json:"unavailable,omitempty"`
	// Since is when the running turn began.
	Since *time.Time `json:"since,omitempty"`
	// Waiting counts the tasks whose agent asked the caller a question and
	// waits for the answer, and WaitingSince is when the longest waiting
	// one asked.
	Waiting      int        `json:"waiting,omitempty"`
	WaitingSince *time.Time `json:"waiting_since,omitempty"`
	// Drain, when set, is the owner's drain: the agent finishes its tasks
	// and takes no new one.
	Drain *drainMark `json:"drain,omitempty"`
	// Runtime is what runs the agent's tasks (codex, claude, acp).
	Runtime string `json:"runtime,omitempty"`
	// Model is the model the agent asks its runtime for, "" for the
	// runtime's default. Only the service metadata and /info carry it.
	Model string `json:"-"`
	// Isolation is the agent's isolation level (none, os, vm). Only the
	// service metadata and /info carry it.
	Isolation string `json:"-"`
	// Skills names the skills the agent loads, as the node last looked
	// (refreshSkills). Only the service metadata carries them.
	Skills []string `json:"-"`
	// ID is the node's ID for the agent, which a rename keeps. Only the
	// service metadata carries it.
	ID string `json:"-"`
	// Triggers are the trigger sources whose events the agent takes. Only
	// the service metadata carries them, for the owner's console to offer
	// the agent.
	Triggers []string `json:"-"`
}

const (
	activityIdle        = "idle"
	activityBusy        = "busy"
	activityUnavailable = "unavailable"
)

// unavailableText is why, as lists and the network see it: one line,
// with the home folder shown as ~ (caller.UnavailableText).
func unavailableText(why error) string {
	text := why.Error()
	if home, err := os.UserHomeDir(); err == nil && len(home) > 1 {
		text = strings.ReplaceAll(text, home, "~")
	}
	return caller.UnavailableText(text)
}

// activity says what the agent is doing now.
func (s *agentService) activity() agentActivity {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activityLocked(time.Now())
}

// agentsActivity is what all agents of the node do at one moment: it holds
// every agent's lock while it reads them, taken in the agents' fixed order,
// so agent drain -wait never sees one agent drained and idle and another
// at a different moment.
func agentsActivity(agents []*agentService) []agentActivity {
	for _, s := range agents {
		s.mu.Lock()
	}
	defer func() {
		for _, s := range agents {
			s.mu.Unlock()
		}
	}()
	// One clock reading for every agent, taken before any drain is read:
	// a question that expires while the agents are read is judged at the
	// same moment for all of them.
	now := time.Now()
	out := make([]agentActivity, 0, len(agents))
	for _, s := range agents {
		out = append(out, s.activityLocked(now))
	}
	return out
}

// activityLocked is activity with s.mu held, as of now. The drain is read
// with the task state, under the lock that admission takes, so an answer is
// one moment: it never pairs a drain that has since been lifted with work
// that ended after it. A waiting question counts until now reaches its
// expiry, whatever the clock says by the time it is read.
func (s *agentService) activityLocked(now time.Time) agentActivity {
	a := agentActivity{Name: s.name.String(), State: activityIdle, Drain: s.drain(), Runtime: s.runtimeName, Model: s.model, Isolation: s.isolationLevel, Skills: s.skills, ID: s.id, Triggers: s.triggers}
	if s.unavailable != nil {
		a.State = activityUnavailable
		a.Unavailable = unavailableText(s.unavailable)
		a.Triggers = nil
	}
	if s.current != nil {
		a.State = activityBusy
		started := s.current.started
		a.Since = &started
	}
	for _, w := range s.waiting {
		// The timer may still be waiting for the lock.
		if now.Sub(w.since) >= s.answerWait {
			continue
		}
		a.Waiting++
		if a.WaitingSince == nil || w.since.Before(*a.WaitingSince) {
			since := w.since
			a.WaitingSince = &since
		}
	}
	// What callers see of the drain says whether work is left, so that
	// every list tells draining from drained as agent list does.
	if a.Drain != nil {
		a.Drain.Drained = a.State != activityBusy && a.Waiting == 0
	}
	return a
}

// serviceStatus is the activity as the node's catalog reports carry it,
// which the owner's console shows. It carries no task content.
func (a agentActivity) serviceStatus() *api.ServiceStatus {
	st := &api.ServiceStatus{State: api.ServiceState_SERVICE_STATE_IDLE, InputRequired: uint32(a.Waiting)}
	switch a.State {
	case activityBusy:
		st.State = api.ServiceState_SERVICE_STATE_BUSY
	case activityUnavailable:
		// Not ready for work: the service metadata says why.
		st.State = api.ServiceState_SERVICE_STATE_UNSPECIFIED
	}
	if a.Since != nil {
		st.Since = timestamppb.New(*a.Since)
	}
	if a.WaitingSince != nil {
		st.InputRequiredSince = timestamppb.New(*a.WaitingSince)
	}
	return st
}

// activityEvery is how often the node looks at what its agents are doing
// for its catalog reports; the mesh node reports a change early on its
// own, at most once per a few seconds.
var activityEvery = time.Second

// serviceMetadata is the agent's service metadata, which callers see when
// they discover it and the owner's console with its catalog: its ID and
// whether it calls as itself, its runtime, its model, its isolation level, its drain and its
// skills. An ID, runtime, model or level that is not a valid one is left out, and the skills list as many names
// as the room the rest leaves allows.
func (a agentActivity) serviceMetadata() map[string]string {
	md := map[string]string{}
	if caller.ValidAgentID(a.ID) {
		md[caller.AgentIDMetadataKey] = a.ID
	}
	if caller.ValidRuntime(a.Runtime) {
		md[caller.RuntimeMetadataKey] = a.Runtime
	}
	if len(a.Triggers) > 0 {
		md[caller.TriggersMetadataKey] = strings.Join(a.Triggers, ",")
	}
	// "" says the agent runs its runtime's default model, so the key is
	// there even then: only a node too old to say leaves it out, and so
	// does one whose agent runs with a model outside the form callers
	// take (caller.ValidModel), which -model allows (validModelChoice).
	if caller.ValidModel(a.Model) {
		md[caller.ModelMetadataKey] = a.Model
	}
	if a.Drain != nil {
		md[caller.DrainMetadataKey] = a.Drain.Metadata()
	}
	if a.State == activityUnavailable {
		md[caller.UnavailableMetadataKey] = caller.UnavailableText(a.Unavailable)
	}
	room := api.MaxServiceMetadataBytes
	for k, v := range md {
		room -= len(k) + len(v)
	}
	// The mesh refuses metadata that is too large whole, so the level goes
	// in only where it fits beside the drain and why the agent is
	// unavailable, which callers act on.
	if size := len(caller.IsolationMetadataKey) + len(a.Isolation); caller.ValidIsolation(a.Isolation) && size <= room {
		md[caller.IsolationMetadataKey] = a.Isolation
		room -= size
	}
	room -= len(caller.SkillsMetadataKey)
	if v := caller.SkillsMetadata(a.Skills, min(room, api.MaxServiceMetadataValueLen)); v != "" {
		md[caller.SkillsMetadataKey] = v
	}
	return md
}

// skillsEvery is how often the node looks again at the skills its agents
// load, which change only when their files do.
var skillsEvery = 30 * time.Second

// refreshSkills looks at the skills the agent's card lists now, for its
// service metadata. It reads the agent's directory without the lock.
func (s *agentService) refreshSkills() {
	var names []string
	if l, ok := s.rt.(skillLister); ok {
		for _, skill := range l.Skills(s.dir) {
			names = append(names, skill.ID)
		}
	}
	s.mu.Lock()
	s.skills = names
	s.mu.Unlock()
}

// refreshSkillsEvery looks at each agent's skills at once and then again
// every skillsEvery until ctx ends, one goroutine per agent: a directory
// that is slow to read holds up only its own agent's skills, never the
// node's start or the activity reports, which read the skills last found
// (activity). It returns once every goroutine has.
func refreshSkillsEvery(ctx context.Context, agents []*agentService) {
	var wg sync.WaitGroup
	every := skillsEvery
	for _, s := range agents {
		wg.Go(func() {
			ticker := time.NewTicker(every)
			defer ticker.Stop()
			for {
				s.refreshSkills()
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		})
	}
	wg.Wait()
}

// reportActivity hands each agent's activity to setStatus, and its
// metadata to setMetadata when it changes, until ctx ends. It writes for
// an agent only through whileServed, which writes only while the node
// still serves that agent: an agent a reload replaced never writes over
// the one now offered under its name, whose metadata names another agent.
func reportActivity(ctx context.Context, agents func() []*agentService, whileServed func(s *agentService, write func()) bool, setStatus func(name string, status *api.ServiceStatus), setMetadata func(name string, metadata map[string]string)) {
	ticker := time.NewTicker(activityEvery)
	defer ticker.Stop()
	reported := map[*agentService]map[string]string{}
	for {
		now := agents()
		for s := range reported {
			if !slices.Contains(now, s) {
				delete(reported, s) // stopped by a reload
			}
		}
		for _, s := range now {
			a := s.activity()
			md := a.serviceMetadata()
			last, ok := reported[s]
			whileServed(s, func() {
				setStatus(s.name.String(), a.serviceStatus())
				if !ok || !maps.Equal(last, md) {
					setMetadata(s.name.String(), md)
					reported[s] = md
				}
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *agentService) finish(run *agentRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == run {
		s.current = nil
		s.gate.end()
	}
}

func (s *agentService) Cancel(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		s.mu.Lock()
		// Expiry may have removed the waiting entry while the store still
		// holds the question that proves the task already ran.
		begun := execCtx.StoredTask != nil && execCtx.StoredTask.Status.State == a2a.TaskStateInputRequired
		now := time.Now()
		var usage *caller.Usage
		if run := s.current; run != nil && run.taskID == execCtx.TaskID {
			begun = begun || run.begun
			run.cancel(errCancelledByCaller)
			usage = run.usageAt(now, s.countsTokens(nil))
		}
		id := execCtx.TaskID
		waiting, pending := s.waiting[id], s.ending[id]
		begun = begun || waiting != nil || pending != nil
		// A task waiting for an answer has run already.
		if waiting != nil {
			u := waiting.clock.waitedUntil(waiting.since, now).usage(now)
			usage = &u
		}
		text := "cancelled before the task started"
		if begun {
			text = "cancelled after the task had started; it was stopped"
		}
		// The caller's cancellation can still win before a pending timeout
		// is recorded. Queue it before dropping a wait, so an interrupted
		// cancellation request can be settled on shutdown or rollback.
		switch {
		case waiting != nil:
			s.endWaitLocked(id, a2a.TaskStateCanceled, text, "cancelled")
		case pending != nil:
			end := s.queueTaskEndLocked(pending.task, a2a.TaskStateCanceled, text, "cancelled")
			end.usage = pending.usage
			if usage == nil {
				usage = pending.usage
			}
			go s.publishEnd(s.life, s.updates, end)
		}
		s.mu.Unlock()
		ev := a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, agentText(execCtx, text))
		ev.Metadata = map[string]any{metaTerminal: "cancelled", metaExecutionBegun: begun}
		if usage != nil {
			ev.Metadata[metaUsage] = usageMeta(*usage)
		}
		yield(ev, nil)
	}
}

func (s *agentService) card(name string) *a2a.AgentCard {
	card := &a2a.AgentCard{
		Name:    name,
		Version: "0.1.0",
		// The node rewrites this to the mesh URL for callers.
		SupportedInterfaces: []*a2a.AgentInterface{a2a.NewAgentInterface("/", a2a.TransportProtocolJSONRPC)},
		DefaultInputModes:   []string{"text/plain"},
		DefaultOutputModes:  []string{"text/plain"},
		// A caller can follow a task's progress as it happens
		// (SendStreamingMessage, SubscribeToTask). Nothing is pushed to a
		// caller's own URL.
		Capabilities: a2a.AgentCapabilities{Streaming: true},
	}
	card.Description = s.cardDescription()
	// The card lists only the skills the agent loads from its directory,
	// and none (an empty list, as A2A requires the field) when it loads
	// none or its runtime cannot say (acp).
	card.Skills = []a2a.AgentSkill{}
	if l, ok := s.rt.(skillLister); ok {
		if skills := l.Skills(s.dir); len(skills) > 0 {
			card.Skills = skills
		}
	}
	return card
}

// cardDescription is the description on the agent's card: the owner's, else
// the runtime's. Unlike the card's skills, it reads nothing in the agent's
// directory.
func (s *agentService) cardDescription() string {
	if s.description != "" {
		return s.description
	}
	var card a2a.AgentCard
	s.rt.Describe(&card)
	return card.Description
}

// handler serves the agent card and JSON-RPC, and only to the node, which
// sends token as a bearer credential (target_url userinfo). Any other local
// process could otherwise call the agent directly and claim any sender.
func (s *agentService) handler(name, token string) http.Handler {
	// The card is made for each read, so it lists the directory's skills
	// as they are now.
	cardHandler := a2asrv.NewAgentCardHandler(a2asrv.AgentCardProducerFn(func(context.Context) (*a2a.AgentCard, error) {
		return s.card(name), nil
	}))
	// The caller authenticator tells the server's own updates apart,
	// which reach every task.
	s.mu.Lock()
	if s.tasks == nil {
		s.tasks = taskstore.NewInMemory(&taskstore.InMemoryStoreConfig{CallerAuthenticator: a2asrv.NewTaskStoreCallerAuthenticator()})
	}
	store := s.tasks
	requests := a2asrv.NewHandler(servedExecutor{s, s.life}, a2asrv.WithTaskStore(store),
		a2asrv.WithCallInterceptors(peerIdentity{tasks: store}))
	s.updates, _ = requests.(a2asrv.TaskUpdater)
	s.mu.Unlock()
	rpc := a2asrv.NewJSONRPCHandler(boundedStreams{requests, s.maxStream})
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet && (r.URL.Path == "/.well-known/agent-card.json" || r.URL.Path == "/") {
			cardHandler.ServeHTTP(w, r)
			return
		}
		rpc.ServeHTTP(w, r)
	})
}

// peerIdentity makes the sender that the node authenticated and stamped on
// the request (senderOf: the peer, and the task its token is for) the A2A
// user of the call. The task store keeps each task for the user that created
// it, so a sender can get, cancel or follow only its own tasks: a hosted
// agent's task only the tasks it sent itself. A call without a peer ID did
// not come through the mesh.
type peerIdentity struct {
	a2asrv.PassthroughCallInterceptor
	// tasks is the agent's task store, which keeps each task's owner.
	tasks taskstore.Store
}

func (p peerIdentity) Before(ctx context.Context, callCtx *a2asrv.CallContext, req *a2asrv.Request) (context.Context, any, error) {
	from, err := senderOf(callCtx.ServiceParams())
	if err != nil {
		return ctx, nil, a2a.ErrUnauthenticated
	}
	callCtx.User = a2asrv.NewAuthenticatedUser(from.String(), nil)
	// A2A serves a running task's events to whoever subscribes to its ID:
	// only the task's owner may.
	if sub, ok := req.Payload.(*a2a.SubscribeToTaskRequest); ok && sub != nil {
		if _, err := p.tasks.Get(ctx, sub.ID); err != nil {
			return ctx, nil, a2a.ErrTaskNotFound
		}
	}
	return ctx, nil, nil
}

// boundedStreams ends each stream of task events after max.
type boundedStreams struct {
	a2asrv.RequestHandler
	max time.Duration
}

func (b boundedStreams) SendStreamingMessage(ctx context.Context, req *a2a.SendMessageRequest) iter.Seq2[a2a.Event, error] {
	return boundStream(ctx, b.max, func(ctx context.Context) iter.Seq2[a2a.Event, error] {
		return b.RequestHandler.SendStreamingMessage(ctx, req)
	})
}

func (b boundedStreams) SubscribeToTask(ctx context.Context, req *a2a.SubscribeToTaskRequest) iter.Seq2[a2a.Event, error] {
	return boundStream(ctx, b.max, func(ctx context.Context) iter.Seq2[a2a.Event, error] {
		return b.RequestHandler.SubscribeToTask(ctx, req)
	})
}

// boundStream runs stream for at most max and then ends it, without
// an error: the task goes on, only this stream of its events ends.
func boundStream(ctx context.Context, max time.Duration, stream func(context.Context) iter.Seq2[a2a.Event, error]) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		bounded, cancel := context.WithTimeout(ctx, max)
		defer cancel()
		for ev, err := range stream(bounded) {
			if err != nil && bounded.Err() != nil && ctx.Err() == nil {
				return
			}
			if !yield(ev, err) {
				return
			}
		}
	}
}

// serveAgent returns the authenticated target URL and a channel that closes
// once the server and its runtime have stopped.
func serveAgent(ctx context.Context, s *agentService, name string) (string, <-chan struct{}, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		ln.Close()
		return "", nil, err
	}
	token := hex.EncodeToString(b)
	s.mu.Lock()
	s.life = ctx
	s.mu.Unlock()
	srv := &http.Server{Handler: s.handler(name, token), ReadHeaderTimeout: 10 * time.Second}
	s.resumeTaskEnds(ctx)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("agent service: %v", err)
		}
	}()
	stopped := make(chan struct{})
	go func() {
		<-ctx.Done()
		_ = srv.Close()
		s.shutdown()
		close(stopped)
	}()
	return fmt.Sprintf("http://:%s@%s", token, ln.Addr()), stopped, nil
}

func messageText(m *a2a.Message) string { return caller.MessageText(m) }

func agentText(info a2a.TaskInfoProvider, text string) *a2a.Message {
	return a2a.NewMessageForTask(a2a.MessageRoleAgent, info, a2a.NewTextPart(text))
}

func firstParam(p *a2asrv.ServiceParams, key string) string {
	if p == nil {
		return ""
	}
	if v, ok := p.Get(key); ok && len(v) > 0 {
		return v[0]
	}
	return ""
}

// failureLines picks from a failed run's output what says why it failed: its
// last lines that mention an error, or else its last lines, at most n of
// them and about 1 KB in all.
func failureLines(s string, n int) string {
	var all, errs []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l == "" {
			continue
		}
		all = append(all, l)
		if strings.Contains(strings.ToLower(l), "error") {
			errs = append(errs, l)
		}
	}
	pick := all
	if len(errs) > 0 {
		pick = errs
	}
	pick = pick[max(len(pick)-n, 0):]
	out := strings.Join(pick, " | ")
	if len(out) > 1024 {
		out = "…" + out[len(out)-1024:]
	}
	return out
}
