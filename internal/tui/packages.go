package tui

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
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
	ID          model.ID
	Installed   bool
	Version     string
	Description string
	Developer   string
}

// PackageDetail is optional native metadata shown alongside a package row.
type PackageDetail struct {
	Description string
	Developer   string
}

func (d PackageDetail) empty() bool {
	return strings.TrimSpace(d.Description) == "" && strings.TrimSpace(d.Developer) == ""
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
	// Describe returns optional short package metadata. It is called lazily
	// for the focused package and must be read-only. Nil disables details.
	Describe func(context.Context, model.ID) (PackageDetail, error)
	// PreviewRemovals returns explanations for selected removals that the
	// current reconciliation plan would retain or block. It must be read-only.
	PreviewRemovals func(context.Context, []model.ID) (map[model.ID]string, error)
}

const packageDescribeDebounce = 140 * time.Millisecond

type packageDescribeTickMsg struct {
	seq int
	id  model.ID
}

type packageDescribeResultMsg struct {
	id     model.ID
	detail PackageDetail
	err    error
}

type packageReviewResultMsg struct {
	seq     int
	reasons map[model.ID]string
	err     error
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
	describe        func(context.Context, model.ID) (PackageDetail, error)
	details         map[model.ID]PackageDetail
	describeMiss    map[model.ID]bool
	describeLoading map[model.ID]bool
	describePending model.ID
	describeSeq     int
	review          bool
	reviewCursor    int
	previewRemovals func(context.Context, []model.ID) (map[model.ID]string, error)
	reviewCancel    context.CancelFunc
	reviewSeq       int
	reviewLoading   bool
	reviewReasons   map[model.ID]string
	reviewErr       string
	focused         bool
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

func prevPackageKind(current model.Kind) model.Kind {
	switch current {
	case "":
		return model.Tap
	case model.Tap:
		return model.Cask
	case model.Cask:
		return model.Formula
	default:
		return ""
	}
}

// NewPackages creates a package browser model. Installed choices are
// normalized, deduplicated, and sorted for stable rendering.
func NewPackages(opts PackageOptions) *PackageModel {
	m := &PackageModel{
		title:           displayText(opts.Title),
		backend:         model.Backend(displayText(string(opts.Backend))),
		prefix:          displayText(opts.Prefix),
		verified:        opts.Verified,
		notice:          displayText(opts.Notice),
		query:           displayText(opts.Query),
		kind:            opts.Kind,
		width:           80,
		height:          24,
		pending:         make(map[model.ID]PackageAction),
		installedByID:   make(map[model.ID]PackageChoice),
		search:          opts.Search,
		describe:        opts.Describe,
		previewRemovals: opts.PreviewRemovals,
		details:         make(map[model.ID]PackageDetail),
		describeMiss:    make(map[model.ID]bool),
		describeLoading: make(map[model.ID]bool),
		ctx:             context.Background(),
		focused:         true,
	}
	seen := map[model.ID]bool{}
	for _, choice := range opts.Installed {
		if !model.IsCanonical(choice.ID) || seen[choice.ID] {
			continue
		}
		seen[choice.ID] = true
		choice.Installed = true
		choice = sanitizeChoice(choice)
		m.installed = append(m.installed, choice)
		m.installedByID[choice.ID] = choice
		if detail := (PackageDetail{Description: choice.Description, Developer: choice.Developer}); !detail.empty() {
			m.details[choice.ID] = detail
		}
	}
	sortPackageChoices(m.installed)
	return m
}

func (m *PackageModel) Init() tea.Cmd {
	var cmds []tea.Cmd
	if strings.TrimSpace(m.query) != "" && m.search != nil {
		cmds = append(cmds, m.scheduleSearch())
	}
	if cmd := m.scheduleDescribe(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	return tea.Batch(cmds...)
}

func (m *PackageModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.clampCursor()
	case tea.KeyPressMsg:
		before := m.selectedID()
		quit, cmd := m.key(msg.String())
		if quit {
			m.describeSeq++
			return m, tea.Quit
		}
		if m.selectedID() != before {
			cmd = tea.Batch(cmd, m.scheduleDescribe())
		}
		return m, cmd
	case packageReviewResultMsg:
		if m.review && msg.seq == m.reviewSeq {
			m.reviewLoading = false
			m.reviewCancel = nil
			m.reviewReasons = make(map[model.ID]string)
			if msg.err != nil {
				m.reviewErr = displayText(msg.err.Error())
			} else {
				for id, reason := range msg.reasons {
					if m.pending[id] == PackageRemove {
						m.reviewReasons[id] = displayText(reason)
					}
				}
			}
		}
	case packageDescribeTickMsg:
		if msg.seq != m.describeSeq || msg.id != m.describePending || m.describe == nil {
			return m, nil
		}
		m.describePending = model.ID{}
		if m.describeMiss[msg.id] || !m.details[msg.id].empty() || m.describeLoading[msg.id] {
			return m, nil
		}
		m.describeLoading[msg.id] = true
		id := msg.id
		describe := m.describe
		ctx := m.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		return m, func() tea.Msg {
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			detail, err := describe(cctx, id)
			return packageDescribeResultMsg{id: id, detail: detail, err: err}
		}
	case packageDescribeResultMsg:
		// Details are keyed by immutable package ID, so a result that arrives
		// after focus moved is still useful and must clear its loading marker
		// to avoid a permanently pending entry.
		if !m.describeLoading[msg.id] {
			return m, nil
		}
		delete(m.describeLoading, msg.id)
		detail := sanitizeDetail(msg.detail)
		if msg.err == nil && !detail.empty() {
			m.details[msg.id] = detail
		} else {
			m.describeMiss[msg.id] = true
		}
		return m, nil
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
		before := m.selectedID()
		m.cancelSearch()
		m.loading = false
		if msg.err != nil {
			m.searchErr = displayText(msg.err.Error())
			m.remote = nil
		} else {
			m.searchErr = ""
			m.remote = m.normalizeRemote(msg.choices)
		}
		m.clampCursor()
		if m.selectedID() != before {
			return m, m.scheduleDescribe()
		}
	case tea.PasteMsg:
		if m.done || m.review {
			return m, nil
		}
		if text := displayText(msg.Content); text != "" {
			m.query = displayText(m.query + text)
			m.cursor = 0
			return m, m.queryChanged()
		}
	case tea.FocusMsg:
		m.focused = true
	case tea.BlurMsg:
		m.focused = false
	case tea.MouseWheelMsg:
		before := m.selectedID()
		cmd := m.scrollMouse(msg)
		if m.selectedID() != before {
			cmd = tea.Batch(cmd, m.scheduleDescribe())
		}
		return m, cmd
	case packageTabClickMsg:
		if !m.done && !m.review {
			before := m.selectedID()
			cmd := m.setKind(msg.kind)
			if m.selectedID() != before {
				cmd = tea.Batch(cmd, m.scheduleDescribe())
			}
			return m, cmd
		}
	case packageRowClickMsg:
		if !m.done && !m.review && m.pending[msg.id] == msg.pending {
			for i, choice := range m.visible() {
				if choice.ID == msg.id && choice.Installed == msg.installed {
					m.cursor = i
					m.toggle()
					return m, m.scheduleDescribe()
				}
			}
		}
	}
	return m, nil
}

func (m *PackageModel) selectedID() model.ID {
	rows := m.visible()
	if m.cursor < 0 || m.cursor >= len(rows) {
		return model.ID{}
	}
	return rows[m.cursor].ID
}

// scheduleDescribe queues a lazily fetched description for the focused row.
// Descriptions are optional metadata, so failures are cached as misses and
// never interrupt browsing.
func (m *PackageModel) scheduleDescribe() tea.Cmd {
	if m.describe == nil {
		return nil
	}
	id := m.selectedID()
	if id.Name == "" || !m.details[id].empty() || m.describeMiss[id] || m.describeLoading[id] || m.describePending == id {
		return nil
	}
	m.describeSeq++
	m.describePending = id
	seq := m.describeSeq
	return tea.Tick(packageDescribeDebounce, func(time.Time) tea.Msg {
		return packageDescribeTickMsg{seq: seq, id: id}
	})
}

// cancelDescribe invalidates any queued or in-flight description request.
func (m *PackageModel) cancelDescribe() {
	m.describeSeq++
	m.describePending = model.ID{}
}

// displayText accepts plain untrusted text only. Collapse whitespace to one
// terminal line, remove ANSI/control and bidi formatting characters, and
// bound display and search input independently of terminal width.
func displayText(s string) string {
	const maxRunes = 512
	var out strings.Builder
	count := 0
	space := false
	for _, r := range ansi.Strip(s) {
		if unicode.IsSpace(r) {
			space = count > 0
			continue
		}
		if unicode.IsControl(r) || (unicode.Is(unicode.Cf, r) && r != '\u200c' && r != '\u200d') {
			continue
		}
		if space && count < maxRunes {
			out.WriteByte(' ')
			count++
		}
		if count >= maxRunes {
			break
		}
		space = false
		out.WriteRune(r)
		count++
	}
	return strings.TrimSpace(out.String())
}

func sanitizeDetail(detail PackageDetail) PackageDetail {
	return PackageDetail{Description: displayText(detail.Description), Developer: displayText(detail.Developer)}
}

func sanitizeChoice(choice PackageChoice) PackageChoice {
	choice.Version = displayText(choice.Version)
	detail := sanitizeDetail(PackageDetail{Description: choice.Description, Developer: choice.Developer})
	choice.Description, choice.Developer = detail.Description, detail.Developer
	return choice
}

func (m *PackageModel) scrollMouse(msg tea.MouseWheelMsg) tea.Cmd {
	if m.done {
		return tea.Quit
	}
	delta := 0
	switch msg.Button {
	case tea.MouseWheelUp:
		delta = -1
	case tea.MouseWheelDown:
		delta = 1
	}
	if delta == 0 {
		return nil
	}
	if m.review {
		target := m.reviewCursor + delta
		if target < 0 {
			target = 0
		}
		last := len(m.pending) - 1
		if target > last {
			target = last
		}
		if target >= 0 {
			m.reviewCursor = target
		}
		return nil
	}
	rows := len(m.visible())
	target := m.cursor + delta
	if target < 0 {
		target = 0
	}
	if rows > 0 && target >= rows {
		target = rows - 1
	}
	if rows > 0 {
		m.cursor = target
	}
	return nil
}

type packageTabClickMsg struct{ kind model.Kind }

type packageRowClickMsg struct {
	id        model.ID
	installed bool
	pending   PackageAction
}

// The renderer binds mouse events to the last physically rendered View.
// Resolve a hit to its immutable package identity in that frame, then let
// Update check the current selection state before toggling anything.
func (r packageRender) onMouse(msg tea.MouseMsg) tea.Cmd {
	click, ok := msg.(tea.MouseClickMsg)
	if !ok || click.Button != tea.MouseLeft || click.X < 0 || click.X >= r.width {
		return nil
	}
	if click.Y == r.tabsY {
		for _, hit := range r.tabs {
			if click.X >= hit.start && click.X < hit.end {
				return func() tea.Msg { return packageTabClickMsg{kind: hit.kind} }
			}
		}
	}
	for _, hit := range r.rowHits {
		if click.Y >= hit.start && click.Y < hit.end {
			return func() tea.Msg { return hit.choice }
		}
	}
	return nil
}

func (m *PackageModel) setKind(kind model.Kind) tea.Cmd {
	if m.kind == kind {
		return nil
	}
	m.kind = kind
	m.cursor = 0
	return m.queryChanged()
}

func (m *PackageModel) normalizeRemote(choices []PackageChoice) []PackageChoice {
	var out []PackageChoice
	seen := map[model.ID]bool{}
	for _, choice := range choices {
		if choice.ID.Name == "" || !model.IsCanonical(choice.ID) || seen[choice.ID] {
			continue
		}
		choice = sanitizeChoice(choice)
		if installed, ok := m.installedByID[choice.ID]; ok {
			choice.Installed = true
			if choice.Version == "" {
				choice.Version = installed.Version
			}
			if choice.Description == "" {
				choice.Description = installed.Description
			}
			if choice.Developer == "" {
				choice.Developer = installed.Developer
			}
		}
		if detail := (PackageDetail{Description: choice.Description, Developer: choice.Developer}); !detail.empty() {
			if existing := m.details[choice.ID]; existing.empty() {
				m.details[choice.ID] = detail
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

func (m *PackageModel) cancelRemovalPreview() {
	if m.reviewCancel != nil {
		m.reviewCancel()
		m.reviewCancel = nil
	}
	m.reviewSeq++
	m.reviewLoading = false
	m.reviewReasons = nil
	m.reviewErr = ""
}

func (m *PackageModel) startRemovalPreview() tea.Cmd {
	m.cancelRemovalPreview()
	if m.previewRemovals == nil {
		return nil
	}
	var removals []model.ID
	for id, action := range m.pending {
		if action == PackageRemove {
			removals = append(removals, id)
		}
	}
	if len(removals) == 0 {
		return nil
	}
	sort.Slice(removals, func(i, j int) bool { return lessPackageID(removals[i], removals[j]) })
	ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
	m.reviewCancel = cancel
	m.reviewLoading = true
	seq, preview := m.reviewSeq, m.previewRemovals
	return func() tea.Msg {
		defer cancel()
		// Share the native-query lock so a cancelled search or review cannot
		// overlap the next review or the caller's eventual mutation.
		m.searchLock.Lock()
		defer m.searchLock.Unlock()
		if err := ctx.Err(); err != nil {
			return packageReviewResultMsg{seq: seq, err: err}
		}
		reasons, err := preview(ctx, removals)
		return packageReviewResultMsg{seq: seq, reasons: reasons, err: err}
	}
}

func (m *PackageModel) key(key string) (bool, tea.Cmd) {
	if key == "ctrl+c" {
		m.cancelSearch()
		m.cancelRemovalPreview()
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
			m.cancelRemovalPreview()
			m.review = false
			return false, m.queryChanged()
		case "enter":
			if m.reviewLoading {
				return false, nil
			}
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
			return false, m.startRemovalPreview()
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
	case "tab", "right":
		return false, m.setKind(nextPackageKind(m.kind))
	case "shift+tab", "left":
		return false, m.setKind(prevPackageKind(m.kind))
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
			if unicode.IsPrint(r) && displayText(key) != "" {
				m.query = displayText(m.query + key)
				m.cursor = 0
				return false, m.queryChanged()
			}
		}
	}
	m.clampCursor()
	return false, nil
}

// choicesForKind returns matching rows for one tab. Local installed matches
// appear immediately; remote search results follow them.
func (m *PackageModel) choicesForKind(kind model.Kind) []PackageChoice {
	query := strings.TrimSpace(m.query)
	matchesKind := func(id model.ID) bool {
		return kind == "" || id.Kind == kind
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

// visible returns the rows for the current query and kind filter.
func (m *PackageModel) visible() []PackageChoice {
	return m.choicesForKind(m.kind)
}

func (m *PackageModel) countForKind(kind model.Kind) int {
	return len(m.choicesForKind(kind))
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

type packageTab struct {
	kind  model.Kind
	label string
	short string
	emoji string
}

var packageTabItems = []packageTab{
	{kind: "", label: "All", short: "All", emoji: "✦"},
	{kind: model.Formula, label: "Formulae", short: "Form", emoji: "🍺"},
	// VS16 keeps U+1F5A5 in emoji presentation so terminals like Ghostty and
	// go-runewidth agree that it occupies two cells.
	{kind: model.Cask, label: "Casks", short: "Cask", emoji: "🖥️"},
	{kind: model.Tap, label: "Taps", short: "Tap", emoji: "🧩"},
}

type packageTabHit struct {
	kind       model.Kind
	start, end int
}

type packageRowHit struct {
	choice     packageRowClickMsg
	start, end int
}

type packageRender struct {
	width      int
	lines      []string
	tabsY      int
	tabs       []packageTabHit
	searchY    int
	searchX    int
	listStartY int
	listCount  int
	rowHits    []packageRowHit
}

func packageKindEmoji(kind model.Kind) string {
	switch kind {
	case model.Formula:
		return "🍺"
	case model.Cask:
		return "🖥️"
	case model.Tap:
		return "🧩"
	default:
		return "📦"
	}
}

func packageLogo() string {
	mark := lipgloss.NewStyle().Bold(true).Foreground(catRosewater).Render("◆")
	word := lipgloss.NewStyle().Bold(true).Foreground(catPink).Render("frmnt")
	return mark + " " + word
}

func (m *PackageModel) headingTitle() string {
	if title := strings.TrimSpace(m.title); title != "" {
		return title
	}
	return "package browser"
}

func (m *PackageModel) headerRight(width int) string {
	if width < 36 {
		return ""
	}
	dim := lipgloss.NewStyle().Foreground(catOverlay1)
	var parts []string
	if m.backend != "" {
		icon := "📦"
		switch m.backend {
		case model.Homebrew:
			icon = "🍺"
		case model.Malt:
			icon = "🥃"
		}
		backend := lipgloss.NewStyle().Foreground(catMauve).Render(icon + " " + string(m.backend))
		if m.prefix != "" && width >= 64 {
			backend += dim.Render(" · " + m.prefix)
		}
		parts = append(parts, backend)
	}
	if n := len(m.pending); n > 0 {
		label := fmt.Sprintf("✨ %d pending", n)
		if width < 52 {
			label = fmt.Sprintf("✨ %d", n)
		}
		parts = append(parts, lipgloss.NewStyle().Foreground(catPink).Render(label))
	}
	return strings.Join(parts, dim.Render("  ·  "))
}

// iconCell pads an icon to a fixed number of terminal cells so the following
// gap is identical even when an icon is one cell wide (for example ✦).
func iconCell(icon string, cells int) string {
	if width := ansi.StringWidth(icon); width < cells {
		return icon + strings.Repeat(" ", cells-width)
	}
	return icon
}

func (m *PackageModel) renderTabs(width int) (string, []packageTabHit) {
	const margin = "   "
	contentWidth := max(width-ansi.StringWidth(margin), 1)
	type tabFormat struct {
		sep   string
		label func(packageTab, int) string
	}
	tabLabel := func(t packageTab, count int, showCount, showEmoji bool) string {
		icon := iconCell(t.emoji, 2)
		switch {
		case showEmoji && showCount:
			return fmt.Sprintf("%s %s %d", icon, t.label, count)
		case showEmoji:
			return fmt.Sprintf("%s %s", icon, t.label)
		case showCount:
			return fmt.Sprintf("%s %d", t.label, count)
		default:
			return t.label
		}
	}
	formats := []tabFormat{
		{"    ", func(t packageTab, count int) string { return tabLabel(t, count, true, true) }},
		{"   ", func(t packageTab, count int) string { return tabLabel(t, count, true, true) }},
		{"   ", func(t packageTab, count int) string { return tabLabel(t, count, true, false) }},
		{"  ", func(t packageTab, count int) string { return tabLabel(t, count, true, true) }},
		{"  ", func(t packageTab, count int) string { return tabLabel(t, count, true, false) }},
		{"  ", func(t packageTab, _ int) string { return t.label }},
		{" ", func(t packageTab, _ int) string { return t.short }},
	}
	chosen := formats[len(formats)-1]
	for _, format := range formats {
		total := 0
		for i, tab := range packageTabItems {
			if i > 0 {
				total += ansi.StringWidth(format.sep)
			}
			total += ansi.StringWidth(format.label(tab, m.countForKind(tab.kind)))
		}
		if total <= contentWidth {
			chosen = format
			break
		}
	}
	var b strings.Builder
	b.WriteString(margin)
	x := ansi.StringWidth(margin)
	hits := make([]packageTabHit, 0, len(packageTabItems))
	for i, tab := range packageTabItems {
		if i > 0 {
			b.WriteString(chosen.sep)
			x += ansi.StringWidth(chosen.sep)
		}
		plain := chosen.label(tab, m.countForKind(tab.kind))
		style := lipgloss.NewStyle().Foreground(catSubtext0)
		if tab.kind == m.kind {
			style = lipgloss.NewStyle().Bold(true).Foreground(catPink).Underline(true)
		}
		segment := style.Render(plain)
		w := ansi.StringWidth(segment)
		hits = append(hits, packageTabHit{kind: tab.kind, start: x, end: x + w})
		b.WriteString(segment)
		x += w
	}
	return b.String(), hits
}

func (m *PackageModel) searchLine(width int) (string, int) {
	prefix := "   " + lipgloss.NewStyle().Bold(true).Foreground(catPink).Render("🔍") + "  "
	prefixWidth := ansi.StringWidth(prefix)
	available := max(width-prefixWidth-1, 1)
	if m.query == "" {
		placeholder := clipWidth("Search packages…", available, "…")
		return prefix + lipgloss.NewStyle().Foreground(catOverlay0).Italic(true).Render(placeholder), min(prefixWidth, max(width-1, 0))
	}
	display := clipTail(m.query, available)
	cursorX := min(prefixWidth+ansi.StringWidth(display), max(width-1, 0))
	line := prefix + lipgloss.NewStyle().Bold(true).Foreground(catText).Render(display)
	return line, cursorX
}

const (
	packageRowMargin = "    "
	packageRowIndent = "             " // aligns second lines under the package name
	packageDotSep    = "  ·  "
)

func (m *PackageModel) choiceDetail(choice PackageChoice) PackageDetail {
	if detail, ok := m.details[choice.ID]; ok && !detail.empty() {
		return detail
	}
	return PackageDetail{Description: strings.TrimSpace(choice.Description), Developer: strings.TrimSpace(choice.Developer)}
}

func (m *PackageModel) renderRowLines(choice PackageChoice, selected bool, width int) []string {
	bar := " "
	if selected {
		bar = lipgloss.NewStyle().Bold(true).Foreground(catPink).Render("▌")
	}
	action := m.pending[choice.ID]
	mark := "○"
	markColor := catOverlay1
	tag := "✦ available"
	tagColor := catPeach
	switch {
	case action == PackageInstall:
		mark, markColor = "↑", catGreen
		tag, tagColor = "+ pending install", catGreen
	case action == PackageRemove:
		mark, markColor = "↓", catRed
		tag, tagColor = "- pending uninstall", catRed
	case choice.Installed:
		mark, markColor = "●", catTeal
		tag, tagColor = "✓ installed", catTeal
	}
	nameStyle := lipgloss.NewStyle().Foreground(catText)
	if selected {
		nameStyle = nameStyle.Bold(true).Foreground(catRosewater)
	}
	head := packageRowMargin + bar + "  " +
		lipgloss.NewStyle().Foreground(markColor).Render(mark) + "  " +
		iconCell(packageKindEmoji(choice.ID.Kind), 2) + "  " +
		nameStyle.Render(choice.ID.Name)
	if choice.Version != "" {
		head += "  " + lipgloss.NewStyle().Foreground(catOverlay0).Render(choice.Version)
	}
	tagRendered := lipgloss.NewStyle().Foreground(tagColor).Render(tag)
	detail := m.choiceDetail(choice)
	descStyle := lipgloss.NewStyle().Foreground(catSubtext0)
	devStyle := lipgloss.NewStyle().Foreground(catOverlay1).Italic(true)
	var detailParts []string
	var detailStyledParts []string
	sepPlain := packageDotSep
	sepStyled := lipgloss.NewStyle().Foreground(catOverlay0).Render(packageDotSep)
	if detail.Description != "" {
		detailParts = append(detailParts, detail.Description)
		detailStyledParts = append(detailStyledParts, descStyle.Render(detail.Description))
	}
	if detail.Developer != "" {
		detailParts = append(detailParts, detail.Developer)
		detailStyledParts = append(detailStyledParts, devStyle.Render(detail.Developer))
	}
	detailPlain := strings.Join(detailParts, sepPlain)
	detailStyled := strings.Join(detailStyledParts, sepStyled)
	if detailPlain == "" {
		if ansi.StringWidth(head)+3+ansi.StringWidth(tagRendered) <= width-1 {
			return []string{spreadStyled(head, tagRendered, width)}
		}
		return []string{head + "   " + tagRendered}
	}
	// Try the single-line layout first: Name · desc · developer.
	inline := head + sepStyled + detailStyled
	if ansi.StringWidth(inline)+3+ansi.StringWidth(tagRendered) <= width-1 {
		return []string{spreadStyled(inline, tagRendered, width)}
	}
	// Otherwise keep the tag with the package name and put Description ·
	// developer on an indented second line.
	first := head
	if ansi.StringWidth(head)+3+ansi.StringWidth(tagRendered) <= width-1 {
		first = spreadStyled(head, tagRendered, width)
	} else {
		first = head + "   " + tagRendered
	}
	secondStyled := detailStyled
	if ansi.StringWidth(packageRowIndent+secondStyled) > width && detail.Description != "" && detail.Developer != "" {
		// Keep the developer visible on the indented line by shortening only
		// the description when the full metadata does not fit.
		availableDesc := width - ansi.StringWidth(packageRowIndent) - ansi.StringWidth(sepStyled) - ansi.StringWidth(devStyle.Render(detail.Developer))
		if availableDesc >= 4 {
			secondStyled = descStyle.Render(clipWidth(detail.Description, availableDesc, "…")) + sepStyled + devStyle.Render(detail.Developer)
		}
	}
	second := packageRowIndent + secondStyled
	return []string{first, second}
}

func (m *PackageModel) rowHeight(choice PackageChoice, width int) int {
	return len(m.renderRowLines(choice, false, width))
}

func (m *PackageModel) renderPackage() packageRender {
	width := max(m.width, 1)
	spacious := m.height >= 16
	render := packageRender{width: width, tabsY: -1, searchY: -1, listStartY: -1}
	var lines []string
	logo := "   " + packageLogo()
	if !m.focused {
		logo = "   " + lipgloss.NewStyle().Bold(true).Foreground(catOverlay0).Render("◆ frmnt")
	}
	if width >= 64 {
		logo += lipgloss.NewStyle().Foreground(catOverlay1).Render("  ·  " + m.headingTitle())
	}
	lines = append(lines, spreadStyled(logo, m.headerRight(width), width))
	if m.height >= 20 {
		lines = append(lines, "")
	}
	searchLine, searchX := m.searchLine(width)
	render.searchY = len(lines)
	render.searchX = searchX
	lines = append(lines, searchLine)
	if spacious {
		lines = append(lines, "")
	}
	render.tabsY = len(lines)
	tabsLine, tabs := m.renderTabs(width)
	render.tabs = tabs
	lines = append(lines, tabsLine)
	if spacious {
		lines = append(lines, "")
	}
	if !m.verified {
		lines = append(lines, "   "+lipgloss.NewStyle().Foreground(catYellow).Render("⚠️ Inventory is not independently verified; destructive changes are blocked"))
	}
	if m.notice != "" {
		lines = append(lines, "   "+lipgloss.NewStyle().Foreground(catPeach).Render("! "+m.notice))
	}

	rows := m.visible()
	dim := lipgloss.NewStyle().Foreground(catOverlay1)
	status := fmt.Sprintf("%d shown · %d pending", len(rows), len(m.pending))
	if m.loading {
		status = "⏳ Searching… · " + status
	}
	statusLine := spreadStyled("   "+dim.Render(status), dim.Render("Tab tabs · Space toggle · Enter review · Esc quit"), width)
	footer := []string{statusLine}
	if len(m.pending) > 0 {
		pendingText := "✨ " + strings.Join(m.pendingLines(), " ")
		footer = append(footer, "   "+lipgloss.NewStyle().Bold(true).Foreground(catMauve).Render(pendingText))
	}
	if m.searchErr != "" {
		footer = append(footer, "   "+lipgloss.NewStyle().Foreground(catRed).Render("✕ Search failed: "+m.searchErr))
	}

	afterList := 0
	if spacious {
		afterList++
	}
	available := max(m.height-len(lines)-len(footer)-afterList, 1)
	heights := make([]int, len(rows))
	for i := range rows {
		heights[i] = m.rowHeight(rows[i], width)
	}
	start := 0
	for start < m.cursor {
		used := 0
		for i := start; i <= m.cursor && i < len(heights); i++ {
			used += heights[i]
		}
		if used <= available {
			break
		}
		start++
	}
	listStart := len(lines)
	render.listStartY = listStart
	if len(rows) == 0 {
		var empty string
		switch {
		case strings.TrimSpace(m.query) != "" && m.loading:
			empty = dim.Render("⏳ Searching native metadata…")
		case m.searchErr != "":
			empty = lipgloss.NewStyle().Foreground(catRed).Render("✕ Search unavailable")
		default:
			empty = lipgloss.NewStyle().Foreground(catPeach).Render("✨ No matching packages")
		}
		lines = append(lines, "   "+empty)
	} else {
		used := 0
		for i := start; i < len(rows); i++ {
			rowLines := m.renderRowLines(rows[i], i == m.cursor, width)
			if used+len(rowLines) > available && i > start {
				break
			}
			if used+len(rowLines) > available {
				rowLines = rowLines[:max(available-used, 1)]
			}
			render.rowHits = append(render.rowHits, packageRowHit{choice: packageRowClickMsg{id: rows[i].ID, installed: rows[i].Installed, pending: m.pending[rows[i].ID]}, start: listStart + used, end: listStart + used + len(rowLines)})
			lines = append(lines, rowLines...)
			used += len(rowLines)
			if used >= available {
				break
			}
		}
		render.listCount = len(render.rowHits)
	}
	if spacious {
		lines = append(lines, "")
	}
	lines = append(lines, footer...)
	for i, line := range lines {
		lines[i] = clipWidth(line, width, "…")
	}
	render.lines = lines
	return render
}

// reviewView shows every pending package on a dedicated scrollable screen.
// The browser's single-line summary may have truncated some selected items.
func (m *PackageModel) reviewView() tea.View {
	width := max(m.width, 1)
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
	type reviewRow struct {
		install bool
		id      model.ID
	}
	var rows []reviewRow
	for _, id := range result.Install {
		rows = append(rows, reviewRow{install: true, id: id})
	}
	for _, id := range result.Remove {
		rows = append(rows, reviewRow{install: false, id: id})
	}
	lines := []string{
		"  " + packageLogo() + "  " + lipgloss.NewStyle().Bold(true).Foreground(catPink).Render("✦ Review package selections"),
		"  " + lipgloss.NewStyle().Foreground(catSubtext1).Render(fmt.Sprintf("%d to install · %d to remove", len(result.Install), len(result.Remove))),
	}
	if m.prefix != "" {
		lines = append(lines, "  "+lipgloss.NewStyle().Foreground(catOverlay1).Render(string(m.backend)+" · "+m.prefix))
	}
	if m.reviewLoading {
		lines = append(lines, "  "+lipgloss.NewStyle().Foreground(catYellow).Render("Checking removal dependencies…"))
	} else if m.reviewErr != "" {
		lines = append(lines, "  "+lipgloss.NewStyle().Foreground(catYellow).Render("Removal preview unavailable: "+m.reviewErr))
	} else if len(m.reviewReasons) > 0 {
		lines = append(lines, "  "+lipgloss.NewStyle().Foreground(catYellow).Render(fmt.Sprintf("Requested removals needing attention: %d", len(m.reviewReasons))))
	}
	if len(result.Install) > 0 && m.previewRemovals != nil && len(result.Remove) > 0 {
		lines = append(lines, "  "+lipgloss.NewStyle().Foreground(catOverlay1).Render("Removal preview uses the current inventory; rechecked after installs."))
	}
	visibleRows := max(m.height-len(lines)-2, 1)
	start := max(m.reviewCursor-visibleRows+1, 0)
	end := min(start+visibleRows, len(rows))
	for i := start; i < end; i++ {
		row := rows[i]
		bar := " "
		if i == m.reviewCursor {
			bar = lipgloss.NewStyle().Bold(true).Foreground(catPink).Render("▌")
		}
		sign := "+"
		signColor := catGreen
		if !row.install {
			sign, signColor = "-", catRed
			if m.reviewReasons[row.id] != "" {
				sign, signColor = "!", catYellow
			}
		}
		nameStyle := lipgloss.NewStyle().Foreground(catText)
		if i == m.reviewCursor {
			nameStyle = nameStyle.Bold(true).Foreground(catRosewater)
		}
		line := "  " + bar + " " +
			lipgloss.NewStyle().Foreground(signColor).Render(sign) + " " +
			packageKindEmoji(row.id.Kind) + " " +
			lipgloss.NewStyle().Foreground(catOverlay0).Render(string(row.id.Kind)) + " " +
			nameStyle.Render(row.id.Name)
		if reason := m.reviewReasons[row.id]; reason != "" {
			line += " · " + lipgloss.NewStyle().Foreground(catYellow).Render(reason)
		}
		lines = append(lines, line)
	}
	controls := "↑/↓ inspect · Enter apply · Esc edit · Ctrl+C cancel"
	if m.reviewLoading {
		controls = "↑/↓ inspect · Esc edit · Ctrl+C cancel"
	}
	lines = append(lines,
		"  "+lipgloss.NewStyle().Foreground(catOverlay1).Render(fmt.Sprintf("%d–%d of %d selected", start+1, end, len(rows))),
		"  "+lipgloss.NewStyle().Foreground(catOverlay1).Render(controls),
	)
	for i, line := range lines {
		lines[i] = clipWidth(line, width, "…")
	}
	v := tea.NewView(strings.Join(lines, "\n"))
	v.AltScreen = true
	v.BackgroundColor = catBase
	v.ForegroundColor = catText
	v.WindowTitle = "frmnt · review selections"
	v.ReportFocus = true
	return v
}

func (m *PackageModel) View() tea.View {
	if m.done {
		return tea.NewView("")
	}
	if m.review {
		return m.reviewView()
	}
	render := m.renderPackage()
	v := tea.NewView(strings.Join(render.lines, "\n"))
	v.AltScreen = true
	v.BackgroundColor = catBase
	v.ForegroundColor = catText
	v.WindowTitle = "frmnt · " + m.headingTitle()
	v.ReportFocus = true
	v.MouseMode = tea.MouseModeCellMotion
	v.OnMouse = render.onMouse
	v.Cursor = &tea.Cursor{
		Position: tea.Position{X: render.searchX, Y: render.searchY},
		Color:    catPink,
		Shape:    tea.CursorBar,
		Blink:    true,
	}
	if m.loading {
		v.ProgressBar = tea.NewProgressBar(tea.ProgressBarIndeterminate, 0)
		v.ProgramStatus = &tea.ProgramStatus{
			State:   tea.ProgramStateWorking,
			App:     "frmnt",
			Title:   "frmnt",
			Message: "Searching packages",
		}
	}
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
	// End queued/in-flight searches and removal previews, then wait for the
	// native runner before presenting any selection to the mutation caller.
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
