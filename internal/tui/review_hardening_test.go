package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"frmnt/internal/model"
	"github.com/charmbracelet/x/ansi"
)

func TestHighlightFuzzyAndFuzzySafeOnCaseExpandingUnicode(t *testing.T) {
	base := lipgloss.NewStyle()
	match := lipgloss.NewStyle().Bold(true)
	// 'İ' (U+0130) expands to 2 runes under strings.ToLower; per-rune folding
	// must never panic and must stay consistent between fuzzy and highlightFuzzy.
	inputs := []string{"İa", "İİİtool", "straße", "İstanbul-cli"}
	queries := []string{"a", "t", "tool", "i", "İ", "s"}
	for _, text := range inputs {
		for _, q := range queries {
			_ = fuzzy(q, text)
			got := ansi.Strip(highlightFuzzy(q, text, base, match))
			if got != text {
				t.Fatalf("highlightFuzzy(%q, %q) altered text to %q", q, text, got)
			}
		}
	}
}

func TestUntrustedDriftAndProviderNamesAndKindsSanitized(t *testing.T) {
	bad := "safe\nspoofed\x1b[2J\x1b]52;c;YWJj\a\r\u009b\u202e tail"
	badKind := model.Kind("日本\x1b[31m語\n")

	// kindMeta / kindFullLabel must never corrupt UTF-8 or leak escapes.
	short, _ := kindMeta(badKind)
	if strings.ContainsAny(short, "\x1b\r\n\a") || ansi.StringWidth(short) != 3 {
		t.Fatalf("unsafe kindMeta: %q (width=%d)", short, ansi.StringWidth(short))
	}
	if full := kindFullLabel(badKind); strings.ContainsAny(full, "\x1b\r\n\a") {
		t.Fatalf("unsafe kindFullLabel: %q", full)
	}

	// Provider picker with untrusted GitHub asset name preserves raw ID in Result
	// while emitting zero raw escapes/newlines in View.
	pm := NewProvider(bad, []ProviderChoice{
		{ID: model.ID{Kind: badKind, Name: bad}},
		{ID: model.ID{Kind: "github", Name: "clean-asset.tar.gz"}},
	})
	pm.width, pm.height = 90, 22
	for _, line := range strings.Split(pm.View().Content, "\n") {
		if strings.ContainsAny(line, "\r\a\u009b\u202e") || strings.Contains(line, "\x1b[2J") || strings.Contains(line, "\x1b]52;") {
			t.Fatalf("unsafe provider rendered line: %q", line)
		}
	}
	pm.key("enter")
	if res := pm.Result(); res.Cancelled || res.ID.Name != bad {
		t.Fatalf("provider did not preserve raw ID for caller match: %+v", res)
	}

	// Drift review sanitizes ID.Name, ID.Kind, and Reason while preserving raw ID.
	dm := New([]Choice{{ID: model.ID{Kind: badKind, Name: bad}, Reason: bad, CanAdopt: true}})
	dm.width, dm.height = 104, 22
	for _, line := range strings.Split(dm.View().Content, "\n") {
		if strings.ContainsAny(line, "\r\a\u009b\u202e") || strings.Contains(line, "\x1b[2J") || strings.Contains(line, "\x1b]52;") {
			t.Fatalf("unsafe drift rendered line: %q", line)
		}
	}
}

func TestDriftMediumReasonPreservesFocusScrollbarAndHitboxes(t *testing.T) {
	choices := make([]Choice, 12)
	for i := range choices {
		choices[i] = Choice{
			ID:        fid(model.Formula, fmt.Sprintf("pkg-%02d", i)),
			Reason:    fmt.Sprintf("drift reason %02d", i),
			CanAdopt:  true,
			CanRemove: true,
		}
	}
	m := New(choices)
	m.width, m.height = 80, 16 // medium non-split layout with 12 items > panel body
	// Move cursor to the last item so scrolling is active.
	m.key("end")
	render := m.renderDrift()
	plain := ansi.Strip(strings.Join(render.lines, "\n"))
	// Focused row (pkg-11) AND its reason line must BOTH be visible.
	if !strings.Contains(plain, "pkg-11") {
		t.Fatalf("focused bottom row vanished in drift medium layout:\n%s", plain)
	}
	if !strings.Contains(plain, "drift reason 11") {
		t.Fatalf("focused reason missing in drift medium layout:\n%s", plain)
	}
	// Clicking the reason line must NOT hit any phantom package row.
	reasonY := -1
	for y, ln := range render.lines {
		if strings.Contains(ansi.Strip(ln), "drift reason 11") {
			reasonY = y
			break
		}
	}
	if reasonY < 0 {
		t.Fatal("could not locate reason line")
	}
	if ev := m.View().OnMouse(tea.MouseClickMsg{X: 4, Y: reasonY, Button: tea.MouseLeft}); ev != nil {
		t.Fatalf("reason line triggered phantom row click at y=%d", reasonY)
	}
	// Every rendered row hitbox must visually contain that row's package name.
	for _, hit := range render.rows {
		line := ansi.Strip(render.lines[hit.yStart])
		if !strings.Contains(line, hit.choice.id.Name) {
			t.Fatalf("row hitbox at y=%d expected %q, line was %q", hit.yStart, hit.choice.id.Name, line)
		}
	}
}

func TestUnselectedRowsKeepBadgesAndFlushScrollbar(t *testing.T) {
	longName := "owner/custom-tap/very-long-package-name-for-alignment-check"
	dm := New([]Choice{
		{ID: fid(model.Formula, "alpha"), CanAdopt: true, CanRemove: true},
		{ID: fid(model.Formula, longName), CanAdopt: false, CanRemove: false},
		{ID: fid(model.Formula, "gamma"), CanAdopt: true, CanRemove: true},
		{ID: fid(model.Formula, "delta"), CanAdopt: true, CanRemove: true},
		{ID: fid(model.Formula, "epsilon"), CanAdopt: true, CanRemove: true},
		{ID: fid(model.Formula, "zeta"), CanAdopt: true, CanRemove: true},
		{ID: fid(model.Formula, "eta"), CanAdopt: true, CanRemove: true},
		{ID: fid(model.Formula, "theta"), CanAdopt: true, CanRemove: true},
	})
	dm.width, dm.height = 76, 13 // forces scrollbar + unselected long protected row
	dm.cursor = 0
	render := dm.renderDrift()
	// Row index 1 is unselected longName; it must keep its "protected" badge.
	rowLine := ansi.Strip(render.lines[render.rows[1].yStart])
	if !strings.Contains(rowLine, "protected") {
		t.Fatalf("unselected long row lost protected badge: %q", rowLine)
	}
	// Scrollbar column must align identically on selected and unselected rows.
	wantBorderX := ansi.StringWidth(rowLine) - 1
	for _, hit := range render.rows {
		ln := ansi.Strip(render.lines[hit.yStart])
		if w := ansi.StringWidth(ln); w != wantBorderX+1 {
			t.Fatalf("row width mismatch: got %d want %d in %q", w, wantBorderX+1, ln)
		}
	}
}

func TestExtremeDimensionsNeverOverflowHeightOrWidthAndHitboxesMatchVisuals(t *testing.T) {
	installed := []PackageChoice{
		{ID: fid(model.Tap, "owner/tools"), Installed: true},
		{ID: fid(model.Formula, "jq"), Installed: true, Version: "1.8.2", Description: "JSON processor", Developer: "jqlang"},
		{ID: fid(model.Cask, "firefox"), Installed: true, Version: "140.0", Description: "Web browser", Developer: "mozilla"},
	}
	pm := NewPackages(PackageOptions{
		Title:     "Browse",
		Backend:   model.Homebrew,
		Prefix:    "/opt/homebrew",
		Verified:  false,
		Notice:    "Verification pending",
		Installed: installed,
	})
	pm.searchErr = "network timeout"
	pm.pending[fid(model.Formula, "jq")] = PackageRemove

	dm := New([]Choice{
		{ID: fid(model.Formula, "ripgrep"), CanAdopt: true, CanRemove: true, Reason: "unmanaged root"},
		{ID: fid(model.Cask, "firefox"), CanAdopt: true, CanRemove: false, Reason: "protected"},
	})
	dm.searching = true
	dm.query = "rip"

	pr := NewProvider("go", goProviders())

	dims := [][2]int{
		{1, 1}, {4, 3}, {5, 4}, {10, 5}, {20, 6}, {24, 10},
		{56, 12}, {58, 14}, {60, 14}, {80, 12}, {96, 14}, {96, 15}, {120, 28},
	}
	for _, d := range dims {
		w, h := d[0], d[1]
		// Package browser
		pm.review = false
		pm.width, pm.height = w, h
		prRender := pm.renderPackage()
		if len(prRender.lines) > h {
			t.Fatalf("packages %dx%d height overflow: %d > %d", w, h, len(prRender.lines), h)
		}
		for i, ln := range prRender.lines {
			if lw := ansi.StringWidth(ln); lw > w {
				t.Fatalf("packages %dx%d line %d width overflow: %d > %d (%q)", w, h, i, lw, w, ansi.Strip(ln))
			}
		}
		if prRender.reviewHit != nil {
			if prRender.reviewHit.yStart >= len(prRender.lines) {
				t.Fatalf("packages %dx%d reviewHit y=%d out of bounds", w, h, prRender.reviewHit.yStart)
			}
			line := ansi.Strip(prRender.lines[prRender.reviewHit.yStart])
			if !strings.Contains(line, "Review") {
				t.Fatalf("packages %dx%d reviewHit y=%d does not contain CTA: %q", w, h, prRender.reviewHit.yStart, line)
			}
		}

		// Review view
		pm.review = true
		rv := pm.View()
		rvLines := strings.Split(rv.Content, "\n")
		if len(rvLines) > h {
			t.Fatalf("review %dx%d height overflow: %d > %d", w, h, len(rvLines), h)
		}
		if rv.MouseMode != tea.MouseModeCellMotion {
			t.Fatalf("review view missing MouseModeCellMotion")
		}

		// Drift view
		dm.width, dm.height = w, h
		dr := dm.renderDrift()
		if len(dr.lines) > h {
			t.Fatalf("drift %dx%d height overflow: %d > %d", w, h, len(dr.lines), h)
		}
		for i, ln := range dr.lines {
			if lw := ansi.StringWidth(ln); lw > w {
				t.Fatalf("drift %dx%d line %d width overflow: %d > %d (%q)", w, h, i, lw, w, ansi.Strip(ln))
			}
		}

		// Provider view
		pr.width, pr.height = w, h
		pv := pr.renderProvider()
		if len(pv.lines) > h {
			t.Fatalf("provider %dx%d height overflow: %d > %d", w, h, len(pv.lines), h)
		}
		for i, ln := range pv.lines {
			if lw := ansi.StringWidth(ln); lw > w {
				t.Fatalf("provider %dx%d line %d width overflow: %d > %d (%q)", w, h, i, lw, w, ansi.Strip(ln))
			}
		}
	}
}

func TestPostConfirmKeysCannotCancelSelectionAndProviderAcceptsSpace(t *testing.T) {
	// Drift: Enter then queued Esc/Ctrl+C must keep confirmed selection.
	dm := New([]Choice{{ID: fid(model.Formula, "jq"), CanAdopt: true}})
	dm.key("space")
	dm.key("enter")
	dm.key("esc")
	dm.key("ctrl+c")
	if res := dm.Result(); res.Cancelled || len(res.Adopt) != 1 {
		t.Fatalf("drift selection cancelled after confirm: %+v", res)
	}

	// Provider: spacebar works in filter, and post-Enter Esc/Ctrl+C keeps selection.
	pm := NewProvider("tool", []ProviderChoice{
		{ID: model.ID{Kind: "github", Name: "my tool darwin.tar.gz"}},
		{ID: model.ID{Kind: "github", Name: "other.tar.gz"}},
	})
	pm.key("m")
	pm.key("y")
	pm.key("space")
	pm.key("t")
	if pm.query != "my t" || len(pm.filtered()) != 1 {
		t.Fatalf("provider space filter failed: query=%q filtered=%v", pm.query, pm.filtered())
	}
	pm.key("enter")
	pm.key("esc")
	pm.key("ctrl+c")
	if res := pm.Result(); res.Cancelled || res.ID.Name != "my tool darwin.tar.gz" {
		t.Fatalf("provider selection cancelled after confirm: %+v", res)
	}

	// PackageModel: post-Enter Ctrl+C must keep confirmed selection.
	pkg := NewPackages(PackageOptions{Verified: true, Installed: installedFixture()})
	pkg.key("enter")
	pkg.key("ctrl+c")
	if res := pkg.Result(); res.Cancelled {
		t.Fatalf("package selection cancelled after confirm: %+v", res)
	}
}
