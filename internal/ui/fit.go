package ui

import (
	"path/filepath"
	"strings"

	"github.com/rivo/tview"
)

// fitColumns narrows the table's columns until the table fits its width.
// tview would cut off the columns on the right instead, the versions among
// them. It narrows the File, Service, Image and Container columns, the widest
// first, and none below the width of its header. File paths and image names
// lose leading parts; tview cuts off the end of other texts, and of those
// still too wide, and shows an ellipsis.
//
// The cells must have their full texts, as refreshTable sets them.
func fitColumns(table *tview.Table) {
	rows, columns := table.GetRowCount(), table.GetColumnCount()
	widths := make([]int, columns)
	total := 0
	for col := range columns {
		for row := range rows {
			widths[col] = max(widths[col], textWidth(table.GetCell(row, col).Text))
		}
		total += widths[col]
	}
	// The inner rect isn't updated yet while the table is resized, but the
	// table has no border or padding. tview draws a border left of the table
	// and right of each column, and leaves the last screen column empty.
	_, _, width, _ := table.GetRect()
	available := width - 2 - columns
	if total <= available {
		return
	}

	narrowable := make([]*narrowColumn, columns) // nil for the versions, which keep their width
	for col := range columns {
		switch table.GetCell(0, col).Text {
		case "File":
			narrowable[col] = newNarrowColumn(table, col, pathVariants)
		case "Image":
			narrowable[col] = newNarrowColumn(table, col, imageVariants)
		case "Service", "Container":
			narrowable[col] = newNarrowColumn(table, col, func(text string) []string { return []string{text} })
		}
	}
	narrowed := make([]bool, columns)
	for total > available {
		widest := -1
		for col, c := range narrowable {
			if c != nil && widths[col] > c.header && (widest < 0 || widths[col] > widths[widest]) {
				widest = col
			}
		}
		if widest < 0 {
			break // Even the narrowest columns don't fit.
		}
		narrower := narrowable[widest].widthAt(widths[widest] - 1)
		total -= widths[widest] - narrower
		widths[widest] = narrower
		narrowed[widest] = true
	}
	for col, c := range narrowable {
		if narrowed[col] {
			c.narrow(widths[col])
		}
	}
}

// A narrowColumn is a column of the table that fitColumns may narrow.
type narrowColumn struct {
	header   int                // the header's width
	cells    []*tview.TableCell // below the header
	variants [][]variant        // each cell's text, followed by shorter versions of it
}

type variant struct {
	text  string
	width int
}

// newNarrowColumn returns column col of table, with the shorter versions of
// its texts that variants returns after each text.
func newNarrowColumn(table *tview.Table, col int, variants func(text string) []string) *narrowColumn {
	c := &narrowColumn{header: textWidth(table.GetCell(0, col).Text)}
	for row := 1; row < table.GetRowCount(); row++ {
		cell := table.GetCell(row, col)
		var vs []variant
		for _, text := range variants(cell.Text) {
			vs = append(vs, variant{text, textWidth(text)})
		}
		c.cells = append(c.cells, cell)
		c.variants = append(c.variants, vs)
	}
	return c
}

// variant returns the widest version of cell i's text that fits in width, or
// if none does, the last one, which tview cuts off.
func (c *narrowColumn) variant(i, width int) variant {
	for _, v := range c.variants[i] {
		if v.width <= width {
			return v
		}
	}
	return c.variants[i][len(c.variants[i])-1]
}

// widthAt returns how wide the column is with its texts shortened to fit in
// width.
func (c *narrowColumn) widthAt(width int) int {
	w := c.header
	for i := range c.cells {
		w = max(w, min(width, c.variant(i, width).width))
	}
	return w
}

// narrow shortens the column's texts to fit in width.
func (c *narrowColumn) narrow(width int) {
	for i, cell := range c.cells {
		cell.SetText(c.variant(i, width).text).SetMaxWidth(width)
	}
}

// pathVariants returns the path of a compose file followed by shorter
// versions of it: without the file's name, which is one of a few standard
// ones, and then without more and more leading directories.
func pathVariants(path string) []string {
	dir := filepath.Dir(path)
	if dir == "." {
		return []string{path}
	}
	sep := string(filepath.Separator)
	variants := []string{path}
	for _, v := range trimmedVariants(dir, sep) {
		variants = append(variants, v+sep)
	}
	return variants
}

// imageVariants returns an image name followed by shorter versions of it,
// without more and more leading parts, such as the registry.
func imageVariants(image string) []string {
	return trimmedVariants(image, "/")
}

// trimmedVariants returns s followed by versions of it with more and more of
// the leading parts that sep separates replaced by "…", and lastly with only
// its last part.
func trimmedVariants(s, sep string) []string {
	parts := strings.Split(s, sep)
	variants := []string{s}
	for i := 1; i < len(parts); i++ {
		variants = append(variants, "…"+sep+strings.Join(parts[i:], sep))
	}
	if len(parts) > 1 {
		variants = append(variants, parts[len(parts)-1])
	}
	return variants
}

// textWidth returns how wide text is on screen, like tview.TaggedStringWidth,
// but much faster for printable ASCII text without style tags, which most
// texts in the table are, after the ellipsis of a shortened one. fitColumns
// measures all of them, not just those on screen.
func textWidth(text string) int {
	if rest, ok := strings.CutPrefix(text, "…"); ok {
		return 1 + textWidth(rest)
	}
	for i := range len(text) {
		if c := text[i]; c < ' ' || c > '~' || c == '[' {
			return tview.TaggedStringWidth(text)
		}
	}
	return len(text)
}
