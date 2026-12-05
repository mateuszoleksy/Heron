package tui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type column struct {
	title   string
	width   int // fixed width; 0 = flexible
	flex    int // share of leftover width for flexible columns
	right   bool
	minTerm int                    // hide the column on terminals narrower than this
	color   lipgloss.TerminalColor // cell color for healthy rows (nil = text)
}

type tableRow struct {
	key   string
	cells []string // one per column, the first is replaced by the health glyph
	level Level
	dim   bool
}

// Table is a minimal scrolling table that can color rows by health, which
// bubbles/table cannot.
type Table struct {
	cols          []column
	rows          []tableRow
	cursor        int
	offset        int
	width, height int // height = visible data rows
	empty         string
}

func (t *Table) SetSize(width, height int) {
	t.width, t.height = width, max(1, height)
	t.clamp()
}

func (t *Table) SetColumns(cols []column) { t.cols = cols }

// Reset moves the cursor to the top, for when the table shows a new view.
func (t *Table) Reset() { t.cursor, t.offset = 0, 0 }

// SetRows replaces the rows, keeping the cursor on the row with keepKey if it
// still exists.
func (t *Table) SetRows(rows []tableRow, keepKey string) {
	t.rows = rows
	for i, r := range rows {
		if r.key == keepKey {
			t.cursor = i
			t.clamp()
			return
		}
	}
	t.clamp()
}

func (t *Table) Selected() (tableRow, bool) {
	if t.cursor < 0 || t.cursor >= len(t.rows) {
		return tableRow{}, false
	}
	return t.rows[t.cursor], true
}

func (t *Table) clamp() {
	if t.cursor >= len(t.rows) {
		t.cursor = len(t.rows) - 1
	}
	if t.cursor < 0 {
		t.cursor = 0
	}
	if t.cursor < t.offset {
		t.offset = t.cursor
	}
	if t.cursor >= t.offset+t.height {
		t.offset = t.cursor - t.height + 1
	}
	if maxOff := max(0, len(t.rows)-t.height); t.offset > maxOff {
		t.offset = maxOff
	}
}

// Update handles navigation keys and reports whether it consumed the key.
func (t *Table) Update(msg tea.KeyMsg) bool {
	switch msg.String() {
	case "up", "k":
		t.cursor--
	case "down", "j":
		t.cursor++
	case "pgup", "ctrl+b":
		t.cursor -= t.height
	case "pgdown", "ctrl+f", " ":
		t.cursor += t.height
	case "ctrl+u":
		t.cursor -= t.height / 2
	case "ctrl+d":
		t.cursor += t.height / 2
	case "home", "g":
		t.cursor = 0
	case "end", "G":
		t.cursor = len(t.rows) - 1
	default:
		return false
	}
	t.clamp()
	return true
}

// layout returns the visible columns with their final widths.
func (t *Table) layout() []column {
	var vis []column
	for _, c := range t.cols {
		if c.minTerm == 0 || t.width >= c.minTerm {
			vis = append(vis, c)
		}
	}
	used, flex := 1, 0 // leading space
	for _, c := range vis {
		used += c.width + 1
		flex += c.flex
	}
	left := t.width - used
	for i := range vis {
		if vis[i].flex > 0 {
			vis[i].width = max(8, left*vis[i].flex/max(1, flex))
		}
	}
	return vis
}

func fit(s string, w int, right bool) string {
	s = ansi.Truncate(s, w, "…")
	pad := w - ansi.StringWidth(s)
	if pad <= 0 {
		return s
	}
	if right {
		return strings.Repeat(" ", pad) + s
	}
	return s + strings.Repeat(" ", pad)
}

func (t *Table) visibleIndex() []int {
	var idx []int
	for i, c := range t.cols {
		if c.minTerm == 0 || t.width >= c.minTerm {
			idx = append(idx, i)
		}
	}
	return idx
}

func (t *Table) View() string {
	cols := t.layout()
	idx := t.visibleIndex()

	var b strings.Builder
	head := make([]string, len(cols))
	for i, c := range cols {
		head[i] = fit(c.title, c.width, c.right)
	}
	b.WriteString(sColHead.Render(fit(" "+strings.Join(head, " "), t.width, false)))

	if len(t.rows) == 0 {
		msg := t.empty
		if msg == "" {
			msg = "nothing here yet"
		}
		b.WriteString("\n\n" + lipgloss.PlaceHorizontal(t.width, lipgloss.Center, sMuted.Render(msg)))
		b.WriteString(strings.Repeat("\n", max(0, t.height-2)))
		return b.String()
	}

	end := min(len(t.rows), t.offset+t.height)
	for ri := t.offset; ri < end; ri++ {
		b.WriteString("\n")
		b.WriteString(t.renderRow(t.rows[ri], cols, idx, ri == t.cursor))
	}
	for i := end - t.offset; i < t.height; i++ {
		b.WriteString("\n")
	}
	return b.String()
}

func (t *Table) renderRow(r tableRow, cols []column, idx []int, selected bool) string {
	glyph, glyphColor := levelGlyph(r.level)
	cells := make([]string, len(cols))
	for i, c := range cols {
		v := ""
		if ci := idx[i]; ci < len(r.cells) {
			v = r.cells[ci]
		}
		if i == 0 && c.width == 1 {
			v = glyph
		}
		cells[i] = fit(v, c.width, c.right)
	}

	if selected {
		sel := lipgloss.NewStyle().Background(cBrand).Foreground(cOnBrand).Bold(true)
		g := sel.Foreground(glyphColor)
		if r.level == LevelOK {
			g = sel
		}
		rest := fit(" "+strings.Join(cells[1:], " "), t.width-2, false)
		return sel.Render(" ") + g.Render(cells[0]) + sel.Render(rest)
	}

	base := levelStyle(r.level)
	if r.dim {
		base = sMuted
	}
	var b strings.Builder
	b.WriteString(" ")
	b.WriteString(lipgloss.NewStyle().Foreground(glyphColor).Render(cells[0]))
	for i := 1; i < len(cells); i++ {
		st := base
		if cols[i].color != nil && r.level == LevelOK && !r.dim {
			st = lipgloss.NewStyle().Foreground(cols[i].color)
		}
		b.WriteString(" ")
		b.WriteString(st.Render(cells[i]))
	}
	return b.String()
}
