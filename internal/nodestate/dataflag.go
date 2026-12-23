package nodestate

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
)

// ContextEnv picks a context by name for every command that takes
// -data-dir, unless -data-dir, -context or DataDirEnv names a node.
const ContextEnv = "AGENTISCALE_CONTEXT"

// DataDirFlags defines -data-dir and -context on fs, which both name the
// node a command acts on, by its data directory or by its context, and
// answers the directory. Without either, it is SelectedDataDir, worked out
// once the command line is parsed (cli.Parse, cli.ParseInterleaved or
// cli.ResolveFlags), so that either flag stands in for a selection that
// cannot be read. Giving both is an error, and so is an unknown context.
func DataDirFlags(fs *flag.FlagSet, usage string) *string {
	dir := new(string)
	DataDirFlagsVar(fs, dir, usage)
	return dir
}

// DataDirFlagsVar is DataDirFlags into dir.
func DataDirFlagsVar(fs *flag.FlagSet, dir *string, usage string) {
	// The selection as it reads now is what -h shows; Resolve reads it
	// again, and fails, when no flag stands in for it.
	*dir, _ = SelectedDataDir()
	g := &dataDirGiven{dir: dir}
	// The quoted words name the flags' values in -h, as for a string.
	fs.Var(dataDirFlag{g}, "data-dir", strings.Replace(usage, "directory", "`directory`", 1))
	fs.Var(contextFlag{g}, "context", "The node's `context`, instead of -data-dir (see agentiscale context list)")
}

type dataDirGiven struct {
	dir   *string
	given string
}

func (g *dataDirGiven) give(name string) error {
	if g.given != "" && g.given != name {
		return errors.New("give -data-dir or -context, not both")
	}
	g.given = name
	return nil
}

type dataDirFlag struct{ g *dataDirGiven }

func (f dataDirFlag) String() string {
	if f.g == nil || f.g.dir == nil {
		return ""
	}
	return *f.g.dir
}

// Resolve sets the directory to SelectedDataDir when neither -data-dir nor
// -context was given, or fails when that cannot be read.
func (f dataDirFlag) Resolve() error {
	if f.g.given != "" {
		return nil
	}
	dir, err := SelectedDataDir()
	if err != nil {
		return err
	}
	*f.g.dir = dir
	return nil
}

func (f dataDirFlag) Set(v string) error {
	if err := f.g.give("data-dir"); err != nil {
		return err
	}
	*f.g.dir = v
	return nil
}

type contextFlag struct{ g *dataDirGiven }

func (contextFlag) String() string { return "" }

func (f contextFlag) Set(name string) error {
	if err := f.g.give("context"); err != nil {
		return err
	}
	dir, err := ContextDataDir(name)
	if err != nil {
		return err
	}
	*f.g.dir = dir
	return nil
}

// ContextDataDir is the data directory of the named context's node.
func ContextDataDir(name string) (string, error) {
	s, err := LoadClientSettings()
	if err != nil {
		return "", err
	}
	c, ok := s.Context(name)
	if !ok {
		return "", unknownContext(s, name)
	}
	return c.DataDir, nil
}

// envContextDir is the data directory of the context ContextEnv names, or
// "" when it names none.
func envContextDir() (string, error) {
	name := os.Getenv(ContextEnv)
	if name == "" {
		return "", nil
	}
	dir, err := ContextDataDir(name)
	if err != nil {
		return "", fmt.Errorf("%s=%s: %w", ContextEnv, name, err)
	}
	return dir, nil
}
