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
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
)

// opencodeRuntime does tasks with the OpenCode CLI (opencode) in the
// agent's directory, one non-interactive run (opencode run) per turn, with
// the owner's own opencode configuration and sign-in. It runs the
// unmodified opencode binary; the node never reads or stores its sign-in.
type opencodeRuntime struct {
	command string
	// standalone says opencode runs its server in the run's process
	// (--standalone, opencode 2) rather than through the owner's background
	// service, which has its own environment and so none of the run's
	// configuration. opencode 1 always does.
	standalone bool
	// bridge is the agentiscaled executable that serves a run the network
	// (networkBridgeCommand).
	bridge string
	def    *agentDefinition
	// extra goes before the run's own options; tests use it.
	extra []string
	// managed is the machine's managed configuration, directories and
	// macOS managed preferences, which opencode reads after the run's;
	// tests point it elsewhere.
	managed []string
}

func (r *opencodeRuntime) setDefinition(d *agentDefinition) { r.def = d }

// opencodeOwnerConfigDir is where opencode keeps the owner's settings: in
// XDG_CONFIG_HOME, else ~/.config, on macOS too.
func opencodeOwnerConfigDir() (string, error) {
	if dir := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "opencode"), nil
	}
	return ownerSettings(nil).configDir("", filepath.Join(".config", "opencode"))
}

// opencodeManagedConfig is where opencode reads the machine's managed
// configuration, which comes after any other: a directory of configuration
// files, and on macOS the ai.opencode.managed preferences an MDM profile
// installs, for the user or the machine.
func opencodeManagedConfig() []string {
	managed := []string{"/etc/opencode", "/Library/Application Support/opencode"}
	name := "user"
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	return append(managed,
		filepath.Join("/Library/Managed Preferences", name, "ai.opencode.managed.plist"),
		filepath.Join("/Library/Managed Preferences", "ai.opencode.managed.plist"))
}

// opencodeVersion reads the major version from `opencode --version`.
var opencodeVersion = regexp.MustCompile(`(?:^|[^0-9.])(\d+)\.\d+\.\d+`)

func newOpencodeRuntime(command, _ string, policy agentPolicy, _ ownerSettings) (runtime, error) {
	if command == "" {
		command = "opencode"
	}
	path, err := exec.LookPath(command)
	if err != nil {
		return nil, fmt.Errorf("the OpenCode CLI %q was not found: %w", command, err)
	}
	// opencode has no configuration home that leaves the owner's sign-in
	// out, and no setting that leaves out only the directory's instruction
	// files or skills.
	if !policy.OwnerConfig {
		return nil, errors.New("opencode has no configuration of its own for an agent: run it with your own opencode configuration (without -owner-config=false)")
	}
	var off []string
	if !policy.DirInstructions {
		off = append(off, "-dir-instructions=false")
	}
	if !policy.DirSkills {
		off = append(off, "-dir-skills=false")
	}
	if len(off) > 0 {
		return nil, fmt.Errorf("opencode cannot leave out the directory's instruction files or skills: run it without %s", strings.Join(off, " and "))
	}
	out, err := exec.Command(path, "--version").Output()
	if err != nil {
		return nil, fmt.Errorf("%s --version: %w", path, err)
	}
	version := strings.TrimSpace(string(out))
	m := opencodeVersion.FindStringSubmatch(version)
	if m == nil {
		return nil, fmt.Errorf("%s --version: no version in %q", path, progressLine(version))
	}
	major, _ := strconv.Atoi(m[1])
	log.Printf("opencode runtime uses opencode %s", progressLine(version))
	bridge, err := bridgeExecutable()
	if err != nil {
		return nil, fmt.Errorf("find agentiscaled for the network bridge: %w", err)
	}
	return &opencodeRuntime{command: path, standalone: major >= 2, bridge: bridge, managed: opencodeManagedConfig()}, nil
}

func (r *opencodeRuntime) Describe(card *a2a.AgentCard) {
	card.Description = "An OpenCode agent on this node that works in its configured directory under local runtime permissions. Send one text message with the task; it answers with the result, or asks a question (input-required) that you answer with a message on the same task."
}

// opencodeSession is an opencode session ID.
var opencodeSession = regexp.MustCompile(`^ses_[A-Za-z0-9_]{1,128}$`)

// Run runs `opencode run` in dir, with the prompt on stdin, so that it is
// not in the process list:
//   - opencode runs as the owner's own would: their sign-in, settings,
//     agents, permissions, plugins and MCP servers, and the directory's
//     instruction files, configuration and skills. Nothing can prompt for
//     approval: opencode rejects what would prompt and carries on, and the
//     turn fails when that leaves it with no answer.
//   - With a definition (-definition), its instructions come in front of
//     the task, in a <role> block; an OpenCode agent file's model applies
//     (-m), its tools and permissions do not.
//   - Each task is an opencode session, kept in the owner's opencode data
//     like any other. The prompt asks for an answer in turnSchema, and the
//     caller's answer to a question continues the session (-s).
//   - Its events stream (--format json): each tool call goes to
//     req.Progress as it ends, and the text of the run's last message is
//     the answer.
//   - With req.Network, the run also has the network's other agents as the
//     MCP server agentiscale-network. opencode takes configuration for one
//     run from OPENCODE_CONFIG_CONTENT. The variable is in the environment
//     of the commands opencode runs, so it names only the network bridge
//     and a file outside the agent's directory holding a one-time ticket,
//     which the bridge removes and spends once opencode starts it for a
//     bearer of the turn's own: both are revoked when the turn ends.
//     opencode merges a server's entries field by field, so one of that
//     name in the owner's, the directory's or the machine's managed
//     configuration would keep its own settings, such as a timeout, or
//     take the network's place: such a server stops the run
//     (opencodeNetworkShadowed).
//   - opencode 1 takes its project from PWD before its working directory,
//     so the run's environment has the agent's directory as PWD.
func (r *opencodeRuntime) Run(ctx context.Context, dir string, req taskRequest) (turnResult, error) {
	args := append([]string{}, r.extra...)
	args = append(args, "run", "--format", "json")
	if r.standalone {
		args = append(args, "--standalone")
	}
	session := req.Session
	if session != "" {
		if !opencodeSession.MatchString(session) {
			return turnResult{}, fmt.Errorf("opencode session %q is not a session ID", session)
		}
		args = append(args, "-s", session)
	}
	if model := r.def.modelOn("opencode"); model != "" {
		args = append(args, "-m", model)
	}
	cmd := exec.CommandContext(ctx, r.command, args...)
	cmd.Dir = dir
	env := opencodeEnv(cmd)
	if req.Network != nil {
		if err := opencodeNetworkShadowed(opencodeConfigFiles(dir, r.managed)); err != nil {
			return turnResult{}, err
		}
		config, cleanup, err := r.networkConfig(req.Network)
		if err != nil {
			return turnResult{}, err
		}
		defer cleanup()
		env = append(env, "OPENCODE_CONFIG_CONTENT="+config)
	}
	cmd.Env = env
	cmd.Stdin = strings.NewReader(r.prompt(req))
	var events opencodeEvents
	stdout := &lineWriter{line: func(line []byte) {
		if p := events.read(line); p != "" {
			req.progress(p)
		}
	}}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	// opencode starts its server and MCP servers; end the whole process
	// group with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	runErr := cmd.Run()
	stdout.Close()
	if ctx.Err() != nil {
		return turnResult{}, ctx.Err()
	}
	if session == "" {
		session = events.session
	}
	answer := events.answer()
	// A process the agent left running holds opencode's output open past
	// WaitDelay; the answer opencode gave before it exited still stands.
	if errors.Is(runErr, exec.ErrWaitDelay) && answer != "" && events.failure == "" {
		runErr = nil
	}
	if events.failure != "" {
		return turnResult{}, fmt.Errorf("opencode: %s", events.failure)
	}
	if runErr != nil {
		return turnResult{}, fmt.Errorf("opencode run: %v: %s", runErr, failureLines(opencodeStderr(stderr.String()), 3))
	}
	if strings.TrimSpace(answer) == "" {
		if kinds := opencodeRejected(stderr.String()); len(kinds) > 0 {
			return turnResult{}, fmt.Errorf("the agent stopped at a step that needs an approval nobody can give on this node (%s): allow it in opencode's permission settings", strings.Join(kinds, ", "))
		}
	}
	return parseTurn(answer, session)
}

// opencodeEnv is the environment of cmd's run, without the node's network
// token and opencode configuration, and with cmd.Dir as PWD (Environ),
// which opencode 1 takes its project from before its working directory.
func opencodeEnv(cmd *exec.Cmd) []string {
	return withoutEnv(cmd.Environ(), []string{networkTokenEnv, "OPENCODE_CONFIG_CONTENT"})
}

// prompt is the turn's prompt (taskPrompt), with the definition's
// instructions in front of a new task.
func (r *opencodeRuntime) prompt(req taskRequest) string {
	p := taskPrompt(req)
	if req.Session == "" && r.def != nil {
		p = "<role>\n" + r.def.Instructions + "\n</role>\n\n" + p
	}
	return p
}

// networkConfig is the run's opencode configuration (OPENCODE_CONFIG_CONTENT)
// that names the network bridge as the MCP server agentiscale-network, with
// a fresh one-time ticket in a file of a folder readable only by the owner,
// outside the agent's directory. cleanup revokes the ticket and the bearer
// it redeemed, and removes the folder. The configuration has opencode 1's
// form, which opencode 2 also reads.
func (r *opencodeRuntime) networkConfig(n *networkAccess) (config string, cleanup func(), err error) {
	if n.ticket == nil {
		return "", nil, errors.New("the network gives opencode no ticket")
	}
	ticket, revoke, err := n.ticket()
	if err != nil {
		return "", nil, fmt.Errorf("mint the network bridge's ticket: %w", err)
	}
	root, err := os.MkdirTemp("", "agentiscale-opencode-")
	if err != nil {
		revoke()
		return "", nil, err
	}
	cleanup = func() {
		revoke()
		os.RemoveAll(root)
	}
	ticketFile := filepath.Join(root, "ticket")
	b, err := json.Marshal(map[string]any{"mcp": map[string]any{networkServerName: map[string]any{
		"type":    "local",
		"command": []string{r.bridge, networkBridgeCommand, "-url", n.URL, "-ticket-file", ticketFile},
		"enabled": true,
	}}})
	if err == nil {
		err = os.WriteFile(ticketFile, []byte(ticket), 0o600)
	}
	if err != nil {
		cleanup()
		return "", nil, err
	}
	return string(b), cleanup, nil
}

// opencodeConfigNames are the configuration files opencode reads in a
// configuration directory.
var opencodeConfigNames = []string{"opencode.json", "opencode.jsonc", "config.json"}

// opencodeConfigFiles are the files from which opencode can take an MCP
// server for a run in dir besides the run's own: the owner's (the
// configuration directory, OPENCODE_CONFIG, OPENCODE_CONFIG_DIR), the
// project's in dir and every directory above it, and managed, the machine's.
// A managed path that names no configuration file is a directory of them.
func opencodeConfigFiles(dir string, managed []string) []string {
	var files []string
	inDir := func(d string) {
		for _, n := range opencodeConfigNames {
			files = append(files, filepath.Join(d, n))
		}
	}
	if d, err := opencodeOwnerConfigDir(); err == nil {
		inDir(d)
	}
	if f := os.Getenv("OPENCODE_CONFIG"); f != "" {
		files = append(files, f)
	}
	if d := os.Getenv("OPENCODE_CONFIG_DIR"); d != "" {
		inDir(d)
	}
	for d := dir; ; d = filepath.Dir(d) {
		inDir(d)
		inDir(filepath.Join(d, ".opencode"))
		if filepath.Dir(d) == d {
			break
		}
	}
	for _, m := range managed {
		if filepath.Ext(m) == ".plist" {
			files = append(files, m)
		} else {
			inDir(m)
		}
	}
	return files
}

// opencodeNetworkShadowed fails when one of files names the network
// server, which opencode would merge with the network's, so that its own
// settings stay or it takes the network's place. A file it cannot read
// fails too: opencode may read what this check cannot. It looks for the
// name in the bytes, so a binary property list of managed preferences,
// which keeps an ASCII key as it is, is checked as it stands; a mention of
// the name anywhere in a file counts.
func opencodeNetworkShadowed(files []string) error {
	for _, f := range files {
		b, err := os.ReadFile(f)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read %s to check for a server named %s: %w", f, networkServerName, err)
		}
		if bytes.Contains(b, []byte(networkServerName)) {
			return fmt.Errorf("%s names %s, which opencode would merge with the network's MCP server: rename it", f, networkServerName)
		}
	}
	return nil
}

// opencodeEvents reads the events of `opencode run --format json`, which
// opencode 1 and 2 write alike: one JSON object a line, each with the
// session's ID.
type opencodeEvents struct {
	session string
	// texts holds each text part's text by its ID, and last the message
	// that ended last with text: its text is the answer.
	texts   map[string]string
	order   map[string][]string
	last    string
	failure string
}

// read takes one line of the run's output and returns the step it
// reports, if any.
func (e *opencodeEvents) read(line []byte) string {
	var ev struct {
		Type      string          `json:"type"`
		SessionID string          `json:"sessionID"`
		Part      json.RawMessage `json:"part"`
		Error     json.RawMessage `json:"error"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return ""
	}
	if e.session == "" && opencodeSession.MatchString(ev.SessionID) {
		e.session = ev.SessionID
	}
	switch ev.Type {
	case "text":
		var p struct {
			ID        string `json:"id"`
			MessageID string `json:"messageID"`
			Text      string `json:"text"`
		}
		if json.Unmarshal(ev.Part, &p) != nil || p.ID == "" {
			return ""
		}
		if e.texts == nil {
			e.texts, e.order = map[string]string{}, map[string][]string{}
		}
		prev, seen := e.texts[p.ID]
		switch {
		case !seen:
			e.texts[p.ID] = p.Text
			e.order[p.MessageID] = append(e.order[p.MessageID], p.ID)
		case strings.HasPrefix(p.Text, prev):
			// opencode 1 writes a part's whole text.
			e.texts[p.ID] = p.Text
		default:
			// opencode 2 writes what a part's text adds.
			e.texts[p.ID] = prev + p.Text
		}
		e.last = p.MessageID
	case "error":
		e.failure = opencodeError(ev.Error)
	case "tool_use":
		return opencodeProgress(ev.Part)
	}
	return ""
}

// answer is the text of the message that ended last with text.
func (e *opencodeEvents) answer() string {
	var b strings.Builder
	for _, id := range e.order[e.last] {
		b.WriteString(e.texts[id])
	}
	return b.String()
}

// opencodeError is the message of an error event, on one line: opencode 2
// writes {type, message}, opencode 1 {name, data: {message}}.
func opencodeError(raw json.RawMessage) string {
	var err struct {
		Type    string `json:"type"`
		Name    string `json:"name"`
		Message string `json:"message"`
		Data    struct {
			Message string `json:"message"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &err) != nil {
		return "an error"
	}
	for _, m := range []string{err.Message, err.Data.Message, err.Name, err.Type} {
		if strings.TrimSpace(m) != "" {
			return progressLine(m)
		}
	}
	return "an error"
}

// opencodeProgress is the step a finished tool call reports, by the tool's
// name: opencode 1 and 2 name their built-in tools differently, and an MCP
// server's tool is server_tool.
func opencodeProgress(part json.RawMessage) string {
	var p struct {
		Tool  string `json:"tool"`
		State struct {
			Input struct {
				Path     string `json:"path"`
				FilePath string `json:"filePath"`
				Command  string `json:"command"`
			} `json:"input"`
		} `json:"state"`
	}
	if json.Unmarshal(part, &p) != nil || p.Tool == "" {
		return ""
	}
	in := p.State.Input
	path := in.Path
	if path == "" {
		path = in.FilePath
	}
	var line string
	switch name := p.Tool; name {
	case "read":
		line = "Reading " + fileName(path)
	case "edit", "write", "multiedit":
		line = "Editing " + fileName(path)
	case "patch", "apply_patch":
		line = "Editing files"
	case "bash", "shell":
		line = "Running a command"
		if in.Command != "" {
			line = commandStep(in.Command)
		}
	case "grep", "glob", "list", "codesearch", "session_search":
		line = "Searching"
	case "webfetch", "websearch":
		line = "Fetching a page"
	case "todowrite", "todoread", "todo":
		return ""
	default:
		line = "Using a tool"
		if plainName.MatchString(name) {
			line = "Using " + name
		}
	}
	return progressLine(line)
}

// opencodePermission is the line opencode writes to stderr when it rejects
// a permission request nobody can answer: the action's name, then what it
// was for, which is not shown.
var opencodePermission = regexp.MustCompile(`permission requested: ([A-Za-z0-9._-]+) \(`)

// opencodeRejected lists the actions opencode rejected for want of an
// approval, each once, in order.
func opencodeRejected(stderr string) []string {
	var kinds []string
	for _, m := range opencodePermission.FindAllStringSubmatch(stderr, -1) {
		if plainName.MatchString(m[1]) && !slices.Contains(kinds, m[1]) {
			kinds = append(kinds, m[1])
		}
	}
	return kinds
}

// ansiEscape is a terminal colour sequence, which opencode writes to
// stderr.
var ansiEscape = regexp.MustCompile("\x1b\\[[0-9;]*m")

// opencodeStderr is stderr without terminal colours and without the
// lines of the permissions opencode rejected, which name what they were
// for.
func opencodeStderr(s string) string {
	s = ansiEscape.ReplaceAllString(s, "")
	lines := strings.Split(s, "\n")
	lines = slices.DeleteFunc(lines, func(l string) bool { return opencodePermission.MatchString(l) })
	return strings.Join(lines, "\n")
}
