package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/uuid"
)

// claudeRuntime does tasks with the Claude Code CLI in the agent's
// directory, one non-interactive run (`claude -p`) per task, under the
// selected local runtime configuration. It runs the unmodified Claude Code
// binary, signed in through Claude Code's own login; the node never reads
// or stores that sign-in, except an os agent's, which it keeps out of the
// agent's runs (claude_relay.go).
type claudeRuntime struct {
	command string
	// config is the run's CLAUDE_CONFIG_DIR: empty with
	// policy.OwnerConfig, where Claude Code finds the owner's own as usual,
	// else the agent's own in the node's data directory, which holds its
	// own sign-in and none of the owner's skills, plugins or settings.
	config string
	// env is the agent's own configuration of Claude Code (its
	// CLAUDE_CONFIG_DIR) for its runs with policy.OwnerConfig, and
	// ownerConfig the directory it names, whatever the node's environment
	// has.
	env         ownerSettings
	ownerConfig string
	policy      agentPolicy
	// def, when set, is the agent's definition (-definition).
	def *agentDefinition
	// model, when set, is the model the owner chose (-model), which wins
	// over the definition's.
	model string
	// noPermissionPrompts is set for a Claude Code without
	// --permission-prompts, whose print mode denies what would prompt
	// without being told.
	noPermissionPrompts bool
	// extra goes before the prompt; tests use it.
	extra []string
}

func (r *claudeRuntime) setDefinition(d *agentDefinition) { r.def = d }
func (r *claudeRuntime) setModel(m string)                { r.model = m }

// claudeEnvCredentials are the variables Claude Code takes a credential
// from before its sign-in. Only the owner's configuration may use them.
var claudeEnvCredentials = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"}

// claudeOwnerEnv names the variable that locates the owner's Claude Code
// configuration (runtimeSpec.ownerEnv).
var claudeOwnerEnv = []string{"CLAUDE_CONFIG_DIR"}

func newClaudeRuntime(command, profileDir string, policy agentPolicy, env ownerSettings) (runtime, error) {
	if command == "" {
		command = "claude"
	}
	path, err := exec.LookPath(command)
	if err != nil {
		return nil, fmt.Errorf("the Claude Code CLI %q was not found: %w", command, err)
	}
	out, err := probe(env, policy, path, "--version")
	if err != nil {
		return nil, fmt.Errorf("%s --version: %w", path, err)
	}
	version := strings.TrimSpace(string(out))
	log.Printf("claude runtime uses %s", version)
	help, err := probe(env, policy, path, "--help")
	if err != nil {
		return nil, fmt.Errorf("%s --help: %w", path, err)
	}
	// The isolated configuration depends on --restricted; no run goes
	// without it.
	if !policy.OwnerConfig && !bytes.Contains(help, []byte("--restricted")) {
		return nil, fmt.Errorf("Claude Code %s has no --restricted, which -owner-config=false needs: update it with\n  %s update", version, path)
	}
	noPrompts := !bytes.Contains(help, []byte("--permission-prompts"))
	if noPrompts {
		log.Printf("claude runtime: %s has no --permission-prompts; its print mode denies what would prompt", version)
	}
	config, err := claudeConfigDir(profileDir, policy)
	if err != nil {
		return nil, err
	}
	if policy.OwnerConfig {
		if !claudeSignedIn(path, profileDir, policy, env) && !claudeEnvSignedIn(policy) {
			return nil, fmt.Errorf("your Claude Code is not signed in: run\n  %s%s auth login", env.shown(), path)
		}
	} else {
		if err := os.MkdirAll(config, 0o700); err != nil {
			return nil, err
		}
		if t := levelToken(policy); t != nil && !claudeSignedIn(path, profileDir, policy, env) {
			return nil, fmt.Errorf("the agent's Claude Code is not signed in. At -isolation %s it signs in with an API key or a long-lived token of its own, which the node keeps: save the key, or the token this prints\n  %s %s\nreadable only by you, as\n  %s", policy.checks.level, shellQuote(path), strings.Join(t.command, " "), shellQuote(tokenPath(profileDir, t)))
		}
		if !claudeSignedIn(path, profileDir, policy, env) {
			return nil, fmt.Errorf("the agent's Claude Code is not signed in. With -agent-owner-config=false it signs in apart from your own Claude Code, so that a remote request cannot reach your Claude Code skills, plugins or settings: run\n  CLAUDE_CONFIG_DIR=%s %s auth login", shellQuote(config), shellQuote(path))
		}
	}
	r := &claudeRuntime{command: path, config: config, policy: policy, noPermissionPrompts: noPrompts}
	if policy.OwnerConfig {
		r.env = env
		r.ownerConfig, _ = env.configDir("CLAUDE_CONFIG_DIR", ".claude")
	}
	return r, nil
}

// claudeConfigDir is the run's CLAUDE_CONFIG_DIR: empty with
// policy.OwnerConfig, so the owner's applies as Claude Code finds it, else
// the service profile.
func claudeConfigDir(profileDir string, policy agentPolicy) (string, error) {
	if policy.OwnerConfig {
		return "", nil
	}
	return filepath.Abs(profileDir)
}

// claudeOwnerConfigDir is the CLAUDE_CONFIG_DIR of this process's
// environment.
func claudeOwnerConfigDir() (string, error) {
	return ownerSettings(nil).configDir("CLAUDE_CONFIG_DIR", ".claude")
}

// claudeSignedIn asks Claude Code whether it is signed in, in a way the
// background service also sees: without a credential from this shell's
// environment.
func claudeSignedIn(command, profileDir string, policy agentPolicy, env ownerSettings) bool {
	if command == "" {
		command = "claude"
	}
	config, err := claudeConfigDir(profileDir, policy)
	if err != nil {
		return false
	}
	if t := levelToken(policy); t != nil {
		if _, err := readToken(profileDir, t); err != nil {
			return false
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, command, "auth", "status", "--json")
	if policy.OwnerConfig {
		cmd.Env = env.environ(withoutEnv(os.Environ(), claudeEnvCredentials))
	} else {
		cmd.Env = claudeEnv(os.Environ(), config)
	}
	output, done, err := sandboxedProbe(ctx, policy, cmd)
	if err != nil {
		log.Printf("check the Claude Code sign-in: %v", err)
		return false
	}
	defer done()
	// It may exit non-zero when signed out; the answer is in its output.
	out, _ := output()
	var status struct {
		LoggedIn bool `json:"loggedIn"`
	}
	return json.Unmarshal(out, &status) == nil && status.LoggedIn
}

// claudeEnvSignedIn says whether the owner's Claude Code has a sign-in
// credential in the environment. It counts only with the owner's configuration.
func claudeEnvSignedIn(policy agentPolicy) bool {
	if !policy.OwnerConfig {
		return false
	}
	for _, name := range claudeEnvCredentials {
		if os.Getenv(name) != "" {
			return true
		}
	}
	return false
}

// claudeLogin is `claude auth login`, Claude Code's own sign-in flow: the
// owner's own with policy.OwnerConfig, else for the agent's own
// CLAUDE_CONFIG_DIR, which it creates first. At os and vm it is instead
// `claude setup-token`, which prints a long-lived token for it. Where the
// agent's folder can't be made, the error says so and nothing runs.
func claudeLogin(ctx context.Context, command, profileDir string, policy agentPolicy, env ownerSettings) (*exec.Cmd, string, error) {
	if policy.OwnerConfig {
		cmd := exec.CommandContext(ctx, command, "auth", "login")
		cmd.Env = env.environ(os.Environ())
		return cmd, env.shown() + shellQuote(command) + " auth login", nil
	}
	config, err := claudeConfigDir(profileDir, policy)
	if err != nil {
		return nil, "", err
	}
	if err := os.MkdirAll(config, 0o700); err != nil {
		return nil, "", fmt.Errorf("the folder for the agent's Claude Code sign-in: %w", err)
	}
	env2 := append(withoutEnv(os.Environ(), append([]string{"CLAUDE_CONFIG_DIR"}, claudeEnvCredentials...)), "CLAUDE_CONFIG_DIR="+config)
	// An agent at os or vm signs in with a token, which the owner gives the node
	// once the command has printed it (wizard.signIn).
	if t := levelToken(policy); t != nil {
		cmd := exec.CommandContext(ctx, command, t.command...)
		cmd.Env = env2
		return cmd, shellQuote(command) + " " + strings.Join(t.command, " "), nil
	}
	cmd := exec.CommandContext(ctx, command, "auth", "login")
	cmd.Env = env2
	return cmd, "CLAUDE_CONFIG_DIR=" + shellQuote(config) + " " + shellQuote(command) + " auth login", nil
}

// Skills lists the skills Claude Code loads from the directory: those in
// .claude/skills of dir and of each directory above it up to its
// repository's root, or every one outside a repository, short of the home
// directory and the root (upToRepository). Claude Code names a skill by its
// folder and does not look in its subfolders. Your own skills and plugins'
// are not the directory's and are not listed, nor is a skill linked from
// outside those directories, or one the settings' skillOverrides hide. A run
// that cannot use skills lists none: a restricted one (-owner-config=false)
// loads none, and a definition may leave out the Skill tool.
func (r *claudeRuntime) Skills(dir string) []a2a.AgentSkill {
	if !r.policy.DirSkills || !r.policy.OwnerConfig || !claudeCanUseSkills(r.def) {
		return nil
	}
	dirs := upToRepository(dir, true)
	if len(dirs) == 0 {
		// The home directory, or one holding it: none of its skills are
		// the directory's.
		return nil
	}
	var roots []string
	for _, d := range dirs {
		roots = append(roots, filepath.Join(d, ".claude", "skills"))
	}
	overrides := claudeSkillOverrides(r.ownerConfig, dir)
	return skillScan{
		roots:           roots,
		scope:           dirs[len(dirs)-1],
		naming:          namedByFolder,
		personOnlyField: true,
		tag:             "claude",
		visibility: func(name, _ string) skillVisibility {
			switch overrides[name] {
			case "off", "user-invocable-only":
				return skillHidden
			case "name-only":
				return skillNameOnly
			}
			return skillShown
		},
	}.list()
}

// claudeManagedSettings is where Claude Code reads the machine's managed
// settings.
func claudeManagedSettings() string {
	if goruntime.GOOS == "darwin" {
		return "/Library/Application Support/ClaudeCode/managed-settings.json"
	}
	return "/etc/claude-code/managed-settings.json"
}

// claudeSkillOverrides is the skillOverrides that a run in dir with the
// owner's configuration takes from its settings, each skill's from the
// settings that win: the owner's, the project's (.claude/settings.json in
// dir, the only one Claude Code reads), the local ones and the managed ones.
func claudeSkillOverrides(ownerConfig, dir string) map[string]string {
	var files []string
	if ownerConfig != "" {
		files = append(files, filepath.Join(ownerConfig, "settings.json"))
	}
	files = append(files,
		filepath.Join(dir, ".claude", "settings.json"),
		filepath.Join(dir, ".claude", "settings.local.json"),
		claudeManagedSettings())
	overrides := map[string]string{}
	for _, f := range files {
		b, ok := readRegularFile(f, maxSettingsSize)
		if !ok {
			continue
		}
		var settings struct {
			SkillOverrides map[string]string `json:"skillOverrides"`
		}
		if json.Unmarshal(b, &settings) != nil {
			continue
		}
		for name, v := range settings.SkillOverrides {
			overrides[name] = v
		}
	}
	return overrides
}

// claudeSkillTool is Claude Code's tool that runs a skill.
const claudeSkillTool = "Skill"

// claudeCanUseSkills says whether a run with the owner's configuration and
// definition d may use the Skill tool.
func claudeCanUseSkills(d *agentDefinition) bool {
	if d == nil || d.WrittenFor != "claude" {
		return true
	}
	if slices.Contains(d.DisallowedTools, claudeSkillTool) {
		return false
	}
	tools, ok := claudeTools(d, nil)
	return !ok || slices.Contains(strings.Split(tools, ","), claudeSkillTool)
}

func (r *claudeRuntime) Describe(card *a2a.AgentCard) {
	card.Description = "A Claude Code agent on this node that works in its configured directory under local runtime permissions. Send one text message with the task; it answers with the result, or asks a question (input-required) that you answer with a message on the same task."
}

// Run runs `claude -p` in dir:
//   - With the owner's configuration (agentPolicy.OwnerConfig, the
//     default), Claude Code runs as the owner's own would: their sign-in,
//     settings, permissions, skills, plugins and MCP servers. Nothing can
//     prompt for approval: what would prompt is denied.
//   - Otherwise CLAUDE_CONFIG_DIR is the agent's own and the run is
//     restricted (--restricted): no user, project or local settings, no MCP
//     servers, and only the read-only file tools, confined to the agent's
//     directory. Its environment excludes Claude's sign-in variables (claudeEnv);
//     in the node's sandbox it has the run's placeholder in one of them.
//   - With a definition (-definition), its instructions are added to the
//     system prompt; a Claude Code agent file's tools only narrow the run's
//     built-in tools, and its model and disallowed tools apply.
//   - The directory's CLAUDE.md files load unless the owner's policy turns
//     them off, and its skills unless the policy turns them off, which turns
//     off every skill and command of the run, since Claude Code cannot turn
//     off only the directory's.
//   - Each task is a Claude Code session, kept in the run's configuration
//     like any other, whose id the node chooses (--session-id). The run
//     ends with an answer in turnSchema, and the caller's answer to a
//     question resumes the session (--resume).
//   - Its events stream (--output-format stream-json): each step it takes
//     goes to req.Progress as it happens, and the last event is the
//     result.
//   - With req.Network, the run also has the network's other agents as the
//     MCP server agentiscale-network, with the turn's token, and may use
//     its tools without asking. A restricted run has no other MCP server.
func (r *claudeRuntime) Run(ctx context.Context, dir string, req taskRequest) (turnResult, error) {
	args := []string{"-p",
		"--output-format", "stream-json", "--verbose",
		"--json-schema", turnSchema}
	session := req.Session
	if session == "" {
		session = uuid.NewString()
		args = append(args, "--session-id", session)
	} else {
		if err := uuid.Validate(session); err != nil {
			return turnResult{}, fmt.Errorf("claude session %q: %w", session, err)
		}
		args = append(args, "--resume", session)
	}
	if !r.noPermissionPrompts {
		args = append(args, "--permission-prompts", "none")
	}
	var allowed []string
	if !r.policy.OwnerConfig {
		allowed = []string{"Read", "Grep", "Glob"}
		args = append(args,
			"--restricted",
			"--strict-mcp-config",
			"--permission-mode", "dontAsk")
	}
	if tools, ok := claudeTools(r.def, allowed); ok {
		args = append(args, "--tools", tools)
	}
	if req.Network != nil || req.GitHub != nil {
		config, allowed, cleanup, err := claudeMCPConfig(req.Network, req.GitHub, req.Sandbox)
		if err != nil {
			return turnResult{}, err
		}
		defer cleanup()
		args = append(args, "--mcp-config", config, "--allowedTools", strings.Join(allowed, ","))
	}
	// A trigger task runs in a copy of the pull request's repository,
	// whose instruction files and skills came with the pull request.
	dirInstructions := r.policy.DirInstructions && req.GitHub == nil
	dirSkills := r.policy.DirSkills && req.GitHub == nil
	if d := r.def; d != nil {
		args = append(args, "--append-system-prompt", d.Instructions)
		if d.WrittenFor == "claude" {
			if len(d.DisallowedTools) > 0 {
				args = append(args, "--disallowedTools", strings.Join(d.DisallowedTools, ","))
			}
		}
	}
	if model := runModel(r.model, r.def, "claude"); model != "" {
		args = append(args, "--model", model)
	}
	if !dirSkills {
		args = append(args, "--disable-slash-commands")
	}
	args = append(args, r.extra...)
	cmd := exec.CommandContext(ctx, r.command, args...)
	cmd.Dir = dir
	switch {
	case r.policy.OwnerConfig:
		cmd.Env = r.env.environ(os.Environ())
	case req.Sandbox != nil:
		// The task's own copy of the agent's configuration and sign-in
		// (RT-LVL-8): nothing the run writes there reaches the next task.
		cmd.Env = claudeEnv(os.Environ(), req.Sandbox.state)
	default:
		cmd.Env = claudeEnv(os.Environ(), r.config)
		// At vm no sandbox gives the run its variables.
		if c := r.policy.checks; c != nil && c.level == isolationVM {
			env, err := c.vmEnv()
			if err != nil {
				return turnResult{}, err
			}
			cmd.Env = append(cmd.Env, env...)
		}
	}
	if !dirInstructions {
		cmd.Env = append(cmd.Env, "CLAUDE_CODE_DISABLE_CLAUDE_MDS=1")
	}
	if !dirSkills {
		cmd.Env = append(cmd.Env, "CLAUDE_CODE_DISABLE_BUNDLED_SKILLS=1")
	}
	cmd.Stdin = strings.NewReader(taskPrompt(req))
	// The result, a failure included, is the last event on stdout,
	// whatever the exit status.
	var resultEvent []byte
	stdout := &lineWriter{line: func(line []byte) {
		var ev struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &ev) != nil {
			return
		}
		if ev.Type == "result" {
			resultEvent = bytes.Clone(line)
		} else if p := claudeProgress(line); p != "" {
			req.progress(p)
		}
	}}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	if req.Sandbox != nil {
		var err error
		if cmd, err = req.Sandbox.command(ctx, cmd); err != nil {
			return turnResult{}, err
		}
	}
	runErr := runAgent(cmd, runStopGrace, req.Sandbox)
	stdout.Close()
	if ctx.Err() != nil {
		return turnResult{}, ctx.Err()
	}
	var result struct {
		Result     string      `json:"result"`
		IsError    bool        `json:"is_error"`
		Structured *turnAnswer `json:"structured_output"`
	}
	if resultEvent == nil {
		if runErr != nil {
			return turnResult{}, fmt.Errorf("claude -p: %v: %s", runErr, failureLines(stderr.String(), 3))
		}
		return turnResult{}, errors.New("claude -p: no result")
	}
	if err := json.Unmarshal(resultEvent, &result); err != nil {
		if runErr != nil {
			return turnResult{}, fmt.Errorf("claude -p: %v: %s", runErr, failureLines(stderr.String(), 3))
		}
		return turnResult{}, fmt.Errorf("claude -p: unreadable result: %v", err)
	}
	// A turn that failed may have used tokens too.
	usage := claudeUsage(resultEvent)
	if result.IsError || runErr != nil {
		return turnResult{Usage: usage}, fmt.Errorf("claude -p: %s", strings.TrimSpace(result.Result+" "+failureLines(stderr.String(), 3)))
	}
	var out turnResult
	var err error
	if result.Structured != nil {
		out, err = result.Structured.result(session)
	} else {
		out, err = parseTurn(result.Result, session)
	}
	out.Usage = usage
	return out, err
}

// claudeUsage reads the tokens and cost of a run from its result event,
// nil when it has none. modelUsage counts every model of the run,
// subagents and Claude Code's own small requests included, so it is the
// source when present; usage counts only the main model's. Both, and
// total_cost_usd, are the process's running totals, and each turn is a
// process of its own: a resumed session starts from zero.
func claudeUsage(event []byte) *turnUsage {
	var ev struct {
		Cost  *float64 `json:"total_cost_usd"`
		Usage *struct {
			Input      int64 `json:"input_tokens"`
			Output     int64 `json:"output_tokens"`
			CacheRead  int64 `json:"cache_read_input_tokens"`
			CacheWrite int64 `json:"cache_creation_input_tokens"`
			Details    struct {
				Thinking int64 `json:"thinking_tokens"`
			} `json:"output_tokens_details"`
		} `json:"usage"`
		Models map[string]struct {
			Input      int64 `json:"inputTokens"`
			Output     int64 `json:"outputTokens"`
			CacheRead  int64 `json:"cacheReadInputTokens"`
			CacheWrite int64 `json:"cacheCreationInputTokens"`
		} `json:"modelUsage"`
	}
	if json.Unmarshal(event, &ev) != nil {
		return nil
	}
	var u turnUsage
	switch {
	case len(ev.Models) > 0:
		names := slices.Sorted(maps.Keys(ev.Models))
		for _, name := range names {
			m := ev.Models[name]
			u.Input += m.Input + m.CacheRead + m.CacheWrite
			u.Output += m.Output
			u.CacheRead += m.CacheRead
			u.CacheWrite += m.CacheWrite
		}
		u.Models = names
	case ev.Usage != nil:
		m := ev.Usage
		u.Input = m.Input + m.CacheRead + m.CacheWrite
		u.Output, u.CacheRead, u.CacheWrite = m.Output, m.CacheRead, m.CacheWrite
	default:
		return nil
	}
	// Claude counts input apart from what the cache gave or took, which
	// is added in above, and gives thinking, a part of output, only for the
	// main model.
	if ev.Usage != nil && ev.Usage.Details.Thinking <= u.Output {
		u.Reasoning = ev.Usage.Details.Thinking
	}
	if ev.Cost != nil && *ev.Cost >= 0 {
		cost := *ev.Cost
		u.CostUSD = &cost
	}
	return &u
}

// claudeEnv adds the agent's CLAUDE_CONFIG_DIR to the filtered environment,
// which excludes Claude's sign-in variables. HOME stays, since on
// macOS the sign-in is in the user's keychain, under a name of the config
// directory's.
func claudeEnv(environ []string, config string) []string {
	return append([]string{"CLAUDE_CONFIG_DIR=" + config}, processEnv(environ)...)
}

// processEnv keeps selected process and network variables by name.
// Proxy URLs pass through with any embedded credentials.
func processEnv(environ []string) []string {
	keep := map[string]bool{
		"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true, "TMPDIR": true,
		"LANG": true, "TERM": true, "TZ": true,
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
		"NODE_EXTRA_CA_CERTS": true, "SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
	}
	var env []string
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if keep[strings.ToUpper(k)] || strings.HasPrefix(k, "LC_") {
			env = append(env, kv)
		}
	}
	return env
}

// withoutEnv is environ without the named variables.
func withoutEnv(environ, names []string) []string {
	drop := map[string]bool{}
	for _, n := range names {
		drop[n] = true
	}
	var env []string
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[k] {
			env = append(env, kv)
		}
	}
	return env
}

// claudeMCPConfig writes the MCP configuration that gives a run the
// node's servers: the network's agents (agentiscale-network) with the
// run's own bearer, and a trigger task's GitHub reads (agentiscale-github),
// in a file of its own outside the run's directory, and names their tools
// for --allowedTools. cleanup removes the file and revokes the network's
// bearer.
func claudeMCPConfig(n *networkAccess, gh *githubAccess, sb *runSandbox) (path string, allowed []string, cleanup func(), err error) {
	servers := map[string]any{}
	revoke := func() {}
	if n != nil {
		bearer, end, err := n.runBearer()
		if err != nil {
			return "", nil, nil, err
		}
		revoke = end
		servers[networkServerName] = map[string]any{
			"type": "http", "url": sb.url(n.URL), "headers": map[string]string{"Authorization": "Bearer " + bearer},
		}
		allowed = append(allowed, "mcp__"+networkServerName)
	}
	if gh != nil {
		servers[githubServerName] = map[string]any{
			"type": "http", "url": sb.url(gh.URL), "headers": map[string]string{"Authorization": "Bearer " + gh.Token},
		}
		allowed = append(allowed, "mcp__"+githubServerName)
	}
	// In the run's own temporary folder when it has a sandbox, where the
	// run can read it.
	tmp := ""
	if sb != nil {
		tmp = sb.tmp
	}
	dir, err := os.MkdirTemp(tmp, "agentiscale-claude-")
	if err != nil {
		revoke()
		return "", nil, nil, err
	}
	cleanup = func() {
		os.RemoveAll(dir)
		revoke()
	}
	config, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err == nil {
		path = filepath.Join(dir, "mcp.json")
		err = os.WriteFile(path, config, 0o600)
	}
	if err != nil {
		cleanup()
		return "", nil, nil, err
	}
	return path, allowed, cleanup, nil
}
