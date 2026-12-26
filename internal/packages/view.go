package packages

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"frmnt/internal/config"
	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"frmnt/internal/plan"
	"frmnt/internal/reconcile"
	"frmnt/internal/state"
)

type Fault struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (f *Fault) Error() string { return f.Message }

func Fail(code, message string) error { return &Fault{Code: code, Message: message} }

type Target struct {
	Project    bool          `json:"project"`
	Manifest   string        `json:"manifest"`
	Backend    model.Backend `json:"backend,omitempty"`
	Prefix     string        `json:"prefix,omitempty"`
	Executable string        `json:"executable,omitempty"`
}

type Service struct {
	Target
	Catalog          Catalog
	CatalogConfig    config.Config
	Engine           reconcile.Engine
	Validate         func(context.Context) error
	CheckTarget      func(context.Context) error
	ProjectRegistry  *state.Scope
	ReadManifest     func() (manifest.Document, error)
	StoreStatus      func() string
	CheckNativeWrite func(kind string) error
}

type Package struct {
	ID                   model.ID `json:"id"`
	Declared             bool     `json:"declared"`
	Installed            *bool    `json:"installed,omitempty"`
	Versions             []string `json:"versions,omitempty"`
	DependenciesComplete *bool    `json:"dependencies_complete,omitempty"`
	Supported            bool     `json:"supported"`
	Reason               string   `json:"reason,omitempty"`
}

type Status struct {
	Target
	Store             string `json:"store"`
	ManifestPresent   bool   `json:"manifest_present"`
	Inventory         string `json:"inventory"`
	InventoryVerified bool   `json:"inventory_verified"`
	Declared          *int   `json:"declared,omitempty"`
	Installed         *int   `json:"installed,omitempty"`
	ClosureComplete   *bool  `json:"closure_complete,omitempty"`
}

type View struct {
	Status
	Packages []Package `json:"packages"`
}

type DetailView struct {
	Status
	Package           Package `json:"package"`
	Metadata          *Detail `json:"metadata,omitempty"`
	MetadataAvailable bool    `json:"metadata_available"`
	MetadataSource    string  `json:"metadata_source,omitempty"`
}

func (s Service) Supported(k model.Kind) bool {
	switch k {
	case model.Formula:
		return s.CatalogConfig.Manage.Formulae
	case model.Cask:
		return !s.Project && s.CatalogConfig.Manage.Casks
	default:
		return false
	}
}

func (s Service) Search(ctx context.Context, query string, kind model.Kind) ([]model.ID, error) {
	if err := s.Validate(ctx); err != nil {
		return nil, err
	}
	query = strings.TrimSpace(query)
	if query == "" || len(query) > 128 || strings.HasPrefix(query, "-") || strings.ContainsAny(query, "\x00\r\n\t") {
		return nil, Fail("invalid_query", "Enter a search query between 1 and 128 bytes without leading options or control characters.")
	}
	if kind != "" && !s.Supported(kind) {
		return nil, Fail("kind_unsupported", "That package kind has no catalog in this scope.")
	}
	ids, err := s.Catalog.Search(ctx, s.CatalogConfig, query, kind)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, Fail("catalog_unavailable", "The configured package catalog could not complete this search.")
	}
	if err := s.Validate(ctx); err != nil {
		return nil, err
	}
	return ids, nil
}

type observation struct {
	Status
	declared map[model.ID]bool
	visible  map[model.ID]model.Package
}

func (s Service) observe(ctx context.Context, inventory bool) (observation, error) {
	o := observation{
		Status:   Status{Target: s.Target, Inventory: "not_requested"},
		declared: map[model.ID]bool{}, visible: map[model.ID]model.Package{},
	}
	if err := s.Validate(ctx); err != nil {
		return o, err
	}
	o.Store = s.StoreStatus()
	doc, err := s.ReadManifest()
	switch {
	case err == nil:
		o.ManifestPresent = true
		for _, entry := range doc.Entries {
			o.declared[entry.ID] = true
		}
		n := len(o.declared)
		o.Declared = &n
	case errors.Is(err, os.ErrNotExist) && !s.Project:
		// A system can have an inventory before frmnt initializes a manifest.
	default:
		return o, Fail("manifest_unavailable", "The scoped Brewfile could not be read as a supported literal manifest.")
	}
	if !inventory {
		return o, s.Validate(ctx)
	}
	if o.Store != "available" && o.Store != "ready" {
		o.Inventory = "unavailable"
		return o, s.Validate(ctx)
	}
	snapshot, err := s.Engine.Observe(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return o, ctx.Err()
		}
		o.Inventory = "unavailable"
		return o, s.Validate(ctx)
	}
	o.Inventory = "observed"
	o.InventoryVerified = snapshot.Verified
	all := make(map[model.ID]model.Package, len(snapshot.Packages))
	for _, pkg := range snapshot.Packages {
		all[pkg.ID] = pkg
	}
	complete := snapshot.Verified
	for _, id := range slices.Collect(maps.Keys(o.declared)) {
		if !s.Supported(id.Kind) && id.Kind != model.Tap {
			continue
		}
		if _, ok := all[id]; !ok && s.Supported(id.Kind) && !strings.Contains(id.Name, "/") {
			canonical, err := s.resolveReadID(ctx, id)
			if err != nil {
				complete = false
			} else if model.IsCanonical(canonical) && canonical.Kind == id.Kind && canonical != id {
				o.declared[canonical] = true
				delete(o.declared, id)
				id = canonical
			}
		}
		if s.Project {
			if !includeClosure(id, all, o.visible) {
				complete = false
			}
		}
	}
	if s.Project {
		o.ClosureComplete = &complete
	} else {
		o.visible = all
	}
	n := len(o.visible)
	o.Installed = &n
	return o, s.Validate(ctx)
}

func (s Service) resolveReadID(ctx context.Context, id model.ID) (model.ID, error) {
	if s.CatalogConfig.Backend == model.Malt {
		detail, err := s.Catalog.Describe(ctx, s.CatalogConfig, id, false)
		if detail.ID != (model.ID{}) {
			return detail.ID, err
		}
		return id, err
	}
	if s.Engine.ResolveID != nil {
		return s.Engine.ResolveID(ctx, id)
	}
	return id, nil
}

// Follow only positive edges in the scoped store. An unrelated cached package
// never becomes visible merely because other dependency edges are unknown.
func includeClosure(id model.ID, all, visible map[model.ID]model.Package) bool {
	queue := []model.ID{id}
	complete := true
	for i := 0; i < len(queue); i++ {
		id := queue[i]
		if _, ok := visible[id]; ok {
			continue
		}
		pkg, ok := all[id]
		if !ok {
			if i > 0 {
				complete = false
			}
			continue
		}
		visible[id] = pkg
		complete = complete && pkg.DependenciesComplete
		queue = append(queue, pkg.Dependencies...)
	}
	return complete
}

func (o observation) row(id model.ID, supported bool) Package {
	row := Package{ID: id, Declared: o.declared[id], Supported: supported}
	if p, ok := o.visible[id]; ok {
		yes := true
		row.Installed = &yes
		row.DependenciesComplete = &p.DependenciesComplete
		row.Versions = p.Versions
	} else if o.InventoryVerified && (o.ClosureComplete == nil || row.Declared && *o.ClosureComplete) {
		no := false
		row.Installed = &no
	}
	return row
}

func (s Service) Status(ctx context.Context) (Status, error) {
	o, err := s.observe(ctx, true)
	return o.Status, err
}

func (s Service) List(ctx context.Context, view string, kind model.Kind) (View, error) {
	if view == "" {
		view = "installed"
		if s.Project {
			view = "declared"
		}
	}
	switch view {
	case "declared", "installed", "drift":
	default:
		return View{}, Fail("invalid_view", "Use declared, installed, or drift.")
	}
	o, err := s.observe(ctx, view != "declared")
	if err != nil {
		return View{}, err
	}
	v := View{Status: o.Status, Packages: []Package{}}
	if view != "declared" && o.Inventory == "unavailable" {
		return v, Fail("inventory_unavailable", "No persistent or readable inventory is available for this scope.")
	}
	add := func(id model.ID, reason string) {
		if kind == "" || id.Kind == kind {
			p := o.row(id, s.Supported(id.Kind))
			p.Reason = reason
			v.Packages = append(v.Packages, p)
		}
	}
	switch view {
	case "declared":
		for id := range o.declared {
			add(id, "")
		}
	case "installed":
		for id := range o.visible {
			add(id, "")
		}
	case "drift":
		if !o.ManifestPresent {
			return v, Fail("manifest_unavailable", "Initialize the system Brewfile before comparing drift.")
		}
		if !o.InventoryVerified {
			return v, Fail("inventory_unverified", "A verified scoped inventory is required to classify drift.")
		}
		if s.Project {
			if !*o.ClosureComplete {
				return v, Fail("inventory_unverified", "The project dependency closure is incomplete.")
			}
			for id := range o.declared {
				if _, ok := o.visible[id]; s.Supported(id.Kind) && !ok {
					add(id, "declared_but_missing")
				}
			}
		} else {
			r, err := s.Engine.Preview(ctx, reconcile.Request{Kind: "plan", File: s.Manifest})
			if err != nil || !r.Snapshot.Verified {
				return v, Fail("inventory_unverified", "The system reconciler could not verify drift.")
			}
			o.visible = make(map[model.ID]model.Package, len(r.Snapshot.Packages))
			for _, pkg := range r.Snapshot.Packages {
				o.visible[pkg.ID] = pkg
			}
			for _, group := range [][]plan.Action{r.Plan.Install, r.Plan.Drift, r.Plan.Remove, r.Plan.Blocked} {
				for _, action := range group {
					add(action.ID, action.Reason)
				}
			}
		}
	}
	return v, s.Validate(ctx)
}

func (s Service) Info(ctx context.Context, id model.ID) (DetailView, error) {
	if !model.IsCanonical(id) {
		return DetailView{}, Fail("invalid_package", "Use a canonical typed package name.")
	}
	if id.Kind == model.Cask && s.Project {
		return DetailView{}, Fail("kind_unsupported", "Project environments do not support casks.")
	}
	o, err := s.observe(ctx, true)
	if err != nil {
		return DetailView{}, err
	}
	v := DetailView{Status: o.Status, Package: o.row(id, s.Supported(id.Kind))}
	if !s.Supported(id.Kind) {
		if v.Package.Declared || v.Package.Installed != nil && *v.Package.Installed {
			return v, nil
		}
		return v, Fail("kind_unsupported", "That package kind is unavailable in this scope.")
	}
	d, err := s.Catalog.Describe(ctx, s.CatalogConfig, id, false)
	if errors.Is(err, ErrAmbiguous) {
		return v, Fail("package_ambiguous", "Use a tap-qualified package name.")
	}
	if ctx.Err() != nil {
		return v, ctx.Err()
	}
	if err == nil && d.ID != (model.ID{}) {
		v.Metadata = &d
		v.MetadataAvailable = true
		v.MetadataSource = s.CatalogSource()
		literal := v.Package.Declared
		v.Package = o.row(d.ID, true)
		v.Package.Declared = v.Package.Declared || literal
	}
	return v, s.Validate(ctx)
}

func (s Service) CatalogSource() string {
	if s.CatalogConfig.Backend == model.Malt && s.Catalog.Public != nil {
		return "homebrew_public_catalog"
	}
	return "homebrew"
}

type Operation struct {
	ID              string        `json:"id"`
	Kind            string        `json:"kind"`
	Status          string        `json:"status"`
	Started         time.Time     `json:"started"`
	ManifestChanged bool          `json:"manifest_changed"`
	Installed       []model.ID    `json:"installed,omitempty"`
	Removed         []model.ID    `json:"removed,omitempty"`
	Retained        []plan.Action `json:"retained,omitempty"`
	Unverified      []model.ID    `json:"unverified,omitempty"`
}

func (s Service) Operation(ctx context.Context, id string) (Operation, error) {
	if len(id) != 32 || strings.IndexFunc(id, func(r rune) bool {
		return !strings.ContainsRune("0123456789abcdef", r)
	}) >= 0 {
		return Operation{}, Fail("invalid_operation", "Use a frmnt operation ID.")
	}
	if err := s.Validate(ctx); err != nil {
		return Operation{}, err
	}
	if s.Project && s.Prefix == "" {
		return Operation{}, Fail("operation_not_found", "No matching operation in this scope.")
	}
	op, err := state.OperationReadOnly(ctx, s.Engine.StatePath(), s.Engine.Scope(), id)
	if err != nil {
		if ctx.Err() != nil {
			return Operation{}, ctx.Err()
		}
		return Operation{}, Fail("history_unavailable", "The scoped operation history could not be read.")
	}
	if op.ID == "" || op.ManifestPath != s.Manifest {
		return Operation{}, Fail("operation_not_found", "No matching operation in this scope.")
	}
	if err := s.Validate(ctx); err != nil {
		return Operation{}, err
	}
	outcome, err := reconcile.ReadOperationOutcome(op)
	if err != nil {
		return Operation{}, Fail("history_unavailable", "The operation result could not be read.")
	}
	return Operation{
		ID: op.ID, Kind: op.Kind, Status: op.Status, Started: op.Started,
		ManifestChanged: outcome.ManifestChanged, Installed: outcome.Installed, Removed: outcome.Removed, Retained: outcome.Retained, Unverified: outcome.Unverified,
	}, nil
}

func (s Service) Name() string {
	if s.Project {
		return "project"
	}
	return "system"
}

func (s Service) ToolPrefix() string { return fmt.Sprintf("frmnt_%s_", s.Name()) }
