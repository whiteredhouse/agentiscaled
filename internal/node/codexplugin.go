package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/whiteredhouse/agentiscaled/skills"
)

// codexPlugin is a plugin as `codex plugin list --json` lists it.
type codexPlugin struct {
	ID      string `json:"pluginId"`
	Enabled bool   `json:"enabled"`
	// Source is where the plugin's marketplace says it is. Codex gives a
	// plugin whose manifest has no version, as agentiscale's, the version
	// 1.0.0; the release is the ref here.
	Source struct {
		Ref string `json:"ref"`
	} `json:"source"`
}

// codexPluginTimeout bounds a codex command that may clone a repository.
const codexPluginTimeout = 2 * time.Minute

// codexPlugins are the agentiscale plugins, from whichever marketplace,
// that the Codex run as command has installed. One marketplace that Codex
// cannot read fails its list of them all: the plugins are then those of
// whiteredhouse's marketplace, if that one can be read, beside the error. It
// fails with a Codex from before plugins.
func codexPlugins(ctx context.Context, command string) ([]codexPlugin, error) {
	plugins, err := listCodexPlugins(ctx, command)
	if err != nil {
		plugins, _ = listCodexPlugins(ctx, command, "--marketplace", pluginMarketplace)
	}
	return plugins, err
}

func listCodexPlugins(ctx context.Context, command string, args ...string) ([]codexPlugin, error) {
	b, err := runCodex(ctx, command, 30*time.Second, append([]string{"plugin", "list", "--json"}, args...)...)
	if err != nil {
		return nil, err
	}
	var list struct {
		Installed []codexPlugin `json:"installed"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("codex plugin list --json: %w", err)
	}
	return slices.DeleteFunc(list.Installed, func(p codexPlugin) bool {
		return !strings.HasPrefix(p.ID, skills.AgentiscaleName+"@")
	}), nil
}

// codexHasPlugin tells whether the Codex run as command has an agentiscale
// plugin turned on. A Codex that cannot say counts as having none, so up
// goes on as before.
func codexHasPlugin(ctx context.Context, command string) bool {
	plugins, _ := codexPlugins(ctx, command)
	return slices.ContainsFunc(plugins, func(p codexPlugin) bool { return p.Enabled })
}

// isCodexPlugin tells a plugin's id from a server's name in config.toml,
// which has no @.
func isCodexPlugin(name string) bool { return strings.Contains(name, "@") }

// withPlugins adds the agentiscale plugins to have, the servers that
// `codex mcp list` lists, each by its id as the MCP server it brings.
// `codex mcp list` lists a plugin's server too, by the server's name, as if
// config.toml had it: that one is left out. It fails when there is such a
// server and Codex cannot say which plugin it is of, since it would pass for
// config.toml's.
func (c *codexClient) withPlugins(ctx context.Context, have map[string]mcpEntry) error {
	plugins, err := codexPlugins(ctx, c.command)
	for n, e := range have {
		if _, ok := e.Env["PLUGIN_ROOT"]; !ok || !strings.HasPrefix(filepath.Base(e.Command), clientCommand) {
			continue
		}
		if len(plugins) > 0 {
			delete(have, n)
		} else if err != nil {
			return fmt.Errorf("a plugin brings its server %q, and %s", n, strings.Join(strings.Fields(err.Error()), " "))
		}
	}
	if len(plugins) == 0 {
		return nil
	}
	// Codex starts config.toml's server in place of a plugin's of the same
	// name, also when config.toml turns it off.
	_, shadowed := have[skills.AgentiscaleName]
	for _, p := range plugins {
		have[p.ID] = mcpEntry{Command: clientCommand, Args: []string{"mcp"}, Disabled: !p.Enabled, Shadowed: shadowed}
	}
	return nil
}

// takesPlugin tells whether connecting the server name with e may install
// the agentiscale plugin: its server is named agentiscale and reaches the
// current node.
func takesPlugin(name string, e mcpEntry) bool {
	return name == skills.AgentiscaleName && follows(e)
}

// bringsPlugin tells whether connecting the node in dataDir is about to
// install the agentiscale plugin, with the skill: it adds an entry for the
// node (entryToKeep), the node is current, and agentiscale is on PATH.
func (c *codexClient) bringsPlugin(ctx context.Context, dataDir string) bool {
	if !c.installed() {
		return false
	}
	name, e := clientEntryName(dataDir), mcpEntryFor(clientCommand, dataDir)
	if !takesPlugin(name, e) || clientOnPath(e) != nil {
		return false
	}
	have, err := c.entries(ctx)
	if err != nil {
		return false
	}
	_, taken := have[name]
	return !taken && entryToKeep(have, e, dataDir) == ""
}

// installPlugin installs the agentiscale plugin from the whiteredhouse
// marketplace, which it adds first. Adding a marketplace that Codex already
// has keeps Codex's copy of it, which can be from before the plugin, or from
// before Codex could read its entry, so it is upgraded too.
func (c *codexClient) installPlugin(ctx context.Context, e mcpEntry) error {
	if err := clientOnPath(e); err != nil {
		return err
	}
	if _, err := runCodex(ctx, c.command, codexPluginTimeout, "plugin", "marketplace", "add", pluginMarketplaceRepo); err != nil {
		return err
	}
	_, stale := runCodex(ctx, c.command, codexPluginTimeout, "plugin", "marketplace", "upgrade", pluginMarketplace)
	if _, err := runCodex(ctx, c.command, codexPluginTimeout, "plugin", "add", agentiscalePluginID); err != nil {
		if stale != nil {
			// The copy could not be upgraded, which is why it may have no
			// such plugin.
			return stale
		}
		return err
	}
	if !codexHasPlugin(ctx, c.command) {
		if _, err := codexPlugins(ctx, c.command); err != nil {
			return err
		}
		return errors.New("codex plugin list does not show it after the install")
	}
	return nil
}

// refresh brings the plugin with the id name up to this agentiscaled's
// release when whiteredhouse's marketplace, as Codex last read it, has an
// older one, and says what it did, or "" when there was nothing to do.
// Upgrading the marketplace upgrades the plugins installed from it. Another
// marketplace is the owner's to upgrade, and a server in config.toml has no
// version.
func (c *codexClient) refresh(ctx context.Context, name string) string {
	if name != agentiscalePluginID {
		return ""
	}
	release := func() (string, bool) {
		plugins, _ := codexPlugins(ctx, c.command)
		i := slices.IndexFunc(plugins, func(p codexPlugin) bool { return p.ID == name })
		if i < 0 {
			return "", false
		}
		return strings.TrimPrefix(plugins[i].Source.Ref, "v"), true
	}
	before, ok := release()
	if !ok || !olderVersion(before, ReleaseVersion) {
		return ""
	}
	later := fmt.Sprintf("Run 'codex plugin marketplace upgrade %s' later.", pluginMarketplace)
	_, err := runCodex(ctx, c.command, codexPluginTimeout, "plugin", "marketplace", "upgrade", pluginMarketplace)
	if ctx.Err() != nil {
		return ""
	}
	if err != nil {
		return fmt.Sprintf("the agentiscale plugin is at %s, older than this agentiscaled (%s), and did not update: %s. %s", before, ReleaseVersion, firstLine(err), later)
	}
	now, ok := release()
	switch {
	case !ok:
		return "updated the agentiscale plugin, but codex plugin list no longer shows it. Check it with 'codex plugin list'."
	case olderVersion(now, ReleaseVersion):
		// The marketplace may not have this release yet.
		return fmt.Sprintf("the agentiscale plugin is at %s, older than this agentiscaled (%s); %s does not offer a newer one yet. %s", now, ReleaseVersion, pluginMarketplace, later)
	}
	return fmt.Sprintf("updated the agentiscale plugin to %s; new Codex sessions load it.", now)
}

// caveat says what keeps the server found from starting although Codex has
// it, or "": the plugin's server is started by name, from PATH.
func (c *codexClient) caveat(found string) string {
	if !isCodexPlugin(found) {
		return ""
	}
	return notOnPath("Codex")
}

// firstLine is the first line of err's message, for a sentence.
func firstLine(err error) string {
	line, _, _ := strings.Cut(err.Error(), "\n")
	return strings.TrimRight(line, ".: ")
}
