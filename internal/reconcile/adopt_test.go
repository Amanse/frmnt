package reconcile

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"frmnt/internal/state"
)

func TestAdoptInPlacePreservesRootsAndClaims(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "# keep this comment\nbrew 'existing'\n")
	a, b, c, d := formula("alpha"), formula("dep"), formula("existing"), formula("orphan")
	cask := model.ID{Kind: model.Cask, Name: "example/tools/app"}
	tap := model.ID{Kind: model.Tap, Name: "example/tools"}
	yes, no := true, false
	f.snapshot.Packages = []model.Package{packageOf(a, b), packageOf(b), packageOf(c), packageOf(d), packageOf(cask), packageOf(tap)}
	for i := range f.snapshot.Packages {
		p := &f.snapshot.Packages[i]
		p.Requested = &no
		if p.ID == a || p.ID == cask {
			p.Requested = &yes
		}
	}
	preview, err := e.Adopt(ctx, true, map[model.ID]bool{cask: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Managed) != 6 || len(preview.Roots) != 5 || len(preview.Added) != 4 || contains(preview.Roots, b) {
		t.Fatalf("%+v", preview)
	}
	if _, err = os.Stat(e.StatePath()); !os.IsNotExist(err) {
		t.Fatalf("dry run created state: %v", err)
	}
	result, err := e.Adopt(ctx, false, map[model.ID]bool{cask: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 0 || !result.ManifestChanged || len(result.Managed) != 6 {
		t.Fatalf("%+v %v", result, f.calls)
	}
	bfile, err := os.ReadFile(e.Config.Paths.Brewfile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(bfile), "# keep this comment") || !strings.Contains(string(bfile), "cask 'example/tools/app', trusted: true") || strings.Contains(string(bfile), "brew 'dep'") {
		t.Fatal(string(bfile))
	}
	if _, err = manifest.Parse(bfile); err != nil {
		t.Fatal(err)
	}
	data, err := e.ReadState(ctx)
	if err != nil || len(data.Managed) != 6 {
		t.Fatalf("%+v %v", data, err)
	}
	repeat, err := e.Adopt(ctx, false, nil)
	if err != nil || repeat.ManifestChanged || len(repeat.Added) != 0 || len(f.calls) != 0 {
		t.Fatalf("%+v %v", repeat, err)
	}
}
func TestAdoptMissingManifestAndProtectedProject(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	a, b := formula("alpha"), formula("project-tool")
	f.snapshot.Packages = []model.Package{packageOf(a), packageOf(b)}
	project := filepath.Join(t.TempDir(), "Brewfile")
	os.WriteFile(project, []byte("brew 'project-tool'\n"), 0600)
	if err := e.RegisterProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.Config.Paths.Brewfile); err != nil {
		t.Fatal(err)
	}
	r, err := e.Adopt(ctx, false, nil)
	if err != nil || len(r.Roots) != 1 || r.Roots[0] != a || len(r.Protected) != 1 || r.Protected[0] != b || len(f.calls) != 0 {
		t.Fatalf("%+v %v", r, err)
	}
}
func TestAdoptRejectsUnverifiedInventory(t *testing.T) {
	e, f := fixture(t, "")
	f.snapshot.Verified = false
	f.snapshot.Packages = []model.Package{packageOf(formula("alpha"))}
	if _, err := e.Adopt(context.Background(), true, nil); err == nil {
		t.Fatal("unverified dry run accepted")
	}
	if _, err := e.Adopt(context.Background(), false, nil); err == nil {
		t.Fatal("unverified adoption accepted")
	}
	if len(f.calls) != 0 {
		t.Fatal(f.calls)
	}
}

func TestAdoptRevalidatesUnchangedManifestBytes(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "brew 'jq'\n")
	jq := formula("jq")
	f.snapshot.Packages = []model.Package{packageOf(jq)}
	base := e.Inventory
	count := 0
	e.Inventory = func(ctx context.Context) (model.Snapshot, error) {
		count++
		s, err := base(ctx)
		if count == 2 {
			// Same inode, new bytes removing the declaration during adoption.
			if err := os.WriteFile(e.Config.Paths.Brewfile, []byte("# changed\n"), 0600); err != nil {
				return s, err
			}
		}
		return s, err
	}
	if _, err := e.Adopt(ctx, false, nil); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("same-inode manifest edit accepted: %v", err)
	}
	d, err := e.ReadState(ctx)
	if err != nil || len(d.Managed) != 0 {
		t.Fatalf("ownership recorded after concurrent manifest edit: %+v %v", d, err)
	}
}

func TestAdoptPreviewFiltersStaleLeasesLikeExecution(t *testing.T) {
	ctx := context.Background()
	e, f := fixture(t, "")
	jq := formula("jq")
	f.snapshot.Packages = []model.Package{packageOf(jq)}
	if _, err := e.Reserve(ctx, []model.ID{jq}, 4242, "old-start"); err != nil {
		t.Fatal(err)
	}
	e.LeaseActive = func(context.Context, state.Lease) (bool, error) { return false, nil }
	preview, err := e.Adopt(ctx, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Protected) != 0 || len(preview.Managed) != 1 {
		t.Fatalf("preview retained stale lease: %+v", preview)
	}
	actual, err := e.Adopt(ctx, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(actual.Protected) != 0 || len(actual.Managed) != 1 {
		t.Fatalf("actual adoption mismatched preview: %+v", actual)
	}
}
