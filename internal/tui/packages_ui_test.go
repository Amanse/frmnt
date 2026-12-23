package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"frmnt/internal/model"
	"github.com/charmbracelet/x/ansi"
)

func TestPackageBrowserEmojiWidthsMatchTerminalCells(t *testing.T) {
	icons := []string{"🍺", "🥃", "📦", "🖥️", "🧩", "🔍", "✨", "⏳", "⚠️"}
	for _, icon := range icons {
		if width := ansi.StringWidth(icon); width != 2 {
			t.Fatalf("emoji %q has display width %d, want 2", icon, width)
		}
	}
	for _, tab := range packageTabItems {
		if width := ansi.StringWidth(tab.emoji); width != 2 && width != 1 {
			t.Fatalf("tab emoji %q has invalid width %d", tab.emoji, width)
		}
	}
	for _, kind := range []model.Kind{model.Formula, model.Cask, model.Tap, ""} {
		if width := ansi.StringWidth(packageKindEmoji(kind)); width != 2 {
			t.Fatalf("kind emoji for %q has display width %d, want 2", kind, width)
		}
	}
	m := NewPackages(PackageOptions{Backend: model.Homebrew, Verified: true, Installed: installedFixture()})
	m.width, m.height = 80, 24
	// First row is the tap in installedFixture; filter to casks and verify the
	// emoji presentation and following separator survive as separate cells.
	m.kind = model.Cask
	plain := ansi.Strip(strings.Join(m.renderPackage().lines, "\n"))
	if !strings.Contains(plain, "🖥️  firefox") {
		t.Fatalf("cask row or tab lacks icon spacing:\n%s", plain)
	}
	if !strings.Contains(plain, "🖥️ Casks") {
		t.Fatalf("cask tab lacks icon spacing:\n%s", plain)
	}
}

func TestPackageBrowserThemedTabsLogoAndEmoji(t *testing.T) {
	m := NewPackages(PackageOptions{
		Backend:   model.Homebrew,
		Prefix:    "/opt/homebrew",
		Verified:  true,
		Installed: installedFixture(),
	})
	m.width, m.height = 86, 24
	view := m.View()
	plain := ansi.Strip(view.Content)
	for _, want := range []string{"◆", "frmnt", "package browser", "🍺", "🔍", "All", "Formulae", "Casks", "Taps", "✦", "🖥", "🧩"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("view missing %q:\n%s", want, plain)
		}
	}
	if view.WindowTitle == "" || view.BackgroundColor == nil || view.ForegroundColor == nil || view.Cursor == nil {
		t.Fatalf("view missing native terminal metadata: %+v", view)
	}
	if view.MouseMode != tea.MouseModeCellMotion || !view.ReportFocus {
		t.Fatalf("view missing mouse/focus integration: %+v", view)
	}
	if view.ProgressBar != nil || view.ProgramStatus != nil {
		t.Fatalf("idle view reported progress: %+v", view)
	}
	m.loading = true
	m.width, m.height = 86, 24
	view = m.View()
	if view.ProgressBar == nil || view.ProgressBar.State != tea.ProgressBarIndeterminate {
		t.Fatalf("loading view missing indeterminate progress bar: %+v", view.ProgressBar)
	}
	if view.ProgramStatus == nil || view.ProgramStatus.State != tea.ProgramStateWorking {
		t.Fatalf("loading view missing working status: %+v", view.ProgramStatus)
	}
}

func TestPackageBrowserTabsUseCompactLabelsOnNarrowTerminals(t *testing.T) {
	m := NewPackages(PackageOptions{Backend: model.Homebrew, Verified: true, Installed: installedFixture()})
	m.width, m.height = 20, 12
	render := m.renderPackage()
	tabs := ansi.Strip(render.lines[render.tabsY])
	if !strings.Contains(tabs, "All") || !strings.Contains(tabs, "Form") || !strings.Contains(tabs, "Cask") || !strings.Contains(tabs, "Tap") {
		t.Fatalf("compact tabs missing: %q", tabs)
	}
	if strings.Contains(tabs, "Formulae") || strings.Contains(tabs, "Casks") {
		t.Fatalf("wide tab labels leaked into narrow view: %q", tabs)
	}
	for _, line := range render.lines {
		if width := ansi.StringWidth(line); width > 20 {
			t.Fatalf("line width %d exceeds terminal width: %q", width, line)
		}
	}
}

func TestPackageBrowserMouseTabsRowsAndWheel(t *testing.T) {
	m := NewPackages(PackageOptions{Backend: model.Homebrew, Verified: true, Installed: installedFixture()})
	m.width, m.height = 86, 24
	render := m.renderPackage()
	var caskTab packageTabHit
	for _, hit := range render.tabs {
		if hit.kind == model.Cask {
			caskTab = hit
		}
	}
	if caskTab.end <= caskTab.start {
		t.Fatalf("cask tab hit area missing: %+v", render.tabs)
	}
	event := m.View().OnMouse(tea.MouseClickMsg{X: (caskTab.start + caskTab.end) / 2, Y: render.tabsY, Button: tea.MouseLeft})
	if event == nil {
		t.Fatal("tab click did not resolve")
	}
	_, cmd := m.Update(event())
	if m.kind != model.Cask || cmd != nil {
		t.Fatalf("tab click: kind=%q cmd=%v", m.kind, cmd)
	}
	if got := m.visible(); len(got) != 1 || got[0].ID.Name != "firefox" {
		t.Fatalf("cask filter after click: %+v", got)
	}
	// Row clicks select and toggle the clicked package.
	m.kind = ""
	render = m.renderPackage()
	rows := m.visible()
	clickY := render.listStartY + 1
	if render.listCount < 2 {
		t.Fatalf("expected at least two visible rows, got %d", render.listCount)
	}
	event = m.View().OnMouse(tea.MouseClickMsg{X: 4, Y: clickY, Button: tea.MouseLeft})
	if event == nil {
		t.Fatal("row click did not resolve")
	}
	m.Update(event())
	if m.cursor != 1 {
		t.Fatalf("cursor after row click = %d, want 1", m.cursor)
	}
	if m.pending[rows[1].ID] != PackageRemove {
		t.Fatalf("row click did not toggle selected package: pending=%+v", m.pending)
	}
	// Wheel scroll moves the cursor within the visible list.
	m.cursor = 0
	m.scrollMouse(tea.MouseWheelMsg{X: 0, Y: 0, Button: tea.MouseWheelDown})
	if m.cursor != 1 {
		t.Fatalf("wheel down cursor = %d, want 1", m.cursor)
	}
	m.scrollMouse(tea.MouseWheelMsg{X: 0, Y: 0, Button: tea.MouseWheelUp})
	if m.cursor != 0 {
		t.Fatalf("wheel up cursor = %d, want 0", m.cursor)
	}
}

func TestPackageBrowserKeyboardAndPasteTabSwitching(t *testing.T) {
	m := NewPackages(PackageOptions{
		Verified: true,
		Search: func(context.Context, string, model.Kind) ([]PackageChoice, error) {
			return nil, nil
		},
	})
	if _, _ = m.key("right"); m.kind != model.Formula {
		t.Fatalf("right tab switch = %q", m.kind)
	}
	if _, _ = m.key("left"); m.kind != "" {
		t.Fatalf("left tab switch = %q", m.kind)
	}
	if _, _ = m.key("shift+tab"); m.kind != model.Tap {
		t.Fatalf("shift+tab switch = %q", m.kind)
	}
	if _, _ = m.key("tab"); m.kind != "" {
		t.Fatalf("tab wrap = %q", m.kind)
	}
	_, cmd := m.Update(tea.PasteMsg{Content: "jq\n"})
	if m.query != "jq" || cmd == nil {
		t.Fatalf("paste query=%q cmd=%v", m.query, cmd)
	}
	_, cmd = m.Update(tea.PasteMsg{Content: " \n\t "})
	if m.query != "jq" || cmd != nil {
		t.Fatalf("whitespace paste changed query=%q cmd=%v", m.query, cmd)
	}
}

func TestPackageBrowserLazyDescriptionsCacheAndDebounce(t *testing.T) {
	var calls []model.ID
	m := NewPackages(PackageOptions{
		Backend:   model.Homebrew,
		Verified:  true,
		Installed: installedFixture(),
		Describe: func(_ context.Context, id model.ID) (PackageDetail, error) {
			calls = append(calls, id)
			if id.Name == "firefox" {
				return PackageDetail{Description: "Fast, private web browser", Developer: "mozilla"}, nil
			}
			return PackageDetail{}, nil
		},
	})
	if cmd := m.Init(); cmd == nil {
		t.Fatal("Init did not schedule description for initial focus")
	}
	m.width, m.height = 86, 24
	// Sorted rows are tap, formula, cask. Move past the tap and formula so the
	// cask is focused; stale ticks for earlier rows must be ignored.
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if cmd == nil {
		t.Fatal("moving focus did not schedule a description tick")
	}
	msg := cmd()
	var tickMsg tea.Msg
	switch value := msg.(type) {
	case packageDescribeTickMsg:
		tickMsg = value
	case tea.BatchMsg:
		for _, c := range value {
			if c == nil {
				continue
			}
			if tick, ok := c().(packageDescribeTickMsg); ok {
				tickMsg = tick
			}
		}
	}
	if tickMsg == nil {
		t.Fatalf("description tick missing in %T", msg)
	}
	_, cmd = m.Update(tickMsg)
	if cmd == nil {
		t.Fatal("description tick did not start describe command")
	}
	resultMsg := cmd().(packageDescribeResultMsg)
	m.Update(resultMsg)
	if len(calls) != 1 || calls[0].Name != "firefox" {
		t.Fatalf("describe calls = %+v, want firefox", calls)
	}
	plain := ansi.Strip(strings.Join(m.renderPackage().lines, "\n"))
	if !strings.Contains(plain, "Fast, private web browser") || !strings.Contains(plain, "mozilla") {
		t.Fatalf("description/developer not rendered:\n%s", plain)
	}
	if !strings.Contains(plain, "·") {
		t.Fatalf("metadata separator missing:\n%s", plain)
	}
	// Moving away and back must use the cache instead of calling Describe again.
	m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if len(calls) != 1 {
		t.Fatalf("description was not cached: %d calls", len(calls))
	}
}

func TestPackageBrowserPrefetchedCaskSkipsDescribe(t *testing.T) {
	var calls int
	m := NewPackages(PackageOptions{
		Backend:  model.Homebrew,
		Verified: true,
		Installed: []PackageChoice{
			{ID: fid(model.Cask, "firefox"), Installed: true, Version: "140.0", Description: "Web browser", Developer: "mozilla"},
		},
		Describe: func(context.Context, model.ID) (PackageDetail, error) {
			calls++
			return PackageDetail{}, nil
		},
	})
	if cmd := m.Init(); cmd != nil {
		t.Fatalf("prefetched cask scheduled describe: %v", cmd)
	}
	m.width, m.height = 90, 20
	plain := ansi.Strip(strings.Join(m.renderPackage().lines, "\n"))
	if !strings.Contains(plain, "Web browser  ·  mozilla") {
		t.Fatalf("prefetched metadata not rendered:\n%s", plain)
	}
	if calls != 0 {
		t.Fatalf("Describe called %d times for prefetched cask", calls)
	}
}

func TestPackageBrowserMetadataLayoutInlineAndIndented(t *testing.T) {
	m := NewPackages(PackageOptions{
		Backend:  model.Homebrew,
		Verified: true,
		Installed: []PackageChoice{{
			ID:          fid(model.Formula, "jq"),
			Installed:   true,
			Version:     "1.8.2",
			Description: "Lightweight and flexible command-line JSON processor",
			Developer:   "jqlang",
		}},
	})
	// Wide terminal: name, description, and developer stay on one line.
	m.width, m.height = 120, 20
	plain := ansi.Strip(strings.Join(m.renderPackage().lines, "\n"))
	if !strings.Contains(plain, "jq") || !strings.Contains(plain, "Lightweight and flexible command-line JSON processor  ·  jqlang") {
		t.Fatalf("inline metadata missing:\n%s", plain)
	}
	// Medium terminal: metadata moves to an indented second line while keeping
	// the package name and tag on the first line.
	m.width, m.height = 80, 20
	lines := m.renderPackage().lines
	plain = ansi.Strip(strings.Join(lines, "\n"))
	if strings.Contains(plain, "1.8.2  ·  Lightweight") {
		t.Fatalf("expected metadata to wrap at 80 columns:\n%s", plain)
	}
	indented := false
	for _, line := range lines {
		if strings.HasPrefix(ansi.Strip(line), packageRowIndent+"Lightweight and flexible command-line JSON processor  ·  jqlang") {
			indented = true
		}
		if ansi.StringWidth(line) > 80 {
			t.Fatalf("line exceeds width: %q", line)
		}
	}
	if !indented {
		t.Fatalf("indented metadata line missing:\n%s", plain)
	}
	// Narrow terminal: shorten the description but keep the developer visible.
	m.width, m.height = 60, 20
	plain = ansi.Strip(strings.Join(m.renderPackage().lines, "\n"))
	if !strings.Contains(plain, "…  ·  jqlang") {
		t.Fatalf("developer was dropped on narrow terminal:\n%s", plain)
	}
	for _, line := range m.renderPackage().lines {
		if ansi.StringWidth(line) > 60 {
			t.Fatalf("line exceeds width: %q", line)
		}
	}
}

func TestPackageBrowserLayoutAddsSpacingAndKeepsRowsInsideWidth(t *testing.T) {
	m := NewPackages(PackageOptions{Backend: model.Homebrew, Verified: true, Installed: installedFixture()})
	m.width, m.height = 80, 24
	render := m.renderPackage()
	if render.tabsY < 0 || render.listStartY <= render.tabsY+1 {
		t.Fatalf("tabs and list are not separated by vertical padding: tabs=%d list=%d", render.tabsY, render.listStartY)
	}
	if render.tabsY > 0 && strings.TrimSpace(ansi.Strip(render.lines[render.tabsY-1])) != "" {
		t.Fatalf("expected blank line before tabs, got %q", ansi.Strip(render.lines[render.tabsY-1]))
	}
	if strings.TrimSpace(ansi.Strip(render.lines[render.listStartY-1])) != "" {
		t.Fatalf("expected blank line after tabs, got %q", ansi.Strip(render.lines[render.listStartY-1]))
	}
	if !strings.HasPrefix(ansi.Strip(render.lines[render.listStartY]), "    ") {
		t.Fatalf("package rows lack extra left padding: %q", ansi.Strip(render.lines[render.listStartY]))
	}
	for _, line := range render.lines {
		if width := ansi.StringWidth(line); width > 80 {
			t.Fatalf("line width %d exceeds 80: %q", width, line)
		}
	}
}

func TestPackageBrowserReviewUsesThemedView(t *testing.T) {
	m := NewPackages(PackageOptions{Backend: model.Homebrew, Prefix: "/opt/homebrew", Verified: true, Installed: installedFixture()})
	m.width, m.height = 40, 10
	m.pending[fid(model.Formula, "jq")] = PackageRemove
	m.key("enter")
	v := m.View()
	if v.BackgroundColor == nil || v.WindowTitle == "" || v.AltScreen != true {
		t.Fatalf("review view metadata missing: %+v", v)
	}
	plain := ansi.Strip(v.Content)
	for _, want := range []string{"◆", "frmnt", "Review package selections", "jq"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("review missing %q: %q", want, plain)
		}
	}
}

func TestUntrustedPackageTextCannotMoveRowsOrEmitControls(t *testing.T) {
	first := model.ID{Kind: model.Cask, Name: "first"}
	second := model.ID{Kind: model.Cask, Name: "second"}
	bad := "legitimate\nspoofed\x1b[2J\x1b]52;c;YWJj\a\r\u009b\u202e tail"
	m := NewPackages(PackageOptions{Verified: true, Prefix: bad, Notice: bad, Title: bad, Installed: []PackageChoice{
		{ID: first, Description: bad, Developer: bad, Version: bad}, {ID: second},
	}})
	m.width, m.height = 120, 30
	m.describeLoading[second] = true
	m.Update(packageDescribeResultMsg{id: second, detail: PackageDetail{Description: bad, Developer: bad}})
	m.searchErr = displayText(bad)
	render := m.renderPackage()
	for _, row := range render.lines {
		if strings.ContainsAny(row, "\r\n\a\u009b\u202e") || strings.Contains(row, "\x1b[2J") || strings.Contains(row, "\x1b]52;") {
			t.Fatalf("unsafe rendered row %q", row)
		}
	}
	if len(render.rowHits) < 2 {
		t.Fatalf("missing hit records: %+v", render.rowHits)
	}
	secondHit := render.rowHits[1]
	event := m.View().OnMouse(tea.MouseClickMsg{X: 4, Y: secondHit.start, Button: tea.MouseLeft})
	if event == nil {
		t.Fatal("row click did not resolve")
	}
	m.Update(event())
	if m.pending[second] != PackageRemove || m.pending[first] != PackageNone {
		t.Fatalf("click mapped to wrong package: %+v", m.pending)
	}
	remote := m.normalizeRemote([]PackageChoice{{ID: model.ID{Kind: model.Cask, Name: "remote"}, Description: bad}})
	if len(remote) != 1 || strings.ContainsAny(remote[0].Description, "\r\n\x1b\a\u009b\u202e") {
		t.Fatalf("remote metadata not sanitized: %+v", remote)
	}
	if len([]rune(displayText(strings.Repeat("a", 10000)))) != 512 {
		t.Fatal("display length is unbounded")
	}
}

func TestMouseClickUsesDisplayedFrameAfterLayoutChanges(t *testing.T) {
	first := model.ID{Kind: model.Cask, Name: "first"}
	second := model.ID{Kind: model.Cask, Name: "second"}
	m := NewPackages(PackageOptions{Verified: true, Installed: []PackageChoice{{ID: first}, {ID: second}}})
	m.width, m.height = 80, 24
	displayed := m.View()
	old := m.renderPackage()
	// The async detail expands the first row before the terminal has rendered
	// the new view. The old coordinate still belongs to second on screen.
	m.describeLoading[first] = true
	m.Update(packageDescribeResultMsg{id: first, detail: PackageDetail{Description: strings.Repeat("long description ", 12)}})
	newLayout := m.renderPackage()
	if old.rowHits[1].start == newLayout.rowHits[1].start {
		t.Fatal("fixture must change the row coordinate")
	}
	click := tea.MouseClickMsg{X: 4, Y: old.rowHits[1].start, Button: tea.MouseLeft}
	m.Update(click) // raw events cannot toggle rows
	if len(m.pending) != 0 {
		t.Fatal("raw click mutated selection")
	}
	event := displayed.OnMouse(click)
	if event == nil {
		t.Fatal("displayed row click did not resolve")
	}
	m.Update(event())
	if m.pending[second] != PackageRemove || m.pending[first] != PackageNone {
		t.Fatalf("stale displayed frame mapped to wrong package: %+v", m.pending)
	}
	m.Update(event()) // outdated pending marker must not toggle a second time
	if m.pending[second] != PackageRemove {
		t.Fatal("stale selection was reapplied")
	}
}

func TestReviewPreviewsRetainedRemovalSelections(t *testing.T) {
	deno := model.ID{Kind: model.Formula, Name: "deno"}
	stow := model.ID{Kind: model.Formula, Name: "stow"}
	m := NewPackages(PackageOptions{Verified: true, Installed: []PackageChoice{{ID: deno}, {ID: stow}},
		PreviewRemovals: func(_ context.Context, ids []model.ID) (map[model.ID]string, error) {
			if len(ids) != 2 || ids[0] != deno || ids[1] != stow {
				t.Fatalf("preview removals: %+v", ids)
			}
			return map[model.ID]string{deno: "Keep: required by yt-dlp"}, nil
		},
	})
	m.pending[deno] = PackageRemove
	m.pending[stow] = PackageRemove
	m.width, m.height = 100, 24
	quit, cmd := m.key("enter")
	if quit || cmd == nil || !m.reviewLoading {
		t.Fatal("confirmation did not start the read-only preview")
	}
	if quit, _ := m.key("enter"); quit {
		t.Fatal("applied while preview was still pending")
	}
	m.Update(cmd())
	view := ansi.Strip(m.View().Content)
	for _, want := range []string{"Requested removals needing attention: 1", "deno · Keep: required by yt-dlp", "stow"} {
		if !strings.Contains(view, want) {
			t.Fatalf("missing %q in review: %s", want, view)
		}
	}
	if quit, _ := m.key("enter"); !quit || !m.done {
		t.Fatal("preview did not permit explicit confirmation")
	}
	if len(m.Result().Remove) != 2 {
		t.Fatal("preview changed selected declarations")
	}
}

func TestCancelledReviewPreviewCannotAffectNewSelection(t *testing.T) {
	deno := model.ID{Kind: model.Formula, Name: "deno"}
	stow := model.ID{Kind: model.Formula, Name: "stow"}
	m := NewPackages(PackageOptions{Verified: true, Installed: []PackageChoice{{ID: deno}, {ID: stow}},
		PreviewRemovals: func(_ context.Context, ids []model.ID) (map[model.ID]string, error) {
			return map[model.ID]string{ids[0]: "Keep: test reason"}, nil
		},
	})
	m.pending[deno] = PackageRemove
	_, first := m.key("enter")
	if first == nil {
		t.Fatal("missing initial preview")
	}
	oldResult := first()
	m.key("esc")
	delete(m.pending, deno)
	m.pending[stow] = PackageRemove
	_, second := m.key("enter")
	m.Update(oldResult)
	if !m.reviewLoading || len(m.reviewReasons) != 0 {
		t.Fatal("stale review result was accepted")
	}
	m.Update(second())
	if m.reviewLoading || m.reviewReasons[stow] != "Keep: test reason" || len(m.reviewReasons) != 1 {
		t.Fatalf("unexpected review result: %+v", m.reviewReasons)
	}
}
