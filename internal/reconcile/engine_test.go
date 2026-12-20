package reconcile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"frmnt/internal/backend/mutate"
	"frmnt/internal/config"
	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"frmnt/internal/plan"
	"frmnt/internal/state"
)

func formula(n string) model.ID { return model.ID{Kind: model.Formula, Name: n} }
func packageOf(id model.ID, deps ...model.ID) model.Package {
	return model.Package{ID: id, Versions: []string{"1"}, Dependencies: deps, DependenciesComplete: true, Pinned: new(bool)}
}

type fakeBackend struct {
	snapshot        model.Snapshot
	calls           []string
	fail            model.ID
	withDep         map[model.ID]model.ID
	unverifiedAfter bool
	options         map[model.ID]mutate.Options
}

func (f *fakeBackend) observe(context.Context) (model.Snapshot, error) {
	s := f.snapshot
	s.Packages = append([]model.Package(nil), s.Packages...)
	return s, nil
}
func (f *fakeBackend) Install(_ context.Context, id model.ID, opts mutate.Options) error {
	f.calls = append(f.calls, "install "+id.Name)
	if f.options == nil {
		f.options = map[model.ID]mutate.Options{}
	}
	f.options[id] = opts
	if id == f.fail {
		return errors.New("fixture install failure")
	}
	if dep, ok := f.withDep[id]; ok {
		if !has(f.snapshot, dep) {
			f.snapshot.Packages = append(f.snapshot.Packages, packageOf(dep))
		}
		f.snapshot.Packages = append(f.snapshot.Packages, packageOf(id, dep))
	} else {
		f.snapshot.Packages = append(f.snapshot.Packages, packageOf(id))
	}
	if f.unverifiedAfter {
		f.snapshot.Verified = false
	}
	return nil
}
func (f *fakeBackend) Remove(_ context.Context, id model.ID) error {
	f.calls = append(f.calls, "remove "+id.Name)
	for i, p := range f.snapshot.Packages {
		if p.ID == id {
			f.snapshot.Packages = append(f.snapshot.Packages[:i], f.snapshot.Packages[i+1:]...)
			break
		}
	}
	if f.unverifiedAfter {
		f.snapshot.Verified = false
	}
	return nil
}
func fixture(t *testing.T, contents string) (Engine, *fakeBackend) {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backend = model.Malt
	cfg.Malt.Prefix = filepath.Join(dir, "malt")
	cfg.Paths.Brewfile = filepath.Join(dir, "Brewfile")
	cfg.Paths.State = filepath.Join(dir, "state")
	if err = os.WriteFile(cfg.Paths.Brewfile, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	f := &fakeBackend{snapshot: model.Snapshot{Backend: model.Malt, Prefix: cfg.Malt.Prefix, Verified: true}, withDep: map[model.ID]model.ID{}}
	return Engine{Config: cfg, Inventory: f.observe, Mutator: f, CheckCask: func(context.Context, model.ID) error { return nil }, Now: func() time.Time { return time.Unix(1700000000, 0) }}, f
}
func TestInstallThenOrphanRemoval(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	a, b := formula("alpha"), formula("dep")
	f.withDep[a] = b
	r, err := e.Run(ctx, Request{Kind: "install", Add: []model.ID{a}})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Installed) != 1 || !has(f.snapshot, b) {
		t.Fatalf("%+v", r)
	}
	bfile, _ := os.ReadFile(e.Config.Paths.Brewfile)
	if !strings.Contains(string(bfile), `brew 'alpha'`) {
		t.Fatal(string(bfile))
	}
	f.calls = nil
	if _, err = e.Run(ctx, Request{Kind: "apply"}); err != nil || len(f.calls) != 0 {
		t.Fatalf("idempotency %v %v", f.calls, err)
	}
	r, err = e.Run(ctx, Request{Kind: "uninstall", Remove: []model.ID{a}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.calls, []string{"remove alpha", "remove dep"}) || len(r.Removed) != 2 {
		t.Fatalf("%v %+v", f.calls, r)
	}
}
func TestSharedDependencyRetained(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "brew \"alpha\"\nbrew \"beta\"\n")
	a, b, c := formula("alpha"), formula("dep"), formula("beta")
	f.snapshot.Packages = []model.Package{packageOf(a, b), packageOf(b), packageOf(c, b)}
	if _, err := e.Run(ctx, Request{Kind: "apply"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(ctx, Request{Kind: "uninstall", Remove: []model.ID{a}}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.calls, []string{"remove alpha"}) || !has(f.snapshot, b) {
		t.Fatal(f.calls)
	}
}
func TestInstallFailurePreservesIntentAndSkipsRemoval(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "brew \"old\"\n")
	old, b := formula("old"), formula("new")
	f.snapshot.Packages = []model.Package{packageOf(old)}
	if _, err := e.Run(ctx, Request{Kind: "apply"}); err != nil {
		t.Fatal(err)
	}
	f.fail = b
	_, err := e.Run(ctx, Request{Kind: "apply", Add: []model.ID{b}, Remove: []model.ID{old}})
	if err == nil || !has(f.snapshot, old) || !reflect.DeepEqual(f.calls, []string{"install new"}) {
		t.Fatalf("%v %v", err, f.calls)
	}
	content, _ := os.ReadFile(e.Config.Paths.Brewfile)
	if !strings.Contains(string(content), `brew 'new'`) || strings.Contains(string(content), `brew 'old'`) {
		t.Fatal(string(content))
	}
}
func TestUnverifiedBeforeAndAfter(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	a := formula("alpha")
	f.snapshot.Verified = false
	if _, err := e.Run(ctx, Request{Kind: "install", Add: []model.ID{a}}); err == nil || len(f.calls) > 0 {
		t.Fatalf("%v %v", err, f.calls)
	}
	f.snapshot.Verified = true
	f.unverifiedAfter = true
	if _, err := e.Run(ctx, Request{Kind: "install", Add: []model.ID{a}}); err == nil || len(f.calls) != 1 {
		t.Fatalf("%v %v", err, f.calls)
	}
	d, err := e.ReadState(ctx)
	if err != nil || len(d.Managed) != 0 {
		t.Fatalf("%+v %v", d, err)
	}
}
func TestTemporaryDoesNotReconcileOtherMissingRoot(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "brew \"permanent\"\n")
	a := formula("temp")
	r, err := e.Run(ctx, Request{Kind: "exec", Temporary: true, Add: []model.ID{a}})
	if err != nil || !reflect.DeepEqual(f.calls, []string{"install temp"}) || r.ManifestChanged {
		t.Fatalf("%+v %v %v", r, err, f.calls)
	}
}
func TestProjectFallbackRefresh(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	p := filepath.Join(t.TempDir(), "Brewfile")
	a, b := formula("alpha"), formula("beta")
	os.WriteFile(p, []byte("brew \"alpha\"\n"), 0600)
	if err := e.RegisterProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(p, []byte("brew \"beta\"\n"), 0600)
	f.snapshot.Packages = []model.Package{packageOf(a), packageOf(b)}
	if _, err := e.Run(ctx, Request{Kind: "apply"}); err != nil {
		t.Fatal(err)
	}
	os.Remove(p)
	f.calls = nil
	if _, err := e.Run(ctx, Request{Kind: "apply"}); err != nil || len(f.calls) > 0 || !has(f.snapshot, b) {
		t.Fatalf("%v %v", err, f.calls)
	}
}
func TestSymlinkRetargetDuringConfirmation(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	a := formula("drift")
	f.snapshot.Packages = []model.Package{packageOf(a)}
	p := e.Config.Paths.Brewfile
	os.Remove(p)
	target1 := p + ".one"
	target2 := p + ".two"
	os.WriteFile(target1, nil, 0600)
	os.WriteFile(target2, nil, 0600)
	os.Symlink(target1, p)
	_, err := e.Run(ctx, Request{Kind: "apply", Prune: true, Confirm: func(plan.Plan) error { os.Remove(p); return os.Symlink(target2, p) }})
	if err == nil || len(f.calls) > 0 {
		t.Fatalf("%v %v", err, f.calls)
	}
}
func TestAlternateFileCannotRemoveGlobalRoot(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "brew 'alpha'\n")
	a := formula("alpha")
	f.snapshot.Packages = []model.Package{packageOf(a)}
	if _, err := e.Run(ctx, Request{Kind: "apply"}); err != nil {
		t.Fatal(err)
	}
	alt := filepath.Join(t.TempDir(), "Brewfile")
	os.WriteFile(alt, nil, 0600)
	if _, err := e.Run(ctx, Request{Kind: "apply", File: alt}); err == nil {
		t.Fatal("unregistered alternate accepted")
	}
	if err := e.RegisterProject(ctx, alt); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(ctx, Request{Kind: "apply", File: alt}); err != nil {
		t.Fatal(err)
	}
	if !has(f.snapshot, a) || len(f.calls) > 0 {
		t.Fatalf("global root removed: %v", f.calls)
	}
}
func TestCaskRemovalChecksOtherBackend(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "cask 'alpha'\n")
	a := model.ID{Kind: model.Cask, Name: "alpha"}
	f.snapshot.Packages = []model.Package{packageOf(a)}
	if _, err := e.Run(ctx, Request{Kind: "apply"}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	e.CheckCask = func(context.Context, model.ID) error { calls++; return errors.New("other backend owns shared app") }
	_, err := e.Run(ctx, Request{Kind: "uninstall", Remove: []model.ID{a}})
	if err == nil || calls == 0 || !has(f.snapshot, a) || len(f.calls) > 0 {
		t.Fatalf("err=%v guard=%d native=%v", err, calls, f.calls)
	}
}
func TestEphemeralGCScope(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	a, b := formula("temp"), formula("old")
	if _, err := e.Run(ctx, Request{Kind: "exec", Temporary: true, Add: []model.ID{a}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(ctx, Request{Kind: "exec", Temporary: true, Add: []model.ID{b}}); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
	if _, err := e.Run(ctx, Request{Kind: "exec-gc", Remove: []model.ID{a}}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.calls, []string{"remove temp"}) || !has(f.snapshot, b) {
		t.Fatal(f.calls)
	}
}
func TestManualAliasResolvesWithoutChangingSource(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "brew 'python'\n")
	canonical := formula("python@3")
	f.snapshot.Packages = []model.Package{packageOf(canonical)}
	e.ResolveID = func(_ context.Context, id model.ID) (model.ID, error) {
		if id.Name == "python" {
			return canonical, nil
		}
		return id, nil
	}
	if _, err := e.Run(ctx, Request{Kind: "apply"}); err != nil || len(f.calls) > 0 {
		t.Fatalf("%v %v", err, f.calls)
	}
	b, _ := os.ReadFile(e.Config.Paths.Brewfile)
	if string(b) != "brew 'python'\n" {
		t.Fatal(string(b))
	}
	if _, err := e.Run(ctx, Request{Kind: "uninstall", Remove: []model.ID{canonical}}); err != nil {
		t.Fatal(err)
	}
	if has(f.snapshot, canonical) || !reflect.DeepEqual(f.calls, []string{"remove python@3"}) {
		t.Fatal(f.calls)
	}
}

func TestSystemScopeProtectsRegisteredProjectRoots(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	b := formula("project-tool")
	project := filepath.Join(t.TempDir(), "Brewfile")
	if err := os.WriteFile(project, []byte("brew 'project-tool'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := e.RegisterProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	f.snapshot.Packages = []model.Package{packageOf(b)}
	r, err := e.Preview(ctx, Request{Kind: "status"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Plan.Remove) != 0 || len(r.Plan.Install) != 0 {
		t.Fatalf("project package changed system plan: %+v", r.Plan)
	}
	found := false
	for _, a := range r.Plan.Retained {
		if a.ID == b && a.Reason == "protected" {
			found = true
		}
	}
	if !found {
		t.Fatalf("project package was not protected: %+v", r.Plan)
	}
	// A missing project manifest preserves its last-known roots.
	if err := os.Remove(project); err != nil {
		t.Fatal(err)
	}
	r, err = e.Preview(ctx, Request{Kind: "status"})
	if err != nil || len(r.Plan.Remove) != 0 {
		t.Fatalf("missing project root lost protection: %+v %v", r.Plan, err)
	}
}

func TestIsolatedProjectStoreIgnoresSystemManifest(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "brew 'system-tool'\n")
	e.IsolatedProjectStore = true
	project := filepath.Join(t.TempDir(), "Brewfile")
	beta := formula("project-tool")
	if err := os.WriteFile(project, []byte("brew 'project-tool'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.snapshot.Packages = nil
	r, err := e.Preview(ctx, Request{Kind: "project", File: project})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Plan.Install) != 1 || r.Plan.Install[0].ID != beta {
		t.Fatalf("%+v", r.Plan.Install)
	}
}

func TestClearStoreRemovesAllInstalled(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "brew 'alpha'\n")
	a, b := formula("alpha"), formula("drift")
	f.snapshot.Packages = []model.Package{packageOf(a), packageOf(b)}
	confirmed := false
	r, err := e.Run(ctx, Request{Kind: "gc", Clear: true, Prune: true, Confirm: func(plan.Plan) error { confirmed = true; return nil }})
	if err != nil || !confirmed || len(r.Removed) != 2 || len(f.snapshot.Packages) != 0 {
		t.Fatalf("%+v calls=%v err=%v", r, f.calls, err)
	}
}

func TestStaleLeaseIsPrunedAutomatically(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	old := formula("go@1.26")
	f.snapshot.Packages = []model.Package{packageOf(old)}
	if _, err := e.Reserve(ctx, []model.ID{old}, 4242, "old-start"); err != nil {
		t.Fatal(err)
	}
	e.LeaseActive = func(context.Context, state.Lease) (bool, error) { return false, nil }
	fresh := formula("cowsay")
	r, err := e.Run(ctx, Request{Kind: "install", Add: []model.ID{fresh}})
	if err != nil || !has(f.snapshot, fresh) || len(r.Installed) != 1 {
		t.Fatalf("%+v %v calls=%v", r, err, f.calls)
	}
	d, err := e.ReadState(ctx)
	if err != nil || len(d.Leases) != 0 {
		t.Fatalf("stale lease retained: %+v %v", d.Leases, err)
	}
}

func TestActiveLeaseAllowsUnrelatedInstall(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "brew 'go'\n")
	goID, fresh := formula("go"), formula("cowsay")
	f.snapshot.Packages = []model.Package{packageOf(goID)}
	e.LeaseActive = func(context.Context, state.Lease) (bool, error) { return true, nil }
	e.Dependencies = func(context.Context, model.ID) ([]model.ID, bool, error) { return nil, true, nil }
	if _, err := e.Reserve(ctx, []model.ID{goID}, 100, "active-start"); err != nil {
		t.Fatal(err)
	}
	r, err := e.Run(ctx, Request{Kind: "install", Add: []model.ID{fresh}})
	if err != nil || !has(f.snapshot, fresh) || len(r.Installed) != 1 || !reflect.DeepEqual(f.calls, []string{"install cowsay"}) {
		t.Fatalf("%+v %v calls=%v", r, err, f.calls)
	}
	d, err := e.ReadState(ctx)
	if err != nil || len(d.Leases) != 1 {
		t.Fatalf("active lease lost: %+v %v", d.Leases, err)
	}
}

func TestActiveLeaseBlocksSourceBuild(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	goID, fresh := formula("go"), formula("cowsay")
	f.snapshot.Packages = []model.Package{packageOf(goID)}
	e.LeaseActive = func(context.Context, state.Lease) (bool, error) { return true, nil }
	e.Dependencies = func(context.Context, model.ID) ([]model.ID, bool, error) { return nil, true, nil }
	if _, err := e.Reserve(ctx, []model.ID{goID}, 100, "active-start"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(ctx, Request{Kind: "install", Add: []model.ID{fresh}, AllowSource: true}); err == nil || !strings.Contains(err.Error(), "source builds") {
		t.Fatalf("source build under another lease was accepted: %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("native calls: %v", f.calls)
	}
}

func TestActiveLeaseBlocksOverlappingPromotion(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	goID := formula("go")
	f.snapshot.Packages = []model.Package{packageOf(goID)}
	e.LeaseActive = func(context.Context, state.Lease) (bool, error) { return true, nil }
	if _, err := e.Reserve(ctx, []model.ID{goID}, 100, "active-start"); err != nil {
		t.Fatal(err)
	}
	_, err := e.Run(ctx, Request{Kind: "install", Add: []model.ID{goID}})
	if err == nil || !strings.Contains(err.Error(), "active execution lease") || !strings.Contains(err.Error(), "go") {
		t.Fatalf("expected lease conflict, got %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("native calls: %v", f.calls)
	}
}

func TestPreviewIgnoresStaleLease(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	goID := formula("go")
	f.snapshot.Packages = []model.Package{packageOf(goID)}
	if _, err := e.Reserve(ctx, []model.ID{goID}, 4242, "old-start"); err != nil {
		t.Fatal(err)
	}
	e.LeaseActive = func(context.Context, state.Lease) (bool, error) { return false, nil }
	r, err := e.Preview(ctx, Request{Kind: "status"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range r.Plan.Retained {
		if id.ID == goID && id.Reason == "protected" {
			t.Fatalf("stale lease protected package: %+v", r.Plan)
		}
	}
}

func TestActiveLeaseRetainsClearedStorePackages(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	leased, drift := formula("leased"), formula("drift")
	f.snapshot.Packages = []model.Package{packageOf(leased), packageOf(drift)}
	e.LeaseActive = func(context.Context, state.Lease) (bool, error) { return true, nil }
	if _, err := e.Reserve(ctx, []model.ID{leased}, 100, "active-start"); err != nil {
		t.Fatal(err)
	}
	confirmed := false
	r, err := e.Run(ctx, Request{Kind: "gc", Clear: true, Prune: true, Confirm: func(plan.Plan) error { confirmed = true; return nil }})
	if err != nil || !confirmed {
		t.Fatalf("%+v %v", r, err)
	}
	if !has(f.snapshot, leased) || has(f.snapshot, drift) {
		t.Fatalf("leased=%t drift=%t calls=%v", has(f.snapshot, leased), has(f.snapshot, drift), f.calls)
	}
}

func TestRetainedLeaseProtectsStoreClear(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	leased, drift := formula("leased"), formula("drift")
	f.snapshot.Packages = []model.Package{packageOf(leased), packageOf(drift)}
	token, err := e.Reserve(ctx, []model.ID{leased}, 4242, "old-start")
	if err != nil {
		t.Fatal(err)
	}
	if err = e.RetainLease(ctx, token); err != nil {
		t.Fatal(err)
	}
	e.LeaseActive = func(context.Context, state.Lease) (bool, error) { return false, nil }
	if _, err = e.Run(ctx, Request{Kind: "gc", Clear: true, Prune: true, Confirm: func(plan.Plan) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if !has(f.snapshot, leased) || has(f.snapshot, drift) {
		t.Fatalf("retained lease not protected: leased=%t drift=%t calls=%v", has(f.snapshot, leased), has(f.snapshot, drift), f.calls)
	}
	d, err := e.ReadState(ctx)
	if err != nil || len(d.Leases) != 1 || !d.Leases[0].Retained {
		t.Fatalf("retained lease not preserved: %+v %v", d.Leases, err)
	}
}

func TestClearIgnoresClaimsAndPins(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	pinned := formula("pinned")
	p := packageOf(pinned)
	pin := true
	p.Pinned = &pin
	f.snapshot.Packages = []model.Package{p}
	// Add a claim directly to state for the same package.
	if err := e.WithState(ctx, func(db *state.Store, s state.Scope) error {
		return db.Update(ctx, s, func(d *state.Data) error {
			d.Claims = []state.Claim{{ID: pinned, Expires: e.now().Add(time.Hour)}}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	r, err := e.Run(ctx, Request{Kind: "gc", Clear: true, Prune: true, Confirm: func(plan.Plan) error { return nil }})
	if err != nil || has(f.snapshot, pinned) || len(r.Removed) != 1 {
		t.Fatalf("%+v %v calls=%v", r, err, f.calls)
	}
}

func TestClearWorksWithMissingManifest(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	a := formula("cowsay")
	f.snapshot.Packages = []model.Package{packageOf(a)}
	if err := os.Remove(e.Config.Paths.Brewfile); err != nil {
		t.Fatal(err)
	}
	r, err := e.Run(ctx, Request{Kind: "gc", Clear: true, Prune: true, Confirm: func(plan.Plan) error { return nil }})
	if err != nil || len(r.Removed) != 1 || has(f.snapshot, a) {
		t.Fatalf("%+v %v calls=%v", r, err, f.calls)
	}
}

func TestClearPrunesClaimsAndPreservesReservations(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	a, b := formula("cowsay"), formula("other")
	f.snapshot.Packages = []model.Package{packageOf(a), packageOf(b)}
	// A live reservation for a package not installed yet must survive clear,
	// while claims for removed packages are cleaned up.
	token, err := e.Reserve(ctx, []model.ID{formula("future")}, 4242, "old-start")
	if err != nil {
		t.Fatal(err)
	}
	e.LeaseActive = func(context.Context, state.Lease) (bool, error) { return true, nil }
	if err := e.WithState(ctx, func(db *state.Store, s state.Scope) error {
		return db.Update(ctx, s, func(d *state.Data) error {
			d.Claims = []state.Claim{{ID: a, Expires: e.now().Add(time.Hour)}, {ID: b, Expires: e.now().Add(time.Hour)}}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(ctx, Request{Kind: "gc", Clear: true, Prune: true, Confirm: func(plan.Plan) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	d, err := e.ReadState(ctx)
	if err != nil || len(d.Leases) != 1 || d.Leases[0].Token != token || len(d.Claims) != 0 {
		t.Fatalf("protection state unexpected: %+v %v", d, err)
	}
	if has(f.snapshot, a) || has(f.snapshot, b) {
		t.Fatalf("store not cleared: %v", f.calls)
	}
}

func TestLeaseCheckErrorIsConservativelyActive(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	a := formula("go")
	f.snapshot.Packages = []model.Package{packageOf(a)}
	e.LeaseActive = func(context.Context, state.Lease) (bool, error) { return false, errors.New("ps unavailable") }
	if _, err := e.Reserve(ctx, []model.ID{a}, 100, "start"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(ctx, Request{Kind: "install", Add: []model.ID{a}}); err == nil || !strings.Contains(err.Error(), "active execution lease") {
		t.Fatalf("erroring lease check did not protect package: %v", err)
	}
	r, err := e.Preview(ctx, Request{Kind: "status"})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, action := range r.Plan.Retained {
		if action.ID == a && action.Reason == "protected" {
			found = true
		}
	}
	if !found {
		t.Fatalf("erroring lease check lost protection in preview: %+v", r.Plan)
	}
}

func TestActiveLeaseDefersOverlappingRemoval(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	a := formula("go")
	f.snapshot.Packages = []model.Package{packageOf(a)}
	e.LeaseActive = func(context.Context, state.Lease) (bool, error) { return true, nil }
	if _, err := e.Reserve(ctx, []model.ID{a}, 100, "active"); err != nil {
		t.Fatal(err)
	}
	r, err := e.Run(ctx, Request{Kind: "uninstall", Remove: []model.ID{a}})
	if err != nil {
		t.Fatalf("leased removal should be deferred, not fail: %v", err)
	}
	if len(f.calls) != 0 || !has(f.snapshot, a) || len(r.Removed) != 0 {
		t.Fatalf("calls=%v package=%t removed=%v", f.calls, has(f.snapshot, a), r.Removed)
	}
	found := false
	for _, action := range r.Plan.Retained {
		if action.ID == a && action.Reason == "protected" {
			found = true
		}
	}
	if !found {
		t.Fatalf("leased removal not reported as protected: %+v", r.Plan)
	}
}

func TestClearKeepsLiveReservationAcrossInstallAndExtend(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	future := formula("future")
	token, err := e.Reserve(ctx, []model.ID{future}, 4242, "old-start")
	if err != nil {
		t.Fatal(err)
	}
	e.LeaseActive = func(context.Context, state.Lease) (bool, error) { return true, nil }
	if _, err := e.Run(ctx, Request{Kind: "gc", Clear: true, Prune: true, Confirm: func(plan.Plan) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(ctx, Request{Kind: "install", Add: []model.ID{future}, OwnLease: token}); err != nil {
		t.Fatal(err)
	}
	if err := e.ExtendLease(ctx, token, f.snapshot); err != nil {
		t.Fatalf("reservation lease lost before extension: %v", err)
	}
	d, err := e.ReadState(ctx)
	if err != nil || len(d.Leases) != 1 || d.Leases[0].Token != token {
		t.Fatalf("lease state: %+v %v", d, err)
	}
}

func TestLegacyLeaseIsConservativelyProtected(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	a, drift := formula("legacy"), formula("drift")
	f.snapshot.Packages = []model.Package{packageOf(a), packageOf(drift)}
	if err := e.WithState(ctx, func(db *state.Store, s state.Scope) error {
		return db.Update(ctx, s, func(d *state.Data) error {
			d.Leases = []state.Lease{{Token: "legacy", IDs: []model.ID{a}, PID: 4242, ProcessStart: "old", Started: e.now()}}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	e.LeaseActive = func(context.Context, state.Lease) (bool, error) { return false, nil }
	if _, err := e.Run(ctx, Request{Kind: "gc", Clear: true, Prune: true, Confirm: func(plan.Plan) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if !has(f.snapshot, a) || has(f.snapshot, drift) {
		t.Fatalf("legacy lease not protected: legacy=%t drift=%t calls=%v", has(f.snapshot, a), has(f.snapshot, drift), f.calls)
	}
	d, err := e.ReadState(ctx)
	if err != nil || len(d.Leases) != 1 {
		t.Fatalf("legacy lease reaped: %+v %v", d, err)
	}
}

func TestDisposableStoreRejectsCasksAndServices(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		manifest string
		contains string
	}{
		{"cask 'alpha'\n", "casks are not supported"},
		{"brew 'alpha', start_service: true\n", "services are not supported"},
	} {
		e, _ := fixture(t, tc.manifest)
		e.IsolatedProjectStore = true
		e.Config.StoreSourceBrewExecutable = "/opt/homebrew/bin/brew"
		e.Config.Brew.Prefix = e.Config.Paths.Store
		e.Config.Brew.Executable = e.Config.Paths.Store + "/bin/brew"
		if _, err := e.Preview(ctx, Request{Kind: "status"}); err == nil || !strings.Contains(err.Error(), tc.contains) {
			t.Fatalf("manifest %q: %v", tc.manifest, err)
		}
	}
}

func TestConcurrentInstallBlocksUnknownDependencyMetadataUnderLease(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "brew 'dep'\n")
	dep, fresh := formula("dep"), formula("fresh")
	f.snapshot.Packages = []model.Package{packageOf(dep)}
	e.LeaseActive = func(context.Context, state.Lease) (bool, error) { return true, nil }
	if _, err := e.Reserve(ctx, []model.ID{dep}, 100, "active-start"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(ctx, Request{Kind: "install", Add: []model.ID{fresh}}); err == nil || !strings.Contains(err.Error(), "dependency set") {
		t.Fatalf("unknown dependency set was not conservatively blocked: %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("calls: %v", f.calls)
	}
	e.Dependencies = func(context.Context, model.ID) ([]model.ID, bool, error) { return []model.ID{dep}, true, nil }
	if _, err := e.Run(ctx, Request{Kind: "install", Add: []model.ID{fresh}}); err == nil || !strings.Contains(err.Error(), "active execution lease") {
		t.Fatalf("leased dependency upgrade was not blocked: %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("calls: %v", f.calls)
	}
}

func TestTemporaryEntriesCarryOptionsAndTaps(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	tapID := model.ID{Kind: model.Tap, Name: "owner/tools"}
	tool := model.ID{Kind: model.Formula, Name: "owner/tools/tool"}
	entries := []manifest.Entry{
		{ID: tapID, Options: map[string]any{"url": "https://example.org/owner/tools"}},
		{ID: tool, Options: map[string]any{"trusted": true, "link": false}},
	}
	r, err := e.Run(ctx, Request{Kind: "exec", Temporary: true, Add: []model.ID{tapID, tool}, TemporaryEntries: entries})
	if err != nil {
		t.Fatal(err)
	}
	if r.ManifestChanged || len(r.Installed) != 2 {
		t.Fatalf("result: %+v", r)
	}
	if len(f.calls) != 2 || f.calls[0] != "install owner/tools" || f.calls[1] != "install owner/tools/tool" {
		t.Fatalf("calls: %v", f.calls)
	}
	if got := f.options[tapID]; got.TapURL != "https://example.org/owner/tools" {
		t.Fatalf("tap options lost: %+v", got)
	}
	if got := f.options[tool]; !got.Trusted || !got.NoLink {
		t.Fatalf("formula options lost: %+v", got)
	}
	content, err := os.ReadFile(e.Config.Paths.Brewfile)
	if err != nil || string(content) != "" {
		t.Fatalf("system Brewfile modified: %q %v", content, err)
	}
}
