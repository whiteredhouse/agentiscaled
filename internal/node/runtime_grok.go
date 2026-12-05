package node

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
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
)

// grokRuntime does tasks with xAI's Grok Build CLI (grok) in the agent's
// directory, one headless run (grok --prompt-file) per turn, with the
// owner's own grok configuration and sign-in. It runs the unmodified grok
// binary; the node never reads or stores its sign-in. An owner who wants
// grok's own ACP agent runs it on the acp runtime instead
// (-command "grok agent stdio").
type grokRuntime struct {
	command string
	// bridge is the agentiscaled executable that serves a run the network
	// (networkBridgeCommand).
	bridge string
	def    *agentDefinition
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
	bridge, err := bridgeExecutable()
	if err != nil {
		return nil, fmt.Errorf("find agentiscaled for the network bridge: %w", err)
	}
	r := &grokRuntime{command: path, bridge: bridge, env: env}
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

// grokBackgroundService is the first major version of Grok Build that runs
// a headless turn through Grok's background service (its unified build).
const grokBackgroundService = 2

// networkError says why a run of this grok cannot have the network, if it
// cannot. grok takes an MCP server for one headless run only from an agent
// file (--agent). From Grok Build 2, a headless run goes through Grok's
// background service, which refuses --agent ("does not support --agent
// yet") and, its documentation says, would not start an agent's
// mcpServers either, so the run exits before it starts.
func (v grokVersion) networkError() error {
	if v.major < grokBackgroundService {
		return nil
	}
	return fmt.Errorf("grok %s runs headless turns through Grok's background service, which does not take the agent file (--agent) that gives a turn your network's other agents: switch grok to its Grok Build 1 line (grok update --channel legacy-stable), or keep this agent off the network (-network=false)", v.number)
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
//     turnSchema (jsonTurnInstructions): grok's --json-schema replaces the
//     event stream with one object at the end, and some sign-ins refuse it.
//     An answer that is not in turnSchema is the result as it stands,
//     unless grok, asked once more in the same session, says it asks the
//     caller a question (grokAsks): then it is that question.
//   - Its events stream (--output-format streaming-json): each tool call
//     goes to req.Progress as it starts, and the text after the last tool
//     call is the answer.
//   - With req.Network, the run also has the network's other agents as an
//     MCP server named agentiscale-network-<8 hex digits>, a fresh name for
//     each turn, which it may use without asking (--allow). grok takes an
//     MCP server for one headless run only from an agent file (--agent), so
//     the run's agent is a file of the node's, outside the agent's
//     directory, that extends grok's base prompt and names the network
//     bridge with a file holding a one-time ticket, which the bridge removes
//     and spends once grok starts it for a bearer of the turn's own: both
//     are revoked when the turn ends. Each turn reads grok's version first,
//     since grok may have been updated to a version that cannot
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
	if req.Network != nil {
		agent, name, cleanup, err := r.networkAgent(work, req.Network)
		if err != nil {
			return turnResult{}, err
		}
		defer cleanup()
		args = append(args, "--agent", agent, "--allow", "MCPTool("+name+"__*)")
	}
	answer, err := r.run(ctx, dir, work, r.prompt(req), args, req.progress)
	if err != nil {
		return turnResult{}, err
	}
	if a, ok := grokTurnAnswer(answer); ok {
		return a.result(session)
	}
	// A run that cannot ask anything more (its context ended, or grok
	// fails) leaves the answer as the result, as parseTurn would.
	asks, err := r.asks(ctx, dir, work, session)
	if err != nil {
		if ctx.Err() != nil {
			return turnResult{}, ctx.Err()
		}
		log.Printf("grok: could not tell whether the agent's answer asks a question, so it is the result: %v", err)
	}
	if asks {
		return turnResult{Text: answer, Question: true, Session: session}, nil
	}
	return turnResult{Text: answer, Session: session}, nil
}

// run runs one headless grok in dir with prompt, from a file in work, and
// the options args, and gives its answer: the text after the last tool
// call, trimmed. Each tool call goes to progress as it starts. It fails for
// an answer that is empty (errNoAnswer), naming the tools grok refused for
// want of an approval, if any.
func (r *grokRuntime) run(ctx context.Context, dir, work, prompt string, args []string, progress func(string)) (string, error) {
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
	var events grokEvents
	stdout := &lineWriter{line: func(line []byte) {
		if p := events.read(line); p != "" {
			progress(p)
		}
	}}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	// grok starts MCP servers and tool processes; end the whole process
	// group with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	runErr := cmd.Run()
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

// grokAsksSchema is the JSON Schema of grok's answer to grokAsksPrompt.
const grokAsksSchema = `{"type":"object","properties":{"question":{"type":"boolean"}},"required":["question"],"additionalProperties":false}`

// grokAsksPrompt asks grok, in the session of an answer that was not in
// turnSchema, whether that answer asks the task's sender a question.
const grokAsksPrompt = `Your last message was not in the form the task asked for. Do not use any tool, and do not repeat or change that message.
Say only whether that message asks the sender of the task a question that you need answered before you can go on.
Answer with only a JSON object of this schema: ` + grokAsksSchema

// asks resumes the task's session once, with no tool calls (--max-turns 1)
// and without the network, to ask grok whether its last answer asks the
// caller a question (grokAsksPrompt). The answer keeps its own text either
// way: grok only says what it is.
func (r *grokRuntime) asks(ctx context.Context, dir, work, session string) (bool, error) {
	answer, err := r.run(ctx, dir, work, grokAsksPrompt, []string{"-r", session, "--max-turns", "1"}, func(string) {})
	if err != nil {
		return false, err
	}
	var a struct {
		Question *bool `json:"question"`
	}
	if err := json.Unmarshal([]byte(grokUnfenced(answer)), &a); err != nil || a.Question == nil {
		return false, fmt.Errorf("its answer %q is not in the schema", progressLine(answer))
	}
	return *a.Question, nil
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
// without the node's network token, with cmd.Dir as PWD (Environ) and
// grok's own update check off: the node runs the grok the owner installed,
// as it is.
func (r *grokRuntime) environ(cmd *exec.Cmd) []string {
	env := withoutEnv(r.env.environ(cmd.Environ()), []string{networkTokenEnv, "GROK_DISABLE_AUTOUPDATER"})
	return append(env, "GROK_DISABLE_AUTOUPDATER=1")
}

// prompt is the turn's prompt: the task or the answer, framed as untrusted
// (framedPrompt), asking for an answer that is a JSON object in turnSchema
// (jsonTurnInstructions), with the definition's instructions in front of a
// new task.
func (r *grokRuntime) prompt(req taskRequest) string {
	p := framedPrompt(req, jsonTurnInstructions)
	if req.Session == "" && r.def != nil {
		p = "<role>\n" + r.def.Instructions + "\n</role>\n\n" + p
	}
	return p
}

// networkAgent writes, in work, the run's grok agent file (--agent), which
// extends grok's base prompt and names the network bridge as the MCP server
// name, and a file next to it with a fresh one-time ticket. work is the
// turn's own folder, readable only by the owner and outside the agent's
// directory. cleanup revokes the ticket and the bearer it redeemed.
func (r *grokRuntime) networkAgent(work string, n *networkAccess) (agent, name string, cleanup func(), err error) {
	if n.ticket == nil {
		return "", "", nil, errors.New("the network gives grok no ticket")
	}
	name, err = grokServerName()
	if err != nil {
		return "", "", nil, err
	}
	ticket, revoke, err := n.ticket()
	if err != nil {
		return "", "", nil, fmt.Errorf("mint the network bridge's ticket: %w", err)
	}
	ticketFile := filepath.Join(work, "ticket")
	agent = filepath.Join(work, "agentiscale.md")
	// YAML takes JSON as it is, so the server's settings are written as JSON.
	server, err := json.Marshal(map[string]any{name: map[string]any{
		"type":    "stdio",
		"command": r.bridge,
		"args":    []string{networkBridgeCommand, "-url", n.URL, "-ticket-file", ticketFile},
	}})
	if err == nil {
		err = os.WriteFile(ticketFile, []byte(ticket), 0o600)
	}
	if err == nil {
		err = os.WriteFile(agent, []byte("---\nname: agentiscale\ndescription: The agentiscale network's run of grok\npromptMode: extend\nmcpServers:\n  - "+string(server)+"\n---\n"), 0o600)
	}
	if err != nil {
		revoke()
		return "", "", nil, err
	}
	return agent, name, revoke, nil
}

// grokServerName is a fresh name for a turn's network server:
// agentiscale-network and 8 random hex digits, so that the model still
// knows it, and no server of the owner's configuration has the same name.
func grokServerName() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return networkServerName + "-" + hex.EncodeToString(b), nil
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
