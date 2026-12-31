package node

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"

	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

const clientsUsage = `usage: agentiscaled client list|connect|disconnect [-data-dir DIR] [client ...]

  list        show which agent clients use this node
  connect     add this node to the clients' MCP configuration (default: every installed one)
  disconnect  remove this node from the clients' MCP configuration (default: every one)

Clients: claude (Claude Code: installs or uninstalls the agentiscale plugin, for the
current node), claude-desktop, codex (Codex CLI: the agentiscale plugin for the
current node, an MCP server entry for another)`

// RunClients is `agentiscaled client`: it connects agent clients to a node
// that `up` set up, or disconnects them, apart from bringing the node up.
// It records the choice, so that a later `up` keeps it.
func RunClients(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "help" {
		return errors.New(clientsUsage)
	}
	cmd := args[0]
	if cmd != "list" && cmd != "connect" && cmd != "disconnect" {
		return fmt.Errorf("unknown client command %q\n%s", cmd, clientsUsage)
	}
	fs := flag.NewFlagSet("client "+cmd, flag.ContinueOnError)
	dataDir := nodestate.DataDirFlags(fs, "Data directory of the node")
	names, err := parseInterleaved(fs, args[1:])
	if err != nil {
		return err
	}
	for _, n := range names {
		if !slices.Contains(clientNames, n) {
			return fmt.Errorf("unknown client %q (have %s)", n, strings.Join(clientNames, ", "))
		}
	}
	if cmd == "list" && len(names) > 0 {
		return errors.New("client list takes no clients")
	}
	dir, err := filepath.Abs(*dataDir)
	if err != nil {
		return err
	}
	if cmd != "list" {
		// Which entry serves which node depends on the current node.
		if _, err := nodestate.LoadClientSettings(); err != nil {
			return fmt.Errorf("cannot tell which node is current (%w); left every agent client as it is", err)
		}
		// connect and disconnect write the settings they read.
		unlock, err := lockSettings(ctx, dir, out, false)
		if err != nil {
			return err
		}
		defer unlock()
	}
	s, err := loadSettings(dir)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no node set up in %s.%s Run %s first", dir, nodestate.CurrentNote(dir), quoteCommand(upCommand(dir)))
	} else if err != nil {
		return err
	}
	switch cmd {
	case "list":
		listClients(ctx, out, dir)
		return nil
	case "connect":
		exe, err := clientExecutable()
		if err != nil {
			return err
		}
		if len(names) == 0 {
			if names = installedClients(); len(names) == 0 {
				fmt.Fprintf(out, "No agent client (%s) is installed.", strings.Join(clientNames, ", "))
				printNextSteps(out, exe, dir)
				return nil
			}
		}
		var in *bufio.Reader
		if interactive() {
			in = bufio.NewReader(os.Stdin)
		}
		connectClients(ctx, out, in, selectClients(strings.Join(names, ",")), exe, dir)
		if err := ctx.Err(); err != nil {
			// Stopped, as with Ctrl-C: the choice is not recorded.
			return err
		}
	case "disconnect":
		if len(names) == 0 {
			names = systemClients()
		}
		disconnectClients(ctx, out, selectClients(strings.Join(names, ",")), dir)
		if err := ctx.Err(); err != nil {
			// Stopped, as with Ctrl-C: the choice is not recorded.
			return err
		}
	}
	s.Clients = withClients(s.Clients, names, cmd == "connect")
	return saveSettings(dir, s)
}

// parseInterleaved parses flags given before, between or after the
// arguments, and answers the arguments; "--" ends the flags, so that an
// argument such as a message can start with a dash.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	return cli.ParseInterleaved(fs, args)
}

// systemClients are the clients this system can have, by their -clients
// names, as auto selects them.
func systemClients() []string {
	var names []string
	for _, n := range clientNames {
		if n != "claude-desktop" || goruntime.GOOS == "darwin" {
			names = append(names, n)
		}
	}
	return names
}

// withClients is the saved -clients value after connecting (add) or
// disconnecting the named clients. auto stays auto when clients are added,
// since it already takes every installed one.
func withClients(saved string, names []string, add bool) string {
	var base []string
	switch saved {
	case "", clientsAuto:
		if add {
			return clientsAuto
		}
		base = systemClients()
	case "none":
	default:
		for _, n := range strings.Split(saved, ",") {
			base = append(base, strings.TrimSpace(n))
		}
	}
	var list []string
	for _, n := range clientNames {
		inBase, named := slices.Contains(base, n), slices.Contains(names, n)
		if add && (inBase || named) || !add && inBase && !named {
			list = append(list, n)
		}
	}
	if len(list) == 0 {
		return "none"
	}
	return strings.Join(list, ",")
}

// listClients says, for each client this system can have, whether it
// uses the node.
func listClients(ctx context.Context, out io.Writer, dataDir string) {
	for _, n := range systemClients() {
		c := selectClients(n)[0]
		fmt.Fprintf(out, "%-15s (%s): %s\n", c.name(), n, clientState(ctx, c, dataDir))
	}
}

func clientState(ctx context.Context, c agentClient, dataDir string) string {
	if !c.installed() {
		return "not installed"
	}
	have, err := c.entries(ctx)
	if err != nil {
		return fmt.Sprintf("could not read its configuration (%v)", err)
	}
	found, shared := entryForNode(have, dataDir), sharedEntry(have, dataDir)
	switch {
	case shared != "" && (found == "" || have[found].Disabled):
		return withCaveat(c, have[shared], "reaches this node through "+entryLabel(shared, have[shared])+", which serves all your nodes")
	case found == "":
		return "not connected"
	case have[found].Disabled:
		return "connected as " + entryLabel(found, have[found]) + ", but turned off"
	default:
		return withCaveat(c, have[found], "connected as "+entryLabel(found, have[found]))
	}
}

// otherNodes are the names of the saved contexts other than that of the node
// in dataDir.
func otherNodes(dataDir string) []string {
	s, err := nodestate.LoadClientSettings()
	if err != nil {
		return nil
	}
	own := s.NameOf(dataDir)
	return slices.DeleteFunc(slices.Sorted(maps.Keys(s.Contexts)), func(n string) bool { return n == own })
}

// disconnectClients removes every entry that serves the node from each
// client's MCP configuration, and leaves every other entry as it is.
func disconnectClients(ctx context.Context, out io.Writer, clients []agentClient, dataDir string) {
	fmt.Fprintln(out, "Agent clients:")
	if !clientSettingsReadable(out) {
		return
	}
	for _, c := range clients {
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
				return servesNode(have[n], dataDir) && !done[server{n, have[n].Plugin}]
			})
			if i < 0 {
				if shared := sharedEntry(have, dataDir); shared != "" {
					fmt.Fprintf(out, "  %s: still reaches this node through %s, which serves all your nodes. Disconnect the current node to remove it for all of them. To keep the app on one network, use an entry that runs 'agentiscale mcp -context NAME' instead.\n", c.name(), entryLabel(shared, have[shared]))
				} else if len(done) == 0 {
					fmt.Fprintf(out, "  %s: not connected to this node.\n", c.name())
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
			if others := otherNodes(dataDir); follows(e) && !oldClientEntry(e) && len(others) > 0 {
				fmt.Fprintf(out, "  %s reached your other nodes through it too: %s.\n", c.name(), strings.Join(others, ", "))
			}
		}
	}
}
