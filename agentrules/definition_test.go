package agentrules

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseDefinition(t *testing.T) {
	for name, c := range map[string]struct {
		format, text string
		want         Definition
	}{
		"Claude Code": {"md", "---\r\nname: reviewer\r\ndescription: Reviews.\r\ntools: Read, Grep,\r\ndisallowedTools: [Bash]\r\nmodel: sonnet\r\n---\r\n\r\nYou review.\r\n",
			Definition{WrittenFor: "claude", Name: "reviewer", Description: "Reviews.", Instructions: "You review.", Model: "sonnet", Tools: []string{"Read", "Grep"}, DisallowedTools: []string{"Bash"}}},
		"a model it inherits": {"md", "---\nname: x\nmodel: inherit\n---\nDo x.",
			Definition{WrittenFor: "claude", Name: "x", Instructions: "Do x."}},
		"OpenCode, whose tools are its own": {"md", "---\ndescription: Reviews.\nmode: subagent\nmodel: a/b\ntools:\n  write: false\n---\nYou review.\n",
			Definition{WrittenFor: "opencode", Description: "Reviews.", Instructions: "You review.", Model: "a/b"}},
		"Codex": {"toml", "name = \"writer\"\nmodel = \"m\"\nmodel_reasoning_effort = \"high\"\nsandbox_mode = \"read-only\"\ndeveloper_instructions = \"\"\"\nYou write.\n\"\"\"\n",
			Definition{WrittenFor: "codex", Name: "writer", Instructions: "You write.", Model: "m", ReasoningEffort: "high", ReadOnly: true}},
	} {
		d, err := ParseDefinition(c.format, []byte(c.text))
		if err != nil || !reflect.DeepEqual(*d, c.want) {
			t.Errorf("%s: got %+v, %v, want %+v", name, d, err, c.want)
		}
	}
}

func TestParseDefinitionRefuses(t *testing.T) {
	for name, c := range map[string]struct{ format, text, want string }{
		"another format":         {"yaml", "name: x", ".md"},
		"no front matter":        {"md", "# A doc\n", "no front matter"},
		"unclosed front matter":  {"md", "---\nname: x\n", "no closing"},
		"tools that are a map":   {"md", "---\nname: x\ntools:\n  write: false\n---\nDo x.", "front matter"},
		"no instructions":        {"md", "---\nname: x\n---\n\n", "no instructions"},
		"broken TOML":            {"toml", "name = ", "toml"},
		"no Codex instructions":  {"toml", "name = \"x\"", "no instructions"},
		"a NUL in the text":      {"md", "---\nname: x\n---\nDo\x00x.", "NUL"},
		"a NUL as an escape":     {"md", "---\nname: \"x\\0\"\n---\nDo x.", "NUL"},
		"a NUL in a tool's name": {"md", "---\ntools: [\"Re\\0ad\"]\n---\nDo x.", "NUL"},
		"a NUL in TOML":          {"toml", "developer_instructions = \"a\\u0000b\"", "NUL"},
		"over the size":          {"md", "---\nname: x\n---\n" + strings.Repeat("x", MaxDefinitionSize), "96 KiB"},
	} {
		if d, err := ParseDefinition(c.format, []byte(c.text)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %+v, %v, want an error with %q", name, d, err, c.want)
		}
	}
	head := "---\nname: x\n---\n"
	if _, err := ParseDefinition("md", []byte(head+strings.Repeat("x", MaxDefinitionSize-len(head)))); err != nil {
		t.Errorf("at the size: %v", err)
	}
}
