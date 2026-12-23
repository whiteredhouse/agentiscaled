package node

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/uuid"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

// codexRuntime does tasks with the Codex CLI in the agent's directory, one
// session per task and one run per turn, under the selected local runtime
// configuration.
type codexRuntime struct {
	command string
	// installDir holds the Codex executable, which its Linux sandbox runs
	// again inside the sandbox, so the run must be able to read it.
	installDir string
	// home is the run's CODEX_HOME, which holds its Codex sign-in: the
	// owner's own with policy.OwnerConfig, else the agent's own in the
	// node's data directory, with home/home as its HOME, so that no skill,
	// plugin or setting of the owner's Codex reaches a remote request.
	home string
	// env is the agent's own configuration of Codex (its CODEX_HOME) for
	// its runs with policy.OwnerConfig, whatever the node's environment has.
	env    ownerSettings
	policy agentPolicy
	// def, when set, is the agent's definition (-definition).
	def *agentDefinition
	// model, when set, is the model the owner chose (-model), which wins
	// over the definition's.
	model string
	// extra goes before the prompt argument; tests point Codex at a fake
	// model with it.
	extra []string
}

// codexOwnerEnv names the variable that locates the owner's Codex
// configuration (runtimeSpec.ownerEnv).
var codexOwnerEnv = []string{"CODEX_HOME"}

func newCodexRuntime(command, profileDir string, policy agentPolicy, env ownerSettings) (runtime, error) {
	if command == "" {
		command = "codex"
	}
	path, err := exec.LookPath(command)
	if err != nil {
		return nil, fmt.Errorf("the Codex CLI %q was not found: %w", command, err)
	}
	// A command such as ./codex names the same program for every run, which
	// runs in the agent's directory, not this one.
	if path, err = absCommand(path); err != nil {
		return nil, err
	}
	out, err := probe(env, policy, path, "--version")
	if err != nil {
		return nil, fmt.Errorf("%s --version: %w", path, err)
	}
	log.Printf("codex runtime uses %s", strings.TrimSpace(string(out)))
	if osSignInDir(policy) && !codexRelays(string(out)) {
		return nil, fmt.Errorf("%s is %s, which can't reach its model through the node's sandbox: update it to %s or later", path, strings.TrimSpace(string(out)), codexRelaySince)
	}
	home, err := codexHome(profileDir, policy, env)
	if err != nil {
		return nil, err
	}
	if policy.OwnerConfig {
		if !codexSignedIn(path, profileDir, policy, env) && !codexEnvSignedIn(policy) {
			return nil, fmt.Errorf("your Codex is not signed in (CODEX_HOME %s): run\n  %s%s login", home, env.shown(), path)
		}
	} else {
		if err := os.MkdirAll(filepath.Join(home, "home"), 0o700); err != nil {
			return nil, err
		}
		if !codexSignedIn(path, profileDir, policy, env) {
			_, shown, err := codexLogin(context.Background(), path, profileDir, policy, env)
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("the agent's Codex is not signed in. With -agent-owner-config=false it signs in apart from your own Codex, so that a remote request cannot reach your Codex skills, plugins or settings: run\n  %s", shown)
		}
	}
	r := &codexRuntime{command: path, installDir: codexInstallDir(path), home: home, policy: policy}
	if policy.OwnerConfig {
		r.env = env
	}
	return r, nil
}

func (r *codexRuntime) setDefinition(d *agentDefinition) { r.def = d }
func (r *codexRuntime) setModel(m string)                { r.model = m }

// codexHome is the run's CODEX_HOME: with policy.OwnerConfig the owner's,
// as Codex finds it with the agent's configuration (env's CODEX_HOME, else
// ~/.codex), else the service profile.
func codexHome(profileDir string, policy agentPolicy, env ownerSettings) (string, error) {
	if !policy.OwnerConfig {
		return filepath.Abs(profileDir)
	}
	return env.configDir("CODEX_HOME", ".codex")
}

// codexOwnerConfigDir is the CODEX_HOME of this process's environment.
func codexOwnerConfigDir() (string, error) {
	return ownerSettings(nil).configDir("CODEX_HOME", ".codex")
}

func codexSignedIn(_, profileDir string, policy agentPolicy, env ownerSettings) bool {
	home, err := codexHome(profileDir, policy, env)
	if err != nil {
		return false
	}
	if _, err = os.Stat(filepath.Join(home, "auth.json")); err == nil {
		return true
	}
	// An os agent's new sign-in waits for the node to take it.
	if osSignInDir(policy) {
		_, err = os.Stat(filepath.Join(codexSignInDir(profileDir), "auth.json"))
		return err == nil
	}
	return false
}

// osSignInDir says whether the owner signs the agent whose policy is
// policy in through codexSignInDir: an os agent, whose profile's sign-in
// only the node writes (readCodexSignIn).
func osSignInDir(policy agentPolicy) bool {
	c := policy.checks
	return !policy.OwnerConfig && c != nil && c.level == isolationOS && c.manifest.relay != nil
}

// codexSignInDir is where the owner's `codex login` for an os agent whose
// profile is profileDir writes its sign-in: next to the profile, never in
// it. The node takes it from there into the profile (takeOwnerSignIn).
func codexSignInDir(profileDir string) string {
	return filepath.Join(filepath.Dir(profileDir), "sign-in")
}

// codexEnvSignedIn says whether the owner's Codex has an API key in the
// environment, which Codex uses before its sign-in. It counts only with the
// owner's configuration.
func codexEnvSignedIn(policy agentPolicy) bool {
	return policy.OwnerConfig && os.Getenv("CODEX_API_KEY") != ""
}

// codexLogin is `codex login`: the owner's own with policy.OwnerConfig, which
// stores their CODEX_API_KEY when they have one, so that the background
// service, which does not get it from their shell, signs in with it too;
// else for the agent's own CODEX_HOME, which it creates first; for an os
// agent, the folder beside its profile that the node takes the sign-in in
// from (rule I2). Where that folder can't be made, the error says so and
// nothing runs: a sign-in never goes anywhere else.
func codexLogin(ctx context.Context, command, profileDir string, policy agentPolicy, env ownerSettings) (*exec.Cmd, string, error) {
	if policy.OwnerConfig {
		if key := os.Getenv("CODEX_API_KEY"); key != "" {
			cmd := exec.CommandContext(ctx, command, "login", "--with-api-key")
			cmd.Env = env.environ(os.Environ())
			cmd.Stdin = strings.NewReader(key + "\n")
			return cmd, "printenv CODEX_API_KEY | " + env.shown() + shellQuote(command) + " login --with-api-key", nil
		}
		cmd := exec.CommandContext(ctx, command, "login")
		cmd.Env = env.environ(os.Environ())
		return cmd, env.shown() + shellQuote(command) + " login", nil
	}
	home, err := codexHome(profileDir, policy, env)
	if osSignInDir(policy) {
		home, err = codexSignInDir(profileDir), nil
	}
	if err != nil {
		return nil, "", err
	}
	shown := "CODEX_HOME=" + shellQuote(home) + " " + shellQuote(command) + " login"
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, shown, fmt.Errorf("the folder for the agent's Codex sign-in: %w", err)
	}
	cmd := exec.CommandContext(ctx, command, "login")
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
	return cmd, shown, nil
}

// codexInstallDir is the directory that holds the Codex executable at path
// and what it needs: the node_modules directory of an npm install, whose
// wrapper starts a binary from a sibling package; for an executable in a
// bin directory, the install that bin belongs to; or else the executable's
// own directory. It never names the home directory, an ancestor of it or a
// shared prefix such as /usr/local, where a remotely prompted command could
// read far more than Codex: then it names only the executable's directory,
// or nothing if that is one of them too.
func codexInstallDir(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	if i := strings.LastIndex(path, string(filepath.Separator)+"node_modules"+string(filepath.Separator)); i >= 0 {
		if dir := path[:i+len("/node_modules")]; !tooBroad(dir) {
			return dir
		}
	}
	dir := filepath.Dir(path)
	if filepath.Base(dir) == "bin" && !tooBroad(filepath.Dir(dir)) {
		return filepath.Dir(dir)
	}
	if tooBroad(dir) {
		return ""
	}
	return dir
}

// sharedPrefixes hold many packages besides Codex.
var sharedPrefixes = []string{"/usr", "/usr/local", "/opt", "/opt/homebrew", "/opt/local", "/home/linuxbrew/.linuxbrew", "/snap"}

// tooBroad says whether granting reads on dir would reach beyond a Codex
// install: the root, the user's home or an ancestor of it, a top-level
// directory, or a shared prefix.
func tooBroad(dir string) bool {
	dir = filepath.Clean(dir)
	// A top-level directory is too broad even when it is a symlink to a
	// deeper one, as macOS's /home is to /System/Volumes/Data/home.
	if dir == "/" || filepath.Dir(dir) == "/" {
		return true
	}
	// Compared with the home directory as its real path, so a path through
	// a symlink (macOS's /var is /private/var) is too.
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	if dir == "/" || filepath.Dir(dir) == "/" {
		return true
	}
	for _, p := range sharedPrefixes {
		if dir == p {
			return true
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		home = filepath.Clean(home)
		if real, err := filepath.EvalSymlinks(home); err == nil {
			home = real
		}
		if dir == home || strings.HasPrefix(home, dir+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func (r *codexRuntime) Describe(card *a2a.AgentCard) {
	card.Description = "A Codex CLI agent on this node that works in its configured directory under local runtime permissions. Send one text message with the task; it answers with the result, or asks a question (input-required) that you answer with a message on the same task."
}

// Skills lists the skills Codex loads from the directory: those in a skill
// root (.agents/skills, .codex/skills) of dir and of each directory above it
// up to its repository's root, in folders of the root or nested in its
// subfolders. Your own skills, the machine's and Codex's bundled ones are not
// the directory's and are not listed, nor is a skill linked from outside
// those directories, or one a skills.config entry turns off.
func (r *codexRuntime) Skills(dir string) []a2a.AgentSkill {
	if !r.policy.DirSkills {
		return nil
	}
	dirs := upToRepository(dir, false)
	if len(dirs) == 0 {
		// The home directory, or one holding it: none of its skills are
		// the directory's.
		return nil
	}
	var roots []string
	for _, d := range dirs {
		for _, root := range skillRoots {
			roots = append(roots, filepath.Join(d, root))
		}
	}
	rules := r.skillRules()
	return skillScan{
		roots:      roots,
		scope:      dirs[len(dirs)-1],
		naming:     namedInFile,
		nested:     true,
		tag:        "codex",
		visibility: rules.visibility,
	}.list()
}

// codexSystemConfig is the machine's Codex configuration.
const codexSystemConfig = "/etc/codex/config.toml"

// codexSkillRule is one [[skills.config]] entry: it turns on or off the
// skill whose SKILL.md is at path, or every skill of name.
type codexSkillRule struct {
	path, real string // real: path with its symlinks resolved
	name       string
	enabled    bool
}

// codexSkillRules are the entries of the run's configuration, in the order
// Codex reads them, the last match winning.
type codexSkillRules []codexSkillRule

func (rules codexSkillRules) visibility(name, path string) skillVisibility {
	path = filepath.Clean(path)
	real, _ := filepath.EvalSymlinks(path)
	on := true
	for _, r := range rules {
		match := r.name != "" && r.name == name
		if r.path != "" {
			match = r.path == path || r.path == real || r.real != "" && (r.real == path || r.real == real)
		}
		if match {
			on = r.enabled
		}
	}
	if !on {
		return skillHidden
	}
	return skillShown
}

// skillRules reads the skills.config entries of the configuration a task
// run takes them from: the machine's, then the owner's with the owner's
// configuration. A project's .codex/config.toml is not one, trusted or not:
// Codex runs a task with the skills those two leave on (TestCodexCardMatchesCodex).
// An entry names exactly one of an absolute path of a SKILL.md, or a name.
func (r *codexRuntime) skillRules() codexSkillRules {
	files := []string{codexSystemConfig}
	if r.policy.OwnerConfig && r.home != "" {
		files = append(files, filepath.Join(r.home, "config.toml"))
	}
	var rules codexSkillRules
	for _, f := range files {
		b, ok := readRegularFile(f, maxSettingsSize)
		if !ok {
			continue
		}
		var config struct {
			Skills struct {
				Config []struct {
					Path    string `toml:"path"`
					Name    string `toml:"name"`
					Enabled *bool  `toml:"enabled"`
				} `toml:"config"`
			} `toml:"skills"`
		}
		if toml.Unmarshal(b, &config) != nil {
			continue
		}
		for _, c := range config.Skills.Config {
			if c.Enabled == nil || (c.Path == "") == (c.Name == "") {
				continue
			}
			rule := codexSkillRule{name: c.Name, enabled: *c.Enabled}
			if c.Path != "" {
				p := c.Path
				if rest, ok := strings.CutPrefix(p, "~/"); ok {
					if home, err := os.UserHomeDir(); err == nil {
						p = filepath.Join(home, rest)
					}
				}
				if !filepath.IsAbs(p) {
					p = filepath.Join(filepath.Dir(f), p)
				}
				rule.path = filepath.Clean(p)
				rule.real, _ = filepath.EvalSymlinks(rule.path)
			}
			rules = append(rules, rule)
		}
	}
	return rules
}

// Run runs `codex exec` in dir:
//   - With the owner's configuration (agentPolicy.OwnerConfig, the
//     default), Codex runs as the owner's own would: their CODEX_HOME,
//     sign-in, skills, plugins, settings and MCP servers, agentiscale
//     included, so the run can call the network's other agents. Otherwise
//     CODEX_HOME and HOME are the agent's own, so none of the owner's
//     skills (~/.agents/skills, ~/.codex/skills), plugins or settings
//     exist for the run, and it uses the agent's own sign-in. The private
//     environment excludes CODEX_API_KEY and OPENAI_API_KEY (codexEnv). Its
//     configuration is ignored too, so the run has no MCP servers and
//     cannot delegate.
//   - The checkout's AGENTS.md files and skills load as in any Codex run
//     in it, unless the owner's policy turns them off (agentPolicy): then
//     no project instruction file is loaded, and every skill in or above the
//     checkout, and Codex's bundled ones, are disabled.
//   - With a definition (-definition), its instructions are the run's
//     developer instructions; a Codex agent file's model and reasoning
//     effort apply, and its sandbox_mode only when it is read-only.
//   - Commands Codex runs get only the core environment variables (HOME,
//     PATH, USER and the like), not the owner's tokens and keys.
//   - With the owner's configuration, its filesystem/network permissions
//     control command access. The adapter does not replace that profile. Exec
//     cannot present human approval prompts and refuses escalation; it can use
//     an automatic reviewer only when the owner configured one.
//     With the isolated configuration, a read-only profile confines reads to
//     the workspace, minimal system files and the Codex install; CODEX_HOME
//     stays denied and approvals are off.
//   - With req.Network, the run also has the network's other agents as the
//     MCP server agentiscale-network; its token is in the environment of
//     Codex only (AGENTISCALE_NETWORK_TOKEN), not of the commands it runs.
//     The token is the run's own (runBearer), revoked when the run ends, so
//     a later turn of the task does not take it.
//   - Each task is a Codex session, kept in the run's CODEX_HOME like any
//     other. The run ends with an answer in turnSchema (--output-schema),
//     and the caller's answer to a question resumes the session.
func (r *codexRuntime) Run(ctx context.Context, dir string, req taskRequest) (turnResult, error) {
	// In the node's sandbox the run writes only its own temporary folder,
	// and its CODEX_HOME is the task's copy of the agent's (RT-LVL-8).
	home, tmpDir := r.home, ""
	if sb := req.Sandbox; sb != nil {
		home, tmpDir = sb.state, sb.tmp
	}
	tmp, err := os.MkdirTemp(tmpDir, "agentiscale-codex-")
	if err != nil {
		return turnResult{}, err
	}
	defer os.RemoveAll(tmp)
	// Codex turns off a trigger task's skills by name on its command
	// line, which holds only so much: with more, the run sets the
	// repository's copy aside and works in an empty directory, reading
	// files through GitHub. Deciding here, where the runtime is known,
	// leaves nothing to change between the copy and the run.
	if req.GitHub != nil {
		if skills, err := checkoutSkills(dir); err != nil || len(disabledSkills(skills)) > maxSkillsArg {
			empty := filepath.Join(tmp, "empty")
			if err := os.Mkdir(empty, 0o700); err != nil {
				return turnResult{}, err
			}
			gh := *req.GitHub
			gh.Dir, gh.SetAside = empty, true
			req.GitHub, dir = &gh, empty
		}
	}
	last, schema := filepath.Join(tmp, "last-message.txt"), filepath.Join(tmp, "turn-schema.json")
	if err := os.WriteFile(schema, []byte(turnSchema), 0o600); err != nil {
		return turnResult{}, err
	}
	// A new task starts a session (codex exec); the caller's answer to the
	// agent's question resumes it (codex exec resume), which takes the same
	// options except -C, -s and --color.
	exe, installDir := r.executable()
	args := []string{"exec"}
	if req.Session != "" {
		if err := uuid.Validate(req.Session); err != nil {
			return turnResult{}, fmt.Errorf("codex session %q: %w", req.Session, err)
		}
		args = append(args, "resume")
	}
	if !r.policy.OwnerConfig {
		args = append(args, "--ignore-user-config")
	}
	// The agent's directory is the one its owner chose for it, often an
	// empty folder the setup created: Codex's refusal to run outside a Git
	// repository or a folder it trusts would stop every task there.
	args = append(args, "--skip-git-repo-check")
	if req.Session == "" {
		args = append(args, "--color", "never")
	}
	if !r.policy.OwnerConfig {
		args = append(args, "-c", `approval_policy="never"`)
	}
	// A trigger task runs in a copy of the pull request's repository,
	// whose instruction files and skills came with the pull request.
	if !r.policy.DirInstructions || req.GitHub != nil {
		args = append(args, "-c", "project_doc_max_bytes=0")
	}
	if !r.policy.DirSkills || req.GitHub != nil {
		skills, err := checkoutSkills(dir)
		if err != nil {
			return turnResult{}, fmt.Errorf("look for skills in %s: %w", dir, err)
		}
		// No skill list in the instructions, and the checkout's own skills
		// cannot be loaded, even when the request names one. One argument
		// holds only so much, and a run that can't turn them all off
		// doesn't start.
		disabled := disabledSkills(skills)
		if len(disabled) > maxSkillsArg {
			return turnResult{}, fmt.Errorf("%s has too many skills to turn off (%d)", dir, len(skills))
		}
		args = append(args,
			"-c", "skills.include_instructions=false",
			"-c", "skills.bundled.enabled=false",
			"-c", "skills.config="+disabled)
	}
	// The commands Codex runs get the core variables only, and the run's
	// marker, which inherit="core" would drop, so that agentiscale run
	// there keeps to the run. The owner's own filters stay: an allowlist of
	// theirs (include_only, or include filters) that leaves the marker out
	// drops it again, and agentiscale then finds it in the processes it
	// descends from where it can see them.
	args = append(args, "-c", `shell_environment_policy.inherit="core"`,
		"-c", "shell_environment_policy.set."+caller.AgentRunEnv+`="1"`)
	switch {
	case r.policy.OwnerConfig:
	case req.Sandbox != nil && !req.Sandbox.nested:
		// The node's sandbox is the only layer (macOS, and Linux where
		// AppArmor refuses one inside it, where a sandboxed process can
		// start no other): Codex starts none of its own, and
		// its commands share the node's, read-only like the run
		// (RT-LVL-2, RT-CFG-6).
		args = append(args, "-c", `sandbox_mode="danger-full-access"`)
	default:
		args = append(args, "-c", `default_permissions="agentiscale-read-only"`,
			"-c", "permissions.agentiscale-read-only="+r.permissions(installDir, home))
	}
	if !r.policy.OwnerConfig {
		// Web search serves OpenAI's index of pages only (cached), never a
		// live fetch a prompt could point at an address of its choosing
		// (RT-CFG-7): pinned, not left to Codex's default. The sign-in is
		// the profile's file, never the system keyring, which a run could
		// not reach and the node could not copy.
		args = append(args, "-c", `web_search="cached"`, "-c", `cli_auth_credentials_store="file"`)
	}
	if d := r.def; d != nil {
		args = append(args, "-c", "developer_instructions="+tomlString(d.Instructions))
		if d.WrittenFor == "codex" {
			if d.ReasoningEffort != "" {
				args = append(args, "-c", "model_reasoning_effort="+tomlString(d.ReasoningEffort))
			}
			// The isolated configuration is read-only already.
			if d.ReadOnly && r.policy.OwnerConfig && req.Session == "" {
				args = append(args, "-s", "read-only")
			} else if d.ReadOnly && r.policy.OwnerConfig {
				args = append(args, "-c", `sandbox_mode="read-only"`)
			}
		}
	}
	if model := runModel(r.model, r.def, "codex"); model != "" {
		args = append(args, "-m", model)
	}
	if req.Session == "" {
		args = append(args, "-C", dir)
	}
	if n := req.Network; n != nil {
		// Codex reads the server's bearer token from the variable, which
		// the commands it runs do not get (shell_environment_policy). The
		// run asks no one, so Codex would refuse the tools that are not
		// read-only (send_task, cancel_task) unless approved here: the
		// token is what bounds them.
		server := "mcp_servers." + networkServerName
		args = append(args, "-c", server+".url="+tomlString(req.Sandbox.url(n.URL)),
			"-c", server+".bearer_token_env_var="+tomlString(networkTokenEnv),
			"-c", server+`.default_tools_approval_mode="approve"`)
	}
	if gh := req.GitHub; gh != nil {
		// Its tools read, and give the answer the node posts once the task
		// ends, within what the node allows the task, which checks every
		// call.
		server := "mcp_servers." + githubServerName
		args = append(args, "-c", server+".url="+tomlString(req.Sandbox.url(gh.URL)),
			"-c", server+".bearer_token_env_var="+tomlString(githubTokenEnv),
			"-c", server+`.default_tools_approval_mode="approve"`)
	}
	if sb := req.Sandbox; sb != nil {
		args = append(args, sb.relayArgs...)
	}
	args = append(args, "--json", "--output-schema", schema, "--output-last-message", last)
	args = append(args, r.extra...)
	if req.Session != "" {
		args = append(args, req.Session)
	}
	args = append(args, "-")
	cmd := exec.CommandContext(ctx, exe, args...)
	// The name the owner's command has, for a launcher that picks the
	// program by it, such as a version manager's shim.
	cmd.Args[0] = r.command
	cmd.Dir = dir
	if r.policy.OwnerConfig {
		// The owner's Codex as they run it, whose MCP servers may need
		// variables of theirs, with this agent's CODEX_HOME.
		cmd.Env = r.env.environ(os.Environ())
	} else {
		cmd.Env = codexEnv(os.Environ(), home)
	}
	if req.GitHub != nil {
		cmd.Env = append(withoutEnv(cmd.Env, []string{githubTokenEnv}), githubTokenEnv+"="+req.GitHub.Token)
	}
	if req.Network != nil {
		bearer, revoke, err := req.Network.runBearer()
		if err != nil {
			return turnResult{}, err
		}
		defer revoke()
		cmd.Env = append(withoutEnv(cmd.Env, []string{networkTokenEnv}), networkTokenEnv+"="+bearer)
	}
	cmd.Stdin = strings.NewReader(taskPrompt(req))
	// Its events stream on stdout: each step goes to req.Progress as it
	// happens, and thread.started names the session.
	var thread, failure string
	var usage *turnUsage
	stdout := &lineWriter{line: func(line []byte) {
		if t := codexThread(line); t != "" && thread == "" {
			thread = t
		} else if f := codexFailure(line); f != "" {
			failure = f
		} else if u := codexUsage(line); u != nil {
			usage = u
		} else if p := codexProgress(line); p != "" {
			req.progress(p)
		}
	}}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	if req.Sandbox != nil {
		if cmd, err = req.Sandbox.command(ctx, cmd); err != nil {
			return turnResult{}, err
		}
	}
	// Codex starts helpers; end the whole process group with it.
	runErr := runAgent(cmd, runStopGrace, req.Sandbox)
	stdout.Close()
	if runErr != nil {
		if ctx.Err() != nil {
			return turnResult{}, ctx.Err()
		}
		// Why the turn failed, such as a model the account cannot use, is
		// in the event stream; stderr has only Codex's own warnings then.
		if failure != "" {
			return turnResult{Usage: usage}, fmt.Errorf("codex exec: %v: %s", runErr, failure)
		}
		return turnResult{Usage: usage}, fmt.Errorf("codex exec: %v: %s", runErr, failureLines(stderr.String(), 3))
	}
	b, err := os.ReadFile(last)
	if err != nil {
		return turnResult{Usage: usage}, err
	}
	session := req.Session
	if session == "" {
		session = thread
	}
	out, err := parseTurn(string(b), session)
	out.Usage = usage
	return out, err
}

// codexUsage reads the tokens of a turn.completed event of `codex exec
// --json`, or nil for another event. Codex counts them OpenAI's way:
// cached input is a part of input, and reasoning a part of output. They are
// the running total of the session (Codex's thread), the turns of the runs
// it resumed included, and a failed turn reports none: the next one's total
// counts it. Codex names neither the model nor a cost.
func codexUsage(event []byte) *turnUsage {
	var ev struct {
		Type  string `json:"type"`
		Usage *struct {
			Input      int64 `json:"input_tokens"`
			Cached     int64 `json:"cached_input_tokens"`
			CacheWrite int64 `json:"cache_write_input_tokens"`
			Output     int64 `json:"output_tokens"`
			Reasoning  int64 `json:"reasoning_output_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(event, &ev) != nil || ev.Type != "turn.completed" || ev.Usage == nil {
		return nil
	}
	u := ev.Usage
	return &turnUsage{Input: u.Input, Output: u.Output, CacheRead: u.Cached, CacheWrite: u.CacheWrite, Reasoning: u.Reasoning, Total: true}
}

// codexFailure is the message of a turn.failed or error event of `codex
// exec --json`, on one line, or "".
func codexFailure(event []byte) string {
	var ev struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(event, &ev) != nil {
		return ""
	}
	switch ev.Type {
	case "turn.failed":
		return progressLine(ev.Error.Message)
	case "error":
		return progressLine(ev.Message)
	}
	return ""
}

// codexThread is the session id of a `codex exec --json` run, from its
// thread.started event.
func codexThread(events []byte) string {
	for _, line := range bytes.Split(events, []byte("\n")) {
		var ev struct {
			Type     string `json:"type"`
			ThreadID string `json:"thread_id"`
		}
		if json.Unmarshal(line, &ev) == nil && ev.Type == "thread.started" && uuid.Validate(ev.ThreadID) == nil {
			return ev.ThreadID
		}
	}
	return ""
}

// codexEnv sets the agent's CODEX_HOME and HOME, and keeps selected process
// and network variables. Proxy URLs pass through with any embedded credentials.
func codexEnv(environ []string, home string) []string {
	keep := map[string]bool{
		"PATH": true, "USER": true, "LOGNAME": true, "SHELL": true, "TMPDIR": true,
		"LANG": true, "TERM": true, "TZ": true,
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
		"CODEX_CA_CERTIFICATE": true, "SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
	}
	env := []string{"CODEX_HOME=" + home, "HOME=" + filepath.Join(home, "home")}
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if keep[strings.ToUpper(k)] || strings.HasPrefix(k, "LC_") {
			env = append(env, kv)
		}
	}
	return env
}

// skillRoots are the directories, relative to the working directory and each
// directory above it, from which Codex 0.144 loads repository skills.
var skillRoots = []string{filepath.Join(".agents", "skills"), filepath.Join(".codex", "skills")}

const adminSkills = "/etc/codex/skills"

// checkoutSkills finds every SKILL.md that Codex could load from dir: any in
// the tree under dir, any in a skill root of dir or a directory above it,
// and the admin skills.
// Each is listed as found and with symlinks resolved, since either path may be
// the one Codex records.
func checkoutSkills(dir string) ([]string, error) {
	seen := map[string]bool{}
	var found []string
	add := func(path string) {
		paths := []string{path}
		if real, err := filepath.EvalSymlinks(path); err == nil {
			paths = append(paths, real)
		}
		for _, p := range paths {
			if !seen[p] {
				seen[p] = true
				found = append(found, p)
			}
		}
	}
	isSkill := func(name string) bool { return strings.EqualFold(name, "SKILL.md") }
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if !d.IsDir() && isSkill(d.Name()) {
			add(path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Skill folders can be symlinks, which the walk does not follow.
	scan := func(root string) {
		for _, pattern := range []string{"*", filepath.Join("*", "*")} {
			matches, _ := filepath.Glob(filepath.Join(root, pattern))
			for _, m := range matches {
				entries, err := os.ReadDir(m)
				if err != nil {
					continue
				}
				for _, e := range entries {
					if isSkill(e.Name()) {
						add(filepath.Join(m, e.Name()))
					}
				}
			}
		}
	}
	for d := dir; ; d = filepath.Dir(d) {
		for _, root := range skillRoots {
			scan(filepath.Join(d, root))
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	// Admin skills, which every Codex on the machine loads.
	scan(adminSkills)
	return found, nil
}

// disabledSkills is the skills.config value that turns off each skill file.
// maxSkillsArg bounds the skills.config argument, well under Linux's
// limit on one argument (MAX_ARG_STRLEN, 128 KiB).
const maxSkillsArg = 100 << 10

func disabledSkills(paths []string) string {
	entries := make([]string, len(paths))
	for i, p := range paths {
		entries[i] = "{path=" + tomlString(p) + ", enabled=false}"
	}
	return "[" + strings.Join(entries, ", ") + "]"
}

// executable is the program a run starts and the install directory its
// isolated run may read. With the owner's configuration it is the command
// as found. Isolated, it is the command's real path, resolved again for
// each run: Codex starts itself again inside its sandbox by the path it
// was started with (to load AGENTS.md, for one), and a symlink on the way,
// such as ~/.local/bin/codex to a standalone install's current release,
// lies outside what the sandbox may read. Resolving each run follows an
// update that moves the link to a new release.
//
// A script is still started by the command: the kernel gives its
// interpreter the path it was started by, whatever argv[0] says, and a
// launcher script may pick what to run by that name. A script launcher
// (npm's codex.js) starts the native binary by that binary's own path.
func (r *codexRuntime) executable() (path, installDir string) {
	if r.policy.OwnerConfig {
		return r.command, r.installDir
	}
	command, err := absCommand(r.command)
	if err != nil {
		return r.command, r.installDir
	}
	real, err := filepath.EvalSymlinks(command)
	if err != nil {
		return command, r.installDir
	}
	if isScript(real) {
		return command, codexInstallDir(real)
	}
	return real, codexInstallDir(real)
}

// absCommand is path made absolute against the working directory, with
// its elements as they are: unlike filepath.Abs, it doesn't clean the
// path, since cleaning drops a ".." before the symlink ahead of it is
// resolved, as /tools/current/../codex, where the kernel goes up from
// where current points.
func absCommand(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return wd + string(filepath.Separator) + path, nil
}

// isScript says whether the file at path starts with "#!", which the
// kernel runs with the interpreter it names.
// It opens the file without blocking and reads only a regular file, so
// that a launcher retargeted to a named pipe or device can't hold the run
// before its context-aware process starts.
func isScript(path string) bool {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	b := make([]byte, 2)
	n, _ := io.ReadFull(f, b)
	return n == 2 && string(b) == "#!"
}

// permissions is the run's permission profile, a TOML inline table. It
// extends Codex's read-only profile, which writes nothing, and takes away
// reads outside the agent's directory and installDir, Codex's install.
func (r *codexRuntime) permissions(installDir, home string) string {
	fs := `":root"="deny", ":minimal"="read", ":workspace_roots"="read"`
	if installDir != "" {
		fs += ", " + tomlString(installDir) + `="read"`
	}
	// The agent's sign-in stays out of reach even if a granted directory
	// contains it; the node also refuses an agent directory that overlaps
	// its data directory (agentDirApart).
	if home != "" {
		fs += ", " + tomlString(home) + `="deny"`
	}
	return `{extends=":read-only", filesystem={` + fs + `}}`
}

// tomlString quotes s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteRune(c)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, c)
		default:
			b.WriteRune(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}
