package skills

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The repository root is the agentiscale plugin, in two layouts that share
// skills/: Agent Plugins 1.0 (plugin.json and mcp.json, read by Codex,
// Cursor, GitHub Copilot and others) and Claude Code's
// (.claude-plugin/plugin.json, whose server is mcp.json's with a data_dir
// setting).
const pluginRoot = ".."

const (
	agentPluginsSchema    = "https://agent-plugins.org/schemas/1.0.0/plugin.schema.json"
	agentPluginsMCPSchema = "https://agent-plugins.org/schemas/1.0.0/mcp.schema.json"
)

// agentPluginsFields are the fields of an Agent Plugins 1.0 manifest: the
// object is closed, and a client rejects a plugin with a field outside it.
var agentPluginsFields = []string{"$schema", "name", "version", "description", "author", "homepage", "repository", "license", "keywords", "extensions"}

// agentPluginsName is the 1.0 name rule but for its other half, no "--" or
// "..", which RE2 cannot say and checkPluginName checks apart.
var agentPluginsName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?$`)

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(pluginRoot, path))
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return v
}

func TestAgentPluginManifest(t *testing.T) {
	m := readJSON(t, "plugin.json")
	for k := range m {
		if !slices.Contains(agentPluginsFields, k) {
			t.Errorf("plugin.json: %q is not an Agent Plugins 1.0 field", k)
		}
	}
	if m["$schema"] != agentPluginsSchema {
		t.Errorf("plugin.json $schema = %v, want %s", m["$schema"], agentPluginsSchema)
	}
	name, _ := m["name"].(string)
	if len(name) > 64 || !agentPluginsName.MatchString(name) || strings.Contains(name, "--") || strings.Contains(name, "..") {
		t.Errorf("plugin.json name %q breaks the Agent Plugins name rule", name)
	}
	if author, ok := m["author"].(map[string]any); ok {
		for k, v := range author {
			if _, ok := v.(string); !ok || !slices.Contains([]string{"name", "email", "url"}, k) {
				t.Errorf("plugin.json author.%s: only string name, email and url are allowed", k)
			}
		}
	}
	// A release's version comes from the marketplace entry that pins its
	// tag. One written here would go stale between releases, and Claude
	// Code would keep its users on it.
	if _, ok := m["version"]; ok {
		t.Error("plugin.json sets version; the marketplace entry carries it")
	}
}

func TestAgentPluginMCP(t *testing.T) {
	m := readJSON(t, "mcp.json")
	if len(m) != 2 || m["$schema"] != agentPluginsMCPSchema || m["mcpServers"] == nil {
		t.Errorf("mcp.json must hold only $schema %s and mcpServers, got %v", agentPluginsMCPSchema, m)
	}
	// The server `agentiscaled up` adds to a client for the default data
	// directory, under the same name.
	want := map[string]any{"agentiscale": map[string]any{
		"type":    "stdio",
		"command": "agentiscaled",
		"args":    []any{"mcp"},
	}}
	if !reflect.DeepEqual(m["mcpServers"], want) {
		t.Errorf("mcp.json mcpServers = %v, want %v", m["mcpServers"], want)
	}
}

func TestClaudePluginManifest(t *testing.T) {
	claude := readJSON(t, ".claude-plugin/plugin.json")
	portable := readJSON(t, "plugin.json")
	delete(portable, "$schema")
	for k, v := range portable {
		if !reflect.DeepEqual(claude[k], v) {
			t.Errorf(".claude-plugin/plugin.json %s = %v, plugin.json has %v", k, claude[k], v)
		}
	}
	for k := range claude {
		if _, ok := portable[k]; !ok && k != "mcpServers" && k != "userConfig" {
			t.Errorf(".claude-plugin/plugin.json sets %q, which plugin.json lacks", k)
		}
	}
	// Claude Code's server is mcp.json's with the data_dir setting, which
	// `agentiscaled up` sets for a node outside the default data
	// directory. Empty, it leaves AGENTISCALE_DATA_DIR to count.
	servers, _ := readJSON(t, "mcp.json")["mcpServers"].(map[string]any)
	server, _ := servers["agentiscale"].(map[string]any)
	want := map[string]any{"agentiscale": map[string]any{}}
	for k, v := range server {
		want["agentiscale"].(map[string]any)[k] = v
	}
	want["agentiscale"].(map[string]any)["env"] = map[string]any{"AGENTISCALE_PLUGIN_DATA_DIR": "${user_config.data_dir}"}
	if !reflect.DeepEqual(claude["mcpServers"], want) {
		t.Errorf(".claude-plugin/plugin.json mcpServers = %v, want %v", claude["mcpServers"], want)
	}
	option, _ := claude["userConfig"].(map[string]any)["data_dir"].(map[string]any)
	if option["type"] != "string" || option["default"] != "" || option["required"] == true {
		t.Errorf("userConfig.data_dir = %v, want an optional string, empty by default", option)
	}
}

// TestPluginSkills checks that each folder of skills/ is a skill whose name
// is its folder's, as the Agent Skills specification requires.
func TestPluginSkills(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join(pluginRoot, "skills"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(pluginRoot, "skills", e.Name(), "SKILL.md"))
		if err != nil {
			t.Errorf("skills/%s: %v", e.Name(), err)
			continue
		}
		front, _, ok := strings.Cut(strings.TrimPrefix(string(b), "---\n"), "\n---\n")
		if !ok || !strings.HasPrefix(string(b), "---\n") || !strings.Contains("\n"+front+"\n", "\nname: "+e.Name()+"\n") {
			t.Errorf("skills/%s/SKILL.md: front matter must name the skill %s", e.Name(), e.Name())
		}
	}
}

// TestClaudeValidatesPlugin runs `claude plugin validate` on the plugin
// with the Claude Code CLI in AGENTISCALE_TEST_CLAUDE:
//
//	AGENTISCALE_TEST_CLAUDE=$(command -v claude) go test ./skills -run TestClaudeValidatesPlugin -v
func TestClaudeValidatesPlugin(t *testing.T) {
	command := os.Getenv("AGENTISCALE_TEST_CLAUDE")
	if command == "" {
		t.Skip("set AGENTISCALE_TEST_CLAUDE to a Claude Code CLI")
	}
	root, err := filepath.Abs(pluginRoot)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	cmd := exec.Command(command, "plugin", "validate", root)
	cmd.Dir = home
	cmd.Env = append(os.Environ(), "HOME="+home, "CLAUDE_CONFIG_DIR="+filepath.Join(home, ".claude"))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("claude plugin validate: %v\n%s", err, out.String())
	}
	// Claude Code reads the server from mcp.json and the skill from skills/.
	for _, want := range []string{`mcpServers: agentiscale stdio agentiscaled ["mcp"]`, "skills: agentiscale:agentiscale"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("claude plugin validate does not list %q:\n%s", want, out.String())
		}
	}
}
