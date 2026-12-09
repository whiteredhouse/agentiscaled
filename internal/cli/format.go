// Package cli provides command-line parsing and display conventions shared by the node and caller commands.
package cli

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
)

// ParseInterleaved accepts flags before or after positionals and honors --.
func ParseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		arg := args[0]
		if arg == "--" {
			return append(pos, args[1:]...), nil
		}
		if len(arg) < 2 || arg[0] != '-' {
			pos = append(pos, arg)
			args = args[1:]
			continue
		}
		// One flag at a time, with its value when that is the next
		// argument, so that a value such as "--" is never taken for the
		// end of the flags.
		n := 1
		name, _, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if f := fs.Lookup(name); f != nil && !hasValue && len(args) > 1 {
			if b, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !b.IsBoolFlag() {
				n = 2
			}
		}
		if err := fs.Parse(args[:n]); err != nil {
			return nil, err
		}
		args = args[n:]
	}
	return pos, nil
}

// IsTerminal reports whether f is a character device.
func IsTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// HomeRelative displays paths inside the user's home relative to ~.
func HomeRelative(path string) string {
	if home, err := os.UserHomeDir(); err == nil {
		if rel, err := filepath.Rel(home, path); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			return filepath.Join("~", rel)
		}
	}
	return path
}

// ShellQuote formats s as a single shell argument.
func ShellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./=:@+,", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ShellSplit splits a command line into words as a POSIX shell would,
// without expanding anything: words are separated by spaces, tabs and
// newlines, single quotes keep everything up to the next single quote,
// double quotes keep everything up to the next double quote but \", \\,
// \$ and \`, which keep the second character, and a backslash before a
// newline, which goes with it. Outside quotes a backslash keeps the next
// character and goes itself, so a literal backslash is quoted: '\d+'.
// So ShellSplit undoes ShellQuote.
func ShellSplit(line string) ([]string, error) {
	var words []string
	var word strings.Builder
	inWord := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n':
			if inWord {
				words, inWord = append(words, word.String()), false
				word.Reset()
			}
			continue
		case c == '\\':
			i++
			if i == len(line) {
				return nil, errors.New("the command line ends with a backslash")
			}
			if line[i] == '\n' {
				continue // a line continuation
			}
			word.WriteByte(line[i])
		case c == '\'':
			end := strings.IndexByte(line[i+1:], '\'')
			if end < 0 {
				return nil, errors.New("the command line has a single quote that is never closed")
			}
			word.WriteString(line[i+1 : i+1+end])
			i += 1 + end
		case c == '"':
			i++
			for ; i < len(line) && line[i] != '"'; i++ {
				if line[i] == '\\' && i+1 < len(line) && line[i+1] == '\n' {
					i++
					continue // a line continuation
				}
				if line[i] == '\\' && i+1 < len(line) && strings.IndexByte("\"\\$`", line[i+1]) >= 0 {
					i++
				}
				word.WriteByte(line[i])
			}
			if i == len(line) {
				return nil, errors.New("the command line has a double quote that is never closed")
			}
		default:
			word.WriteByte(c)
		}
		inWord = true
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, nil
}
