package node

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// codexThreadStarted is the event that starts a Codex turn's JSON stream
// and names its session.
const codexThreadStarted = `{"type":"thread.started","thread_id":"0199a213-81c0-7800-8aa1-bbab2a035a53"}`

// fakeCodex writes the fake of the Codex CLI (see writeFakeCLI). A run
// writes out.Final as its last message to the --output-last-message file,
// and the path it was started by to record.exe.
func fakeCodex(t *testing.T, dir string, out fakeOutput) (command, record string) {
	t.Helper()
	return writeFakeCLI(t, dir, fakeCLI{
		name:            "codex",
		version:         "codex-cli 0.0.0",
		promptFromStdin: true,
		capture: `printf '%s\n' "$0" > "$rec.exe"
prev=
for a in "$@"; do
  if [ "$prev" = --output-last-message ]; then cp "$rec.final" "$a"; fi
  prev=$a
done`,
	}, out)
}

// An isolated Codex starts by its real path, resolved for each run, and
// may read the install that path is in: Codex starts itself again inside
// its sandbox by the path it was started with, which through a symlink
// such as ~/.local/bin/codex lies outside what the sandbox may read. An
// update that moves the standalone install's current link is followed at
// the next run. With the owner's configuration, Codex starts as found.
func TestCodexIsolatedRunsItsRealPath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	releases := filepath.Join(root, ".codex", "packages", "standalone", "releases")
	release := func(v string) (bin, rec string) {
		bin = filepath.Join(releases, v, "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		_, rec = fakeCodex(t, bin, fakeOutput{Out: codexThreadStarted, Final: "done"})
		return bin, rec
	}
	_, rec1 := release("1.0")
	_, rec2 := release("2.0")
	current := filepath.Join(root, ".codex", "packages", "standalone", "current")
	if err := os.Symlink(filepath.Join(releases, "1.0"), current); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, ".local", "bin", "codex")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(current, "bin", "codex"), link); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	real := func(p string) string { r, _ := filepath.EvalSymlinks(p); return r }
	run := func(rt *codexRuntime) {
		t.Helper()
		if _, err := rt.Run(context.Background(), work, taskRequest{Sender: testSender, Text: "Review"}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) string {
		b, _ := os.ReadFile(path)
		return strings.TrimSpace(string(b))
	}
	rt := &codexRuntime{command: link, installDir: codexInstallDir(link), home: filepath.Join(root, "agent-codex")}
	run(rt)
	if got, want := read(rec1+".exe"), real(filepath.Join(releases, "1.0", "bin", "codex")); got != want {
		t.Fatalf("isolated codex started by %q, want %q", got, want)
	}
	if args := read(rec1 + ".args"); !strings.Contains(args, tomlString(real(filepath.Join(releases, "1.0")))+`="read"`) {
		t.Fatalf("isolated codex may not read its install: %s", args)
	}

	// Codex updates itself: current moves to the new release.
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(releases, "2.0"), current); err != nil {
		t.Fatal(err)
	}
	run(rt)
	if got, want := read(rec2+".exe"), real(filepath.Join(releases, "2.0", "bin", "codex")); got != want {
		t.Fatalf("after the update, isolated codex started by %q, want %q", got, want)
	}
	if args := read(rec2 + ".args"); !strings.Contains(args, tomlString(real(filepath.Join(releases, "2.0")))+`="read"`) || strings.Contains(args, filepath.Join(releases, "1.0")) {
		t.Fatalf("after the update, isolated codex reads %s", args)
	}

	// With the owner's configuration, as found.
	os.Remove(rec2 + ".exe")
	owner := &codexRuntime{command: link, installDir: codexInstallDir(link), home: filepath.Join(root, "owner-codex"), policy: agentPolicy{OwnerConfig: true, DirInstructions: true, DirSkills: true}}
	run(owner)
	if got := read(rec2 + ".exe"); got != link {
		t.Fatalf("owner's codex started by %q, want %q", got, link)
	}
}
