package node

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/whiteredhouse/agentiscaled/internal/caller"
)

const claudeAgentFile = `---
name: security-reviewer
description: "Use for security review: auth, input handling and secrets."
tools: Read, Grep, Bash, mcp__docs__search
model: sonnet
---

# Security reviewer

You review code for "security" bugs.
`

const codexAgentFile = `name = "docs-writer"
description = "Use to write and edit user docs."
model = "gpt-5-codex"
model_reasoning_effort = "high"
sandbox_mode = "read-only"
developer_instructions = """
# Docs writer

You write docs. Quote \"exactly\".
"""
`

func writeDefinition(t *testing.T, root, rel, content string) string {
	t.Helper()
	path := filepath.Join(root, rel)
	write(t, path, content)
	return path
}

func TestLoadDefinition(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	d, err := loadDefinition(writeDefinition(t, root, ".claude/agents/security-reviewer.md", claudeAgentFile))
	if err != nil {
		t.Fatal(err)
	}
	if d.WrittenFor != "claude" || d.Name != "security-reviewer" || d.Description != "Use for security review: auth, input handling and secrets." ||
		d.Model != "sonnet" || !slices.Equal(d.Tools, []string{"Read", "Grep", "Bash", "mcp__docs__search"}) ||
		d.Instructions != "# Security reviewer\n\nYou review code for \"security\" bugs." {
		t.Fatalf("claude definition: %+v", d)
	}
	d, err = loadDefinition(writeDefinition(t, root, ".codex/agents/docs-writer.toml", codexAgentFile))
	if err != nil {
		t.Fatal(err)
	}
	if d.WrittenFor != "codex" || d.Name != "docs-writer" || d.Model != "gpt-5-codex" || d.ReasoningEffort != "high" || !d.ReadOnly ||
		d.Instructions != "# Docs writer\n\nYou write docs. Quote \"exactly\"." {
		t.Fatalf("codex definition: %+v", d)
	}

	for name, content := range map[string]string{
		"no-front.md":   "# Just a doc\n",
		"unclosed.md":   "---\nname: x\n",
		"empty.md":      "---\nname: x\n---\n\n",
		"empty.toml":    `name = "x"`,
		"broken.toml":   `name = `,
		"other.yaml":    "name: x",
		"inherit-ok.md": "---\nname: x\nmodel: inherit\n---\nDo x.",
	} {
		d, err := loadDefinition(writeDefinition(t, root, name, content))
		if name == "inherit-ok.md" {
			if err != nil || d.Model != "" || d.Tools != nil {
				t.Errorf("%s: %+v, %v", name, d, err)
			}
		} else if err == nil {
			t.Errorf("%s loaded", name)
		}
	}
}

func TestDefinitionRemovalIsScopedToTheService(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	first, err := saveDefinition(data, "reviewer", writeDefinition(t, t.TempDir(), "role.md", claudeAgentFile))
	if err != nil {
		t.Fatal(err)
	}
	const alias = "other/../reviewer"
	second, err := saveDefinition(data, alias, writeDefinition(t, t.TempDir(), "role.toml", codexAgentFile))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(second) != agentStateDir(data, alias) {
		t.Fatalf("definition copy %q is outside its service state", second)
	}
	if err := removeDefinitionCopies(data, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(second); !os.IsNotExist(err) {
		t.Fatalf("removed definition %s: %v", second, err)
	}
	if body, err := os.ReadFile(first); err != nil || string(body) != claudeAgentFile {
		t.Fatalf("other service's definition changed: %q, %v", body, err)
	}
}

func TestDefinitionRoot(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]string{
		"/w/proj/.claude/agents/a.md":  "/w/proj",
		"/w/proj/.codex/agents/a.toml": "/w/proj",
		"/w/proj/agents/a.md":          "",
		"/w/proj/.claude/a.md":         "",
	} {
		if got := definitionRoot(path); got != want {
			t.Errorf("definitionRoot(%s) = %q, want %q", path, got, want)
		}
	}
}

// A definition's tools only narrow what the policy allows.
func TestClaudeTools(t *testing.T) {
	t.Parallel()
	readOnly := []string{"Read", "Grep", "Glob"}
	claudeDef := &agentDefinition{WrittenFor: "claude", Tools: []string{"Read", "Bash", "mcp__docs__search"}}
	for _, tc := range []struct {
		d       *agentDefinition
		allowed []string
		want    string
		ok      bool
	}{
		{nil, nil, "", false},
		{nil, readOnly, "Read,Grep,Glob", true},
		{claudeDef, nil, "Read,Bash", true},
		{claudeDef, readOnly, "Read", true},
		{&agentDefinition{WrittenFor: "claude", Tools: []string{"Bash"}}, readOnly, "", true},
		{&agentDefinition{WrittenFor: "codex"}, readOnly, "Read,Grep,Glob", true},
		{&agentDefinition{WrittenFor: "claude"}, nil, "", false},
	} {
		got, ok := claudeTools(tc.d, tc.allowed)
		if got != tc.want || ok != tc.ok {
			t.Errorf("claudeTools(%+v, %v) = %q, %t; want %q, %t", tc.d, tc.allowed, got, ok, tc.want, tc.ok)
		}
	}
}

func TestClaudeRuntimeDefinition(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	command, record := fakeClaude(t, dir, fakeOutput{Out: claudeTurn("ok", false)})
	d, err := loadDefinition(writeDefinition(t, dir, "sec.md", claudeAgentFile))
	if err != nil {
		t.Fatal(err)
	}
	rt := &claudeRuntime{command: command, config: filepath.Join(dir, "cfg"), def: d}
	if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	args := readRecord(t, record+".args")
	for _, want := range []string{"--append-system-prompt\n# Security reviewer\n\nYou review code for \"security\" bugs.\n", "--tools\nRead,Grep\n", "--model\nsonnet\n", "--restricted\n"} {
		if !strings.Contains(args, want) {
			t.Errorf("claude arguments %q lack %q", args, want)
		}
	}
	if strings.Count(args, "--tools") != 1 {
		t.Errorf("claude arguments %q name tools more than once", args)
	}

	// A Codex agent file brings its instructions, not its Codex model.
	d, err = loadDefinition(writeDefinition(t, dir, "docs.toml", codexAgentFile))
	if err != nil {
		t.Fatal(err)
	}
	rt = &claudeRuntime{command: command, def: d, policy: agentPolicy{OwnerConfig: true, DirInstructions: true, DirSkills: true}}
	if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	args = readRecord(t, record+".args")
	if !strings.Contains(args, "--append-system-prompt\n# Docs writer") || strings.Contains(args, "--model") || strings.Contains(args, "--tools") {
		t.Errorf("claude arguments with a Codex definition: %q", args)
	}
}

func TestCodexRuntimeDefinition(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	command, record := fakeCodex(t, dir, fakeOutput{Out: codexThreadStarted, Final: "done"})
	d, err := loadDefinition(writeDefinition(t, dir, "docs.toml", codexAgentFile))
	if err != nil {
		t.Fatal(err)
	}
	rt := &codexRuntime{command: command, def: d, policy: agentPolicy{OwnerConfig: true, DirInstructions: true, DirSkills: true}}
	if out, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil || out.Text != "done" {
		t.Fatalf("run: %q, %v", out.Text, err)
	}
	args := strings.Split(readRecord(t, record+".args"), "\n")
	var instructions string
	for i, a := range args {
		if a == "-c" && i+1 < len(args) && strings.HasPrefix(args[i+1], "developer_instructions=") {
			instructions = args[i+1]
		}
	}
	var got struct {
		DeveloperInstructions string `toml:"developer_instructions"`
	}
	if _, err := toml.Decode(instructions, &got); err != nil || got.DeveloperInstructions != d.Instructions {
		t.Fatalf("developer_instructions %q decodes to %q, %v", instructions, got.DeveloperInstructions, err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"-m gpt-5-codex", `-c model_reasoning_effort="high"`, "-s read-only"} {
		if !strings.Contains(joined, want) {
			t.Errorf("codex arguments %q lack %q", joined, want)
		}
	}

	// A Claude Code agent file brings its instructions, not its model.
	d, err = loadDefinition(writeDefinition(t, dir, "sec.md", claudeAgentFile))
	if err != nil {
		t.Fatal(err)
	}
	rt.def = d
	if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	joined = strings.ReplaceAll(readRecord(t, record+".args"), "\n", " ")
	if !strings.Contains(joined, "developer_instructions=") || strings.Contains(joined, "-m sonnet") || strings.Contains(joined, "-s read-only") {
		t.Errorf("codex arguments with a Claude Code definition: %q", joined)
	}
}

func TestTOMLStringRoundTrips(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"plain", "line\nbreak\ttab", `back\slash "quote"`, "bell\x07 del\x7f", "emoji 🧠 — dash"} {
		var got struct{ V string }
		if _, err := toml.Decode("V = "+tomlString(s), &got); err != nil || got.V != s {
			t.Errorf("tomlString(%q) = %s decodes to %q, %v", s, tomlString(s), got.V, err)
		}
	}
}

// `agent add -definition` copies the definition into the agent's state and
// takes the name and directory from it, never the runtime.
func TestAgentAddDefinition(t *testing.T) {
	def := withDefaultDataDir(t)
	mesh := newStandInMesh(t, "fine")
	command := filepath.Join(t.TempDir(), "codex")
	write(t, command, "#!/bin/sh\necho codex-cli-test\n")
	if err := os.Chmod(command, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "owner-codex"))
	write(t, filepath.Join(os.Getenv("CODEX_HOME"), "auth.json"), "{}")
	if err := os.MkdirAll(def, 0o700); err != nil {
		t.Fatal(err)
	}
	pid := seedNode(t, def, mesh.srv.URL, mesh.key)
	writeSettings(t, def, settings{Control: "https://control.test", Listen: "/ip4/127.0.0.1/tcp/0", LogLevel: "info", Clients: "none", Foreground: true, PeerID: pid, MeshURL: mesh.srv.URL})
	project := t.TempDir()
	path := writeDefinition(t, project, ".codex/agents/docs-writer.toml", codexAgentFile)
	old := interactive
	interactive = func() bool { return false }
	t.Cleanup(func() { interactive = old })
	// The file's format does not pick the runtime.
	if err := RunAgent(context.Background(), []string{"add", "-y", "-definition", path, "-command", command}, io.Discard); err == nil || !strings.Contains(err.Error(), "runtime") {
		t.Fatalf("add without a runtime: %v", err)
	}
	var out bytes.Buffer
	if err := RunAgent(context.Background(), []string{"add", "codex", "-y", "-definition", path, "-command", command}, &out); err != nil {
		t.Fatalf("add: %v\n%s", err, &out)
	}
	if strings.Contains(out.String(), "ignores") {
		t.Errorf("a Codex agent file on codex warned:\n%s", &out)
	}
	s, _ := loadSettings(def)
	if len(s.Agents) != 1 {
		t.Fatalf("agents: %+v", s.Agents)
	}
	a := s.Agents[0]
	if a.Runtime != "codex" || a.Name != "docs-writer" || a.Description != "" || a.Dir != project || a.Definition != definitionCopyFor(t, def, "docs-writer", path) {
		t.Fatalf("agent: %+v", a)
	}
	// The node runs it with its own copy, out of the agent's directory, and
	// its card has the copy's description.
	copyPath := a.Definition
	if b, err := os.ReadFile(copyPath); err != nil || string(b) != codexAgentFile {
		t.Fatalf("copy: %q, %v", b, err)
	}
	svc, err := newAgent(t.Context(), &a, def, nil, testEgress(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := svc.card(a.Name).Description; got != "Use to write and edit user docs." {
		t.Errorf("card description %q", got)
	}
	// Callers and the console see the model the file sets.
	if md := svc.activity().serviceMetadata(); svc.model != "gpt-5-codex" || md[caller.ModelMetadataKey] != "gpt-5-codex" {
		t.Errorf("model %q, metadata %v", svc.model, md)
	}
	if rt := svc.rt.(*codexRuntime); rt.def == nil || rt.def.Name != "docs-writer" {
		t.Errorf("runtime definition: %+v", rt.def)
	}
	// agent list shows the copy; a changed or deleted source changes nothing
	// until the next add.
	out.Reset()
	if err := RunAgent(context.Background(), []string{"list"}, &out); err != nil || !strings.Contains(out.String(), "DEFINITION") ||
		!strings.Contains(out.String(), filepath.Base(copyPath)) || strings.Contains(out.String(), ".codex/agents") ||
		!regexp.MustCompile(`(?m)^docs-writer +codex +\S+ +gpt-5-codex +\S+ +\S`).MatchString(out.String()) {
		t.Fatalf("list: %v\n%s", err, &out)
	}
	write(t, path, strings.Replace(codexAgentFile, "You write docs.", "You write poems.", 1))
	if d, err := loadDefinition(copyPath); err != nil || strings.Contains(d.Instructions, "poems") {
		t.Fatalf("copy after a change: %+v, %v", d, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := newAgent(t.Context(), &a, def, nil, testEgress(t)); err != nil {
		t.Fatalf("agent without its source: %v", err)
	}
	// The node reads only the copy in the agent's state, whatever the
	// settings name.
	moved := a
	moved.Definition = filepath.Join(project, "elsewhere", filepath.Base(copyPath))
	if _, err := newAgent(t.Context(), &moved, def, nil, testEgress(t)); err != nil {
		t.Fatalf("agent with another directory in its definition: %v", err)
	}
	write(t, path, codexAgentFile)
	// Flags win over the definition.
	other := t.TempDir()
	if err := RunAgent(context.Background(), []string{"add", "codex", "-y", "-definition", path, "-name", "writer", "-description", "Writes.", "-dir", other, "-command", command}, io.Discard); err != nil {
		t.Fatal(err)
	}
	s, _ = loadSettings(def)
	if a := s.Agents[1]; a.Name != "writer" || a.Description != "Writes." || a.Dir != other || a.Definition != definitionCopyFor(t, def, "writer", path) {
		t.Fatalf("agent with flags: %+v", a)
	}
	// A Claude Code agent file on codex says what codex ignores.
	sec := writeDefinition(t, project, ".claude/agents/security-reviewer.md", claudeAgentFile)
	out.Reset()
	if err := RunAgent(context.Background(), []string{"add", "codex", "-y", "-definition", sec, "-command", command}, &out); err != nil {
		t.Fatalf("add a Claude Code agent file: %v\n%s", err, &out)
	}
	if !strings.Contains(out.String(), "security-reviewer.md is a Claude Code agent file: codex ignores its model, tools") {
		t.Errorf("no warning:\n%s", &out)
	}
	if err := RunAgent(context.Background(), []string{"add", "codex", "-y", "-definition", filepath.Join(project, "missing.md")}, io.Discard); err == nil {
		t.Fatal("add with a missing definition")
	}
	// Replacing it without a definition, or removing it, drops the copy.
	if err := RunAgent(context.Background(), []string{"add", "codex", "-y", "-replace", "-name", "writer", "-dir", other, "-command", command}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(definitionCopyFor(t, def, "writer", path)); !os.IsNotExist(err) {
		t.Errorf("copy after add without a definition: %v", err)
	}
	if err := RunAgent(context.Background(), []string{"remove", "docs-writer"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(copyPath); !os.IsNotExist(err) {
		t.Errorf("copy after remove: %v", err)
	}
}

// status names the node's data directory and says nothing about tasks: an
// agent takes them while the node runs.
func TestStatusShowsDataDir(t *testing.T) {
	dir := t.TempDir()
	writeSettings(t, dir, settings{Control: "https://control.test", Agents: []agentConfig{{Runtime: "codex", Name: "helper", Dir: t.TempDir()}}})
	var out bytes.Buffer
	if err := RunStatus(context.Background(), []string{"-data-dir", dir}, &out); err != nil || !strings.Contains(out.String(), "Data:     "+dir+"\n") || strings.Contains(out.String(), "Tasks:") {
		t.Fatalf("status: %v\n%s", err, &out)
	}
}

// An agent asks for the model its definition sets only on the runtime the
// file was written for; elsewhere, and without one, it runs the runtime's
// default. agent list shows the same.
func TestAgentModelComesFromItsDefinition(t *testing.T) {
	t.Parallel()
	claude, err := parseDefinition("reviewer.md", []byte(claudeAgentFile))
	if err != nil {
		t.Fatal(err)
	}
	inherit, err := parseDefinition("inherit.md", []byte(strings.Replace(claudeAgentFile, "model: sonnet", "model: inherit", 1)))
	if err != nil {
		t.Fatal(err)
	}
	var none *agentDefinition
	for _, tc := range []struct {
		def       *agentDefinition
		rt, model string
	}{
		{claude, "claude", "sonnet"}, {claude, "codex", ""}, {claude, "acp", ""},
		{inherit, "claude", ""}, {none, "claude", ""},
	} {
		if got := tc.def.modelOn(tc.rt); got != tc.model {
			t.Errorf("%v on %s: %q, want %q", tc.def != nil, tc.rt, got, tc.model)
		}
	}

	dir := shortTempDir(t)
	agents := []agentConfig{
		{Runtime: "claude", Name: "reviewer", Dir: t.TempDir(), Definition: "/elsewhere/reviewer.md"},
		{Runtime: "codex", Name: "cross", Dir: t.TempDir(), Definition: "/elsewhere/reviewer.md"},
		{Runtime: "codex", Name: "plain", Dir: t.TempDir()},
		{Runtime: "claude", Name: "lost", Dir: t.TempDir(), Definition: "/elsewhere/lost.md"},
		{Runtime: "claude", Name: "odd", Dir: t.TempDir(), Definition: "/elsewhere/odd.md"},
	}
	for _, a := range agents[:2] {
		write(t, definitionCopy(dir, a.Name, a.Definition), claudeAgentFile)
	}
	write(t, definitionCopy(dir, "odd", "odd.md"), strings.Replace(claudeAgentFile, "model: sonnet", `model: "son net"`, 1))
	writeSettings(t, dir, settings{Control: "https://control.test", Agents: agents})
	got, err := runAgentOut(dir, "list")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if f := strings.Fields(lines[0]); len(f) < 4 || f[3] != "MODEL" {
		t.Fatalf("header: %q", lines[0])
	}
	want := map[string]string{"reviewer": "sonnet", "cross": "(default)", "plain": "(default)", "lost": "-", "odd": "-"}
	for _, line := range lines[1:] {
		f := strings.Fields(line)
		if len(f) < 4 || f[3] != want[f[0]] {
			t.Errorf("line %q, want model %q:\n%s", line, want[f[0]], got)
		}
		delete(want, f[0])
	}
	if len(want) > 0 {
		t.Errorf("no rows for %v:\n%s", want, got)
	}
}

// An agent's own model (-model) wins over its definition's, on every
// runtime that takes a model, with or without a definition (RT-CFG-4).
func TestOwnModelWinsOverTheDefinitions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d, err := loadDefinition(writeDefinition(t, dir, "sec.md", claudeAgentFile))
	if err != nil {
		t.Fatal(err)
	}
	command, record := fakeClaude(t, dir, fakeOutput{Out: claudeTurn("ok", false)})
	for _, def := range []*agentDefinition{d, nil} {
		rt := &claudeRuntime{command: command, config: filepath.Join(dir, "cfg"), def: def}
		rt.setModel("opus")
		if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
			t.Fatal(err)
		}
		if args := fakeArgs(t, record); argCount(args, "--model") != 1 || !strings.Contains(strings.Join(args, " "), "--model opus ") {
			t.Errorf("claude arguments %q", args)
		}
	}

	codex, codexRecord := fakeCodex(t, dir, fakeOutput{Out: codexThreadStarted, Final: "done"})
	cd, err := loadDefinition(writeDefinition(t, dir, "docs.toml", codexAgentFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, def := range []*agentDefinition{cd, nil} {
		rt := &codexRuntime{command: codex, def: def, policy: agentPolicy{OwnerConfig: true, DirInstructions: true, DirSkills: true}}
		rt.setModel("gpt-5")
		if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
			t.Fatal(err)
		}
		if args := fakeArgs(t, codexRecord); argCount(args, "-m") != 1 || !strings.Contains(strings.Join(args, " "), "-m gpt-5 ") {
			t.Errorf("codex arguments %q", args)
		}
	}

	opencode, opencodeRecord := fakeOpencode(t, dir, fakeOutput{Out: opencode2Events})
	r := &opencodeRuntime{command: opencode, def: &agentDefinition{WrittenFor: "opencode", Model: "anthropic/claude-sonnet-5-5", Instructions: "x"}}
	r.setModel("xai/grok-4")
	if _, err := r.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := argAfter(fakeArgs(t, opencodeRecord), "-m"); got != "xai/grok-4" {
		t.Errorf("opencode -m %q", got)
	}
}

func argCount(args []string, arg string) int {
	n := 0
	for _, a := range args {
		if a == arg {
			n++
		}
	}
	return n
}

// definitionCopyFor is the copy that the agent with key gets of source.
func definitionCopyFor(t *testing.T, dataDir, key, source string) string {
	t.Helper()
	path, err := definitionCopyOf(dataDir, key, source)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// saveDefinition copies source to the state of the agent with key, and
// gives the copy as the agent's settings name it.
func saveDefinition(dataDir, key, source string) (string, error) {
	path, err := definitionCopyOf(dataDir, key, source)
	if err != nil {
		return "", err
	}
	return path, copyDefinition(dataDir, key, source, path)
}

// Rule I7: a changed definition and the rest of the change take effect
// together, as the settings are saved. A change made by a running node or by
// the command, stopped or failing at each of its calls to the operating
// system in turn, leaves the agent whole as it was or whole as it was to be,
// and the same change made again completes it and leaves one copy.
func TestDefinitionChangesWithItsSettings(t *testing.T) {
	const before, after = "Before.", "After."
	other := strings.Replace(codexAgentFile, "You write docs.", "You write poems.", 1)
	for _, tc := range []struct {
		name, file, content string
		fixedName           bool // the copy it had is definition.toml, as made before
	}{
		{"same format", "role.toml", other, false},
		{"other format", "role.md", claudeAgentFile, false},
		{"from a fixed name", "role.toml", other, true},
	} {
		for _, inPlace := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, in place %v", tc.name, inPlace), func(t *testing.T) {
				// start makes a node whose agent two has the definition
				// before the change, and gives its data directory and the
				// change.
				start := func(t *testing.T) (def string, change func() error) {
					h, _, def := hostNode(t)
					source := writeDefinition(t, t.TempDir(), tc.file, tc.content)
					old, err := saveDefinition(def, "two", writeDefinition(t, t.TempDir(), "old.toml", codexAgentFile))
					if err != nil {
						t.Fatal(err)
					}
					if tc.fixedName {
						fixed := filepath.Join(filepath.Dir(old), "definition.toml")
						if err := os.Rename(old, fixed); err != nil {
							t.Fatal(err)
						}
						old = fixed
					}
					changeAgents(t, def, func(a []agentConfig) []agentConfig {
						a[1].Definition, a[1].Description = old, before
						return a
					})
					if _, err := reloadSaved(t, h, false); err != nil {
						t.Fatal(err)
					}
					pendingAgents.Delete(def)
					return def, func() error {
						s, err := loadSettings(def)
						if err != nil {
							t.Fatal(err)
						}
						agents := slices.Clone(s.Agents)
						agents[1].Description = after
						if agents[1].Definition, err = definitionCopyOf(def, "two", source); err != nil {
							t.Fatal(err)
						}
						definitions := map[string]string{"two": source}
						if inPlace {
							_, err = h.reload(reloadRequest{Agents: agents, Definitions: definitions, Base: agentsRevision(s.Agents)})
						} else {
							_, err = saveAndRestart(t.Context(), agentEdit{dataDir: def, saved: s, agents: agents, definitions: definitions}, io.Discard)
						}
						return err
					}
				}
				// state is the agent's description and definition, which
				// the settings name.
				state := func(def string) (description, content string) {
					s, err := loadSettings(def)
					if err != nil {
						t.Fatal(err)
					}
					b, err := os.ReadFile(definitionCopy(def, "two", s.Agents[1].Definition))
					if err != nil {
						t.Fatalf("the definition the settings name: %v", err)
					}
					return s.Agents[1].Description, string(b)
				}
				whole := func(t *testing.T, def string, err error) {
					t.Helper()
					switch description, content := state(def); {
					case description == before && content == codexAgentFile:
					case description == after && content == tc.content && err == nil:
					default:
						t.Errorf("after %v: description %q with definition\n%s", err, description, content)
					}
				}

				def, change := start(t)
				steps := recordSteps(t)
				if err := change(); err != nil {
					t.Fatal(err)
				}
				calls := slices.Clone(*steps)
				if description, _ := state(def); description != after {
					t.Fatalf("the change was not saved: %q", description)
				}
				for n := 1; n <= len(calls); n++ {
					t.Run(fmt.Sprintf("call %d (%s)", n, calls[n-1].op), func(t *testing.T) {
						def, change := start(t)
						stop := stopOnSyncFailure(t)
						was := fileSteps
						failStep(t, n)
						err := runUntilStopped(change)
						fileSteps = was
						whole(t, def, err)
						if *stop {
							// The node that stopped is gone; the change is
							// made again without one.
							s, _ := loadSettings(def)
							agents := slices.Clone(s.Agents)
							agents[1].Description = after
							source := writeDefinition(t, t.TempDir(), tc.file, tc.content)
							agents[1].Definition = definitionCopyFor(t, def, "two", source)
							_, err = saveAndRestart(t.Context(), agentEdit{dataDir: def, saved: s, agents: agents, definitions: map[string]string{"two": source}}, io.Discard)
						} else {
							err = change()
						}
						if err != nil {
							t.Fatalf("again: %v", err)
						}
						if description, content := state(def); description != after || content != tc.content {
							t.Errorf("again: description %q with definition\n%s", description, content)
						}
						if copies, _ := filepath.Glob(filepath.Join(agentStateDir(def, "two"), "definition*")); len(copies) != 1 {
							t.Errorf("copies: %q", copies)
						}
					})
				}
			})
		}
	}
}

// A definition that changed after the command checked it is refused, by a
// running node and by the command, and changes nothing.
func TestDefinitionThatChangedSinceItsCheckIsRefused(t *testing.T) {
	h, _, def := hostNode(t)
	source := writeDefinition(t, t.TempDir(), "role.toml", codexAgentFile)
	s, _ := loadSettings(def)
	agents := slices.Clone(s.Agents)
	agents[1].Definition = definitionCopyFor(t, def, "two", source)
	write(t, source, strings.Replace(codexAgentFile, "You write docs.", "You write poems.", 1))
	definitions := map[string]string{"two": source}
	_, inPlace := h.reload(reloadRequest{Agents: agents, Definitions: definitions, Base: agentsRevision(s.Agents)})
	_, restarted := saveAndRestart(t.Context(), agentEdit{dataDir: def, saved: s, agents: agents, definitions: definitions}, io.Discard)
	for _, err := range []error{inPlace, restarted} {
		if err == nil || !strings.Contains(err.Error(), "changed while this command ran") {
			t.Errorf("a definition that changed: %v", err)
		}
	}
	if now, _ := loadSettings(def); !reflect.DeepEqual(now.Agents, s.Agents) {
		t.Errorf("agents: %+v", now.Agents)
	}
	if copies, _ := filepath.Glob(filepath.Join(agentStateDir(def, "two"), "definition*")); len(copies) != 0 {
		t.Errorf("copies: %q", copies)
	}
}
