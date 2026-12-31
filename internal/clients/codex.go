package clients

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/cli"
)

// codexClient is the Codex CLI, configured through its own commands, which
// keep the rest of its config.toml as it is. It connects through the
// agentiscale plugin, which brings the agentiscale skill and MCP server
// (codexplugin.go), and through an entry of its own, with `codex mcp add`,
// where the plugin does not install, such as in a Codex from before plugins.
type codexClient struct {
	command string // codex, as found on PATH; empty if not installed
	home    string // CODEX_HOME, where config.toml is
	// noPlugin is set once the plugin did not install.
	noPlugin bool
}

func newCodexClient() *codexClient {
	c := &codexClient{home: os.Getenv("CODEX_HOME")}
	if path, err := exec.LookPath("codex"); err == nil {
		c.command = path
	}
	if c.home == "" {
		if home, err := os.UserHomeDir(); err == nil {
			c.home = filepath.Join(home, ".codex")
		}
	}
	return c
}

func (c *codexClient) id() string      { return "codex" }
func (c *codexClient) name() string    { return "Codex CLI" }
func (c *codexClient) installed() bool { return c.command != "" }

func (c *codexClient) run(ctx context.Context, args ...string) ([]byte, error) {
	return runCodex(ctx, c.command, 30*time.Second, args...)
}

// runCodex runs the codex command with args and returns what it printed,
// with what it said on standard error in the error.
func runCodex(ctx context.Context, command string, timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, command, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if i := strings.LastIndex(msg, "\n"); i >= 0 && strings.HasPrefix(msg, "WARNING") {
			msg = msg[i+1:]
		}
		return nil, fmt.Errorf("codex %s: %w: %s", strings.Join(args[:2], " "), err, msg)
	}
	return stdout, nil
}

func (c *codexClient) entries(ctx context.Context) (map[string]mcpEntry, error) {
	b, err := c.run(ctx, "mcp", "list", "--json")
	if err != nil {
		return nil, err
	}
	var list []struct {
		Name      string `json:"name"`
		Enabled   *bool  `json:"enabled"`
		Transport struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
			// EnvVars are names, or {"name": ..., "source": ...}.
			EnvVars []json.RawMessage `json:"env_vars"`
		} `json:"transport"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("codex mcp list --json: %w", err)
	}
	have := map[string]mcpEntry{}
	for _, s := range list {
		var forwarded []string
		for _, raw := range s.Transport.EnvVars {
			var name string
			var named struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(raw, &name) != nil {
				if err := json.Unmarshal(raw, &named); err != nil {
					return nil, fmt.Errorf("codex mcp list --json: %s env_vars: %w", s.Name, err)
				}
				name = named.Name
			}
			forwarded = append(forwarded, name)
		}
		have[s.Name] = mcpEntry{
			Command:   s.Transport.Command,
			Args:      s.Transport.Args,
			Env:       s.Transport.Env,
			Forwarded: forwarded,
			Disabled:  s.Enabled != nil && !*s.Enabled,
		}
	}
	if err := c.withPlugins(have); err != nil {
		return nil, err
	}
	return have, nil
}

// add installs the agentiscale plugin, or, when that fails, adds e to
// config.toml.
func (c *codexClient) add(ctx context.Context, e mcpEntry) (string, error) {
	backup, err := c.backup()
	if err != nil {
		return "", err
	}
	before := ""
	if backup != "" {
		before = fmt.Sprintf(" (config.toml before: %s)", backup)
	}
	err = c.installPlugin(ctx, e)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err == nil {
		return "installed the agentiscale plugin, with the agentiscale skill and MCP server" + before + "; new Codex sessions load it.", nil
	}
	c.noPlugin = true
	why := fmt.Sprintf(" The agentiscale plugin did not install: %s. To try it again, run 'agentiscale client disconnect codex', then 'agentiscale client connect codex'.", firstLine(err))
	if _, err := c.run(ctx, append([]string{"mcp", "add", serverName, "--", e.Command}, e.Args...)...); err != nil {
		return "", err
	}
	return fmt.Sprintf("added %q with codex mcp add%s; new Codex sessions have it.%s", serverName, before, why), nil
}

// remove removes the server named name from config.toml, or uninstalls
// whiteredhouse's agentiscale plugin, which has no other server. Any other
// plugin is the owner's: uninstalling it could remove other tools, so it says
// how to turn off the one server. codex mcp remove succeeds for a server it
// does not find in config.toml, so it looks again afterwards.
func (c *codexClient) remove(ctx context.Context, name string, e mcpEntry) (string, error) {
	if e.Plugin != "" && e.Plugin != agentiscalePluginID {
		if e.Disabled || e.Idle {
			return fmt.Sprintf("left the plugin %s as it is; Codex does not start its server.", e.Plugin), nil
		}
		return "", &stepError{
			why:  fmt.Sprintf("left %s as it is: agentiscale did not install that plugin, and uninstalling it removes everything it brings. To turn off only this server, set in Codex's config.toml", entryLabel(name, e)),
			step: fmt.Sprintf("    [plugins.%q.mcp_servers.%s]\n    enabled = false\n", e.Plugin, name),
		}
	}
	backup, err := c.backup()
	if err != nil {
		return "", err
	}
	did, args := fmt.Sprintf("removed %q with codex mcp remove", name), []string{"mcp", "remove", name}
	if e.Plugin != "" {
		did, args = "uninstalled the agentiscale plugin "+e.Plugin, []string{"plugin", "remove", e.Plugin}
	}
	if _, err := c.run(ctx, args...); err != nil {
		return "", err
	}
	have, err := c.entries(ctx)
	if err != nil {
		return "", fmt.Errorf("could not check that Codex is disconnected (%w)", err)
	}
	// A plugin's server may have taken the place of the one removed.
	if now, still := have[name]; still && now.Plugin == e.Plugin {
		return "", fmt.Errorf("Codex still has %s", entryLabel(name, e))
	}
	if backup != "" {
		did += fmt.Sprintf(" (config.toml before: %s)", backup)
	}
	return did + ".", nil
}

// backup copies config.toml before a change, if there is one.
func (c *codexClient) backup() (string, error) {
	if c.home == "" {
		return "", nil
	}
	cfg := filepath.Join(c.home, "config.toml")
	if _, err := os.Stat(cfg); err != nil {
		return "", nil
	}
	backup, err := backupFile(cfg)
	if err != nil {
		return "", fmt.Errorf("back up %s: %w", cfg, err)
	}
	return backup, nil
}

func (c *codexClient) step(e mcpEntry) string {
	if !c.noPlugin {
		return fmt.Sprintf("    codex plugin marketplace add %s\n    codex plugin marketplace upgrade %s\n    codex plugin add %s\n", pluginMarketplaceRepo, pluginMarketplace, agentiscalePluginID)
	}
	quoted := []string{cli.ShellQuote(e.Command)}
	for _, a := range e.Args {
		quoted = append(quoted, cli.ShellQuote(a))
	}
	return fmt.Sprintf("    codex mcp add %s -- %s\n", serverName, strings.Join(quoted, " "))
}
