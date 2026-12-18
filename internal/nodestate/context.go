package nodestate

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// ClientFile is the client's own settings file, in the user's agentiscale
// configuration directory (DefaultDataDir's): it names the nodes the
// client knows, as contexts, and the current one, which every command that
// reaches a node uses when neither -data-dir nor DataDirEnv names one. A
// shell, `agentiscale mcp` started by Claude Desktop, Codex or the Claude
// Code plugin, and the node's own commands all read this one file, so they
// all reach the same node.
const ClientFile = "client.json"

// DefaultContext is the context of the node in DefaultDataDir. It is always
// there and never saved.
const DefaultContext = "default"

// NodeContext is a node the client can talk to. Today that is a node on
// this machine, reached by its data directory's socket.
type NodeContext struct {
	DataDir string `json:"data_dir"`
}

// ClientSettings is what ClientFile holds.
type ClientSettings struct {
	// Current names the current context; empty is DefaultContext.
	Current  string                 `json:"current_context,omitempty"`
	Contexts map[string]NodeContext `json:"contexts,omitempty"`
}

// ClientFilePath is where ClientFile is.
func ClientFilePath() string {
	return filepath.Join(DefaultDataDir(), ClientFile)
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
	return s, nil
}

// Context is the named context, and whether there is one by that name.
func (s ClientSettings) Context(name string) (NodeContext, bool) {
	if name == DefaultContext {
		return NodeContext{DataDir: DefaultDataDir()}, true
	}
	c, ok := s.Contexts[name]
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
		names = append(names, n)
	}
	slices.Sort(names[1:])
	return names
}

// NameOf is the name of the context for the node in dataDir, or "" when
// there is none.
func (s ClientSettings) NameOf(dataDir string) string {
	dir := realAbs(dataDir)
	for _, n := range s.Names() {
		if c, _ := s.Context(n); realAbs(c.DataDir) == dir {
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

var warnClientFile sync.Once

// SelectedDataDir is the default of a command's -data-dir: a nonempty
// DataDirEnv, a one-off override, else the current context's node
// (CurrentDataDir). When ClientFile cannot be read, it says so once and
// takes DefaultDataDir.
func SelectedDataDir() string {
	if dir := os.Getenv(DataDirEnv); dir != "" {
		return dir
	}
	dir, err := CurrentDataDir()
	if err != nil {
		warnClientFile.Do(func() {
			log.Printf("agentiscale: cannot read the current node (%v); using %s", err, DefaultDataDir())
		})
	}
	return dir
}

// UseNode makes the node in dataDir the current context, adding a context
// for it if there is none yet, and answers the context's name and whether
// the current context changed.
func UseNode(dataDir string) (name string, changed bool, err error) {
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		return "", false, err
	}
	err = updateClientSettings(func(s *ClientSettings) error {
		if name = s.NameOf(dir); name == "" {
			name = s.newName(dir)
			if s.Contexts == nil {
				s.Contexts = map[string]NodeContext{}
			}
			s.Contexts[name] = NodeContext{DataDir: dir}
		}
		changed = s.CurrentName() != name
		s.Current = name
		return nil
	})
	return name, changed, err
}

// UseContext makes the named context the current one.
func UseContext(name string) (NodeContext, error) {
	var c NodeContext
	err := updateClientSettings(func(s *ClientSettings) error {
		var ok bool
		if c, ok = s.Context(name); !ok {
			return unknownContext(*s, name)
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

// realAbs is path's absolute form with links resolved in the part of it
// that exists, so that two spellings of one directory compare equal.
func realAbs(path string) string {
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
