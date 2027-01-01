package agentrules

import (
	"errors"
	"fmt"
	"slices"
)

// OwnVMAgent is what of an agent's saved settings decides whether
// `agentiscaled exec -own-vm` runs it, by their names there.
type OwnVMAgent struct {
	Runtime string `json:"runtime"`
	// ACP runs the runtime's CLI as its own ACP agent.
	ACP bool `json:"acp"`
	// OwnConfig gives the agent a configuration of its own in place of its
	// owner's.
	OwnConfig bool `json:"own_config"`
}

// Why exec -own-vm refuses an agent. Each caller words it for the settings
// its users change.
var (
	ErrOwnVMACP         = errors.New("nothing would hold an ACP agent's runs read-only")
	ErrOwnVMRuntime     = errors.New("without the node's sandbox nothing would hold the runtime's runs read-only")
	ErrOwnVMOwnerConfig = errors.New("it needs a configuration of its own")
)

// ownVMRuntimes are, by system (GOOS), the runtimes whose own settings hold
// their runs read-only on a machine of the agent's own, with no sandbox of
// the node's: RT-LVL-9 in docs/runtime-standard.md, whose status by platform
// the node's tests check against this.
var ownVMRuntimes = map[string][]string{
	"linux": {"claude"},
}

// OwnVMRuntimes are the runtimes that exec -own-vm runs on the system goos.
func OwnVMRuntimes(goos string) []string { return slices.Clone(ownVMRuntimes[goos]) }

// CheckOwnVM says why `agentiscaled exec -own-vm` refuses a on the system
// goos, as an error that wraps one of the ErrOwnVM errors, or nil when it
// runs it.
func CheckOwnVM(goos string, a OwnVMAgent) error {
	switch {
	case a.ACP || a.Runtime == "acp":
		return ErrOwnVMACP
	case !slices.Contains(ownVMRuntimes[goos], a.Runtime):
		return fmt.Errorf("%s on %s: %w", a.Runtime, goos, ErrOwnVMRuntime)
	case !a.OwnConfig:
		return ErrOwnVMOwnerConfig
	}
	return nil
}
