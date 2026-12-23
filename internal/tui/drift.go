// Package tui renders interactive package, drift, and provider flows without
// executing mutations.
package tui

import (
	"context"
	"fmt"
	"image/color"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"frmnt/internal/model"
	"github.com/charmbracelet/x/ansi"
)

type Choice struct {
	ID        model.ID
	Reason    string
	CanRemove bool
	CanAdopt  bool
}

type Selection struct {
	Adopt     []model.ID
	Remove    []model.ID
	Cancelled bool
}

type mode uint8

const (
	adopt mode = iota + 1
	remove
)

type driftModeClickMsg struct{ m mode }
type driftRowClickMsg struct {
	id       model.ID
	action   mode
	selected mode
}

type Model struct {
	choices                    []Choice
	selection                  map[model.ID]mode
	mode                       mode
	cursor, scroll             int
	width, height              int
	query                      string
	searching, done, cancelled bool
	focused                    bool
}

func New(choices []Choice) *Model {
	clean := make([]Choice, len(choices))
	for i, c := range choices {
		c.Reason = sanitizeText(c.Reason)
		clean[i] = c
	}
	return &Model{
		choices:   clean,
		selection: make(map[model.ID]mode),
		mode:      adopt,
		width:     96,
		height:    24,
		focused:   true,
	}
}

func (m *Model) Init() tea.Cmd { return nil }

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.clampCursor()
	case tea.FocusMsg:
		m.focused = true
	case tea.BlurMsg:
		m.focused = false
	case tea.PasteMsg:
		if m.searching && !m.done {
			if text := sanitizeText(msg.Content); text != "" {
				m.query = sanitizeText(m.query + text)
				m.cursor = 0
				m.scroll = 0
			}
		}
	case tea.MouseWheelMsg:
		filtered := m.filtered()
		if len(filtered) > 0 {
			switch msg.Button {
			case tea.MouseWheelUp:
				if m.cursor > 0 {
					m.cursor--
				}
			case tea.MouseWheelDown:
				if m.cursor+1 < len(filtered) {
					m.cursor++
				}
			}
		}
	case driftModeClickMsg:
		if !m.done {
			m.mode = msg.m
		}
	case driftRowClickMsg:
		if !m.done && m.mode == msg.action && m.selection[msg.id] == msg.selected {
			for i, idx := range m.filtered() {
				if m.choices[idx].ID == msg.id {
					m.cursor = i
					m.toggle(m.choices[idx])
					break
				}
			}
		}
	case tea.KeyPressMsg:
		if m.key(msg.String()) {
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m *Model) key(key string) bool {
	if m.done {
		return true
	}
	if key == "ctrl+c" {
		m.cancelled = true
		m.done = true
		return true
	}
	if m.searching {
		switch key {
		case "esc", "enter":
			m.searching = false
		case "backspace":
			_, n := utf8.DecodeLastRuneInString(m.query)
			if n > 0 {
				m.query = m.query[:len(m.query)-n]
			}
			m.cursor = 0
			m.scroll = 0
		case "ctrl+u":
			m.query = ""
			m.cursor = 0
			m.scroll = 0
		case "space", " ":
			if utf8.RuneCountInString(m.query) < 512 {
				m.query += " "
			}
			m.cursor = 0
			m.scroll = 0
		default:
			if utf8.RuneCountInString(key) == 1 {
				r, _ := utf8.DecodeRuneInString(key)
				if unicode.IsPrint(r) && sanitizeText(key) != "" {
					m.query = sanitizeText(m.query + key)
					m.cursor = 0
					m.scroll = 0
				}
			}
		}
		return false
	}
	filtered := m.filtered()
	switch key {
	case "esc":
		m.cancelled = true
		m.done = true
		return true
	case "enter":
		m.done = true
		return true
	case "/":
		m.searching = true
	case "backspace":
		m.query = ""
		m.cursor = 0
		m.scroll = 0
	case "tab", "left", "right":
		if m.mode == adopt {
			m.mode = remove
		} else {
			m.mode = adopt
		}
	case "up", "k", "ctrl+p":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j", "ctrl+n":
		if m.cursor+1 < len(filtered) {
			m.cursor++
		}
	case "pgup":
		m.cursor = max(m.cursor-8, 0)
	case "pgdown":
		if len(filtered) > 0 {
			m.cursor = min(m.cursor+8, len(filtered)-1)
		}
	case "home":
		m.cursor = 0
	case "end":
		if len(filtered) > 0 {
			m.cursor = len(filtered) - 1
		}
	case "space", " ":
		if m.cursor < len(filtered) {
			m.toggle(m.choices[filtered[m.cursor]])
		}
	case "ctrl+a":
		for _, i := range filtered {
			c := m.choices[i]
			if m.allowed(c) {
				m.selection[c.ID] = m.mode
			}
		}
	case "ctrl+d":
		for _, i := range filtered {
			delete(m.selection, m.choices[i].ID)
		}
	}
	m.clampCursor()
	return false
}

func (m *Model) clampCursor() {
	n := len(m.filtered())
	if n == 0 {
		m.cursor = 0
		m.scroll = 0
		return
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
	if m.cursor >= n {
		m.cursor = n - 1
	}
}

func (m *Model) allowed(c Choice) bool {
	if m.mode == adopt {
		return c.CanAdopt
	}
	return c.CanRemove
}

func (m *Model) toggle(c Choice) {
	if !m.allowed(c) {
		return
	}
	if m.selection[c.ID] == m.mode {
		delete(m.selection, c.ID)
	} else {
		m.selection[c.ID] = m.mode
	}
}

func (m *Model) filtered() []int {
	var out []int
	for i, c := range m.choices {
		if fuzzy(m.query, string(c.ID.Kind)+" "+c.ID.Name+" "+c.Reason) {
			out = append(out, i)
		}
	}
	return out
}

func (m *Model) selectionCounts() (adoptCount, removeCount int) {
	for _, action := range m.selection {
		switch action {
		case adopt:
			adoptCount++
		case remove:
			removeCount++
		}
	}
	return adoptCount, removeCount
}

func (m *Model) Result() Selection {
	r := Selection{Cancelled: m.cancelled || !m.done}
	if r.Cancelled {
		return r
	}
	for _, c := range m.choices {
		switch m.selection[c.ID] {
		case adopt:
			r.Adopt = append(r.Adopt, c.ID)
		case remove:
			r.Remove = append(r.Remove, c.ID)
		}
	}
	return r
}

type driftModeHit struct {
	m          mode
	start, end int
}

type driftRowHit struct {
	choice       driftRowClickMsg
	xStart, xEnd int
	yStart, yEnd int
}

type driftRender struct {
	width   int
	lines   []string
	modeY   int
	modes   []driftModeHit
	rows    []driftRowHit
	searchX int
	searchY int
}

func (r driftRender) onMouse(msg tea.MouseMsg) tea.Cmd {
	click, ok := msg.(tea.MouseClickMsg)
	if !ok || click.Button != tea.MouseLeft || click.X < 0 || click.X >= r.width {
		return nil
	}
	if click.Y == r.modeY {
		for _, h := range r.modes {
			if click.X >= h.start && click.X < h.end {
				chosen := h.m
				return func() tea.Msg { return driftModeClickMsg{m: chosen} }
			}
		}
	}
	for _, h := range r.rows {
		if click.Y >= h.yStart && click.Y < h.yEnd && click.X >= h.xStart && click.X < h.xEnd {
			choice := h.choice
			return func() tea.Msg { return choice }
		}
	}
	return nil
}

func (m *Model) renderDriftRow(c Choice, selected bool, width int) string {
	var bg color.Color
	if selected {
		bg = colorRowActive
	}
	mk := func(fg color.Color) lipgloss.Style {
		st := lipgloss.NewStyle().Foreground(fg)
		if bg != nil {
			st = st.Background(bg)
		}
		return st
	}
	bar := mk(colorFaint).Render(" ")
	if selected {
		bar = mk(colorPink).Bold(true).Render("▎")
	}
	sp := mk(colorText).Render(" ")

	mark := mk(colorMuted).Render("○")
	switch m.selection[c.ID] {
	case adopt:
		mark = mk(colorMint).Bold(true).Render("+")
	case remove:
		mark = mk(colorCoral).Bold(true).Render("−")
	}

	allowed := m.allowed(c)
	nameBase := mk(colorText)
	if !allowed {
		nameBase = mk(colorMuted)
	} else if selected {
		nameBase = mk(colorPinkBlush).Bold(true)
	}
	nameMatch := mk(colorPink).Bold(true).Underline(true)
	name := highlightFuzzy(m.query, sanitizeText(c.ID.Name), nameBase, nameMatch)

	left := bar + sp + mark + sp + kindBadge(c.ID.Kind, bg) + sp + sp + name

	var right string
	switch {
	case m.selection[c.ID] == adopt:
		right = renderPill("+ adopt", colorMint, colorMintBg, true)
	case m.selection[c.ID] == remove:
		right = renderPill("− remove", colorCoral, colorCoralBg, true)
	case !allowed:
		right = renderPill("protected", colorAmber, colorAmberBg, false)
	}
	return spreadRowBg(left, right, width, bg)
}

func (m *Model) renderDriftInspector(filtered []int, width, height int) []string {
	innerW := max(width-4, 4)
	bodyH := max(height-2, 1)
	var body []string
	if len(filtered) == 0 || m.cursor < 0 || m.cursor >= len(filtered) {
		body = append(body, lipgloss.NewStyle().Foreground(colorMuted).Italic(true).Render("No drift package selected"))
	} else {
		c := m.choices[filtered[m.cursor]]
		body = append(body, lipgloss.NewStyle().Bold(true).Foreground(colorPinkBlush).Render(clipWidth(sanitizeText(c.ID.Name), innerW, "…")))
		_, kfg := kindMeta(c.ID.Kind)
		var pills []string
		pills = append(pills, renderPill(kindFullLabel(c.ID.Kind), kfg, colorPillBg, false))
		switch m.selection[c.ID] {
		case adopt:
			pills = append(pills, renderPill("staged: adopt", colorMint, colorMintBg, true))
		case remove:
			pills = append(pills, renderPill("staged: remove", colorCoral, colorCoralBg, true))
		default:
			pills = append(pills, renderPill("undecided", colorMuted, colorPillBg, false))
		}
		body = append(body, clipWidth(strings.Join(pills, " "), innerW, "…"))

		if bodyH >= 5 {
			body = append(body, lipgloss.NewStyle().Foreground(colorBorderMuted).Render(strings.Repeat("─", innerW)))
		}
		if c.Reason != "" {
			body = append(body, lipgloss.NewStyle().Foreground(colorMuted).Render("Drift reason"))
			for _, ln := range wrapWords(c.Reason, innerW, max(bodyH-len(body)-3, 1)) {
				body = append(body, lipgloss.NewStyle().Foreground(colorText).Render(ln))
			}
		} else {
			body = append(body, lipgloss.NewStyle().Foreground(colorFaint).Italic(true).Render("Unmanaged package outside Brewfile"))
		}
		if len(body)+2 <= bodyH {
			body = append(body, "")
			adoptFlag := lipgloss.NewStyle().Foreground(colorMint).Render("● allowed")
			if !c.CanAdopt {
				adoptFlag = lipgloss.NewStyle().Foreground(colorAmber).Render("▲ protected")
			}
			remFlag := lipgloss.NewStyle().Foreground(colorCoral).Render("● eligible")
			if !c.CanRemove {
				remFlag = lipgloss.NewStyle().Foreground(colorAmber).Render("▲ protected")
			}
			body = append(body, clipWidth(lipgloss.NewStyle().Foreground(colorMuted).Render("Adopt   ")+adoptFlag, innerW, "…"))
			if len(body) < bodyH {
				body = append(body, clipWidth(lipgloss.NewStyle().Foreground(colorMuted).Render("Remove  ")+remFlag, innerW, "…"))
			}
		}
	}
	return renderPanel(panelSpec{
		title:       "Drift Details",
		body:        body,
		width:       width,
		height:      height,
		borderColor: colorBorder,
		titleColor:  colorPinkSoft,
		padX:        1,
	})
}

func (m *Model) renderDrift() driftRender {
	width := max(m.width, 1)
	height := max(m.height, 1)
	render := driftRender{width: width, modeY: -1, searchY: -1, searchX: -1}
	adoptCount, removeCount := m.selectionCounts()
	filtered := m.filtered()

	var lines []string

	// Header
	left := " " + renderBrandMark(m.focused)
	if width >= 44 {
		left += lipgloss.NewStyle().Foreground(colorFaint).Render("  ·  ") +
			lipgloss.NewStyle().Foreground(colorSubtext).Render("drift review")
	}
	var badges []string
	if adoptCount > 0 {
		badges = append(badges, renderPill(fmt.Sprintf("+%d adopt", adoptCount), colorMint, colorMintBg, true))
	}
	if removeCount > 0 {
		badges = append(badges, renderPill(fmt.Sprintf("−%d remove", removeCount), colorCoral, colorCoralBg, true))
	}
	right := strings.Join(badges, " ")
	if right != "" {
		right += " "
	}
	lines = append(lines, spreadStyled(left, right, width))
	if height <= 1 {
		lines[0] = clipWidth(lines[0], width, "…")
		render.lines = lines
		return render
	}

	// Mode switcher & filter bar
	adoptLabel := "+ Import to Brewfile"
	removeLabel := "− Uninstall eligible"
	if width < 68 {
		adoptLabel = "+ Adopt"
		removeLabel = "− Remove"
	}
	var adoptPill, removePill string
	if m.mode == adopt {
		adoptPill = renderPill(adoptLabel, colorInk, colorPink, true)
		removePill = renderPill(removeLabel, colorSubtext, colorPillBg, false)
	} else {
		adoptPill = renderPill(adoptLabel, colorSubtext, colorPillBg, false)
		removePill = renderPill(removeLabel, colorInk, colorCoral, true)
	}

	if width >= 56 && height >= 12 {
		// Framed mode + filter strip
		innerW := width - 4
		modeSeg := adoptPill + " " + removePill
		aW := ansi.StringWidth(adoptPill)
		rW := ansi.StringWidth(removePill)
		render.modeY = len(lines) + 1
		render.modes = []driftModeHit{
			{m: adopt, start: 2, end: 2 + aW},
			{m: remove, start: 2 + aW + 1, end: 2 + aW + 1 + rW},
		}

		// Right-side search input
		searchAvail := max(innerW-ansi.StringWidth(modeSeg)-2, 10)
		var filterStr string
		if m.searching {
			q := clipTail(m.query, max(searchAvail-4, 1))
			icon := lipgloss.NewStyle().Bold(true).Foreground(colorPink).Background(colorPanelRaised).Render("⌕ ")
			txt := lipgloss.NewStyle().Bold(true).Foreground(colorText).Background(colorPanelRaised).Render(q)
			filterStr = icon + txt
			render.searchY = len(lines) + 1
			rightStart := 2 + max(innerW-ansi.StringWidth(filterStr), 0)
			render.searchX = min(rightStart+ansi.StringWidth(filterStr), width-2)
		} else if m.query != "" {
			q := clipTail(m.query, max(searchAvail-4, 1))
			filterStr = lipgloss.NewStyle().Foreground(colorPinkSoft).Background(colorPanelRaised).Render("⌕ " + q)
		} else if searchAvail >= 12 {
			filterStr = lipgloss.NewStyle().Foreground(colorFaint).Background(colorPanelRaised).Render("/ to filter")
		}
		barBody := spreadRowBg(modeSeg, filterStr, innerW, colorPanelRaised)
		border := colorBorder
		if m.searching || m.focused {
			border = colorPinkBorder
		}
		lines = append(lines, renderPanel(panelSpec{
			body:        []string{barBody},
			width:       width,
			height:      3,
			borderColor: border,
			bg:          colorPanelRaised,
			padX:        1,
		})...)

		// Main body (split on wide >= 92, single panel on 56..91)
		footer := m.renderDriftFooter(width, len(filtered))
		bodyH := max(height-len(lines)-1, 5)
		split := width >= 92 && height >= 14

		leftW := width
		rightW := 0
		if split {
			rightW = max(min((width*36)/100, 44), 30)
			leftW = max(width-rightW-1, 32)
		}
		listBodyH := max(bodyH-2, 1)
		listContentW := max(leftW-4-2, 10)
		listStartY := len(lines) + 1

		// Reserve the bottom line inside the panel for focused reason on medium
		// (non-split) layouts BEFORE computing scroll, scrollbar, and hitboxes.
		focusedReason := ""
		if !split && len(filtered) > 0 && m.cursor >= 0 && m.cursor < len(filtered) && listBodyH >= 3 {
			focusedReason = m.choices[filtered[m.cursor]].Reason
		}
		rowSlots := listBodyH
		if focusedReason != "" {
			rowSlots = listBodyH - 1
		}

		start := scrollWindow(m.cursor, m.scroll, len(filtered), rowSlots)
		m.scroll = start

		rail := renderScrollbar(len(filtered), rowSlots, start, rowSlots)
		var listBody []string
		if len(filtered) == 0 {
			listBody = append(listBody, "")
			listBody = append(listBody, "  "+lipgloss.NewStyle().Foreground(colorAmber).Render("◈ No matching drift packages"))
		} else {
			end := min(start+rowSlots, len(filtered))
			for i := start; i < end; i++ {
				c := m.choices[filtered[i]]
				row := m.renderDriftRow(c, i == m.cursor, listContentW)
				listBody = append(listBody, padRight(row, listContentW)+" "+rail[i-start])
				rowY := listStartY + (i - start)
				render.rows = append(render.rows, driftRowHit{
					choice: driftRowClickMsg{
						id:       c.ID,
						action:   m.mode,
						selected: m.selection[c.ID],
					},
					xStart: 1,
					xEnd:   max(leftW-4, 2),
					yStart: rowY,
					yEnd:   rowY + 1,
				})
			}
		}

		if focusedReason != "" {
			for len(listBody) < rowSlots {
				listBody = append(listBody, "")
			}
			rLine := lipgloss.NewStyle().Foreground(colorPinkSoft).Render("↳ ") +
				lipgloss.NewStyle().Foreground(colorSubtext).Render(focusedReason)
			listBody = append(listBody, clipWidth(rLine, listContentW+2, "…"))
		}

		rightTitle := lipgloss.NewStyle().Foreground(colorMuted).Render(fmt.Sprintf("%d shown", len(filtered)))
		if len(filtered) > 0 {
			rightTitle = lipgloss.NewStyle().Foreground(colorMuted).Render(fmt.Sprintf("%d/%d", m.cursor+1, len(filtered)))
		}
		leftPanel := renderPanel(panelSpec{
			title:       "Unmanaged Drift",
			rightTitle:  rightTitle,
			body:        listBody,
			width:       leftW,
			height:      bodyH,
			borderColor: colorBorder,
			titleColor:  colorPinkSoft,
			padX:        1,
		})
		if split {
			insp := m.renderDriftInspector(filtered, rightW, bodyH)
			lines = append(lines, joinColumns(leftPanel, leftW, " ", insp, rightW)...)
		} else {
			lines = append(lines, leftPanel...)
		}
		lines = append(lines, footer)
	} else {
		// Compact narrow/short layout
		render.modeY = len(lines)
		aW := ansi.StringWidth(adoptPill)
		rW := ansi.StringWidth(removePill)
		render.modes = []driftModeHit{
			{m: adopt, start: 1, end: min(1+aW, width)},
			{m: remove, start: 1 + aW + 1, end: min(1+aW+1+rW, width)},
		}
		lines = append(lines, " "+adoptPill+" "+removePill)
		if (m.searching || m.query != "") && height >= len(lines)+2 {
			q := clipTail(m.query, max(width-4, 1))
			render.searchY = len(lines)
			render.searchX = min(3+ansi.StringWidth(q), max(width-1, 0))
			lines = append(lines, " "+lipgloss.NewStyle().Foreground(colorPink).Render("⌕ ")+lipgloss.NewStyle().Foreground(colorText).Render(q))
		}
		var footerLines []string
		if len(filtered) > 0 && m.cursor >= 0 && m.cursor < len(filtered) {
			if reason := m.choices[filtered[m.cursor]].Reason; reason != "" && height >= len(lines)+3 {
				footerLines = append(footerLines, " "+lipgloss.NewStyle().Foreground(colorPinkSoft).Render("↳ ")+lipgloss.NewStyle().Foreground(colorSubtext).Render(reason))
			}
		}
		if height >= len(lines)+len(footerLines)+1 {
			footerLines = append(footerLines, m.renderDriftFooter(width, len(filtered)))
		}
		avail := height - len(lines) - len(footerLines)
		if avail > 0 {
			start := scrollWindow(m.cursor, m.scroll, len(filtered), avail)
			m.scroll = start
			end := min(start+avail, len(filtered))
			if len(filtered) == 0 {
				lines = append(lines, " "+lipgloss.NewStyle().Foreground(colorAmber).Render("No matching packages"))
			} else {
				for i := start; i < end; i++ {
					c := m.choices[filtered[i]]
					rowY := len(lines)
					lines = append(lines, m.renderDriftRow(c, i == m.cursor, width))
					render.rows = append(render.rows, driftRowHit{
						choice: driftRowClickMsg{
							id:       c.ID,
							action:   m.mode,
							selected: m.selection[c.ID],
						},
						xStart: 0,
						xEnd:   width,
						yStart: rowY,
						yEnd:   rowY + 1,
					})
				}
			}
		}
		lines = append(lines, footerLines...)
		if len(lines) > height {
			lines = lines[:height]
		}
	}

	for i, ln := range lines {
		lines[i] = clipWidth(ln, width, "…")
	}
	render.lines = lines
	return render
}

func (m *Model) renderDriftFooter(width, shown int) string {
	right := lipgloss.NewStyle().Foreground(colorMuted).Render(fmt.Sprintf("%d selected · %d shown ", len(m.selection), shown))
	avail := max(width-ansi.StringWidth(right)-3, 10)
	sep := lipgloss.NewStyle().Foreground(colorFaint).Render(" · ")

	var candidates [][]string
	if m.searching {
		candidates = [][]string{
			{renderKeyHint("type", "filter"), renderKeyHint("↵", "done"), renderKeyHint("Ctrl+U", "clear")},
			{renderKeyHint("↵", "done"), renderKeyHint("Esc", "exit")},
		}
	} else {
		candidates = [][]string{
			{renderKeyHint("Space", "select"), renderKeyHint("Tab", "action"), renderKeyHint("/", "filter"), renderKeyHint("Ctrl+A", "all"), renderKeyHint("Ctrl+D", "clear"), renderKeyHint("↵", "submit"), renderKeyHint("Esc", "cancel")},
			{renderKeyHint("Space", "select"), renderKeyHint("Tab", "action"), renderKeyHint("/", "filter"), renderKeyHint("↵", "submit"), renderKeyHint("Esc", "cancel")},
			{renderKeyHint("Space", "sel"), renderKeyHint("Tab", "mode"), renderKeyHint("↵", "ok"), renderKeyHint("Esc", "cancel")},
		}
	}
	left := " " + strings.Join(candidates[len(candidates)-1], sep)
	for _, set := range candidates {
		line := " " + strings.Join(set, sep)
		if ansi.StringWidth(line) <= avail {
			left = line
			break
		}
	}
	return spreadStyled(left, right, width)
}

func (m *Model) View() tea.View {
	if m.done {
		return tea.NewView("")
	}
	render := m.renderDrift()
	v := tea.NewView(strings.Join(render.lines, "\n"))
	v.AltScreen = true
	v.BackgroundColor = colorCanvas
	v.ForegroundColor = colorText
	v.WindowTitle = "frmnt · drift review"
	v.ReportFocus = true
	v.MouseMode = tea.MouseModeCellMotion
	v.OnMouse = render.onMouse
	if m.searching && render.searchY >= 0 && render.searchX >= 0 {
		v.Cursor = &tea.Cursor{
			Position: tea.Position{X: render.searchX, Y: render.searchY},
			Color:    colorPink,
			Shape:    tea.CursorBar,
			Blink:    true,
		}
	}
	return v
}

// Select presents one terminal-only drift review session. It returns an
// immutable selection to the caller; the TUI does not write files or run
// package commands.
func Select(ctx context.Context, choices []Choice, in io.Reader, out io.Writer) (Selection, error) {
	m := New(choices)
	program := tea.NewProgram(m, tea.WithContext(ctx), tea.WithInput(in), tea.WithOutput(out))
	final, err := program.Run()
	if err != nil {
		return Selection{Cancelled: true}, err
	}
	result, ok := final.(*Model)
	if !ok {
		return Selection{Cancelled: true}, fmt.Errorf("unexpected drift review result")
	}
	return result.Result(), nil
}
