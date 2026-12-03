package ui

import (
	"image/color"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"yaterm/terminal"
	yatheme "yaterm/theme"
)

var (
	_ fyne.Widget       = (*screen)(nil)
	_ fyne.Scrollable   = (*screen)(nil)
	_ desktop.Hoverable = (*screen)(nil)
	_ terminal.Screen   = (*screen)(nil)
)

// One mouse wheel notch is 25 units in Fyne (10 on macOS), scroll 3 lines a notch
const (
	scrollNotchUnits = 25
	scrollNotchLines = 3
)

// cell is one character on the screen, colors are already resolved for
// inverse/faint/hidden, a nil fg or bg means the theme default.
type cell struct {
	r      rune
	fg, bg color.Color
	style  fyne.TextStyle
}

// blank tells if the cell shows nothing, so it can be dropped from a line end
func (c cell) blank() bool {
	return (c.r == 0 || c.r == ' ' || c.r == terminal.WidePad) && c.bg == nil && !c.style.Underline && !c.style.Strikethrough
}

// line is one row of cells. wrapped means the text goes on in the next line
// because it reached the right edge (auto wrap), not because of a new line,
// so a resize can join them and wrap them again at the new width.
// Screen lines are always the screen width, history lines may be shorter as
// their blank end is dropped, but a wrapped line is always full width.
type line struct {
	cells   []cell
	wrapped bool
}

func newLine(col int) line {
	return line{cells: make([]cell, col)}
}

// sameText tells if two cells can be drawn by the same text object, the
// background is merged separately so it does not split a text run.
func (c cell) sameText(o cell) bool {
	return c.fg == o.fg && c.style == o.style
}

// screenLine draws one row. Neighbor cells with the same background share one
// rectangle, and those with the same text color and style share one text object.
// The objects are pooled and reused between redraws, and only the ones whose
// content changed are refreshed so the others keep their rendered texture.
type screenLine struct {
	box   *fyne.Container
	rects []*canvas.Rectangle
	texts []*canvas.Text

	// Reused between redraws to avoid allocating
	next   []fyne.CanvasObject
	buf    []byte
	selBuf []cell
}

func newScreenLine() *screenLine {
	return &screenLine{box: container.NewWithoutLayout()}
}

func (l *screenLine) rect(i int) *canvas.Rectangle {
	if i == len(l.rects) {
		l.rects = append(l.rects, canvas.NewRectangle(color.Transparent))
	}
	return l.rects[i]
}

func (l *screenLine) text(i int) *canvas.Text {
	if i == len(l.texts) {
		l.texts = append(l.texts, canvas.NewText("", color.Transparent))
	}
	return l.texts[i]
}

// screen draws a terminal: its cells, cursor, selection, search matches and
// scroll bar, and keeps the lines scrolled off above, see terminal.Screen
type screen struct {
	widget.BaseWidget

	cursor *canvas.Rectangle
	// The character under the cursor, drawn on the block in the background
	// color so the block does not hide it
	cursorText *canvas.Text
	// The cursor is only shown while the pane has the keyboard focus
	focused bool
	// How the cursor is drawn, from the settings
	cursorShape yatheme.CursorShape

	// mu guards the cell buffer, written directly by the terminal goroutine
	// and read on the UI thread when a flush renders it.
	mu       sync.Mutex
	lines    []line
	dirty    []bool
	row, col int
	scrolled int // ScrollUp calls not yet applied to rows
	flushing bool
	curRow   int
	curCol   int

	// Lines scrolled off the top, offset is how many lines the view is
	// scrolled back into them, 0 shows the live screen.
	hist      *history
	offset    int
	viewDirty bool

	// histTotal counts every line ever pushed into the history, so a line has
	// a fixed number (its absolute line) while the history and view scroll.
	// The selection uses it to stay on the same text.
	histTotal int

	// The program hid the cursor (DECTCEM)
	cursorHidden bool

	// The alternate screen (e.g. of vim) is shown in lines, the main screen
	// waits in mainLines with its cursor. No history comes from it.
	alt                    bool
	mainLines              []line
	mainCurRow, mainCurCol int
	sel                    selection

	// The search of the search bar, its matches are highlighted
	find findState

	// UI thread only
	rows      []*screenLine
	objects   []fyne.CanvasObject
	cellSize  fyne.Size
	scrollAcc float32
	bar       *scrollBar

	size fyne.Size

	// Set by the pane showing the screen, for a program that gets the mouse.
	// onWheel takes the wheel, true when it did, else the view scrolls.
	// onHover gets the moves of the mouse. Positions are in the screen.
	onWheel func(pos fyne.Position, dy float32) bool
	onHover func(pos fyne.Position)
}

// newScreen makes an empty screen with the cursor of the theme
func newScreen() *screen {
	s := &screen{
		cursor:     canvas.NewRectangle(theme.Color(yatheme.ColorCursor)),
		cursorText: canvas.NewText("", color.Transparent),
		cellSize:   measureCell(),
		hist:       newHistory(historyLines),
	}

	s.cursorText.Hide()
	s.bar = newScrollBar(s)
	s.objects = []fyne.CanvasObject{s.cursor, s.cursorText, s.bar}
	s.ExtendBaseWidget(s)

	return s
}

// Project puts the character r in the cell at row and col, in its colors and
// style, see terminal.Screen
func (s *screen) Project(r rune, row, col int, fg, bg color.Color, style terminal.Style) {
	textStyle := fyne.TextStyle{
		Monospace: true,

		Bold:          style.Bold,
		Italic:        style.Italic,
		Underline:     style.Underline,
		Strikethrough: style.Strikethrough,
	}

	// Inverse, faint and hidden need real colors, so fill in the theme defaults
	if style.Inverse || style.Faint || style.Hidden {
		if fg == nil {
			fg = theme.Color(theme.ColorNameForeground)
		}
		if bg == nil {
			bg = theme.Color(theme.ColorNameBackground)
		}
		if style.Inverse {
			fg, bg = bg, fg
		}
		if style.Faint {
			fg = blend(fg, bg)
		}
		if style.Hidden {
			fg = bg
		}
	}

	c := cell{r: r, fg: fg, bg: bg, style: textStyle}

	s.mu.Lock()
	defer s.mu.Unlock()

	// The terminal may still use the old size right after a resize
	if row < 0 || row >= s.row || col < 0 || col >= s.col {
		return
	}

	// Writing over half of a wide character leaves the other half alone,
	// blank it, as the character can not be drawn half
	cells := s.lines[row].cells
	if cells[col].r == terminal.WideTail && c.r != terminal.WideTail && col > 0 {
		cells[col-1].r = ' '
	}
	if col+1 < len(cells) && cells[col+1].r == terminal.WideTail {
		cells[col+1].r = ' '
	}

	cells[col] = c
	s.dirty[row] = true
	s.find.stale = true
}

// SetWrapped marks a row as going on in the next one, called by the terminal
// when it wraps at the right edge, and cleared when the line end is erased.
func (s *screen) SetWrapped(row int, wrapped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if row >= 0 && row < len(s.lines) {
		s.lines[row].wrapped = wrapped
	}
}

// Resize only sizes the widget, the rows and columns come from the terminal
// through Reflow, which the pane calls before laying out the screen.
func (s *screen) Resize(size fyne.Size) {
	if size.Width <= 0 || size.Height <= 0 || size == s.size {
		return
	}

	s.size = size
	s.cellSize = measureCell()
	s.cursor.Resize(s.cellSize)
	s.BaseWidget.Resize(size)

	s.mu.Lock()
	s.render()
	s.updateCursor()
	s.mu.Unlock()
}

// Reflow fits the history and the screen to row x col. Lines that were auto
// wrapped are joined again and wrapped at the new width, so a narrower screen
// moves the line end to the next line instead of cutting it, and a wider one
// merges it back. The screen keeps the cursor line (or the last line with
// content) at the bottom, lines above go to the history. Returns the new
// cursor position.
func (s *screen) Reflow(row, col, curRow, curCol int) (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.find.stale = true

	defer func() {
		// Everything is redrawn, so pending scrolls no longer matter
		s.dirty = make([]bool, s.row)
		for i := range s.dirty {
			s.dirty[i] = true
		}
		s.scrolled = 0
		s.viewDirty = true
		s.offset = min(s.offset, s.hist.len())
	}()

	if !s.alt {
		return s.reflow(row, col, curRow, curCol)
	}

	// The main screen behind is reflowed as if shown, with its cursor
	alt := s.lines
	s.lines = s.mainLines
	s.mainCurRow, s.mainCurCol = s.reflow(row, col, s.mainCurRow, s.mainCurCol)
	s.mainLines = s.lines

	// The alternate screen keeps no history, it is cut or padded, its
	// program draws it again for the new size
	s.lines = make([]line, row)
	for i := range s.lines {
		s.lines[i] = newLine(col)
		if i < len(alt) {
			copy(s.lines[i].cells, alt[i].cells)
		}
	}
	return max(0, min(curRow, row-1)), max(0, min(curCol, col-1))
}

// reflow is Reflow of the screen in lines and the history, called with mu
// held
func (s *screen) reflow(row, col, curRow, curCol int) (int, int) {
	if row <= 0 || col <= 0 || len(s.lines) == 0 || s.col <= 0 {
		// Nothing to keep yet
		s.row, s.col = max(row, 0), max(col, 0)
		s.lines = make([]line, s.row)
		for i := range s.lines {
			s.lines[i] = newLine(s.col)
		}
		return max(0, min(curRow, s.row-1)), max(0, min(curCol, s.col-1))
	}

	curRow = max(0, min(curRow, len(s.lines)-1))
	curCol = max(0, min(curCol, s.col-1))

	// Blank lines below the cursor are just empty screen, not content
	last := curRow
	for i := len(s.lines) - 1; i > curRow; i-- {
		if s.lines[i].wrapped || !lineBlank(s.lines[i].cells) {
			last = i
			break
		}
	}

	// All lines in order, history first
	nHist := s.hist.len()
	phys := make([]line, 0, nHist+last+1)
	for i := 0; i < nHist; i++ {
		phys = append(phys, s.hist.at(i))
	}
	phys = append(phys, s.lines[:last+1]...)
	cursorPhys := nHist + curRow

	out := make([]line, 0, len(phys))
	newRow, newCol := 0, 0

	for i := 0; i < len(phys); {
		// A logical line is a run of wrapped lines and the line ending it
		j := i
		for j < len(phys)-1 && phys[j].wrapped {
			j++
		}

		// The cursor as an offset into the logical line
		curOff := -1

		var cells []cell
		if i == j {
			cells = phys[i].cells // no copy for the common single line
			if cursorPhys == i {
				curOff = curCol
			}
		} else {
			for k := i; k <= j; k++ {
				c := phys[k].cells
				// A wide character that did not fit at the line end left a
				// pad cell there, it is not text
				if k < j && len(c) > 0 && c[len(c)-1].r == terminal.WidePad {
					c = c[:len(c)-1]
				}
				if k == cursorPhys {
					curOff = len(cells) + curCol
				}
				cells = append(cells, c...)
			}
		}

		// Drop the blank end, but keep it up to the cursor
		n := len(cells)
		for n > 0 && cells[n-1].blank() {
			n--
		}
		if curOff > n {
			n = min(curOff, len(cells))
		}

		// Wrap at the new width, the pieces share the logical line's cells.
		// Full slice expressions stop a later append from spilling over.
		start := len(out)
		var offs []int // where each piece starts
		for off := 0; ; {
			end := min(off+col, n)
			// A wide character is not split from its tail, it moves to the
			// next line and this one ends a cell short
			if end < n && cells[end].r == terminal.WideTail && end-1 > off {
				end--
			}
			out = append(out, line{cells: cells[off:end:end], wrapped: end < n})
			offs = append(offs, off)
			if end >= n {
				break
			}
			off = end
		}

		if curOff >= 0 {
			k := len(offs) - 1
			for k > 0 && offs[k] > curOff {
				k--
			}
			newRow, newCol = start+k, curOff-offs[k]
			// The cursor is right after a line that fills the width
			if newCol >= col {
				newRow, newCol = newRow+1, newCol-col
			}
			for newRow >= len(out) {
				out = append(out, line{})
			}
		}

		i = j + 1
	}

	// The screen ends with the kept lines, but the cursor must stay on it
	top := max(0, len(out)-row)
	top = min(top, newRow)

	s.hist.reset()
	// Lines are wrapped again, the old line numbers mean nothing
	s.sel = selection{}
	for _, l := range out[max(0, top-len(s.hist.lines)):top] {
		s.hist.push(l)
	}
	s.histTotal = s.hist.len()

	// Screen lines are full width as the terminal writes into them
	s.row, s.col = row, col
	s.lines = make([]line, row)
	for i := range s.lines {
		s.lines[i] = newLine(col)
		if top+i < len(out) {
			n := copy(s.lines[i].cells, out[top+i].cells)
			s.lines[i].wrapped = out[top+i].wrapped
			// A wrapped line ends short only when a wide character moved to
			// the next line, mark the gap as pad so joining drops it
			if s.lines[i].wrapped && n < col {
				s.lines[i].cells[n].r = terminal.WidePad
			}
		}
	}

	return newRow - top, min(newCol, col-1)
}

// lineBlank tells if a line shows nothing
func lineBlank(cells []cell) bool {
	for _, c := range cells {
		if !c.blank() {
			return false
		}
	}
	return true
}

// syncRows makes one row object for each screen row. Called on the UI thread
// with mu held, after Reflow changed the number of rows.
func (s *screen) syncRows() {
	if len(s.rows) == s.row && len(s.objects) == s.row+3 {
		return
	}

	for len(s.rows) < s.row {
		s.rows = append(s.rows, newScreenLine())
	}
	s.rows = s.rows[:s.row]

	// Rows first, the cursor is drawn on top, the scroll bar over all
	s.objects = make([]fyne.CanvasObject, 0, s.row+3)
	for _, l := range s.rows {
		s.objects = append(s.objects, l.box)
	}
	s.objects = append(s.objects, s.cursor, s.cursorText, s.bar)

	s.layoutRows()
	canvas.Refresh(s)
}

// Flush asks the UI thread to draw what changed. If a flush is already queued
// it is not queued again, the queued one draws the latest state, so heavy
// output costs one fyne.Do per frame instead of one per read.
func (s *screen) Flush(row, col int) {
	s.mu.Lock()
	s.curRow, s.curCol = row, col
	if s.flushing {
		s.mu.Unlock()
		return
	}
	s.flushing = true
	s.mu.Unlock()

	fyne.Do(func() {
		s.mu.Lock()
		defer s.mu.Unlock()

		s.flushing = false
		// The content changed under the search, find the matches again, at
		// most once a frame as flushes are merged
		if s.find.re != nil && s.find.stale {
			s.runSearch()
			s.viewDirty = true
		}
		s.render()
		s.updateCursor()
	})
}

// cursorThickness is the width of the bar cursor and the height of the
// underline cursor
const cursorThickness = 2

// setCursorShape sets how the cursor is drawn
func (s *screen) setCursorShape(shape yatheme.CursorShape) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.cursorShape = shape
	s.updateCursor()
}

// setFocused shows the cursor while the pane has the keyboard focus and hides
// it when the focus goes elsewhere, e.g. to another pane or another window
func (s *screen) setFocused(focused bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.focused = focused
	s.updateCursor()
}

// updateCursor places the cursor, it moves down with the view when scrolled
// back and is hidden when it is below the view. Called with mu held.
func (s *screen) updateCursor() {
	row := s.curRow + s.offset
	if !s.focused || s.cursorHidden || row >= s.row {
		s.cursor.Hide()
		s.cursorText.Hide()
		return
	}

	// The character under the cursor, a wide one makes the cursor two cells
	var c cell
	width := 1
	if s.curRow >= 0 && s.curRow < len(s.lines) && s.curCol >= 0 && s.curCol < len(s.lines[s.curRow].cells) {
		cells := s.lines[s.curRow].cells
		c = cells[s.curCol]
		if s.curCol+1 < len(cells) && cells[s.curCol+1].r == terminal.WideTail {
			width = 2
		}
	}

	pos := fyne.NewPos(float32(s.curCol)*s.cellSize.Width, float32(row)*s.cellSize.Height)
	size := fyne.NewSize(float32(width)*s.cellSize.Width, s.cellSize.Height)

	// A bar or an underline is a thin part of the cell, the character stays
	// readable next to it, so it is not drawn inverted
	switch s.cursorShape {
	case yatheme.CursorBar:
		s.cursor.Move(pos)
		s.cursor.Resize(fyne.NewSize(min(cursorThickness, size.Width), size.Height))
		s.cursor.Show()
		s.cursorText.Hide()
		return
	case yatheme.CursorUnderline:
		s.cursor.Move(pos.AddXY(0, size.Height-cursorThickness))
		s.cursor.Resize(fyne.NewSize(size.Width, cursorThickness))
		s.cursor.Show()
		s.cursorText.Hide()
		return
	}

	s.cursor.Move(pos)
	s.cursor.Resize(size)
	s.cursor.Show()

	// Draw the character under the cursor inverted: in its background color,
	// or the theme background when it has none, on top of the block
	if c.r == 0 || c.r == ' ' || c.r == terminal.WideTail || c.r == terminal.WidePad {
		s.cursorText.Hide()
		return
	}

	fg := c.bg
	if fg == nil {
		fg = theme.Color(theme.ColorNameBackground)
	}
	text := s.cursorText
	if text.Text != string(c.r) || text.Color != fg || text.TextStyle != c.style || text.TextSize != terminalTextSize() {
		text.Text = string(c.r)
		text.Color = fg
		text.TextStyle = c.style
		text.TextSize = terminalTextSize()
		text.Refresh()
	}
	text.Move(pos)
	text.Resize(size)
	text.Show()
}

// Scrolled shows the history lines when the mouse wheel scrolls up, and
// the scroll bar with them
func (s *screen) Scrolled(ev *fyne.ScrollEvent) {
	if s.onWheel != nil && s.onWheel(ev.Position, ev.Scrolled.DY) {
		return
	}

	defer s.bar.reveal()

	s.scrollAcc += ev.Scrolled.DY
	// Multiply first so a whole notch is exact, 25/3 is not exact in float
	n := int(s.scrollAcc * scrollNotchLines / scrollNotchUnits)
	if n == 0 {
		return
	}
	s.scrollAcc -= float32(n) * scrollNotchUnits / scrollNotchLines

	s.mu.Lock()
	defer s.mu.Unlock()

	s.scrollToLocked(s.offset + n)
}

// scrollLines scrolls the view n lines back into the history, forward when
// n < 0, e.g. while a selection is dragged past the top or bottom
func (s *screen) scrollLines(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.scrollToLocked(s.offset + n)
}

// scrollPage scrolls the view a page back into the history (dir 1) or forward
// (dir -1): the height of the screen less a line, which stays in view to
// read on from
func (s *screen) scrollPage(dir int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.scrollToLocked(s.offset + dir*max(1, s.row-1))
}

// onAlternate tells the alternate screen is shown, e.g. by less or vim
func (s *screen) onAlternate() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.alt
}

// scrollTo moves the view offset lines back into the history, e.g. for the
// scroll bar
func (s *screen) scrollTo(offset int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.scrollToLocked(offset)
}

// scrollToBottom goes back to the live screen, e.g. when a key is typed
func (s *screen) scrollToBottom() {
	s.scrollAcc = 0

	s.mu.Lock()
	defer s.mu.Unlock()

	s.scrollToLocked(0)
}

// scrollToLocked moves the view offset lines back into the history. Called on the
// UI thread with mu held.
func (s *screen) scrollToLocked(offset int) {
	offset = max(0, min(offset, s.hist.len()))
	// The history is of the main screen, not shown over the alternate one
	if s.alt {
		offset = 0
	}
	if offset == s.offset {
		return
	}

	s.offset = offset
	s.viewDirty = true
	s.render()
	s.updateCursor()
}

// MoveCursor does nothing, the cursor is drawn where the flush puts it, see
// terminal.Screen
func (s *screen) MoveCursor(row, col int) {
}

// SetCursorVisible shows or hides the cursor, see terminal.Screen. It is
// drawn so on the next flush.
func (s *screen) SetCursorVisible(visible bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cursorHidden = !visible
}

// LineText is the text of a row, as wide as the screen, see terminal.Screen
func (s *screen) LineText(row int) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if row < 0 || row >= len(s.lines) {
		return ""
	}
	var b strings.Builder
	for _, c := range s.lines[row].cells {
		r := c.r
		if r == terminal.WideTail || r == terminal.WidePad {
			continue // not text of its own
		}
		if r == 0 {
			r = ' '
		}
		b.WriteRune(r)
	}
	return b.String()
}

// setHistoryLines keeps up to n lines above the screen, the newest of them
// when there were more. A selection or a search in lines dropped goes.
func (s *screen) setHistoryLines(n int) {
	s.mu.Lock()
	if n < s.hist.len() {
		s.sel = selection{}
	}
	s.hist.resize(n)
	s.offset = min(s.offset, s.hist.len())
	s.find.stale = true
	s.viewDirty = true
	row, col := s.curRow, s.curCol
	s.mu.Unlock()

	// Drawn again, the view and the scroll bar may have changed
	s.Flush(row, col)
}

// ClearHistory drops the lines above the screen, see terminal.Screen
func (s *screen) ClearHistory() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hist.reset()
	s.offset = 0
	s.sel = selection{}
	s.find.stale = true
	s.viewDirty = true
}

// SetAlternate switches to the alternate screen or back, see terminal.Screen
func (s *screen) SetAlternate(on bool, curRow, curCol int) (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if on == s.alt {
		return curRow, curCol
	}
	s.alt = on
	if on {
		s.mainLines, s.mainCurRow, s.mainCurCol = s.lines, curRow, curCol
		s.lines = make([]line, s.row)
		for i := range s.lines {
			s.lines[i] = newLine(s.col)
		}
	} else {
		s.lines, s.mainLines = s.mainLines, nil
		curRow, curCol = s.mainCurRow, s.mainCurCol
	}

	// Another screen: all of it is drawn again, at the end of the history
	s.offset = 0
	s.sel = selection{}
	s.find.stale = true
	s.scrolled = 0
	for i := range s.dirty {
		s.dirty[i] = true
	}
	s.viewDirty = true
	return curRow, curCol
}

// ScrollUp rotates the buffer right away, the row objects are rotated on the
// next render so rows that are already drawn are just moved up.
func (s *screen) ScrollUp() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.row <= 0 {
		return
	}

	last := s.row - 1

	// Move the top line into the history, reuse the line it drops if any.
	// The alternate screen keeps no history, its top line is reused.
	top := s.lines[0]
	copy(s.lines, s.lines[1:])
	copy(s.dirty, s.dirty[1:])
	blank := top
	if !s.alt {
		blank = s.hist.push(top)
		s.histTotal++
	}
	if len(blank.cells) == s.col {
		clear(blank.cells)
		blank.wrapped = false
	} else {
		blank = newLine(s.col)
	}
	s.lines[last] = blank
	s.dirty[last] = true
	s.find.stale = true

	if s.offset > 0 {
		// Keep the view still while new output comes in
		s.offset = min(s.offset+1, s.hist.len())
		s.viewDirty = true
	} else {
		s.scrolled++
	}
}

// ScrollRegion scrolls rows top..bottom by n lines, up when n > 0 and down
// when n < 0. Lines leaving the region are dropped, not kept in the history,
// as it is part of the screen like vim's text area above its status line.
// Insert and delete lines are this too, from the cursor row to the bottom.
func (s *screen) ScrollRegion(top, bottom, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.find.stale = true

	top, bottom = max(top, 0), min(bottom, s.row-1)
	if top >= bottom || n == 0 {
		return
	}

	region := s.lines[top : bottom+1]
	k := min(abs(n), len(region))

	// Rotate, the lines that went out come back blank on the other side
	if n > 0 {
		slices.Reverse(region[:k])
		slices.Reverse(region[k:])
		slices.Reverse(region)
		for i := len(region) - k; i < len(region); i++ {
			clearLine(&region[i])
		}
	} else {
		slices.Reverse(region)
		slices.Reverse(region[:k])
		slices.Reverse(region[k:])
		for i := 0; i < k; i++ {
			clearLine(&region[i])
		}
	}

	for i := top; i <= bottom; i++ {
		s.dirty[i] = true
	}
	if s.offset > 0 {
		s.viewDirty = true
	}
}

// InsertCells shifts the cells from col right by n, the ones pushed past the
// line end are dropped, the gap gets blank cells with background bg.
func (s *screen) InsertCells(row, col, n int, bg color.Color) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.find.stale = true

	if row < 0 || row >= s.row || col < 0 || col >= s.col || n <= 0 {
		return
	}

	cells := s.lines[row].cells
	n = min(n, s.col-col)
	copy(cells[col+n:], cells[col:])
	for i := col; i < col+n; i++ {
		cells[i] = cell{bg: bg}
	}
	s.dirty[row] = true
}

// DeleteCells removes n cells from col, the rest of the line moves left and
// blank cells with background bg fill the end.
func (s *screen) DeleteCells(row, col, n int, bg color.Color) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.find.stale = true

	if row < 0 || row >= s.row || col < 0 || col >= s.col || n <= 0 {
		return
	}

	cells := s.lines[row].cells
	n = min(n, s.col-col)
	copy(cells[col:], cells[col+n:])
	for i := s.col - n; i < s.col; i++ {
		cells[i] = cell{bg: bg}
	}
	s.dirty[row] = true
}

// clearLine blanks a line in place
func clearLine(l *line) {
	clear(l.cells)
	l.wrapped = false
}

// viewLine returns the line shown on row i of the view. Called with mu held.
func (s *screen) viewLine(i int) []cell {
	n := s.hist.len()
	idx := n - s.offset + i
	if idx < n {
		return s.hist.at(idx).cells
	}
	return s.lines[idx-n].cells
}

// render rebuilds the objects of the rows changed since the last render.
// Called on the UI thread with mu held.
func (s *screen) render() {
	s.syncRows()
	defer s.bar.update(s.offset, s.hist.len(), s.row)

	if s.offset > 0 || s.viewDirty {
		// The view is scrolled back or just moved, redraw every row. Rows that
		// look the same are cheap, their objects are not refreshed.
		s.scrolled = 0
		s.viewDirty = false
		for i := range s.rows {
			s.renderLine(i, s.viewLine(i), s.histTotal-s.offset+i)
			s.dirty[i] = false
		}
		return
	}

	if n := len(s.rows); n > 0 && s.scrolled > 0 {
		// Each scroll moved the top row to the bottom, do the same to the
		// row objects, the rows that came to the bottom are marked dirty.
		k := s.scrolled % n
		slices.Reverse(s.rows[:k])
		slices.Reverse(s.rows[k:])
		slices.Reverse(s.rows)
		s.scrolled = 0
		s.layoutRows()
	}

	for i, d := range s.dirty {
		if d {
			s.renderLine(i, s.lines[i].cells, s.histTotal+i)
			s.dirty[i] = false
		}
	}
}

func (s *screen) renderLine(i int, cells []cell, abs int) {
	l := s.rows[i]
	cells = s.highlight(l, cells, abs)
	// History lines may be shorter than the screen, never wider after Reflow
	cells = cells[:min(len(cells), s.col)]
	w, h := s.cellSize.Width, s.cellSize.Height
	fgDefault := theme.Color(theme.ColorNameForeground)
	textSize := terminalTextSize()

	objs := l.next[:0]

	// Backgrounds, one rectangle for each stretch of the same color, so no
	// seam shows where only the text color or style changes.
	nRects := 0
	for start := 0; start < len(cells); {
		bg := cells[start].bg
		end := start + 1
		for end < len(cells) && cells[end].bg == bg {
			end++
		}

		if bg != nil {
			rect := l.rect(nRects)
			nRects++
			if rect.FillColor != bg {
				rect.FillColor = bg
				rect.Refresh()
			}

			// Fyne rounds a rectangle's position and size to device pixels
			// separately, so with a fractional cell width its end can fall
			// one pixel short of where the next one starts, leaving a gap.
			// When another background follows, reach 1 unit into it, it is
			// drawn later and covers the overlap. Not when none follows, the
			// color would bleed into the next cell.
			width := float32(end-start) * w
			if end < len(cells) && cells[end].bg != nil {
				width++
			}

			// Move and Resize repaint only when the value changes
			rect.Move(fyne.NewPos(float32(start)*w, 0))
			rect.Resize(fyne.NewSize(width, h))
			objs = append(objs, rect)
		}

		start = end
	}

	nTexts := 0
	for start := 0; start < len(cells); {
		c := cells[start]

		// Only ASCII is merged, other runes may be drawn by a fallback font
		// with a different width, so they get their own text to stay on the
		// grid. A wide character's text covers its tail cell too.
		end := start + 1
		switch {
		case isASCII(c.r):
			for end < len(cells) && isASCII(cells[end].r) && cells[end].sameText(c) {
				end++
			}
		case end < len(cells) && cells[end].r == terminal.WideTail:
			end++
		}

		buf := l.buf[:0]
		blank := true
		for _, cc := range cells[start:end] {
			r := cc.r
			if r == terminal.WideTail {
				continue // drawn by the character before it
			}
			if r == 0 || r == terminal.WidePad {
				r = ' '
			}
			if r != ' ' {
				blank = false
			}
			buf = utf8.AppendRune(buf, r)
		}
		l.buf = buf

		// Spaces only need drawing when a line goes through them
		if !blank || c.style.Underline || c.style.Strikethrough {
			fg := c.fg
			if fg == nil {
				fg = fgDefault
			}

			text := l.text(nTexts)
			nTexts++

			// string(buf) in a comparison does not allocate, the new string
			// is only made when the text really changed.
			if text.Text != string(buf) || text.Color != fg || text.TextStyle != c.style || text.TextSize != textSize {
				text.Text = string(buf)
				text.Color = fg
				text.TextStyle = c.style
				text.TextSize = textSize
				text.Refresh()
			}
			text.Move(fyne.NewPos(float32(start)*w, 0))
			text.Resize(fyne.NewSize(float32(end-start)*w, h))
			objs = append(objs, text)
		}

		start = end
	}

	// Rects were appended before texts, so no text is covered by a later
	// run's background. The container is only refreshed when its object list
	// changed, not its children, which refresh themselves above when needed.
	if !slices.Equal(objs, l.box.Objects) {
		l.next, l.box.Objects = l.box.Objects, objs
		canvas.Refresh(l.box)
	} else {
		l.next = objs
	}
}

func (s *screen) layoutRows() {
	size := fyne.NewSize(float32(s.col)*s.cellSize.Width, s.cellSize.Height)
	for i, l := range s.rows {
		l.box.Move(fyne.NewPos(0, float32(i)*s.cellSize.Height))
		l.box.Resize(size)
	}
}

// CreateRenderer is a private method to Fyne which links this widget to its
// renderer
func (s *screen) CreateRenderer() fyne.WidgetRenderer {
	r := &screenRenderer{
		screen: s,
	}

	return r
}

var _ fyne.WidgetRenderer = (*screenRenderer)(nil)

type screenRenderer struct {
	screen *screen
}

func (r *screenRenderer) Destroy() {
}

func (r *screenRenderer) Layout(size fyne.Size) {
	// The scroll bar lies over the right edge, it takes no columns
	r.screen.bar.Resize(fyne.NewSize(scrollBarWidth, size.Height))
	r.screen.bar.Move(fyne.NewPos(size.Width-scrollBarWidth, 0))

	r.screen.mu.Lock()
	defer r.screen.mu.Unlock()

	r.screen.layoutRows()
}

// MinSize is one cell and does not follow the content, otherwise the parent
// pane would be laid out again on output.
func (r *screenRenderer) MinSize() fyne.Size {
	return r.screen.cellSize
}

func (r *screenRenderer) Objects() []fyne.CanvasObject {
	return r.screen.objects
}

// Refresh redraws everything, e.g. after a theme change
func (r *screenRenderer) Refresh() {
	s := r.screen
	s.cellSize = measureCell()
	s.cursor.FillColor = theme.Color(yatheme.ColorCursor)
	s.cursor.Resize(s.cellSize)
	s.cursor.Refresh()

	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.dirty {
		s.dirty[i] = true
	}
	s.render()
	s.layoutRows()
	s.updateCursor()
}

/*
 * ================================
 *  History
 * ================================
 */

// historyLines is the maximum number of lines kept after they scroll off the
// screen, set in the settings (Scrollback), see setHistoryLines
var historyLines = defaultHistoryLines

// The default number of history lines and the limits of the setting: more
// lines take more memory, about 50 bytes a column of each
const (
	defaultHistoryLines = 2000
	minHistoryLines     = 100
	maxHistoryLines     = 100000
)

// history is a ring buffer of the lines scrolled off the top of the screen
type history struct {
	lines []line
	head  int // index of the oldest line
	count int
}

func newHistory(max int) *history {
	return &history{lines: make([]line, max)}
}

// push adds a line as the newest. When full the oldest line is dropped and
// returned so its memory can be reused, otherwise it returns an empty line.
func (h *history) push(l line) line {
	max := len(h.lines)
	if max == 0 {
		return l
	}

	if h.count < max {
		h.lines[(h.head+h.count)%max] = l
		h.count++
		return line{}
	}

	old := h.lines[h.head]
	h.lines[h.head] = l
	h.head = (h.head + 1) % max
	return old
}

// resize makes room for n lines, the newest are kept
func (h *history) resize(n int) {
	if n == len(h.lines) {
		return
	}
	keep := min(h.count, n)
	lines := make([]line, n)
	for i := range keep {
		lines[i] = h.at(h.count - keep + i)
	}
	h.lines, h.head, h.count = lines, 0, keep
}

// at returns the i-th line, 0 is the oldest
func (h *history) at(i int) line {
	return h.lines[(h.head+i)%len(h.lines)]
}

func (h *history) len() int {
	return h.count
}

// reset empties the history, the lines are released for the GC
func (h *history) reset() {
	clear(h.lines)
	h.head, h.count = 0, 0
}

func isASCII(r rune) bool {
	return r >= 0 && r < 0x80
}

/*
 * =========================================================
 *  Hover: the mouse at the right edge shows the scroll bar
 * =========================================================
 */

// MouseIn is handled as a move, see desktop.Hoverable
func (s *screen) MouseIn(ev *desktop.MouseEvent) {
	s.MouseMoved(ev)
}

// MouseMoved shows the scroll bar near the right edge and tells the pane
// where the mouse is, see desktop.Hoverable
func (s *screen) MouseMoved(ev *desktop.MouseEvent) {
	if ev.Position.X >= s.Size().Width-scrollEdge {
		s.bar.reveal()
	}
	if s.onHover != nil {
		s.onHover(ev.Position)
	}
}

// liveCell returns the cell of the live screen under a position in the
// screen, kept inside it, false when the view is scrolled back into the
// history, as the program does not know those lines
func (s *screen) liveCell(pos fyne.Position) (row, col int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.offset != 0 || s.row == 0 || s.col == 0 {
		return 0, 0, false
	}
	row = max(0, min(int(pos.Y/s.cellSize.Height), s.row-1))
	col = max(0, min(int(pos.X/s.cellSize.Width), s.col-1))
	return row, col, true
}

// MouseOut does nothing, see desktop.Hoverable
func (s *screen) MouseOut() {}
