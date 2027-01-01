package clients

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/cli"
)

// claudeDesktop is Claude Desktop on macOS, configured through
// claude_desktop_config.json.
type claudeDesktop struct {
	path string   // claude_desktop_config.json
	apps []string // where the app may be installed
	// running tells whether the app is open, or why that cannot be
	// told; nil is never open.
	running func(context.Context) (bool, error)
}

func newClaudeDesktop() *claudeDesktop {
	c := &claudeDesktop{apps: []string{"/Applications/Claude.app"}, running: claudeDesktopRunning}
	if dir, err := os.UserConfigDir(); err == nil {
		c.path = filepath.Join(dir, "Claude", "claude_desktop_config.json")
	}
	if home, err := os.UserHomeDir(); err == nil {
		c.apps = append(c.apps, filepath.Join(home, "Applications", "Claude.app"))
	}
	return c
}

func (c *claudeDesktop) name() string { return "Claude Desktop" }
func (c *claudeDesktop) id() string   { return "claude-desktop" }
func (c *claudeDesktop) open(ctx context.Context) (bool, error) {
	if c.running == nil {
		return false, nil
	}
	return c.running(ctx)
}

// claudeDesktopRunning tells whether Claude Desktop's main process runs, from
// wherever the app is installed; its helpers run from elsewhere in the app.
// Only pgrep's "no match" (exit status 1) means it does not: a missing pgrep,
// a timeout or a failure to read the process list is an error.
func claudeDesktopRunning(ctx context.Context) (bool, error) {
	if goruntime.GOOS != "darwin" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := exec.CommandContext(ctx, "pgrep", "-q", "-f", `Claude\.app/Contents/MacOS/Claude( |$)`).Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return true, nil
	case ctx.Err() != nil:
		return false, fmt.Errorf("pgrep: %w", ctx.Err())
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return false, nil
	default:
		return false, fmt.Errorf("pgrep: %w", err)
	}
}

func (c *claudeDesktop) installed() bool {
	if c.path == "" {
		return false
	}
	if _, err := os.Stat(filepath.Dir(c.path)); err == nil {
		return true
	}
	for _, app := range c.apps {
		if _, err := os.Stat(app); err == nil {
			return true
		}
	}
	return false
}

func (c *claudeDesktop) read() (top []field, servers []field, err error) {
	b, err := os.ReadFile(c.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, nil, nil
	}
	if top, err = parseObject(b); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", c.path, err)
	}
	if raw, ok := lookup(top, "mcpServers"); ok && string(raw) != "null" {
		if servers, err = parseObject(raw); err != nil {
			return nil, nil, fmt.Errorf("%s: mcpServers: %w", c.path, err)
		}
	}
	return top, servers, nil
}

func (c *claudeDesktop) entries(context.Context) (map[string]mcpEntry, error) {
	_, servers, err := c.read()
	if err != nil {
		return nil, err
	}
	have := map[string]mcpEntry{}
	for _, f := range servers {
		var e mcpEntry
		// An entry of another shape still takes its name.
		_ = json.Unmarshal(f.value, &e)
		have[f.key] = e
	}
	return have, nil
}

func (c *claudeDesktop) add(_ context.Context, e mcpEntry) (string, error) {
	top, servers, err := c.read()
	if err != nil {
		return "", err
	}
	if _, taken := lookup(servers, serverName); taken {
		return "", fmt.Errorf("%s changed: it has a server named %q now", c.path, serverName)
	}
	entry, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	servers = append(servers, field{serverName, entry})
	backup, err := c.write(set(top, "mcpServers", encodeObject(servers)))
	if err != nil {
		return "", err
	}
	did := fmt.Sprintf("added %q to %s", serverName, c.path)
	if backup != "" {
		did += fmt.Sprintf(" (the file before: %s)", backup)
	}
	return did + ".", nil
}

func (c *claudeDesktop) remove(_ context.Context, name string, _ mcpEntry) (string, error) {
	top, servers, err := c.read()
	if err != nil {
		return "", err
	}
	kept := servers[:0:0]
	for _, f := range servers {
		if f.key != name {
			kept = append(kept, f)
		}
	}
	if len(kept) == len(servers) {
		return "", fmt.Errorf("%s changed: it has no server named %q now", c.path, name)
	}
	backup, err := c.write(set(top, "mcpServers", encodeObject(kept)))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("removed %q from %s (the file before: %s). Quit Claude Desktop (Cmd+Q) and open it again.", name, c.path, backup), nil
}

// write replaces the configuration, keeping a copy of the file before, and
// answers where that copy is, if there was a file.
func (c *claudeDesktop) write(top []field) (backup string, err error) {
	var b bytes.Buffer
	if err := json.Indent(&b, encodeObject(top), "", "  "); err != nil {
		return "", err
	}
	b.WriteByte('\n')

	mode := os.FileMode(0o644)
	if fi, err := os.Stat(c.path); err == nil {
		mode = fi.Mode().Perm()
		if backup, err = backupFile(c.path); err != nil {
			return "", fmt.Errorf("back up %s: %w", c.path, err)
		}
	} else if err := os.MkdirAll(filepath.Dir(c.path), 0o700); err != nil {
		return "", err
	}
	tmp := c.path + ".agentiscale.tmp"
	if err := os.WriteFile(tmp, b.Bytes(), mode); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, c.path); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return backup, nil
}

func (c *claudeDesktop) step(e mcpEntry) string {
	cfg, _ := json.MarshalIndent(map[string]any{"mcpServers": map[string]any{serverName: e}}, "", "  ")
	return fmt.Sprintf("    Quit Claude Desktop (Cmd+Q), add this to %s\n    in an editor, then open Claude Desktop again:\n%s\n", c.shownPath(), "      "+strings.ReplaceAll(string(cfg), "\n", "\n      "))
}

// shownPath is the configuration file as the owner may type it.
func (c *claudeDesktop) shownPath() string {
	if c.path == "" {
		return "~/Library/Application Support/Claude/claude_desktop_config.json"
	}
	return cli.HomeRelative(c.path)
}
