package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

// mcpEntry is a client's MCP server entry that starts `agentiscale mcp`.
type mcpEntry struct {
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env,omitempty"`
	// Forwarded names the variables the client passes on from its own
	// environment (Codex's env_vars), whose values only it knows.
	Forwarded []string `json:"-"`
	// Disabled is an entry the client keeps but does not start.
	Disabled bool `json:"-"`
	// Plugin is the id of the plugin that brings the server, or "" for one in
	// the client's own configuration. A plugin can bring several servers.
	Plugin string `json:"-"`
	// Idle is a plugin's entry that serves no node whether or not the plugin
	// is on: the client starts another server of its name instead, or has
	// lost its copy of the plugin.
	Idle bool `json:"-"`
}

// agentClient is an agent client whose MCP configuration `up` can add this
// node to (docs/connect-agents.md).
type agentClient interface {
	name() string
	installed() bool
	// entries reads the client's MCP servers that run a command, by name. A
	// plugin whose server the client does not have goes by the plugin's id.
	entries(ctx context.Context) (map[string]mcpEntry, error)
	// add adds a server the client does not have yet, and says what it did.
	add(ctx context.Context, name string, e mcpEntry) (string, error)
	// remove removes the server named name, e, or the plugin that brings it,
	// and says what it did.
	remove(ctx context.Context, name string, e mcpEntry) (string, error)
	// replace replaces the command of the server named name, which the
	// client has, with e's, and keeps the rest of it; it says what it did.
	replace(ctx context.Context, name string, old, e mcpEntry) (string, error)
	// step is how to add the server by hand.
	step(name string, e mcpEntry) string
}

// stepError is why a client left a server as it is, and the step that is the
// owner's to do instead.
type stepError struct{ why, step string }

func (e *stepError) Error() string { return e.why }

// refresher is a client whose plugins, those that bring an entry, up brings up
// to date, whichever entry serves the node (claudeCode, codexClient).
type refresher interface {
	refresh(ctx context.Context, plugin string) string
}

// caveater is a client that can be connected and still unable to start
// the server (the agentiscale plugin's, when agentiscale is not on PATH).
// caveat says why for the entry e, or is "".
type caveater interface {
	caveat(e mcpEntry) string
}

// withCaveat adds the client's caveat about the entry e, if it has one, to a
// sentence that says it is connected.
func withCaveat(c agentClient, e mcpEntry, connected string) string {
	if c, ok := c.(caveater); ok {
		if caveat := c.caveat(e); caveat != "" {
			return connected + ", " + caveat
		}
	}
	return connected
}

// clientCommand is the client's executable name, which the packages
// install next to agentiscaled.
const clientCommand = "agentiscale"

// clientExecutable is the agentiscale that agent clients and network
// turns start: the one next to this agentiscaled, by the same stable path,
// or else the one on PATH. Tests replace it.
var clientExecutable = findClientExecutable

func findClientExecutable() (string, error) {
	exe, err := stableExecutable()
	if err != nil {
		return "", err
	}
	next := filepath.Join(filepath.Dir(exe), clientCommand)
	if fi, err := os.Stat(next); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
		return next, nil
	}
	if path, err := exec.LookPath(clientCommand); err == nil {
		if abs, err := filepath.Abs(path); err == nil {
			return stablePath(abs), nil
		}
	}
	return "", fmt.Errorf("agentiscale, the client, is neither next to agentiscaled (in %s) nor on PATH: install both from the same package", filepath.Dir(exe))
}

// oldClientEntry tells whether e starts the node's own binary as
// `agentiscaled mcp`, as `up` connected clients before agentiscale, the
// client, served the node's MCP tools.
func oldClientEntry(e mcpEntry) bool {
	return strings.HasPrefix(filepath.Base(e.Command), "agentiscaled")
}

const clientsAuto = "auto"

// clientNames are the -clients values, in the order `up` connects them.
var clientNames = []string{"claude", "claude-desktop", "codex"}

// checkClients checks a -clients value before anything is enrolled.
func checkClients(value string) error {
	if value == clientsAuto || value == "none" {
		return nil
	}
	for _, n := range strings.Split(value, ",") {
		if !contains(clientNames, strings.TrimSpace(n)) {
			return fmt.Errorf("-clients %q: unknown client %q (have auto, none, %s)", value, n, strings.Join(clientNames, ", "))
		}
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// selectClients turns a checked -clients value into the clients to connect.
// auto connects every client this system can have, including on a node
// that hosts an agent.
func selectClients(value string) []agentClient {
	var names []string
	switch value {
	case "none":
		return nil
	case clientsAuto:
		for _, n := range clientNames {
			if n != "claude-desktop" || goruntime.GOOS == "darwin" {
				names = append(names, n)
			}
		}
	default:
		for _, n := range strings.Split(value, ",") {
			names = append(names, strings.TrimSpace(n))
		}
	}
	var clients []agentClient
	for _, n := range names {
		switch n {
		case "claude":
			clients = append(clients, newClaudeCode())
		case "claude-desktop":
			clients = append(clients, newClaudeDesktop())
		case "codex":
			clients = append(clients, newCodexClient())
		}
	}
	return clients
}

// clientEntryName names this node's entry in a client's configuration:
// agentiscale for the client's current node, whose entry follows the
// current node (mcpEntryFor), so the documented setup and the written one
// agree, and after the data directory otherwise, for an entry that stays
// with another node.
func clientEntryName(dataDir string) string {
	if realAbs(dataDir) == realAbs(currentDataDir()) {
		return "agentiscale"
	}
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(filepath.Base(dataDir)) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	base := strings.TrimSuffix(b.String(), "-")
	switch {
	case base == "" || base == "agentiscale":
		return "agentiscale-node"
	case strings.HasPrefix(base, "agentiscale-"):
		return base
	default:
		return "agentiscale-" + base
	}
}

// mcpEntryFor is the entry that starts `agentiscale mcp` for the node in
// dataDir. For the client's current node it has no -data-dir, so it reaches
// whichever node is current when the client starts it; for another node it
// names the node's directory.
func mcpEntryFor(exe, dataDir string) mcpEntry {
	args := []string{"mcp"}
	if realAbs(dataDir) != realAbs(currentDataDir()) {
		args = append(args, "-data-dir", dataDir)
	}
	return mcpEntry{Command: exe, Args: args}
}

// servesNode tells whether an entry runs `agentiscale mcp` for the node in
// dataDir, whichever binary and name it has: an old entry that runs
// `agentiscaled mcp` (oldClientEntry) counts too, so that connecting
// replaces it and disconnecting removes it.
func servesNode(e mcpEntry, dataDir string) bool {
	if !strings.HasPrefix(filepath.Base(e.Command), clientCommand) || len(e.Args) == 0 || e.Args[0] != "mcp" {
		return false
	}
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("data-dir", e.Env[nodestate.DataDirEnv], "")
	context := fs.String("context", "", "")
	if err := fs.Parse(e.Args[1:]); err != nil {
		return false
	}
	// An entry that sets or forwards its own home reads other client
	// settings, so a context it names, or the current one, is unknown
	// here; only a directory it names says its node.
	ownHome := false
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		if _, ok := e.Env[k]; ok || slices.Contains(e.Forwarded, k) {
			ownHome = true
		}
	}
	if *context != "" {
		// A context it names is this node's only while the client's
		// settings say so; an unknown one serves no node.
		return !ownHome && contextServes(*context, dataDir)
	}
	if fs.NFlag() != 0 {
		// An explicit empty directory leaves socket lookup relative to the
		// client's working directory, which we cannot determine here.
		return *dir != "" && realAbs(*dir) == realAbs(dataDir)
	}
	// Without the flag, a directory or context the client forwards from
	// its own environment is unknown here: the entry may serve any node,
	// so it serves none, and nothing removes or reuses it.
	if slices.Contains(e.Forwarded, nodestate.DataDirEnv) {
		return false
	}
	if *dir != "" {
		return realAbs(*dir) == realAbs(dataDir)
	}
	if slices.Contains(e.Forwarded, nodestate.ContextEnv) || ownHome {
		return false
	}
	if name := e.Env[nodestate.ContextEnv]; name != "" {
		return contextServes(name, dataDir)
	}
	// Without a directory, it reaches the client's current node.
	return realAbs(currentDataDir()) == realAbs(dataDir)
}

// follows tells whether an entry starts `agentiscale mcp` with nothing
// that names a node, so that it reaches whichever node is current.
func follows(e mcpEntry) bool {
	if len(e.Args) != 1 {
		return false
	}
	for _, k := range []string{nodestate.DataDirEnv, nodestate.ContextEnv, "HOME", "XDG_CONFIG_HOME", "AppData"} {
		if _, ok := e.Env[k]; ok || slices.Contains(e.Forwarded, k) {
			return false
		}
	}
	return true
}

// contextServes tells whether the named context is the node in dataDir's.
func contextServes(name, dataDir string) bool {
	named, err := nodestate.ContextDataDir(name)
	return err == nil && realAbs(named) == realAbs(dataDir)
}

// connectClients adds this node to each client's MCP configuration, with
// exe, the client's agentiscale. It changes only an entry for this node
// that still starts agentiscaled (oldClientEntry), whose command it
// replaces with exe; it never changes another entry that is there: when
// this node already has one, or its name is taken, or the configuration
// cannot be read, it says so and leaves the step to the owner. in is the
// owner's answers, or nil when nobody may be asked.
func connectClients(ctx context.Context, out io.Writer, in *bufio.Reader, clients []agentClient, exe, dataDir string) {
	fmt.Fprintln(out, "\nAgent clients:")
	if !clientSettingsReadable(out) {
		return
	}
	name, e := clientEntryName(dataDir), mcpEntryFor(exe, dataDir)
	var refreshes []func()
	for _, c := range clients {
		if !c.installed() {
			fmt.Fprintf(out, "  %s: not installed. To connect it later:\n%s", c.name(), c.step(name, e))
			continue
		}
		have, err := c.entries(ctx)
		if err != nil {
			fmt.Fprintf(out, "  %s: could not read its configuration (%v); left it as it is. Connect it yourself:\n%s", c.name(), err, c.step(name, e))
			continue
		}
		if r, ok := c.(refresher); ok {
			plugins := map[string]bool{}
			for _, e := range have {
				if e.Plugin != "" && !e.Disabled {
					plugins[e.Plugin] = true
				}
			}
			for _, id := range slices.Sorted(maps.Keys(plugins)) {
				refreshes = append(refreshes, func() {
					if did := r.refresh(ctx, id); did != "" {
						fmt.Fprintf(out, "  %s: %s\n", c.name(), did)
					}
				})
			}
		}
		found := entryToKeep(have, e, dataDir)
		old := found != "" && oldClientEntry(have[found])
		if extra := extraEntries(have, dataDir, found); len(extra) > 0 {
			// Such as one that names this node's directory, from before it
			// was the current node, beside the one that follows it.
			fmt.Fprintf(out, "  %s: has %s for this node too, so it starts this node's server more than once and lists its tools twice. Remove %s from its configuration.\n", c.name(), entryList(have, extra), entryList(have, extra))
		}
		shared := sharedEntry(have, dataDir)
		switch {
		case shared != "" && (found == "" || have[found].Disabled):
			// An entry of its own would list its tools twice.
			fmt.Fprintf(out, "  %s: %s.\n", c.name(), withCaveat(c, have[shared], "already reaches this node through "+entryLabel(shared, have[shared])+", which serves all your nodes"))
			continue
		case found != "" && have[found].Disabled && old:
			fmt.Fprintf(out, "  %s: has %q for this node, but it is turned off; left it as it is. It starts %s, whose MCP server is agentiscale's now: when you turn it on again, change its command to %s.\n", c.name(), found, have[found].Command, e.Command)
			continue
		case found != "" && have[found].Disabled:
			fmt.Fprintf(out, "  %s: has %s for this node, but it is turned off; left it as it is. Turn it on again in its configuration.\n", c.name(), entryLabel(found, have[found]))
			continue
		case found != "" && !old:
			fmt.Fprintf(out, "  %s: %s.\n", c.name(), withCaveat(c, have[found], "already connected to this node as "+entryLabel(found, have[found])))
			continue
		case found == "":
			if _, taken := have[name]; taken {
				fmt.Fprintf(out, "  %s: has another server named %q; left it as it is. Connect this node under another name:\n%s", c.name(), name, c.step(freeName(have, name), e))
				continue
			}
		}
		app, hasApp := c.(openApp)
		if hasApp {
			retry := fmt.Sprintf("Quit it (Cmd+Q), then run 'agentiscaled client connect%s %s'.", dataDirFlag(dataDir), app.id())
			open, err := app.open(ctx)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				// It may be open, and the server lost: write nothing.
				fmt.Fprintf(out, "  %s: could not tell whether it is open (%v); left it as it is. %s\n", c.name(), err, retry)
				continue
			}
			if open && !askToQuit(ctx, out, in, c.name(), app) {
				if ctx.Err() != nil {
					fmt.Fprintln(out)
					return
				}
				fmt.Fprintf(out, "  %s: is open, or could not be checked again, and it rewrites its configuration while open, which can drop a server added meanwhile; left it as it is. %s\n", c.name(), retry)
				continue
			}
		}
		var did string
		if old {
			did, err = c.replace(ctx, found, have[found], e)
			if err != nil {
				fmt.Fprintf(out, "  %s: %v. Change the command of %q from %s to %s yourself.\n", c.name(), err, found, have[found].Command, e.Command)
				continue
			}
		} else if did, err = c.add(ctx, name, e); err != nil {
			fmt.Fprintf(out, "  %s: %v. Connect it yourself:\n%s", c.name(), err, c.step(name, e))
			continue
		}
		fmt.Fprintf(out, "  %s: %s\n", c.name(), did)
		if hasApp {
			fmt.Fprintf(out, "  Open %s, then check that it kept the server with 'agentiscaled client list%s'.\n", c.name(), dataDirFlag(dataDir))
		}
	}
	for _, refresh := range refreshes {
		refresh()
	}
}

// clientSettingsReadable tells whether the client's settings, which say
// the current node, can be read, and says why not when they cannot: which
// entry serves which node depends on them, so without them no entry is
// added, changed or removed.
func clientSettingsReadable(out io.Writer) bool {
	if _, err := nodestate.LoadClientSettings(); err != nil {
		fmt.Fprintf(out, "  Left every agent client as it is: cannot tell which node is current (%v).\n", err)
		return false
	}
	return true
}

// openApp is a client app that may rewrite its configuration while it is
// open, from what it read at start, and so drop a server added meanwhile:
// Claude Desktop does.
type openApp interface {
	// id is the client's -clients name.
	id() string
	// open tells whether the app is open, or why that cannot be told.
	open(ctx context.Context) (bool, error)
}

// askToQuit asks the owner to quit an open app before its configuration is
// changed, and answers whether it is known to be closed now. With nobody to
// ask (in is nil, as with -y or without a terminal), at the end of the input,
// or once ctx is done, as on Ctrl-C, it answers false. Tests replace it.
var askToQuit = func(ctx context.Context, out io.Writer, in *bufio.Reader, name string, app openApp) bool {
	if in == nil {
		return false
	}
	for range 3 {
		fmt.Fprintf(out, "  %s is open. Quit it (Cmd+Q) so that it keeps the new server, then press Enter: ", name)
		if !waitForEnter(ctx, in) {
			fmt.Fprintln(out)
			return false
		}
		if open, err := app.open(ctx); err != nil {
			return false
		} else if !open {
			return true
		}
	}
	return false
}

// waitForEnter reads a line from in, and answers whether it got one before
// ctx was done. A read still waiting when ctx is done is left to end with the
// process, so that the command can return and release its locks.
func waitForEnter(ctx context.Context, in *bufio.Reader) bool {
	read := make(chan error, 1)
	go func() {
		_, err := in.ReadString('\n')
		read <- err
	}()
	select {
	case err := <-read:
		return err == nil
	case <-ctx.Done():
		return false
	}
}

// dataDirFlag is the -data-dir flag a command for the node in dataDir
// needs, with a leading space, or "" for the client's current node when
// neither AGENTISCALE_DATA_DIR nor AGENTISCALE_CONTEXT selects another.
func dataDirFlag(dataDir string) string {
	if realAbs(dataDir) == realAbs(currentDataDir()) && os.Getenv(nodestate.DataDirEnv) == "" && os.Getenv(nodestate.ContextEnv) == "" {
		return ""
	}
	return " -data-dir " + shellQuote(dataDir)
}

// entryForNode is the name of an entry that serves the node: the first in
// name order that is turned on, or else the first that is turned off. An
// idle one serves none.
func entryForNode(have map[string]mcpEntry, dataDir string) string {
	found := ""
	for n, e := range have {
		if e.Idle || !servesNode(e, dataDir) {
			continue
		}
		if f := have[found]; found == "" || (f.Disabled && !e.Disabled) || (f.Disabled == e.Disabled && n < found) {
			found = n
		}
	}
	return found
}

// freeName is name with the first number from 2 that no server in have has.
func freeName(have map[string]mcpEntry, name string) string {
	for i := 2; ; i++ {
		free := fmt.Sprintf("%s-%d", name, i)
		if _, taken := have[free]; !taken {
			return free
		}
	}
}

// entryToKeep is the name of the entry in have that connecting the node in
// dataDir with e keeps, or "" when it adds e.
func entryToKeep(have map[string]mcpEntry, e mcpEntry, dataDir string) string {
	found := entryForNode(have, dataDir)
	if found == "" || !follows(e) || follows(have[found]) || oldClientEntry(have[found]) {
		return found
	}
	// An entry that names this node's directory, from before it was the
	// current node, stays on it when the current node changes: the entry to
	// keep or add is one that follows. (An old entry that starts
	// agentiscaled gets agentiscale's command, and keeps the rest as it is.)
	following := map[string]mcpEntry{}
	for n, x := range have {
		if follows(x) {
			following[n] = x
		}
	}
	return entryForNode(following, dataDir)
}

// sharedEntry is the name of an entry through which the client reaches the
// node in dataDir although it isn't that node's: one that follows the current
// node serves all of the user's nodes (caller.RunMCP). It is "" when there is
// none, or when the node is the current one, whose entry it is.
func sharedEntry(have map[string]mcpEntry, dataDir string) string {
	s, err := nodestate.LoadClientSettings()
	if err != nil || s.NameOf(dataDir) == "" {
		return ""
	}
	for _, n := range slices.Sorted(maps.Keys(have)) {
		e := have[n]
		if !e.Disabled && !e.Idle && follows(e) && !oldClientEntry(e) && servesNode(e, currentDataDir()) && !servesNode(e, dataDir) {
			return n
		}
	}
	return ""
}

// extraEntries are the entries turned on that serve the node, other than
// found, in name order.
func extraEntries(have map[string]mcpEntry, dataDir, found string) []string {
	var extra []string
	for n, e := range have {
		if n != found && !e.Disabled && !e.Idle && servesNode(e, dataDir) {
			extra = append(extra, n)
		}
	}
	slices.Sort(extra)
	return extra
}

// entryLabel is how to name the entry e, named name, to the owner: with the
// plugin that brings it, which is what they can remove or turn on.
func entryLabel(name string, e mcpEntry) string {
	if e.Plugin == "" || e.Plugin == name {
		return strconv.Quote(name)
	}
	return fmt.Sprintf("%q (plugin %s)", name, e.Plugin)
}

// entryList is the labels of the entries named names, joined with commas and
// "and".
func entryList(have map[string]mcpEntry, names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = entryLabel(n, have[n])
	}
	if len(q) < 2 {
		return strings.Join(q, "")
	}
	return strings.Join(q[:len(q)-1], ", ") + " and " + q[len(q)-1]
}

// backupFile copies a configuration file next to itself before it is changed.
func backupFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	backup := path + ".agentiscaled-" + time.Now().UTC().Format("20060102T150405Z") + ".bak"
	return backup, os.WriteFile(backup, b, 0o600)
}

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

func (c *claudeDesktop) add(_ context.Context, name string, e mcpEntry) (string, error) {
	top, servers, err := c.read()
	if err != nil {
		return "", err
	}
	if _, taken := lookup(servers, name); taken {
		return "", fmt.Errorf("%s changed: it has a server named %q now", c.path, name)
	}
	entry, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	servers = append(servers, field{name, entry})
	backup, err := c.write(set(top, "mcpServers", encodeObject(servers)))
	if err != nil {
		return "", err
	}
	did := fmt.Sprintf("added %q to %s", name, c.path)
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

func (c *claudeDesktop) replace(_ context.Context, name string, old, e mcpEntry) (string, error) {
	top, servers, err := c.read()
	if err != nil {
		return "", err
	}
	raw, ok := lookup(servers, name)
	if !ok {
		return "", fmt.Errorf("%s changed: it has no server named %q now", c.path, name)
	}
	// The file may have changed since it was read, such as while the app
	// was open: change only the entry that was read.
	var cur mcpEntry
	if json.Unmarshal(raw, &cur) != nil || cur.Command != old.Command || !slices.Equal(cur.Args, old.Args) || !maps.Equal(cur.Env, old.Env) {
		return "", fmt.Errorf("%s changed: its server %q is not the one read before", c.path, name)
	}
	entry, err := parseObject(raw)
	if err != nil {
		return "", fmt.Errorf("%s: mcpServers: %s: %w", c.path, name, err)
	}
	command, err := json.Marshal(e.Command)
	if err != nil {
		return "", err
	}
	servers = set(servers, name, encodeObject(set(entry, "command", command)))
	backup, err := c.write(set(top, "mcpServers", encodeObject(servers)))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%q starts %s now (the file before: %s).", name, e.Command, backup), nil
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
	tmp := c.path + ".agentiscaled.tmp"
	if err := os.WriteFile(tmp, b.Bytes(), mode); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, c.path); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return backup, nil
}

func (c *claudeDesktop) step(name string, e mcpEntry) string {
	cfg, _ := json.MarshalIndent(map[string]any{"mcpServers": map[string]any{name: e}}, "", "  ")
	return fmt.Sprintf("    Quit Claude Desktop (Cmd+Q), add this to %s\n    in an editor, then open Claude Desktop again:\n%s\n", c.shownPath(), indent(string(cfg), "      "))
}

// shownPath is the configuration file as the owner may type it.
func (c *claudeDesktop) shownPath() string {
	if c.path == "" {
		return "~/Library/Application Support/Claude/claude_desktop_config.json"
	}
	return cli.HomeRelative(c.path)
}

// codexClient is the Codex CLI, configured through its own commands, which
// keep the rest of its config.toml as it is. It connects to the current
// node through the agentiscale plugin, which brings the agentiscale skill
// and MCP server (codexplugin.go), and through an entry of its own, with
// `codex mcp add`, to another node or where the plugin does not install,
// such as in a Codex from before plugins.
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

// add installs the agentiscale plugin for an entry that follows the current
// node, and otherwise, or when that fails, adds the entry to config.toml.
func (c *codexClient) add(ctx context.Context, name string, e mcpEntry) (string, error) {
	backup, err := c.backup()
	if err != nil {
		return "", err
	}
	var why string
	if takesPlugin(name, e) {
		err := c.installPlugin(ctx, e)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err == nil {
			did := "installed the agentiscale plugin, with the agentiscale skill and MCP server"
			if backup != "" {
				did += fmt.Sprintf(" (config.toml before: %s)", backup)
			}
			return did + "; new Codex sessions load it.", nil
		}
		c.noPlugin = true
		why = fmt.Sprintf(" The agentiscale plugin did not install: %s. To try it again, run 'agentiscaled client disconnect codex', then 'agentiscaled client connect codex'.", firstLine(err))
	}
	args := append([]string{"mcp", "add", name, "--", e.Command}, e.Args...)
	if _, err := c.run(ctx, args...); err != nil {
		return "", err
	}
	did := fmt.Sprintf("added %q with codex mcp add", name)
	if backup != "" {
		did += fmt.Sprintf(" (config.toml before: %s)", backup)
	}
	return did + "; new Codex sessions have it." + why, nil
}

// remove removes the server named name from config.toml, or uninstalls
// whiteredhouse's agentiscale plugin, which has no other server. Any other
// plugin is the owner's: uninstalling it could cut off other nodes, or remove
// other tools, so it says how to turn off the one server. codex mcp remove
// succeeds for a server it does not find in config.toml, so it looks again
// afterwards.
func (c *codexClient) remove(ctx context.Context, name string, e mcpEntry) (string, error) {
	if e.Plugin != "" && e.Plugin != agentiscalePluginID {
		if e.Disabled || e.Idle {
			return fmt.Sprintf("left the plugin %s as it is; Codex does not start its server.", e.Plugin), nil
		}
		return "", &stepError{
			why:  fmt.Sprintf("left %s as it is: agentiscaled did not install that plugin, and uninstalling it removes everything it brings. To turn off only this server, set in Codex's config.toml", entryLabel(name, e)),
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

// replace changes only the command of the server named name in Codex's
// config.toml, in place, and keeps every other setting of it, such as its
// tool lists, timeouts and variables, which `codex mcp add` would drop.
// It changes the file only where the server's own table,
// [mcp_servers.NAME], has one command line that still starts old's
// command, and checks with Codex afterwards that the server starts e's
// command.
func (c *codexClient) replace(ctx context.Context, name string, old, e mcpEntry) (string, error) {
	if c.home == "" {
		return "", errors.New("Codex's config.toml was not found")
	}
	path := filepath.Join(c.home, "config.toml")
	before, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	after, err := replaceCodexCommand(before, name, old, e.Command)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	// Write the file a link points to, as Codex does, so that a
	// config.toml kept elsewhere, such as in dotfiles, stays linked.
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	backup, err := c.backup()
	if err != nil {
		return "", err
	}
	tmp := real + ".agentiscaled.tmp"
	if err := os.WriteFile(tmp, after, fi.Mode().Perm()); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, real); err != nil {
		os.Remove(tmp)
		return "", err
	}
	// The change is checked before it is written (replaceCodexCommand);
	// Codex reading it back otherwise is reported, and the file is left as
	// it is now, with whatever else changed it meanwhile.
	have, err := c.entries(ctx)
	if got, ok := have[name]; err != nil || !ok || got.Command != e.Command {
		return "", fmt.Errorf("changed the command of %q in %s, but Codex does not read it back so (%v); the file before is %s", name, path, err, backup)
	}
	return fmt.Sprintf("%q starts %s now (config.toml before: %s); new Codex sessions have it.", name, e.Command, backup), nil
}

// codexTable matches a TOML table header, or an array of tables', and
// captures its key.
var codexTable = regexp.MustCompile(`^\s*\[\[?\s*([^\[\]]+?)\s*\]\]?\s*(#.*)?$`)

// codexCommand matches a command = "..." line and captures its value.
var codexCommand = regexp.MustCompile(`^(\s*command\s*=\s*)("(?:[^"\\]|\\.)*"|'[^']*')(\s*(#.*)?)$`)

// replaceCodexCommand gives the server name in config.toml the command
// to in place of old's: in its table, [mcp_servers.NAME], it replaces the
// value of the one command line and leaves every other byte as it is. The
// server must still be old, as Codex listed it (command, arguments,
// variables and forwarded variables), since the file may have changed
// since. A server written another way, such as an inline table, is an
// error, as is a file that would not read the same afterwards apart from
// that command.
func replaceCodexCommand(b []byte, name string, old mcpEntry, to string) ([]byte, error) {
	var cfg struct {
		Servers map[string]map[string]any `toml:"mcp_servers"`
	}
	if _, err := toml.Decode(string(b), &cfg); err != nil {
		return nil, err
	}
	if cur, ok := codexTOMLEntry(cfg.Servers[name]); !ok || cur.Command != old.Command || !slices.Equal(cur.Args, old.Args) || !maps.Equal(cur.Env, old.Env) || !slices.Equal(cur.Forwarded, old.Forwarded) {
		return nil, fmt.Errorf("its server %q is not the one read before, which starts %s", name, old.Command)
	}
	lines := strings.SplitAfter(string(b), "\n")
	in, found := false, -1
	for i, line := range lines {
		if m := codexTable.FindStringSubmatch(strings.TrimRight(line, "\r\n")); m != nil {
			in = codexTableKey(m[1]) == "mcp_servers\x00"+name
			continue
		}
		if !in || codexCommand.FindStringSubmatch(strings.TrimRight(line, "\r\n")) == nil {
			continue
		}
		if found >= 0 {
			return nil, fmt.Errorf("[mcp_servers.%s] has more than one command line", name)
		}
		found = i
	}
	if found < 0 {
		return nil, fmt.Errorf("no [mcp_servers.%s] table with a command line", name)
	}
	line := lines[found]
	eol := line[len(strings.TrimRight(line, "\r\n")):]
	m := codexCommand.FindStringSubmatch(strings.TrimRight(line, "\r\n"))
	quoted, _ := json.Marshal(to)
	lines[found] = m[1] + string(quoted) + m[3] + eol
	out := []byte(strings.Join(lines, ""))
	var check struct {
		Servers map[string]map[string]any `toml:"mcp_servers"`
	}
	if _, err := toml.Decode(string(out), &check); err != nil {
		return nil, err
	}
	cfg.Servers[name]["command"] = to
	if !reflect.DeepEqual(cfg.Servers, check.Servers) {
		return nil, fmt.Errorf("changing [mcp_servers.%s]'s command line would change more than its command", name)
	}
	return out, nil
}

// codexTOMLEntry reads a server's command, arguments, variables and
// forwarded variables (env_vars: names, or tables with a name) from its
// table in config.toml, as Codex lists them; ok is false for a server of
// another shape.
func codexTOMLEntry(t map[string]any) (e mcpEntry, ok bool) {
	if e.Command, ok = t["command"].(string); !ok {
		return e, false
	}
	if raw, has := t["args"]; has {
		list, _ := raw.([]any)
		if list == nil {
			return e, false
		}
		for _, v := range list {
			s, isString := v.(string)
			if !isString {
				return e, false
			}
			e.Args = append(e.Args, s)
		}
	}
	if raw, has := t["env"]; has {
		env, _ := raw.(map[string]any)
		if env == nil {
			return e, false
		}
		e.Env = map[string]string{}
		for k, v := range env {
			s, isString := v.(string)
			if !isString {
				return e, false
			}
			e.Env[k] = s
		}
	}
	if raw, has := t["env_vars"]; has {
		list, _ := raw.([]any)
		if list == nil {
			return e, false
		}
		for _, v := range list {
			switch v := v.(type) {
			case string:
				e.Forwarded = append(e.Forwarded, v)
			case map[string]any:
				n, isString := v["name"].(string)
				if !isString {
					return e, false
				}
				e.Forwarded = append(e.Forwarded, n)
			default:
				return e, false
			}
		}
	}
	return e, true
}

// codexTableKey is a table header's dotted key with its parts unquoted
// and joined by NUL, or "" for a key it does not read.
func codexTableKey(key string) string {
	var parts []string
	for _, part := range strings.Split(key, ".") {
		part = strings.TrimSpace(part)
		switch {
		case len(part) >= 2 && part[0] == '"' && part[len(part)-1] == '"':
			var v map[string]string
			if _, err := toml.Decode("k = "+part, &v); err != nil {
				return ""
			}
			part = v["k"]
		case len(part) >= 2 && part[0] == '\'' && part[len(part)-1] == '\'':
			part = part[1 : len(part)-1]
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "\x00")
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

func (c *codexClient) step(name string, e mcpEntry) string {
	if takesPlugin(name, e) && !c.noPlugin {
		return fmt.Sprintf("    codex plugin marketplace add %s\n    codex plugin marketplace upgrade %s\n    codex plugin add %s\n", pluginMarketplaceRepo, pluginMarketplace, agentiscalePluginID)
	}
	quoted := []string{shellQuote(e.Command)}
	for _, a := range e.Args {
		quoted = append(quoted, shellQuote(a))
	}
	return fmt.Sprintf("    codex mcp add %s -- %s\n", shellQuote(name), strings.Join(quoted, " "))
}

// field is one member of a JSON object, kept in the file's order so that a
// changed configuration reads like the one the owner wrote.
type field struct {
	key   string
	value json.RawMessage
}

func parseObject(b []byte) ([]field, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil {
		return nil, err
	} else if t != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	var fields []field
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		fields = append(fields, field{t.(string), v})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after the JSON object")
	}
	return fields, nil
}

func lookup(fields []field, key string) (json.RawMessage, bool) {
	for _, f := range fields {
		if f.key == key {
			return f.value, true
		}
	}
	return nil, false
}

func set(fields []field, key string, value json.RawMessage) []field {
	for i, f := range fields {
		if f.key == key {
			fields[i].value = value
			return fields
		}
	}
	return append(fields, field{key, value})
}

func encodeObject(fields []field) json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(f.key)
		b.Write(k)
		b.WriteByte(':')
		b.Write(f.value)
	}
	b.WriteByte('}')
	return b.Bytes()
}
