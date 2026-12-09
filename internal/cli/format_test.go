package cli

import (
	"flag"
	"slices"
	"testing"
)

func TestParseInterleaved(t *testing.T) {
	for _, tc := range []struct {
		args []string
		pos  []string
		peer string
		js   bool
	}{
		{[]string{"a", "b"}, []string{"a", "b"}, "", false},
		{[]string{"-peer", "p", "a", "b"}, []string{"a", "b"}, "p", false},
		{[]string{"a", "-json", "b", "-peer", "p"}, []string{"a", "b"}, "p", true},
		{[]string{"a", "--", "-json"}, []string{"a", "-json"}, "", false},
		{[]string{"-json", "--", "-a", "-b"}, []string{"-a", "-b"}, "", true},
		{[]string{"a", "-"}, []string{"a", "-"}, "", false},
		{[]string{"-peer", "--", "a", "b"}, []string{"a", "b"}, "--", false},
		{[]string{"a", "-peer=--", "--", "-b"}, []string{"a", "-b"}, "--", false},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		p := fs.String("peer", "", "")
		j := fs.Bool("json", false, "")
		pos, err := ParseInterleaved(fs, tc.args)
		if err != nil || !slices.Equal(pos, tc.pos) || *p != tc.peer || *j != tc.js {
			t.Errorf("%q: %q peer=%q json=%t %v", tc.args, pos, *p, *j, err)
		}
	}
}

func TestShellSplit(t *testing.T) {
	for _, tc := range []struct {
		line  string
		words []string
	}{
		{"", nil},
		{"  my-agent   acp ", []string{"my-agent", "acp"}},
		{"'/Users/me/Application Support/my agent' acp --x=1", []string{"/Users/me/Application Support/my agent", "acp", "--x=1"}},
		{`"/opt/my agent" "a \"b\" \\ \$c \x"`, []string{"/opt/my agent", `a "b" \ $c \x`}},
		{`/opt/my\ agent a\'b`, []string{"/opt/my agent", "a'b"}},
		{`'' x""y`, []string{"", "xy"}},
		{"a \\\nb", []string{"a", "b"}},
		{"\"a\\\nb\" c", []string{"ab", "c"}},
		{`--match \d+ '\d+' "\d+"`, []string{"--match", "d+", `\d+`, `\d+`}},
		{"a\tb\nc", []string{"a", "b", "c"}},
	} {
		words, err := ShellSplit(tc.line)
		if err != nil || !slices.Equal(words, tc.words) {
			t.Errorf("ShellSplit(%q) = %q, %v; want %q", tc.line, words, err, tc.words)
		}
	}
	for _, line := range []string{"'a", `"a`, `a\`, `"a\"`} {
		if words, err := ShellSplit(line); err == nil {
			t.Errorf("ShellSplit(%q) = %q, want an error", line, words)
		}
	}
	for _, s := range []string{"plain", "with space", "it's", "", `a"b\c$d`, "tab\there"} {
		if words, err := ShellSplit(ShellQuote(s) + " next"); err != nil || !slices.Equal(words, []string{s, "next"}) {
			t.Errorf("ShellSplit(ShellQuote(%q)) = %q, %v", s, words, err)
		}
	}
}
