package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/whiteredhouse/agentiscaled/skills"
)

// codexPluginTimeout bounds a codex command that may clone a repository.
const codexPluginTimeout = 2 * time.Minute

// Which agentiscale plugins Codex has comes from two places, and neither
// needs a marketplace that Codex can read, as `codex plugin list` needs
// every one of them:
//
//   - `codex mcp list` has the server that Codex starts, whose PLUGIN_ROOT
//     says which plugin brings it (codexPluginOf).
//   - config.toml has each installed plugin, and whether it is on
//     (codexClient.plugins).

// isCodexPlugin tells a plugin's id from a server's name in config.toml,
// which has no @.
func isCodexPlugin(name string) bool { return strings.Contains(name, "@") }

// isAgentiscalePlugin tells whether id is the agentiscale plugin's, from
// whichever marketplace.
func isAgentiscalePlugin(id string) bool { return strings.HasPrefix(id, skills.AgentiscaleName+"@") }

// codexPluginOf is the id, PLUGIN@MARKETPLACE, of the plugin whose copy is
// in root, .../plugins/cache/MARKETPLACE/PLUGIN/VERSION, or "" when root is
// not such a directory.
func codexPluginOf(root string) string {
	plugin := filepath.Dir(filepath.Clean(root))
	marketplace := filepath.Dir(plugin)
	if cache := filepath.Dir(marketplace); filepath.Base(cache) != "cache" || filepath.Base(filepath.Dir(cache)) != "plugins" {
		return ""
	}
	return filepath.Base(plugin) + "@" + filepath.Base(marketplace)
}

// plugins are the agentiscale plugins in config.toml by id, and whether each
// is on.
func (c *codexClient) plugins() (map[string]bool, error) {
	if c.home == "" {
		return nil, nil
	}
	path := filepath.Join(c.home, "config.toml")
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var cfg struct {
		Plugins map[string]struct {
			Enabled *bool `toml:"enabled"`
		} `toml:"plugins"`
	}
	if _, err := toml.Decode(string(b), &cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	plugins := map[string]bool{}
	for id, p := range cfg.Plugins {
		if isAgentiscalePlugin(id) {
			plugins[id] = p.Enabled == nil || *p.Enabled
		}
	}
	return plugins, nil
}

// hasPlugin tells whether Codex starts the agentiscale plugin's server, and so
// loads its skill as well. It asks for what Codex does and not for what its
// configuration says: a plugin that is on there can still be off as a whole
// (features.plugins), or have lost its copy. With another server in place of
// the plugin's it says no though Codex loads the skill, since a skill that
// loads twice does less harm than one that is missing.
func (c *codexClient) hasPlugin(ctx context.Context) bool {
	have, _ := c.entries(ctx)
	for id, e := range have {
		if isAgentiscalePlugin(id) && !e.Disabled && !e.Idle {
			return true
		}
	}
	return false
}

// withPlugins names the servers in have, as `codex mcp list` lists them, that
// a plugin brings by the plugin's id in place of the server's name, and adds
// the agentiscale plugins whose server Codex does not start.
func (c *codexClient) withPlugins(have map[string]mcpEntry) error {
	plugins, err := c.plugins()
	if err != nil {
		return err
	}
	// Codex starts one server of a name: config.toml's, even turned off
	// there, before a plugin's, and one plugin's before another's.
	_, taken := have[skills.AgentiscaleName]
	for n, e := range maps.Clone(have) {
		root, ok := e.Env["PLUGIN_ROOT"]
		if !ok || !strings.HasPrefix(filepath.Base(e.Command), clientCommand) {
			continue
		}
		id := codexPluginOf(root)
		if id == "" {
			return fmt.Errorf("a plugin brings its server %q, and its directory, %s, does not say which", n, root)
		}
		delete(have, n)
		// The plugin's command is its release's to change (oldClientEntry).
		e.Command = clientCommand
		e.Server = n
		have[id] = e
		delete(plugins, id)
	}
	for id, on := range plugins {
		have[id] = mcpEntry{Command: clientCommand, Args: []string{"mcp"}, Disabled: !on, Idle: on || taken}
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
	return !nameTaken(have, name) && entryToKeep(have, e, dataDir) == ""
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
	have, err := c.entries(ctx)
	if err != nil {
		return err
	}
	if have[agentiscalePluginID].Server == "" {
		return errors.New("Codex does not start its server after the install")
	}
	return nil
}

// pluginRelease is the release of whiteredhouse's plugin, as Codex last
// read the marketplace, or "" when Codex cannot say. Codex gives a plugin
// whose manifest has no version, as agentiscale's, the version 1.0.0; the
// release is the marketplace entry's ref.
func (c *codexClient) pluginRelease(ctx context.Context) string {
	b, err := c.run(ctx, "plugin", "list", "--marketplace", pluginMarketplace, "--json")
	if err != nil {
		return ""
	}
	var list struct {
		Installed []struct {
			ID     string `json:"pluginId"`
			Source struct {
				Ref string `json:"ref"`
			} `json:"source"`
		} `json:"installed"`
	}
	if json.Unmarshal(b, &list) != nil {
		return ""
	}
	for _, p := range list.Installed {
		if p.ID == agentiscalePluginID {
			return strings.TrimPrefix(p.Source.Ref, "v")
		}
	}
	return ""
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
	before := c.pluginRelease(ctx)
	if !olderVersion(before, ReleaseVersion) {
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
	now := c.pluginRelease(ctx)
	switch {
	case now == "":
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
