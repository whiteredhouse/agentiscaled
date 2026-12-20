package node

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestStateFilesChangeOnlyDurably (rule I7): every change the node makes
// to the files that hold a sign-in is synced into its folder before the
// next change and before the step returns, so no crash can bring back a
// file the node removed or lose one it renamed into place; and the code
// that holds sign-ins changes files only through the durable steps.
func TestStateFilesChangeOnlyDurably(t *testing.T) {
	type step struct {
		op   string
		dirs []string
	}
	var steps []step
	record := func(t *testing.T) {
		was := fileSteps
		t.Cleanup(func() { fileSteps = was })
		fileSteps.rename = func(o, n string) error {
			steps = append(steps, step{"change", []string{filepath.Dir(o), filepath.Dir(n)}})
			return was.rename(o, n)
		}
		fileSteps.link = func(o, n string) error {
			steps = append(steps, step{"change", []string{filepath.Dir(n)}})
			return was.link(o, n)
		}
		fileSteps.remove = func(p string) error {
			steps = append(steps, step{"change", []string{filepath.Dir(p)}})
			return was.remove(p)
		}
		fileSteps.mkdir = func(p string, perm os.FileMode) error {
			steps = append(steps, step{"change", []string{filepath.Dir(p)}})
			return was.mkdir(p, perm)
		}
		fileSteps.syncDir = func(d string) error {
			steps = append(steps, step{"sync", []string{d}})
			return was.syncDir(d)
		}
	}
	// check says where a change was not synced before the next change or
	// the end; a rename changes the folders of both its names.
	check := func(t *testing.T, what string) {
		t.Helper()
		if len(steps) == 0 {
			t.Fatalf("%s: no steps recorded", what)
		}
		pending := map[string]bool{}
		for i, s := range steps {
			switch s.op {
			case "sync":
				delete(pending, s.dirs[0])
			case "change":
				if len(pending) > 0 {
					t.Errorf("%s: step %d changes %v before %v is synced: %v", what, i, s.dirs, pending, steps)
					return
				}
				for _, d := range s.dirs {
					pending[d] = true
				}
			}
		}
		if len(pending) > 0 {
			t.Errorf("%s: %v not synced at the end: %v", what, pending, steps)
		}
	}
	id := codexIDToken("user-1", "acct-1")
	later := codexAccess(time.Now().Add(24 * time.Hour))
	signIn := func(refresh string) string { return string(codexAuthJSON(id, later, refresh, "acct-1", nil)) }

	t.Run("take the owner's sign-in into a new profile", func(t *testing.T) {
		record(t)
		steps = nil
		profile := filepath.Join(t.TempDir(), "agents", "helper", "profile")
		write(t, filepath.Join(codexSignInDir(profile), "auth.json"), signIn("owner"))
		if took, err := takeOwnerSignIn(profile, "auth.json"); err != nil || !took {
			t.Fatal(took, err)
		}
		check(t, "take")
	})
	t.Run("put back one that changed as it was read", func(t *testing.T) {
		record(t)
		profile := filepath.Join(t.TempDir(), "profile")
		given := filepath.Join(codexSignInDir(profile), "auth.json")
		write(t, given, signIn("first"))
		afterOwnerSignInRead = func() { write(t, given, signIn("second")) }
		t.Cleanup(func() { afterOwnerSignInRead = func() {} })
		steps = nil
		if took, err := takeOwnerSignIn(profile, "auth.json"); err != nil || took {
			t.Fatal(took, err)
		}
		check(t, "put back")
	})
	t.Run("put back one claimed when the node stopped", func(t *testing.T) {
		record(t)
		profile := filepath.Join(t.TempDir(), "profile")
		write(t, filepath.Join(codexSignInDir(profile), "auth.json.taking"), signIn("owner"))
		steps = nil
		if took, err := takeOwnerSignIn(profile, "auth.json"); err != nil || !took {
			t.Fatal(took, err)
		}
		check(t, "recover")
	})
	t.Run("renew", func(t *testing.T) {
		record(t)
		newOpenAITokens(t, renewed("", later, "new-refresh"))
		profile := t.TempDir()
		write(t, filepath.Join(profile, "auth.json"), string(codexAuthJSON(id, codexAccess(time.Now().Add(time.Minute)), "old", "acct-1", nil)))
		steps = nil
		if _, err := codexRunSignIn(context.Background(), profile, time.Now().Add(15*time.Minute)); err != nil {
			t.Fatal(err)
		}
		check(t, "renew")
	})
	t.Run("save the settings", func(t *testing.T) {
		record(t)
		data := t.TempDir()
		steps = nil
		if err := saveSettings(data, settings{Agents: []agentConfig{{Runtime: "codex", Name: "helper", Isolation: isolationOS}}}); err != nil {
			t.Fatal(err)
		}
		check(t, "settings")
	})
	t.Run("drain and lift", func(t *testing.T) {
		record(t)
		data := t.TempDir()
		steps = nil
		if err := saveDrain(data, "helper", drainMark{Reason: "r"}); err != nil {
			t.Fatal(err)
		}
		if had, err := removeDrain(data, "helper"); err != nil || !had {
			t.Fatal(had, err)
		}
		check(t, "drain")
	})
	t.Run("keep a token", func(t *testing.T) {
		record(t)
		steps = nil
		if err := writeToken(filepath.Join(t.TempDir(), "agents", "helper", "profile"), &tokenSignIn{file: "claude-token"}, "tok"); err != nil {
			t.Fatal(err)
		}
		check(t, "token")
	})

	// The code that holds sign-ins changes files only through the steps.
	direct := map[string]bool{"Rename": true, "Link": true, "Remove": true, "RemoveAll": true, "Mkdir": true, "MkdirAll": true, "WriteFile": true, "Chmod": true, "Symlink": true, "Truncate": true}
	allowed := map[string]bool{"dropTemp": true}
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
