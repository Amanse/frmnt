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

// ProviderChoice is one candidate formula or release option presented by the
// single-select picker.
type ProviderChoice struct {
	ID        model.ID
	Installed bool
}

// ProviderSelection is the immutable result of one provider chooser session.
type ProviderSelection struct {
	ID        model.ID
	Cancelled bool
}

type providerRowClickMsg struct{ id model.ID }

// ProviderModel is a Spotlight-style single-select palette picker. Typing
// filters candidates directly with live pink match highlighting; navigation
// and selection never execute anything.
type ProviderModel struct {
	command         string
	choices         []ProviderChoice
	cursor, scroll  int
	width, height   int
	query           string
	selected        model.ID
	hasSelection    bool
	focused         bool
	done, cancelled bool
}

func NewProvider(command string, choices []ProviderChoice) *ProviderModel {
	return &ProviderModel{
		command: sanitizeText(command),
		choices: append([]ProviderChoice(nil), choices...),
		width:   84,
		height:  22,
		focused: true,
	}
}

func (m *ProviderModel) Init() tea.Cmd { return nil }

func (m *ProviderModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.clampCursor()
	case tea.FocusMsg:
		m.focused = true
	case tea.BlurMsg:
		m.focused = false
	case tea.PasteMsg:
		if !m.done {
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
	case providerRowClickMsg:
		if !m.done {
			for _, idx := range m.filtered() {
				if m.choices[idx].ID == msg.id {
					m.selected = msg.id
					m.hasSelection = true
					m.done = true
					return m, tea.Quit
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

func (m *ProviderModel) key(key string) bool {
	if m.done {
		return true
	}
	switch key {
	case "ctrl+c", "esc":
		m.cancelled = true
		m.done = true
		return true
	case "enter":
		filtered := m.filtered()
		if m.cursor >= 0 && m.cursor < len(filtered) {
			m.selected = m.choices[filtered[m.cursor]].ID
			m.hasSelection = true
			m.done = true
			return true
		}
		return false
	case "up", "ctrl+p":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "ctrl+n":
		if m.cursor+1 < len(m.filtered()) {
			m.cursor++
		}
	case "pgup":
		m.cursor = max(m.cursor-6, 0)
	case "pgdown":
		if n := len(m.filtered()); n > 0 {
			m.cursor = min(m.cursor+6, n-1)
		}
	case "home":
		m.cursor = 0
	case "end":
		if n := len(m.filtered()); n > 0 {
			m.cursor = n - 1
		}
	case "backspace":
		_, n := utf8.DecodeLastRuneInString(m.query)
		if n > 0 {
			m.query = m.query[:len(m.query)-n]
			m.cursor = 0
			m.scroll = 0
		}
	case "ctrl+u":
		m.query = ""
		m.cursor = 0
		m.scroll = 0
	case "space", " ":
		if utf8.RuneCountInString(m.query) < 512 {
			m.query += " "
			m.cursor = 0
			m.scroll = 0
		}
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
	m.clampCursor()
	return false
}

func (m *ProviderModel) clampCursor() {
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

func (m *ProviderModel) filtered() []int {
	var out []int
	for i, c := range m.choices {
		label := string(c.ID.Kind) + " " + c.ID.Name
		if fuzzy(m.query, label) {
			out = append(out, i)
		}
	}
	return out
}

func (m *ProviderModel) Result() ProviderSelection {
	if m.cancelled || !m.done || !m.hasSelection {
		return ProviderSelection{Cancelled: true}
	}
	return ProviderSelection{ID: m.selected}
}

type providerRowHit struct {
	id           model.ID
	xStart, xEnd int
	yStart, yEnd int
}

type providerRender struct {
	width   int
	lines   []string
	searchX int
	searchY int
	rows    []providerRowHit
}

func (r providerRender) onMouse(msg tea.MouseMsg) tea.Cmd {
	click, ok := msg.(tea.MouseClickMsg)
	if !ok || click.Button != tea.MouseLeft || click.X < 0 || click.X >= r.width {
		return nil
	}
	for _, h := range r.rows {
		if click.Y >= h.yStart && click.Y < h.yEnd && click.X >= h.xStart && click.X < h.xEnd {
			id := h.id
			return func() tea.Msg { return providerRowClickMsg{id: id} }
		}
	}
	return nil
}

func (m *ProviderModel) renderProviderRow(c ProviderChoice, selected bool, width int) string {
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

	dot := mk(colorAmber).Render("○")
	if c.Installed {
		dot = mk(colorMint).Render("●")
	} else if c.ID.Kind == "github" {
		dot = mk(colorPinkSoft).Render("◇")
	}

	nameBase := mk(colorText)
	if selected {
		nameBase = mk(colorPinkBlush).Bold(true)
	}
	nameMatch := mk(colorPink).Bold(true).Underline(true)
	name := highlightFuzzy(m.query, sanitizeText(c.ID.Name), nameBase, nameMatch)

	left := bar + sp + dot + sp + kindBadge(c.ID.Kind, bg) + sp + sp + name

	var right string
	if width >= 34 {
		switch {
		case c.Installed:
			right = renderPill("installed", colorTeal, colorMintBg, false)
		case c.ID.Kind == "github":
			right = mk(colorMuted).Render("release")
		default:
			right = mk(colorAmber).Render("not installed")
		}
	}
	return spreadRowBg(left, right, width, bg)
}

func (m *ProviderModel) renderProvider() providerRender {
	width := max(m.width, 1)
	height := max(m.height, 1)
	filtered := m.filtered()
	render := providerRender{width: width, searchX: -1, searchY: -1}

	framed := width >= 48 && height >= 12
	cardW := width
	if framed {
		cardW = min(width-4, 72)
	}
	innerW := cardW
	if framed {
		innerW = cardW - 4
	}

	// Build card body lines
	var body []string
	// Title line
	heading := renderBrandMark(m.focused) + "  " + lipgloss.NewStyle().Bold(true).Foreground(colorPinkSoft).Render(m.command)
	countBadge := lipgloss.NewStyle().Foreground(colorMuted).Render(fmt.Sprintf("%d/%d", len(filtered), len(m.choices)))
	body = append(body, spreadStyled(heading, countBadge, innerW))
	if !framed && height <= 1 {
		render.lines = []string{clipWidth(body[0], width, "…")}
		return render
	}

	// Recessed search line
	searchIcon := lipgloss.NewStyle().Bold(true).Foreground(colorPink).Background(colorPanelRaised).Render(" ⌕ ")
	var searchBody string
	var cursorOffset int
	if m.query == "" {
		ph := clipWidth("Type to filter candidates…", max(innerW-5, 1), "…")
		searchBody = searchIcon + lipgloss.NewStyle().Foreground(colorFaint).Background(colorPanelRaised).Italic(true).Render(ph)
		cursorOffset = ansi.StringWidth(searchIcon)
	} else {
		q := clipTail(m.query, max(innerW-5, 1))
		searchBody = searchIcon + lipgloss.NewStyle().Bold(true).Foreground(colorText).Background(colorPanelRaised).Render(q)
		cursorOffset = ansi.StringWidth(searchIcon) + ansi.StringWidth(q)
	}
	searchBodyIdx := len(body)
	body = append(body, fillRow(searchBody, innerW, colorPanelRaised))
	if !framed && height <= 2 {
		out := make([]string, len(body))
		for i, ln := range body {
			out[i] = clipWidth(ln, width, "…")
		}
		render.lines = out
		render.searchX = min(cursorOffset, max(width-1, 0))
		render.searchY = searchBodyIdx
		return render
	}
	if framed {
		body = append(body, lipgloss.NewStyle().Foreground(colorBorderMuted).Render(strings.Repeat("─", innerW)))
	}

	// Candidate list
	maxListH := height - len(body) - 1
	if framed {
		maxListH = min(height-len(body)-5, max(len(m.choices), 3))
		maxListH = max(min(maxListH, 12), 1)
	}
	listH := max(maxListH, 0)

	start := scrollWindow(m.cursor, m.scroll, len(filtered), max(listH, 1))
	m.scroll = start

	listBodyIdx := len(body)
	rowW := max(innerW-2, 4)
	if listH > 0 {
		if len(filtered) == 0 {
			body = append(body, " "+lipgloss.NewStyle().Foreground(colorAmber).Render("◈ No matching provider"))
		} else {
			end := min(start+listH, len(filtered))
			rail := renderScrollbar(len(filtered), max(end-start, 1), start, max(end-start, 1))
			for i := start; i < end; i++ {
				c := m.choices[filtered[i]]
				row := m.renderProviderRow(c, i == m.cursor, rowW)
				body = append(body, padRight(row, rowW)+" "+rail[i-start])
			}
		}
	}

	if framed {
		body = append(body, lipgloss.NewStyle().Foreground(colorBorderMuted).Render(strings.Repeat("─", innerW)))
	}
	if framed || len(body) < height {
		footer := renderKeyHint("↑↓", "move") + "  " + renderKeyHint("↵", "select") + "  " + renderKeyHint("Esc", "cancel")
		body = append(body, clipWidth(footer, innerW, "…"))
	}

	if framed {
		border := colorPinkBorder
		if !m.focused {
			border = colorBorder
		}
		card := renderPanel(panelSpec{
			title:       "Select Provider",
			body:        body,
			width:       cardW,
			height:      len(body) + 2,
			borderColor: border,
			titleColor:  colorPink,
			padX:        1,
		})
		out, offX, offY := centerLines(card, cardW, width, height)
		render.lines = out
		render.searchX = min(offX+2+cursorOffset, width-1)
		render.searchY = offY + 1 + searchBodyIdx
		if len(filtered) > 0 && listH > 0 {
			end := min(start+listH, len(filtered))
			for i := start; i < end; i++ {
				rowY := offY + 1 + listBodyIdx + (i - start)
				render.rows = append(render.rows, providerRowHit{
					id:     m.choices[filtered[i]].ID,
					xStart: offX + 1,
					xEnd:   max(offX+cardW-4, offX+2),
					yStart: rowY,
					yEnd:   rowY + 1,
				})
			}
		}
		return render
	}

	// Narrow/compact fallback
	if len(body) > height {
		body = body[:height]
	}
	out := make([]string, len(body))
	for i, ln := range body {
		out[i] = clipWidth(ln, width, "…")
	}
	render.lines = out
	render.searchX = min(cursorOffset, max(width-1, 0))
	render.searchY = searchBodyIdx
	if len(filtered) > 0 && listH > 0 {
		end := min(start+listH, len(filtered))
		for i := start; i < end; i++ {
			rowY := listBodyIdx + (i - start)
			if rowY >= len(out) {
				break
			}
			render.rows = append(render.rows, providerRowHit{
				id:     m.choices[filtered[i]].ID,
				xStart: 0,
				xEnd:   max(width-2, 1),
				yStart: rowY,
				yEnd:   rowY + 1,
			})
		}
	}
	return render
}

func (m *ProviderModel) View() tea.View {
	if m.done {
		return tea.NewView("")
	}
	render := m.renderProvider()
	v := tea.NewView(strings.Join(render.lines, "\n"))
	v.AltScreen = true
	v.BackgroundColor = colorCanvas
	v.ForegroundColor = colorText
	v.WindowTitle = "frmnt · select " + m.command
	v.ReportFocus = true
	v.MouseMode = tea.MouseModeCellMotion
	v.OnMouse = render.onMouse
	if render.searchY >= 0 && render.searchX >= 0 {
		v.Cursor = &tea.Cursor{
			Position: tea.Position{X: render.searchX, Y: render.searchY},
			Color:    colorPink,
			Shape:    tea.CursorBar,
			Blink:    true,
		}
	}
	return v
}

// SelectProvider presents one terminal-only provider selection session. It
// returns an immutable choice; no install, lease or manifest edit occurs here.
func SelectProvider(ctx context.Context, command string, choices []ProviderChoice, in io.Reader, out io.Writer) (ProviderSelection, error) {
	m := NewProvider(command, choices)
	program := tea.NewProgram(m, tea.WithContext(ctx), tea.WithInput(in), tea.WithOutput(out))
	final, err := program.Run()
	if err != nil {
		return ProviderSelection{Cancelled: true}, err
	}
	result, ok := final.(*ProviderModel)
	if !ok {
		return ProviderSelection{Cancelled: true}, fmt.Errorf("unexpected provider selection result")
	}
	return result.Result(), nil
}
