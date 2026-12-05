package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"text/tabwriter"
)

const runtimesUsage = `usage: agentiscaled runtime list
       agentiscaled runtime check -command "my-agent acp" [flags]

list: List supported runtimes and look up their default commands on PATH.
CONFIG DIR is the user config directory selected by the current shell.
grok-acp is the acp runtime with its command line.

check: Check that an agent that speaks ACP keeps the agentiscale runtime
contract (docs/add-agentiscale-support.md).
`

func RunRuntimes(ctx context.Context, args []string, out io.Writer) error {
	if len(args) > 0 && args[0] == "check" {
		return runRuntimeCheck(ctx, args[1:], out)
	}
	list := len(args) > 0 && args[0] == "list"
	if list {
		args = args[1:]
	}
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		_, err := fmt.Fprint(out, runtimesUsage)
		return err
	}
	if !list || len(args) != 0 {
		return errors.New(runtimesUsage)
	}

	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "RUNTIME\tCOMMAND\tEXECUTABLE\tCONFIG DIR")
	for _, name := range runtimeNames() {
		spec := runtimes[name]
		if spec.defaultCommand == "" {
			// An ACP agent's command is the owner's choice (-command).
			fmt.Fprintf(table, "%s\t-\tset with -command\t-\n", name)
			continue
		}
		executable, err := exec.LookPath(spec.defaultCommand)
		if err != nil {
			executable = "not found on PATH"
		}
		configDir, err := spec.ownerConfigDir()
		if err != nil {
			configDir = "unavailable"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", name, spec.defaultCommand, executable, homeRelative(configDir))
	}
	for _, name := range runtimeChoices() {
		preset, ok := acpPresets[name]
		if !ok {
			continue
		}
		program, _, _ := splitACPCommand(preset)
		executable, err := exec.LookPath(program)
		if err != nil {
			executable = "not found on PATH"
		}
		// A preset is acp with a command line (acpPresets).
		fmt.Fprintf(table, "%s\t%s\t%s\t-\n", name, preset, executable)
	}
	return table.Flush()
}
