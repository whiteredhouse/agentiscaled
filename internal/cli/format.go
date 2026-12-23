// Package cli provides command-line parsing and display conventions shared by the node and caller commands.
package cli

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ParseInterleaved accepts flags before or after positionals and honors --.
func ParseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		arg := args[0]
		if arg == "--" {
			if err := ResolveFlags(fs); err != nil {
				return nil, err
			}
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
	if err := ResolveFlags(fs); err != nil {
		return nil, err
	}
	return pos, nil
}

// Parse is fs.Parse followed by ResolveFlags.
func Parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	return ResolveFlags(fs)
}

// Resolver is a flag value whose default is worked out only once the
// command line is parsed, so that a flag given in its place can stand in
// for a default that cannot be worked out.
type Resolver interface {
	Resolve() error
}

// ResolveFlags resolves each flag of fs whose value is a Resolver. Parse
// and ParseInterleaved call it; a command that parses fs otherwise calls it
// after parsing.
func ResolveFlags(fs *flag.FlagSet) error {
	var err error
	fs.VisitAll(func(f *flag.Flag) {
		if r, ok := f.Value.(Resolver); ok && err == nil {
			err = r.Resolve()
		}
	})
	return err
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
// without expanding anything. Outside quotes, words are separated by
// white space, as strings.Fields has it (so a line without quotes or
// backslashes splits as strings.Fields splits it, a trailing CR too).
// Single quotes keep everything up to the next single quote. Double quotes
// keep everything up to the next double quote but \", \\, \$ and \`,
// which keep the second character, and a backslash before a line end,
// which goes with it. Outside quotes a backslash keeps the next character
// and goes itself, so a literal backslash is quoted: '\d+'. ShellSplit
// undoes ShellQuote.
func ShellSplit(line string) ([]string, error) {
	var words []string
	var word strings.Builder
	inWord := false
	// lineEnd is the length of the line end at line[i:], if one starts
	// there.
	lineEnd := func(i int) int {
		switch {
		case strings.HasPrefix(line[i:], "\n"):
			return 1
		case strings.HasPrefix(line[i:], "\r\n"):
			return 2
		}
		return 0
	}
	// Bytes that aren't UTF-8 are kept as they are, as strings.Fields
	// keeps them.
	for i := 0; i < len(line); {
		c, size := utf8.DecodeRuneInString(line[i:])
		switch {
		case unicode.IsSpace(c):
			if inWord {
				words, inWord = append(words, word.String()), false
				word.Reset()
			}
			i += size
			continue
		case c == '\\':
			i++
			if n := lineEnd(i); n > 0 {
				i += n
				continue // a line continuation
			}
			if i == len(line) {
				return nil, errors.New("the command line ends with a backslash")
			}
			_, size = utf8.DecodeRuneInString(line[i:])
			word.WriteString(line[i : i+size])
			i += size
		case c == '\'':
			end := strings.IndexByte(line[i+1:], '\'')
			if end < 0 {
				return nil, errors.New("the command line has a single quote that is never closed")
			}
			word.WriteString(line[i+1 : i+1+end])
			i += end + 2
		case c == '"':
			i++
			for i < len(line) && line[i] != '"' {
				if line[i] == '\\' {
					if n := lineEnd(i + 1); n > 0 {
						i += 1 + n
						continue // a line continuation
					}
					if i+1 < len(line) && strings.IndexByte("\"\\$`", line[i+1]) >= 0 {
						i++
					}
				}
				word.WriteByte(line[i])
				i++
			}
			if i == len(line) {
				return nil, errors.New("the command line has a double quote that is never closed")
			}
			i++
		default:
			word.WriteString(line[i : i+size])
			i += size
		}
		inWord = true
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, nil
}
