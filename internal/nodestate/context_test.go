package nodestate

import (
	"flag"
	"io"
	"log"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
)

func withHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv(DataDirEnv, "")
	return home
}

func TestUseNodeNamesContexts(t *testing.T) {
	home := withHome(t)
	for _, tc := range []struct {
		dir, name string
		changed   bool
	}{
		{DefaultDataDir(), DefaultContext, false},
		{filepath.Join(home, "agentiscale-codex"), "codex", true},
		{filepath.Join(home, "work", "codex"), "codex-2", true},
		{filepath.Join(home, "My Node"), "my-node", true},
		{filepath.Join(home, "agentiscale"), "node", true},
		{filepath.Join(home, "agentiscale-codex"), "codex", true},
		{filepath.Join(home, "agentiscale-codex"), "codex", false},
		{DefaultDataDir(), DefaultContext, true},
	} {
		name, changed, err := UseNode(tc.dir)
		if err != nil {
			t.Fatal(err)
		}
		if name != tc.name || changed != tc.changed {
			t.Errorf("UseNode(%s) = %q, %t; want %q, %t", tc.dir, name, changed, tc.name, tc.changed)
		}
		if dir, err := CurrentDataDir(); err != nil || RealAbs(dir) != RealAbs(tc.dir) {
			t.Errorf("current node after UseNode(%s) = %s, %v", tc.dir, dir, err)
		}
	}
}

func TestSelectedDataDir(t *testing.T) {
	home := withHome(t)
	if got := SelectedDataDir(); got != DefaultDataDir() {
		t.Fatalf("without settings: %s", got)
	}
	node := filepath.Join(home, "second")
	if _, _, err := UseNode(node); err != nil {
		t.Fatal(err)
	}
	if got := SelectedDataDir(); got != node {
		t.Fatalf("current node: got %s, want %s", got, node)
	}
	t.Setenv(DataDirEnv, "/elsewhere")
	if got := SelectedDataDir(); got != "/elsewhere" {
		t.Fatalf("the variable does not override the current node: %s", got)
	}
}

// A current context that was removed by hand leaves the default node
// current; an unreadable file is an error, never another node.
func TestCurrentDataDirFallbacks(t *testing.T) {
	withHome(t)
	if err := os.MkdirAll(DefaultDataDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ClientFilePath(), []byte(`{"current_context":"gone"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if dir, err := CurrentDataDir(); err != nil || dir != DefaultDataDir() {
		t.Fatalf("missing current context: %s, %v", dir, err)
	}
	if err := os.WriteFile(ClientFilePath(), []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	if dir, err := CurrentDataDir(); err == nil || dir != DefaultDataDir() {
		t.Fatalf("broken file: %s, %v", dir, err)
	}
	if _, _, err := UseNode("/x"); err == nil {
		t.Fatal("UseNode wrote over a file it could not read")
	}
}

// Two commands that add a node at once both keep theirs.
func TestUseNodeAtOnce(t *testing.T) {
	home := withHome(t)
	var wg sync.WaitGroup
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := UseNode(filepath.Join(home, n)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	s, err := LoadClientSettings()
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Contexts) != 8 {
		t.Fatalf("lost a context: %v", s.Contexts)
	}
}

// On Linux, a process without the shell's XDG_CONFIG_HOME, as Codex starts
// its MCP servers, reads the same file and finds the same default node.
func TestClientFileIgnoresXDGConfigHome(t *testing.T) {
	if goruntime.GOOS == "darwin" || goruntime.GOOS == "windows" {
		t.Skip("the configuration directory comes from the home directory alone")
	}
	home := withHome(t)
	xdg := filepath.Join(home, "elsewhere")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if got, want := ClientFilePath(), filepath.Join(home, ".config", "agentiscale", ClientFile); got != want {
		t.Fatalf("ClientFilePath() = %s, want %s", got, want)
	}
	def := DefaultDataDir()
	if _, _, err := UseNode(def); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	if dir, err := CurrentDataDir(); err != nil || dir != def {
		t.Fatalf("without XDG_CONFIG_HOME the current node is %s, %v; want %s", dir, err, def)
	}
}

func TestDataDirFlags(t *testing.T) {
	home := withHome(t)
	t.Setenv(ContextEnv, "")
	second := filepath.Join(home, "agentiscale-second")
	if _, err := AddNode(second); err != nil {
		t.Fatal(err)
	}
	parse := func(args ...string) (string, error) {
		fs := flag.NewFlagSet("x", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		dir := DataDirFlags(fs, "")
		err := fs.Parse(args)
		return *dir, err
	}
	for _, tc := range []struct {
		name, dataDirEnv, contextEnv string
		args                         []string
		want                         string
	}{
		{"current node", "", "", nil, DefaultDataDir()},
		{"-context", "", "", []string{"-context", "second"}, second},
		{"-data-dir", "", "", []string{"-data-dir", "/x"}, "/x"},
		{"AGENTISCALE_CONTEXT", "", "second", nil, second},
		{"AGENTISCALE_DATA_DIR before AGENTISCALE_CONTEXT", "/y", "second", nil, "/y"},
		{"-context before the variables", "/y", "default", []string{"-context", "second"}, second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(DataDirEnv, tc.dataDirEnv)
			t.Setenv(ContextEnv, tc.contextEnv)
			if got, err := parse(tc.args...); err != nil || got != tc.want {
				t.Fatalf("got %s, %v; want %s", got, err, tc.want)
			}
		})
	}
	if _, err := parse("-context", "nope"); err == nil || !strings.Contains(err.Error(), `no context "nope"`) {
		t.Fatalf("unknown -context: %v", err)
	}
	if _, err := parse("-context", "second", "-data-dir", "/x"); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("-context and -data-dir: %v", err)
	}

	// An unknown context in the variable ends the command rather than
	// reach another node.
	var exited error
	exitWithError = func(err error) { exited = err }
	t.Cleanup(func() { exitWithError = func(err error) { log.Print(err); os.Exit(2) } })
	t.Setenv(ContextEnv, "nope")
	SelectedDataDir()
	if exited == nil || !strings.Contains(exited.Error(), "AGENTISCALE_CONTEXT=nope") {
		t.Fatalf("unknown AGENTISCALE_CONTEXT: %v", exited)
	}
}

func TestClientFileVersion(t *testing.T) {
	withHome(t)
	if _, _, err := UseNode("/srv/agentiscale-second"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(ClientFilePath())
	if err != nil || !strings.Contains(string(b), `"version": 1`) {
		t.Fatalf("written without its version: %s, %v", b, err)
	}
	if err := os.WriteFile(ClientFilePath(), []byte(`{"version":2,"current_context":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadClientSettings(); err == nil || !strings.Contains(err.Error(), "newer agentiscale") {
		t.Fatalf("a newer file: %v", err)
	}
	if _, _, err := UseNode("/srv/agentiscale-third"); err == nil {
		t.Fatal("wrote over a newer file")
	}
}
