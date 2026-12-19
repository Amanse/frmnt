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

// ProviderChoice is one candidate formula that can provide a bare exec command.
type ProviderChoice struct {
	ID        model.ID
	Installed bool
}

// ProviderSelection is the immutable result of one provider chooser session.
type ProviderSelection struct {
	ID        model.ID
	Cancelled bool
}

// ProviderModel is a comma-style single-select provider picker. Typing filters
// candidates directly; navigation and selection never execute anything.
type ProviderModel struct {
	command         string
	choices         []ProviderChoice
	cursor, width   int
	height          int
	query           string
	selected        model.ID
	hasSelection    bool
	done, cancelled bool
}

func NewProvider(command string, choices []ProviderChoice) *ProviderModel {
	return &ProviderModel{command: command, choices: append([]ProviderChoice(nil), choices...), width: 80, height: 20}
}

func (m *ProviderModel) Init() tea.Cmd { return nil }

func (m *ProviderModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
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

func (m *ProviderModel) key(key string) bool {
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
		}
	case "ctrl+u":
		m.query = ""
		m.cursor = 0
	default:
		if utf8.RuneCountInString(key) == 1 {
			r, _ := utf8.DecodeRuneInString(key)
			if r >= 0x20 && r != 0x7f {
				m.query += key
				m.cursor = 0
			}
		}
	}
	return false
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

func (m *ProviderModel) View() tea.View {
	if m.done {
		return tea.NewView("")
	}
	title := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#65D6AD"))
	dim := lipgloss.NewStyle().Faint(true)
	focus := lipgloss.NewStyle().Bold(true)
	installed := lipgloss.NewStyle().Foreground(lipgloss.Color("#65D6AD"))
	missing := lipgloss.NewStyle().Foreground(lipgloss.Color("#E5B567"))
	var b strings.Builder
	fmt.Fprintln(&b, title.Render("Select a provider to run "+m.command))
	query := m.query
	if query == "" {
		query = "type to filter"
	} else {
		query += "▏"
	}
	fmt.Fprintln(&b, "Filter", query)
	filtered := m.filtered()
	rows := m.height - 7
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
		tag := missing.Render("not installed")
		if c.Installed {
			tag = installed.Render("installed")
		}
		line := fmt.Sprintf("%s%s  %-7s  ", p, c.ID.Name, c.ID.Kind)
		if m.cursor == i {
			fmt.Fprintln(&b, focus.Render(line)+tag)
		} else {
			fmt.Fprintln(&b, line+tag)
		}
	}
	if len(filtered) == 0 {
		fmt.Fprintln(&b, missing.Render("No matching provider"))
	}
	fmt.Fprintf(&b, "\n%d of %d providers\n", len(filtered), len(m.choices))
	fmt.Fprintln(&b, dim.Render("Type to filter · ↑/↓ navigate · Enter run · Esc cancel"))
	lines := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
	width := max(m.width, 1)
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, width, "…")
	}
	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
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
