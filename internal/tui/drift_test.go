package tui

import (
	"frmnt/internal/model"
	"testing"
)

func TestSelectionSearchAndProtection(t *testing.T) {
	a := model.ID{Kind: model.Formula, Name: "ripgrep"}
	b := model.ID{Kind: model.Cask, Name: "firefox"}
	m := New([]Choice{{ID: a, CanAdopt: true, CanRemove: true}, {ID: b, CanAdopt: true, CanRemove: false}})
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
