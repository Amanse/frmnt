package tui

import (
	"strings"
	"testing"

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

func TestProviderNarrowTerminal(t *testing.T) {
	m := NewProvider("go", goProviders())
	m.width, m.height = 20, 9
	for _, line := range strings.Split(m.View().Content, "\n") {
		if ansi.StringWidth(line) > 20 {
			t.Fatalf("line wraps: %q", line)
		}
	}
}
