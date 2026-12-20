package reconcile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"frmnt/internal/state"
)

// Adoption describes an in-place import of verified installed software. It
// never invokes a native install, upgrade, uninstall, trust, or cleanup action.
type Adoption struct {
	Backend         model.Backend `json:"backend"`
	Prefix          string        `json:"prefix"`
	Manifest        string        `json:"manifest"`
	Roots           []model.ID    `json:"roots"`
	Added           []model.ID    `json:"added"`
	Managed         []model.ID    `json:"managed"`
	Protected       []model.ID    `json:"protected"`
	Installed       int           `json:"installed"`
	ManifestChanged bool          `json:"manifest_changed"`
	Operation       string        `json:"operation,omitempty"`
}

type manifestSnapshot struct {
	exists   bool
	source   []byte
	identity os.FileInfo
}

type adoptionDraft struct {
	report        Adoption
	before, after manifest.Document
	exists        bool
	identity      os.FileInfo
	inputs        map[string]manifestSnapshot
}

func (d adoptionDraft) revalidate() error {
	for path, snapshot := range d.inputs {
		if !snapshot.exists {
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("manifest appeared during adoption: %s", path)
			}
			continue
		}
		fi, err := os.Stat(path)
		if err != nil || snapshot.identity == nil || !os.SameFile(fi, snapshot.identity) {
			return fmt.Errorf("manifest identity changed during adoption: %s", path)
		}
		b, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(snapshot.source, b) {
			return fmt.Errorf("manifest changed during adoption: %s", path)
		}
	}
	return nil
}

// Adopt imports existing packages into the configured global manifest and
// ownership registry. verified receipt intent selects explicit roots; orphaned
// packages are also declared so adoption cannot make them newly disposable.
func (e Engine) Adopt(ctx context.Context, dryRun bool, trusted map[model.ID]bool) (result Adoption, err error) {
	scope := e.Scope()
	if dryRun {
		s, err := e.Observe(ctx)
		if err != nil {
			return result, err
		}
		d, err := state.LoadReadOnly(ctx, e.StatePath(), scope)
		if err != nil {
			return result, err
		}
		other, err := state.LoadReadOnly(ctx, e.StatePath(), e.otherScope())
		if err != nil {
			return result, err
		}
		d.Leases = e.activeLeases(ctx, d.Leases)
		other.Leases = e.activeLeases(ctx, other.Leases)
		d = sharedProtection(d, other)
		draft, err := e.adoptionDraft(ctx, s, d, trusted)
		return draft.report, err
	}
	lock, err := e.lock(ctx)
	if err != nil {
		return result, err
	}
	defer lock.Close()
	db, err := state.Open(e.StatePath())
	if err != nil {
		return result, err
	}
	defer db.Close()
	if err = e.pruneStaleLeases(ctx, db, scope); err != nil {
		return result, err
	}
	data, err := e.loadProtection(ctx, db, scope)
	if err != nil {
		return result, err
	}
	s, err := e.Observe(ctx)
	if err != nil {
		return result, err
	}
	draft, err := e.adoptionDraft(ctx, s, data, trusted)
	if err != nil {
		return draft.report, err
	}
	result = draft.report
	if result.Installed == 0 {
		return result, nil
	}
	op := state.Operation{ID: newID(), Kind: "adopt", Status: "planned", Before: draft.before.Source, After: draft.after.Source, ManifestPath: result.Manifest, Started: e.now()}
	result.Operation = op.ID
	if err = db.Record(ctx, scope, op); err != nil {
		return result, err
	}
	defer func() {
		if err != nil {
			op.Status = "failed"
			op.Message = err.Error()
		} else {
			op.Status = "complete"
			op.Message = ""
		}
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if recordErr := db.Record(c, scope, op); recordErr != nil {
			err = errors.Join(err, recordErr)
		}
	}()
	// Inventory must still describe the same installed packages, including intent
	// and dependencies, before publishing ownership and the Brewfile.
	current, err := e.Observe(ctx)
	if err != nil {
		return result, err
	}
	if !sameAdoptionInventory(s, current) {
		return result, errors.New("inventory changed during adoption; retry")
	}
	if err = draft.revalidate(); err != nil {
		return result, err
	}
	if err = os.MkdirAll(filepath.Dir(result.Manifest), 0700); err != nil {
		return result, err
	}
	previous := draft.before.Source
	if draft.exists && previous == nil {
		previous = []byte{}
	}
	if err = manifest.Write(result.Manifest, previous, draft.after.Source); err != nil {
		return result, err
	}
	result.ManifestChanged = !draft.exists || !bytes.Equal(draft.before.Source, draft.after.Source)
	op.Status = "manifest_committed"
	if err = db.Record(ctx, scope, op); err != nil {
		return result, err
	}
	if err = db.Update(ctx, scope, func(d *state.Data) error { d.Managed = union(d.Managed, result.Managed); return nil }); err != nil {
		return result, err
	}
	return result, nil
}

func (e Engine) adoptionDraft(ctx context.Context, s model.Snapshot, d state.Data, trusted map[model.ID]bool) (adoptionDraft, error) {
	r := Adoption{Backend: s.Backend, Prefix: s.Prefix, Manifest: e.Config.Paths.Brewfile, Roots: []model.ID{}, Added: []model.ID{}, Managed: []model.ID{}, Protected: []model.ID{}}
	draft := adoptionDraft{report: r, inputs: map[string]manifestSnapshot{}}
	if !s.Verified {
		return draft, errors.New("adoption requires independently verified installed inventory")
	}
	existing, exists, err := loadTarget(r.Manifest, true)
	if err != nil {
		return draft, err
	}
	draft.before = existing
	draft.after = existing
	draft.exists = exists
	if exists {
		draft.identity, err = os.Stat(r.Manifest)
		if err != nil {
			return draft, err
		}
		draft.inputs[r.Manifest] = manifestSnapshot{exists: true, source: append([]byte(nil), existing.Source...), identity: draft.identity}
	} else {
		draft.inputs[r.Manifest] = manifestSnapshot{exists: false}
	}
	enabled := e.enabled()
	var packages []model.Package
	for _, p := range s.Packages {
		if enabled[p.ID.Kind] {
			packages = append(packages, p)
		}
	}
	sort.Slice(packages, func(i, j int) bool { return adoptionLess(packages[i].ID, packages[j].ID) })
	draft.report.Installed = len(packages)
	if len(packages) == 0 {
		return draft, nil
	}
	// Preserve existing global declarations and their options. A registered
	// project or temporary execution may already own an installed package.
	var declared []model.ID
	for _, entry := range existing.Entries {
		id := entry.ID
		if !enabled[id.Kind] {
			continue
		}
		if n, e2 := e.resolve(ctx, s, id); e2 == nil {
			id = n
		}
		declared = union(declared, []model.ID{id})
	}
	protectedRoots := append([]model.ID(nil), d.Exempt...)
	for _, claim := range d.Claims {
		if claim.Expires.After(e.now()) {
			protectedRoots = append(protectedRoots, claim.ID)
		}
	}
	for _, lease := range d.Leases {
		protectedRoots = append(protectedRoots, lease.IDs...)
	}
	for _, project := range d.Projects {
		if project.Path == r.Manifest {
			continue
		}
		doc, err := manifest.Load(project.Path)
		if errors.Is(err, os.ErrNotExist) {
			draft.inputs[project.Path] = manifestSnapshot{exists: false}
			protectedRoots = append(protectedRoots, project.Roots...)
			continue
		}
		if err != nil {
			return draft, fmt.Errorf("project %s: %w", project.Path, err)
		}
		projectInfo, statErr := os.Stat(project.Path)
		if statErr != nil {
			return draft, statErr
		}
		draft.inputs[project.Path] = manifestSnapshot{exists: true, source: append([]byte(nil), doc.Source...), identity: projectInfo}
		for _, entry := range doc.Entries {
			id, err := e.resolve(ctx, s, entry.ID)
			if err != nil {
				return draft, err
			}
			protectedRoots = append(protectedRoots, id)
		}
	}
	protected := closure(s, protectedRoots)
	// Existing globally declared IDs remain roots even if also used by another
	// scope. Direct install intent is preserved even when a package is also a
	// dependency of another global root.
	roots := append([]model.ID(nil), declared...)
	for _, p := range packages {
		if contains(roots, p.ID) || contains(protected, p.ID) {
			continue
		}
		if p.ID.Kind != model.Formula || p.Requested == nil || *p.Requested || p.Pinned != nil && *p.Pinned {
			roots = append(roots, p.ID)
		}
	}
	covered := union(closure(s, roots), protected)
	// Adopt any remaining installed component conservatively. Prefer a root with
	// no incoming edge from another uncovered installed package, and use a
	// deterministic representative for a cycle.
	for {
		var remaining []model.ID
		for _, p := range packages {
			if !contains(covered, p.ID) {
				remaining = append(remaining, p.ID)
			}
		}
		if len(remaining) == 0 {
			break
		}
		chosen := remaining[0]
		for _, candidate := range remaining {
			incoming := false
			for _, p := range packages {
				if p.ID != candidate && contains(remaining, p.ID) && contains(p.Dependencies, candidate) {
					incoming = true
					break
				}
			}
			if !incoming {
				chosen = candidate
				break
			}
		}
		roots = append(roots, chosen)
		covered = union(covered, closure(s, []model.ID{chosen}))
		covered = union(covered, []model.ID{chosen})
	}
	sort.Slice(roots, func(i, j int) bool { return adoptionLess(roots[i], roots[j]) })
	next := existing
	for _, id := range roots {
		if contains(declared, id) || !has(s, id) {
			continue
		}
		var b []byte
		if trusted[id] {
			b, err = next.AddTrusted(id)
		} else {
			b, err = next.Add(id)
		}
		if err != nil {
			return draft, err
		}
		next, err = manifest.Parse(b)
		if err != nil {
			return draft, err
		}
		draft.report.Added = append(draft.report.Added, id)
	}
	draft.after = next
	for _, id := range roots {
		if has(s, id) {
			draft.report.Roots = append(draft.report.Roots, id)
		}
	}
	managed := closure(s, roots)
	for _, p := range packages {
		if contains(managed, p.ID) {
			draft.report.Managed = append(draft.report.Managed, p.ID)
		} else if contains(protected, p.ID) {
			draft.report.Protected = append(draft.report.Protected, p.ID)
		}
	}
	return draft, nil
}
func adoptionLess(a, b model.ID) bool {
	if a.Kind == b.Kind {
		return a.Name < b.Name
	}
	rank := func(k model.Kind) int {
		switch k {
		case model.Tap:
			return 0
		case model.Formula:
			return 1
		case model.Cask:
			return 2
		default:
			return 3
		}
	}
	if rank(a.Kind) != rank(b.Kind) {
		return rank(a.Kind) < rank(b.Kind)
	}
	return a.Kind < b.Kind
}
func sameAdoptionInventory(a, b model.Snapshot) bool {
	if !a.Verified || !b.Verified || a.Backend != b.Backend || a.Prefix != b.Prefix || len(a.Packages) != len(b.Packages) {
		return false
	}
	// Independent observations may order equivalent edges differently.
	fingerprint := func(s model.Snapshot) map[model.ID]model.Package {
		out := map[model.ID]model.Package{}
		for _, p := range s.Packages {
			p.Versions = append([]string(nil), p.Versions...)
			sort.Strings(p.Versions)
			p.Dependencies = append([]model.ID(nil), p.Dependencies...)
			sort.Slice(p.Dependencies, func(i, j int) bool { return adoptionLess(p.Dependencies[i], p.Dependencies[j]) })
			out[p.ID] = p
		}
		return out
	}
	am, bm := fingerprint(a), fingerprint(b)
	if len(am) != len(a.Packages) || len(bm) != len(b.Packages) {
		return false
	}
	for id, x := range am {
		y, ok := bm[id]
		if !ok || x.DependenciesComplete != y.DependenciesComplete || !sameBool(x.Requested, y.Requested) || !sameBool(x.Pinned, y.Pinned) || len(x.Versions) != len(y.Versions) || len(x.Dependencies) != len(y.Dependencies) {
			return false
		}
		for i, v := range x.Versions {
			if v != y.Versions[i] {
				return false
			}
		}
		for i, d := range x.Dependencies {
			if d != y.Dependencies[i] {
				return false
			}
		}
	}
	return true
}
func sameBool(a, b *bool) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
