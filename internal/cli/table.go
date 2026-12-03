package cli

import (
	"io"
	"strings"

	"github.com/rivo/uniseg"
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

// DisplayWidth is the number of terminal cells s takes, measured by
// grapheme cluster, the way a terminal draws it: two for a wide or
// fullwidth character (CJK) or an emoji, one for most others. An emoji
// sequence joined by zero-width joiners, such as a family, a flag or an
// emoji with a skin tone takes two cells as a whole, and a combining mark
// adds nothing to the character it joins.
func DisplayWidth(s string) int {
	n := 0
	g := uniseg.NewGraphemes(s)
	for g.Next() {
		if isKeycap(g.Str()) {
			// uniseg takes the width of the digit, but terminals draw
			// the emoji, two cells wide.
			n += 2
			continue
		}
		n += g.Width()
	}
	return n
}

// isKeycap reports whether cluster is an emoji keycap sequence, such as
// 1️⃣: a digit, # or *, the emoji presentation selector (U+FE0F) and
// the combining enclosing keycap (U+20E3). Without the selector, the
// sequence is text and drawn one cell wide.
func isKeycap(cluster string) bool {
	return len(cluster) == 7 && strings.ContainsRune("0123456789#*", rune(cluster[0])) && cluster[1:] == "\ufe0f\u20e3"
}
