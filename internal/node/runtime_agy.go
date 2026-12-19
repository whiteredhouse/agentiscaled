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
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/uuid"
	"github.com/whiteredhouse/agentiscaled/internal/runproc"
)

// agyRuntime does tasks with Google's Antigravity CLI (agy) in the agent's
// directory, one headless run per turn. With the owner's configuration it
// runs with their own agy configuration and sign-in; otherwise with the
// agent's own, in its private profile, signed in apart from the owner. It
// runs the unmodified agy binary; the node never reads or stores its
// sign-in.
type agyRuntime struct {
	command string
	// bridge is the agentiscaled executable that serves a run the network
	// (networkBridgeCommand).
	bridge string
	def    *agentDefinition
	// home is the run's HOME with -owner-config=false, which holds the
	// agent's own agy configuration and sign-in (agyHome); "" with the
	// owner's configuration.
	home string
	// dataDir is the node's data directory, which a run with home may not
	// read.
	dataDir string
	// extra goes before the run's own options, and testEnv after the
	// environment of a run with home; tests use them.
	extra   []string
	testEnv []string
}

func (r *agyRuntime) setDefinition(d *agentDefinition) { r.def = d }

// agyOwnerConfigDir is where agy keeps the owner's settings.
func agyOwnerConfigDir() (string, error) {
	home, err := agentHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "antigravity-cli"), nil
}

// maxAgyConfig bounds an agy configuration file that the node reads.
const maxAgyConfig = 1 << 20

// agyNetworkTools are the tools of the network server (newGrant) that a run
// may call without asking: the token is what bounds them.
var agyNetworkTools = []string{"list_agents", "get_agent_card", "send_task", "get_task", "cancel_task"}

// agyFileTokenEnv makes agy keep its sign-in in a file of its configuration
// instead of the system keyring (the macOS Keychain, the Secret Service),
// where every agy of the user finds the same one, whatever its HOME.
const agyFileTokenEnv = "AGY_CLI_FORCE_FILE_TOKEN_STORAGE"

// agyHome is the HOME of an agent's agy without the owner's configuration:
// agy keeps its settings, MCP servers, skills, plugins, conversations and,
// with agyFileTokenEnv, its sign-in under it (.gemini, and the user
// configuration directory it finds there).
func agyHome(profileDir string) (string, error) {
	if profileDir == "" {
		return "", errors.New("the agent has no profile directory for its own agy configuration")
	}
	return filepath.Abs(filepath.Join(profileDir, "home"))
}

// agyEnv is the environment of an agent's agy without the owner's
// configuration: its own HOME, its sign-in kept there, and only the process,
// locale, proxy and CA variables of environ, so that no credential or
// configuration of the owner's (GEMINI_API_KEY, Google Cloud credentials,
// XDG directories, the network token) reaches it.
func agyEnv(environ []string, home string) []string {
	keep := map[string]bool{
		"PATH": true, "USER": true, "LOGNAME": true, "SHELL": true, "TMPDIR": true,
		"LANG": true, "TERM": true, "TZ": true,
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
		"SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "AGY_CA_CERT": true,
		"AGY_CLI_DISABLE_AUTO_UPDATE": true,
	}
	env := []string{"HOME=" + home, agyFileTokenEnv + "=1"}
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if keep[strings.ToUpper(k)] || strings.HasPrefix(k, "LC_") {
			env = append(env, kv)
		}
	}
	return env
}

// agyLoginCommand finds the login subcommand in agy's help. It signs an
// agent in and tells whether it is (agySignedIn); an older agy signs in only
// from its terminal UI.
var agyLoginCommand = regexp.MustCompile(`(?m)^\s+login\s`)

// agySignedIn says whether an agent's agy without the owner's configuration
// is signed in on its own: agy says it is (login --status), and its sign-in
// is in the agent's profile. One that agy found elsewhere, such as the
// owner's in the keyring, is not the agent's. With the owner's
// configuration agy signs in as the owner's own does, which the node leaves
// to agy.
func agySignedIn(command, profileDir string, policy agentPolicy, _ ownerSettings) bool {
	if policy.OwnerConfig {
		return true
	}
	if command == "" {
		command = "agy"
	}
	home, err := agyHome(profileDir)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, command, "login", "--status")
	cmd.Env = agyEnv(os.Environ(), home)
	cmd.Dir = home
	runproc.AsRunUser(cmd)
	if cmd.Run() != nil {
		return false
	}
	// The agents must be able to read it, not only the node.
	tokens, _ := filepath.Glob(filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token*"))
	return slices.ContainsFunc(tokens, agentCanRead)
}

// agyLogin is `agy login`, agy's own sign-in flow, for the agent's own agy
// configuration, whose HOME it creates first; with the owner's
// configuration, the owner's own.
func agyLogin(ctx context.Context, command, profileDir string, policy agentPolicy, _ ownerSettings) (*exec.Cmd, string) {
	if policy.OwnerConfig {
		return exec.CommandContext(ctx, command, "login"), shellQuote(command) + " login"
	}
	home, err := agyHome(profileDir)
	if err == nil {
		err = makeAgentDir(home)
	}
	if err != nil {
		home = filepath.Join(profileDir, "home")
	}
	cmd := exec.CommandContext(ctx, command, "login")
	cmd.Env = agyLoginEnv(os.Environ(), home)
	cmd.Dir = home
	runproc.AsRunUser(cmd)
	return cmd, asAgentCommand("HOME=" + shellQuote(home) + " " + agyFileTokenEnv + "=1 " + shellQuote(command) + " login")
}

// agyLoginEnv is agyEnv with what the sign-in needs to open the owner's
// browser on a Linux desktop: the display, the session bus and the browser
// the owner chose. The X authority file stays the owner's, which the agent's
// HOME would hide. Without a display, agy prints the address to open and
// asks for the code instead.
func agyLoginEnv(environ []string, home string) []string {
	env := agyEnv(environ, home)
	for _, kv := range environ {
		switch k, _, _ := strings.Cut(kv, "="); k {
		case "DISPLAY", "WAYLAND_DISPLAY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "BROWSER", "XAUTHORITY":
			env = append(env, kv)
		}
	}
	if os.Getenv("DISPLAY") != "" && os.Getenv("XAUTHORITY") == "" {
		if owner, err := os.UserHomeDir(); err == nil {
			env = append(env, "XAUTHORITY="+filepath.Join(owner, ".Xauthority"))
		}
	}
	return env
}

func newAgyRuntime(command, profileDir string, policy agentPolicy, _ ownerSettings) (runtime, error) {
	if command == "" {
		command = "agy"
	}
	path, err := exec.LookPath(command)
	if err != nil {
		return nil, fmt.Errorf("the Antigravity CLI %q was not found: %w", command, err)
	}
	// agy has no setting that leaves out only the directory's instructions
	// or skills.
	var off []string
	if !policy.DirInstructions {
		off = append(off, "-dir-instructions=false")
	}
	if !policy.DirSkills {
		off = append(off, "-dir-skills=false")
	}
	if len(off) > 0 {
		return nil, fmt.Errorf("agy cannot leave out the directory's instruction files or skills: run it without %s", strings.Join(off, " and "))
	}
	r := &agyRuntime{command: path}
	if !policy.OwnerConfig {
		if r.home, err = agyHome(profileDir); err != nil {
			return nil, err
		}
		if err := makeAgentDir(r.home); err != nil {
			return nil, err
		}
		r.dataDir = profileDataDir(profileDir)
	}
	probe := func(args ...string) *exec.Cmd {
		cmd := exec.Command(path, args...)
		if r.home != "" {
			cmd.Env, cmd.Dir = agyEnv(os.Environ(), r.home), r.home
		}
		runproc.AsRunUser(cmd)
		return cmd
	}
	out, err := probe("--version").Output()
	if err != nil {
		return nil, fmt.Errorf("%s --version: %w", path, err)
	}
	version := strings.TrimSpace(string(out))
	log.Printf("agy runtime uses %s", version)
	if !policy.OwnerConfig {
		// agy prints its help on stderr.
		help, err := probe("--help").CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("%s --help: %w", path, err)
		}
		if !agyLoginCommand.Match(help) {
			return nil, fmt.Errorf("agy %s has no login command, which -owner-config=false needs to sign the agent in apart from you: update it with\n  %s update", version, path)
		}
		if !agySignedIn(path, profileDir, policy, nil) {
			_, shown := agyLogin(context.Background(), path, profileDir, policy, nil)
			return nil, fmt.Errorf("the agent's agy is not signed in. With -owner-config=false it signs in apart from your own agy, so that a remote request cannot reach your agy settings, skills, plugins or MCP servers%s\n  %s", signInLead(), shown)
		}
	}
	if r.bridge, err = bridgeExecutable(); err != nil {
		return nil, fmt.Errorf("find agentiscaled for the network bridge: %w", err)
	}
	return r, nil
}

func (r *agyRuntime) Describe(card *a2a.AgentCard) {
	card.Description = "An Antigravity (agy) agent on this node that works in its configured directory under local runtime permissions. Send one text message with the task; it answers with the result, or asks a question (input-required) that you answer with a message on the same task."
}

// Run runs agy headless in dir, with the prompt on stdin, so that it is
// not in the process list:
//   - agy runs as the owner's own would: their sign-in, settings,
//     permissions, skills, plugins and MCP servers, and the directory's
//     instruction files and skills. Nothing can prompt for approval: agy
//     denies what would prompt, and the turn fails when that leaves it
//     with no answer.
//   - With a definition (-definition), its instructions come in front of
//     the task, in a <role> block; its model and tools do not apply.
//   - Each task is an agy conversation, kept in the owner's agy data like
//     any other. The run ends with an answer in turnSchema (--json-schema),
//     and the caller's answer to a question resumes the conversation
//     (--conversation).
//   - Its events stream (--output-format stream-json): each step goes to
//     req.Progress as it happens, and the last event is the result.
//   - With req.Network, the run also has the network's other agents as the
//     MCP server agentiscale-network, which it may use without asking.
//     agy takes an MCP server for one run only from an .agents folder it
//     works in, which the agent can read, and the commands it runs get its
//     environment. So the server is the network bridge, started from a
//     folder of the node's outside the agent's directory (--add-dir), and
//     the folder holds only a one-time ticket, which the bridge removes
//     and spends once agy starts it for a bearer of the turn's own: both
//     are revoked when the turn ends. A server of that name in the directory's
//     or the owner's own agy MCP configuration would stand in for the
//     network's and get its approval, so the run does not start then
//     (agyNetworkShadowed).
//     The run's settings (--settings, a file outside that folder, so that
//     they are in no process list) allow its tools. A later --settings
//     replaces an earlier one, so they carry the owner's own permissions
//     too (agyPermissions), in case they replace the settings file's.
func (r *agyRuntime) Run(ctx context.Context, dir string, req taskRequest) (turnResult, error) {
	args := append([]string{}, r.extra...)
	args = append(args, "--output-format", "stream-json",
		"--json-schema", turnSchema,
		// The node bounds the turn's time itself.
		"--print-timeout", "0")
	session := req.Session
	if session != "" {
		if err := uuid.Validate(session); err != nil {
			return turnResult{}, fmt.Errorf("agy conversation %q: %w", session, err)
		}
		args = append(args, "--conversation", session)
	}
	if r.home != "" {
		if err := agyDirRunsNothing(dir); err != nil {
			return turnResult{}, err
		}
	}
	var permissions map[string]any
	if r.home != "" {
		permissions = r.readOnlyPermissions(dir)
	} else if req.Network != nil {
		var err error
		if permissions, err = agyPermissions(); err != nil {
			return turnResult{}, err
		}
	}
	if req.Network != nil {
		if err := agyNetworkShadowed(dir, r.home); err != nil {
			return turnResult{}, err
		}
		allow, _ := permissions["allow"].([]any)
		for _, tool := range agyNetworkTools {
			allow = append(allow, "mcp("+networkServerName+"/"+tool+")")
		}
		permissions["allow"] = allow
	}
	if permissions != nil {
		run := map[string]any{"permissions": permissions}
		if r.home != "" {
			run["allowNonWorkspaceAccess"] = false
		}
		settings, err := json.Marshal(run)
		if err != nil {
			return turnResult{}, err
		}
		network, settingsFile, cleanup, err := r.runDir(req.Network, settings)
		if err != nil {
			return turnResult{}, err
		}
		defer cleanup()
		if network != "" {
			args = append(args, "--add-dir", network)
		}
		args = append(args, "--settings", settingsFile)
	}
	cmd := exec.CommandContext(ctx, r.command, args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(r.prompt(req))
	if r.home != "" {
		cmd.Env = append(agyEnv(os.Environ(), r.home), r.testEnv...)
	} else {
		cmd.Env = withoutEnv(os.Environ(), []string{networkTokenEnv})
	}
	var result []byte
	reported := map[int]bool{}
	stdout := &lineWriter{line: func(line []byte) {
		var ev struct {
			Event          string          `json:"event"`
			ConversationID string          `json:"conversation_id"`
			Result         json.RawMessage `json:"result"`
		}
		if json.Unmarshal(line, &ev) != nil {
			return
		}
		switch ev.Event {
		case "init":
			if session == "" && ev.ConversationID != "" {
				session = ev.ConversationID
			}
		case "result":
			result = bytes.Clone(ev.Result)
			if len(result) == 0 {
				result = bytes.Clone(line)
			}
		default:
			// A step is reported as it starts and again as it ends.
			if step, p := agyProgress(line); p != "" && !reported[step] {
				reported[step] = true
				req.progress(p)
			}
		}
	}}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	runErr := newAgentRun(cmd, runStopGrace).Run()
	stdout.Close()
	// A process the agent left running holds agy's output open past
	// WaitDelay; the result agy gave before it exited still stands.
	if errors.Is(runErr, exec.ErrWaitDelay) && result != nil {
		runErr = nil
	}
	if ctx.Err() != nil {
		return turnResult{}, ctx.Err()
	}
	if result == nil {
		if runErr != nil {
			return turnResult{}, fmt.Errorf("agy: %v: %s", runErr, failureLines(stderr.String(), 3))
		}
		return turnResult{}, errors.New("agy: no result")
	}
	out, err := agyResult(result, session, runErr, stderr.String())
	out.Usage = agyUsage(result)
	return out, err
}

// agyUsage reads the tokens of a run from its result, nil when it has
// none. agy's input_tokens leaves out what it read from the cache, which
// is added in here: in agy's documented two-turn session the result after
// the second turn reports 30,662 input and 30,214 cache reads over a first of 30,384, so
// its fresh input was only 278 tokens. Thinking is a part of output when
// total_tokens is input and output, as in every documented result, and is
// added otherwise. The counts are the process's running total, and each run
// is a process of its own. agy gives no cost.
func agyUsage(result []byte) *turnUsage {
	var res struct {
		Usage *struct {
			Input     int64  `json:"input_tokens"`
			Output    int64  `json:"output_tokens"`
			Thinking  int64  `json:"thinking_tokens"`
			CacheRead int64  `json:"cache_read_tokens"`
			Total     *int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(result, &res) != nil || res.Usage == nil {
		return nil
	}
	u := res.Usage
	out := u.Output
	if u.Total == nil || *u.Total != u.Input+u.Output {
		out += u.Thinking
	}
	return &turnUsage{Input: u.Input + u.CacheRead, Output: out, CacheRead: u.CacheRead, Reasoning: u.Thinking}
}

// agyResult reads the run's result event.
func agyResult(event []byte, session string, runErr error, stderr string) (turnResult, error) {
	var res struct {
		ConversationID string      `json:"conversation_id"`
		Status         string      `json:"status"`
		Response       string      `json:"response"`
		Error          string      `json:"error"`
		FinishedReason string      `json:"finished_reason"`
		Structured     *turnAnswer `json:"structured_output"`
		Denied         []struct {
			Action string `json:"action"`
		} `json:"denied_actions"`
	}
	if err := json.Unmarshal(event, &res); err != nil {
		return turnResult{}, fmt.Errorf("agy: unreadable result: %v", err)
	}
	if session == "" {
		session = res.ConversationID
	}
	if res.Status == "SUCCESS" && runErr != nil {
		return turnResult{}, fmt.Errorf("agy exited with %v after its result: %s", runErr, failureLines(stderr, 3))
	}
	if res.Status != "SUCCESS" {
		status := res.Status
		if !plainName.MatchString(status) {
			status = "an error"
		}
		if plainName.MatchString(res.FinishedReason) && res.FinishedReason != "error" {
			status += " (" + res.FinishedReason + ")"
		}
		detail := res.Error
		if strings.TrimSpace(detail) == "" {
			detail = stderr
		}
		return turnResult{}, fmt.Errorf("agy ended with %s: %s", status, failureLines(detail, 3))
	}
	if res.Structured != nil {
		return res.Structured.result(session)
	}
	if strings.TrimSpace(res.Response) == "" && len(res.Denied) > 0 {
		// agy denies what it cannot ask about and goes on; a turn left
		// with nothing to say was stopped by it. The action kinds are
		// agy's fixed names, such as mcp or command.
		var kinds []string
		for _, d := range res.Denied {
			if plainName.MatchString(d.Action) && !slices.Contains(kinds, d.Action) {
				kinds = append(kinds, d.Action)
			}
		}
		return turnResult{}, fmt.Errorf("the agent stopped at a step that needs an approval nobody can give on this node (%s): allow it in agy's settings (permissions.allow)", strings.Join(kinds, ", "))
	}
	return parseTurn(res.Response, session)
}

// prompt is the turn's prompt (taskPrompt), with the definition's
// instructions in front of a new task.
func (r *agyRuntime) prompt(req taskRequest) string {
	p := taskPrompt(req)
	if req.Session == "" && r.def != nil {
		p = "<role>\n" + r.def.Instructions + "\n</role>\n\n" + p
	}
	return p
}

// runDir makes, in a folder readable only by the owner (in the temporary
// directory, or with home in the agent's profile), the run's settings,
// which are kept out of the process list (settingsFile), and with n the
// folder from which the run starts the network bridge (dir):
// .agents/mcp_config.json naming the bridge, and the file it reads a fresh
// one-time ticket from. The settings are beside dir, out of the run's
// workspace. cleanup revokes the ticket and the bearer it redeemed, and
// removes both.
func (r *agyRuntime) runDir(n *networkAccess, settings []byte) (dir, settingsFile string, cleanup func(), err error) {
	// A run with the agent's own configuration has it in the agent's
	// profile, in the node's data directory, which the run may not read
	// (readOnlyPermissions); agy still starts the bridge from there.
	parent := ""
	if r.home != "" {
		parent = filepath.Dir(r.home)
	}
	revoke := func() {}
	var ticket string
	if n != nil {
		if n.ticket == nil {
			return "", "", nil, errors.New("the network gives agy no ticket")
		}
		if ticket, revoke, err = n.ticket(); err != nil {
			return "", "", nil, fmt.Errorf("mint the network bridge's ticket: %w", err)
		}
	}
	var root string
	if parent == "" || agentUser.Load() != nil {
		// With an agent user the profile is that user's to change, so the
		// folder is in the node's runs directory (runTempDir), which the
		// run's rules deny reading as they deny the temporary directory.
		root, err = runTempDir("agentiscale-agy-")
	} else if err = os.MkdirAll(parent, 0o700); err == nil {
		root, err = os.MkdirTemp(parent, "agentiscale-agy-")
	}
	if err != nil {
		revoke()
		return "", "", nil, err
	}
	cleanup = func() {
		revoke()
		os.RemoveAll(root)
	}
	settingsFile = filepath.Join(root, "settings.json")
	err = os.WriteFile(settingsFile, settings, 0o600)
	if err == nil && n != nil {
		dir = filepath.Join(root, "network")
		ticketFile := filepath.Join(dir, "ticket")
		var config []byte
		config, err = json.Marshal(map[string]any{"mcpServers": map[string]any{networkServerName: map[string]any{
			"command": r.bridge,
			"args":    []string{networkBridgeCommand, "-url", n.URL, "-ticket-file", ticketFile},
		}}})
		if err == nil {
			err = os.MkdirAll(filepath.Join(dir, ".agents"), 0o700)
		}
		if err == nil {
			err = os.WriteFile(ticketFile, []byte(ticket), 0o600)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, ".agents", "mcp_config.json"), config, 0o600)
		}
	}
	if err == nil {
		err = handToAgent(root)
	}
	if err != nil {
		cleanup()
		return "", "", nil, err
	}
	return dir, settingsFile, cleanup, nil
}

// readOnlyPermissions are the permissions of a run without the owner's
// configuration: it reads the agent's directory and changes nothing. These
// rules deny writes and edits, commands and scripts (command covers
// workflows), web pages and the browser, and reads of the node's data
// directory, where the run's own settings and network ticket are too
// (runDir). agy's Auto mode, the default for a personal Google account,
// reads any file outside the workspace without asking, and
// allowNonWorkspaceAccess does not stop it; a deny rule does, and wins over
// any allow, but none can deny all but the workspace. So the rules also deny
// everything beside the path to the agent's directory (agyOutsideDenies).
// agy resolves a path before it matches a rule. agy's web search, which
// Google runs for the model, has no rule.
func (r *agyRuntime) readOnlyPermissions(dir string) map[string]any {
	deny := []any{"write_file(*)", "command(*)", "read_url(*)", "execute_url(*)"}
	reads := agyOutsideDenies(resolvedPath(dir))
	if r.dataDir != "" && !slices.Contains(reads, resolvedPath(r.dataDir)) {
		reads = append(reads, resolvedPath(r.dataDir))
	}
	for _, p := range reads {
		deny = append(deny, "read_file("+p+")")
	}
	return map[string]any{"deny": deny}
}

// resolvedPath is p with its symlinks resolved, or p if it can't be.
func resolvedPath(p string) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return p
}

// agyOutsideDenies are the paths a run in dir (resolved) may not read: each
// entry of each folder above dir that is not itself on the path to dir, as
// they are when the turn starts. An entry that is a symlink is denied with
// its target too, unless the target holds dir or is in it, which a rule
// cannot deny without denying dir.
func agyOutsideDenies(dir string) []string {
	var deny []string
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			deny = append(deny, p)
		}
	}
	for child := dir; ; {
		parent := filepath.Dir(child)
		if parent == child {
			break
		}
		entries, _ := os.ReadDir(parent)
		for _, e := range entries {
			p := filepath.Join(parent, e.Name())
			if p == child {
				continue
			}
			if e.Type()&os.ModeSymlink != 0 {
				target, err := filepath.EvalSymlinks(p)
				if err == nil && (within(dir, target) || within(target, dir)) {
					continue
				}
				if err == nil {
					add(target)
				}
			}
			add(p)
		}
		child = parent
	}
	return deny
}

// agyDirRunsNothing fails when dir configures something that agy would
// start for a run there, whatever its permissions: MCP servers, hooks or
// plugins in its .agents folder (or .agent, _agents, _agent). A run without
// the owner's configuration starts none of the directory's programs.
func agyDirRunsNothing(dir string) error {
	for _, folder := range []string{".agents", ".agent", "_agents", "_agent"} {
		base := filepath.Join(dir, folder)
		for _, name := range []string{"mcp_config.json", "hooks.json", "plugins.json", "plugins.txt", "plugins"} {
			f := filepath.Join(base, name)
			fi, err := os.Stat(f)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("check %s for what agy would run: %w", f, err)
			}
			if empty, err := agyEmptyConfig(f, fi); err != nil {
				return err
			} else if empty {
				continue
			}
			return fmt.Errorf("%s configures what agy would run for every task, which an agent without your configuration (-owner-config=false) does not: remove it, or run the agent with your own agy configuration", f)
		}
	}
	return nil
}

// agyEmptyConfig says whether f, an MCP, hooks or plugins file or folder,
// configures nothing: an empty folder or file, or an MCP configuration that
// names no server.
func agyEmptyConfig(f string, fi os.FileInfo) (bool, error) {
	if fi.IsDir() {
		entries, err := os.ReadDir(f)
		return err == nil && len(entries) == 0, err
	}
	b, err := readAgentFile(f, maxAgyConfig)
	if err != nil {
		return false, err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return true, nil
	}
	if filepath.Base(f) != "mcp_config.json" {
		return false, nil
	}
	var config struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	return json.Unmarshal(b, &config) == nil && len(config.Servers) == 0, nil
}

// agyProgress is the step an event of `agy --output-format stream-json`
// reports, if any, with the step's index: a step_update of a tool, by the
// tool's name.
func agyProgress(event []byte) (step int, line string) {
	var ev struct {
		Event  string `json:"event"`
		Update struct {
			Index    int    `json:"step_index"`
			StepType string `json:"step_type"`
			ToolName string `json:"tool_name"`
			ToolInfo struct {
				Parameters struct {
					Path         string `json:"Path"`
					AbsolutePath string `json:"AbsolutePath"`
					File         string `json:"TargetFile"`
					Command      string `json:"CommandLine"`
					ServerName   string `json:"ServerName"`
					ToolName     string `json:"ToolName"`
				} `json:"parameters"`
			} `json:"tool_info"`
		} `json:"step_update"`
	}
	if json.Unmarshal(event, &ev) != nil || ev.Event != "step_update" || ev.Update.StepType != "tool" {
		return 0, ""
	}
	in := ev.Update.ToolInfo.Parameters
	path := in.Path
	if path == "" {
		path = in.AbsolutePath
	}
	if path == "" {
		path = in.File
	}
	switch name := ev.Update.ToolName; {
	case name == "":
		return 0, ""
	case name == "call_mcp_tool":
		line = "Using a tool"
		if t := strings.Trim(in.ServerName+"."+in.ToolName, "."); plainName.MatchString(t) {
			line = "Using " + t
		}
	case name == "run_command":
		line = "Running a command"
		if in.Command != "" {
			line = commandStep(in.Command)
		}
	case strings.Contains(name, "fetch") || strings.Contains(name, "url") || strings.Contains(name, "browser"):
		line = "Fetching a page"
	case strings.Contains(name, "search") || strings.Contains(name, "grep") || strings.Contains(name, "find") || strings.HasPrefix(name, "list"):
		line = "Searching"
	case strings.HasPrefix(name, "read") || strings.HasPrefix(name, "view"):
		// agy reads an MCP tool's schema from its own cache before it
		// calls it; the call is the step.
		if strings.Contains(filepath.ToSlash(path), "/.gemini/antigravity-cli/mcp/") {
			return 0, ""
		}
		line = "Reading " + fileName(path)
	case strings.HasPrefix(name, "write") || strings.HasPrefix(name, "edit") || strings.Contains(name, "replace") || strings.HasPrefix(name, "sed"):
		line = "Editing " + fileName(path)
	default:
		line = "Using a tool"
		if plainName.MatchString(name) {
			line = "Using " + name
		}
	}
	return ev.Update.Index, progressLine(line)
}

// agyPermissions is the permissions block of the owner's agy settings, if
// any, for a run's settings to carry over.
func agyPermissions() (map[string]any, error) {
	dir, err := agyOwnerConfigDir()
	if err != nil {
		return nil, err
	}
	file := filepath.Join(dir, "settings.json")
	b, err := readAgentFile(file, maxAgyConfig)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read agy's settings to keep their permissions for the run: %w", err)
	}
	var settings struct {
		Permissions map[string]any `json:"permissions"`
	}
	if err := json.Unmarshal(b, &settings); err != nil {
		return nil, fmt.Errorf("read agy's settings to keep their permissions for the run: %s: %v", file, err)
	}
	if settings.Permissions == nil {
		settings.Permissions = map[string]any{}
	}
	return settings.Permissions, nil
}

// agyNetworkShadowed fails when the agent's directory or the agy
// configuration of the run (the owner's, or with home the agent's own) has an
// MCP server of the network server's name, which agy could start in the
// place of the network's, with its tools allowed. A file it cannot read or
// parse fails too: agy may read what this check cannot.
func agyNetworkShadowed(dir, home string) error {
	files := []string{filepath.Join(dir, ".agents", "mcp_config.json")}
	if home == "" {
		var err error
		if home, err = agentHomeDir(); err != nil {
			return fmt.Errorf("find agy's MCP configuration to check for a server named %s: %w", networkServerName, err)
		}
	}
	files = append(files, filepath.Join(home, ".gemini", "config", "mcp_config.json"))
	for _, f := range files {
		b, err := readAgentFile(f, maxAgyConfig)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read %s to check for a server named %s: %w", f, networkServerName, err)
		}
		if len(bytes.TrimSpace(b)) == 0 {
			continue
		}
		var config struct {
			Servers map[string]json.RawMessage `json:"mcpServers"`
		}
		if err := json.Unmarshal(b, &config); err != nil {
			return fmt.Errorf("%s is not valid JSON, so the run cannot check it for a server named %s: %v", f, networkServerName, err)
		}
		if _, ok := config.Servers[networkServerName]; ok {
			return fmt.Errorf("%s has an MCP server named %s, which would take the place of the network's: rename it", f, networkServerName)
		}
	}
	return nil
}
