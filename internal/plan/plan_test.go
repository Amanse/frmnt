package plan

import (
	"frmnt/internal/model"
	"reflect"
	"testing"
)

func f(n string) model.ID   { return model.ID{Kind: model.Formula, Name: n} }
func tap(n string) model.ID { return model.ID{Kind: model.Tap, Name: n} }
func pkg(id model.ID, deps ...model.ID) model.Package {
	b := false
	return model.Package{ID: id, Dependencies: deps, DependenciesComplete: true, Pinned: &b}
}
func snapshot(p ...model.Package) model.Snapshot { return model.Snapshot{Verified: true, Packages: p} }
func actionIDs(a []Action) []model.ID {
	var r []model.ID
	for _, v := range a {
		r = append(r, v.ID)
	}
	return r
}
func checkIDs(t *testing.T, a []Action, w ...model.ID) {
	t.Helper()
	if got := actionIDs(a); !reflect.DeepEqual(got, w) {
		t.Fatalf("got %v want %v", got, w)
	}
}
func build(t *testing.T, in Input) Plan {
	t.Helper()
	p, e := Build(in)
	if e != nil {
		t.Fatal(e)
	}
	return p
}
func TestSharedRoots(t *testing.T) {
	a, b, d, x := f("a"), f("b"), f("dep"), f("extra")
	p := build(t, Input{Snapshot: snapshot(pkg(a, d), pkg(b, d), pkg(d), pkg(x, d)), Desired: []model.ID{a, b, a}, Managed: []model.ID{x, d}})
	checkIDs(t, p.Remove, x)
	checkIDs(t, p.Retained, a, b, d)
}
func TestOrphanOrderAndTap(t *testing.T) {
	a, b, c, tp := f("owner/repo/a"), f("b"), f("c"), tap("owner/repo")
	p := build(t, Input{Snapshot: snapshot(pkg(tp), pkg(c), pkg(b, c), pkg(a, b)), Managed: []model.ID{a, b, c, tp}})
	checkIDs(t, p.Remove, a, b, c, tp)
}
func TestUnverifiedAndUnknown(t *testing.T) {
	a, b := f("a"), f("b")
	s := snapshot(pkg(a), pkg(b))
	s.Verified = false
	p := build(t, Input{Snapshot: s, AllowDrift: true})
	if len(p.Remove) != 0 || len(p.Blocked) != 2 {
		t.Fatal(p)
	}
	s.Verified = true
	s.Packages[0].DependenciesComplete = false
	p = build(t, Input{Snapshot: s, Desired: []model.ID{a}, AllowDrift: true})
	checkIDs(t, p.Blocked, b)
	p = build(t, Input{Snapshot: s, AllowDrift: true})
	if len(p.Remove) != 0 || len(p.Blocked) != 2 {
		t.Fatal(p)
	}
}
func TestOwnershipProtectionAndExplicit(t *testing.T) {
	a, b, c, d, e := f("a"), f("b"), f("c"), f("d"), f("e")
	pin := true
	cp := pkg(c)
	cp.Pinned = &pin
	dp := pkg(d)
	dp.Pinned = nil
	p := build(t, Input{Snapshot: snapshot(pkg(a, b), pkg(b), cp, dp, pkg(e)), Remove: []model.ID{b, c, d, e}, Protected: []model.ID{a}})
	checkIDs(t, p.Remove, e)
	checkIDs(t, p.Retained, a, b, c, d)
}
func TestDisabledAndMissing(t *testing.T) {
	c := model.ID{Kind: model.Cask, Name: "app"}
	a, b := f("a"), f("b")
	p := build(t, Input{Snapshot: snapshot(pkg(c, a), pkg(a)), Desired: []model.ID{b, b, {Kind: model.Tap, Name: "owner/repo"}}, Enabled: map[model.Kind]bool{model.Formula: true}, AllowDrift: true})
	checkIDs(t, p.Install, b)
	checkIDs(t, p.Retained, c, a)
}
func TestCycle(t *testing.T) {
	a, b, c, d := f("a"), f("b"), f("c"), f("d")
	p := build(t, Input{Snapshot: snapshot(pkg(a, b), pkg(b, a, c), pkg(c), pkg(d)), AllowDrift: true})
	checkIDs(t, p.Remove, d)
	checkIDs(t, p.Blocked, a, b, c)
}
func TestValidationAndDeterminism(t *testing.T) {
	a, b := f("a"), f("b")
	if _, err := Build(Input{Snapshot: snapshot(pkg(a), pkg(a))}); err == nil {
		t.Fatal("duplicate accepted")
	}
	if _, err := Build(Input{Snapshot: snapshot(pkg(f("")))}); err == nil {
		t.Fatal("empty accepted")
	}
	p := build(t, Input{Snapshot: snapshot(pkg(a), pkg(b)), AllowDrift: true})
	q := build(t, Input{Snapshot: snapshot(pkg(b), pkg(a)), AllowDrift: true})
	if !reflect.DeepEqual(p, q) {
		t.Fatalf("%v != %v", p, q)
	}
}
