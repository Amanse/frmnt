package tui

import (
	"context"
	"fmt"
	"image/color"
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

const (
	packageSearchDebounce   = 200 * time.Millisecond
	packageDescribeDebounce = 140 * time.Millisecond
)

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

type packageTabClickMsg struct{ kind model.Kind }

type packageRowClickMsg struct {
	id        model.ID
	installed bool
	pending   PackageAction
}

type packageOpenReviewClickMsg struct{}

// PackageModel is a fuzzy package browser supporting local installed filtering,
// read-only native search, live metadata inspection, and pending install/remove
// staging. Navigation has no side effects; Enter returns immutable selections.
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
	scroll          int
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
	spinnerFrame    int
	spinnerActive   bool
	focused         bool
	done, cancelled bool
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

func sanitizeDetail(detail PackageDetail) PackageDetail {
	return PackageDetail{
		Description: sanitizeText(detail.Description),
		Developer:   sanitizeText(detail.Developer),
	}
}

func sanitizeChoice(choice PackageChoice) PackageChoice {
	choice.Version = sanitizeText(choice.Version)
	detail := sanitizeDetail(PackageDetail{
		Description: choice.Description,
		Developer:   choice.Developer,
	})
	choice.Description, choice.Developer = detail.Description, detail.Developer
	return choice
}

// NewPackages creates a package browser model. Installed choices are
// normalized, deduplicated, and sorted for stable rendering.
func NewPackages(opts PackageOptions) *PackageModel {
	m := &PackageModel{
		title:           sanitizeText(opts.Title),
		backend:         model.Backend(sanitizeText(string(opts.Backend))),
		prefix:          sanitizeText(opts.Prefix),
		verified:        opts.Verified,
		notice:          sanitizeText(opts.Notice),
		query:           sanitizeText(opts.Query),
		kind:            model.Kind(sanitizeText(string(opts.Kind))),
		width:           100,
		height:          28,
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

func (m *PackageModel) isBusy() bool {
	return m.loading || m.reviewLoading || len(m.describeLoading) > 0
}

func (m *PackageModel) ensureSpinner() tea.Cmd {
	if !m.isBusy() || m.spinnerActive {
		return nil
	}
	m.spinnerActive = true
	return scheduleSpinnerTick()
}

func (m *PackageModel) Init() tea.Cmd {
	var cmds []tea.Cmd
	if strings.TrimSpace(m.query) != "" && m.search != nil {
		cmds = append(cmds, m.scheduleSearch())
	}
	if cmd := m.scheduleDescribe(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.ensureSpinner(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	return tea.Batch(cmds...)
}

func (m *PackageModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.clampCursor()
	case spinnerTickMsg:
		if !m.isBusy() || m.done {
			m.spinnerActive = false
			return m, nil
		}
		m.spinnerFrame = (m.spinnerFrame + 1) % len(spinnerFrames)
		return m, scheduleSpinnerTick()
	case tea.KeyPressMsg:
		before := m.selectedID()
		quit, cmd := m.key(msg.String())
		if quit {
			m.cancelDescribe()
			return m, tea.Quit
		}
		if m.selectedID() != before {
			cmd = tea.Batch(cmd, m.scheduleDescribe())
		}
		cmd = tea.Batch(cmd, m.ensureSpinner())
		return m, cmd
	case packageReviewResultMsg:
		if m.review && msg.seq == m.reviewSeq {
			m.reviewLoading = false
			m.reviewCancel = nil
			m.reviewReasons = make(map[model.ID]string)
			if msg.err != nil {
				m.reviewErr = sanitizeText(msg.err.Error())
			} else {
				for id, reason := range msg.reasons {
					if m.pending[id] == PackageRemove {
						m.reviewReasons[id] = sanitizeText(reason)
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
		fetch := func() tea.Msg {
			cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			detail, err := describe(cctx, id)
			return packageDescribeResultMsg{id: id, detail: detail, err: err}
		}
		return m, tea.Batch(fetch, m.ensureSpinner())
	case packageDescribeResultMsg:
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
		runSearch := func() tea.Msg {
			defer cancel()
			m.searchLock.Lock()
			defer m.searchLock.Unlock()
			if err := cctx.Err(); err != nil {
				return packageSearchResultMsg{seq: seq, query: query, kind: kind, err: err}
			}
			choices, err := search(cctx, query, kind)
			return packageSearchResultMsg{seq: seq, query: query, kind: kind, choices: choices, err: err}
		}
		return m, tea.Batch(runSearch, m.ensureSpinner())
	case packageSearchResultMsg:
		if msg.seq != m.searchSeq || msg.query != m.query || msg.kind != m.kind {
			return m, nil
		}
		before := m.selectedID()
		m.cancelSearch()
		m.loading = false
		if msg.err != nil {
			m.searchErr = sanitizeText(msg.err.Error())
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
		if text := sanitizeText(msg.Content); text != "" {
			m.query = sanitizeText(m.query + text)
			m.cursor = 0
			m.scroll = 0
			return m, tea.Batch(m.queryChanged(), m.ensureSpinner())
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
			return m, tea.Batch(cmd, m.ensureSpinner())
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
	case packageOpenReviewClickMsg:
		if !m.done && !m.review && len(m.pending) > 0 {
			m.invalidateSearch()
			m.review = true
			m.reviewCursor = 0
			return m, tea.Batch(m.startRemovalPreview(), m.ensureSpinner())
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

func (m *PackageModel) cancelDescribe() {
	m.describeSeq++
	m.describePending = model.ID{}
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
	if rows == 0 {
		return nil
	}
	target := m.cursor + delta
	if target < 0 {
		target = 0
	}
	if target >= rows {
		target = rows - 1
	}
	m.cursor = target
	return nil
}

func (m *PackageModel) setKind(kind model.Kind) tea.Cmd {
	if m.kind == kind {
		return nil
	}
	m.kind = kind
	m.cursor = 0
	m.scroll = 0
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
	baseCtx := m.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(baseCtx, 30*time.Second)
	m.reviewCancel = cancel
	m.reviewLoading = true
	seq, preview := m.reviewSeq, m.previewRemovals
	return func() tea.Msg {
		defer cancel()
		m.searchLock.Lock()
		defer m.searchLock.Unlock()
		if err := ctx.Err(); err != nil {
			return packageReviewResultMsg{seq: seq, err: err}
		}
		reasons, err := preview(ctx, removals)
		return packageReviewResultMsg{seq: seq, reasons: reasons, err: err}
	}
}

type stagedItem struct {
	id      model.ID
	install bool
}

func (m *PackageModel) stagedItems() (items []stagedItem, installs int, removes int) {
	var ins, rem []model.ID
	for id, action := range m.pending {
		switch action {
		case PackageInstall:
			ins = append(ins, id)
		case PackageRemove:
			rem = append(rem, id)
		}
	}
	sort.Slice(ins, func(i, j int) bool { return lessPackageID(ins[i], ins[j]) })
	sort.Slice(rem, func(i, j int) bool { return lessPackageID(rem[i], rem[j]) })
	items = make([]stagedItem, 0, len(ins)+len(rem))
	for _, id := range ins {
		items = append(items, stagedItem{id: id, install: true})
	}
	for _, id := range rem {
		items = append(items, stagedItem{id: id, install: false})
	}
	return items, len(ins), len(rem)
}

func (m *PackageModel) key(key string) (bool, tea.Cmd) {
	if m.done {
		return true, nil
	}
	if key == "ctrl+c" {
		m.cancelSearch()
		m.cancelRemovalPreview()
		m.cancelled = true
		m.done = true
		return true, nil
	}
	if m.review {
		items, _, _ := m.stagedItems()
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
			if m.reviewCursor+1 < len(items) {
				m.reviewCursor++
			}
		case "pgup":
			m.reviewCursor = max(m.reviewCursor-6, 0)
		case "pgdown":
			if len(items) > 0 {
				m.reviewCursor = min(m.reviewCursor+6, len(items)-1)
			}
		case "home":
			m.reviewCursor = 0
		case "end":
			if len(items) > 0 {
				m.reviewCursor = len(items) - 1
			}
		case "x", "space", " ", "backspace":
			if m.reviewCursor >= 0 && m.reviewCursor < len(items) {
				target := items[m.reviewCursor]
				delete(m.pending, target.id)
				delete(m.reviewReasons, target.id)
				if len(m.pending) == 0 {
					m.cancelRemovalPreview()
					m.review = false
					return false, m.queryChanged()
				}
				if m.reviewCursor >= len(m.pending) {
					m.reviewCursor = len(m.pending) - 1
				}
				if !target.install {
					return false, m.startRemovalPreview()
				}
			}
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
	case "pgup":
		m.cursor = max(m.cursor-8, 0)
	case "pgdown":
		if n := len(m.visible()); n > 0 {
			m.cursor = min(m.cursor+8, n-1)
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
			m.scroll = 0
			return false, m.queryChanged()
		}
	case "ctrl+u":
		if m.query != "" {
			m.query = ""
			m.cursor = 0
			m.scroll = 0
			return false, m.queryChanged()
		}
	case "ctrl+x":
		if len(m.pending) > 0 {
			clear(m.pending)
		}
	default:
		if utf8.RuneCountInString(key) == 1 {
			r, _ := utf8.DecodeRuneInString(key)
			if unicode.IsPrint(r) && sanitizeText(key) != "" {
				m.query = sanitizeText(m.query + key)
				m.cursor = 0
				m.scroll = 0
				return false, m.queryChanged()
			}
		}
	}
	m.clampCursor()
	return false, nil
}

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
		m.scroll = 0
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

func (m *PackageModel) choiceDetail(choice PackageChoice) PackageDetail {
	if detail, ok := m.details[choice.ID]; ok && !detail.empty() {
		return detail
	}
	return PackageDetail{
		Description: strings.TrimSpace(choice.Description),
		Developer:   strings.TrimSpace(choice.Developer),
	}
}

func (m *PackageModel) headingTitle() string {
	if t := strings.TrimSpace(m.title); t != "" {
		return strings.ToLower(t)
	}
	return "package studio"
}

// --- Rendering & Hitboxes ---

type packageTab struct {
	kind  model.Kind
	label string
	short string
}

var packageTabItems = []packageTab{
	{kind: "", label: "All", short: "All"},
	{kind: model.Formula, label: "Formulae", short: "Fml"},
	{kind: model.Cask, label: "Casks", short: "Csk"},
	{kind: model.Tap, label: "Taps", short: "Tap"},
}

type packageTabHit struct {
	kind       model.Kind
	start, end int
}

type packageRowHit struct {
	choice packageRowClickMsg
	xStart int
	xEnd   int
	yStart int
	yEnd   int
}

type packageRectHit struct {
	xStart, xEnd int
	yStart, yEnd int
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
	reviewHit  *packageRectHit
}

// onMouse resolves clicks against the exact frame that was drawn to screen,
// protecting against async layout changes shifting package coordinates.
func (r packageRender) onMouse(msg tea.MouseMsg) tea.Cmd {
	click, ok := msg.(tea.MouseClickMsg)
	if !ok || click.Button != tea.MouseLeft || click.X < 0 || click.X >= r.width {
		return nil
	}
	if click.Y == r.tabsY {
		for _, hit := range r.tabs {
			if click.X >= hit.start && click.X < hit.end {
				kind := hit.kind
				return func() tea.Msg { return packageTabClickMsg{kind: kind} }
			}
		}
	}
	if r.reviewHit != nil &&
		click.Y >= r.reviewHit.yStart && click.Y < r.reviewHit.yEnd &&
		click.X >= r.reviewHit.xStart && click.X < r.reviewHit.xEnd {
		return func() tea.Msg { return packageOpenReviewClickMsg{} }
	}
	for _, hit := range r.rowHits {
		if click.Y >= hit.yStart && click.Y < hit.yEnd && click.X >= hit.xStart && click.X < hit.xEnd {
			choice := hit.choice
			return func() tea.Msg { return choice }
		}
	}
	return nil
}

func (m *PackageModel) renderHeader(width int) string {
	left := " " + renderBrandMark(m.focused)
	if width >= 46 {
		left += lipgloss.NewStyle().Foreground(colorFaint).Render("  ·  ") +
			lipgloss.NewStyle().Foreground(colorSubtext).Render(m.headingTitle())
	}
	var badges []string
	if m.backend != "" && width >= 44 {
		label := string(m.backend)
		if m.prefix != "" && width >= 88 {
			label += " · " + m.prefix
		}
		badges = append(badges, renderPill(label, colorPinkBlush, colorPillBg, false))
	}
	if width >= 66 {
		if m.verified {
			badges = append(badges, renderPill("● verified", colorTeal, colorMintBg, false))
		} else {
			badges = append(badges, renderPill("▲ unverified", colorAmber, colorAmberBg, true))
		}
	}
	if len(m.pending) > 0 {
		_, ins, rem := m.stagedItems()
		var parts []string
		if ins > 0 {
			parts = append(parts, fmt.Sprintf("+%d", ins))
		}
		if rem > 0 {
			parts = append(parts, fmt.Sprintf("−%d", rem))
		}
		badges = append(badges, renderPill(strings.Join(parts, " "), colorInk, colorPink, true))
	}
	right := strings.Join(badges, " ")
	if right != "" {
		right += " "
	}
	return spreadStyled(left, right, width)
}

func (m *PackageModel) buildTabStrip(maxWidth int, xOffset int) (string, []packageTabHit) {
	type tabFmt struct {
		sep       string
		padded    bool
		showCount bool
		short     bool
	}
	formats := []tabFmt{
		{sep: " ", padded: true, showCount: true, short: false},
		{sep: " ", padded: false, showCount: true, short: false},
		{sep: " ", padded: false, showCount: false, short: false},
		{sep: " ", padded: false, showCount: false, short: true},
	}
	renderOne := func(t packageTab, f tabFmt) string {
		label := t.label
		if f.short {
			label = t.short
		}
		if f.showCount {
			label = fmt.Sprintf("%s %d", label, m.countForKind(t.kind))
		}
		active := t.kind == m.kind
		if f.padded {
			if active {
				return renderPill(label, colorInk, colorPink, true)
			}
			return renderPill(label, colorSubtext, colorPillBg, false)
		}
		if active {
			return lipgloss.NewStyle().Bold(true).Foreground(colorPink).Underline(true).Render(label)
		}
		return lipgloss.NewStyle().Foreground(colorMuted).Render(label)
	}
	chosen := formats[len(formats)-1]
	for _, f := range formats {
		total := 0
		for i, t := range packageTabItems {
			if i > 0 {
				total += ansi.StringWidth(f.sep)
			}
			total += ansi.StringWidth(renderOne(t, f))
		}
		if total <= maxWidth {
			chosen = f
			break
		}
	}
	var b strings.Builder
	x := xOffset
	hits := make([]packageTabHit, 0, len(packageTabItems))
	for i, t := range packageTabItems {
		if i > 0 {
			b.WriteString(chosen.sep)
			x += ansi.StringWidth(chosen.sep)
		}
		seg := renderOne(t, chosen)
		w := ansi.StringWidth(seg)
		hits = append(hits, packageTabHit{kind: t.kind, start: x, end: x + w})
		b.WriteString(seg)
		x += w
	}
	return b.String(), hits
}

func (m *PackageModel) renderSearchField(avail int, bg color.Color) (rendered string, cursorOffset int) {
	iconStyle := lipgloss.NewStyle().Bold(true).Foreground(colorPink)
	if !m.focused {
		iconStyle = lipgloss.NewStyle().Foreground(colorMuted)
	}
	if bg != nil {
		iconStyle = iconStyle.Background(bg)
	}
	icon := iconStyle.Render("⌕")
	gap := "  "
	if bg != nil {
		gap = lipgloss.NewStyle().Background(bg).Render("  ")
	}
	prefix := icon + gap
	prefixW := ansi.StringWidth(prefix)
	fieldW := max(avail-prefixW-1, 1)
	if m.query == "" {
		phStyle := lipgloss.NewStyle().Foreground(colorFaint).Italic(true)
		if bg != nil {
			phStyle = phStyle.Background(bg)
		}
		ph := clipWidth("Search installed & Homebrew packages…", fieldW, "…")
		return prefix + phStyle.Render(ph), prefixW
	}
	qStyle := lipgloss.NewStyle().Bold(true).Foreground(colorText)
	if bg != nil {
		qStyle = qStyle.Background(bg)
	}
	display := clipTail(m.query, fieldW)
	return prefix + qStyle.Render(display), prefixW + ansi.StringWidth(display)
}

func (m *PackageModel) renderAlertBanner(width int) []string {
	var out []string
	if !m.verified {
		msg := lipgloss.NewStyle().Foreground(colorAmber).Render(" ▲ ") +
			lipgloss.NewStyle().Foreground(colorAmber).Render("Inventory is not independently verified; destructive changes are blocked")
		out = append(out, clipWidth(msg, width, "…"))
	}
	if m.notice != "" {
		msg := lipgloss.NewStyle().Bold(true).Foreground(colorPinkSoft).Render(" ◆ ") +
			lipgloss.NewStyle().Foreground(colorSubtext).Render(m.notice)
		out = append(out, clipWidth(msg, width, "…"))
	}
	if m.searchErr != "" {
		msg := lipgloss.NewStyle().Bold(true).Foreground(colorCoral).Render(" ✕ ") +
			lipgloss.NewStyle().Foreground(colorCoral).Render("Search failed: "+m.searchErr)
		out = append(out, clipWidth(msg, width, "…"))
	}
	return out
}

func (m *PackageModel) statusBadge(choice PackageChoice, compact bool, bg color.Color) (glyph string, glyphColor color.Color, tag string, tagFg, tagBg color.Color) {
	action := m.pending[choice.ID]
	switch {
	case action == PackageInstall:
		if compact {
			return "+", colorMint, "+add", colorMint, colorMintBg
		}
		return "+", colorMint, "+ install", colorMint, colorMintBg
	case action == PackageRemove:
		if compact {
			return "−", colorCoral, "−del", colorCoral, colorCoralBg
		}
		return "−", colorCoral, "− remove", colorCoral, colorCoralBg
	case choice.Installed:
		if compact {
			return "●", colorTeal, "inst", colorTeal, bg
		}
		return "●", colorTeal, "installed", colorTeal, bg
	default:
		if compact {
			return "○", colorMuted, "avail", colorMuted, bg
		}
		return "○", colorMuted, "available", colorMuted, bg
	}
}

// formatInlineDetail builds a single-line "description · developer" snippet
// fitting within avail cells, trimming only description first so developer
// stays visible whenever possible.
func formatInlineDetail(detail PackageDetail, avail int, bg color.Color) string {
	if detail.empty() || avail < 6 {
		return ""
	}
	mk := func(fg color.Color) lipgloss.Style {
		st := lipgloss.NewStyle().Foreground(fg)
		if bg != nil {
			st = st.Background(bg)
		}
		return st
	}
	sep := mk(colorFaint).Render(" · ")
	descSt := mk(colorMuted)
	devSt := mk(colorPinkSoft).Italic(true)

	switch {
	case detail.Description != "" && detail.Developer != "":
		devW := ansi.StringWidth(detail.Developer)
		// Need room for at least 4 chars of description + " · " + developer.
		if descAvail := avail - 3 - devW; descAvail >= 4 {
			return descSt.Render(clipWidth(detail.Description, descAvail, "…")) + sep + devSt.Render(detail.Developer)
		}
		// Tight space: keep the developer name visible.
		return devSt.Render(clipWidth(detail.Developer, avail, "…"))
	case detail.Description != "":
		return descSt.Render(clipWidth(detail.Description, avail, "…"))
	default:
		return devSt.Render(clipWidth(detail.Developer, avail, "…"))
	}
}

// renderStudioRow renders one single-line studio row for the package list,
// including cached/loaded 1-line "description · developer" metadata inline
// whenever horizontal space permits.
func (m *PackageModel) renderStudioRow(choice PackageChoice, selected bool, width int) string {
	var rowBg color.Color
	if selected {
		rowBg = colorRowActive
	}
	mkStyle := func(fg color.Color) lipgloss.Style {
		st := lipgloss.NewStyle().Foreground(fg)
		if rowBg != nil {
			st = st.Background(rowBg)
		}
		return st
	}
	bar := mkStyle(colorFaint).Render(" ")
	if selected {
		bar = mkStyle(colorPink).Bold(true).Render("▎")
	}
	glyph, glyphFg, tagText, tagFg, tagBg := m.statusBadge(choice, width < 44, rowBg)
	sp := mkStyle(colorText).Render(" ")
	nameBase := mkStyle(colorText)
	nameMatch := mkStyle(colorPink).Bold(true).Underline(true)
	if selected {
		nameBase = mkStyle(colorPinkBlush).Bold(true)
		nameMatch = mkStyle(colorPink).Bold(true).Underline(true)
	}
	name := highlightFuzzy(m.query, sanitizeText(choice.ID.Name), nameBase, nameMatch)

	left := bar + sp + mkStyle(glyphFg).Bold(true).Render(glyph) + sp + kindBadge(choice.ID.Kind, rowBg) + sp + sp + name
	if choice.Version != "" && width >= 42 {
		left += sp + mkStyle(colorFaint).Render(choice.Version)
	}

	var right string
	if m.pending[choice.ID] != PackageNone {
		right = renderPill(tagText, tagFg, tagBg, true)
	} else {
		right = mkStyle(tagFg).Render(tagText)
	}

	// Append 1-line inline description · developer when metadata is present.
	if detail := m.choiceDetail(choice); !detail.empty() {
		sep := mkStyle(colorFaint).Render(" · ")
		sepW := ansi.StringWidth(sep)
		usedW := ansi.StringWidth(left) + ansi.StringWidth(right) + 2 // 2-cell gap before right tag
		avail := width - usedW - sepW
		if inline := formatInlineDetail(detail, avail, rowBg); inline != "" {
			left += sep + inline
		}
	}

	return spreadRowBg(left, right, width, rowBg)
}

// mediumRowHeight computes whether choice needs 1 or 2 lines in Medium layout
// without allocating styled lipgloss strings.
func (m *PackageModel) mediumRowHeight(choice PackageChoice, width int) int {
	detail := m.choiceDetail(choice)
	if detail.empty() || width < 40 {
		return 1
	}
	_, _, tagText, _, _ := m.statusBadge(choice, width < 44, nil)
	rightW := ansi.StringWidth(tagText)
	if m.pending[choice.ID] != PackageNone {
		rightW += 2 // pill horizontal padding
	}
	// bar(1) + sp(1) + glyph(1) + sp(1) + kind(3) + sp(2) = 9
	headW := 9 + ansi.StringWidth(sanitizeText(choice.ID.Name))
	if choice.Version != "" && width >= 42 {
		headW += 1 + ansi.StringWidth(choice.Version)
	}
	metaW := ansi.StringWidth(detail.Description)
	if detail.Description != "" && detail.Developer != "" {
		metaW += 3 + ansi.StringWidth(detail.Developer)
	} else if detail.Developer != "" {
		metaW = ansi.StringWidth(detail.Developer)
	}
	if headW+3+metaW+2+rightW <= width {
		return 1
	}
	return 2
}

// renderMediumRow renders a 1-line inline row when description · developer
// fits comfortably, or wraps metadata cleanly onto an indented second line.
func (m *PackageModel) renderMediumRow(choice PackageChoice, selected bool, width int) []string {
	if m.mediumRowHeight(choice, width) == 1 {
		return []string{m.renderStudioRow(choice, selected, width)}
	}
	detail := m.choiceDetail(choice)
	var rowBg color.Color
	if selected {
		rowBg = colorRowActive
	}
	mkStyle := func(fg color.Color) lipgloss.Style {
		st := lipgloss.NewStyle().Foreground(fg)
		if rowBg != nil {
			st = st.Background(rowBg)
		}
		return st
	}
	bar := mkStyle(colorFaint).Render(" ")
	if selected {
		bar = mkStyle(colorPink).Bold(true).Render("▎")
	}
	glyph, glyphFg, tagText, tagFg, tagBg := m.statusBadge(choice, width < 44, rowBg)
	sp := mkStyle(colorText).Render(" ")
	nameBase := mkStyle(colorText)
	nameMatch := mkStyle(colorPink).Bold(true).Underline(true)
	if selected {
		nameBase = mkStyle(colorPinkBlush).Bold(true)
		nameMatch = mkStyle(colorPink).Bold(true).Underline(true)
	}
	name := highlightFuzzy(m.query, sanitizeText(choice.ID.Name), nameBase, nameMatch)
	head := bar + sp + mkStyle(glyphFg).Bold(true).Render(glyph) + sp + kindBadge(choice.ID.Kind, rowBg) + sp + sp + name
	if choice.Version != "" && width >= 42 {
		head += sp + mkStyle(colorFaint).Render(choice.Version)
	}
	var right string
	if m.pending[choice.ID] != PackageNone {
		right = renderPill(tagText, tagFg, tagBg, true)
	} else {
		right = mkStyle(tagFg).Render(tagText)
	}

	first := spreadRowBg(head, right, width, rowBg)
	bar2 := mkStyle(colorFaint).Render(" ")
	if selected {
		bar2 = mkStyle(colorPinkSoft).Render("▎")
	}
	indent := bar2 + mkStyle(colorText).Render("       ")
	avail := max(width-ansi.StringWidth(indent)-1, 6)
	meta := formatInlineDetail(detail, avail, rowBg)
	second := indent + meta
	if rowBg != nil {
		second = fillRow(second, width, rowBg)
	} else {
		second = padRight(second, width)
	}
	return []string{first, second}
}

func (m *PackageModel) renderInspectorCard(width, height int) []string {
	innerW := max(width-4, 4)
	bodyH := max(height-2, 1)
	rows := m.visible()
	var body []string
	if len(rows) == 0 || m.cursor < 0 || m.cursor >= len(rows) {
		body = append(body, "")
		body = append(body, lipgloss.NewStyle().Foreground(colorMuted).Italic(true).Render("Select a package to inspect"))
	} else {
		choice := rows[m.cursor]
		detail := m.choiceDetail(choice)
		// Title line
		body = append(body, lipgloss.NewStyle().Bold(true).Foreground(colorPinkBlush).Render(clipWidth(choice.ID.Name, innerW, "…")))
		// Kind + version + status pills
		var pills []string
		_, kfg := kindMeta(choice.ID.Kind)
		pills = append(pills, renderPill(kindFullLabel(choice.ID.Kind), kfg, colorPillBg, false))
		if choice.Version != "" {
			pills = append(pills, renderPill("v"+strings.TrimPrefix(choice.Version, "v"), colorSubtext, colorPillBg, false))
		}
		_, _, tag, tfg, tbg := m.statusBadge(choice, false, colorPillBg)
		pills = append(pills, renderPill(tag, tfg, tbg, m.pending[choice.ID] != PackageNone))
		body = append(body, clipWidth(strings.Join(pills, " "), innerW, "…"))

		if bodyH >= 5 {
			body = append(body, lipgloss.NewStyle().Foreground(colorBorderMuted).Render(strings.Repeat("─", innerW)))
		}

		// Description or loading spinner
		maxDescLines := max(bodyH-len(body)-2, 1)
		switch {
		case detail.Description != "":
			for _, ln := range wrapWords(detail.Description, innerW, maxDescLines) {
				body = append(body, lipgloss.NewStyle().Foreground(colorText).Render(ln))
			}
		case m.describeLoading[choice.ID]:
			spin := lipgloss.NewStyle().Foreground(colorPink).Render(spinnerGlyph(m.spinnerFrame))
			body = append(body, spin+" "+lipgloss.NewStyle().Foreground(colorMuted).Italic(true).Render("Fetching metadata…"))
		default:
			body = append(body, lipgloss.NewStyle().Foreground(colorFaint).Italic(true).Render("No description available"))
		}

		// Publisher line
		if detail.Developer != "" && len(body) < bodyH-1 {
			pub := lipgloss.NewStyle().Foreground(colorMuted).Render("Publisher  ") +
				lipgloss.NewStyle().Foreground(colorPinkSoft).Render(detail.Developer)
			body = append(body, clipWidth(pub, innerW, "…"))
		}

		// Pin action hint to bottom of inspector card when space permits
		if len(body) < bodyH {
			for len(body) < bodyH-1 {
				body = append(body, "")
			}
			var hint string
			switch {
			case m.pending[choice.ID] == PackageInstall:
				hint = renderKeyHint("Space", "unstage install")
			case m.pending[choice.ID] == PackageRemove:
				hint = renderKeyHint("Space", "unstage uninstall")
			case choice.Installed:
				hint = renderKeyHint("Space", "stage uninstall")
			default:
				hint = renderKeyHint("Space", "stage install")
			}
			body = append(body, hint)
		}
	}
	return renderPanel(panelSpec{
		title:       "Inspector",
		body:        body,
		width:       width,
		height:      height,
		borderColor: colorBorder,
		titleColor:  colorPinkSoft,
		padX:        1,
	})
}

func (m *PackageModel) renderStagedCard(width, height int, originX, originY int) ([]string, *packageRectHit) {
	innerW := max(width-4, 4)
	bodyH := max(height-2, 1)
	items, ins, rem := m.stagedItems()

	borderCol := colorBorder
	rightTitle := lipgloss.NewStyle().Foreground(colorMuted).Render("empty")
	if len(items) > 0 {
		borderCol = colorPinkBorder
		var counts []string
		if ins > 0 {
			counts = append(counts, lipgloss.NewStyle().Bold(true).Foreground(colorMint).Render(fmt.Sprintf("+%d", ins)))
		}
		if rem > 0 {
			counts = append(counts, lipgloss.NewStyle().Bold(true).Foreground(colorCoral).Render(fmt.Sprintf("−%d", rem)))
		}
		rightTitle = strings.Join(counts, " ")
	}

	var body []string
	var ctaHit *packageRectHit
	if len(items) == 0 {
		body = append(body, lipgloss.NewStyle().Foreground(colorMuted).Render("No changes staged yet"))
		if bodyH >= 2 {
			body = append(body, lipgloss.NewStyle().Foreground(colorFaint).Render("Press Space on any package"))
		}
	} else if bodyH == 1 {
		ctaText := fmt.Sprintf(" %d staged · ↵ Review ", len(items))
		if ansi.StringWidth(ctaText) > innerW {
			ctaText = " ↵ Review "
		}
		cta := lipgloss.NewStyle().Bold(true).Foreground(colorInk).Background(colorPink).Render(ctaText)
		body = append(body, cta)
		ctaY := originY + 1
		ctaHit = &packageRectHit{
			xStart: originX + 2,
			xEnd:   originX + 2 + ansi.StringWidth(cta),
			yStart: ctaY,
			yEnd:   ctaY + 1,
		}
	} else {
		listMax := bodyH - 1
		if bodyH >= 3 {
			listMax = bodyH - 2 // reserve 1 blank/spacer + 1 CTA row
		}
		shown := min(len(items), listMax)
		overflow := len(items) - shown
		if overflow > 0 && shown > 1 {
			shown--
			overflow = len(items) - shown
		}
		for i := 0; i < shown; i++ {
			it := items[i]
			sign := lipgloss.NewStyle().Bold(true).Foreground(colorMint).Render("+")
			if !it.install {
				sign = lipgloss.NewStyle().Bold(true).Foreground(colorCoral).Render("−")
			}
			line := sign + " " + kindBadge(it.id.Kind, nil) + " " + lipgloss.NewStyle().Foreground(colorText).Render(it.id.Name)
			body = append(body, clipWidth(line, innerW, "…"))
		}
		if overflow > 0 && len(body) < bodyH-1 {
			body = append(body, lipgloss.NewStyle().Foreground(colorMuted).Italic(true).Render(fmt.Sprintf("  +%d more staged…", overflow)))
		}
		for len(body) < bodyH-1 {
			body = append(body, "")
		}
		ctaText := " ↵ Enter · Review & apply "
		if ansi.StringWidth(ctaText) > innerW {
			ctaText = " ↵ Review "
		}
		cta := lipgloss.NewStyle().Bold(true).Foreground(colorInk).Background(colorPink).Render(ctaText)
		body = append(body, cta)
		ctaY := originY + 1 + len(body) - 1
		ctaHit = &packageRectHit{
			xStart: originX + 2,
			xEnd:   originX + 2 + ansi.StringWidth(cta),
			yStart: ctaY,
			yEnd:   ctaY + 1,
		}
	}

	panel := renderPanel(panelSpec{
		title:       "Staged",
		rightTitle:  rightTitle,
		body:        body,
		width:       width,
		height:      height,
		borderColor: borderCol,
		titleColor:  colorPink,
		padX:        1,
	})
	return panel, ctaHit
}

func (m *PackageModel) renderFooter(width int, shown int) string {
	var right string
	if m.loading {
		spin := lipgloss.NewStyle().Foreground(colorPink).Render(spinnerGlyph(m.spinnerFrame))
		right = spin + " " + lipgloss.NewStyle().Foreground(colorPinkSoft).Render("Searching…") + " "
	} else {
		right = lipgloss.NewStyle().Foreground(colorMuted).Render(fmt.Sprintf("%d shown · %d staged ", shown, len(m.pending)))
	}
	rightW := ansi.StringWidth(right)
	avail := max(width-rightW-3, 10)

	fullHints := []string{
		renderKeyHint("↑↓", "move"),
		renderKeyHint("Space", "stage"),
		renderKeyHint("Tab", "filter"),
		renderKeyHint("Ctrl+U", "clear"),
	}
	if len(m.pending) > 0 {
		fullHints = append(fullHints, renderKeyHint("Ctrl+X", "reset"))
	}
	fullHints = append(fullHints, renderKeyHint("↵", "review"), renderKeyHint("Esc", "quit"))

	medHints := []string{
		renderKeyHint("↑↓", "move"),
		renderKeyHint("Space", "stage"),
		renderKeyHint("Tab", "filter"),
		renderKeyHint("↵", "review"),
		renderKeyHint("Esc", "quit"),
	}
	shortHints := []string{
		renderKeyHint("Space", "stage"),
		renderKeyHint("↵", "review"),
		renderKeyHint("Esc", "quit"),
	}

	sep := lipgloss.NewStyle().Foreground(colorFaint).Render(" · ")
	candidates := [][]string{fullHints, medHints, shortHints}
	left := " " + strings.Join(shortHints, sep)
	for _, set := range candidates {
		line := " " + strings.Join(set, sep)
		if ansi.StringWidth(line) <= avail {
			left = line
			break
		}
	}
	return spreadStyled(left, right, width)
}

func (m *PackageModel) renderPackage() packageRender {
	width := max(m.width, 1)
	height := max(m.height, 1)
	alerts := len(m.renderAlertBanner(width))

	// Ensure chrome + alerts + panels always fit inside terminal height.
	if width >= 96 && height >= 11+alerts {
		return m.renderStudioLayout(width, height)
	}
	extraFooter := 0
	if len(m.pending) > 0 {
		extraFooter = 1
	}
	if width >= 56 && height >= 10+alerts+extraFooter {
		return m.renderMediumLayout(width, height)
	}
	return m.renderCompactLayout(width, height)
}

// renderStudioLayout builds the full split-pane pink-accented studio UI for
// wide terminals (>= 96x14).
func (m *PackageModel) renderStudioLayout(width, height int) packageRender {
	render := packageRender{width: width, tabsY: -1, searchY: -1, listStartY: -1}
	var lines []string

	// 1. Header
	lines = append(lines, m.renderHeader(width))

	// 2. Unified Command Bar (search left + clickable pink filter pills right)
	cmdInnerW := width - 4 // border (2) + padX (2)
	tabsMaxW := min(cmdInnerW/2+4, 52)
	// Measure tabs first so we know exact right-aligned X offset.
	tabsPreview, _ := m.buildTabStrip(tabsMaxW, 0)
	tabsW := ansi.StringWidth(tabsPreview)
	searchAvail := max(cmdInnerW-tabsW-2, 16)
	searchRendered, cursorOffset := m.renderSearchField(searchAvail, colorPanelRaised)
	tabsStartX := 2 + (cmdInnerW - tabsW) // border(1)+pad(1) + right-align offset
	tabsRendered, tabHits := m.buildTabStrip(tabsMaxW, tabsStartX)
	cmdBody := spreadRowBg(searchRendered, tabsRendered, cmdInnerW, colorPanelRaised)

	cmdBorder := colorBorder
	if m.focused {
		cmdBorder = colorPinkBorder
	}
	cmdPanel := renderPanel(panelSpec{
		body:        []string{cmdBody},
		width:       width,
		height:      3,
		borderColor: cmdBorder,
		bg:          colorPanelRaised,
		padX:        1,
	})
	render.searchY = len(lines) + 1
	render.searchX = min(2+cursorOffset, width-2)
	render.tabsY = len(lines) + 1
	render.tabs = tabHits
	lines = append(lines, cmdPanel...)

	// 3. Optional Alerts
	lines = append(lines, m.renderAlertBanner(width)...)

	// 4. Split Workspace: Left Catalogue (~62%) + Right Inspector & Staged (~38%)
	rows := m.visible()
	footerLine := m.renderFooter(width, len(rows))
	bodyH := max(height-len(lines)-1, 5) // reserve 1 line for footer

	const gutter = " "
	rightW := max(min((width*33)/100, 42), 30)
	leftW := max(width-rightW-1, 36)

	// Left panel list viewport
	listBodyH := max(bodyH-2, 1)
	listContentW := max(leftW-4-2, 8) // border(2) + padX(2) + gap(1) + scrollbar(1)
	listStartY := len(lines) + 1
	render.listStartY = listStartY

	start := scrollWindow(m.cursor, m.scroll, len(rows), listBodyH)
	m.scroll = start

	scrollRail := renderScrollbar(len(rows), listBodyH, start, listBodyH)
	var listBody []string
	if len(rows) == 0 {
		listBody = append(listBody, "")
		listBody = append(listBody, "  "+m.emptyListMessage())
	} else {
		end := min(start+listBodyH, len(rows))
		for i := start; i < end; i++ {
			rowStr := m.renderStudioRow(rows[i], i == m.cursor, listContentW)
			railCell := scrollRail[i-start]
			listBody = append(listBody, padRight(rowStr, listContentW)+" "+railCell)
			rowY := listStartY + (i - start)
			render.rowHits = append(render.rowHits, packageRowHit{
				choice: packageRowClickMsg{
					id:        rows[i].ID,
					installed: rows[i].Installed,
					pending:   m.pending[rows[i].ID],
				},
				xStart: 1,
				xEnd:   max(leftW-4, 2),
				yStart: rowY,
				yEnd:   rowY + 1,
			})
		}
		render.listCount = len(render.rowHits)
	}

	leftTitle := "Packages"
	switch m.kind {
	case "":
		leftTitle = "Packages"
	case model.Formula:
		leftTitle = "Formulae"
	case model.Cask:
		leftTitle = "Casks"
	case model.Tap:
		leftTitle = "Taps"
	default:
		leftTitle = kindFullLabel(m.kind)
	}
	leftRight := ""
	if m.loading {
		leftRight = lipgloss.NewStyle().Foreground(colorPink).Render(spinnerGlyph(m.spinnerFrame) + " searching")
	} else if len(rows) > 0 {
		leftRight = lipgloss.NewStyle().Foreground(colorMuted).Render(fmt.Sprintf("%d/%d", m.cursor+1, len(rows)))
	} else {
		leftRight = lipgloss.NewStyle().Foreground(colorMuted).Render("0 items")
	}

	leftPanel := renderPanel(panelSpec{
		title:       leftTitle,
		rightTitle:  leftRight,
		body:        listBody,
		width:       leftW,
		height:      bodyH,
		borderColor: colorBorder,
		titleColor:  colorPinkSoft,
		padX:        1,
	})

	// Right column: Inspector (top) + Staged Changes (bottom)
	stagedH := max(min(bodyH/2, 9), 5)
	if len(m.pending) == 0 {
		stagedH = min(stagedH, 5)
	}
	if bodyH < 10 {
		stagedH = max(bodyH/2, 3)
	}
	inspectorH := max(bodyH-stagedH, 3)
	stagedH = bodyH - inspectorH

	rightOriginX := leftW + 1
	inspectorOriginY := len(lines)
	inspectorPanel := m.renderInspectorCard(rightW, inspectorH)
	var rightCol []string
	rightCol = append(rightCol, inspectorPanel...)
	if stagedH >= 3 {
		stagedPanel, ctaHit := m.renderStagedCard(rightW, stagedH, rightOriginX, inspectorOriginY+inspectorH)
		render.reviewHit = ctaHit
		rightCol = append(rightCol, stagedPanel...)
	}

	lines = append(lines, joinColumns(leftPanel, leftW, gutter, rightCol, rightW)...)
	lines = append(lines, footerLine)

	for i, line := range lines {
		lines[i] = clipWidth(line, width, "…")
	}
	render.lines = lines
	return render
}

// renderMediumLayout renders a sleek single-column framed browser with inline
// metadata and a compact staged/inspector footer for 56..95 col terminals.
func (m *PackageModel) renderMediumLayout(width, height int) packageRender {
	render := packageRender{width: width, tabsY: -1, searchY: -1, listStartY: -1}
	var lines []string

	// 1. Header
	lines = append(lines, m.renderHeader(width))

	// 2. Framed Search Bar
	searchInnerW := width - 4
	searchRendered, cursorOffset := m.renderSearchField(searchInnerW, colorPanelRaised)
	cmdBorder := colorBorder
	if m.focused {
		cmdBorder = colorPinkBorder
	}
	searchPanel := renderPanel(panelSpec{
		body:        []string{fillRow(searchRendered, searchInnerW, colorPanelRaised)},
		width:       width,
		height:      3,
		borderColor: cmdBorder,
		bg:          colorPanelRaised,
		padX:        1,
	})
	render.searchY = len(lines) + 1
	render.searchX = min(2+cursorOffset, width-2)
	lines = append(lines, searchPanel...)

	// 3. Clickable Filter Pills row
	render.tabsY = len(lines)
	tabsStr, tabHits := m.buildTabStrip(width-2, 1)
	render.tabs = tabHits
	lines = append(lines, " "+tabsStr)

	// 4. Optional Alerts
	lines = append(lines, m.renderAlertBanner(width)...)

	// 5. Optional compact staged bar when pending > 0
	var extraFooter []string
	if len(m.pending) > 0 {
		extraFooter = append(extraFooter, " "+m.renderCompactPendingLine(width-2))
	}
	rows := m.visible()
	footerLine := m.renderFooter(width, len(rows))

	bodyH := max(height-len(lines)-len(extraFooter)-1, 4)
	listBodyH := max(bodyH-2, 1)
	listContentW := max(width-4-2, 10) // border(2) + padX(2) + gap(1) + scrollbar(1)
	listStartY := len(lines) + 1
	render.listStartY = listStartY

	// Compute scroll start in O(listBodyH) without styling off-screen rows.
	start := min(max(m.scroll, 0), max(len(rows)-1, 0))
	if m.cursor < start {
		start = m.cursor
	} else if len(rows) > 0 {
		// Check if m.cursor fits within listBodyH lines starting at start.
		used := 0
		fits := true
		for i := start; i <= m.cursor && i < len(rows); i++ {
			used += m.mediumRowHeight(rows[i], listContentW)
			if used > listBodyH {
				fits = false
				break
			}
		}
		if !fits {
			// Walk backward from m.cursor to fill listBodyH cleanly.
			used = m.mediumRowHeight(rows[m.cursor], listContentW)
			start = m.cursor
			for start > 0 {
				h := m.mediumRowHeight(rows[start-1], listContentW)
				if used+h > listBodyH {
					break
				}
				used += h
				start--
			}
		}
	}
	m.scroll = start

	var listBody []string
	if len(rows) == 0 {
		listBody = append(listBody, "  "+m.emptyListMessage())
	} else {
		used := 0
		visibleItems := 0
		for i := start; i < len(rows); i++ {
			rlines := m.renderMediumRow(rows[i], i == m.cursor, listContentW)
			if used+len(rlines) > listBodyH && i > start {
				break
			}
			if used+len(rlines) > listBodyH {
				rlines = rlines[:max(listBodyH-used, 1)]
			}
			render.rowHits = append(render.rowHits, packageRowHit{
				choice: packageRowClickMsg{
					id:        rows[i].ID,
					installed: rows[i].Installed,
					pending:   m.pending[rows[i].ID],
				},
				xStart: 1,
				xEnd:   max(width-4, 2),
				yStart: listStartY + used,
				yEnd:   listStartY + used + len(rlines),
			})
			listBody = append(listBody, rlines...)
			used += len(rlines)
			visibleItems++
			if used >= listBodyH {
				break
			}
		}
		render.listCount = len(render.rowHits)
		rail := renderScrollbar(len(rows), max(visibleItems, 1), start, listBodyH)
		for i := range listBody {
			if i < len(rail) {
				listBody[i] = padRight(listBody[i], listContentW) + " " + rail[i]
			}
		}
	}

	titleRight := lipgloss.NewStyle().Foreground(colorMuted).Render(fmt.Sprintf("%d items", len(rows)))
	if len(rows) > 0 {
		titleRight = lipgloss.NewStyle().Foreground(colorMuted).Render(fmt.Sprintf("%d/%d", m.cursor+1, len(rows)))
	}
	if m.loading {
		titleRight = lipgloss.NewStyle().Foreground(colorPink).Render(spinnerGlyph(m.spinnerFrame) + " searching")
	}

	panel := renderPanel(panelSpec{
		title:       "Packages",
		rightTitle:  titleRight,
		body:        listBody,
		width:       width,
		height:      bodyH,
		borderColor: colorBorder,
		titleColor:  colorPinkSoft,
		padX:        1,
	})
	lines = append(lines, panel...)
	lines = append(lines, extraFooter...)
	lines = append(lines, footerLine)

	for i, line := range lines {
		lines[i] = clipWidth(line, width, "…")
	}
	render.lines = lines
	return render
}

// renderCompactLayout handles narrow or short terminals without frame overhead
// while preserving navigation, metadata, zero horizontal wrap, and exact height.
func (m *PackageModel) renderCompactLayout(width, height int) packageRender {
	render := packageRender{width: width, tabsY: -1, searchY: -1, listStartY: -1}
	var lines []string

	lines = append(lines, m.renderHeader(width))
	if height <= 1 {
		lines[0] = clipWidth(lines[0], width, "…")
		render.lines = lines
		return render
	}

	searchStr, cursorOffset := m.renderSearchField(max(width-1, 1), nil)
	render.searchY = len(lines)
	render.searchX = min(1+cursorOffset, max(width-1, 0))
	lines = append(lines, " "+searchStr)
	if height <= 2 {
		for i, line := range lines {
			lines[i] = clipWidth(line, width, "…")
		}
		render.lines = lines
		return render
	}

	render.tabsY = len(lines)
	tabsStr, tabHits := m.buildTabStrip(max(width-1, 1), 1)
	render.tabs = tabHits
	lines = append(lines, " "+tabsStr)

	rows := m.visible()
	var footer []string
	if len(m.pending) > 0 && height >= len(lines)+3 {
		footer = append(footer, " "+m.renderCompactPendingLine(max(width-1, 1)))
	}
	if height >= len(lines)+2 {
		footer = append(footer, m.renderFooter(width, len(rows)))
	}

	// Include as many alert lines as fit while preserving at least 1 list row.
	for _, alert := range m.renderAlertBanner(width) {
		if len(lines)+1+len(footer)+1 <= height {
			lines = append(lines, alert)
		}
	}

	// Show focused package description/developer on a dedicated compact line
	// when space permits and inline row space is tight.
	var focusedMeta string
	if len(rows) > 0 && m.cursor >= 0 && m.cursor < len(rows) && height >= len(lines)+len(footer)+3 {
		if detail := m.choiceDetail(rows[m.cursor]); !detail.empty() {
			if formatted := formatInlineDetail(detail, max(width-3, 6), nil); formatted != "" {
				focusedMeta = " " + lipgloss.NewStyle().Foreground(colorPinkSoft).Render("↳") + " " + formatted
			}
		}
	}
	if focusedMeta != "" {
		footer = append([]string{focusedMeta}, footer...)
	}

	avail := height - len(lines) - len(footer)
	if avail > 0 {
		start := scrollWindow(m.cursor, m.scroll, len(rows), avail)
		m.scroll = start
		end := min(start+avail, len(rows))
		render.listStartY = len(lines)
		if len(rows) == 0 {
			lines = append(lines, " "+m.emptyListMessage())
		} else {
			for i := start; i < end; i++ {
				row := m.renderStudioRow(rows[i], i == m.cursor, width)
				rowY := len(lines)
				render.rowHits = append(render.rowHits, packageRowHit{
					choice: packageRowClickMsg{
						id:        rows[i].ID,
						installed: rows[i].Installed,
						pending:   m.pending[rows[i].ID],
					},
					xStart: 0,
					xEnd:   width,
					yStart: rowY,
					yEnd:   rowY + 1,
				})
				lines = append(lines, row)
			}
			render.listCount = len(render.rowHits)
		}
	}
	lines = append(lines, footer...)
	if len(lines) > height {
		lines = lines[:height]
	}
	for i, line := range lines {
		lines[i] = clipWidth(line, width, "…")
	}
	render.lines = lines
	return render
}

func (m *PackageModel) renderCompactPendingLine(width int) string {
	items, _, _ := m.stagedItems()
	var b strings.Builder
	fmt.Fprintf(&b, "Staged (%d):", len(items))
	for i, it := range items {
		if i > 0 {
			b.WriteString(",")
		}
		sign := "+"
		if !it.install {
			sign = "−"
		}
		fmt.Fprintf(&b, " %s %s %s", sign, it.id.Kind, it.id.Name)
	}
	return lipgloss.NewStyle().Bold(true).Foreground(colorPinkSoft).Render(clipWidth(b.String(), width, "…"))
}

func (m *PackageModel) emptyListMessage() string {
	switch {
	case strings.TrimSpace(m.query) != "" && m.loading:
		return lipgloss.NewStyle().Foreground(colorPink).Render(spinnerGlyph(m.spinnerFrame)) + " " +
			lipgloss.NewStyle().Foreground(colorSubtext).Render("Searching native metadata…")
	case m.searchErr != "":
		return lipgloss.NewStyle().Foreground(colorCoral).Render("✕ Search unavailable")
	default:
		return lipgloss.NewStyle().Foreground(colorMuted).Render("◈ No matching packages")
	}
}

// reviewView presents staged installs and removals in a dedicated pink-framed
// confirmation sheet with dependency impact notes and scroll inspection.
func (m *PackageModel) reviewView() tea.View {
	width := max(m.width, 1)
	height := max(m.height, 1)
	items, ins, rem := m.stagedItems()

	// Centered card layout on spacious terminals; full-bleed on small viewports.
	framed := width >= 60 && height >= 12
	sheetW := width
	if framed {
		sheetW = min(width-4, 88)
	}
	innerW := sheetW
	if framed {
		innerW = sheetW - 4
	}

	var head []string
	head = append(head, spreadStyled(
		renderBrandMark(m.focused)+"  "+lipgloss.NewStyle().Bold(true).Foreground(colorPink).Render("review changes"),
		lipgloss.NewStyle().Foreground(colorMuted).Render(string(m.backend)),
		innerW,
	))

	// Metric pills row
	var pills []string
	if ins > 0 {
		pills = append(pills, renderPill(fmt.Sprintf("+%d install", ins), colorMint, colorMintBg, true))
	}
	if rem > 0 {
		pills = append(pills, renderPill(fmt.Sprintf("−%d remove", rem), colorCoral, colorCoralBg, true))
	}
	if m.reviewLoading {
		pills = append(pills, renderPill(spinnerGlyph(m.spinnerFrame)+" checking removals…", colorAmber, colorAmberBg, false))
	} else if len(m.reviewReasons) > 0 {
		pills = append(pills, renderPill(fmt.Sprintf("! %d need attention", len(m.reviewReasons)), colorAmber, colorAmberBg, true))
	}
	head = append(head, clipWidth(strings.Join(pills, " "), innerW, "…"))

	if m.prefix != "" && height >= 8 {
		head = append(head, lipgloss.NewStyle().Foreground(colorMuted).Render(string(m.backend)+" · "+m.prefix))
	}
	if m.reviewErr != "" {
		head = append(head, lipgloss.NewStyle().Foreground(colorAmber).Render("▲ Removal preview unavailable: "+m.reviewErr))
	}
	if ins > 0 && rem > 0 && m.previewRemovals != nil && height >= 9 {
		head = append(head, lipgloss.NewStyle().Foreground(colorMuted).Italic(true).Render("Removal preview uses current inventory; rechecked after installs."))
	}
	if framed {
		head = append(head, lipgloss.NewStyle().Foreground(colorBorderMuted).Render(strings.Repeat("─", innerW)))
	}

	footerLines := 2
	if framed {
		footerLines = 3 // hairline divider + range + action bar
	}
	maxBodyH := height
	if framed {
		maxBodyH = min(height-2, len(head)+len(items)+footerLines+4)
		maxBodyH = max(maxBodyH, 10)
	}
	listH := max(maxBodyH-len(head)-footerLines-2, 1)
	if !framed {
		listH = max(height-len(head)-footerLines, 1)
	}

	start := max(m.reviewCursor-listH+1, 0)
	end := min(start+listH, len(items))
	rail := renderScrollbar(len(items), max(end-start, 1), start, max(end-start, 1))
	rowW := max(innerW-2, 4)

	var listLines []string
	for i := start; i < end; i++ {
		it := items[i]
		selected := i == m.reviewCursor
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
		sign, signFg := "+", colorMint
		if !it.install {
			sign, signFg = "−", colorCoral
			if m.reviewReasons[it.id] != "" {
				sign, signFg = "!", colorAmber
			}
		}
		nameSt := mk(colorText)
		if selected {
			nameSt = mk(colorPinkBlush).Bold(true)
		}
		sp := mk(colorText).Render(" ")
		line := bar + sp + mk(signFg).Bold(true).Render(sign) + sp + kindBadge(it.id.Kind, bg) + sp + sp + nameSt.Render(it.id.Name)
		if reason := m.reviewReasons[it.id]; reason != "" {
			line += mk(colorFaint).Render("  ·  ") + mk(colorAmber).Render(reason)
		}
		if bg != nil {
			line = fillRow(line, rowW, bg)
		} else {
			line = padRight(line, rowW)
		}
		listLines = append(listLines, line+" "+rail[i-start])
	}

	rangeText := fmt.Sprintf("%d–%d of %d selected", start+1, end, len(items))
	if len(items) == 0 {
		rangeText = "0 selected"
	}
	var actionBar string
	if m.reviewLoading {
		actionBar = renderPill("Waiting for check…", colorMuted, colorPanelRaised, false) + "  " +
			renderKeyHint("Esc", "back") + "  " + renderKeyHint("Ctrl+C", "cancel")
	} else {
		actionBar = renderPill("↵ Apply changes", colorInk, colorPink, true) + "  " +
			renderKeyHint("x", "unstage") + "  " +
			renderKeyHint("Esc", "back") + "  " +
			renderKeyHint("Ctrl+C", "cancel")
	}
	if ansi.StringWidth(actionBar) > innerW {
		if m.reviewLoading {
			actionBar = lipgloss.NewStyle().Foreground(colorMuted).Render("↑↓ inspect · Esc edit · Ctrl+C cancel")
		} else {
			actionBar = lipgloss.NewStyle().Foreground(colorPinkSoft).Render("↵ apply") +
				lipgloss.NewStyle().Foreground(colorMuted).Render(" · Esc edit · Ctrl+C cancel")
		}
	}

	var body []string
	body = append(body, head...)
	body = append(body, listLines...)
	if framed {
		body = append(body, lipgloss.NewStyle().Foreground(colorBorderMuted).Render(strings.Repeat("─", innerW)))
	}
	body = append(body, lipgloss.NewStyle().Foreground(colorMuted).Render(rangeText))
	body = append(body, actionBar)

	var outLines []string
	if framed {
		card := renderPanel(panelSpec{
			title:       "Confirm Changes",
			rightTitle:  lipgloss.NewStyle().Foreground(colorPinkSoft).Render(fmt.Sprintf("%d total", len(items))),
			body:        body,
			width:       sheetW,
			height:      len(body) + 2,
			borderColor: colorPinkBorder,
			titleColor:  colorPink,
			padX:        1,
		})
		outLines, _, _ = centerLines(card, sheetW, width, height)
	} else {
		for _, ln := range body {
			outLines = append(outLines, clipWidth(ln, width, "…"))
		}
		if len(outLines) > height {
			outLines = outLines[:height]
		}
	}

	v := tea.NewView(strings.Join(outLines, "\n"))
	v.AltScreen = true
	v.BackgroundColor = colorCanvas
	v.ForegroundColor = colorText
	v.WindowTitle = "frmnt · review changes"
	v.ReportFocus = true
	v.MouseMode = tea.MouseModeCellMotion
	if m.reviewLoading {
		v.ProgressBar = tea.NewProgressBar(tea.ProgressBarIndeterminate, 0)
		v.ProgramStatus = &tea.ProgramStatus{
			State:   tea.ProgramStateWorking,
			App:     "frmnt",
			Title:   "frmnt",
			Message: "Checking removal dependencies",
		}
	}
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
	v.BackgroundColor = colorCanvas
	v.ForegroundColor = colorText
	v.WindowTitle = "frmnt · " + m.headingTitle()
	v.ReportFocus = true
	v.MouseMode = tea.MouseModeCellMotion
	v.OnMouse = render.onMouse
	v.Cursor = &tea.Cursor{
		Position: tea.Position{X: render.searchX, Y: render.searchY},
		Color:    colorPink,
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
