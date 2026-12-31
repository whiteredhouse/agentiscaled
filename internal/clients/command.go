package clients

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

const usage = `usage: agentiscale client list|connect|disconnect [client ...]

  list        show which agent clients are connected to agentiscale
  connect     connect the clients to agentiscale (default: every installed one)
  disconnect  remove agentiscale from the clients (default: every one)

A connected client reaches every node you have on this machine, now or later.

Clients: claude (Claude Code) and codex (Codex CLI), which get the agentiscale
plugin, and claude-desktop, which gets an MCP server entry`

// Run is `agentiscale client`: it connects agent clients to agentiscale, or
// disconnects them. It saves the choice for the user, which `agentiscaled up`
// keeps.
func Run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "help" {
		return errors.New(usage)
	}
	cmd := args[0]
	if cmd != "list" && cmd != "connect" && cmd != "disconnect" {
		return fmt.Errorf("unknown client command %q\n%s", cmd, usage)
	}
	named, err := cli.ParseInterleaved(flag.NewFlagSet("client "+cmd, flag.ContinueOnError), args[1:])
	if err != nil {
		return err
	}
	if err := checkNames(named); err != nil {
		return err
	}
	if cmd == "list" {
		if len(named) > 0 {
			return errors.New("client list takes no clients")
		}
		for _, c := range selected(Auto) {
			fmt.Fprintf(out, "%-15s (%s): %s\n", c.name(), c.id(), state(ctx, c))
		}
		return nil
	}
	// The choice is saved there: a file that cannot be read cannot be
	// written either, and is found out before any client is changed.
	if _, err := nodestate.LoadClientSettings(); err != nil {
		return fmt.Errorf("%w; left every agent client as it is", err)
	}
	var save func(saved string) string
	if cmd == "connect" {
		exe, err := cli.StableExecutable()
		if err != nil {
			return err
		}
		save = func(saved string) string { return Add(saved, strings.Join(named, ",")) }
		if len(named) == 0 {
			save = func(string) string { return Auto }
			if named = Installed(); len(named) == 0 {
				fmt.Fprintf(out, "No agent client (%s) is installed.", strings.Join(systemClients(), ", "))
				PrintSteps(out, exe)
				return nil
			}
		}
		var in *bufio.Reader
		if cli.IsTerminal(os.Stdin) && cli.IsTerminal(os.Stdout) {
			in = bufio.NewReader(os.Stdin)
		}
		Connect(ctx, out, in, strings.Join(named, ","), exe)
	} else {
		if len(named) == 0 {
			named = systemClients()
		}
		disconnect(ctx, out, selected(strings.Join(named, ",")))
		save = func(saved string) string { return without(saved, named) }
	}
	if err := ctx.Err(); err != nil {
		// Stopped, as with Ctrl-C: the choice is not saved.
		return err
	}
	return nodestate.ChangeAgentClients(save)
}
