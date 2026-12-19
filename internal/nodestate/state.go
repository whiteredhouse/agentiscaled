// Package nodestate describes files shared by the running node and its clients.
package nodestate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/cli"
)

// DataDirEnv selects the node's data directory for every command that
// takes -data-dir, unless the flag is given.
const DataDirEnv = "AGENTISCALE_DATA_DIR"

// PluginDataDirEnv is the data directory the Claude Code plugin's MCP
// server reaches, from the plugin's data_dir setting. Claude Code sets it
// for that server only, empty when the setting is, so that DataDirEnv in
// its environment still counts then.
const PluginDataDirEnv = "AGENTISCALE_PLUGIN_DATA_DIR"

// DefaultDataDir locates this user's node data.
func DefaultDataDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ".agentiscale"
	}
	return filepath.Join(dir, "agentiscale")
}

// SelectedDataDir is the default of a command's -data-dir: a nonempty
// DataDirEnv, else DefaultDataDir. Only the flag's default changes: a node
// in another directory than DefaultDataDir is still told apart from the
// default one (its service, client entry and printed commands name it).
func SelectedDataDir() string {
	if dir := os.Getenv(DataDirEnv); dir != "" {
		return dir
	}
	return DefaultDataDir()
}

// RuntimeConfigDir resolves the configured or default owner runtime directory.
func RuntimeConfigDir(variable, defaultDir string) (string, error) {
	return RuntimeConfigDirOf(os.Getenv(variable), defaultDir)
}

// RuntimeConfigDirOf is the owner runtime directory that a variable with
// value dir names: dir itself, or defaultDir in the home directory when
// dir is empty.
func RuntimeConfigDirOf(dir, defaultDir string) (string, error) {
	if dir != "" {
		return filepath.Abs(dir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, defaultDir), nil
}

const HaltFile = "node-halted.json"

// Halt records why the node stopped retrying its network.
type Halt struct {
	Reason  string    `json:"reason"`
	Network string    `json:"network,omitempty"`
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

// LoadHalt returns the persisted reason or nil when the node can run.
func LoadHalt(dataDir string) (*Halt, error) {
	b, err := os.ReadFile(filepath.Join(dataDir, HaltFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var h Halt
	if err := json.Unmarshal(b, &h); err != nil {
		return nil, fmt.Errorf("%s: %w", HaltFile, err)
	}
	// The line is worded here, in memory, for every reader: a halt saved by
	// an older version names a bare 'agentiscaled reset', which in a shell
	// whose DataDirEnv selects another node would clear that node. Reading
	// never writes the file, so a reset between two reads stays done.
	dir := dataDir
	if abs, err := filepath.Abs(dataDir); err == nil {
		dir = abs
	}
	if msg := HaltMessage(h.Reason, h.Network, dir); msg != "" {
		h.Message = msg
	}
	return &h, nil
}

// Reasons a node halts.
const (
	HaltNetworkGone        = "network_gone"
	HaltRemoved            = "removed"
	HaltCredentialRefused  = "credential_refused"
	HaltSigningKeyRejected = "signing_key_rejected"
)

// HaltMessage is a halt's one line, which names the fix for the node in
// dataDir, or "" for a reason it does not know.
func HaltMessage(reason, network, dataDir string) string {
	fix := fmt.Sprintf("Run %s, then %s,", QuoteCommand(ResetCommand(dataDir)), QuoteCommand(UpCommand(dataDir)))
	name := "network " + network
	if network == "" {
		name = "its network"
	}
	switch reason {
	case HaltNetworkGone:
		return fmt.Sprintf("This node stopped: %s no longer exists. %s to join your current network.", name, fix)
	case HaltRemoved:
		return fmt.Sprintf("This node stopped: it was removed from %s. %s to join again as a new node.", name, fix)
	case HaltCredentialRefused:
		return fmt.Sprintf("This node stopped: %s no longer accepts its credential. %s to join again.", name, fix)
	case HaltSigningKeyRejected:
		return fmt.Sprintf("This node stopped: %s is signed with a key this node no longer trusts. %s to join again.", name, fix)
	}
	return ""
}

// UpCommand and ResetCommand name the node's directory even for the
// default node: they may run in a shell whose DataDirEnv selects another
// node, which a bare reset would clear.
func UpCommand(dataDir string) string {
	return "agentiscaled up -data-dir " + cli.ShellQuote(dataDir)
}

// ResetCommand is UpCommand's reset.
func ResetCommand(dataDir string) string {
	return "agentiscaled reset -data-dir " + cli.ShellQuote(dataDir)
}

// QuoteCommand sets a command apart in a sentence: in single quotes, or in
// double quotes when it quotes a path itself.
func QuoteCommand(command string) string {
	if strings.Contains(command, "'") {
		return `"` + command + `"`
	}
	return "'" + command + "'"
}

// CheckHalt returns the node's own diagnostic before a client tries its socket.
func CheckHalt(dir string) error {
	h, err := LoadHalt(dir)
	if err != nil {
		return err
	}
	if h != nil {
		return errors.New(h.Message)
	}
	return nil
}
