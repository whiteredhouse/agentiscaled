package node

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// Every runtime with a CLI (codex, claude, agy, opencode, grok) has one fake
// of it, built by writeFakeCLI, that its unit tests and the conformance
// suite share. ACP agents have theirs in testdata/fakeacp.

// fakeOutput is what a fake CLI prints.
type fakeOutput struct {
	// Version is the answer to --version; empty is the fake's default.
	Version string
	// Out is what a run prints to stdout: the CLI's events.
	Out string
	// Stderr is what a run prints to stderr.
	Stderr string
	// Exit is a run's exit status.
	Exit int
	// Final is the last message, for a CLI that writes it to a file
	// rather than to stdout (codex).
	Final string
}

// fakeCLI is what one runtime's fake does besides what every fake does.
type fakeCLI struct {
	name, version string
	// commands is a case body for subcommands other than a run, matched
	// on "$1".
	commands string
	// capture runs during a run with its arguments in "$@" and the record
	// prefix in "$rec", to record what that CLI reads from them. It
	// copies the run's prompt to "$rec.prompt" when the prompt is not on
	// stdin.
	capture string
	// promptFromStdin is whether the CLI reads its prompt on stdin.
	promptFromStdin bool
}

// writeFakeCLI writes the fake of c in dir and the files that hold its
// output, out. --version records its environment in record.version.env and
// prints the version. A run adds a line to record.runs; records its
// arguments (record.argv, NUL-separated, and record.args, one per line),
// environment, working directory, stdin (record.stdin) and prompt
// (record.prompt); runs c's capture; prints out; and exits with its status.
// Every path in the script is quoted, so a folder with a space works.
func writeFakeCLI(t *testing.T, dir string, c fakeCLI, out fakeOutput) (command, record string) {
	t.Helper()
	record = filepath.Join(dir, "rec")
	command = filepath.Join(dir, c.name)
	if out.Version == "" {
		out.Version = c.version
	}
	setFakeOutput(t, record, out)
	var prompt string
	if c.promptFromStdin {
		prompt = `cp "$rec.stdin" "$rec.prompt"`
	}
	script := `#!/bin/sh
rec=` + shellQuote(record) + `
case "$1" in
--version) env > "$rec.version.env"; cat "$rec.version"; exit 0;;
` + c.commands + `
esac
echo run >> "$rec.runs"
printf '%s\0' "$@" > "$rec.argv"
printf '%s\n' "$@" > "$rec.args"
env > "$rec.env"
pwd > "$rec.pwd"
cat > "$rec.stdin"
` + prompt + `
` + c.capture + `
cat "$rec.out"
cat "$rec.stderr" >&2
exit "$(cat "$rec.exit")"
`
	if err := writeExecutable(command, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return command, record
}

// setFakeOutput changes what the fake whose record prefix is record prints
// from its next run on.
func setFakeOutput(t *testing.T, record string, out fakeOutput) {
	t.Helper()
	for suffix, content := range map[string]string{
		".version": out.Version + "\n",
		".out":     out.Out + "\n",
		".stderr":  out.Stderr,
		".exit":    strconv.Itoa(out.Exit) + "\n",
		".final":   out.Final,
	} {
		if err := os.WriteFile(record+suffix, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// setFakeVersion changes only the fake's answer to --version.
func setFakeVersion(t *testing.T, record, version string) {
	t.Helper()
	if err := os.WriteFile(record+".version", []byte(version+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeArgs are the arguments of the fake's last run.
func fakeArgs(t *testing.T, record string) []string {
	return strings.Split(strings.TrimSuffix(readRecord(t, record+".argv"), "\x00"), "\x00")
}

// writeExecutable writes a file that a test runs, as os.WriteFile does,
// while no goroutine can start a process. A process started while the
// file is open for writing holds that descriptor until it execs, and
// running the file in the meantime fails with "text file busy" (Go issue
// 22315), which parallel tests hit now and then.
func writeExecutable(path string, data []byte, perm os.FileMode) error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	return os.WriteFile(path, data, perm)
}
