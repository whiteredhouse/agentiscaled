package node

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/whiteredhouse/agentiscaled/internal/caller"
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

// An isolated Codex binary starts by its real path, resolved for each
// run, and may read the install that path is in: Codex starts itself again
// inside its sandbox by the path it was started with, which through a
// symlink such as ~/.local/bin/codex lies outside what the sandbox may
// read. An update that moves the standalone install's current link is
// followed at the next run. A relative command names the same program
// from any directory. With the owner's configuration, Codex starts as
// found.
func TestCodexIsolatedRunsItsRealPath(t *testing.T) {
	t.Parallel()
	native, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no true binary to stand in for Codex")
	}
	nativeBytes, err := os.ReadFile(native)
	if err != nil || len(nativeBytes) < 2 || string(nativeBytes[:2]) == "#!" {
		t.Skipf("%s is not a binary", native)
	}
	root := t.TempDir()
	standalone := filepath.Join(root, ".codex", "packages", "standalone")
	for _, v := range []string{"1.0", "2.0"} {
		bin := filepath.Join(standalone, "releases", v, "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "codex"), nativeBytes, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	current := filepath.Join(standalone, "current")
	if err := os.Symlink(filepath.Join(standalone, "releases", "1.0"), current); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, ".local", "bin", "codex")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(current, "bin", "codex"), link); err != nil {
		t.Fatal(err)
	}
	real := func(p string) string { r, _ := filepath.EvalSymlinks(p); return r }
	release := func(v string) (exe, install string) {
		return real(filepath.Join(standalone, "releases", v, "bin", "codex")), real(filepath.Join(standalone, "releases", v))
	}
	cwd, _ := os.Getwd()
	relative, err := filepath.Rel(cwd, link)
	if err != nil || !strings.Contains(relative, string(filepath.Separator)) {
		t.Skipf("no relative path to %s from %s", link, cwd)
	}
	for _, command := range []string{link, relative} {
		rt := &codexRuntime{command: command, installDir: codexInstallDir(link)}
		exe, install := rt.executable()
		if wantExe, wantInstall := release("1.0"); exe != wantExe || install != wantInstall {
			t.Fatalf("%s: isolated codex starts %q and reads %q, want %q and %q", command, exe, install, wantExe, wantInstall)
		}
		if rt.command != command {
			t.Fatalf("executable changed the command to %q", rt.command)
		}
	}

	// Codex updates itself: current moves to the new release.
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(standalone, "releases", "2.0"), current); err != nil {
		t.Fatal(err)
	}
	rt := &codexRuntime{command: link, installDir: codexInstallDir(link)}
	if exe, install := rt.executable(); exe != real(filepath.Join(standalone, "releases", "2.0", "bin", "codex")) || install != real(filepath.Join(standalone, "releases", "2.0")) {
		t.Fatalf("after the update, isolated codex starts %q and reads %q", exe, install)
	}

	// With the owner's configuration, as found.
	owner := &codexRuntime{command: link, installDir: "kept", policy: agentPolicy{OwnerConfig: true}}
	if exe, install := owner.executable(); exe != link || install != "kept" {
		t.Fatalf("owner's codex starts %q and reads %q", exe, install)
	}
}

// A script reached through a symlink starts by the link, the name a
// launcher may pick its program by, since the kernel gives the interpreter
// the path it was started by; its run may still read the script's install.
func TestCodexIsolatedScriptStartsByItsLink(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	bin := filepath.Join(root, "lib", "node_modules", "@openai", "codex", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script, rec := fakeCodex(t, bin, fakeOutput{Out: codexThreadStarted, Final: "done"})
	link := filepath.Join(root, "bin", "codex")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(script, link); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	rt := &codexRuntime{command: link, installDir: codexInstallDir(link), home: filepath.Join(root, "agent-codex")}
	if _, err := rt.Run(context.Background(), work, taskRequest{Sender: testSender, Text: "Review"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(rec + ".exe")
	if got := strings.TrimSpace(string(b)); got != link {
		t.Fatalf("isolated codex script started by %q, want %q", got, link)
	}
	install, _ := filepath.EvalSymlinks(filepath.Join(root, "lib", "node_modules"))
	if args, _ := os.ReadFile(rec + ".args"); !strings.Contains(string(args), tomlString(install)+`="read"`) {
		t.Fatalf("isolated codex script may not read its install: %s", args)
	}
}

// A command in the node's directory, such as ./codex, stays a path: a bare
// name would make the run search PATH for another program.
func TestCodexIsolatedRelativeCommandStaysAPath(t *testing.T) {
	native, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no true binary to stand in for Codex")
	}
	b, err := os.ReadFile(native)
	if err != nil || len(b) < 2 || string(b[:2]) == "#!" {
		t.Skipf("%s is not a binary", native)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "codex"), b, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	want, _ := filepath.EvalSymlinks(filepath.Join(dir, "codex"))
	if exe, _ := (&codexRuntime{command: "./codex"}).executable(); exe != want {
		t.Fatalf("./codex starts %q, want %q", exe, want)
	}
}

// A ".." after a symlink goes up from where the link points, as the kernel
// does, both when the command is made absolute and when it is resolved:
// cleaning the path first would name another file.
func TestCodexCommandKeepsDotDotAfterASymlink(t *testing.T) {
	t.Parallel()
	native, err := exec.LookPath("true")
	if err != nil {
		t.Skip("no true binary to stand in for Codex")
	}
	b, err := os.ReadFile(native)
	if err != nil || len(b) < 2 || string(b[:2]) == "#!" {
		t.Skipf("%s is not a binary", native)
	}
	root := t.TempDir()
	release := filepath.Join(root, "releases", "1.0")
	if err := os.MkdirAll(filepath.Join(release, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(release, "codex"), b, 0o755); err != nil {
		t.Fatal(err)
	}
	tools := filepath.Join(root, "tools")
	if err := os.MkdirAll(tools, 0o755); err != nil {
		t.Fatal(err)
	}
	// /tools/current/../codex is releases/1.0/codex; cleaned, it would be
	// /tools/codex, which doesn't exist.
	if err := os.Symlink(filepath.Join(release, "bin"), filepath.Join(tools, "current")); err != nil {
		t.Fatal(err)
	}
	command := filepath.Join(tools, "current") + string(filepath.Separator) + ".." + string(filepath.Separator) + "codex"
	if got, err := absCommand(command); err != nil || got != command {
		t.Fatalf("absCommand(%s) = %q, %v", command, got, err)
	}
	if _, err := exec.LookPath(command); err != nil {
		t.Fatalf("the kernel's path doesn't find the command: %v", err)
	}
	// The node starts with it (the version probe runs it) and an isolated
	// run starts the release it names.
	profile := t.TempDir()
	if err := os.WriteFile(filepath.Join(profile, "auth.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := newCodexRuntime(command, profile, atNone(agentPolicy{}), nil)
	if err != nil {
		t.Fatalf("start with %s: %v", command, err)
	}
	want, _ := filepath.EvalSymlinks(filepath.Join(release, "codex"))
	if exe, _ := rt.(*codexRuntime).executable(); exe != want {
		t.Fatalf("%s starts %q, want %q", command, exe, want)
	}
}

// A launcher that points at a named pipe doesn't hold the run: the shebang
// check returns at once, with no writer on the other end.
func TestCodexScriptCheckSkipsANamedPipe(t *testing.T) {
	t.Parallel()
	fifo := filepath.Join(t.TempDir(), "codex")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan bool, 1)
	go func() { done <- isScript(fifo) }()
	select {
	case script := <-done:
		if script {
			t.Error("a named pipe counted as a script")
		}
	case <-time.After(5 * time.Second):
		// Unblock the open so the goroutine ends with the test.
		if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
		}
		t.Fatal("the shebang check blocked on a named pipe")
	}
}

// The commands a Codex run starts get the run's marker, which the core
// variables alone would drop, so that agentiscale started there keeps to
// the run, and the owner's own filters stay as they are.
func TestCodexCommandsGetTheRunMarker(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	codex, record := fakeCodex(t, dir, fakeOutput{Out: codexThreadStarted, Final: "done"})
	for _, owner := range []bool{false, true} {
		rt := &codexRuntime{command: codex, home: filepath.Join(dir, "agent-codex"), policy: agentPolicy{OwnerConfig: owner}}
		if _, err := rt.Run(context.Background(), dir, taskRequest{Sender: testSender, Text: "Review"}); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(record + ".args")
		if err != nil {
			t.Fatal(err)
		}
		args := "\n" + string(b)
		if !strings.Contains(args, "\n-c\nshell_environment_policy.set."+caller.AgentRunEnv+"=\"1\"\n") {
			t.Errorf("owner config %v: codex arguments lack the run's marker for commands: %q", owner, b)
		}
		// The owner's own filters stay.
		if strings.Contains(args, "shell_environment_policy.include_only") || strings.Contains(args, "shell_environment_policy.filters") || strings.Contains(args, "shell_environment_policy.exclude") {
			t.Errorf("owner config %v: codex arguments change the owner's filters: %q", owner, b)
		}
	}
}
