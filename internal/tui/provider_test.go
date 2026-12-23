package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"frmnt/internal/model"
	"github.com/charmbracelet/x/ansi"
)

func goProviders() []ProviderChoice {
	return []ProviderChoice{
		{ID: model.ID{Kind: model.Formula, Name: "go"}},
		{ID: model.ID{Kind: model.Formula, Name: "go@1.23"}},
		{ID: model.ID{Kind: model.Formula, Name: "go@1.24"}},
		{ID: model.ID{Kind: model.Formula, Name: "go@1.25"}},
		{ID: model.ID{Kind: model.Formula, Name: "go@1.26"}, Installed: true},
	}
}

func TestProviderFilterAndSelect(t *testing.T) {
	m := NewProvider("go", goProviders())
	for _, r := range "1.26" {
		m.key(string(r))
	}
	if got := m.filtered(); len(got) != 1 || m.choices[got[0]].ID.Name != "go@1.26" {
		t.Fatalf("filtered %v", got)
	}
	if !m.key("enter") {
		t.Fatal("enter did not finish")
	}
	r := m.Result()
	if r.Cancelled || r.ID.Name != "go@1.26" {
		t.Fatalf("%+v", r)
	}
}

func TestProviderNavigationAndBackspace(t *testing.T) {
	m := NewProvider("go", goProviders())
	m.key("down")
	m.key("down")
	m.key("z") // no matches; enter must not select anything
	if m.key("enter") || m.done {
		t.Fatal("selected while no candidates matched")
	}
	m.key("backspace")
	m.key("down")
	if !m.key("enter") {
		t.Fatal("enter did not finish")
	}
	if r := m.Result(); r.Cancelled || r.ID.Name != "go@1.23" {
		t.Fatalf("%+v", r)
	}
}

func TestProviderCancel(t *testing.T) {
	m := NewProvider("go", goProviders())
	m.key("down")
	m.key("esc")
	if r := m.Result(); !r.Cancelled || r.ID != (model.ID{}) {
		t.Fatalf("%+v", r)
	}
}

func TestProviderCenteredPaletteAndMouseClick(t *testing.T) {
	m := NewProvider("go", goProviders())
	m.width, m.height = 96, 26
	v := m.View()
	if !v.AltScreen || v.BackgroundColor == nil || v.Cursor == nil || v.MouseMode != tea.MouseModeCellMotion {
		t.Fatalf("provider view metadata missing: %+v", v)
	}
	plain := ansi.Strip(v.Content)
	for _, want := range []string{"Select Provider", "◈", "frmnt", "go@1.26", "installed"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("provider palette missing %q:\n%s", want, plain)
		}
	}
	render := m.renderProvider()
	if len(render.rows) < 5 {
		t.Fatalf("expected 5 clickable rows, got %d", len(render.rows))
	}
	// Click go@1.26 (index 4)
	hit := render.rows[4]
	ev := v.OnMouse(tea.MouseClickMsg{X: hit.xStart + 2, Y: hit.yStart, Button: tea.MouseLeft})
	if ev == nil {
		t.Fatal("provider row click did not resolve")
	}
	m.Update(ev())
	if r := m.Result(); r.Cancelled || r.ID.Name != "go@1.26" {
		t.Fatalf("provider click result: %+v", r)
	}
}

func TestProviderNarrowTerminal(t *testing.T) {
	m := NewProvider("go", goProviders())
	for _, sz := range [][2]int{{100, 26}, {60, 18}, {20, 9}} {
		m.width, m.height = sz[0], sz[1]
		for _, line := range strings.Split(m.View().Content, "\n") {
			if ansi.StringWidth(line) > sz[0] {
				t.Fatalf("size %dx%d line wraps (%d): %q", sz[0], sz[1], ansi.StringWidth(line), ansi.Strip(line))
			}
		}
	}
}
