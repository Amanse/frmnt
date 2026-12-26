package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"frmnt/internal/plan"
	"frmnt/internal/state"
)

// Targeted limits an external package change to the reviewed declarations and
// planned actions. ProjectRegistry identifies the registry in the same state DB.
type Targeted struct {
	ProjectRegistry *state.Scope
	OperationID     string
	CheckTarget     func(context.Context) error
	CheckPlan       func(Change) error
	RecipeVersion   func(context.Context, model.ID) (string, error)
}

type Change struct {
	Result
	Before, After  manifest.Document
	ManifestInfo   os.FileInfo
	ParentInfo     os.FileInfo
	ManifestPath   string
	Dependencies   []model.ID
	Versions       []RecipeVersion
	InstallEffects []installEffect
}

type RecipeVersion struct {
	ID      model.ID `json:"id"`
	Version string   `json:"version"`
}

type installEffect struct {
	ID           model.ID
	Version      string
	Dependencies []model.ID
}

func (e Engine) PreviewChange(ctx context.Context, req Request) (Change, error) {
	if req.Targeted == nil {
		return Change{}, errors.New("targeted change required")
	}
	read := func(scope state.Scope) (state.Data, error) {
		return state.LoadReadOnly(ctx, e.StatePath(), scope)
	}
	s, err := e.Observe(ctx)
	if err != nil {
		return Change{}, err
	}
	data, err := e.targetedProtection(ctx, req, s, read)
	if err != nil {
		return Change{}, err
	}
	before, after, _, _, p, err := e.prepare(ctx, s, data, req)
	if err != nil {
		return Change{}, err
	}
	return e.describeChange(ctx, req, s, p, before, after)
}

func (e Engine) targetedProtection(ctx context.Context, req Request, snapshot model.Snapshot, read func(state.Scope) (state.Data, error)) (state.Data, error) {
	d, err := read(e.Scope())
	if err != nil {
		return d, err
	}
	other, err := read(e.otherScope())
	if err != nil {
		return d, err
	}
	d.Leases = e.activeLeases(ctx, d.Leases)
	other.Leases = e.activeLeases(ctx, other.Leases)
	d = sharedProtection(d, other)
	if req.Targeted.ProjectRegistry == nil {
		return d, nil
	}
	registry, err := read(*req.Targeted.ProjectRegistry)
	if err != nil {
		return d, err
	}
	found := false
	for _, project := range registry.Projects {
		if project.Path == e.target(req) {
			found = true
			continue
		}
		if req.Kind != "uninstall" {
			continue
		}
		// The store is shared. Protect every other registered project's
		// current roots. Uncertain manifests block removal.
		doc, err := loadProtectionManifest(project.Path)
		if err != nil {
			return d, err
		}
		for _, id := range entryIDs(doc) {
			if id.Kind != model.Formula && id.Kind != model.Tap {
				continue
			}
			canonical, err := e.resolve(ctx, snapshot, id)
			if err != nil {
				return d, errors.New("another project's package identity could not be resolved")
			}
			d.Exempt = union(d.Exempt, []model.ID{canonical})
			if id.Kind == model.Formula && !has(snapshot, canonical) {
				if e.Dependencies == nil {
					return d, errors.New("another project's dependency metadata is unavailable")
				}
				deps, known, err := e.Dependencies(ctx, canonical)
				if err != nil || !known {
					return d, errors.New("another project's dependency metadata is unavailable")
				}
				d.Exempt = union(d.Exempt, deps)
			}
		}
	}
	if !found {
		return d, errors.New("project is no longer registered")
	}
	return d, nil
}

func loadProtectionManifest(path string) (manifest.Document, error) {
	base, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return manifest.Document{}, errors.New("another registered project's directory could not be resolved")
	}
	physical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return manifest.Document{}, errors.New("another registered project's Brewfile could not be resolved")
	}
	relative, err := filepath.Rel(base, physical)
	if err != nil || !filepath.IsLocal(relative) || relative == "." {
		return manifest.Document{}, errors.New("another registered project's Brewfile points outside its directory")
	}
	return manifest.Load(physical)
}

func (e Engine) describeChange(ctx context.Context, req Request, s model.Snapshot, p plan.Plan, before, after manifest.Document) (Change, error) {
	change := Change{
		Result: Result{Plan: p, Snapshot: s, RequestedRetained: requestedRetained(p, req.Remove)},
		Before: before, After: after,
	}
	path := e.target(req)
	info, err := os.Stat(path)
	if err != nil {
		return change, err
	}
	change.ManifestInfo = info
	change.ManifestPath, err = filepath.EvalSymlinks(path)
	if err != nil {
		return change, err
	}
	change.ParentInfo, err = os.Stat(filepath.Dir(change.ManifestPath))
	if err != nil {
		return change, err
	}
	if !s.Verified {
		return change, errors.New("inventory must be independently verified")
	}
	for _, a := range p.Install {
		effect, err := e.installEffect(ctx, req, a.ID)
		if err != nil {
			return change, err
		}
		change.InstallEffects = append(change.InstallEffects, effect)
		if effect.Version != "" {
			change.Versions = append(change.Versions, RecipeVersion{ID: a.ID, Version: effect.Version})
		}
		change.Dependencies = union(change.Dependencies, effect.Dependencies)
	}
	for _, a := range p.Remove {
		if a.ID.Kind == model.Cask {
			if e.CheckCask == nil {
				return change, errors.New("cross-backend cask collision check unavailable")
			}
			if err := e.CheckCask(ctx, a.ID); err != nil {
				return change, err
			}
		}
	}
	for _, doc := range []manifest.Document{before, after} {
		for _, entry := range doc.Entries {
			id, err := e.resolve(ctx, s, entry.ID)
			if err != nil {
				return change, err
			}
			if !slices.Contains(req.Add, id) && !slices.Contains(req.Remove, id) && !slices.ContainsFunc(p.Remove, func(a plan.Action) bool { return a.ID == id }) {
				continue
			}
			action, err := serviceAction(entry)
			if err != nil || action != "" || entry.Options["trusted"] != nil || entry.Options["args"] != nil {
				return change, fmt.Errorf("package %s has service, trust or custom installer options", entry.ID.Name)
			}
		}
	}
	return change, nil
}

func (e Engine) installEffect(ctx context.Context, req Request, id model.ID) (installEffect, error) {
	effect := installEffect{ID: id}
	if strings.Contains(id.Name, "/") {
		return effect, errors.New("targeted installation requires an official package")
	}
	if req.Targeted.RecipeVersion != nil {
		version, err := req.Targeted.RecipeVersion(ctx, id)
		if err != nil || version == "" {
			return effect, errors.New("the package recipe version is unavailable")
		}
		effect.Version = version
	}
	if id.Kind == model.Cask {
		if e.CheckCask == nil {
			return effect, errors.New("cross-backend cask collision check unavailable")
		}
		if err := e.CheckCask(ctx, id); err != nil {
			return effect, err
		}
	}
	if e.Dependencies == nil {
		return effect, errors.New("package dependency metadata is unavailable")
	}
	deps, known, err := e.Dependencies(ctx, id)
	if err != nil || !known {
		return effect, fmt.Errorf("package dependencies could not be verified for %s", id.Name)
	}
	for _, dep := range deps {
		if !model.IsCanonical(dep) || strings.Contains(dep.Name, "/") ||
			dep.Kind != model.Formula && dep.Kind != model.Cask || e.IsolatedProjectStore && dep.Kind == model.Cask {
			return effect, errors.New("package dependencies include an unsupported external source")
		}
		effect.Dependencies = union(effect.Dependencies, []model.ID{dep})
	}
	slices.SortFunc(effect.Dependencies, func(a, b model.ID) int {
		if n := strings.Compare(string(a.Kind), string(b.Kind)); n != 0 {
			return n
		}
		return strings.Compare(a.Name, b.Name)
	})
	return effect, nil
}

func (c Change) SameInstallEffects(other Change) bool {
	return reflect.DeepEqual(c.InstallEffects, other.InstallEffects)
}

func (c Change) matchesRemoval(current model.Snapshot, id model.ID) bool {
	before := slices.IndexFunc(c.Snapshot.Packages, func(p model.Package) bool { return p.ID == id })
	after := slices.IndexFunc(current.Packages, func(p model.Package) bool { return p.ID == id })
	return before >= 0 && after >= 0 && reflect.DeepEqual(c.Snapshot.Packages[before], current.Packages[after])
}

const outcomePrefix = "frmnt-reviewed-change-v1 "

// OperationOutcome is stored in the existing operation message field so a
// rolled-back binary can still read the version-one history schema.
type OperationOutcome struct {
	ManifestChanged bool          `json:"manifest_changed"`
	Installed       []model.ID    `json:"installed,omitempty"`
	Removed         []model.ID    `json:"removed,omitempty"`
	Retained        []plan.Action `json:"retained,omitempty"`
	Unverified      []model.ID    `json:"unverified,omitempty"`
	Diagnostic      string        `json:"diagnostic,omitempty"`
}

func ReadOperationOutcome(op state.Operation) (OperationOutcome, error) {
	var outcome OperationOutcome
	raw, ok := strings.CutPrefix(op.Message, outcomePrefix)
	if !ok {
		return outcome, nil
	}
	if err := json.Unmarshal([]byte(raw), &outcome); err != nil {
		return OperationOutcome{}, err
	}
	return outcome, nil
}

func recordChangeOutcome(op *state.Operation, result Result, req Request) {
	outcome := OperationOutcome{
		ManifestChanged: result.ManifestChanged, Installed: result.Installed, Removed: result.Removed,
		Retained: result.RequestedRetained,
	}
	if !strings.HasPrefix(op.Message, outcomePrefix) {
		outcome.Diagnostic = op.Message
	}
	if op.Status != "complete" {
		for _, id := range union(req.Add, req.Remove) {
			if !slices.Contains(outcome.Installed, id) && !slices.Contains(outcome.Removed, id) &&
				!slices.ContainsFunc(outcome.Retained, func(a plan.Action) bool { return a.ID == id }) {
				outcome.Unverified = append(outcome.Unverified, id)
			}
		}
	}
	payload, _ := json.Marshal(outcome)
	op.Message = outcomePrefix + string(payload)
}
