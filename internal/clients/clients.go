// Package clients connects the owner's agent apps, such as Claude Code,
// Claude Desktop and the Codex CLI, to agentiscale, and disconnects them
// (docs/connect-agents.md). An app is connected once, by one MCP server that
// runs `agentiscale mcp` and serves every node of the owner's on this machine,
// so nothing here depends on a node. `agentiscale client` and
// `agentiscaled up` both use it.
package clients

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
	"github.com/whiteredhouse/agentiscaled/skills"
)

// Release is the version of this agentiscale, which the plugins it installed
// are brought up to. The commands set it.
var Release = "dev"

// Command is the client's executable name, by which the agentiscale plugin
// starts it.
const Command = "agentiscale"

// serverName is the name of agentiscale's one MCP server in every app.
const serverName = skills.AgentiscaleName

// mcpEntry is a client's MCP server entry that runs a command.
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
	// Idle is a plugin's entry that the client does not start whether or not
	// the plugin is on: it starts another server of its name instead, or has
	// lost its copy of the plugin.
	Idle bool `json:"-"`
}

// newEntry is the entry that connects a client with exe, an agentiscale.
func newEntry(exe string) mcpEntry { return mcpEntry{Command: exe, Args: []string{"mcp"}} }

// ours tells whether e is agentiscale's MCP server, whichever binary, name
// and node it has. The node itself, agentiscaled, served it in releases
// before 0.34.
func ours(e mcpEntry) bool {
	return strings.HasPrefix(filepath.Base(e.Command), Command) && len(e.Args) > 0 && e.Args[0] == "mcp"
}

// starts tells whether e is agentiscale's MCP server and the client starts it.
func starts(e mcpEntry) bool { return ours(e) && !e.Disabled && !e.Idle }

// servesAll tells whether e is agentiscale's MCP server for all of the
// owner's nodes: it runs `agentiscale mcp`, and nothing in it names a node or
// makes it read another home's settings. A variable that the client forwards
// may name a node, so it counts as one that does.
func servesAll(e mcpEntry) bool {
	if !ours(e) || startsNode(e) || len(e.Args) != 1 {
		return false
	}
	for _, k := range []string{nodestate.DataDirEnv, nodestate.ContextEnv, "HOME", "XDG_CONFIG_HOME", "AppData"} {
		if _, ok := e.Env[k]; ok || slices.Contains(e.Forwarded, k) {
			return false
		}
	}
	return true
}

// startsNode tells whether e runs `agentiscaled mcp`, which is no command of
// agentiscaled's since 0.34.
func startsNode(e mcpEntry) bool {
	return strings.HasPrefix(filepath.Base(e.Command), Command+"d")
}

// client is an agent client that agentiscale can be connected to.
type client interface {
	// id is the client's name in clientNames, and name as the owner knows it.
	id() string
	name() string
	installed() bool
	// entries reads the client's MCP servers that run a command, by name. A
	// plugin whose server the client does not have goes by the plugin's id.
	entries(ctx context.Context) (map[string]mcpEntry, error)
	// add adds agentiscale's server, e, which the client does not have yet,
	// and says what it did.
	add(ctx context.Context, e mcpEntry) (string, error)
	// remove removes the server named name, e, or the plugin that brings it,
	// and says what it did.
	remove(ctx context.Context, name string, e mcpEntry) (string, error)
	// step is how to add agentiscale's server, e, by hand.
	step(e mcpEntry) string
}

// stepError is why a client left a server as it is, and the step that is the
// owner's to do instead.
type stepError struct{ why, step string }

func (e *stepError) Error() string { return e.why }

// refresher is a client whose plugins, those that bring an entry, connecting
// brings up to date (claudeCode, codexClient).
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
func withCaveat(c client, e mcpEntry, connected string) string {
	if c, ok := c.(caveater); ok {
		if caveat := c.caveat(e); caveat != "" {
			return connected + ", " + caveat
		}
	}
	return connected
}

// A choice of clients is Auto, for every one this system can have, None, or
// names from clientNames joined with commas.
const (
	Auto = "auto"
	None = "none"
)

// clientNames are the clients' names, in the order they are connected.
var clientNames = []string{"claude", "claude-desktop", "codex"}

// Names are the names of the clients, joined with commas.
func Names() string { return strings.Join(clientNames, ",") }

// systemClients are the names of the clients this system can have.
func systemClients() []string {
	var names []string
	for _, n := range clientNames {
		if n != "claude-desktop" || goruntime.GOOS == "darwin" {
			names = append(names, n)
		}
	}
	return names
}

// checkNames checks that each name is a client's.
func checkNames(names []string) error {
	for _, n := range names {
		if !slices.Contains(clientNames, n) {
			return fmt.Errorf("unknown client %q (have %s)", n, strings.Join(clientNames, ", "))
		}
	}
	return nil
}

// Check checks a choice of clients.
func Check(choice string) error {
	if choice == Auto || choice == None {
		return nil
	}
	if err := checkNames(names(choice)); err != nil {
		return fmt.Errorf("%q: %w, %s or %s", choice, err, Auto, None)
	}
	return nil
}

// names are the names of the clients in a choice.
func names(choice string) []string {
	switch choice {
	case None:
		return nil
	case Auto:
		return systemClients()
	}
	list := strings.Split(choice, ",")
	for i := range list {
		list[i] = strings.TrimSpace(list[i])
	}
	return list
}

// Add is the saved choice of clients once the choice more is connected too.
func Add(saved, more string) string {
	switch {
	case saved == "" || more == Auto:
		return more
	case saved == Auto:
		return Auto
	}
	return choiceOf(append(names(saved), names(more)...))
}

// without is the saved choice of clients once the named ones are
// disconnected. With none made yet, it is None: `agentiscaled up` is not to
// connect the others without asking.
func without(saved string, gone []string) string {
	return choiceOf(slices.DeleteFunc(names(saved), func(n string) bool { return slices.Contains(gone, n) }))
}

// choiceOf is the choice of the clients in list.
func choiceOf(list []string) string {
	var in []string
	for _, n := range clientNames {
		if slices.Contains(list, n) {
			in = append(in, n)
		}
	}
	if len(in) == 0 {
		return None
	}
	return strings.Join(in, ",")
}

// newClient is the client named name, one of clientNames.
func newClient(name string) client {
	switch name {
	case "claude":
		return newClaudeCode()
	case "claude-desktop":
		return newClaudeDesktop()
	default:
		return newCodexClient()
	}
}

// selected are the clients in a checked choice.
func selected(choice string) []client {
	var list []client
	for _, n := range names(choice) {
		list = append(list, newClient(n))
	}
	return list
}

// Installed are the names of the clients this system can have that are
// installed.
func Installed() []string {
	return slices.DeleteFunc(systemClients(), func(n string) bool { return !newClient(n).installed() })
}

// Title is the name of the client named name, as the owner knows it.
func Title(name string) string { return newClient(name).name() }

// Connect connects the clients in a checked choice with exe, the agentiscale
// they start, and prints what it did. in is the owner's answers, or nil when
// nobody may be asked.
func Connect(ctx context.Context, out io.Writer, in *bufio.Reader, choice, exe string, named bool) {
	connect(ctx, out, in, selected(choice), exe, named)
}

// connect adds agentiscale to each client that does not have it. It never
// changes an entry that is there, or adds one beside a server that reaches
// fewer nodes: then, and when the name is taken or the configuration cannot be
// read, it says so and leaves the step to the owner.
func connect(ctx context.Context, out io.Writer, in *bufio.Reader, list []client, exe string, named bool) {
	fmt.Fprintln(out, "\nAgent clients:")
	e := newEntry(exe)
	var refreshes []func()
	for _, c := range list {
		if ctx.Err() != nil {
			return
		}
		say := func(format string, args ...any) {
			fmt.Fprintf(out, "  %s: %s\n", c.name(), fmt.Sprintf(format, args...))
		}
		if !c.installed() {
			say("not installed. To connect it later:\n%s", strings.TrimSuffix(c.step(e), "\n"))
			continue
		}
		have, err := c.entries(ctx)
		if err != nil {
			say("could not read its configuration (%v); left it as it is. Connect it yourself:\n%s", err, strings.TrimSuffix(c.step(e), "\n"))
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
						say("%s", did)
					}
				})
			}
		}
		found := connected(have)
		one := limited(have, named)
		_, taken := have[serverName]
		switch {
		case found != "" && have[found].Disabled:
			say("has %s, but it is turned off; left it as it is. Turn it on again in its configuration.", entryLabel(found, have[found]))
			continue
		case found != "":
			say("%s.", withCaveat(c, have[found], "already connected as "+entryLabel(found, have[found])))
			for _, n := range slices.Sorted(maps.Keys(have)) {
				if n != found && starts(have[n]) {
					// Such as one of a release that connected each node by itself.
					say("also has %s, which it does not need, since one server reaches all your nodes. Remove it from its configuration, or it can list agentiscale's tools more than once.", entryLabel(n, have[n]))
				}
			}
			continue
		case one != "":
			// The owner may want the client on that node only, or, with it
			// turned off, on none, and adding a server for all of them would
			// give it the others too.
			steps := fmt.Sprintf("'agentiscale client connect %s'", c.id())
			if e := have[one]; !e.Disabled || e.Plugin == "" {
				steps = fmt.Sprintf("'agentiscale client disconnect %s', then %s", c.id(), steps)
			}
			say("%s; left it as it is. To connect it to all your nodes, run %s.", limit(one, have[one]), steps)
			continue
		case taken:
			say("has another server named %q; left it as it is. Rename or remove that one, then run 'agentiscale client connect %s'.", serverName, c.id())
			continue
		}
		app, hasApp := c.(openApp)
		if hasApp && !closed(ctx, out, in, app, say) {
			continue
		}
		did, err := c.add(ctx, e)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			say("%v. Connect it yourself:\n%s", err, strings.TrimSuffix(c.step(e), "\n"))
			continue
		}
		say("%s", did)
		if hasApp {
			fmt.Fprintf(out, "  Open %s, then check that it kept the server with 'agentiscale client list'.\n", c.name())
		}
	}
	for _, refresh := range refreshes {
		refresh()
	}
}

// connected is the name of the entry that connects a client to all of the
// owner's nodes: the first in name order that is turned on, or else the first
// that is turned off, or "".
func connected(have map[string]mcpEntry) string {
	off := ""
	for _, n := range slices.Sorted(maps.Keys(have)) {
		switch e := have[n]; {
		case e.Idle || !servesAll(e):
		case !e.Disabled:
			return n
		case off == "":
			off = n
		}
	}
	return off
}

// limited is the name of the first of agentiscale's servers in have that does
// not serve all of the owner's nodes, those turned on before those turned off,
// or "": one that the owner set up for one node, or a release that connected
// each node by itself. For a client that the owner named to connect it, a
// server turned off that a plugin of theirs brings does not count: turning it
// off is how disconnect says to take it away, as it cannot remove it.
func limited(have map[string]mcpEntry, named bool) string {
	off := ""
	for _, n := range slices.Sorted(maps.Keys(have)) {
		switch e := have[n]; {
		case e.Idle || !ours(e) || servesAll(e):
		case !e.Disabled:
			return n
		case off == "" && !(named && e.Plugin != ""):
			off = n
		}
	}
	return off
}

// limit says why e, the server named name, does not serve all of the owner's
// nodes.
func limit(name string, e mcpEntry) string {
	off := ""
	if e.Disabled {
		off = ", and is turned off"
	}
	if startsNode(e) {
		return fmt.Sprintf("its server %s starts agentiscaled, which has no MCP server any more%s", entryLabel(name, e), off)
	}
	return fmt.Sprintf("its server %s is set up for one node only%s", entryLabel(name, e), off)
}

// entryLabel is how to name the entry e, named name, to the owner: with the
// plugin that brings it, which is what they can remove or turn on.
func entryLabel(name string, e mcpEntry) string {
	if e.Plugin == "" || e.Plugin == name {
		return strconv.Quote(name)
	}
	return fmt.Sprintf("%q (plugin %s)", name, e.Plugin)
}

// openApp is a client app that may rewrite its configuration while it is
// open, from what it read at start, and so drop a server added meanwhile:
// Claude Desktop does.
type openApp interface {
	client
	// open tells whether the app is open, or why that cannot be told.
	open(ctx context.Context) (bool, error)
}

// closed tells whether app is known to be closed, after asking the owner to
// quit it, and says why its configuration is left as it is when it is not.
func closed(ctx context.Context, out io.Writer, in *bufio.Reader, app openApp, say func(string, ...any)) bool {
	retry := fmt.Sprintf("Quit it (Cmd+Q), then run 'agentiscale client connect %s'.", app.id())
	open, err := app.open(ctx)
	switch {
	case ctx.Err() != nil:
		return false
	case err != nil:
		// It may be open, and the server lost: write nothing.
		say("could not tell whether it is open (%v); left it as it is. %s", err, retry)
		return false
	case !open || askToQuit(ctx, out, in, app.name(), app):
		return true
	case ctx.Err() != nil:
		fmt.Fprintln(out)
		return false
	}
	say("is open, or could not be checked again, and it rewrites its configuration while open, which can drop a server added meanwhile; left it as it is. %s", retry)
	return false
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

// disconnect removes every agentiscale server from each client, whichever
// nodes it reaches, and leaves every other server as it is.
func disconnect(ctx context.Context, out io.Writer, list []client) {
	fmt.Fprintln(out, "Agent clients:")
	for _, c := range list {
		if ctx.Err() != nil {
			return
		}
		if !c.installed() {
			fmt.Fprintf(out, "  %s: not installed.\n", c.name())
			continue
		}
		// Removing a server can uncover another of its name, such as a
		// plugin's, and uninstalling a plugin removes all of its servers, so
		// this reads them again after each.
		type server struct{ name, plugin string }
		done := map[server]bool{}
		for {
			have, err := c.entries(ctx)
			if err != nil {
				fmt.Fprintf(out, "  %s: could not read its configuration (%v); left it as it is.\n", c.name(), err)
				break
			}
			names := slices.Sorted(maps.Keys(have))
			i := slices.IndexFunc(names, func(n string) bool {
				return ours(have[n]) && !done[server{n, have[n].Plugin}]
			})
			if i < 0 {
				if len(done) == 0 {
					fmt.Fprintf(out, "  %s: not connected.\n", c.name())
				}
				break
			}
			n, e := names[i], have[names[i]]
			done[server{n, e.Plugin}] = true
			did, err := c.remove(ctx, n, e)
			if ctx.Err() != nil {
				// Stopped, as with Ctrl-C.
				fmt.Fprintln(out)
				return
			}
			if step := (*stepError)(nil); errors.As(err, &step) {
				fmt.Fprintf(out, "  %s: %s:\n%s", c.name(), step.why, step.step)
				continue
			}
			if err != nil {
				fmt.Fprintf(out, "  %s: %v. Remove %q from its configuration yourself.\n", c.name(), err, n)
				continue
			}
			fmt.Fprintf(out, "  %s: %s\n", c.name(), did)
		}
	}
}

// state says whether the client is connected.
func state(ctx context.Context, c client) string {
	if !c.installed() {
		return "not installed"
	}
	have, err := c.entries(ctx)
	if err != nil {
		return fmt.Sprintf("could not read its configuration (%v)", err)
	}
	found := connected(have)
	switch {
	case found != "" && have[found].Disabled:
		return "connected as " + entryLabel(found, have[found]) + ", but turned off"
	case found != "":
		return withCaveat(c, have[found], "connected as "+entryLabel(found, have[found]))
	}
	if one := limited(have, false); one != "" {
		return "not connected to all your nodes: " + limit(one, have[one])
	}
	return "not connected"
}

// PrintSteps tells the owner how to connect each client by hand with exe, the
// agentiscale it starts.
func PrintSteps(out io.Writer, exe string) {
	e := newEntry(exe)
	fmt.Fprintf(out, "\nConnect your agents to agentiscale:\n\n  Claude Code:\n%s\n  Codex CLI:\n%s\n  Claude Desktop:\n%s", newClaudeCode().step(e), newCodexClient().step(e), newClaudeDesktop().step(e))
}

// BringsPlugin tells which of the runtimes claude and codex get the
// agentiscale plugin, with its skill, when the clients in a checked choice
// are connected.
func BringsPlugin(ctx context.Context, choice string) map[string]bool {
	brings := map[string]bool{}
	for _, c := range selected(choice) {
		switch c := c.(type) {
		case *claudeCode:
			brings[c.id()] = c.installed()
		case *codexClient:
			brings[c.id()] = c.bringsPlugin(ctx)
		}
	}
	return brings
}

// backupFile copies a configuration file next to itself before it is changed,
// and answers where. It never writes over an earlier copy, such as the one from
// the change before this in the same second.
func backupFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	stem := path + ".agentiscale-" + time.Now().UTC().Format("20060102T150405Z")
	backup := stem + ".bak"
	for i := 2; ; i++ {
		f, err := os.OpenFile(backup, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			backup = fmt.Sprintf("%s-%d.bak", stem, i)
			continue
		} else if err != nil {
			return "", err
		}
		_, err = f.Write(b)
		return backup, errors.Join(err, f.Close())
	}
}

// onPath checks that a client can start the plugin's server, which runs
// agentiscale by name, from PATH, while connecting finds it next to
// agentiscaled as well (e's command).
func onPath(e mcpEntry) error {
	if _, err := exec.LookPath(Command); err != nil {
		return fmt.Errorf("the agentiscale plugin starts %s from PATH, and PATH has none: add %s to PATH, then connect again", Command, filepath.Dir(e.Command))
	}
	return nil
}

// notOnPath says that client cannot start the plugin's server when
// agentiscale is not on PATH, or "".
func notOnPath(client string) string {
	if _, err := exec.LookPath(Command); err != nil {
		return fmt.Sprintf("but %s is not on PATH, so %s cannot start the plugin's server", Command, client)
	}
	return ""
}
