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
	// extra goes before the run's own options; tests use it.
	extra []string
}

func (r *grokRuntime) setDefinition(d *agentDefinition) { r.def = d }

// grokOwnerConfigDir is where grok keeps the owner's settings and sign-in:
// GROK_HOME, else ~/.grok.
func grokOwnerConfigDir() (string, error) {
	return ownerSettings(nil).configDir("GROK_HOME", ".grok")
}

// grokVersionTimeout bounds grok --version.
const grokVersionTimeout = 30 * time.Second

// newGrokRuntime checks grok as a run in dir would find it, so that a
// launcher that picks a version by directory picks the one the agent's
// turns use.
func newGrokRuntime(ctx context.Context, command, dir string, policy agentPolicy) (runtime, error) {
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
	r := &grokRuntime{command: path, bridge: bridge}
	version, err := r.version(ctx, dir)
	if err != nil {
		return nil, err
	}
	log.Printf("grok runtime uses %s", version)
	return r, nil
}

// version is the first line of `grok --version`, run in dir with a run's
// environment.
func (r *grokRuntime) version(ctx context.Context, dir string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, grokVersionTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.command, append(append([]string{}, r.extra...), "--version")...)
	cmd.Dir = dir
	cmd.Env = grokEnv(cmd)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("%s --version: %w", r.command, ctx.Err())
		}
		return "", fmt.Errorf("%s --version: %w", r.command, err)
	}
	version := progressLine(strings.TrimSpace(string(out)))
	if !strings.HasPrefix(version, "grok ") {
		return "", fmt.Errorf("%s --version: %q is not grok's version", r.command, version)
	}
	return version, nil
}

func (r *grokRuntime) Describe(card *a2a.AgentCard) {
	card.Description = "A Grok Build (grok) agent on this node that works in its configured directory under local runtime permissions. Send one text message with the task; it answers with the result, or asks a question (input-required) that you answer with a message on the same task."
}

// Run runs grok headless in dir, with the prompt in a file outside the
// agent's directory, so that it is not in the process list:
//   - grok runs as the owner's own would: their sign-in, settings,
//     permissions, skills, plugins and MCP servers, and the directory's
//     instruction files, configuration and skills as far as the owner
//     trusts the folder. Nothing can prompt for approval: a headless grok
//     refuses what would prompt and carries on, and the turn fails when
//     that leaves it with no answer.
//   - With a definition (-definition), its instructions come in front of
//     the task, in a <role> block; its model and tools do not apply.
//   - Each task is a grok session, kept in the owner's grok data like any
//     other. The node picks its ID (-s) when the task starts, and the
//     caller's answer to a question resumes it (-r). The prompt asks for
//     an answer in turnSchema.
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
//     are revoked when the turn ends.
func (r *grokRuntime) Run(ctx context.Context, dir string, req taskRequest) (turnResult, error) {
	work, err := os.MkdirTemp("", "agentiscale-grok-")
	if err != nil {
		return turnResult{}, err
	}
	defer os.RemoveAll(work)
	promptFile := filepath.Join(work, "prompt")
	if err := os.WriteFile(promptFile, []byte(r.prompt(req)), 0o600); err != nil {
		return turnResult{}, err
	}
	args := append([]string{}, r.extra...)
	args = append(args, "--prompt-file", promptFile, "--verbatim",
		"--output-format", "streaming-json", "--no-auto-update", "--cwd", dir)
	session := req.Session
	if session != "" {
		if err := uuid.Validate(session); err != nil {
			return turnResult{}, fmt.Errorf("grok session %q: %w", session, err)
		}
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
	cmd := exec.CommandContext(ctx, r.command, args...)
	cmd.Dir = dir
	cmd.Env = grokEnv(cmd)
	var events grokEvents
	stdout := &lineWriter{line: func(line []byte) {
		if p := events.read(line); p != "" {
			req.progress(p)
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
		return turnResult{}, ctx.Err()
	}
	answer := events.answer()
	// A process the agent left running holds grok's output open past
	// WaitDelay; the answer grok gave before it exited still stands.
	if errors.Is(runErr, exec.ErrWaitDelay) && events.ended && events.failure == "" {
		runErr = nil
	}
	if events.failure != "" {
		return turnResult{}, fmt.Errorf("grok: %s", events.failure)
	}
	if runErr != nil {
		return turnResult{}, fmt.Errorf("grok: %v: %s", runErr, failureLines(grokStderr(stderr.String()), 3))
	}
	if events.stop != "" && events.stop != "end_turn" {
		return turnResult{}, fmt.Errorf("grok stopped the turn: %s", progressLine(events.stop))
	}
	if strings.TrimSpace(answer) == "" {
		if kinds := grokRefused(stderr.String()); len(kinds) > 0 {
			return turnResult{}, fmt.Errorf("the agent stopped at a step that needs an approval nobody can give on this node (%s): allow it in grok's permission settings", strings.Join(kinds, ", "))
		}
	}
	return parseTurn(answer, session)
}

// grokEnv is the environment of cmd's run, without the node's network token,
// with cmd.Dir as PWD (Environ) and grok's own update check off: the node
// runs the grok the owner installed, as it is.
func grokEnv(cmd *exec.Cmd) []string {
	env := withoutEnv(cmd.Environ(), []string{networkTokenEnv, "GROK_DISABLE_AUTOUPDATER"})
	return append(env, "GROK_DISABLE_AUTOUPDATER=1")
}

// prompt is the turn's prompt (taskPrompt), with the definition's
// instructions in front of a new task.
func (r *grokRuntime) prompt(req taskRequest) string {
	p := taskPrompt(req)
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
