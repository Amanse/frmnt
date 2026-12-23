package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"frmnt/internal/model"
	"github.com/charmbracelet/x/ansi"
)

func TestSelectionSearchAndProtection(t *testing.T) {
	a := model.ID{Kind: model.Formula, Name: "ripgrep"}
	b := model.ID{Kind: model.Cask, Name: "firefox"}
	m := New([]Choice{{ID: a, CanAdopt: true, CanRemove: true, Reason: "installed manually"}, {ID: b, CanAdopt: true, CanRemove: false, Reason: "required by workflow"}})
	m.key("space")
	m.key("down")
	m.key("tab")
	m.key("space")
	if len(m.selection) != 1 {
		t.Fatal(m.selection)
	}
	m.key("/")
	m.key("r")
	m.key("g")
	m.key("enter")
	if len(m.filtered()) != 1 {
		t.Fatal(m.filtered())
	}
	m.key("space")
	m.key("enter")
	r := m.Result()
	if r.Cancelled || len(r.Remove) != 1 || r.Remove[0] != a || len(r.Adopt) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestCancelDoesNotReturnSelection(t *testing.T) {
	m := New([]Choice{{ID: model.ID{Kind: model.Formula, Name: "jq"}, CanAdopt: true}})
	m.key("space")
	m.key("esc")
	r := m.Result()
	if !r.Cancelled || len(r.Adopt) > 0 {
		t.Fatal(r)
	}
}

func TestDriftThemedViewAndMouseModeSwitch(t *testing.T) {
	a := model.ID{Kind: model.Formula, Name: "ripgrep"}
	b := model.ID{Kind: model.Cask, Name: "firefox"}
	m := New([]Choice{
		{ID: a, CanAdopt: true, CanRemove: true, Reason: "unmanaged root formula"},
		{ID: b, CanAdopt: true, CanRemove: false, Reason: "protected cask"},
	})
	m.width, m.height = 104, 24
	v := m.View()
	if !v.AltScreen || v.BackgroundColor == nil || v.WindowTitle == "" || v.MouseMode != tea.MouseModeCellMotion {
		t.Fatalf("drift view metadata missing: %+v", v)
	}
	plain := ansi.Strip(v.Content)
	for _, want := range []string{"◈", "frmnt", "drift review", "Unmanaged Drift", "Drift Details", "unmanaged root formula", "Import to Brewfile", "Uninstall eligible"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("drift studio missing %q:\n%s", want, plain)
		}
	}
	render := m.renderDrift()
	if len(render.modes) != 2 || len(render.rows) < 1 {
		t.Fatalf("drift hitboxes missing: modes=%+v rows=%+v", render.modes, render.rows)
	}
	// Click "Uninstall eligible" mode pill
	ev := v.OnMouse(tea.MouseClickMsg{X: render.modes[1].start + 1, Y: render.modeY, Button: tea.MouseLeft})
	if ev == nil {
		t.Fatal("mode pill click did not resolve")
	}
	m.Update(ev())
	if m.mode != remove {
		t.Fatalf("mode after click = %v, want remove", m.mode)
	}
	// Click first row to stage removal
	ev = m.View().OnMouse(tea.MouseClickMsg{X: render.rows[0].xStart + 2, Y: render.rows[0].yStart, Button: tea.MouseLeft})
	if ev == nil {
		t.Fatal("row click did not resolve")
	}
	m.Update(ev())
	if m.selection[a] != remove {
		t.Fatalf("row click did not toggle remove: %+v", m.selection)
	}
}

func TestDriftStaleClickCannotRemoveOnModeSwitchOrCancelOnDoubleClick(t *testing.T) {
	a := model.ID{Kind: model.Formula, Name: "ripgrep"}
	m := New([]Choice{{ID: a, CanAdopt: true, CanRemove: true, Reason: "unmanaged root"}})
	m.width, m.height = 104, 24

	// Capture frame while in Import (adopt) mode.
	adoptView := m.View()
	render := m.renderDrift()
	click := tea.MouseClickMsg{X: render.rows[0].xStart + 2, Y: render.rows[0].yStart, Button: tea.MouseLeft}
	staleImportClick := adoptView.OnMouse(click)
	if staleImportClick == nil {
		t.Fatal("adopt row click did not resolve")
	}

	// P1: Action mode switches to Remove before the Import click is processed.
	// The stale Import click must NOT stage an unintended uninstall.
	m.key("tab")
	if m.mode != remove {
		t.Fatalf("expected remove mode, got %v", m.mode)
	}
	m.Update(staleImportClick())
	if got := m.selection[a]; got != 0 {
		t.Fatalf("stale Import click mutated selection in Remove mode: got %v, want unselected", got)
	}

	// P2: Switch back to Import mode and process two clicks against the same
	// rendered view. The first stages adopt; the second must NOT cancel it.
	m.key("tab")
	adoptView = m.View()
	first := adoptView.OnMouse(click)
	second := adoptView.OnMouse(click)
	if first == nil || second == nil {
		t.Fatal("clicks from same frame did not resolve")
	}
	m.Update(first())
	if m.selection[a] != adopt {
		t.Fatalf("first click did not stage adopt: %+v", m.selection)
	}
	m.Update(second())
	if m.selection[a] != adopt {
		t.Fatalf("second click from same rendered view cancelled staged selection: %+v", m.selection)
	}

	// A fresh rendered view after staging CAN explicitly unstage the item.
	freshView := m.View()
	unstage := freshView.OnMouse(click)
	if unstage == nil {
		t.Fatal("fresh unstage click did not resolve")
	}
	m.Update(unstage())
	if m.selection[a] != 0 {
		t.Fatalf("fresh click did not unstage selection: %+v", m.selection)
	}
}

func TestNarrowTerminal(t *testing.T) {
	m := New([]Choice{{ID: model.ID{Kind: model.Formula, Name: "example/long-tap/very-long-package-name"}, CanAdopt: true, Reason: "a long reason"}})
	for _, sz := range [][2]int{{110, 26}, {80, 22}, {24, 10}} {
		m.width, m.height = sz[0], sz[1]
		for _, line := range strings.Split(m.View().Content, "\n") {
			if ansi.StringWidth(line) > sz[0] {
				t.Fatalf("size %dx%d line wraps (%d): %q", sz[0], sz[1], ansi.StringWidth(line), ansi.Strip(line))
			}
		}
	}
}
