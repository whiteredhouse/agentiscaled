package node

import "testing"

// codexThreadStarted is the event that starts a Codex turn's JSON stream
// and names its session.
const codexThreadStarted = `{"type":"thread.started","thread_id":"0199a213-81c0-7800-8aa1-bbab2a035a53"}`

// fakeCodex writes the fake of the Codex CLI (see writeFakeCLI). A run
// writes out.Final as its last message to the --output-last-message file.
func fakeCodex(t *testing.T, dir string, out fakeOutput) (command, record string) {
	t.Helper()
	return writeFakeCLI(t, dir, fakeCLI{
		name:            "codex",
		version:         "codex-cli 0.0.0",
		promptFromStdin: true,
		capture: `prev=
for a in "$@"; do
  if [ "$prev" = --output-last-message ]; then cp "$rec.final" "$a"; fi
  prev=$a
done`,
	}, out)
}
