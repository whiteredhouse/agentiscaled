package node

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// stateWrite is one of the node's writes of files that must not go back
// (rule I7), as a test runs it.
type stateWrite struct {
	name string
	// prepare makes the files under root as they are before the write,
	// and gives the write, which may run again.
	prepare func(t *testing.T, root string) func() error
	// whole: a write that fails leaves the files as they were. Else the
	// write is several steps, and running it again after one failed ends
	// as one write that didn't fail does.
	whole bool
}

func stateWrites() []stateWrite {
	id := codexIDToken("user-1", "acct-1")
	later := codexAccess(time.Now().Add(24 * time.Hour))
	signIn := func(refresh string) string { return string(codexAuthJSON(id, later, refresh, "acct-1", nil)) }
	profileIn := func(root string) string { return filepath.Join(root, "agents", "helper", "profile") }
	take := func(profile string) func() error {
		return func() error {
			_, err := takeOwnerSignIn(profile, "auth.json")
			return err
		}
	}
	return []stateWrite{
		{name: "take the owner's sign-in into a new profile", prepare: func(t *testing.T, root string) func() error {
			write(t, filepath.Join(codexSignInDir(profileIn(root)), "auth.json"), signIn("owner"))
			return take(profileIn(root))
		}},
		{name: "take the owner's sign-in over the profile's", prepare: func(t *testing.T, root string) func() error {
			write(t, filepath.Join(profileIn(root), "auth.json"), signIn("kept"))
			write(t, filepath.Join(codexSignInDir(profileIn(root)), "auth.json"), signIn("owner"))
			return take(profileIn(root))
		}},
		{name: "put back one claimed when the node stopped", prepare: func(t *testing.T, root string) func() error {
			write(t, filepath.Join(profileIn(root), "auth.json"), signIn("kept"))
			write(t, filepath.Join(codexSignInDir(profileIn(root)), "auth.json.taking"), signIn("owner"))
			return take(profileIn(root))
		}},
		{name: "renew", whole: true, prepare: func(t *testing.T, root string) func() error {
			newOpenAITokens(t, renewed("", later, "new-refresh"))
			profile := profileIn(root)
			write(t, filepath.Join(profile, "auth.json"), string(codexAuthJSON(id, codexAccess(time.Now().Add(time.Minute)), "old", "acct-1", nil)))
			return func() error {
				_, err := codexRunSignIn(context.Background(), profile, time.Now().Add(15*time.Minute))
				return err
			}
		}},
		{name: "keep a token", whole: true, prepare: func(t *testing.T, root string) func() error {
			write(t, filepath.Join(root, "agents", "helper", "claude-token"), "old\n")
			return func() error { return writeToken(profileIn(root), &tokenSignIn{file: "claude-token"}, "tok") }
		}},
		{name: "keep a token in a new folder", whole: true, prepare: func(t *testing.T, root string) func() error {
			return func() error { return writeToken(profileIn(root), &tokenSignIn{file: "claude-token"}, "tok") }
		}},
		{name: "save the settings", whole: true, prepare: func(t *testing.T, root string) func() error {
			if err := saveSettings(root, settings{Agents: []agentConfig{{Runtime: "codex", Name: "helper", Isolation: isolationNone}}}); err != nil {
				t.Fatal(err)
			}
			return func() error {
				return saveSettings(root, settings{Agents: []agentConfig{{Runtime: "codex", Name: "helper", Isolation: isolationOS}}})
			}
		}},
		{name: "drain", whole: true, prepare: func(t *testing.T, root string) func() error {
			return func() error { return saveDrain(root, "helper", drainMark{Reason: "r"}) }
		}},
		{name: "lift a drain", whole: true, prepare: func(t *testing.T, root string) func() error {
			if err := saveDrain(root, "helper", drainMark{Reason: "r"}); err != nil {
				t.Fatal(err)
			}
			return func() error {
				_, err := removeDrain(root, "helper")
				return err
			}
		}},
		{name: "copy a definition", prepare: func(t *testing.T, root string) func() error {
			md := writeDefinition(t, filepath.Join(root, "project"), ".claude/agents/security-reviewer.md", claudeAgentFile)
			toml := writeDefinition(t, filepath.Join(root, "project"), ".codex/agents/docs-writer.toml", codexAgentFile)
			if _, err := copyDefinition(filepath.Join(root, "data"), "writer", toml); err != nil {
				t.Fatal(err)
			}
			return func() error {
				_, err := copyDefinition(filepath.Join(root, "data"), "writer", md)
				return err
			}
		}},
	}
}

// recordSteps records the durable steps' calls to the operating system
// until the test ends; each change is the folders whose entries it changes.
func recordSteps(t *testing.T) *[]fileStep {
	steps := &[]fileStep{}
	was := fileSteps
	t.Cleanup(func() { fileSteps = was })
	add := func(op string, dirs ...string) { *steps = append(*steps, fileStep{op, dirs}) }
	fileSteps.rename = func(o, n string) error { add("change", filepath.Dir(o), filepath.Dir(n)); return was.rename(o, n) }
	fileSteps.link = func(o, n string) error { add("change", filepath.Dir(n)); return was.link(o, n) }
	fileSteps.remove = func(p string) error { add("change", filepath.Dir(p)); return was.remove(p) }
	fileSteps.mkdir = func(p string, perm os.FileMode) error { add("change", filepath.Dir(p)); return was.mkdir(p, perm) }
	fileSteps.syncDir = func(d string) error { add("sync", d); return was.syncDir(d) }
	return steps
}

type fileStep struct {
	op   string
	dirs []string
}

// failStep makes the n-th call, counted from 1, of the durable steps to
// the operating system fail as it can: a change fails without happening,
// and a folder's sync fails after the change it would make last, which the
// step must then take back.
func failStep(t *testing.T, n int) {
	was := fileSteps
	t.Cleanup(func() { fileSteps = was })
	calls := 0
	failing := func() bool { calls++; return calls == n }
	injected := errors.New("injected failure")
	fileSteps.rename = func(o, nw string) error {
		if failing() {
			return injected
		}
		return was.rename(o, nw)
	}
	fileSteps.link = func(o, nw string) error {
		if failing() {
			return injected
		}
		return was.link(o, nw)
	}
	fileSteps.remove = func(p string) error {
		if failing() {
			return injected
		}
		return was.remove(p)
	}
	fileSteps.mkdir = func(p string, perm os.FileMode) error {
		if failing() {
			return injected
		}
		return was.mkdir(p, perm)
	}
	fileSteps.syncDir = func(d string) error {
		if failing() {
			return injected
		}
		return was.syncDir(d)
	}
}

// filesUnder is every file and folder under root, with each file's bytes.
func filesUnder(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if d.IsDir() {
			files[rel] = "folder"
			return nil
		}
		b, err := os.ReadFile(path)
		files[rel] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestStateFilesChangeOnlyDurably (rule I7): every change the node makes
// to the files that must not go back is synced into its folder before the
// next change and before the write returns, so no crash can bring back a
// file the node removed or lose one it renamed into place; and the code
// that holds them changes files only through the durable steps.
func TestStateFilesChangeOnlyDurably(t *testing.T) {
	for _, w := range stateWrites() {
		t.Run(w.name, func(t *testing.T) {
			run := w.prepare(t, t.TempDir())
			steps := recordSteps(t)
			if err := run(); err != nil {
				t.Fatal(err)
			}
			if len(*steps) == 0 {
				t.Fatal("no steps recorded")
			}
			pending := map[string]bool{}
			for i, s := range *steps {
				switch s.op {
				case "sync":
					delete(pending, s.dirs[0])
				case "change":
					if len(pending) > 0 {
						t.Fatalf("step %d changes %v before %v is synced: %v", i, s.dirs, pending, *steps)
					}
					for _, d := range s.dirs {
						pending[d] = true
					}
				}
			}
			if len(pending) > 0 {
				t.Errorf("%v not synced at the end: %v", pending, *steps)
			}
		})
	}

	// The code that holds sign-ins changes files only through the steps.
	direct := map[string]bool{"Rename": true, "Link": true, "Remove": true, "RemoveAll": true, "Mkdir": true, "MkdirAll": true, "WriteFile": true, "Chmod": true, "Symlink": true, "Truncate": true}
	allowed := map[string]bool{"dropTemp": true, "keepAside": true, "dropLeftovers": true}
	for file, funcs := range map[string][]string{
		"codex_signin.go": nil,
		"durable.go":      nil,
		"isolation.go":    {"writeToken", "readToken"},
		"up.go":           {"saveSettings", "keepSettingsFile"},
		"drain.go":        {"saveDrain", "removeDrain"},
		"node.go":         {"apiTokenFor"},
		"definition.go":   {"copyDefinition", "removeDefinitionCopies", "keepDefinitionCopies", "writeFileAtomic"},
	} {
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || allowed[fn.Name.Name] || (funcs != nil && !slices.Contains(funcs, fn.Name.Name)) {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok {
					if x, ok := sel.X.(*ast.Ident); ok && x.Name == "os" && direct[sel.Sel.Name] {
						t.Errorf("%s: %s calls os.%s, not a durable step", file, fn.Name.Name, sel.Sel.Name)
					}
				}
				return true
			})
		}
	}
}

// failRenamesTo makes each durable step's rename onto path fail, for
// tests of a write that fails.
func failRenamesTo(t *testing.T, path string) {
	t.Helper()
	was := fileSteps
	t.Cleanup(func() { fileSteps = was })
	fileSteps.rename = func(oldpath, newpath string) error {
		if newpath == path {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: os.ErrPermission}
		}
		return was.rename(oldpath, newpath)
	}
}

// TestStateWritesFailWhole (rule I7): a write whose step fails anywhere,
// its folder sync included, reports it and leaves the files as they were;
// a write of several steps leaves files that running it again completes.
// Each write is run once failing at each of its calls to the operating
// system in turn.
func TestStateWritesFailWhole(t *testing.T) {
	for _, w := range stateWrites() {
		t.Run(w.name, func(t *testing.T) {
			clean := t.TempDir()
			run := w.prepare(t, clean)
			steps := recordSteps(t)
			if err := run(); err != nil {
				t.Fatal(err)
			}
			calls := len(*steps)
			want := filesUnder(t, clean)
			for n := 1; n <= calls; n++ {
				t.Run(fmt.Sprint("call ", n), func(t *testing.T) {
					root := t.TempDir()
					run := w.prepare(t, root)
					before := filesUnder(t, root)
					steps := fileSteps
					failStep(t, n)
					err := run()
					fileSteps = steps
					if w.whole {
						if err == nil {
							t.Fatal("the failure went unreported")
						}
						if got := filesUnder(t, root); !maps.Equal(got, before) {
							t.Errorf("after %v:\n got  %q\n want %q", err, got, before)
						}
						return
					}
					if again := run(); again != nil {
						t.Fatalf("again after %v: %v", err, again)
					}
					if got := filesUnder(t, root); !maps.Equal(got, want) {
						t.Errorf("again after a failure:\n got  %q\n want %q", got, want)
					}
				})
			}
		})
	}
}

// A file a step made and a crash left goes when the node next starts, once
// it is old enough not to be one a command is writing.
func TestNodeDropsWhatACrashLeft(t *testing.T) {
	data := t.TempDir()
	old := time.Now().Add(-time.Hour)
	left := []string{
		filepath.Join(data, ".agentiscaled.json"+newMark+"123"),
		filepath.Join(data, "agents", "helper", ".claude-token"+keptMark+"ab"),
		filepath.Join(data, "agents", "helper", "profile", ".auth.json"+newMark+"9"),
		filepath.Join(data, "agents", "helper", "sign-in", ".auth.json"+keptMark+"cd"),
	}
	for _, p := range left {
		write(t, p, "old sign-in")
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	writing := filepath.Join(data, ".agentiscaled.json"+newMark+"456")
	write(t, writing, "being written")
	kept := filepath.Join(data, "agents", "helper", "profile", ".codex-state")
	write(t, kept, "Codex's own")
	if err := os.Chtimes(kept, old, old); err != nil {
		t.Fatal(err)
	}
	dropLeftovers(data)
	for _, p := range left {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("%s stayed", p)
		}
	}
	for _, p := range []string{writing, kept} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s went: %v", p, err)
		}
	}
}
