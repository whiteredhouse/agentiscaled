package cli

import (
	"flag"
	"slices"
	"strings"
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
		{"/opt/agent acp\r\n", []string{"/opt/agent", "acp"}},
		{"a\v\fb\u0085c\u00a0d", []string{"a", "b", "c", "d"}},
		{"a \\\r\nb \"c\\\r\nd\"", []string{"a", "b", "cd"}},
		{"'é ü' 日本", []string{"é ü", "日本"}},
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

// Without quotes or backslashes, ShellSplit splits as strings.Fields does,
// which split ACP command lines before it.
func FuzzShellSplitMatchesFields(f *testing.F) {
	for _, seed := range []string{"", "my-agent acp", " a\tb\r\n", "a\v\fb", "a\u0085b\u00a0c\u2003d\u3000", "\x00 \xff\xfe", "日本 語"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, line string) {
		if strings.ContainsAny(line, `'"\`) {
			return
		}
		words, err := ShellSplit(line)
		if want := strings.Fields(line); err != nil || !slices.Equal(words, want) && len(words)+len(want) > 0 {
			t.Errorf("ShellSplit(%q) = %q, %v; strings.Fields gives %q", line, words, err, want)
		}
	})
}

func FuzzShellSplitUndoesShellQuote(f *testing.F) {
	for _, seed := range []string{"", "plain", "with space", "it's", `a"b\c$d`, "line\r\n", "\xff'\\"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if words, err := ShellSplit(ShellQuote(s) + " next"); err != nil || !slices.Equal(words, []string{s, "next"}) {
			t.Errorf("ShellSplit(ShellQuote(%q)) = %q, %v", s, words, err)
		}
	})
}
