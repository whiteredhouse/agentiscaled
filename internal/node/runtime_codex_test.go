package node

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// codexThreadStarted is the event that starts a Codex turn's JSON stream
// and names its session.
const codexThreadStarted = `{"type":"thread.started","thread_id":"0199a213-81c0-7800-8aa1-bbab2a035a53"}`

// fakeCodex writes a codex script, the one fake of the Codex CLI that unit
// tests and the conformance suite share. --version answers as Codex does. A
// run adds a line to record.runs; records its arguments one per line, its
// environment, its working directory and its stdin prompt next to itself;
// writes final as its last message to the --output-last-message file;
// prints events, then stderr to stderr; and exits with exit.
func fakeCodex(t *testing.T, dir, events, final, stderr string, exit int) (command, record string) {
	t.Helper()
	record = filepath.Join(dir, "rec")
	q := func(suffix string) string { return shellQuote(record + suffix) }
	command = filepath.Join(dir, "codex")
	// The outputs are printed from files, so they can hold any text.
	for suffix, content := range map[string]string{".final": final, ".out": events + "\n", ".stderr": stderr} {
		if err := os.WriteFile(record+suffix, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
if [ "$1" = --version ]; then echo 'codex-cli 0.0.0'; exit 0; fi
echo run >> ` + q(".runs") + `
printf '%s\n' "$@" > ` + q(".args") + `
env > ` + q(".env") + `
pwd > ` + q(".pwd") + `
cat > ` + q(".prompt") + `
prev=
for a in "$@"; do
  if [ "$prev" = --output-last-message ]; then cp ` + q(".final") + ` "$a"; fi
  prev=$a
done
cat ` + q(".out") + `
cat ` + q(".stderr") + ` >&2
exit ` + strconv.Itoa(exit) + `
`
	if err := os.WriteFile(command, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return command, record
}
