package caller

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

const contextUsage = `usage: agentiscale context [show|list|use NAME|remove NAME]

agentiscale reaches one node, the current one, from every shell and agent
client that runs it. 'agentiscaled up' adds the node it brings up, and makes
it current when no other working node is, or when you say so (-use, or yes
in its terminal); the default node's context is "default".

  show            print the current context's name (the default command)
  list|ls [-json] list the contexts; * marks the current one
  use NAME        make NAME the current context
  remove|rm NAME  forget NAME's context; the node itself stays as it is

Another node, for one command or one shell, in this order:
  -data-dir DIR or -context NAME   one command
  AGENTISCALE_DATA_DIR=DIR         a shell or a process an integration starts
  AGENTISCALE_CONTEXT=NAME         a shell, by the node's context`

// RunContext is `agentiscale context`: it shows and switches the node that
// agentiscale reaches when neither -data-dir nor AGENTISCALE_DATA_DIR names
// one (nodestate.ClientFile).
func RunContext(args []string, out, errOut io.Writer) error {
	cmd := "show"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "show":
		if len(args) != 0 {
			return errors.New(contextUsage)
		}
		s, err := nodestate.LoadClientSettings()
		if err != nil {
			return err
		}
		// The context this shell's commands use: the one ContextEnv
		// names, if it does, as docker context show does.
		if name := os.Getenv(nodestate.ContextEnv); name != "" && os.Getenv(nodestate.DataDirEnv) == "" {
			if _, ok := s.Context(name); !ok {
				return fmt.Errorf("%s=%s: no such context (have %s)", nodestate.ContextEnv, name, strings.Join(s.Names(), ", "))
			}
			fmt.Fprintln(out, name)
		} else {
			fmt.Fprintln(out, s.CurrentName())
		}
		warnOverride(errOut)
		return nil
	case "list", "ls":
		return listContexts(args, out, errOut)
	case "use":
		if len(args) != 1 {
			return errors.New(contextUsage)
		}
		c, err := nodestate.UseContext(args[0])
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "agentiscale now reaches the node in %s (context %q). An agent client reaches your nodes on all networks either way, and lists this one first once it starts its agentiscale MCP server again.\n", cli.HomeRelative(c.DataDir), args[0])
		warnOverride(errOut)
		return nil
	case "remove", "rm":
		if len(args) != 1 {
			return errors.New(contextUsage)
		}
		wasCurrent, err := nodestate.RemoveContext(args[0])
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Removed context %q.", args[0])
		if wasCurrent {
			fmt.Fprintf(out, " agentiscale reaches the default node again.")
		}
		fmt.Fprintln(out)
		return nil
	case "help", "-h", "-help", "--help":
		fmt.Fprintln(out, contextUsage)
		return nil
	}
	return fmt.Errorf("unknown context command %q\n%s", cmd, contextUsage)
}

func listContexts(args []string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet("context list", flag.ContinueOnError)
	fs.SetOutput(errOut)
	asJSON := fs.Bool("json", false, "Print the contexts as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(contextUsage)
	}
	s, err := nodestate.LoadClientSettings()
	if err != nil {
		return err
	}
	current := s.CurrentName()
	if *asJSON {
		type entry struct {
			Name    string `json:"name"`
			DataDir string `json:"data_dir"`
			Current bool   `json:"current"`
		}
		list := []entry{}
		for _, n := range s.Names() {
			c, _ := s.Context(n)
			list = append(list, entry{Name: n, DataDir: c.DataDir, Current: n == current})
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(list)
	}
	var t cli.Table
	t.Row("", "NAME", "NODE DATA DIRECTORY")
	for _, n := range s.Names() {
		c, _ := s.Context(n)
		mark := ""
		if n == current {
			mark = "*"
		}
		t.Row(mark, n, cli.HomeRelative(c.DataDir))
	}
	if _, err := t.WriteTo(out); err != nil {
		return err
	}
	warnOverride(errOut)
	return nil
}

// warnOverride says when AGENTISCALE_DATA_DIR or AGENTISCALE_CONTEXT
// sends this shell's commands to another node than the current context's.
func warnOverride(errOut io.Writer) {
	if dir := os.Getenv(nodestate.DataDirEnv); dir != "" {
		fmt.Fprintf(errOut, "%s is set: commands in this shell reach the node in %s instead.\n", nodestate.DataDirEnv, cli.HomeRelative(dir))
	} else if name := os.Getenv(nodestate.ContextEnv); name != "" {
		fmt.Fprintf(errOut, "%s is set: commands in this shell reach context %q, whatever the current one is.\n", nodestate.ContextEnv, name)
	}
}
