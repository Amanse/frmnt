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

func TestTapInstallAndRetention(t *testing.T) {
	tp := tap("owner/repo")
	missing := f("owner/repo/missing")
	p := build(t, Input{Snapshot: snapshot(pkg(tp)), Desired: []model.ID{missing}, AllowDrift: true})
	checkIDs(t, p.Retained, tp)
	checkIDs(t, p.Remove)
	p = build(t, Input{Snapshot: snapshot(pkg(tp)), Protected: []model.ID{missing}, AllowDrift: true})
	checkIDs(t, p.Retained, tp)
	p = build(t, Input{Snapshot: snapshot(), Desired: []model.ID{missing, tp}})
	checkIDs(t, p.Install, tp, missing)
}
func TestRequiredClosureIsNotDrift(t *testing.T) {
	a, b, c, x := f("a"), f("b"), f("c"), f("x")
	p := build(t, Input{Snapshot: snapshot(pkg(a, b), pkg(b, c), pkg(c), pkg(x)), Desired: []model.ID{a}, AllowDrift: true})
	checkIDs(t, p.Drift, x)
	checkIDs(t, p.Retained, a, b, c)
	checkIDs(t, p.Remove, x)
}
func TestInvalidIDs(t *testing.T) {
	for _, id := range []model.ID{
		f("--help"), f("a/b"), f("a//b"), f("a/b/--flag"), f("a/b/c/d"), f("a\nrm"),
		tap("single"), tap("owner/homebrew-repo"), f("homebrew/core/git"), tap("a/b/c"), tap("a/.."), {Kind: model.Cask, Name: "-flag"},
		{Kind: "bad kind", Name: "name"}, {Kind: "npm", Name: "@scope/../pkg"},
	} {
		if _, err := Build(Input{Desired: []model.ID{id}}); err == nil {
			t.Errorf("accepted %+v", id)
		}
	}
	for _, id := range []model.ID{f("openssl@3"), f("owner/repo/foo@1.2"), tap("owner/repo"), {Kind: "npm", Name: "@scope/pkg"}} {
		if _, err := Build(Input{Desired: []model.ID{id}}); err != nil {
			t.Errorf("rejected %+v: %v", id, err)
		}
	}
}

func TestClearRemovesEverythingIgnoringPins(t *testing.T) {
	a, b, c := f("a"), f("b"), f("c")
	pin := true
	p := pkg(a, b)
	p.Pinned = &pin
	unknown := pkg(c)
	unknown.Pinned = nil
	p2, err := Clear(snapshot(p, pkg(b), unknown), nil)
	if err != nil {
		t.Fatal(err)
	}
	checkIDs(t, p2.Remove, a, b, c)
	if len(p2.Retained) != 0 || len(p2.Blocked) != 0 {
		t.Fatalf("%+v", p2)
	}
	p3, err := Clear(snapshot(p, pkg(b), unknown), []model.ID{b})
	if err != nil {
		t.Fatal(err)
	}
	checkIDs(t, p3.Remove, a, c)
	checkIDs(t, p3.Retained, b)
}

func TestClearOrdersDependenciesHandlesCyclesAndUnsupportedKinds(t *testing.T) {
	dep, a, c := f("dep"), f("a"), f("c")
	tp := tap("owner/repo")
	npm := model.ID{Kind: "npm", Name: "@scope/pkg"}
	cycleA, cycleB := f("cycle-a"), f("cycle-b")
	p, err := Clear(snapshot(pkg(a, dep), pkg(dep), pkg(tp), pkg(cycleA, cycleB), pkg(cycleB, cycleA), pkg(c), pkg(npm)), nil)
	if err != nil {
		t.Fatal(err)
	}
	checkIDs(t, p.Remove, a, c, dep, tp, cycleA, cycleB)
	if len(p.Blocked) != 0 {
		t.Fatalf("blocked: %+v", p.Blocked)
	}
	checkIDs(t, p.Retained, npm)
	if p.Retained[0].Reason != "unsupported kind" {
		t.Fatalf("reason: %+v", p.Retained)
	}
	// Active protection extends through the dependency closure.
	protected, err := Clear(snapshot(pkg(a, dep), pkg(dep), pkg(c)), []model.ID{a})
	if err != nil {
		t.Fatal(err)
	}
	checkIDs(t, protected.Remove, c)
	checkIDs(t, protected.Retained, a, dep)
}

func TestClearRejectsMalformedInventory(t *testing.T) {
	a := f("a")
	if _, err := Clear(snapshot(pkg(a), pkg(a)), nil); err == nil {
		t.Fatal("duplicate inventory accepted")
	}
	if _, err := Clear(snapshot(pkg(a)), []model.ID{{Kind: model.Formula, Name: "--bad"}}); err == nil {
		t.Fatal("invalid protection accepted")
	}
}

func TestClearProtectsSourceTapsAndBlocksUnknownDependencies(t *testing.T) {
	tapID := tap("owner/repo")
	third := model.ID{Kind: model.Formula, Name: "owner/repo/tool"}
	other := f("other")
	// Protected qualified formula must retain its source tap.
	p, err := Clear(snapshot(pkg(third), pkg(tapID), pkg(other)), []model.ID{third})
	if err != nil {
		t.Fatal(err)
	}
	checkIDs(t, p.Remove, other)
	checkIDs(t, p.Retained, third, tapID)

	// Incomplete metadata for a protected package blocks uncertain removals.
	incomplete := pkg(third)
	incomplete.DependenciesComplete = false
	p, err = Clear(snapshot(incomplete, pkg(tapID), pkg(other)), []model.ID{third})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Remove) != 0 {
		t.Fatalf("uncertain removal scheduled: %+v", p.Remove)
	}
	checkIDs(t, p.Blocked, other)

	// Incomplete metadata among removal candidates blocks all removals.
	candidate := pkg(other)
	candidate.DependenciesComplete = false
	p, err = Clear(snapshot(candidate, pkg(f("second"))), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Remove) != 0 || len(p.Blocked) != 2 {
		t.Fatalf("incomplete candidate plan: %+v", p)
	}
}

func TestClearRetainsCasksInDisposableStore(t *testing.T) {
	cask := model.ID{Kind: model.Cask, Name: "example/tools/app"}
	p, err := Clear(snapshot(pkg(cask), pkg(f("kept"))), nil)
	if err != nil {
		t.Fatal(err)
	}
	checkIDs(t, p.Remove, f("kept"))
	checkIDs(t, p.Retained, cask)
	if p.Retained[0].Reason != "cask unsupported in disposable store" {
		t.Fatalf("reason: %+v", p.Retained)
	}
}
