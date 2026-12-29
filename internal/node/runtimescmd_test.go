package node

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// runtime list says which channels' events an isolated agent on each
// runtime takes, from the same rules the node goes by (triggersOf).
func TestRuntimeListNamesTheChannels(t *testing.T) {
	var out bytes.Buffer
	if err := RunRuntimes(context.Background(), []string{"list"}, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if !strings.HasSuffix(strings.TrimSpace(lines[0]), "CHANNELS") {
		t.Fatalf("header: %q", lines[0])
	}
	rows := map[string]string{}
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		rows[fields[0]] = line
	}
	for _, name := range runtimeNames() {
		row, ok := rows[name]
		if !ok {
			t.Errorf("no row for %s:\n%s", name, &out)
			continue
		}
		want := runtimeChannels(name)
		if !strings.HasSuffix(row, " "+want) {
			t.Errorf("%s: %q, want channels %q", name, row, want)
		}
		isolated := agentConfig{Runtime: name, ACP: name == "acp", OwnConfig: true, NoNetwork: true, UID: "x"}
		if got := strings.Join(triggersOf(isolated), ", "); got != want && !(got == "" && want == "-") {
			t.Errorf("%s: list says %q, the node takes %q", name, want, got)
		}
	}
	if !strings.HasSuffix(rows["codex"], "github, slack, webhook") || !strings.HasSuffix(rows["acp"], " -") {
		t.Errorf("codex and acp:\n%s", &out)
	}
}
