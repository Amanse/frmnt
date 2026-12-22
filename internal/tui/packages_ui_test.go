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
	if !strings.Contains(plain, "🖥️ firefox") {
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
	cmd := m.clickMouse(tea.MouseClickMsg{X: (caskTab.start + caskTab.end) / 2, Y: render.tabsY, Button: tea.MouseLeft})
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
	m.clickMouse(tea.MouseClickMsg{X: 4, Y: clickY, Button: tea.MouseLeft})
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
