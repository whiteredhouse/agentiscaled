package node

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"go.yaml.in/yaml/v3"
)

// maxDefinitionSize bounds an agent definition file. Its instructions
// go to the runtime as one argument, which Linux limits to 128 KiB.
const maxDefinitionSize = 96 << 10

// agentDefinition is a subagent definition that a hosted agent takes its
// role from (-definition): a Claude Code agent file (Markdown with YAML
// front matter, as in .claude/agents), an OpenCode one (the same, with a
// mode, as in .opencode/agent) or a Codex agent file (TOML, as in
// .codex/agents). Its instructions are added to the system prompt of every
// task the agent runs. Its model and tool settings apply only when the
// agent's runtime is the one the file was written for, and only ever narrow
// what the agent's policy allows.
type agentDefinition struct {
	// WrittenFor is the runtime the file was written for, by its format:
	// claude, codex or opencode. It does not pick the agent's runtime.
	WrittenFor   string
	Name         string
	Description  string
	Instructions string
	// Model is the model the file asks for, empty for the runtime's.
	Model string
	// Tools (claude) is the built-in tools the agent may use; nil for all
	// that the policy allows.
	Tools []string
	// DisallowedTools (claude) is tools the agent may not use.
	DisallowedTools []string
	// ReasoningEffort (codex) is model_reasoning_effort.
	ReasoningEffort string
	// ReadOnly (codex) is sandbox_mode = "read-only".
	ReadOnly bool
}

// loadDefinition reads the agent definition at path, whose format its
// extension names: .md for Claude Code, .toml for Codex.
func loadDefinition(path string) (*agentDefinition, error) {
	b, err := readDefinition(path)
	if err != nil {
		return nil, err
	}
	return parseDefinition(path, b)
}

func readDefinition(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("agent definition: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxDefinitionSize+1))
	if err != nil {
		return nil, fmt.Errorf("agent definition %s: %w", path, err)
	}
	if len(b) > maxDefinitionSize {
		return nil, fmt.Errorf("agent definition %s: larger than %d KiB", path, maxDefinitionSize>>10)
	}
	return b, nil
}

// parseDefinition reads the content b of the definition at path.
func parseDefinition(path string, b []byte) (d *agentDefinition, err error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md":
		d, err = parseClaudeDefinition(b)
	case ".toml":
		d, err = parseCodexDefinition(b)
	default:
		return nil, fmt.Errorf("agent definition %s: use a Claude Code or OpenCode agent file (.md) or a Codex agent file (.toml)", path)
	}
	if err != nil {
		return nil, fmt.Errorf("agent definition %s: %w", path, err)
	}
	if d.Instructions == "" {
		return nil, fmt.Errorf("agent definition %s has no instructions", path)
	}
	return d, nil
}

// definitionCopy is the copy of its definition that the agent with key
// (agentConfig.stateKey) runs with, as named (agentConfig.Definition) names
// it. It is in the agent's own state in the data directory, out of reach of
// the agent's directory, so that no task can change the agent's role, and no
// change in the project changes it unseen; only the last element of named
// counts. A copy's name has the hash of its content (definitionCopyOf); one
// made before that is definition.md or definition.toml.
func definitionCopy(dataDir, key, named string) string {
	name := filepath.Base(named)
	if !hashedDefinitionName.MatchString(name) {
		name = "definition" + strings.ToLower(filepath.Ext(named))
	}
	return filepath.Join(agentStateDir(dataDir, key), name)
}

var (
	hashedDefinitionName = regexp.MustCompile(`^definition-[0-9a-f]{16}\.(md|toml)$`)
	definitionCopyName   = regexp.MustCompile(`^definition(-[0-9a-f]{16})?\.(md|toml)$`)
)

// definitionCopyOf is the copy that the agent with key gets of the
// definition at source, as agentConfig.Definition names it. Its name has the
// hash of its content, so a changed definition never takes the place of the
// one the saved settings name: both are there until the settings are saved,
// and saving them is the one step that changes the agent (rule I7).
func definitionCopyOf(dataDir, key, source string) (string, error) {
	path, _, err := definitionToCopy(dataDir, key, source)
	return path, err
}

func definitionToCopy(dataDir, key, source string) (path string, b []byte, err error) {
	if b, err = readDefinition(source); err != nil {
		return "", nil, err
	}
	if _, err := parseDefinition(source, b); err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(b)
	name := "definition-" + hex.EncodeToString(sum[:8]) + strings.ToLower(filepath.Ext(source))
	return filepath.Join(agentStateDir(dataDir, key), name), b, nil
}

// copyDefinition copies the definition at source to the state of the agent
// with key, as the copy that named names. A source that changed since it was
// named is refused, so the agent runs with what the command checked.
func copyDefinition(dataDir, key, source, named string) error {
	dst, b, err := definitionToCopy(dataDir, key, source)
	if err != nil {
		return err
	}
	if dst != definitionCopy(dataDir, key, named) {
		return fmt.Errorf("agent definition %s changed while this command ran: run it again", source)
	}
	return replaceFileMaking(dst, b)
}

// copyDefinitions makes the copies of the definitions that a change brings,
// by agent key, before its settings, which have agents, are saved. No copy
// the settings name now is touched, so a crash leaves an agent with the
// definition of the settings it has. drop removes the copies it added, for a
// change that failed, once the settings are as they were. When it
// fails it has dropped them.
func copyDefinitions(dataDir string, agents []agentConfig, definitions map[string]string) (drop func() error, err error) {
	var added []string
	drop = func() error {
		var errs []error
		for _, path := range added {
			errs = append(errs, durableRemove(path))
		}
		return errors.Join(errs...)
	}
	for _, key := range slices.Sorted(maps.Keys(definitions)) {
		i := slices.IndexFunc(agents, func(a agentConfig) bool { return a.stateKey() == key })
		if i < 0 {
			return nil, errors.Join(fmt.Errorf("a definition for %s, which is not among the agents", caller.ShownAgentName(key)), drop())
		}
		path := definitionCopy(dataDir, key, agents[i].Definition)
		_, statErr := os.Lstat(path)
		if err := copyDefinition(dataDir, key, definitions[key], agents[i].Definition); err != nil {
			return nil, errors.Join(fmt.Errorf("agent %s: %w", caller.ShownAgentName(key), err), drop())
		}
		if errors.Is(statErr, os.ErrNotExist) {
			added = append(added, path)
		}
	}
	return drop, nil
}

// removeDefinitionCopies removes every copy of a definition from the state
// of the agent with key.
func removeDefinitionCopies(dataDir, key string) error {
	return removeOtherDefinitionCopies(dataDir, key, "")
}

// removeOtherDefinitionCopies removes, once the settings are saved, the
// copies of a definition that the agent with key no longer names: those
// but the copy of definition (agentConfig.Definition), or all when it is "".
// One that stays, here or after a crash, is never read, and goes with the
// next change of the node's agents.
func removeOtherDefinitionCopies(dataDir, key, definition string) error {
	dir := agentStateDir(dataDir, key)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	errs := []error{err}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if !definitionCopyName.MatchString(e.Name()) || definition != "" && path == definitionCopy(dataDir, key, definition) {
			continue
		}
		errs = append(errs, durableRemove(path))
	}
	return errors.Join(errs...)
}

// parseClaudeDefinition reads a Claude Code or OpenCode agent file: YAML
// front matter between --- lines, then the agent's system prompt.
func parseClaudeDefinition(b []byte) (*agentDefinition, error) {
	b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	rest, ok := bytes.CutPrefix(b, []byte("---\n"))
	if !ok {
		return nil, errors.New("no front matter: a Claude Code agent file starts with a --- line")
	}
	front, body, ok := bytes.Cut(rest, []byte("\n---\n"))
	if !ok {
		if front, ok = bytes.CutSuffix(rest, []byte("\n---")); !ok {
			return nil, errors.New("front matter has no closing --- line")
		}
	}
	// An OpenCode agent file has the same form, and a mode (primary,
	// subagent or all) that a Claude Code one does not. Its tools and
	// permissions do not apply on any runtime.
	var oc struct {
		Description string `yaml:"description"`
		Mode        string `yaml:"mode"`
		Model       string `yaml:"model"`
	}
	if err := yaml.Unmarshal(front, &oc); err == nil && oc.Mode != "" {
		return &agentDefinition{WrittenFor: "opencode", Description: oc.Description,
			Instructions: strings.TrimSpace(string(body)), Model: oc.Model}, nil
	}
	var m struct {
		Name            string    `yaml:"name"`
		Description     string    `yaml:"description"`
		Model           string    `yaml:"model"`
		Tools           toolNames `yaml:"tools"`
		DisallowedTools toolNames `yaml:"disallowedTools"`
	}
	if err := yaml.Unmarshal(front, &m); err != nil {
		return nil, fmt.Errorf("front matter: %w", err)
	}
	d := &agentDefinition{WrittenFor: "claude", Name: m.Name, Description: m.Description,
		Instructions: strings.TrimSpace(string(body)), Model: m.Model,
		Tools: m.Tools, DisallowedTools: m.DisallowedTools}
	if d.Model == "inherit" {
		d.Model = ""
	}
	return d, nil
}

// toolNames is a Claude Code tool list, written as "Read, Grep" or as a
// YAML list.
type toolNames []string

func (t *toolNames) UnmarshalYAML(n *yaml.Node) error {
	var list []string
	if n.Kind == yaml.SequenceNode {
		if err := n.Decode(&list); err != nil {
			return err
		}
	} else {
		var s string
		if err := n.Decode(&s); err != nil {
			return err
		}
		list = strings.Split(s, ",")
	}
	names := toolNames{}
	for _, s := range list {
		if s = strings.TrimSpace(s); s != "" {
			names = append(names, s)
		}
	}
	*t = names
	return nil
}

// parseCodexDefinition reads a Codex agent file.
func parseCodexDefinition(b []byte) (*agentDefinition, error) {
	var m struct {
		Name                  string `toml:"name"`
		Description           string `toml:"description"`
		DeveloperInstructions string `toml:"developer_instructions"`
		Model                 string `toml:"model"`
		ModelReasoningEffort  string `toml:"model_reasoning_effort"`
		SandboxMode           string `toml:"sandbox_mode"`
	}
	if _, err := toml.Decode(string(b), &m); err != nil {
		return nil, err
	}
	return &agentDefinition{WrittenFor: "codex", Name: m.Name, Description: m.Description,
		Instructions: strings.TrimSpace(m.DeveloperInstructions), Model: m.Model,
		ReasoningEffort: m.ModelReasoningEffort, ReadOnly: m.SandboxMode == "read-only"}, nil
}

// definitionRoot is the directory a definition belongs to when it sits in
// a project's .claude/agents, .codex/agents or .opencode/agent(s): the
// project's, which an agent with that definition works in unless -dir says
// otherwise. It is empty for a definition anywhere else.
func definitionRoot(path string) string {
	agents := filepath.Dir(path)
	tool := filepath.Dir(agents)
	switch b := filepath.Base(tool); {
	case filepath.Base(agents) == "agents" && (b == ".claude" || b == ".codex" || b == ".opencode"):
	case filepath.Base(agents) == "agent" && b == ".opencode":
	default:
		return ""
	}
	return filepath.Dir(tool)
}

// claudeTools is the --tools value of a claude run with definition d: the
// definition's built-in tools, of those that allowed permits when allowed
// is set. It is empty, with ok false, when nothing narrows the run.
func claudeTools(d *agentDefinition, allowed []string) (tools string, ok bool) {
	var want []string
	if d != nil && d.WrittenFor == "claude" && d.Tools != nil {
		for _, t := range d.Tools {
			// MCP tools are not built-in tools; --tools cannot name them.
			if !strings.HasPrefix(t, "mcp__") {
				want = append(want, t)
			}
		}
		if allowed != nil {
			want = slices.DeleteFunc(want, func(t string) bool { return !slices.Contains(allowed, t) })
		}
	} else if allowed != nil {
		want = allowed
	} else {
		return "", false
	}
	return strings.Join(want, ","), true
}

// definedRuntime is a runtime that runs its tasks with a definition.
type definedRuntime interface {
	setDefinition(*agentDefinition)
}

// applyDefinition gives rt the definition at path and returns it.
func applyDefinition(rt runtime, path string) (*agentDefinition, error) {
	d, err := loadDefinition(path)
	if err != nil {
		return nil, err
	}
	dr, ok := rt.(definedRuntime)
	if !ok {
		return nil, errors.New("its runtime cannot run with a definition")
	}
	dr.setDefinition(d)
	return d, nil
}

// modelRuntime is a runtime that can run its tasks with a model the owner
// chose for the agent (agentConfig.Model).
type modelRuntime interface {
	setModel(string)
}

// modelFlagUsage is -model's usage in agent add and agent set.
const modelFlagUsage = "Model the agent runs with, which wins over its definition's: claude takes it as --model, codex and opencode as -m, and an agent on ACP (acp, or grok -acp) as its sessions' model option (session/set_config_option); agy and headless grok cannot take one (default: the definition's, else the runtime's own)"

// takesModel reports whether an agent of runtime rt can run with a model
// the owner chose (-model).
// The headless grok runtime does not pass a model yet: an agent on it
// runs the model its grok settings pick.
func takesModel(rt string) bool { return rt != "agy" && rt != "grok" }

// errNoModel is the error for a model given to an agent of runtime rt,
// which cannot take one.
func errNoModel(rt string) error {
	if runtimes[rt].acpCommand != "" {
		return fmt.Errorf("the %s runtime cannot take a model (-model) in headless runs: choose it in %s's own settings, or run %s as its ACP agent (-acp), which takes one", rt, rt, rt)
	}
	return fmt.Errorf("the %s runtime cannot take a model (-model): choose it in %s's own settings", rt, rt)
}

// maxModelChoice bounds a model the owner gives an agent (-model), in
// characters (code points), not bytes.
const maxModelChoice = 256

// validModelChoice reports whether an agent of runtime rt can take model
// as the model the owner gives it (-model). An acp agent takes the model
// as a value in JSON, so it may be any ID the agent advertises, such as
// review[effort=fast], _review or "review model": up to 256 printable
// characters. The other runtimes take it as a command-line argument: one
// word that starts with a letter or digit, so that their CLI never reads
// it as a flag. Both are wider than a model as callers see it
// (caller.ValidModel): the agent runs with such a model, but its node does
// not show it to callers.
func validModelChoice(rt, model string) bool {
	if model == "" || !utf8.ValidString(model) || utf8.RuneCountInString(model) > maxModelChoice {
		return false
	}
	for i, r := range model {
		if !unicode.IsPrint(r) {
			return false
		}
		if rt != "acp" && (unicode.IsSpace(r) || i == 0 && !unicode.IsLetter(r) && !unicode.IsDigit(r)) {
			return false
		}
	}
	return true
}

// errModelChoice is the error for a model an agent of runtime rt cannot
// take (validModelChoice).
func errModelChoice(rt, model string) error {
	if rt == "acp" {
		return fmt.Errorf("-model %q: use up to %d printable characters, as the agent lists the model", model, maxModelChoice)
	}
	return fmt.Errorf("-model %q: %s takes one word of up to %d printable characters, without spaces, starting with a letter or digit", model, rt, maxModelChoice)
}

// checkModel checks a model the owner gives an agent of runtime rt. Which
// models the runtime offers is its own to say when it runs: an acp agent
// lists them in its sessions (acpRuntime.chooseModel).
func checkModel(rt, model string) error {
	switch {
	case model == "":
		return nil
	case !takesModel(rt):
		return errNoModel(rt)
	case !validModelChoice(rt, model):
		return errModelChoice(rt, model)
	}
	return nil
}

// runModel is the model a run of runtime rt asks for: the owner's choice
// (agentConfig.Model), else the one d sets for rt (modelOn), else "" for
// the runtime's default.
func runModel(model string, d *agentDefinition, rt string) string {
	if model != "" {
		return model
	}
	return d.modelOn(rt)
}

// modelOn is the model an agent of runtime rt with definition d asks its
// runtime for: the model d sets when rt is the runtime d was written for,
// else "" (the runtime's default, which agentiscaled does not know: the
// runtime picks it when it runs, from the owner's settings, say).
func (d *agentDefinition) modelOn(rt string) string {
	if d == nil || d.WrittenFor != rt {
		return ""
	}
	return d.Model
}

// ignoredOn names the settings of d that runtime rt ignores because d was
// written for another runtime; empty when it ignores none.
func (d *agentDefinition) ignoredOn(rt string) []string {
	if d.WrittenFor == rt {
		return nil
	}
	var names []string
	if d.Model != "" {
		names = append(names, "model")
	}
	if d.Tools != nil {
		names = append(names, "tools")
	}
	if len(d.DisallowedTools) > 0 {
		names = append(names, "disallowedTools")
	}
	if d.ReasoningEffort != "" {
		names = append(names, "model_reasoning_effort")
	}
	if d.ReadOnly {
		names = append(names, "sandbox_mode")
	}
	return names
}
