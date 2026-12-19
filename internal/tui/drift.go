// Package tui renders interactive drift decisions without executing mutations.
package tui

import (
	"context"
	"fmt"
	"io"
	"strings"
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

type Model struct {
	choices                    []Choice
	selection                  map[model.ID]mode
	mode                       mode
	cursor, width, height      int
	query                      string
	searching, done, cancelled bool
}

func New(choices []Choice) *Model {
	return &Model{choices: append([]Choice(nil), choices...), selection: make(map[model.ID]mode), mode: adopt, width: 80, height: 20}
}
func (m *Model) Init() tea.Cmd { return nil }
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tea.KeyPressMsg:
		if m.key(msg.String()) {
			return m, tea.Quit
		}
	}
	return m, nil
}
func (m *Model) key(key string) bool {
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
		case "space", " ":
			m.query += " "
			m.cursor = 0
		default:
			if utf8.RuneCountInString(key) == 1 {
				m.query += key
				m.cursor = 0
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
	case "tab":
		if m.mode == adopt {
			m.mode = remove
		} else {
			m.mode = adopt
		}
	case "up", "k":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "j":
		if m.cursor+1 < len(filtered) {
			m.cursor++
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
	return false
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
func fuzzy(query, value string) bool {
	q := []rune(strings.ToLower(query))
	if len(q) == 0 {
		return true
	}
	i := 0
	for _, r := range strings.ToLower(value) {
		if r == q[i] {
			i++
			if i == len(q) {
				return true
			}
		}
	}
	return false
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

func (m *Model) View() tea.View {
	if m.done {
		return tea.NewView("")
	}
	title := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#65D6AD"))
	dim := lipgloss.NewStyle().Faint(true)
	focus := lipgloss.NewStyle().Bold(true)
	warning := lipgloss.NewStyle().Foreground(lipgloss.Color("#E5B567"))
	var b strings.Builder
	fmt.Fprintln(&b, title.Render("Review package drift"))
	label := "Import into Brewfile"
	if m.mode == remove {
		label = "Uninstall eligible packages"
	}
	fmt.Fprintln(&b, "Action", focus.Render(label), "  ", dim.Render("Tab switches action"))
	query := m.query
	if query == "" {
		query = "all packages"
	}
	if m.searching {
		query = m.query + "▏"
	}
	fmt.Fprintln(&b, "Search", query)
	filtered := m.filtered()
	rows := m.height - 8
	if rows < 1 {
		rows = 1
	}
	start := m.cursor - rows + 1
	if start < 0 {
		start = 0
	}
	end := start + rows
	if end > len(filtered) {
		end = len(filtered)
	}
	for i := start; i < end; i++ {
		c := m.choices[filtered[i]]
		p := "  "
		if m.cursor == i {
			p = "› "
		}
		mark := "[ ]"
		switch m.selection[c.ID] {
		case adopt:
			mark = "[+]"
		case remove:
			mark = "[−]"
		}
		line := fmt.Sprintf("%s%s  %-7s %s", p, mark, c.ID.Kind, c.ID.Name)
		if !m.allowed(c) {
			line = dim.Render(line + "  protected")
		} else if m.cursor == i {
			line = focus.Render(line)
		}
		fmt.Fprintln(&b, line)
		if i == m.cursor && c.Reason != "" {
			fmt.Fprintln(&b, dim.Render("      "+c.Reason))
		}
	}
	if len(filtered) == 0 {
		fmt.Fprintln(&b, warning.Render("No matching packages"))
	}
	fmt.Fprintf(&b, "\n%d selected · %d shown\n", len(m.selection), len(filtered))
	fmt.Fprintln(&b, dim.Render("↑/↓ navigate · Space select · / search · Ctrl+A all · Ctrl+D clear · Enter submit · Esc cancel"))
	lines := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
	width := max(m.width, 1)
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, width, "…")
	}
	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
	return v
}

// Select presents one terminal-only review session. It returns an immutable
// selection to the caller; the TUI does not write files or run package commands.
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
