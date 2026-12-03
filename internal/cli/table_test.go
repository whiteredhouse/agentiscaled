package cli

import (
	"strings"
	"testing"
)

func TestDisplayWidth(t *testing.T) {
	for s, want := range map[string]int{
		"":                  0,
		"codex":             5,
		"~/…/api":           7, // the ellipsis is one cell
		"プロジェクト":            12,
		"项目/app":            8,
		"ｆｕｌｌ":              8, // fullwidth Latin
		"é":                1, // e and a combining acute accent
		"🚀":                 2,
		"❤️":                1, // heart and a variation selector
		"drained (2h): 再起動": 20,
	} {
		if got := DisplayWidth(s); got != want {
			t.Errorf("DisplayWidth(%q) = %d, want %d", s, got, want)
		}
	}
}

// A wide cell does not push the columns after it out of line, and the
// last cell is not padded.
func TestTableAlignsByDisplayWidth(t *testing.T) {
	var table Table
	table.Row("NAME", "DIRECTORY", "MODEL", "STATUS")
	table.Row("helper", "~/プロジェクト/api", "(default)", "idle")
	table.Row("reviewer", "~/src/api", "sonnet", "drained (2h): 再起動")
	var b strings.Builder
	if _, err := table.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	want := "" +
		"NAME      DIRECTORY           MODEL      STATUS\n" +
		"helper    ~/プロジェクト/api  (default)  idle\n" +
		"reviewer  ~/src/api           sonnet     drained (2h): 再起動\n"
	if b.String() != want {
		t.Fatalf("table:\n%s\nwant:\n%s", b.String(), want)
	}
	lines := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
	for _, line := range lines[1:] {
		head, _, _ := strings.Cut(lines[0], "MODEL")
		model := strings.Fields(line)[2]
		before, _, _ := strings.Cut(line, model)
		if DisplayWidth(before) != DisplayWidth(head) {
			t.Errorf("MODEL of %q starts at cell %d, want %d", line, DisplayWidth(before), DisplayWidth(head))
		}
	}
}
