package ui

import (
	"errors"
	"fmt"
	"image/color"
	"maps"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"yaterm/note"
	"yaterm/pty"
	yatheme "yaterm/theme"
)

// Preference keys of the settings, kept by Fyne between runs
const (
	prefScheme      = "scheme"
	prefFontSize    = "fontSize"
	prefCursorShape = "cursorShape"
	prefProgram     = "program"
	prefRightClick  = "rightClick"
	prefAutoCopy    = "autoCopy"
	prefNoteCursor  = "noteCursor"
	prefPagesTheme  = "pagesFollowTheme"
	prefScrollback  = "scrollbackLines"
)

// The font sizes the setting offers
const (
	minFontSize = 10
	maxFontSize = 32
)

// LoadSettings sets the saved settings into the theme, call it before the
// theme is set to the app
func LoadSettings(a fyne.App, th *yatheme.YatermTheme) {
	p := a.Preferences()
	th.SetScheme(p.StringWithFallback(prefScheme, yatheme.DefaultScheme))
	// A size saved before the limits changed is brought into them
	size := p.FloatWithFallback(prefFontSize, float64(yatheme.DefaultFontSize))
	th.SetFontSize(float32(max(minFontSize, min(size, maxFontSize))))
	th.SetCursorShape(yatheme.CursorShape(p.StringWithFallback(prefCursorShape, string(yatheme.DefaultCursorShape))))
	bindings = loadBindings(a)
	program = p.String(prefProgram)
	rightClickPastes = p.String(prefRightClick) == "paste"
	autoCopy = p.BoolWithFallback(prefAutoCopy, true)
	note.SetCursorWidth(noteCursorWidth(savedNoteCursor(p)))
	yatheme.SetPagesFollowApp(p.Bool(prefPagesTheme))
	// A number saved out of the limits is brought into them
	historyLines = max(minHistoryLines, min(p.IntWithFallback(prefScrollback, defaultHistoryLines), maxHistoryLines))
}

// The widths of the cursor of a note as the settings show them
const (
	noteCursorThin   = "Thin"
	noteCursorMedium = "Medium"
	noteCursorThick  = "Thick"
)

// noteCursorWidth is the width of a name
func noteCursorWidth(name string) float32 {
	switch name {
	case noteCursorThin:
		return note.CursorThin
	case noteCursorThick:
		return note.CursorThick
	}
	return note.CursorMedium
}

// savedNoteCursor is the saved width of the cursor of a note, Medium when
// none or an unknown one is saved
func savedNoteCursor(p fyne.Preferences) string {
	switch name := p.String(prefNoteCursor); name {
	case noteCursorThin, noteCursorThick:
		return name
	}
	return noteCursorMedium
}

// program is the command line new tabs and panes run, "" for the platform's
// default (PowerShell on Windows, bash elsewhere)
var program string

// rightClickPastes swaps the mouse buttons: right click pastes and middle
// click opens the menu, else (the default) the other way round
var rightClickPastes bool

// autoCopy copies the selection to the clipboard as it is made (the
// default), else it is copied by the Copy of the menu or the shortcut
var autoCopy = true

// What a click does as the settings show it, right click is one, middle
// click the other
const (
	clickMenu  = "Menu"
	clickPaste = "Paste"
)

// settings is what the settings dialog edits, applied only on Save
type settings struct {
	scheme      string
	fontSize    float32
	cursorShape yatheme.CursorShape
	bindings    map[action]keyBinding
	program     string
	rightPaste  bool
	autoCopy    bool
	noteCursor  string
	pagesTheme  bool // the note and Markdown pages in the terminal's theme
	scrollback  int  // the history lines of a terminal, 0 when not a valid number
}

// cursorShapeNames are the cursor shapes as the settings show them
var cursorShapeNames = map[yatheme.CursorShape]string{
	yatheme.CursorBlock:     "Block",
	yatheme.CursorBar:       "Bar",
	yatheme.CursorUnderline: "Underline",
}

// showSettings opens the settings dialog: the kinds of settings in tabs on
// the left, like in Windows Terminal. Save applies them to all panes and
// keeps them, Cancel drops them.
func showSettings(w fyne.Window) {
	th := currentTheme()
	if th == nil {
		dialog.ShowInformation("Settings", "The settings need the YaTerm theme.", w)
		return
	}

	s := &settings{
		scheme:      th.Scheme().Name,
		fontSize:    th.FontSize(),
		cursorShape: th.CursorShape(),
		bindings:    copyBindings(bindings),
		program:     program,
		rightPaste:  rightClickPastes,
		autoCopy:    autoCopy,
		noteCursor:  savedNoteCursor(fyne.CurrentApp().Preferences()),
		pagesTheme:  yatheme.PagesFollowApp(),
		scrollback:  historyLines,
	}

	var d dialog.Dialog
	save := func() {
		if s.program != "" {
			if _, _, ok := pty.FindProgram(s.program); !ok {
				dialog.ShowError(fmt.Errorf("the default program %q is not found", s.program), w)
				return
			}
		}
		if s.scrollback == 0 {
			dialog.ShowError(fmt.Errorf("the scrollback must be a number of lines from %d to %d", minHistoryLines, maxHistoryLines), w)
			return
		}
		d.Hide()
		applySettings(s, th)
	}
	cancel := func() {
		d.Hide()
	}

	// Each page ends with the buttons, so they line up with the page and not
	// with the tabs on its left. A widget can be in one place only, so every
	// page gets its own row.
	page := func(body fyne.CanvasObject) fyne.CanvasObject {
		return container.NewBorder(nil, bottomRow(save, cancel), nil, nil, body)
	}

	tabs := container.NewAppTabs(
		container.NewTabItem("Appearance", page(appearancePage(s))),
		container.NewTabItem("Shortcuts", page(shortcutsPage(s, w))),
		container.NewTabItem("General", page(generalPage(s))),
		container.NewTabItem("Version", page(versionPage())),
	)
	tabs.SetTabLocation(container.TabLocationLeading)

	d = dialog.NewCustomWithoutButtons("Settings", tabs, w)
	d.Resize(fyne.NewSize(720, 480))
	d.Show()
}

// bottomRow is the row at the end of a settings page: Cancel and Save on the
// right with some room between them
func bottomRow(save, cancel func()) fyne.CanvasObject {
	buttons, _ := saveCancelButtons(save, cancel)
	return container.NewBorder(nil, nil, nil, buttons)
}

// saveCancelButtons are the Cancel and Save buttons of YaTerm's dialogs, with
// some room between them, to put on the right. The Save button is returned
// too, e.g. to disable it while a form is not valid.
func saveCancelButtons(save, cancel func()) (fyne.CanvasObject, *widget.Button) {
	cancelBtn := widget.NewButtonWithIcon("Cancel", theme.CancelIcon(), cancel)
	saveBtn := widget.NewButtonWithIcon("Save", theme.ConfirmIcon(), save)
	saveBtn.Importance = widget.HighImportance

	gap := canvas.NewRectangle(color.Transparent)
	gap.SetMinSize(fyne.NewSize(theme.Padding()*3, 0))

	return container.NewHBox(cancelBtn, gap, saveBtn), saveBtn
}

// versionPage shows the version and revision of the build, and a link to the
// source code, opened in the browser
func versionPage() fyne.CanvasObject {
	var source fyne.CanvasObject = widget.NewLabel(projectURL)
	if u, err := url.Parse(projectURL); err == nil {
		source = widget.NewHyperlink(projectURL, u)
	}

	return widget.NewForm(
		widget.NewFormItem("Version", widget.NewLabel(buildVersion())),
		widget.NewFormItem("Revision", widget.NewLabel(buildRevision())),
		widget.NewFormItem("Source code", source),
	)
}

// parseScrollback is the number of history lines in text, 0 when it is not
// a number within the limits
func parseScrollback(text string) int {
	n, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || n < minHistoryLines || n > maxHistoryLines {
		return 0
	}
	return n
}

// generalPage has the program new tabs and panes run, the auto copy and the
// scrollback
func generalPage(s *settings) fyne.CanvasObject {
	prog := widget.NewEntry()
	prog.SetPlaceHolder(pty.DefaultProgram())
	prog.SetText(s.program)
	prog.Validator = func(cmd string) error {
		if strings.TrimSpace(cmd) == "" {
			return nil
		}
		if _, _, ok := pty.FindProgram(cmd); !ok {
			return errors.New("not found")
		}
		return nil
	}
	prog.OnChanged = func(cmd string) {
		s.program = strings.TrimSpace(cmd)
	}

	reset := widget.NewButton("Default", func() { prog.SetText("") })
	reset.Importance = widget.LowImportance

	hint := widget.NewLabel("New tabs and panes run it, the open ones keep theirs. Empty is the default, " +
		pty.DefaultProgram() + ". It may have arguments, e.g. \"bash --login\", put a path with spaces in quotes.")
	hint.Wrapping = fyne.TextWrapWord
	hint.Importance = widget.LowImportance

	tmuxHint := widget.NewLabel("Run \"tmux -CC\" in a pane: its windows open as tabs and its panes as panes.")
	tmuxHint.Wrapping = fyne.TextWrapWord
	tmuxHint.Importance = widget.LowImportance

	copyCheck := widget.NewCheck("Copy the selection when it is made", func(on bool) {
		s.autoCopy = on
	})
	copyCheck.SetChecked(s.autoCopy)

	scrollback := widget.NewEntry()
	scrollback.SetText(strconv.Itoa(s.scrollback))
	scrollback.Validator = func(text string) error {
		if parseScrollback(text) == 0 {
			return fmt.Errorf("%d to %d", minHistoryLines, maxHistoryLines)
		}
		return nil
	}
	scrollback.OnChanged = func(text string) {
		s.scrollback = parseScrollback(text)
	}
	scrollbackItem := widget.NewFormItem("Scrollback", scrollback)
	scrollbackItem.HintText = fmt.Sprintf("Lines kept above the screen in each pane, %d to %d. More lines use more memory.",
		minHistoryLines, maxHistoryLines)

	// The program with its hint under it, then the others, lined up as one
	// form
	forms := alignedForms(
		[]*widget.FormItem{widget.NewFormItem("Default program", container.NewBorder(nil, nil, nil, reset, prog))},
		[]*widget.FormItem{widget.NewFormItem("Auto copy", copyCheck), scrollbackItem},
	)
	page := container.NewVBox(forms[0], hint, forms[1], widget.NewSeparator(), tmuxHint)
	if runtime.GOOS == "windows" {
		page.Add(widget.NewSeparator())
		page.Add(conptyInfo())
	}
	return page
}

// conptyInfo tells which ConPTY is in use: the one built into Windows drops
// the sequence that starts tmux control mode, the newer conpty.dll passes it
func conptyInfo() fyne.CanvasObject {
	dll := pty.ConptyDLL()
	var note string
	switch {
	case dll == "":
		dll = "none"
		note = "ConPTY could not be loaded, no program can run."
	case strings.EqualFold(dll, "kernel32.dll"):
		dll = "kernel32.dll (built into Windows)"
		note = "It drops the start of tmux control mode, so \"tmux -CC\" does not work. " +
			"Put conpty.dll and OpenConsole.exe next to yaterm.exe and restart YaTerm to use the newer one."
	default:
		note = "The newer ConPTY, it passes tmux control mode through."
	}

	form := widget.NewForm(widget.NewFormItem("ConPTY", widget.NewLabel(dll)))
	hint := widget.NewLabel(note)
	hint.Wrapping = fyne.TextWrapWord
	hint.Importance = widget.LowImportance
	return container.NewVBox(form, hint)
}

// appearancePage has the terminal's settings (color scheme, font size, cursor
// shape) with a preview, then the notes' (the width of their cursor)
func appearancePage(s *settings) fyne.CanvasObject {
	preview := newSchemePreview()
	show := func() { preview.show(yatheme.Schemes[s.scheme], s.fontSize, s.cursorShape) }
	show()

	names := slices.Sorted(maps.Keys(yatheme.Schemes))
	scheme := widget.NewSelect(names, func(name string) {
		s.scheme = name
		show()
	})
	scheme.SetSelected(s.scheme)

	sizeLabel := widget.NewLabel("")
	size := widget.NewSlider(minFontSize, maxFontSize)
	size.Step = 1
	size.OnChanged = func(v float64) {
		s.fontSize = float32(v)
		sizeLabel.SetText(fmt.Sprintf("%.0f", v))
		show()
	}
	size.SetValue(float64(s.fontSize))

	var shapes []string
	for _, c := range yatheme.CursorShapes {
		shapes = append(shapes, cursorShapeNames[c])
	}
	noteCursors := []string{noteCursorThin, noteCursorMedium, noteCursorThick}

	// The note and Markdown pages are light, or take the terminal's theme
	pagesTheme := widget.NewCheck("Notes and Markdown pages use the terminal's theme", func(on bool) {
		s.pagesTheme = on
	})
	pagesTheme.SetChecked(s.pagesTheme)

	// The options of the two cursors line up, see padOptions
	padded := padOptions(shapes, noteCursors)

	cursor := widget.NewRadioGroup(padded(shapes), func(name string) {
		name = strings.TrimRight(name, " ")
		for c, n := range cursorShapeNames {
			if n == name {
				s.cursorShape = c
			}
		}
		show()
	})
	cursor.Horizontal = true
	cursor.Required = true
	cursor.SetSelected(padded([]string{cursorShapeNames[s.cursorShape]})[0])

	noteCursor := widget.NewRadioGroup(padded(noteCursors), func(name string) {
		s.noteCursor = strings.TrimRight(name, " ")
	})
	noteCursor.Horizontal = true
	noteCursor.Required = true
	noteCursor.SetSelected(padded([]string{s.noteCursor})[0])

	// The terminal's settings with their preview, then the notes', apart but
	// lined up as one form
	forms := alignedForms(
		[]*widget.FormItem{
			widget.NewFormItem("Color scheme", scheme),
			widget.NewFormItem("Font size", container.NewBorder(nil, nil, nil, sizeLabel, size)),
			widget.NewFormItem("Cursor shape", cursor),
		},
		[]*widget.FormItem{
			widget.NewFormItem("Note cursor", noteCursor),
			widget.NewFormItem("Page theme", pagesTheme),
		},
	)
	gap := canvas.NewRectangle(color.Transparent)
	gap.SetMinSize(fyne.NewSize(0, 2*theme.Padding()))
	notes := container.NewVBox(gap, widget.NewSeparator(), forms[1])

	return container.NewBorder(forms[0], notes, nil, nil, preview.box)
}

// padOptions pads the options of horizontal radio groups with spaces to the
// width of the widest of them all: a group gives each option the width of
// its widest one, so groups of the same number of options line up then. The
// result pads options, a selected one is trimmed of the spaces again.
func padOptions(groups ...[]string) func([]string) []string {
	size := theme.TextSize()
	width := func(s string) float32 { return fyne.MeasureText(s, size, fyne.TextStyle{}).Width }

	widest := float32(0)
	for _, g := range groups {
		for _, o := range g {
			widest = max(widest, width(o))
		}
	}
	pad := map[string]string{}
	for _, g := range groups {
		for _, o := range g {
			p := o
			for width(p) < widest {
				p += " "
			}
			pad[o] = p
		}
	}
	return func(opts []string) []string {
		out := make([]string, len(opts))
		for i, o := range opts {
			out[i] = pad[o]
		}
		return out
	}
}

// alignedForms makes a form of each group of items, their labels as wide as
// the widest of all, so their columns line up as the parts of one form. The
// labels are drawn as widget.Form draws them, bold and to the right, and so
// is a hint under its value.
func alignedForms(groups ...[]*widget.FormItem) []fyne.CanvasObject {
	label := func(text string) *widget.RichText {
		l := widget.NewRichTextWithText(text)
		seg := l.Segments[0].(*widget.TextSegment)
		seg.Style.Alignment = fyne.TextAlignTrailing
		seg.Style.TextStyle.Bold = true
		return l
	}

	width := float32(0)
	for _, items := range groups {
		for _, it := range items {
			width = max(width, label(it.Text).MinSize().Width)
		}
	}

	forms := make([]fyne.CanvasObject, len(groups))
	for i, items := range groups {
		form := container.New(layout.NewFormLayout())
		for _, it := range items {
			form.Add(container.New(minWidthLayout{width}, label(it.Text)))
			value := it.Widget
			if it.HintText != "" {
				// As widget.Form shows it: small and faint, under the value
				hint := widget.NewLabel(it.HintText)
				hint.SizeName = theme.SizeNameCaptionText
				hint.Importance = widget.LowImportance
				hint.Wrapping = fyne.TextWrapWord
				value = container.New(layout.NewCustomPaddedVBoxLayout(0), it.Widget, hint)
			}
			form.Add(value)
		}
		forms[i] = form
	}
	return forms
}

// minWidthLayout gives its object at least a width
type minWidthLayout struct {
	width float32
}

// MinSize is the object's, at least the width wide
func (m minWidthLayout) MinSize(objs []fyne.CanvasObject) fyne.Size {
	s := objs[0].MinSize()
	return fyne.NewSize(max(m.width, s.Width), s.Height)
}

// Layout gives the object all the room
func (m minWidthLayout) Layout(objs []fyne.CanvasObject, size fyne.Size) {
	objs[0].Move(fyne.NewPos(0, 0))
	objs[0].Resize(size)
}

// schemePreview shows a scheme as the app would look: the tab bar, and below
// some text in its colors on its background, and its 16 colors
type schemePreview struct {
	box    *fyne.Container
	window *canvas.Rectangle // the window's background, shows between the tab bar and the text as in the app
	tabs   *fyne.Container   // holds the tab bar, in a theme of the scheme
	bg     *canvas.Rectangle
	lines  []*canvas.Text
	colors [16]*canvas.Rectangle

	// The cursor after the prompt: cell sizes the place, cursor is drawn in it
	cell   *canvas.Rectangle
	cursor *canvas.Rectangle
}

func newSchemePreview() *schemePreview {
	p := &schemePreview{bg: canvas.NewRectangle(color.Black)}
	p.bg.BottomLeftCornerRadius, p.bg.BottomRightCornerRadius = 4, 4
	p.tabs = container.NewStack()
	p.window = canvas.NewRectangle(color.Black)
	p.window.CornerRadius = 4

	p.cell = canvas.NewRectangle(color.Transparent)
	p.cursor = canvas.NewRectangle(color.White)
	cursorCell := container.NewStack(p.cell, container.NewWithoutLayout(p.cursor))

	text := container.NewVBox()
	for i, t := range []string{"user@yaterm:~$ ls -la", "drwxr-xr-x  joe  joe  4096  src", "-rw-r--r--  joe  joe   210  README.md"} {
		line := canvas.NewText(t, color.White)
		line.TextStyle = fyne.TextStyle{Monospace: true}
		p.lines = append(p.lines, line)
		if i == 0 {
			// The prompt line ends with the cursor
			text.Add(container.NewHBox(line, cursorCell))
		} else {
			text.Add(line)
		}
	}

	normal, bright := container.NewHBox(), container.NewHBox()
	for i := range p.colors {
		r := canvas.NewRectangle(color.Black)
		r.SetMinSize(fyne.NewSize(28, 18))
		p.colors[i] = r
		if i < 8 {
			normal.Add(r)
		} else {
			bright.Add(r)
		}
	}

	content := container.NewVBox(text, layout.NewSpacer(), normal, bright)
	p.box = container.NewStack(p.window,
		container.NewBorder(p.tabs, nil, nil, nil, container.NewStack(p.bg, container.NewPadded(content))))
	return p
}

// tabBar is the tab bar of the app in th, made of its own widgets: a
// selected tab, another one, + and the settings button. They do nothing here.
func previewTabBar(th fyne.Theme) fyne.CanvasObject {
	bg := canvas.NewRectangle(th.Color(theme.ColorNameMenuBackground, fyne.CurrentApp().Settings().ThemeVariant()))
	bg.TopLeftCornerRadius, bg.TopRightCornerRadius = 4, 4

	add := widget.NewButtonWithIcon("", theme.ContentAddIcon(), nil)
	add.Importance = widget.LowImportance
	settings := widget.NewButtonWithIcon("", theme.SettingsIcon(), nil)
	settings.Importance = widget.LowImportance

	tabs := container.NewHBox(
		newTabButton("Tab 1", nil, true, nil, nil),
		newTabButton("Tab 2", nil, false, nil, nil),
		add,
	)
	return container.NewStack(bg, container.NewBorder(nil, nil, nil, settings, tabs))
}

// show draws scheme in the preview, with the text at size and the cursor in
// shape
func (p *schemePreview) show(scheme *yatheme.Scheme, size float32, shape yatheme.CursorShape) {
	if scheme == nil {
		return
	}

	// The tab bar is made again in the theme of the scheme. A new override:
	// it sets the theme before the widgets are drawn, they take their colors
	// then, a Refresh of the old one would draw them first.
	th := yatheme.NewYatermTheme()
	th.SetScheme(scheme.Name)
	p.tabs.Objects = []fyne.CanvasObject{container.NewThemeOverride(previewTabBar(th), th)}
	p.tabs.Refresh()

	p.window.FillColor = scheme.Colors[yatheme.ColorBackground]
	p.window.Refresh()
	p.bg.FillColor = scheme.Colors[yatheme.ColorBackground]
	p.bg.Refresh()
	for i, line := range p.lines {
		line.Color = scheme.Colors[yatheme.ColorForeground]
		if i == 0 {
			line.Color = scheme.ANSI[2] // the prompt in green, like many shells
		}
		line.TextSize = size
		line.Refresh()
	}
	for i, r := range p.colors {
		r.FillColor = scheme.ANSI[i]
		r.Refresh()
	}

	cell := fyne.MeasureText("M", size, fyne.TextStyle{Monospace: true})
	p.cell.SetMinSize(cell)
	pos, csize := fyne.NewPos(0, 0), cell
	switch shape {
	case yatheme.CursorBar:
		csize.Width = cursorThickness
	case yatheme.CursorUnderline:
		pos.Y = cell.Height - cursorThickness
		csize.Height = cursorThickness
	}
	p.cursor.Move(pos)
	p.cursor.Resize(csize)
	p.cursor.FillColor = scheme.Colors[yatheme.ColorCursor]
	p.cursor.Refresh()
	p.box.Refresh()
}

// shortcutsPage has YaTerm's own shortcuts, each can be changed, set to
// none or back to its default, and below them the keys that are built in
func shortcutsPage(s *settings, w fyne.Window) fyne.CanvasObject {
	note := widget.NewLabel("")
	note.Importance = widget.LowImportance
	note.Wrapping = fyne.TextWrapWord

	keyLabels := map[action]*widget.Label{}
	// A key is in the theme's success color (green) to stand out from the
	// action names, an action with none is grayed
	refresh := func() {
		for act, l := range keyLabels {
			if b := s.bindings[act]; b.none() {
				l.Importance = widget.LowImportance
				l.SetText("None")
			} else {
				l.Importance = widget.SuccessImportance
				l.SetText(b.String())
			}
		}
	}

	// set gives act the key, a key another action has moves over
	set := func(act action, b keyBinding) {
		note.SetText("")
		if !b.none() {
			for other, ob := range s.bindings {
				if other != act && ob == b {
					s.bindings[other] = keyBinding{}
					note.SetText(b.String() + " was the key of " + actionName(other) + ", which has none now.")
				}
			}
		}
		s.bindings[act] = b
		refresh()
	}

	actionsForm := widget.NewForm()
	for _, a := range actions {
		act := a.id
		key := widget.NewLabel("")
		key.TextStyle = fyne.TextStyle{Monospace: true}
		keyLabels[act] = key

		change := widget.NewButton("Change", func() {
			recordKey(w, a.name, func(b keyBinding) { set(act, b) })
		})
		clear := widget.NewButton("None", func() { set(act, keyBinding{}) })
		reset := widget.NewButton("Default", func() { set(act, defaultBindings[act]) })
		for _, b := range []*widget.Button{change, clear, reset} {
			b.Importance = widget.LowImportance
		}

		actionsForm.Append(a.name, container.NewBorder(nil, nil, nil, container.NewHBox(change, clear, reset), key))
	}
	refresh()

	// Right click and middle click swap what they do, the menu or a paste
	middleClick := widget.NewLabel("")
	rightClick := widget.NewSelect([]string{clickMenu, clickPaste}, func(v string) {
		s.rightPaste = v == clickPaste
		if s.rightPaste {
			middleClick.SetText(clickMenu)
		} else {
			middleClick.SetText(clickPaste)
		}
	})
	if s.rightPaste {
		rightClick.SetSelected(clickPaste)
	} else {
		rightClick.SetSelected(clickMenu)
	}
	mouseForm := widget.NewForm(
		widget.NewFormItem("Right click", rightClick),
		widget.NewFormItem("Middle click", middleClick),
	)

	builtIn := widget.NewForm()
	for _, k := range []struct{ action, keys string }{
		{"Copy", "Select with the mouse"},
		{"Select a word", "Double click"},
		{"Scroll back", "Mouse wheel"},
	} {
		builtIn.Append(k.action, widget.NewLabel(k.keys))
	}

	title := func(t string) fyne.CanvasObject {
		l := widget.NewLabel(t)
		l.TextStyle = fyne.TextStyle{Bold: true}
		return l
	}
	content := container.NewVBox(title("Actions"), actionsForm, note, widget.NewSeparator(),
		title("Mouse"), mouseForm, widget.NewSeparator(), title("Built in"), builtIn)
	return container.NewVScroll(content)
}

// actionName is the name the settings show for an action
func actionName(act action) string {
	for _, a := range actions {
		if a.id == act {
			return a.name
		}
	}
	return string(act)
}

// recordKey asks for the keys of a shortcut, done gets them. Esc cancels.
func recordKey(w fyne.Window, name string, done func(keyBinding)) {
	var d dialog.Dialog
	hint := widget.NewLabel("Press the keys for \"" + name + "\", or Esc to cancel.")
	problem := widget.NewLabel("")
	problem.Importance = widget.DangerImportance

	rec := newKeyRecorder()
	rec.onCancel = func() { d.Hide() }
	rec.onKey = func(b keyBinding) {
		if reason := unusableKey(b); reason != "" {
			problem.SetText(reason)
			return
		}
		d.Hide()
		done(b)
	}

	cancel := widget.NewButtonWithIcon("Cancel", theme.CancelIcon(), func() { d.Hide() })
	content := container.NewVBox(hint, rec, problem, container.NewHBox(layout.NewSpacer(), cancel))
	d = dialog.NewCustomWithoutButtons("Set shortcut", content, w)
	d.Show()
	w.Canvas().Focus(rec)
}

// unusableKey tells why a key can not be a shortcut, "" when it can: a key
// that types something, like a letter or Shift+letter, is needed for typing
func unusableKey(b keyBinding) string {
	if modifierOf(b.Key) != 0 {
		return ""
	}
	typing := b.Mods&(fyne.KeyModifierControl|fyne.KeyModifierAlt|fyne.KeyModifierSuper) == 0
	if typing && len([]rune(string(b.Key))) == 1 {
		return "A letter, number or sign needs Ctrl or Alt, it is needed for typing."
	}
	if typing && (b.Key == fyne.KeySpace || b.Key == fyne.KeyReturn || b.Key == fyne.KeyEnter || b.Key == fyne.KeyBackspace || b.Key == fyne.KeyTab) {
		return string(b.Key) + " needs Ctrl or Alt, it is needed for typing."
	}
	return ""
}

// applySettings keeps the settings and applies them to the theme and to every
// pane of every tab
func applySettings(s *settings, th *yatheme.YatermTheme) {
	a := fyne.CurrentApp()
	a.Preferences().SetString(prefScheme, s.scheme)
	a.Preferences().SetFloat(prefFontSize, float64(s.fontSize))
	a.Preferences().SetString(prefCursorShape, string(s.cursorShape))
	a.Preferences().SetString(prefProgram, s.program)
	program = s.program
	rightClick := "menu"
	if s.rightPaste {
		rightClick = "paste"
	}
	a.Preferences().SetString(prefRightClick, rightClick)
	rightClickPastes = s.rightPaste
	a.Preferences().SetBool(prefAutoCopy, s.autoCopy)
	autoCopy = s.autoCopy
	a.Preferences().SetString(prefNoteCursor, s.noteCursor)
	a.Preferences().SetBool(prefPagesTheme, s.pagesTheme)
	a.Preferences().SetInt(prefScrollback, s.scrollback)
	historyLines = s.scrollback
	// Every terminal keeps the new number of lines, the tmux panes too
	for _, tab := range tabControl.items {
		if root, ok := tab.Content.(*pane); ok {
			for _, p := range root.leaves() {
				p.screen.setHistoryLines(historyLines)
			}
		}
	}
	yatheme.SetPagesFollowApp(s.pagesTheme)
	note.SetCursorWidth(noteCursorWidth(s.noteCursor))
	// The notes and the editors of the Markdown pages
	for _, tab := range textTabs() {
		tab.Content.Refresh()
	}
	if s.bindings != nil {
		bindings = copyBindings(s.bindings)
		saveBindings(a, bindings)
		registerWindowShortcuts()
	}

	th.SetScheme(s.scheme)
	th.SetFontSize(s.fontSize)
	th.SetCursorShape(s.cursorShape)

	// Setting the theme again redraws everything in its new colors and size
	a.Settings().SetTheme(th)

	if tabControl == nil {
		return
	}
	for _, tab := range tabControl.items {
		if p, ok := tab.Content.(*pane); ok {
			p.applyTheme(th)
		}
	}
}
