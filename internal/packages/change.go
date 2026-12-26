package packages

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"frmnt/internal/plan"
	"frmnt/internal/reconcile"
)

type ChangePlan struct {
	Target
	ID                 string                    `json:"plan_id,omitempty"`
	Action             string                    `json:"action"`
	Requested          []model.ID                `json:"requested"`
	DeclarationDiff    string                    `json:"brewfile_diff,omitempty"`
	Install            []plan.Action             `json:"install,omitempty"`
	Remove             []plan.Action             `json:"remove,omitempty"`
	Retain             []plan.Action             `json:"retain,omitempty"`
	Blocked            []plan.Action             `json:"blocked,omitempty"`
	RecipeVersions     []reconcile.RecipeVersion `json:"recipe_versions,omitempty"`
	NativeDependencies []model.ID                `json:"native_dependencies,omitempty"`
	Status             string                    `json:"status"`
}

type PreparedChange struct {
	Plan ChangePlan
	req  reconcile.Request
	seen reconcile.Change
}

type ChangeResult struct {
	OperationID     string        `json:"operation_id,omitempty"`
	Status          string        `json:"status"`
	ManifestChanged bool          `json:"manifest_changed"`
	Installed       []model.ID    `json:"installed,omitempty"`
	Removed         []model.ID    `json:"removed,omitempty"`
	Retained        []plan.Action `json:"retained,omitempty"`
	Unverified      []model.ID    `json:"unverified,omitempty"`
}

func (s Service) PrepareChange(ctx context.Context, kind string, packages []model.ID) (PreparedChange, error) {
	var p PreparedChange
	if len(packages) == 0 || len(packages) > 20 {
		return p, Fail("invalid_package", "Select between 1 and 20 typed packages.")
	}
	if kind != "install" && kind != "uninstall" {
		return p, Fail("invalid_change", "Select either add or remove.")
	}
	if err := s.Validate(ctx); err != nil {
		return p, err
	}
	if s.CheckNativeWrite != nil {
		if err := s.CheckNativeWrite(kind); err != nil {
			return p, err
		}
	}
	if s.Project && s.Engine.Config.StoreSourceBrewExecutable == "" {
		return p, Fail("store_unavailable", "Project package changes require the dedicated frmnt store.")
	}
	if store := s.StoreStatus(); store != "ready" && store != "available" {
		return p, Fail("store_unavailable", "Initialize or repair the package store with the frmnt CLI.")
	}
	doc, err := s.ReadManifest()
	if err != nil {
		return p, Fail("manifest_unavailable", "Use an initialized, supported Brewfile for package changes.")
	}
	if len(doc.Source) > 256<<10 {
		return p, Fail("manifest_too_large", "Use the frmnt CLI for a Brewfile larger than 256 KiB.")
	}
	snapshot, err := s.Engine.Observe(ctx)
	if err != nil || !snapshot.Verified {
		return p, Fail("inventory_unverified", "The selected store's inventory could not be independently verified.")
	}
	installed := make(map[model.ID]bool, len(snapshot.Packages))
	for _, entry := range snapshot.Packages {
		installed[entry.ID] = true
	}
	// Resolve the requested names through the same catalog as package info. For
	// an already-observed exact name, the installed inventory takes priority.
	resolve := func(id model.ID) (model.ID, error) {
		if installed[id] || strings.Contains(id.Name, "/") {
			return id, nil
		}
		return s.resolveReadID(ctx, id)
	}
	declared := map[model.ID]bool{}
	for _, e := range doc.Entries {
		if !s.Supported(e.ID.Kind) {
			continue
		}
		id, err := resolve(e.ID)
		if err != nil {
			return p, Fail("package_ambiguous", "A Brewfile declaration could not be resolved to a unique package.")
		}
		declared[id] = true
	}
	p.Plan = ChangePlan{Target: s.Target, Action: kind, Status: "no_change"}
	var selected []model.ID
	for _, id := range packages {
		if !model.IsCanonical(id) || !s.Supported(id.Kind) {
			return p, Fail("kind_unsupported", "Use a canonical formula or supported system cask.")
		}
		original := id
		if kind == "uninstall" && !installed[id] && !declared[id] {
			// Avoid querying the upstream catalog just to remove an absent name.
			// Resolve it only when it is explicitly written in this Brewfile.
			if !slices.ContainsFunc(doc.Entries, func(e manifest.Entry) bool { return e.ID == id }) {
				if !slices.Contains(p.Plan.Requested, id) {
					p.Plan.Requested = append(p.Plan.Requested, id)
				}
				continue
			}
		}
		id, err = resolve(id)
		if err != nil || !model.IsCanonical(id) || id.Kind != original.Kind {
			return p, Fail("package_ambiguous", "The package name could not be resolved to a unique package.")
		}
		if slices.Contains(p.Plan.Requested, id) {
			continue
		}
		p.Plan.Requested = append(p.Plan.Requested, id)
		switch {
		case kind == "uninstall" && !declared[id] && installed[id]:
			p.Plan.Blocked = append(p.Plan.Blocked, plan.Action{ID: id, Reason: "Package is installed outside this Brewfile."})
		case kind == "uninstall" && declared[id], kind == "install" && (!declared[id] || !installed[id]):
			selected = append(selected, id)
		}
	}
	if len(p.Plan.Blocked) > 0 {
		p.Plan.Status = "blocked"
		return p, nil
	}
	if len(selected) == 0 {
		return p, nil
	}
	req := reconcile.Request{
		Kind: kind, File: s.Manifest,
		Targeted: &reconcile.Targeted{ProjectRegistry: s.ProjectRegistry, RecipeVersion: s.recipeVersion},
	}
	if kind == "install" {
		req.Add = selected
	} else {
		req.Remove = selected
	}
	change, err := s.Engine.PreviewChange(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			return p, ctx.Err()
		}
		return p, Fail("plan_unavailable", "Could not verify inventory, dependency metadata, or the Brewfile for this change. Inspect the equivalent frmnt CLI dry run.")
	}
	if !bytes.Equal(doc.Source, change.Before.Source) {
		return p, Fail("plan_changed", "The Brewfile changed while computing the preview. Preview the request again.")
	}
	if err := s.Validate(ctx); err != nil {
		return p, err
	}
	diff := declarationDiff(change.Before, change.After)
	change.Snapshot.Packages = affectedPackages(change, change.Snapshot)
	change.Snapshot.Warnings = nil
	change.Before.Entries, change.After.Entries = nil, nil
	change.Plan.Retained, change.Plan.Drift = nil, nil
	p.seen = change
	p.req = req
	p.Plan.Status = "awaiting_approval"
	p.Plan.DeclarationDiff = diff
	p.Plan.Install, p.Plan.Remove, p.Plan.Blocked = change.Plan.Install, change.Plan.Remove, change.Plan.Blocked
	p.Plan.Retain = change.RequestedRetained
	p.Plan.NativeDependencies = change.Dependencies
	p.Plan.RecipeVersions = change.Versions
	if len(p.Plan.Blocked) > 0 {
		p.Plan.Status = "blocked"
	} else {
		var id [16]byte
		rand.Read(id[:])
		p.Plan.ID = hex.EncodeToString(id[:])
	}
	return p, nil
}

// Report only changing declarations. Unrelated lines and comments can contain
// project-specific configuration and do not belong in the approval prompt.
func declarationDiff(before, after manifest.Document) string {
	var text strings.Builder
	for _, set := range []struct {
		prefix      string
		left, right []manifest.Entry
	}{{"-", before.Entries, after.Entries}, {"+", after.Entries, before.Entries}} {
		other := map[model.ID]bool{}
		for _, e := range set.right {
			other[e.ID] = true
		}
		for _, e := range set.left {
			if other[e.ID] {
				continue
			}
			directive := string(e.ID.Kind)
			if e.ID.Kind == model.Formula {
				directive = "brew"
			}
			fmt.Fprintf(&text, "%s %s %q\n", set.prefix, directive, e.ID.Name)
		}
	}
	return text.String()
}

func (s Service) ApplyChange(ctx context.Context, p PreparedChange) (ChangeResult, error) {
	if p.Plan.ID == "" || p.req.Targeted == nil || p.Plan.Status != "awaiting_approval" {
		return ChangeResult{}, Fail("invalid_plan", "This preview cannot be applied.")
	}
	if err := s.Validate(ctx); err != nil {
		return ChangeResult{}, err
	}
	req := p.req
	req.Targeted = &reconcile.Targeted{
		ProjectRegistry: s.ProjectRegistry, OperationID: p.Plan.ID, RecipeVersion: s.recipeVersion,
		CheckTarget: func(ctx context.Context) error {
			if err := s.CheckTarget(ctx); err != nil {
				return err
			}
			if s.CheckNativeWrite != nil {
				if err := s.CheckNativeWrite(req.Kind); err != nil {
					return err
				}
			}
			if store := s.StoreStatus(); store != "ready" && store != "available" {
				return Fail("store_unavailable", "The reviewed package store is no longer ready.")
			}
			return nil
		},
		CheckPlan: func(current reconcile.Change) error {
			if !sameChange(p.seen, current) {
				return Fail("plan_changed", "The Brewfile or package effects changed. Preview and approve a fresh plan.")
			}
			return nil
		},
	}
	result, err := s.Engine.Run(ctx, req)
	if result.Operation == "" && err != nil {
		var fault *Fault
		if errors.As(err, &fault) {
			return ChangeResult{}, err
		}
		return ChangeResult{}, Fail("plan_changed", "The selected change could not be revalidated. Preview it again or inspect frmnt status.")
	}
	status := "complete"
	if err != nil {
		status = "partial_failure"
	}
	out := ChangeResult{OperationID: result.Operation, Status: status, ManifestChanged: result.ManifestChanged,
		Installed: result.Installed, Removed: result.Removed, Retained: result.RequestedRetained}
	if err != nil {
		for _, id := range append(slices.Clone(req.Add), req.Remove...) {
			if !slices.Contains(out.Installed, id) && !slices.Contains(out.Removed, id) &&
				!slices.ContainsFunc(out.Retained, func(a plan.Action) bool { return a.ID == id }) {
				out.Unverified = append(out.Unverified, id)
			}
		}
	}
	return out, nil
}

func sameChange(before, after reconcile.Change) bool {
	if before.ManifestPath != after.ManifestPath || !os.SameFile(before.ManifestInfo, after.ManifestInfo) || !os.SameFile(before.ParentInfo, after.ParentInfo) ||
		!bytes.Equal(before.Before.Source, after.Before.Source) || !bytes.Equal(before.After.Source, after.After.Source) ||
		!slices.Equal(before.Plan.Install, after.Plan.Install) || !slices.Equal(before.Plan.Remove, after.Plan.Remove) ||
		!slices.Equal(before.Plan.Blocked, after.Plan.Blocked) || !slices.Equal(before.RequestedRetained, after.RequestedRetained) ||
		!before.SameInstallEffects(after) || !slices.Equal(before.Dependencies, after.Dependencies) || !slices.Equal(before.Versions, after.Versions) {
		return false
	}
	b, _ := json.Marshal(affectedPackages(before, before.Snapshot))
	a, _ := json.Marshal(affectedPackages(after, after.Snapshot))
	return bytes.Equal(b, a)
}

func (s Service) recipeVersion(ctx context.Context, id model.ID) (string, error) {
	if s.CheckNativeWrite != nil {
		if err := s.CheckNativeWrite("install"); err != nil {
			return "", err
		}
	}
	d, err := s.Catalog.Describe(ctx, s.CatalogConfig, id, true)
	return d.Version, err
}

func affectedPackages(change reconcile.Change, snapshot model.Snapshot) []model.Package {
	relevant := map[model.ID]bool{}
	for _, actions := range [][]plan.Action{change.Plan.Install, change.Plan.Remove, change.RequestedRetained} {
		for _, a := range actions {
			relevant[a.ID] = true
		}
	}
	for _, dep := range change.Dependencies {
		relevant[dep] = true
	}
	var result []model.Package
	for _, p := range snapshot.Packages {
		if relevant[p.ID] {
			result = append(result, p)
		}
	}
	slices.SortFunc(result, func(a, b model.Package) int {
		if n := strings.Compare(string(a.ID.Kind), string(b.ID.Kind)); n != 0 {
			return n
		}
		return strings.Compare(a.ID.Name, b.ID.Name)
	})
	return result
}
