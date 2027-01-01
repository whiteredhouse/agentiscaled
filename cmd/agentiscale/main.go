// Command agentiscale is the agentiscale client: it finds and calls the
// agents of your network through the node on this machine (agentiscaled),
// over the node's local socket, and serves the node's MCP tools to agent
// clients such as Claude Desktop, Claude Code and Codex CLI.
//
// It is built without the node, so it stays small; the packages that ship
// agentiscaled ship it next to it.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
	"github.com/whiteredhouse/agentiscaled/internal/clients"
)

const usage = `agentiscale calls the agents of your agentiscale network through the node on
this machine (agentiscaled).

Commands:
  network agent list         discover agents on this node and its network peers
  network agent card AGENT   read a discovered agent's current A2A card
  network tool find|describe|call
                             find, describe and call MCP tools that other
                             nodes offer
  task     send a task to an agent, wait for it to finish, or cancel it
           (send, wait, cancel)
  client   connect agent clients such as Claude Code, Claude Desktop and
           Codex CLI to agentiscale, or disconnect them (list, connect,
           disconnect)
  mcp      serve your nodes' MCP tools on stdio for agent clients
  skill    print or install the skill for finding and calling agents
  context  show or switch the node that agentiscale reaches
           (show, list, use, remove)
  version  print the version

Each command reaches the current node: the first one 'agentiscaled up' brought
up, until 'up' or 'agentiscale context use' switches to another. -data-dir or
-context, or AGENTISCALE_DATA_DIR or AGENTISCALE_CONTEXT in a shell, names
another node instead. Set up and run the node itself with agentiscaled (see
agentiscaled help).
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if caller.InTurn() {
		// A hosted agent's turn may call the network through the turn,
		// and nothing that acts as the node's owner.
		if err := caller.TurnCommand(os.Args[1:]); err != nil {
			log.Print(err)
			os.Exit(caller.ExitCode(err))
		}
	}
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "network":
		err = caller.RunNetwork(ctx, args, os.Stdin, os.Stdout, os.Stderr)
	case "mcp":
		// Standard output carries MCP messages; errors go to standard error.
		err = caller.RunMCP(ctx, args)
	case "client":
		clients.Release = version
		err = clients.Run(ctx, args, os.Stdout)
	case "task":
		err = runTasks(ctx, args, os.Stdin, os.Stdout, os.Stderr)
	case "skill":
		err = caller.RunSkill(args, os.Stdout, os.Stderr)
	case "context":
		err = caller.RunContext(args, os.Stdout, os.Stderr)
	case "version":
		fmt.Println(versionString())
		return
	case "help", "-h", "-help", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		err = fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil {
		// task send and task wait say with the exit status how the task
		// ended.
		log.Print(err)
		os.Exit(caller.ExitCode(err))
	}
}
