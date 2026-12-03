package cli

import (
	"io"
	"strings"
	"unicode"

	"golang.org/x/text/width"
)

// tableGap is the space between two columns of a Table.
const tableGap = 2

// Table lays rows out in columns, like text/tabwriter, but pads each cell by
// the cells it takes on a terminal (DisplayWidth) rather than by its runes,
// so that a path or reason with wide characters, such as CJK, does not push
// the columns after it out of line. The last cell of a row is not padded.
type Table struct {
	rows [][]string
}

// Row adds a row of cells.
func (t *Table) Row(cells ...string) {
	t.rows = append(t.rows, cells)
}

// WriteTo writes the rows, each on a line of its own.
func (t *Table) WriteTo(w io.Writer) (int64, error) {
	var widths []int
	for _, row := range t.rows {
		for i, cell := range row[:max(len(row)-1, 0)] {
			if i == len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], DisplayWidth(cell))
		}
	}
	var b strings.Builder
	for _, row := range t.rows {
		for i, cell := range row {
			b.WriteString(cell)
			if i < len(row)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-DisplayWidth(cell)+tableGap))
			}
		}
		b.WriteByte('\n')
	}
	n, err := io.WriteString(w, b.String())
	return int64(n), err
}

// DisplayWidth is the number of terminal cells s takes: two for a wide or
// fullwidth rune (East Asian Width W or F, which covers CJK and most emoji),
// none for a combining mark or format character, such as a variation
// selector or a zero-width joiner, and one for any other rune.
func DisplayWidth(s string) int {
	n := 0
	for _, r := range s {
		switch {
		case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf):
		case isWide(r):
			n += 2
		default:
			n++
		}
	}
	return n
}

func isWide(r rune) bool {
	k := width.LookupRune(r).Kind()
	return k == width.EastAsianWide || k == width.EastAsianFullwidth
}
