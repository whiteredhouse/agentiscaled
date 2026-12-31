package node

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// claudeCode is Claude Code as an agent client. It connects through the
// agentiscale plugin, which brings the agentiscale skill and an MCP server
// that runs `agentiscale mcp` for the current node, rather than through an
// MCP entry of its own: connecting installs the plugin from the
// whiteredhouse marketplace, and disconnecting uninstalls it.
type claudeCode struct {
	// command is the claude CLI, "" when it is not on PATH.
	command string
}

func newClaudeCode() *claudeCode { return &claudeCode{command: claudeCLI()} }

// claudeCLI finds the claude CLI on PATH, or answers ""; tests replace it.
var claudeCLI = func() string {
	path, _ := exec.LookPath("claude")
	return path
}

func (c *claudeCode) name() string    { return "Claude Code" }
func (c *claudeCode) installed() bool { return c.command != "" }

// pluginEntry is the MCP server the agentiscale plugin adds, as an entry:
// `agentiscale mcp` with no -data-dir, for the current node.
func pluginEntry(p claudePlugin) mcpEntry {
	return mcpEntry{Command: clientCommand, Args: []string{"mcp"}, Plugin: p.ID, Disabled: !p.Enabled}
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

// add installs the agentiscale plugin, whose server follows the current
// node and reaches the others too. A node that is not current gets no plugin
// of its own: it is reached through the current node's.
func (c *claudeCode) add(ctx context.Context, _ string, e mcpEntry) (string, error) {
	if !follows(e) {
		return "", errors.New("this node is not current; the agentiscale plugin, once installed for the current node, reaches this one too")
	}
	if err := clientOnPath(e); err != nil {
		return "", err
	}
	if err := installClaudePlugin(ctx, c.command); err != nil {
		return "", err
	}
	return "installed the agentiscale plugin, with the agentiscale skill and MCP server; new Claude Code sessions load it.", nil
}

// remove uninstalls whiteredhouse's agentiscale plugin. One synced from the
// owner's claude.ai account is removed there. One from another marketplace is
// the owner's, and can bring more than this node's server: it says how to turn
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
			why:  fmt.Sprintf("left %q as it is: agentiscaled did not install that plugin, and uninstalling it removes everything it brings. To turn off only its agentiscale server, use /mcp in Claude Code, in each project: client list still shows the plugin as connected, and only /mcp turns the server on again. Or uninstall the plugin", name),
			step: fmt.Sprintf("    claude plugin uninstall %s --scope user\n", shellQuote(name)),
		}
	}
	if _, err := claudeCommand(ctx, c.command, 2*time.Minute, "plugin", "uninstall", name, "--scope", "user"); err != nil {
		return "", err
	}
	return fmt.Sprintf("uninstalled the agentiscale plugin %s; new Claude Code sessions no longer load it.", name), nil
}

// replace is for entries that still start agentiscaled, which a plugin
// never does.
func (c *claudeCode) replace(context.Context, string, mcpEntry, mcpEntry) (string, error) {
	return "", errors.New("the agentiscale plugin has no command to change")
}

// step is how to install the plugin by hand. Its server reaches the
// current node, so for another node it first makes that node current.
func (c *claudeCode) step(_ string, e mcpEntry) string {
	var first string
	if !follows(e) {
		dir := ""
		if i := slices.Index(e.Args, "-data-dir"); i >= 0 && i+1 < len(e.Args) {
			dir = e.Args[i+1]
		}
		name := ""
		if cs, err := nodestate.LoadClientSettings(); err == nil && dir != "" {
			name = cs.NameOf(dir)
		}
		switch {
		case name != "":
			first = "    agentiscale context use " + shellQuote(name) + "\n"
		case dir != "":
			first = "    " + upCommand(dir) + " -use\n"
		}
	}
	return first + fmt.Sprintf("    claude plugin marketplace add %s\n    claude plugin install %s --scope user\n", pluginMarketplaceRepo, agentiscalePluginID)
}

// clientOnPath checks that a client can start the plugin's server, which
// runs agentiscale by name, from PATH, while up and client connect
// find it next to agentiscaled as well (e's command).
func clientOnPath(e mcpEntry) error {
	if _, err := exec.LookPath(clientCommand); err != nil {
		return fmt.Errorf("the agentiscale plugin starts %s from PATH, and PATH has none: add %s to PATH, then connect again", clientCommand, filepath.Dir(e.Command))
	}
	return nil
}

// caveat says what keeps the plugin's server from starting although the
// plugin is there, or "".
func (c *claudeCode) caveat(mcpEntry) string { return notOnPath("Claude Code") }

// notOnPath says that client cannot start the plugin's server when
// agentiscale is not on PATH, or "".
func notOnPath(client string) string {
	if _, err := exec.LookPath(clientCommand); err != nil {
		return fmt.Sprintf("but %s is not on PATH, so %s cannot start the plugin's server", clientCommand, client)
	}
	return ""
}

// refresh brings the plugin with the id name up to this agentiscaled's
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
	if i < 0 || !olderVersion(plugins[i].Version, ReleaseVersion) {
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
		return fmt.Sprintf("the agentiscale plugin is at %s, older than this agentiscaled (%s), and did not update: %v. Run 'claude plugin update %s' later.", version, ReleaseVersion, err, name)
	}
	p, ok := claudeAgentiscalePlugin(ctx, c.command)
	switch {
	case !ok:
		return "updated the agentiscale plugin, but claude plugin list no longer shows it turned on. Check it with 'claude plugin list'."
	case olderVersion(p.Version, ReleaseVersion):
		// The marketplace may not have this release yet.
		return fmt.Sprintf("the agentiscale plugin is at %s, older than this agentiscaled (%s); %s does not offer a newer one yet. Run 'claude plugin update %s' later.", p.Version, ReleaseVersion, marketplace, name)
	}
	return fmt.Sprintf("updated the agentiscale plugin to %s; new Claude Code sessions load it.", p.Version)
}
