// Package agentrules holds the rules that decide whether the node runs an
// agent: how it reads an agent's definition (ParseDefinition), and which
// agents it runs on a machine of their own (CheckOwnVM). The node itself goes
// by them, so a program that prepares an agent for a node, and checks it with
// the version that node runs, can't come to another answer.
package agentrules

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"go.yaml.in/yaml/v3"
)

// MaxDefinitionSize bounds an agent definition file, in bytes. Its instructions
// go to the runtime as one argument, which Linux limits to 128 KiB.
const MaxDefinitionSize = 96 << 10

// Definition is a subagent definition that a hosted agent takes its
// role from (-definition): a Claude Code agent file (Markdown with YAML
// front matter, as in .claude/agents), an OpenCode one (the same, with a
// mode, as in .opencode/agent) or a Codex agent file (TOML, as in
// .codex/agents). Its instructions are added to the system prompt of every
// task the agent runs. Its model and tool settings apply only when the
// agent's runtime is the one the file was written for, and only ever narrow
// what the agent's policy allows.
type Definition struct {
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

// ParseDefinition reads the agent definition b, whose format is its file's
// extension: "md" for a Claude Code or OpenCode agent file, "toml" for a
// Codex one.
func ParseDefinition(format string, b []byte) (d *Definition, err error) {
	if len(b) > MaxDefinitionSize {
		return nil, fmt.Errorf("larger than %d KiB", MaxDefinitionSize>>10)
	}
	switch format {
	case "md":
		d, err = parseClaude(b)
	case "toml":
		d, err = parseCodex(b)
	default:
		return nil, errors.New("use a Claude Code or OpenCode agent file (.md) or a Codex agent file (.toml)")
	}
	if err != nil {
		return nil, err
	}
	if d.Instructions == "" {
		return nil, errors.New("it has no instructions")
	}
	// The runtimes take these as arguments, which end at a NUL.
	args := slices.Concat([]string{d.Name, d.Description, d.Instructions, d.Model, d.ReasoningEffort}, d.Tools, d.DisallowedTools)
	if slices.ContainsFunc(args, func(s string) bool { return strings.ContainsRune(s, 0) }) {
		return nil, errors.New("it has a NUL character, which no command line can carry")
	}
	return d, nil
}

// parseClaude reads a Claude Code or OpenCode agent file: YAML
// front matter between --- lines, then the agent's system prompt.
func parseClaude(b []byte) (*Definition, error) {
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
		return &Definition{WrittenFor: "opencode", Description: oc.Description,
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
	d := &Definition{WrittenFor: "claude", Name: m.Name, Description: m.Description,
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

// parseCodex reads a Codex agent file.
func parseCodex(b []byte) (*Definition, error) {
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
	return &Definition{WrittenFor: "codex", Name: m.Name, Description: m.Description,
		Instructions: strings.TrimSpace(m.DeveloperInstructions), Model: m.Model,
		ReasoningEffort: m.ModelReasoningEffort, ReadOnly: m.SandboxMode == "read-only"}, nil
}
