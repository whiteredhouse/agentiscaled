package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/uuid"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// grokRuntime does tasks with xAI's Grok Build CLI (grok) in the agent's
// directory, one headless run (grok --prompt-file) per turn, with the
// owner's own grok configuration and sign-in. It runs the unmodified grok
// binary; the node never reads or stores its sign-in. An owner who wants
// grok's own ACP agent runs it on the acp runtime instead
// (-command "grok agent stdio").
type grokRuntime struct {
	command string
	// cli is this agentiscaled's executable, whose network and task
	// commands a network turn may run (grokNetworkPrompt).
	cli string
	def *agentDefinition
	// env is the agent's own GROK_HOME (agentConfig.ownerVars), which its
	// runs and checks get in place of the node's.
	env ownerSettings
	// extra goes before the run's own options; tests use it.
	extra []string
}

func (r *grokRuntime) setDefinition(d *agentDefinition) { r.def = d }

// grokOwnerEnv names the variable that locates the owner's grok
// configuration and sign-in (runtimeSpec.ownerEnv).
var grokOwnerEnv = []string{"GROK_HOME"}

// grokOwnerConfigDir is where grok keeps the owner's settings and sign-in:
// GROK_HOME, else ~/.grok.
func grokOwnerConfigDir() (string, error) {
	return ownerSettings(nil).configDir("GROK_HOME", ".grok")
}

// grokVersionTimeout bounds grok --version.
const grokVersionTimeout = 30 * time.Second

// newGrokRuntime checks grok as a run in dir would find it, with the
// agent's own GROK_HOME (env), so that a launcher that picks a version by
// directory picks the one the agent's turns use. An agent whose turns get
// the network (network) needs a grok that can give a run the network
// (grokVersion.networkError).
func newGrokRuntime(ctx context.Context, command, dir string, policy agentPolicy, network bool, env ownerSettings) (runtime, error) {
	if command == "" {
		command = "grok"
	}
	path, err := exec.LookPath(command)
	if err != nil {
		return nil, fmt.Errorf("the Grok Build CLI %q was not found: %w", command, err)
	}
	// grok keeps its sign-in with the rest of its configuration (GROK_HOME)
	// and has no setting that leaves out only the directory's instruction
	// files or skills.
	if !policy.OwnerConfig {
		return nil, errors.New("grok has no configuration of its own for an agent: run it with your own grok configuration (without -owner-config=false)")
	}
	var off []string
	if !policy.DirInstructions {
		off = append(off, "-dir-instructions=false")
	}
	if !policy.DirSkills {
		off = append(off, "-dir-skills=false")
	}
	if len(off) > 0 {
		return nil, fmt.Errorf("grok cannot leave out the directory's instruction files or skills: run it without %s", strings.Join(off, " and "))
	}
	cli, err := bridgeExecutable()
	if err != nil {
		return nil, fmt.Errorf("find agentiscaled for the network commands: %w", err)
	}
	r := &grokRuntime{command: path, cli: cli, env: env}
	v, err := r.version(ctx, dir)
	if err != nil {
		return nil, err
	}
	if network {
		if err := v.networkError(); err != nil {
			return nil, err
		}
	}
	log.Printf("grok runtime uses %s", v.line)
	return r, nil
}

// grokVersion is what `grok --version` says: its first line, and the major
// version in it.
type grokVersion struct {
	line, number string
	major        int
}

// grokVersionLine reads the version from the first line of grok --version,
// such as "grok 1.0.104 (c886b8920efa) [stable]".
var grokVersionLine = regexp.MustCompile(`^grok ((\d+)\.\d+\.\d+)`)

// grokStopGrace is how long a cancelled grok run has to stop its tool
// commands and itself before its process group is killed.
const grokStopGrace = 5 * time.Second

// grokBackgroundService is the first major version of Grok Build that runs
// a headless turn through Grok's background service (its unified build).
const grokBackgroundService = 2

// networkError says why a run of this grok cannot have the network, if it
// cannot. A network turn gives grok's shell commands the turn's network in
// their environment (Run). From Grok Build 2, a headless run goes through
// Grok's background service, which runs the commands itself: whether they
// get the run's environment has not been checked, and a command without it
// would act with the node owner's credential, so such a grok has no
// network.
func (v grokVersion) networkError() error {
	if v.major < grokBackgroundService {
		return nil
	}
	return fmt.Errorf("grok %s runs headless turns through Grok's background service, which may not pass a turn's network to the commands it runs: switch grok to its Grok Build 1 line (grok update --channel legacy-stable), run it as grok-acp, or keep this agent off the network (-network=false)", v.number)
}

// version reads `grok --version`, run in dir with a run's environment:
// a launcher, such as a version manager's shim, may pick another grok by
// directory or environment, and grok may have been updated since the last
// turn.
func (r *grokRuntime) version(ctx context.Context, dir string) (grokVersion, error) {
	ctx, cancel := context.WithTimeout(ctx, grokVersionTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.command, append(append([]string{}, r.extra...), "--version")...)
	cmd.Dir = dir
	cmd.Env = r.environ(cmd)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return grokVersion{}, fmt.Errorf("%s --version: %w", r.command, ctx.Err())
		}
		return grokVersion{}, fmt.Errorf("%s --version: %w", r.command, err)
	}
	line := progressLine(strings.TrimSpace(string(out)))
	m := grokVersionLine.FindStringSubmatch(line)
	if m == nil {
		return grokVersion{}, fmt.Errorf("%s --version: %q is not grok's version", r.command, line)
	}
	major, err := strconv.Atoi(m[2])
	if err != nil {
		return grokVersion{}, fmt.Errorf("%s --version: %q: %w", r.command, line, err)
	}
	return grokVersion{line: line, number: m[1], major: major}, nil
}

func (r *grokRuntime) Describe(card *a2a.AgentCard) {
	card.Description = "A Grok Build (grok) agent on this node that works in its configured directory under local runtime permissions. Send one text message with the task; it answers with the result, or asks a question (input-required) that you answer with a message on the same task."
}

// Run runs grok headless in dir, with the prompt in a file outside the
// agent's directory, so that it is not in the process list:
//   - grok runs as the owner's own would: their sign-in, settings,
//     permissions, skills, plugins and MCP servers (from the agent's own
//     GROK_HOME), and the directory's instruction files, configuration and
//     skills as far as the owner trusts the folder. Nothing can prompt for
//     approval: a headless grok refuses what would prompt and carries on,
//     and the turn fails when that leaves it with no answer.
//   - With a definition (-definition), its instructions come in front of
//     the task, in a <role> block; its model and tools do not apply.
//   - Each task is a grok session, kept in the owner's grok data like any
//     other. The node picks its ID (-s) when the task starts, and the
//     caller's answer to a question resumes it (-r).
//   - The prompt asks for an answer that is only a JSON object in
//     turnSchema (jsonTurnInstructions), which may come in a code block.
//     grok's --json-schema isn't used: it makes one more model request after
//     the answer, with a strict json_schema response_format, which not every
//     provider or sign-in accepts, and the prompt must still say when to ask
//     a question. An answer that is not in turnSchema is the result as it
//     stands, as parseTurn has it.
//   - Its events stream (--output-format streaming-json): each tool call
//     goes to req.Progress as it starts, and the text after the last tool
//     call is the answer.
//   - With req.Network, the run may call the network's other agents with
//     this agentiscaled's network and task commands, by its absolute path,
//     which the prompt names (grokNetworkPrompt) and the run may run
//     without asking (--allow); no other command is allowed by it. The
//     run's environment holds the turn's network endpoint and bearer
//     (caller.NetworkURLEnv, caller.NetworkTokenEnv), which the commands
//     call instead of the node's socket, so that they keep the turn's
//     limits, and which reach nothing once the turn ends. Nothing has to
//     start before grok's first model request: a headless grok does not
//     wait for its MCP servers. Each turn reads grok's version first, since
//     grok may have been updated to a version that cannot
//     (grokVersion.networkError).
func (r *grokRuntime) Run(ctx context.Context, dir string, req taskRequest) (turnResult, error) {
	session := req.Session
	if session != "" {
		if err := uuid.Validate(session); err != nil {
			return turnResult{}, fmt.Errorf("grok session %q: %w", session, err)
		}
	}
	if req.Network != nil {
		v, err := r.version(ctx, dir)
		if err == nil {
			err = v.networkError()
		}
		if err != nil {
			if ctx.Err() != nil {
				return turnResult{}, ctx.Err()
			}
			return turnResult{}, err
		}
	}
	work, err := os.MkdirTemp("", "agentiscale-grok-")
	if err != nil {
		return turnResult{}, err
	}
	defer os.RemoveAll(work)
	var args []string
	if session != "" {
		args = append(args, "-r", session)
	} else {
		session = uuid.NewString()
		args = append(args, "-s", session)
	}
	cli := ""
	if req.Network != nil {
		if cli, err = r.networkCLI(work); err != nil {
			return turnResult{}, err
		}
		for _, rule := range grokAllowRules(cli) {
			args = append(args, "--allow", rule)
		}
	}
	answer, err := r.run(ctx, dir, work, r.prompt(req, cli), args, req.Network, req.progress)
	if err != nil {
		return turnResult{}, err
	}
	if a, ok := grokTurnAnswer(answer); ok {
		return a.result(session)
	}
	return turnResult{Text: answer, Session: session}, nil
}

// run runs one headless grok in dir with prompt, from a file in work, and
// the options args, and gives its answer: the text after the last tool
// call, trimmed. Each tool call goes to progress as it starts. It fails for
// an answer that is empty (errNoAnswer), naming the tools grok refused for
// want of an approval, if any.
func (r *grokRuntime) run(ctx context.Context, dir, work, prompt string, args []string, network *networkAccess, progress func(string)) (string, error) {
	promptFile, err := os.CreateTemp(work, "prompt-")
	if err == nil {
		_, err = promptFile.WriteString(prompt)
		if cerr := promptFile.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		return "", err
	}
	defer os.Remove(promptFile.Name())
	all := append([]string{}, r.extra...)
	all = append(all, "--prompt-file", promptFile.Name(), "--verbatim",
		"--output-format", "streaming-json", "--no-auto-update", "--cwd", dir)
	cmd := exec.CommandContext(ctx, r.command, append(all, args...)...)
	cmd.Dir = dir
	cmd.Env = r.environ(cmd)
	if network != nil {
		// The run's commands get a bearer of this turn's alone: a later
		// turn of the task opens its network to another.
		if network.turnBearer == nil {
			return "", errors.New("the turn's network has no bearer for a run")
		}
		bearer, revoke, err := network.turnBearer()
		if err != nil {
			return "", fmt.Errorf("the turn's network: %w", err)
		}
		defer revoke()
		cmd.Env = append(cmd.Env, caller.NetworkURLEnv+"="+network.URL, caller.NetworkTokenEnv+"="+bearer)
	}
	var events grokEvents
	stdout := &lineWriter{line: func(line []byte) {
		if p := events.read(line); p != "" {
			progress(p)
		}
	}}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	// grok starts MCP servers and tool processes. It runs each tool command
	// in a process group of its own, which a signal to grok's group does not
	// reach, and stops them itself when it is asked to stop (SIGTERM). So a
	// cancelled run is asked first, and its group killed after
	// grokStopGrace: whatever grok left running in it then, and grok if it
	// has not stopped.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var kill *time.Timer
	cmd.Cancel = func() error {
		group := -cmd.Process.Pid
		kill = time.AfterFunc(grokStopGrace, func() { _ = syscall.Kill(group, syscall.SIGKILL) })
		return syscall.Kill(group, syscall.SIGTERM)
	}
	cmd.WaitDelay = 2 * grokStopGrace
	runErr := cmd.Run()
	if kill != nil {
		// The group may outlive grok: kill what is left of it now, not
		// later, when its ID may belong to another.
		kill.Stop()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	stdout.Close()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	// A process the agent left running holds grok's output open past
	// WaitDelay; the answer grok gave before it exited still stands.
	if errors.Is(runErr, exec.ErrWaitDelay) && events.ended && events.failure == "" {
		runErr = nil
	}
	if events.failure != "" {
		return "", fmt.Errorf("grok: %s", events.failure)
	}
	if runErr != nil {
		return "", fmt.Errorf("grok: %v: %s", runErr, failureLines(grokStderr(stderr.String()), 3))
	}
	if events.stop != "" && events.stop != "end_turn" {
		return "", fmt.Errorf("grok stopped the turn: %s", progressLine(events.stop))
	}
	answer := strings.TrimSpace(events.answer())
	if answer == "" {
		if kinds := grokRefused(stderr.String()); len(kinds) > 0 {
			return "", fmt.Errorf("the agent stopped at a step that needs an approval nobody can give on this node (%s): allow it in grok's permission settings", strings.Join(kinds, ", "))
		}
		return "", errNoAnswer
	}
	return answer, nil
}

// grokTurnAnswer reads an answer in turnSchema, alone or as the only
// content of a code block, as a model may write a JSON object.
func grokTurnAnswer(answer string) (turnAnswer, bool) {
	var a turnAnswer
	if json.Unmarshal([]byte(grokUnfenced(answer)), &a) != nil || a.Status == "" {
		return turnAnswer{}, false
	}
	return a, true
}

// grokFence is a whole answer that is one fenced code block.
var grokFence = regexp.MustCompile("^```[A-Za-z]*\\n([\\s\\S]*?)\\n```$")

// grokUnfenced is s without the code fence around all of it, if any.
func grokUnfenced(s string) string {
	s = strings.TrimSpace(s)
	if m := grokFence.FindStringSubmatch(s); m != nil {
		return strings.TrimSpace(m[1])
	}
	return s
}

// environ is the environment of cmd's run: the agent's own GROK_HOME (env),
// without the network of the node's own turn, if it runs in one, with
// cmd.Dir as PWD (Environ) and grok's own update check off: the node runs
// the grok the owner installed, as it is.
func (r *grokRuntime) environ(cmd *exec.Cmd) []string {
	env := withoutEnv(r.env.environ(cmd.Environ()), []string{caller.NetworkURLEnv, caller.NetworkTokenEnv, "GROK_DISABLE_AUTOUPDATER"})
	return append(env, "GROK_DISABLE_AUTOUPDATER=1")
}

// prompt is the turn's prompt: the task or the answer, framed as untrusted
// (framedPrompt), asking for an answer that is a JSON object in turnSchema
// (jsonTurnInstructions), with the definition's instructions in front of a
// new task.
func (r *grokRuntime) prompt(req taskRequest, cli string) string {
	p := framedPrompt(req, jsonTurnInstructions)
	if req.Network != nil {
		p = grokNetworkPrompt(cli) + "\n\n" + p
	}
	if req.Session == "" && r.def != nil {
		p = "<role>\n" + r.def.Instructions + "\n</role>\n\n" + p
	}
	return p
}

// grokAllowRules are the rules that let a network turn run, without
// asking, the commands its prompt names (grokNetworkPrompt), by cli's path,
// and no other agentiscaled command: grok's Bash rules match a command
// line's beginning. agentiscaled itself refuses the rest in a turn
// (caller.TurnCommand) too.
func grokAllowRules(cli string) []string {
	return []string{"Bash(" + cli + " network agent list:*)", "Bash(" + cli + " network agent card:*)", "Bash(" + cli + " task:*)"}
}

// grokPlainPath is a path that a shell takes as one word as it is written,
// which grok's allow rules need: a rule does not match a command whose
// program is quoted or escaped.
var grokPlainPath = regexp.MustCompile(`^/[A-Za-z0-9_./+@%,=:-]+$`)

// networkCLI is the path by which a network turn runs this agentiscaled
// (grokNetworkPrompt): its own, or else a link to it in the turn's folder
// work, when its own needs quoting in a shell.
func (r *grokRuntime) networkCLI(work string) (string, error) {
	if grokPlainPath.MatchString(r.cli) {
		return r.cli, nil
	}
	link := filepath.Join(work, "agentiscaled")
	if !grokPlainPath.MatchString(link) {
		return "", fmt.Errorf("neither agentiscaled's path %q nor the temporary folder %q can go unquoted in a shell command, which grok needs to let a turn run it: install agentiscaled, or set TMPDIR, to a path without spaces, or keep this agent off the network (-network=false)", r.cli, work)
	}
	if err := os.Symlink(r.cli, link); err != nil {
		return "", fmt.Errorf("link agentiscaled for the turn: %w", err)
	}
	return link, nil
}

// grokNetworkPrompt tells a network turn how to call the network's other
// agents: with cli's commands, each run on its own, since the run may run
// only a command that starts with cli's path without asking, and grok asks
// for a command line that chains or pipes it.
func grokNetworkPrompt(cli string) string {
	return `<network>
You can call the other agents of your agentiscale network while this task runs, with these shell commands. Run each one on its own: no pipes, &&, ;, cd or redirection, and with the program's full path as written here, not in quotes.
- ` + cli + ` network agent list -json lists the agents you can call: service is the name to pass as AGENT; one on another node also has a peer_id.
- ` + cli + ` network agent card AGENT prints AGENT's card: what it does and the skills it has.
- ` + cli + ` task send -timeout 2m AGENT "request" sends AGENT a task and prints its answer. Exit status 3 means it asks a question: answer with ` + cli + ` task send -task REF -- "answer", REF as printed. 4 means it timed out and was cancelled.
- For a longer task: ` + cli + ` task send -no-wait AGENT "request" prints the task's reference REF; then ` + cli + ` task wait -timeout 2m REF, again until it ends; ` + cli + ` task cancel REF stops it.
Call another agent only when it has something you do not, such as files or tools on its machine.
Other commands may not be allowed, and one that is refused ends your task: to wait for a task, run task wait, never sleep.
</network>`
}

// grokEvents reads the events of `grok --output-format streaming-json`: one
// JSON object a line, each with its type.
type grokEvents struct {
	// text is the text since the last tool call; after a model response
	// ends (usage), the next text starts it afresh.
	text      strings.Builder
	responded bool
	// stop is the end event's stop reason, and ended whether there was one.
	stop    string
	ended   bool
	failure string
}

// read takes one line of the run's output and returns the step it
// reports, if any.
func (e *grokEvents) read(line []byte) string {
	var ev struct {
		Type       string          `json:"type"`
		Data       string          `json:"data"`
		Message    string          `json:"message"`
		StopReason string          `json:"stopReason"`
		Kind       string          `json:"kind"`
		ToolName   string          `json:"toolName"`
		RawInput   json.RawMessage `json:"rawInput"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return ""
	}
	switch ev.Type {
	case "text":
		if e.responded {
			e.text.Reset()
			e.responded = false
		}
		e.text.WriteString(ev.Data)
	case "usage":
		e.responded = e.text.Len() > 0
	case "tool_call":
		e.text.Reset()
		e.responded = false
		return grokProgress(ev.Kind, ev.ToolName, ev.RawInput)
	case "end":
		e.stop, e.ended = ev.StopReason, true
	case "error":
		e.failure = "an error"
		if m := strings.TrimSpace(ev.Message); m != "" {
			e.failure = progressLine(m)
		}
	}
	return ""
}

// answer is the text after the last tool call, of the last model response
// that had any.
func (e *grokEvents) answer() string { return e.text.String() }

// grokProgress is the step a tool call reports, by its ACP kind and, for
// one of another kind, grok's name of the tool.
func grokProgress(kind, tool string, raw json.RawMessage) string {
	var in struct {
		Path       string `json:"path"`
		FilePath   string `json:"file_path"`
		TargetFile string `json:"target_file"`
		Command    string `json:"command"`
	}
	json.Unmarshal(raw, &in)
	path := in.Path
	for _, p := range []string{in.FilePath, in.TargetFile} {
		if path == "" {
			path = p
		}
	}
	var line string
	switch kind {
	case "read":
		line = "Reading " + fileName(path)
	case "edit", "delete", "move":
		line = "Editing files"
		if path != "" {
			line = "Editing " + fileName(path)
		}
	case "execute":
		line = "Running a command"
		if in.Command != "" {
			line = commandStep(in.Command)
		}
	case "search":
		line = "Searching"
	case "fetch":
		line = "Fetching a page"
	case "think":
		return ""
	default:
		line = "Using a tool"
		if plainName.MatchString(tool) {
			line = "Using " + tool
		}
	}
	return progressLine(line)
}

// grokPermission is the line a headless grok writes to stderr for a tool
// call it refused for want of an approval: the tool's name, then what it was
// for, which is not shown.
var grokPermission = regexp.MustCompile(`permission required: ([A-Za-z0-9._-]+) `)

// grokRefused lists the tools grok refused for want of an approval, each
// once, in order.
func grokRefused(stderr string) []string {
	var kinds []string
	for _, m := range grokPermission.FindAllStringSubmatch(stderr, -1) {
		if plainName.MatchString(m[1]) && !slices.Contains(kinds, m[1]) {
			kinds = append(kinds, m[1])
		}
	}
	return kinds
}

// grokStderr is stderr without terminal colours and without the lines of
// the tool calls grok refused, which name what they were for.
func grokStderr(s string) string {
	s = ansiEscape.ReplaceAllString(s, "")
	lines := strings.Split(s, "\n")
	lines = slices.DeleteFunc(lines, func(l string) bool { return grokPermission.MatchString(l) })
	return strings.Join(lines, "\n")
}
