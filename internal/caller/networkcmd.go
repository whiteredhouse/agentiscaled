package caller

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/cli"
	"github.com/whiteredhouse/agentiscaled/internal/nodestate"
)

const networkUsage = "usage: agentiscale network agent list [flags]\n       agentiscale network agent card [flags] AGENT\n" + toolUsageLines

// RunNetwork lists local and remote agents and reads their current A2A
// cards, and finds, describes and calls remote MCP tools.
func RunNetwork(ctx context.Context, args []string, stdin io.Reader, out, errOut io.Writer) error {
	if len(args) > 0 && args[0] == "tool" {
		return RunTool(ctx, args[1:], stdin, out, errOut)
	}
	if len(args) < 2 || args[0] != "agent" || (args[1] != "list" && args[1] != "card") {
		if len(args) > 0 && (args[len(args)-1] == "-h" || args[len(args)-1] == "--help") {
			fmt.Fprintln(errOut, networkUsage)
			return nil
		}
		return errors.New(networkUsage)
	}
	card := args[1] == "card"
	fs := flag.NewFlagSet("network agent "+args[1], flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() {
		if card {
			fmt.Fprintln(errOut, "usage: agentiscale network agent card [flags] AGENT\nRead the current JSON card of a local or remote agent.")
		} else {
			fmt.Fprintln(errOut, "usage: agentiscale network agent list [flags]\nList the agents hosted here and those discovered on other nodes.")
		}
		fs.PrintDefaults()
	}
	dir := nodestate.DataDirFlags(fs, "Data directory of the running node")
	var peer string
	var asJSON bool
	if card {
		fs.StringVar(&peer, "peer", "", "Peer ID of the node that offers AGENT")
		fs.BoolVar(&asJSON, "json", false, "Print compact JSON (the default is indented JSON)")
	} else {
		fs.BoolVar(&asJSON, "json", false, "Print agents as JSON")
	}
	pos, err := cli.ParseInterleaved(fs, args[2:])
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if card && len(pos) != 1 || !card && len(pos) != 0 {
		return errors.New(networkUsage)
	}
	var name AgentName
	if card {
		if name, err = ParseAgentName(pos[0]); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client, err := openNetwork(ctx, *dir)
	if err != nil {
		return err
	}
	defer client.Close()
	if card {
		target, _, err := findAgent(ctx, client, name, peer, 0, false)
		if err != nil {
			return safeError(err)
		}
		data, err := client.Card(ctx, target)
		if err != nil {
			return safeError(err)
		}
		enc := json.NewEncoder(out)
		if !asJSON {
			enc.SetIndent("", "  ")
		}
		return enc.Encode(json.RawMessage(data))
	}
	list, err := listNetworkAgents(ctx, client)
	if err != nil {
		return safeError(err)
	}
	if asJSON {
		return json.NewEncoder(out).Encode(list)
	}
	if len(list.Agents) == 0 {
		_, err := fmt.Fprintln(out, "No agents found.")
		return err
	}
	now := time.Now()
	// A drain reason can hold wide characters, so the table pads by
	// display width.
	var table cli.Table
	table.Row("AGENT", "PEER", "STATUS", "RUNTIME", "MODEL", "ISOLATION", "DESCRIPTION")
	for _, agent := range list.Agents {
		where := agent.PeerID
		if where == "" {
			where = "local"
		}
		description := strings.Join(strings.Fields(terminalSafe(agent.Description)), " ")
		// The same words as agent list: draining while the agent still
		// has work, then drained. The reason is a single line of
		// printable text (Drain).
		state := "available"
		if agent.Draining != nil {
			state = terminalSafe(agent.Draining.State(now))
		}
		// An agent its node couldn't start fails each task: why comes
		// first, then any drain.
		if agent.Unavailable != "" {
			why := "unavailable: " + terminalSafe(agent.Unavailable)
			if agent.Draining != nil {
				why += "; " + state
			}
			state = why
		}
		// Runtime is a plain word (ValidRuntime); a node too old to say
		// shows "-".
		runtime := agent.Runtime
		if runtime == "" {
			runtime = "-"
		}
		// The model is a plain word too (ValidModel): "(default)" when the
		// runtime picks it, "-" when the node does not say.
		// The isolation level is a plain word (ValidIsolation), and "-"
		// when the node does not say, which is not none.
		isolation := agent.Isolation
		if isolation == "" {
			isolation = "-"
		}
		table.Row(agent.Service.String(), where, state, runtime, ShownModel(agent.Model), isolation, description)
	}
	_, err = table.WriteTo(out)
	return err
}

func listNetworkAgents(ctx context.Context, client agentNetwork) (AgentList, error) {
	if turn, ok := client.(*turnNetwork); ok {
		return turn.agents(ctx)
	}
	info, err := client.localAgents(ctx)
	// A node hosting no agents has a mesh socket but no local agent socket.
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return AgentList{}, fmt.Errorf("list this node's agents: %w", err)
	}
	remote, err := client.remoteAgents(ctx, "", info.PeerID)
	if err != nil {
		return AgentList{}, fmt.Errorf("discover the network's agents: %w", err)
	}
	list := ListedAgents(info, "", nil)
	list.Agents = append(list.Agents, remote...)
	slices.SortFunc(list.Agents, func(a, b AgentRow) int {
		return cmp.Or(cmp.Compare(a.Service, b.Service), cmp.Compare(a.PeerID, b.PeerID))
	})
	return list, nil
}
