package nodestate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
)

// ClientFile is the client's own settings file (ClientFilePath): it names
// the nodes the client knows, as contexts, and the current one, which every
// command that reaches a node uses when neither -data-dir nor DataDirEnv
// names one. A shell, `agentiscale mcp` started by Claude Desktop, Codex or
// the Claude Code plugin, and the node's own commands all read this one
// file, so they all reach the same node.
const ClientFile = "client.json"

// DefaultContext is the default node's context. It is always there: as
// saved, once a command has made it current, or else in DefaultDataDir.
const DefaultContext = "default"

// NodeContext is a node the client can talk to. Today that is a node on
// this machine, reached by its data directory's socket.
type NodeContext struct {
	DataDir string `json:"data_dir"`
}

// ClientFileVersion is the version of ClientFile's format that this
// agentiscale reads and writes. A file without one is version 1.
const ClientFileVersion = 1

// ClientSettings is what ClientFile holds.
type ClientSettings struct {
	// Version is ClientFileVersion when written; a file from a newer
	// agentiscale is refused rather than read wrongly or written over.
	Version int `json:"version"`
	// Current names the current context; empty is DefaultContext.
	Current  string                 `json:"current_context,omitempty"`
	Contexts map[string]NodeContext `json:"contexts,omitempty"`
	// AgentClients is the owner's choice of the agent clients to connect
	// (package clients), or "" when they have not made one. It is one choice
	// for all of their nodes, since a connected client reaches every one.
	AgentClients string `json:"agent_clients,omitempty"`
}

// HomeConfigDir is the agentiscale directory of the user's configuration
// directory as their home alone names it, the same in every process of
// theirs: a process started without XDG_CONFIG_HOME, as Codex starts its
// MCP servers, finds the same directory as the shell. On macOS that is
// DefaultDataDir; elsewhere ~/.config/agentiscale, which is DefaultDataDir
// unless XDG_CONFIG_HOME names another directory.
func HomeConfigDir() string {
	if goruntime.GOOS == "darwin" || goruntime.GOOS == "windows" {
		return DefaultDataDir()
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return DefaultDataDir()
	}
	return filepath.Join(home, ".config", "agentiscale")
}

// ClientFilePath is where ClientFile is: in HomeConfigDir.
func ClientFilePath() string {
	return filepath.Join(HomeConfigDir(), ClientFile)
}

// LoadClientSettings reads ClientFile; a missing file is empty settings.
func LoadClientSettings() (ClientSettings, error) {
	var s ClientSettings
	b, err := os.ReadFile(ClientFilePath())
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	} else if err != nil {
		return s, err
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("%s: %w", ClientFilePath(), err)
	}
	if s.Version > ClientFileVersion {
		return ClientSettings{}, fmt.Errorf("%s is version %d, from a newer agentiscale than this one (which reads version %d): upgrade agentiscale", ClientFilePath(), s.Version, ClientFileVersion)
	}
	return s, nil
}

// Context is the named context, and whether there is one by that name.
// DefaultContext is DefaultDataDir until a command saves the directory it
// had then, so that a process whose XDG_CONFIG_HOME differs finds it too.
func (s ClientSettings) Context(name string) (NodeContext, bool) {
	c, ok := s.Contexts[name]
	if name == DefaultContext && !ok {
		return NodeContext{DataDir: DefaultDataDir()}, true
	}
	return c, ok
}

// CurrentName is the current context's name: DefaultContext when none is
// set, or when the one set is no longer there.
func (s ClientSettings) CurrentName() string {
	if _, ok := s.Contexts[s.Current]; ok {
		return s.Current
	}
	return DefaultContext
}

// Names are the contexts' names, DefaultContext first and the rest sorted.
func (s ClientSettings) Names() []string {
	names := []string{DefaultContext}
	for n := range s.Contexts {
		if n != DefaultContext {
			names = append(names, n)
		}
	}
	slices.Sort(names[1:])
	return names
}

// NamedCurrent is the name of the current context when it is not
// DefaultContext and dataDir is its node's directory, else "": a command
// that reached dataDir without -data-dir or DataDirEnv took it from there.
func NamedCurrent(dataDir string) string {
	if os.Getenv(DataDirEnv) != "" || os.Getenv(ContextEnv) != "" {
		return ""
	}
	s, err := LoadClientSettings()
	if err != nil {
		return ""
	}
	name := s.CurrentName()
	if c, _ := s.Context(name); name == DefaultContext || RealAbs(c.DataDir) != RealAbs(dataDir) {
		return ""
	}
	return name
}

// CurrentNote is a sentence to add where a command finds no node in
// dataDir: when dataDir is the current context's (NamedCurrent), it says
// how to switch back, so that a stale current node is not taken for one
// to set up again. Otherwise it is "".
func CurrentNote(dataDir string) string {
	name := NamedCurrent(dataDir)
	if name == "" {
		return ""
	}
	return fmt.Sprintf(" It is the current node, context %q; 'agentiscale context use %s' switches back to the default node.", name, DefaultContext)
}

// NameOf is the name of the context for the node in dataDir, or "" when
// there is none.
func (s ClientSettings) NameOf(dataDir string) string {
	dir := RealAbs(dataDir)
	for _, n := range s.Names() {
		if c, _ := s.Context(n); RealAbs(c.DataDir) == dir {
			return n
		}
	}
	return ""
}

// CurrentDataDir is the data directory of the current context's node: the
// node that a command reaches when neither -data-dir nor DataDirEnv names
// another.
func CurrentDataDir() (string, error) {
	s, err := LoadClientSettings()
	if err != nil {
		return DefaultDataDir(), err
	}
	c, _ := s.Context(s.CurrentName())
	return c.DataDir, nil
}

// SelectedDataDir is the default of a command's -data-dir and -context
// (DataDirFlags): a nonempty DataDirEnv, else the context a nonempty
// ContextEnv names, both one-off overrides for a shell, else the current
// context's node (CurrentDataDir). It fails, rather than take another
// node, when ContextEnv names no context or ClientFile cannot be read: a
// command such as reset must not act on a node nobody asked for.
func SelectedDataDir() (string, error) {
	if dir := os.Getenv(DataDirEnv); dir != "" {
		return dir, nil
	}
	if dir, err := envContextDir(); err != nil || dir != "" {
		return dir, err
	}
	dir, err := CurrentDataDir()
	if err != nil {
		return "", fmt.Errorf("cannot tell which node is current (%w); name the node with -data-dir", err)
	}
	return dir, nil
}

// UseNode makes the node in dataDir the current context, adding a context
// for it if there is none yet, and answers the context's name and whether
// the current context changed.
func UseNode(dataDir string) (name string, changed bool, err error) {
	name, changed, _, err = addNode(dataDir, true, nil)
	return name, changed, err
}

// UseNodeIf is UseNode while the current context is still the one named
// expected, as when a command chose to switch from it: when another
// command has made another context current meanwhile, it only adds the
// node's context, and answers that other context's name as other.
func UseNodeIf(dataDir, expected string) (name string, changed bool, other string, err error) {
	return addNode(dataDir, true, &expected)
}

// AddNode adds a context for the node in dataDir if there is none yet, and
// leaves the current context as it is; it answers the context's name.
func AddNode(dataDir string) (name string, err error) {
	name, _, _, err = addNode(dataDir, false, nil)
	return name, err
}

func addNode(dataDir string, use bool, expected *string) (name string, changed bool, other string, err error) {
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		return "", false, "", err
	}
	err = updateClientSettings(func(s *ClientSettings) error {
		if name = s.NameOf(dir); name == "" {
			name = s.newName(dir)
		}
		if _, saved := s.Contexts[name]; !saved {
			// The default node's directory is saved too, for processes
			// whose DefaultDataDir differs.
			if s.Contexts == nil {
				s.Contexts = map[string]NodeContext{}
			}
			s.Contexts[name] = NodeContext{DataDir: dir}
		}
		if current := s.CurrentName(); expected != nil && current != *expected && current != name {
			other = current
		} else if use {
			changed = current != name
			s.Current = name
		}
		return nil
	})
	return name, changed, other, err
}

// UseContext makes the named context the current one.
func UseContext(name string) (NodeContext, error) {
	var c NodeContext
	err := updateClientSettings(func(s *ClientSettings) error {
		var ok bool
		if c, ok = s.Context(name); !ok {
			return unknownContext(*s, name)
		}
		if _, saved := s.Contexts[name]; !saved {
			if s.Contexts == nil {
				s.Contexts = map[string]NodeContext{}
			}
			s.Contexts[name] = c
		}
		s.Current = name
		return nil
	})
	return c, err
}

// RemoveContext forgets the named context; the node itself stays as it
// is. When it was the current one, DefaultContext is current again, and
// wasCurrent says so.
func RemoveContext(name string) (wasCurrent bool, err error) {
	err = updateClientSettings(func(s *ClientSettings) error {
		if name == DefaultContext {
			return errors.New("the default context is always there")
		}
		if _, ok := s.Contexts[name]; !ok {
			return unknownContext(*s, name)
		}
		wasCurrent = s.CurrentName() == name
		delete(s.Contexts, name)
		if wasCurrent {
			s.Current = DefaultContext
		}
		return nil
	})
	return wasCurrent, err
}

func unknownContext(s ClientSettings, name string) error {
	return fmt.Errorf("no context %q (have %s); 'agentiscaled up -data-dir DIR' adds a node's", name, strings.Join(s.Names(), ", "))
}

// newName names a new context after its data directory: the directory's
// name, lower case, without an "agentiscale-" prefix, and with a number
// after it when another context has that name.
func (s ClientSettings) newName(dir string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(filepath.Base(dir)) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	base := strings.TrimPrefix(strings.TrimSuffix(b.String(), "-"), "agentiscale-")
	if base == "" || base == "agentiscale" {
		base = "node"
	}
	name := base
	for i := 2; ; i++ {
		if _, taken := s.Context(name); !taken {
			return name
		}
		name = base + "-" + strconv.Itoa(i)
	}
}

// ChangeAgentClients saves what change makes of the saved choice of agent
// clients (ClientSettings.AgentClients).
func ChangeAgentClients(change func(saved string) string) error {
	return updateClientSettings(func(s *ClientSettings) error {
		s.AgentClients = change(s.AgentClients)
		return nil
	})
}

// updateClientSettings changes ClientFile under its lock, so that two
// commands that change it at once both keep their change.
func updateClientSettings(change func(*ClientSettings) error) error {
	path := ClientFilePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	unlock, err := lockFile(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	s, err := LoadClientSettings()
	if err != nil {
		return err
	}
	if err := change(&s); err != nil {
		return err
	}
	s.Version = ClientFileVersion
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ClientFile+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// RealAbs is path's absolute form with links resolved in the part of it
// that exists, so that two spellings of one directory compare equal.
func RealAbs(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	missing := ""
	for p := abs; ; p = filepath.Dir(p) {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(real, missing)
		}
		if filepath.Dir(p) == p {
			return abs
		}
		missing = filepath.Join(filepath.Base(p), missing)
	}
}
