package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"frmnt/internal/config"
	"frmnt/internal/model"
	"frmnt/internal/plan"
	"frmnt/internal/reconcile"
)

type backendSummary struct {
	Backend   model.Backend      `json:"backend"`
	Prefix    string             `json:"prefix"`
	Installed int                `json:"installed"`
	ByKind    map[model.Kind]int `json:"by_kind,omitempty"`
	Verified  bool               `json:"verified"`
	Error     string             `json:"error,omitempty"`
}

func otherConfig(cfg config.Config) config.Config {
	if cfg.Backend == model.Malt {
		cfg.Backend = model.Homebrew
	} else {
		cfg.Backend = model.Malt
	}
	return cfg
}
func prefixFor(cfg config.Config) string {
	if cfg.Backend == model.Homebrew {
		return cfg.Brew.Prefix
	}
	return cfg.Malt.Prefix
}
func (a App) otherSummary(ctx context.Context, cfg config.Config) *backendSummary {
	other := otherConfig(cfg)
	r := &backendSummary{Backend: other.Backend, Prefix: prefixFor(other)}
	s, err := a.inventory(ctx, other)
	if err != nil {
		r.Error = err.Error()
		return r
	}
	r.Verified = s.Verified
	r.Prefix = s.Prefix
	r.Installed = len(s.Packages)
	r.ByKind = map[model.Kind]int{}
	for _, p := range s.Packages {
		r.ByKind[p.ID.Kind]++
	}
	return r
}
func (a App) status(ctx context.Context, cfg config.Config, e reconcile.Engine, o options, s model.Snapshot, p *plan.Plan, missing bool) int {
	d, err := e.ReadState(ctx)
	if err != nil {
		return a.fail(err, 1)
	}
	managed := 0
	for _, pkg := range s.Packages {
		if containsID(d.Managed, pkg.ID) {
			managed++
		}
	}
	path := cfg.Paths.Brewfile
	if o.File != "" {
		path = o.File
	}
	return a.render(o, statusReport{Backend: cfg.Backend, Manifest: path, ManifestMissing: missing, Inventory: s, Plan: p, Managed: &managed, OtherBackend: a.otherSummary(ctx, cfg)})
}

type adoptionReport struct {
	reconcile.Adoption
	DefaultBackendSaved bool `json:"default_backend_saved"`
	AutoSelected        bool `json:"auto_selected"`
}

func backendAbsent(cfg config.Config, backend model.Backend) bool {
	var prefix, executable string
	if backend == model.Homebrew {
		prefix, executable = cfg.Brew.Prefix, cfg.Brew.Executable
	} else {
		prefix, executable = cfg.Malt.Prefix, cfg.Malt.Executable
	}
	_, prefixErr := os.Lstat(prefix)
	_, exeErr := os.Lstat(executable)
	return errors.Is(prefixErr, os.ErrNotExist) && errors.Is(exeErr, os.ErrNotExist)
}

func (a App) adopt(ctx context.Context, cfg config.Config, o options) int {
	if len(o.Args) > 0 || o.File != "" || o.Project || o.Projects || o.Formulae != "" || o.Name != "" || o.Prune || o.Select || o.AdoptAll || o.Cache || o.Kind != "" || o.Ephemeral || o.Keep || o.AllowSource {
		return a.fail(fmt.Errorf("adopt accepts --backend, --config, --dry-run and --json; it imports the configured global Brewfile"), 2)
	}
	auto := false
	if o.Backend == "" {
		selected, err := a.inventory(ctx, cfg)
		if err != nil {
			if !backendAbsent(cfg, cfg.Backend) {
				return a.fail(err, 1)
			}
			other := otherConfig(cfg)
			candidate, otherErr := a.inventory(ctx, other)
			if otherErr != nil {
				if backendAbsent(cfg, other.Backend) {
					return a.fail(fmt.Errorf("selected %s backend is unavailable: %w", cfg.Backend, err), 1)
				}
				return a.fail(fmt.Errorf("selected %s backend is unavailable (%v); alternate %s could not be verified: %w", cfg.Backend, err, other.Backend, otherErr), 1)
			}
			if !candidate.Verified {
				return a.fail(fmt.Errorf("%s inventory is not independently verified", other.Backend), 1)
			}
			if len(candidate.Packages) == 0 {
				return a.fail(fmt.Errorf("selected %s backend is unavailable and %s has no installed packages: %w", cfg.Backend, other.Backend, err), 1)
			}
			cfg = other
			auto = true
		} else if selected.Verified && len(selected.Packages) == 0 {
			other := otherConfig(cfg)
			candidate, otherErr := a.inventory(ctx, other)
			if otherErr != nil {
				if !backendAbsent(cfg, other.Backend) {
					return a.fail(fmt.Errorf("alternate %s backend could not be verified: %w", other.Backend, otherErr), 1)
				}
			} else if !candidate.Verified {
				return a.fail(fmt.Errorf("%s inventory is not independently verified", other.Backend), 1)
			} else if len(candidate.Packages) > 0 {
				cfg = other
				auto = true
			}
		}
	}
	e, err := a.makeEngine(cfg)
	if err != nil {
		return a.fail(err, 1)
	}
	trusted, err := a.adoptionTrust(ctx, cfg)
	if err != nil {
		return a.fail(err, 1)
	}
	if !o.DryRun {
		if err = config.CheckBackendSave(cfg.Paths.Config, cfg.Backend); err != nil {
			return a.fail(fmt.Errorf("cannot record selected backend %s without leaving invalid configuration: %w", cfg.Backend, err), 1)
		}
	}
	result, err := e.Adopt(ctx, o.DryRun, trusted)
	if err != nil {
		return a.fail(err, 1)
	}
	report := adoptionReport{Adoption: result, AutoSelected: auto}
	if result.Installed > 0 && !o.DryRun {
		if err = config.SaveBackend(cfg.Paths.Config, cfg.Backend); err != nil {
			a.writeAdoption(o, report)
			return a.fail(fmt.Errorf("adoption was recorded, but saving the default backend failed: %w; use --backend %s", err, cfg.Backend), 1)
		}
		report.DefaultBackendSaved = true
	}
	return a.writeAdoption(o, report)
}
func (a App) writeAdoption(o options, r adoptionReport) int {
	if o.JSON {
		return a.writeJSON(r)
	}
	st := newStyles(a.Out)
	if r.AutoSelected {
		fmt.Fprintln(a.Out, st.warning("Selected the populated "+string(r.Backend)+" backend because the configured store is empty."))
	}
	fmt.Fprintf(a.Out, "  %s %s %s\n", st.bold(string(r.Backend)), st.dim("•"), st.accent(r.Prefix))
	fmt.Fprintf(a.Out, "  %s %s\n", st.bold("Brewfile"), st.accent(r.Manifest))
	if r.Installed == 0 {
		fmt.Fprintln(a.Out, st.warning("No installed packages in this backend to adopt. Use --backend to choose another store."))
		return 0
	}
	if o.DryRun {
		fmt.Fprintln(a.Out, st.warning("Would adopt"), st.bold(fmt.Sprint(len(r.Managed))), "installed entries", st.dim(fmt.Sprintf("(%d permanent declarations, %d new Brewfile lines; %d protected by other claims)", len(r.Roots), len(r.Added), len(r.Protected))))
	} else {
		fmt.Fprintln(a.Out, st.success("✓ Adopted"), st.bold(fmt.Sprint(len(r.Managed))), "installed entries", st.dim(fmt.Sprintf("(%d permanent declarations, %d new Brewfile lines; %d protected by other claims)", len(r.Roots), len(r.Added), len(r.Protected))))
	}
	for _, id := range r.Added {
		fmt.Fprintf(a.Out, "  %s %s %s\n", st.success("+"), st.kind(id.Kind), st.bold(id.Name))
	}
	if r.DefaultBackendSaved {
		fmt.Fprintf(a.Out, "%s %s%s\n", st.bold("Default backend:"), st.accent(string(r.Backend)), st.dim(". Existing packages were imported in place."))
	} else if o.DryRun {
		fmt.Fprintf(a.Out, "%s %s%s\n", st.warning("Would set"), st.accent(string(r.Backend)), st.dim(" as the default backend."))
	}
	return 0
}
func (a App) adoptionTrust(ctx context.Context, cfg config.Config) (map[model.ID]bool, error) {
	trusted := map[model.ID]bool{}
	if cfg.Backend != model.Homebrew {
		return trusted, nil
	}
	// This reads existing grants. Adoption never calls a trust mutation.
	for _, kind := range []model.Kind{model.Formula, model.Cask, model.Tap} {
		r, err := a.Runner.Run(ctx, model.Command{Executable: cfg.Brew.Executable, Args: []string{"trust", "--json=v1", "--" + string(kind)}, Env: map[string]string{"HOMEBREW_NO_AUTO_UPDATE": "1", "HOMEBREW_NO_ANALYTICS": "1"}})
		if err != nil {
			return nil, fmt.Errorf("read existing %s trust: %w", kind, err)
		}
		var names []string
		if err = json.Unmarshal(r.Stdout, &names); err != nil || names == nil {
			return nil, fmt.Errorf("invalid existing %s trust listing", kind)
		}
		for _, name := range names {
			id, err := model.Canonical(model.ID{Kind: kind, Name: name})
			if err != nil {
				return nil, err
			}
			if kind == model.Tap || strings.Contains(id.Name, "/") {
				trusted[id] = true
			}
		}
	}
	return trusted, nil
}
