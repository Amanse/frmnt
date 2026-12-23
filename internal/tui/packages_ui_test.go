package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"frmnt/internal/model"
	"github.com/charmbracelet/x/ansi"
)

func TestPackageBrowserStudioSplitPaneAndInspector(t *testing.T) {
	m := NewPackages(PackageOptions{
		Backend:  model.Homebrew,
		Prefix:   "/opt/homebrew",
		Verified: true,
		Installed: []PackageChoice{
			{ID: fid(model.Formula, "jq"), Installed: true, Version: "1.8.2", Description: "Lightweight and flexible command-line JSON processor", Developer: "jqlang"},
			{ID: fid(model.Cask, "firefox"), Installed: true, Version: "140.0", Description: "Fast, private web browser", Developer: "mozilla"},
			{ID: fid(model.Tap, "owner/tools"), Installed: true},
		},
	})
	m.width, m.height = 112, 28
	view := m.View()
	plain := ansi.Strip(view.Content)
	for _, want := range []string{"◈", "frmnt", "Packages", "Inspector", "Staged", "All", "Formulae", "Casks", "Taps", "verified", "/opt/homebrew"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("studio view missing %q:\n%s", want, plain)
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

	// Move to jq and confirm inspector shows its description and publisher.
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	plain = ansi.Strip(m.View().Content)
	for _, want := range []string{"jq", "JSON processor", "jqlang", "Publisher"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("inspector missing %q:\n%s", want, plain)
		}
	}
	// Cached installed cask metadata must ALSO appear inline on its unfocused list row.
	if !strings.Contains(plain, "firefox") || !strings.Contains(plain, "mozilla") {
		t.Fatalf("unfocused cached cask inline description/developer missing:\n%s", plain)
	}

	// Loading state surfaces indeterminate progress bar and working status.
	m.loading = true
	view = m.View()
	if view.ProgressBar == nil || view.ProgressBar.State != tea.ProgressBarIndeterminate {
		t.Fatalf("loading view missing indeterminate progress bar: %+v", view.ProgressBar)
	}
	if view.ProgramStatus == nil || view.ProgramStatus.State != tea.ProgramStateWorking {
		t.Fatalf("loading view missing working status: %+v", view.ProgramStatus)
	}
}

func TestPackageBrowserResponsiveBreakpointsFitExactly(t *testing.T) {
	m := NewPackages(PackageOptions{
		Backend:  model.Homebrew,
		Prefix:   "/opt/homebrew",
		Verified: true,
		Installed: []PackageChoice{
			{ID: fid(model.Formula, "jq"), Installed: true, Version: "1.8.2", Description: "Lightweight and flexible command-line JSON processor", Developer: "jqlang"},
			{ID: fid(model.Cask, "firefox"), Installed: true, Version: "140.0", Description: "Web browser", Developer: "mozilla"},
			{ID: fid(model.Tap, "owner/tools"), Installed: true},
		},
	})
	m.pending[fid(model.Formula, "jq")] = PackageRemove

	sizes := [][2]int{
		{132, 34}, // Wide studio split
		{96, 24},  // Studio threshold
		{80, 24},  // Medium framed single-column
		{56, 16},  // Medium threshold
		{40, 14},  // Compact
		{20, 10},  // Ultra narrow
	}
	for _, sz := range sizes {
		m.width, m.height = sz[0], sz[1]
		render := m.renderPackage()
		for i, line := range render.lines {
			if w := ansi.StringWidth(line); w > sz[0] {
				t.Fatalf("size %dx%d line %d width %d > %d: %q", sz[0], sz[1], i, w, sz[0], ansi.Strip(line))
			}
		}
	}

	// Narrow view uses compact tab labels without wide leakage.
	m.width, m.height = 22, 12
	render := m.renderPackage()
	tabs := ansi.Strip(render.lines[render.tabsY])
	for _, want := range []string{"All", "Fml", "Csk", "Tap"} {
		if !strings.Contains(tabs, want) {
			t.Fatalf("compact tab %q missing in %q", want, tabs)
		}
	}
	if strings.Contains(tabs, "Formulae") || strings.Contains(tabs, "Casks") {
		t.Fatalf("wide tab labels leaked into narrow view: %q", tabs)
	}
}

func TestPackageBrowserMouseTabsRowsReviewCTAAndWheel(t *testing.T) {
	m := NewPackages(PackageOptions{Backend: model.Homebrew, Verified: true, Installed: installedFixture()})
	m.width, m.height = 110, 26
	render := m.renderPackage()

	// Click Casks tab in the studio command bar.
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

	// Click second row in All tab to focus and toggle removal.
	m.kind = ""
	render = m.renderPackage()
	rows := m.visible()
	if render.listCount < 2 {
		t.Fatalf("expected at least two visible rows, got %d", render.listCount)
	}
	hit := render.rowHits[1]
	event = m.View().OnMouse(tea.MouseClickMsg{X: hit.xStart + 2, Y: hit.yStart, Button: tea.MouseLeft})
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

	// Click Staged Review CTA button in the right pane.
	render = m.renderPackage()
	if render.reviewHit == nil {
		t.Fatal("staged card review CTA hit area missing")
	}
	ctaEvent := m.View().OnMouse(tea.MouseClickMsg{X: render.reviewHit.xStart + 1, Y: render.reviewHit.yStart, Button: tea.MouseLeft})
	if ctaEvent == nil {
		t.Fatal("review CTA click did not resolve")
	}
	m.Update(ctaEvent())
	if !m.review {
		t.Fatal("review CTA click did not open review sheet")
	}
	m.key("esc")

	// Wheel scroll moves cursor smoothly.
	m.cursor = 0
	m.scrollMouse(tea.MouseWheelMsg{Button: tea.MouseWheelDown})
	if m.cursor != 1 {
		t.Fatalf("wheel down cursor = %d, want 1", m.cursor)
	}
	m.scrollMouse(tea.MouseWheelMsg{Button: tea.MouseWheelUp})
	if m.cursor != 0 {
		t.Fatalf("wheel up cursor = %d, want 0", m.cursor)
	}
}

func TestPackageBrowserKeyboardPasteAndClearStaged(t *testing.T) {
	m := NewPackages(PackageOptions{
		Verified:  true,
		Installed: installedFixture(),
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
	m.key("space")
	if len(m.pending) != 1 {
		t.Fatalf("expected 1 staged item, got %d", len(m.pending))
	}
	m.key("ctrl+x")
	if len(m.pending) != 0 {
		t.Fatalf("ctrl+x did not clear staged items: %+v", m.pending)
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

func TestPackageBrowserLazyDescriptionsCacheAndSpinner(t *testing.T) {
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
	m.width, m.height = 110, 26
	// Move to firefox (3rd row in sorted fixture: tap, formula, cask).
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if cmd == nil {
		t.Fatal("moving focus did not schedule a description tick")
	}
	tickMsg := extractDescribeTick(cmd)
	if tickMsg == nil {
		t.Fatal("description tick missing")
	}
	_, cmd = m.Update(tickMsg)
	if cmd == nil {
		t.Fatal("description tick did not start describe command")
	}
	if !m.spinnerActive {
		t.Fatal("spinner did not activate while describe is loading")
	}
	resultMsg := extractDescribeResult(cmd)
	if resultMsg == nil {
		t.Fatal("describe result missing")
	}
	m.Update(resultMsg)
	if len(calls) != 1 || calls[0].Name != "firefox" {
		t.Fatalf("describe calls = %+v, want firefox", calls)
	}
	// Next spinner tick should cleanly turn off spinner when idle.
	m.Update(spinnerTickMsg{})
	if m.spinnerActive {
		t.Fatal("spinner remained active while idle")
	}
	plain := ansi.Strip(m.View().Content)
	if !strings.Contains(plain, "Fast, private web browser") || !strings.Contains(plain, "mozilla") {
		t.Fatalf("description/developer not rendered in inspector:\n%s", plain)
	}
	// Moving away and back must use the cache.
	m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if len(calls) != 1 {
		t.Fatalf("description was not cached: %d calls", len(calls))
	}
}

func extractDescribeTick(cmd tea.Cmd) tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	switch v := msg.(type) {
	case packageDescribeTickMsg:
		return v
	case tea.BatchMsg:
		for _, c := range v {
			if found := extractDescribeTick(c); found != nil {
				return found
			}
		}
	}
	return nil
}

func extractDescribeResult(cmd tea.Cmd) tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	switch v := msg.(type) {
	case packageDescribeResultMsg:
		return v
	case tea.BatchMsg:
		for _, c := range v {
			if found := extractDescribeResult(c); found != nil {
				return found
			}
		}
	}
	return nil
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
	// Medium 80-col layout renders metadata cleanly below the row.
	m.width, m.height = 80, 20
	plain := ansi.Strip(m.View().Content)
	if !strings.Contains(plain, "Web browser") || !strings.Contains(plain, "mozilla") {
		t.Fatalf("prefetched metadata not rendered in medium layout:\n%s", plain)
	}
	if calls != 0 {
		t.Fatalf("Describe called %d times for prefetched cask", calls)
	}
}

func TestPackageBrowserReviewUnstageAndThemedSheet(t *testing.T) {
	jq := fid(model.Formula, "jq")
	ff := fid(model.Cask, "firefox")
	m := NewPackages(PackageOptions{
		Backend:   model.Homebrew,
		Prefix:    "/opt/homebrew",
		Verified:  true,
		Installed: installedFixture(),
	})
	m.width, m.height = 90, 22
	m.pending[jq] = PackageRemove
	m.pending[ff] = PackageRemove
	m.key("enter")
	v := m.View()
	if v.BackgroundColor == nil || v.WindowTitle == "" || !v.AltScreen {
		t.Fatalf("review view metadata missing: %+v", v)
	}
	plain := ansi.Strip(v.Content)
	for _, want := range []string{"◈", "frmnt", "review changes", "Confirm Changes", "jq", "firefox"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("review sheet missing %q:\n%s", want, plain)
		}
	}
	// Unstage focused item directly in review via 'x'.
	m.key("x")
	if len(m.pending) != 1 || !m.review {
		t.Fatalf("expected 1 remaining staged item in review: pending=%+v review=%v", m.pending, m.review)
	}
	// Unstaging last item exits review back to browse cleanly.
	m.key("x")
	if len(m.pending) != 0 || m.review {
		t.Fatalf("expected review exit when all unstaged: pending=%+v review=%v", m.pending, m.review)
	}
}

func TestUntrustedPackageTextCannotMoveRowsOrEmitControls(t *testing.T) {
	first := model.ID{Kind: model.Cask, Name: "first"}
	second := model.ID{Kind: model.Cask, Name: "second"}
	bad := "legitimate\nspoofed\x1b[2J\x1b]52;c;YWJj\a\r\u009b\u202e tail"
	m := NewPackages(PackageOptions{
		Verified: true,
		Prefix:   bad,
		Notice:   bad,
		Title:    bad,
		Installed: []PackageChoice{
			{ID: first, Description: bad, Developer: bad, Version: bad},
			{ID: second},
		},
	})
	m.width, m.height = 120, 30
	m.describeLoading[second] = true
	m.Update(packageDescribeResultMsg{id: second, detail: PackageDetail{Description: bad, Developer: bad}})
	m.searchErr = sanitizeText(bad)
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
	event := m.View().OnMouse(tea.MouseClickMsg{X: secondHit.xStart + 2, Y: secondHit.yStart, Button: tea.MouseLeft})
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
	if len([]rune(sanitizeText(strings.Repeat("a", 10000)))) != 512 {
		t.Fatal("display length is unbounded")
	}
}

func TestMouseClickUsesDisplayedFrameAfterLayoutChanges(t *testing.T) {
	first := model.ID{Kind: model.Cask, Name: "first"}
	second := model.ID{Kind: model.Cask, Name: "second"}
	m := NewPackages(PackageOptions{Verified: true, Installed: []PackageChoice{{ID: first}, {ID: second}}})
	// Medium 80-col layout expands row 1 to 2 lines when a long description arrives.
	m.width, m.height = 80, 24
	displayed := m.View()
	old := m.renderPackage()
	m.describeLoading[first] = true
	m.Update(packageDescribeResultMsg{id: first, detail: PackageDetail{
		Description: "A very long package description that exceeds a single eighty-column medium row",
		Developer:   "example-dev",
	}})
	newLayout := m.renderPackage()
	if old.rowHits[1].yStart == newLayout.rowHits[1].yStart {
		t.Fatal("fixture must change the row coordinate")
	}
	click := tea.MouseClickMsg{X: old.rowHits[1].xStart + 2, Y: old.rowHits[1].yStart, Button: tea.MouseLeft}
	m.Update(click) // raw clicks cannot mutate selection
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
	m.Update(event()) // outdated pending marker must not toggle twice
	if m.pending[second] != PackageRemove {
		t.Fatal("stale selection was reapplied")
	}
}

func TestReviewPreviewsRetainedRemovalSelections(t *testing.T) {
	deno := model.ID{Kind: model.Formula, Name: "deno"}
	stow := model.ID{Kind: model.Formula, Name: "stow"}
	m := NewPackages(PackageOptions{
		Verified:  true,
		Installed: []PackageChoice{{ID: deno}, {ID: stow}},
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
	for _, want := range []string{"1 need attention", "deno", "Keep: required by yt-dlp", "stow"} {
		if !strings.Contains(view, want) {
			t.Fatalf("missing %q in review:\n%s", want, view)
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
	m := NewPackages(PackageOptions{
		Verified:  true,
		Installed: []PackageChoice{{ID: deno}, {ID: stow}},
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
