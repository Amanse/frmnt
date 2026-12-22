package tui

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"frmnt/internal/model"
	"github.com/charmbracelet/x/ansi"
)

const packageSearchDebounce = 200 * time.Millisecond

// PackageChoice describes one package that can be installed or removed from
// the package browser.
type PackageChoice struct {
	ID        model.ID
	Installed bool
	Version   string
}

// PackageAction is a pending package change selected in the TUI.
type PackageAction uint8

const (
	PackageNone PackageAction = iota
	PackageInstall
	PackageRemove
)

// PackageSelection is the immutable result of one package browser session.
// The TUI never edits manifests or runs native package mutations itself.
type PackageSelection struct {
	Install   []model.ID
	Remove    []model.ID
	Cancelled bool
}

// PackageOptions configures one package browser session.
type PackageOptions struct {
	Title     string
	Backend   model.Backend
	Prefix    string
	Verified  bool
	Notice    string
	Query     string
	Kind      model.Kind
	Installed []PackageChoice
	// Search returns native search results for query. It must be read-only.
	// Nil disables remote search and keeps the browser on installed packages.
	Search func(context.Context, string, model.Kind) ([]PackageChoice, error)
}

type packageSearchTickMsg struct {
	seq   int
	query string
	kind  model.Kind
}

type packageSearchResultMsg struct {
	seq     int
	query   string
	kind    model.Kind
	choices []PackageChoice
	err     error
}

// PackageModel is a fuzzy package browser supporting local installed filtering,
// read-only native search, and pending install/uninstall selections. Navigation
// has no side effects; Enter returns immutable selections to the caller.
type PackageModel struct {
	title           string
	backend         model.Backend
	prefix          string
	verified        bool
	notice          string
	installed       []PackageChoice
	installedByID   map[model.ID]PackageChoice
	remote          []PackageChoice
	pending         map[model.ID]PackageAction
	query           string
	kind            model.Kind
	cursor          int
	width           int
	height          int
	loading         bool
	searchErr       string
	searchSeq       int
	search          func(context.Context, string, model.Kind) ([]PackageChoice, error)
	searchCancel    context.CancelFunc
	searchLock      sync.Mutex
	ctx             context.Context
	review          bool
	reviewCursor    int
	done, cancelled bool
}

func packageKindLabel(kind model.Kind) string {
	switch kind {
	case "":
		return "All"
	case model.Formula:
		return "Formulae"
	case model.Cask:
		return "Casks"
	case model.Tap:
		return "Taps"
	default:
		return string(kind)
	}
}

func packageKindRank(kind model.Kind) int {
	switch kind {
	case model.Tap:
		return 0
	case model.Formula:
		return 1
	case model.Cask:
		return 2
	default:
		return 3
	}
}

func lessPackageID(a, b model.ID) bool {
	if a.Kind != b.Kind {
		if ar, br := packageKindRank(a.Kind), packageKindRank(b.Kind); ar != br {
			return ar < br
		}
		return a.Kind < b.Kind
	}
	return a.Name < b.Name
}

func sortPackageChoices(choices []PackageChoice) {
	sort.Slice(choices, func(i, j int) bool {
		return lessPackageID(choices[i].ID, choices[j].ID)
	})
}

func nextPackageKind(current model.Kind) model.Kind {
	switch current {
	case "":
		return model.Formula
	case model.Formula:
		return model.Cask
	case model.Cask:
		return model.Tap
	default:
		return ""
	}
}

// NewPackages creates a package browser model. Installed choices are
// normalized, deduplicated, and sorted for stable rendering.
func NewPackages(opts PackageOptions) *PackageModel {
	m := &PackageModel{
		title:         opts.Title,
		backend:       opts.Backend,
		prefix:        opts.Prefix,
		verified:      opts.Verified,
		notice:        opts.Notice,
		query:         opts.Query,
		kind:          opts.Kind,
		width:         80,
		height:        24,
		pending:       make(map[model.ID]PackageAction),
		installedByID: make(map[model.ID]PackageChoice),
		search:        opts.Search,
		ctx:           context.Background(),
	}
	seen := map[model.ID]bool{}
	for _, choice := range opts.Installed {
		if choice.ID.Name == "" || seen[choice.ID] {
			continue
		}
		seen[choice.ID] = true
		choice.Installed = true
		m.installed = append(m.installed, choice)
		m.installedByID[choice.ID] = choice
	}
	sortPackageChoices(m.installed)
	return m
}

func (m *PackageModel) Init() tea.Cmd {
	if strings.TrimSpace(m.query) == "" || m.search == nil {
		return nil
	}
	return m.scheduleSearch()
}

func (m *PackageModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.clampCursor()
	case tea.KeyPressMsg:
		quit, cmd := m.key(msg.String())
		if quit {
			return m, tea.Quit
		}
		return m, cmd
	case packageSearchTickMsg:
		if msg.seq != m.searchSeq || msg.query != m.query || msg.kind != m.kind || m.search == nil {
			return m, nil
		}
		m.loading = true
		seq, query, kind := msg.seq, msg.query, msg.kind
		search := m.search
		ctx := m.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		m.cancelSearch()
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		m.searchCancel = cancel
		return m, func() tea.Msg {
			defer cancel()
			// A superseded native query must finish before another starts.
			// Waiting happens off the UI thread and cancelled queued queries
			// never invoke the backend at all.
			m.searchLock.Lock()
			defer m.searchLock.Unlock()
			if err := cctx.Err(); err != nil {
				return packageSearchResultMsg{seq: seq, query: query, kind: kind, err: err}
			}
			choices, err := search(cctx, query, kind)
			return packageSearchResultMsg{seq: seq, query: query, kind: kind, choices: choices, err: err}
		}
	case packageSearchResultMsg:
		if msg.seq != m.searchSeq || msg.query != m.query || msg.kind != m.kind {
			return m, nil
		}
		m.cancelSearch()
		m.loading = false
		if msg.err != nil {
			m.searchErr = msg.err.Error()
			m.remote = nil
		} else {
			m.searchErr = ""
			m.remote = m.normalizeRemote(msg.choices)
		}
		m.clampCursor()
	}
	return m, nil
}

func (m *PackageModel) normalizeRemote(choices []PackageChoice) []PackageChoice {
	var out []PackageChoice
	seen := map[model.ID]bool{}
	for _, choice := range choices {
		if choice.ID.Name == "" || !model.IsCanonical(choice.ID) || seen[choice.ID] {
			continue
		}
		if installed, ok := m.installedByID[choice.ID]; ok {
			choice.Installed = true
			if choice.Version == "" {
				choice.Version = installed.Version
			}
		}
		seen[choice.ID] = true
		out = append(out, choice)
	}
	sortPackageChoices(out)
	return out
}

func (m *PackageModel) invalidateSearch() {
	m.cancelSearch()
	m.searchSeq++
	m.remote = nil
	m.searchErr = ""
	m.loading = false
}

func (m *PackageModel) cancelSearch() {
	if m.searchCancel != nil {
		m.searchCancel()
		m.searchCancel = nil
	}
}

func (m *PackageModel) scheduleSearch() tea.Cmd {
	if strings.TrimSpace(m.query) == "" || m.search == nil {
		return nil
	}
	seq, query, kind := m.searchSeq, m.query, m.kind
	m.loading = true
	return tea.Tick(packageSearchDebounce, func(time.Time) tea.Msg {
		return packageSearchTickMsg{seq: seq, query: query, kind: kind}
	})
}

func (m *PackageModel) queryChanged() tea.Cmd {
	m.invalidateSearch()
	m.clampCursor()
	return m.scheduleSearch()
}

func (m *PackageModel) key(key string) (bool, tea.Cmd) {
	if key == "ctrl+c" {
		m.cancelSearch()
		m.cancelled = true
		m.done = true
		return true, nil
	}
	if m.done {
		return true, nil
	}
	if m.review {
		switch key {
		case "esc":
			m.review = false
			return false, m.queryChanged()
		case "enter":
			m.cancelSearch()
			m.done = true
			return true, nil
		case "up", "ctrl+p":
			if m.reviewCursor > 0 {
				m.reviewCursor--
			}
		case "down", "ctrl+n":
			if m.reviewCursor+1 < len(m.pending) {
				m.reviewCursor++
			}
		case "home":
			m.reviewCursor = 0
		case "end":
			m.reviewCursor = len(m.pending) - 1
		}
		return false, nil
	}
	switch key {
	case "esc":
		m.cancelSearch()
		m.cancelled = true
		m.done = true
		return true, nil
	case "enter":
		m.invalidateSearch()
		if len(m.pending) > 0 {
			m.review = true
			m.reviewCursor = 0
			return false, nil
		}
		m.done = true
		return true, nil
	case "up", "ctrl+p":
		if m.cursor > 0 {
			m.cursor--
		}
	case "down", "ctrl+n":
		if m.cursor+1 < len(m.visible()) {
			m.cursor++
		}
	case "home":
		m.cursor = 0
	case "end":
		if n := len(m.visible()); n > 0 {
			m.cursor = n - 1
		}
	case "space", " ":
		m.toggle()
	case "tab":
		m.kind = nextPackageKind(m.kind)
		m.cursor = 0
		return false, m.queryChanged()
	case "backspace":
		_, n := utf8.DecodeLastRuneInString(m.query)
		if n > 0 {
			m.query = m.query[:len(m.query)-n]
			m.cursor = 0
			return false, m.queryChanged()
		}
	case "ctrl+u":
		if m.query != "" {
			m.query = ""
			m.cursor = 0
			return false, m.queryChanged()
		}
	default:
		if utf8.RuneCountInString(key) == 1 {
			r, _ := utf8.DecodeRuneInString(key)
			if r >= 0x20 && r != 0x7f {
				m.query += key
				m.cursor = 0
				return false, m.queryChanged()
			}
		}
	}
	m.clampCursor()
	return false, nil
}

// visible returns the rows for the current query and kind filter. Local
// installed matches appear immediately; remote search results follow them.
func (m *PackageModel) visible() []PackageChoice {
	query := strings.TrimSpace(m.query)
	matchesKind := func(id model.ID) bool {
		return m.kind == "" || id.Kind == m.kind
	}
	var out []PackageChoice
	seen := map[model.ID]bool{}
	for _, choice := range m.installed {
		if !matchesKind(choice.ID) {
			continue
		}
		if query != "" && !fuzzy(query, string(choice.ID.Kind)+" "+choice.ID.Name+" "+choice.Version) {
			continue
		}
		out = append(out, choice)
		seen[choice.ID] = true
	}
	if query != "" {
		for _, choice := range m.remote {
			if !matchesKind(choice.ID) || seen[choice.ID] {
				continue
			}
			if !fuzzy(query, string(choice.ID.Kind)+" "+choice.ID.Name) {
				continue
			}
			out = append(out, choice)
			seen[choice.ID] = true
		}
	}
	return out
}

func (m *PackageModel) clampCursor() {
	rows := len(m.visible())
	if rows == 0 {
		m.cursor = 0
		return
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
	if m.cursor >= rows {
		m.cursor = rows - 1
	}
}

func (m *PackageModel) toggle() {
	rows := m.visible()
	if m.cursor < 0 || m.cursor >= len(rows) {
		return
	}
	choice := rows[m.cursor]
	action := m.pending[choice.ID]
	if choice.Installed {
		if action == PackageRemove {
			delete(m.pending, choice.ID)
		} else {
			m.pending[choice.ID] = PackageRemove
		}
		return
	}
	if action == PackageInstall {
		delete(m.pending, choice.ID)
	} else {
		m.pending[choice.ID] = PackageInstall
	}
}

// Result returns selected changes in deterministic order.
func (m *PackageModel) Result() PackageSelection {
	result := PackageSelection{Cancelled: m.cancelled || !m.done}
	if result.Cancelled {
		return result
	}
	for id, action := range m.pending {
		switch action {
		case PackageInstall:
			result.Install = append(result.Install, id)
		case PackageRemove:
			result.Remove = append(result.Remove, id)
		}
	}
	sort.Slice(result.Install, func(i, j int) bool { return lessPackageID(result.Install[i], result.Install[j]) })
	sort.Slice(result.Remove, func(i, j int) bool { return lessPackageID(result.Remove[i], result.Remove[j]) })
	return result
}

func (m *PackageModel) pendingLines() []string {
	if len(m.pending) == 0 {
		return nil
	}
	type entry struct {
		id     model.ID
		action PackageAction
	}
	entries := make([]entry, 0, len(m.pending))
	for id, action := range m.pending {
		entries = append(entries, entry{id: id, action: action})
	}
	sort.Slice(entries, func(i, j int) bool { return lessPackageID(entries[i].id, entries[j].id) })
	var b strings.Builder
	fmt.Fprintf(&b, "Pending (%d):", len(entries))
	for i, item := range entries {
		if i > 0 {
			b.WriteString(",")
		}
		sign := "+"
		if item.action == PackageRemove {
			sign = "-"
		}
		fmt.Fprintf(&b, " %s %s %s", sign, item.id.Kind, item.id.Name)
	}
	return []string{b.String()}
}

// reviewView shows every pending package on a dedicated scrollable screen.
// The browser's single-line summary may have truncated some selected items.
func (m *PackageModel) reviewView() tea.View {
	result := PackageSelection{}
	for id, action := range m.pending {
		if action == PackageInstall {
			result.Install = append(result.Install, id)
		} else if action == PackageRemove {
			result.Remove = append(result.Remove, id)
		}
	}
	sort.Slice(result.Install, func(i, j int) bool { return lessPackageID(result.Install[i], result.Install[j]) })
	sort.Slice(result.Remove, func(i, j int) bool { return lessPackageID(result.Remove[i], result.Remove[j]) })
	var rows []string
	for _, id := range result.Install {
		rows = append(rows, fmt.Sprintf("+ %s %s", id.Kind, id.Name))
	}
	for _, id := range result.Remove {
		rows = append(rows, fmt.Sprintf("- %s %s", id.Kind, id.Name))
	}
	lines := []string{
		"Review package selections",
		fmt.Sprintf("%d to install · %d to remove", len(result.Install), len(result.Remove)),
	}
	if m.prefix != "" {
		lines = append(lines, string(m.backend)+" · "+m.prefix)
	}
	visibleRows := max(m.height-len(lines)-2, 1)
	start := max(m.reviewCursor-visibleRows+1, 0)
	end := min(start+visibleRows, len(rows))
	for i := start; i < end; i++ {
		prefix := "  "
		if i == m.reviewCursor {
			prefix = "› "
		}
		lines = append(lines, prefix+rows[i])
	}
	lines = append(lines, fmt.Sprintf("%d–%d of %d selected", start+1, end, len(rows)), "↑/↓ inspect · Enter apply · Esc edit · Ctrl+C cancel")
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, max(m.width, 1), "…")
	}
	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
	return v
}

func (m *PackageModel) View() tea.View {
	if m.done {
		return tea.NewView("")
	}
	if m.review {
		return m.reviewView()
	}
	title := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#65D6AD"))
	dim := lipgloss.NewStyle().Faint(true)
	focus := lipgloss.NewStyle().Bold(true)
	installedStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#65D6AD"))
	availableStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#E5B567"))
	removeStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#E06C75"))
	installStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("#65D6AD"))

	heading := m.title
	if heading == "" {
		heading = "Browse packages"
	}
	var lines []string
	header := title.Render(heading)
	if m.backend != "" {
		header += "  " + dim.Render(string(m.backend))
		if m.prefix != "" {
			header += dim.Render(" · " + m.prefix)
		}
	}
	lines = append(lines, header)
	query := m.query
	if query == "" {
		query = "type to filter installed or search available packages"
	} else if strings.TrimSpace(m.query) != "" && m.loading {
		query += "  " + dim.Render("searching…")
	}
	lines = append(lines, "Search "+focus.Render(query+"▏")+"  "+dim.Render("Kind: "+packageKindLabel(m.kind)+" (Tab)"))
	if !m.verified {
		lines = append(lines, availableStyle.Render("! Inventory is not independently verified; destructive changes are blocked"))
	}
	if m.notice != "" {
		lines = append(lines, availableStyle.Render(m.notice))
	}

	rows := m.visible()
	footer := make([]string, 0, 4)
	status := fmt.Sprintf("%d shown · %d pending", len(rows), len(m.pending))
	if m.loading {
		status = "Searching native metadata… · " + status
	}
	footer = append(footer, dim.Render(status))
	if m.searchErr != "" {
		footer = append(footer, removeStyle.Render("Search failed: "+m.searchErr))
	}
	footer = append(footer, m.pendingLines()...)
	footer = append(footer, dim.Render("Type to search · ↑/↓ navigate · Space toggle · Tab kind · Enter review · Esc cancel"))

	visibleRows := m.height - len(lines) - len(footer) - 1
	if visibleRows < 1 {
		visibleRows = 1
	}
	start := 0
	if m.cursor >= visibleRows {
		start = m.cursor - visibleRows + 1
	}
	end := start + visibleRows
	if end > len(rows) {
		end = len(rows)
	}
	if len(rows) == 0 {
		switch {
		case strings.TrimSpace(m.query) != "" && m.loading:
			lines = append(lines, dim.Render("Searching…"))
		case m.searchErr != "":
			lines = append(lines, removeStyle.Render("Search unavailable"))
		default:
			lines = append(lines, availableStyle.Render("No matching packages"))
		}
	}
	for i := start; i < end; i++ {
		choice := rows[i]
		prefix := "  "
		if i == m.cursor {
			prefix = "› "
		}
		mark := "[ ]"
		tag := availableStyle.Render("available")
		action := m.pending[choice.ID]
		switch {
		case action == PackageInstall:
			mark = "[+]"
			tag = installStyle.Render("pending install")
		case action == PackageRemove:
			mark = "[-]"
			tag = removeStyle.Render("pending uninstall")
		case choice.Installed:
			tag = installedStyle.Render("installed")
		}
		name := choice.ID.Name
		if choice.Version != "" {
			name += " " + choice.Version
		}
		text := fmt.Sprintf("%s%s %-7s %s  %s", prefix, mark, choice.ID.Kind, name, tag)
		if i == m.cursor {
			// Style only the left portion so the colored tag stays visible.
			left := fmt.Sprintf("%s%s %-7s %s  ", prefix, mark, choice.ID.Kind, name)
			text = focus.Render(left) + tag
		}
		lines = append(lines, text)
	}
	lines = append(lines, footer...)
	width := max(m.width, 1)
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, width, "…")
	}
	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
	return v
}

// SelectPackages presents one terminal-only package browser session and
// returns an immutable selection. It never edits manifests or runs mutations.
func SelectPackages(ctx context.Context, opts PackageOptions, in io.Reader, out io.Writer) (PackageSelection, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m := NewPackages(opts)
	m.ctx = ctx
	program := tea.NewProgram(m, tea.WithContext(ctx), tea.WithInput(in), tea.WithOutput(out))
	final, err := program.Run()
	// End every queued/in-flight search, then wait for the native runner to
	// return before presenting any selection to the mutation caller.
	cancel()
	m.searchLock.Lock()
	m.searchLock.Unlock()
	if err != nil {
		return PackageSelection{Cancelled: true}, err
	}
	result, ok := final.(*PackageModel)
	if !ok {
		return PackageSelection{Cancelled: true}, fmt.Errorf("unexpected package browser result")
	}
	return result.Result(), nil
}
