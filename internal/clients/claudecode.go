package clients

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/skills"
	"golang.org/x/mod/semver"
)

// claudeCode is Claude Code as an agent client. It connects through the
// agentiscale plugin, which brings the agentiscale skill and an MCP server
// that runs `agentiscale mcp`, rather than through an
// MCP entry of its own: connecting installs the plugin from the
// whiteredhouse marketplace, and disconnecting uninstalls it.
type claudeCode struct {
	// command is the claude CLI, "" when it is not on PATH.
	command string
}

func newClaudeCode() *claudeCode { return &claudeCode{command: ClaudeCLI()} }

// ClaudeCLI finds the claude CLI on PATH, or answers ""; tests replace it.
var ClaudeCLI = func() string {
	path, _ := exec.LookPath("claude")
	return path
}

func (c *claudeCode) id() string      { return "claude" }
func (c *claudeCode) name() string    { return "Claude Code" }
func (c *claudeCode) installed() bool { return c.command != "" }

// pluginEntry is the MCP server the agentiscale plugin adds, as an entry:
// `agentiscale mcp`.
func pluginEntry(p claudePlugin) mcpEntry {
	return mcpEntry{Command: Command, Args: []string{"mcp"}, Plugin: p.ID, Disabled: !p.Enabled}
}

// entries are the agentiscale plugins Claude Code has for the user, by id,
// as the MCP server each adds. A plugin at project or local scope reaches
// one directory only and is not listed.
func (c *claudeCode) entries(ctx context.Context) (map[string]mcpEntry, error) {
	plugins, err := claudePlugins(ctx, c.command)
	if err != nil {
		return nil, err
	}
	have := map[string]mcpEntry{}
	for _, p := range plugins {
		if agentiscalePlugin(p) {
			have[p.ID] = pluginEntry(p)
		}
	}
	return have, nil
}

// add installs the agentiscale plugin, which starts agentiscale by name.
func (c *claudeCode) add(ctx context.Context, e mcpEntry) (string, error) {
	if err := onPath(e); err != nil {
		return "", err
	}
	if err := installClaudePlugin(ctx, c.command); err != nil {
		return "", err
	}
	return "installed the agentiscale plugin, with the agentiscale skill and MCP server; new Claude Code sessions load it.", nil
}

// remove uninstalls whiteredhouse's agentiscale plugin. One synced from the
// owner's claude.ai account is removed there. One from another marketplace is
// the owner's, and can bring more than agentiscale's server: it says how to turn
// that off, or uninstall the plugin.
func (c *claudeCode) remove(ctx context.Context, name string, e mcpEntry) (string, error) {
	if marketplace := name[strings.IndexByte(name, '@')+1:]; slices.Contains([]string{"synced", "inline", "skills-dir"}, marketplace) {
		return "", fmt.Errorf("%s is not installed from a marketplace (remove one synced from claude.ai on the claude.ai plugins page)", name)
	}
	if name != agentiscalePluginID {
		if e.Disabled {
			return fmt.Sprintf("left the plugin %s as it is; it is turned off.", name), nil
		}
		return "", &stepError{
			why:  fmt.Sprintf("left %q as it is: agentiscale did not install that plugin, and uninstalling it removes everything it brings. To turn off only its agentiscale server, use /mcp in Claude Code, in each project: client list still shows the plugin as connected, and only /mcp turns the server on again. Or uninstall the plugin", name),
			step: fmt.Sprintf("    claude plugin uninstall %s --scope user\n", cli.ShellQuote(name)),
		}
	}
	if _, err := claudeCommand(ctx, c.command, 2*time.Minute, "plugin", "uninstall", name, "--scope", "user"); err != nil {
		return "", err
	}
	return fmt.Sprintf("uninstalled the agentiscale plugin %s; new Claude Code sessions no longer load it.", name), nil
}

// step is how to install the plugin by hand.
func (c *claudeCode) step(mcpEntry) string {
	return fmt.Sprintf("    claude plugin marketplace add %s\n    claude plugin install %s --scope user\n", pluginMarketplaceRepo, agentiscalePluginID)
}

// caveat says what keeps the plugin's server from starting although the
// plugin is there, or "".
func (c *claudeCode) caveat(mcpEntry) string { return notOnPath("Claude Code") }

// refresh brings the plugin with the id name up to this agentiscale's
// version when it is older and came from a marketplace, and says what it
// did, or "" when there was nothing to do. A plugin synced from claude.ai
// or loaded from a directory is the owner's to update, and so is any
// plugin with a dev build.
func (c *claudeCode) refresh(ctx context.Context, name string) string {
	marketplace := name[strings.IndexByte(name, '@')+1:]
	if slices.Contains([]string{"synced", "inline", "skills-dir"}, marketplace) {
		return ""
	}
	plugins, err := claudePlugins(ctx, c.command)
	if err != nil {
		return ""
	}
	i := slices.IndexFunc(plugins, func(p claudePlugin) bool { return p.ID == name })
	if i < 0 || !olderVersion(plugins[i].Version, Release) {
		return ""
	}
	version := plugins[i].Version
	_, err = claudeCommand(ctx, c.command, 2*time.Minute, "plugin", "marketplace", "update", marketplace)
	if err == nil {
		_, err = claudeCommand(ctx, c.command, 2*time.Minute, "plugin", "update", name, "--scope", "user")
	}
	if ctx.Err() != nil {
		return ""
	}
	if err != nil {
		return fmt.Sprintf("the agentiscale plugin is at %s, older than this agentiscale (%s), and did not update: %v. Run 'claude plugin update %s' later.", version, Release, err, name)
	}
	p, ok := claudeAgentiscalePlugin(ctx, c.command)
	switch {
	case !ok:
		return "updated the agentiscale plugin, but claude plugin list no longer shows it turned on. Check it with 'claude plugin list'."
	case olderVersion(p.Version, Release):
		// The marketplace may not have this release yet.
		return fmt.Sprintf("the agentiscale plugin is at %s, older than this agentiscale (%s); %s does not offer a newer one yet. Run 'claude plugin update %s' later.", p.Version, Release, marketplace, name)
	}
	return fmt.Sprintf("updated the agentiscale plugin to %s; new Claude Code sessions load it.", p.Version)
}

// claudePlugin is a plugin as `claude plugin list --json` lists it.
type claudePlugin struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Scope   string `json:"scope"`
	Enabled bool   `json:"enabled"`
}

// The marketplace that serves the agentiscale plugin, and the plugin's id
// in it.
const (
	pluginMarketplaceRepo = "whiteredhouse/agent-plugins"
	pluginMarketplace     = "whiteredhouse"
	agentiscalePluginID   = skills.AgentiscaleName + "@" + pluginMarketplace
)

// claudeCommand runs Claude Code's command with args and returns what it
// printed, with what it said on standard error in the error.
func claudeCommand(ctx context.Context, command string, timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
		return nil, fmt.Errorf("claude %s: %w", strings.Join(args, " "), err)
	}
	return b, nil
}

// claudePlugins are the plugins Claude Code, run as command, lists.
func claudePlugins(ctx context.Context, command string) ([]claudePlugin, error) {
	b, err := claudeCommand(ctx, command, 15*time.Second, "plugin", "list", "--json")
	if err != nil {
		return nil, err
	}
	var plugins []claudePlugin
	if err := json.Unmarshal(b, &plugins); err != nil {
		return nil, fmt.Errorf("claude plugin list --json: %w", err)
	}
	return plugins, nil
}

// agentiscalePlugin tells whether p is an agentiscale plugin everywhere the
// user runs Claude Code: installed from whichever marketplace at user
// scope, or synced from their claude.ai account (id agentiscale@synced,
// with no install record). A plugin at project or local scope reaches one
// directory only.
func agentiscalePlugin(p claudePlugin) bool {
	return strings.HasPrefix(p.ID, skills.AgentiscaleName+"@") && p.Scope != "project" && p.Scope != "local"
}

// ClaudeHasPlugin tells whether Claude Code, run as command, has the
// agentiscale plugin turned on.
func ClaudeHasPlugin(ctx context.Context, command string) bool {
	_, ok := claudeAgentiscalePlugin(ctx, command)
	return ok
}

// claudeAgentiscalePlugin is the agentiscale plugin of Claude Code, run as
// command, when one is turned on (agentiscalePlugin). A CLI that cannot
// say counts as no plugin, so up goes on as before.
func claudeAgentiscalePlugin(ctx context.Context, command string) (claudePlugin, bool) {
	plugins, err := claudePlugins(ctx, command)
	if err != nil {
		return claudePlugin{}, false
	}
	i := slices.IndexFunc(plugins, func(p claudePlugin) bool { return agentiscalePlugin(p) && p.Enabled })
	if i < 0 {
		return claudePlugin{}, false
	}
	return plugins[i], true
}

// installClaudePlugin installs the agentiscale plugin for the user's
// Claude Code, run as command, from the whiteredhouse marketplace, which it
// adds first. Both steps leave what is there already as it is.
func installClaudePlugin(ctx context.Context, command string) error {
	if _, err := claudeCommand(ctx, command, 2*time.Minute, "plugin", "marketplace", "add", pluginMarketplaceRepo); err != nil {
		return err
	}
	if _, err := claudeCommand(ctx, command, 2*time.Minute, "plugin", "install", agentiscalePluginID, "--scope", "user"); err != nil {
		return err
	}
	if _, ok := claudeAgentiscalePlugin(ctx, command); !ok {
		return fmt.Errorf("claude plugin list does not show it after the install")
	}
	return nil
}

// olderVersion tells whether release version v is older than than.
// Anything that is not a release version, such as dev, is not older.
func olderVersion(v, than string) bool {
	v, than = "v"+strings.TrimPrefix(v, "v"), "v"+strings.TrimPrefix(than, "v")
	return semver.IsValid(v) && semver.IsValid(than) && semver.Compare(v, than) < 0
}
