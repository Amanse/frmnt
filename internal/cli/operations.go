package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"frmnt/internal/backend/mutate"
	"frmnt/internal/config"
	"frmnt/internal/execenv"
	"frmnt/internal/extensions"
	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"frmnt/internal/plan"
	"frmnt/internal/progress"
	"frmnt/internal/reconcile"
	"frmnt/internal/shim"
	"frmnt/internal/state"
	"frmnt/internal/tui"
)

func (a App) dispatch(ctx context.Context, cfg config.Config, e reconcile.Engine, o options) int {
	if o.Ephemeral && o.Keep {
		return a.fail(errors.New("--ephemeral and --keep conflict"), 2)
	}
	if o.Projects && o.Command != "gc" && o.Command != "cleanup" && o.Command != "autoremove" {
		return a.fail(errors.New("--projects is only supported by gc"), 2)
	}
	if o.Projects {
		return a.gcProjects(ctx, cfg, o)
	}
	// Normalize project aliases that require the system registration scope
	// before routing to the dedicated store.
	if o.Project && o.Command == "bundle" && len(o.Args) > 0 {
		switch o.Args[0] {
		case "exec":
			o.Command = "run"
		case "sh":
			o.Command = "shell"
		case "cleanup":
			o.Command, o.Prune = "gc", true
		}
		if o.Command != "bundle" {
			o.Args = o.Args[1:]
		}
	}
	systemCfg := cfg
	if o.Project && o.Command != "project" {
		cwd, err := os.Getwd()
		if err != nil {
			return a.fail(err, 1)
		}
		if o.File != "" {
			cwd = o.File
		}
		p, err := e.Project(ctx, cwd)
		if err != nil {
			return a.fail(err, 1)
		}
		o.File = p.Path
		if o.Command == "gc" || o.Command == "cleanup" || o.Command == "autoremove" {
			return a.gcProjects(ctx, systemCfg, o)
		}
		if o.Command != "run" && o.Command != "shell" {
			pc, pe, separate, err := a.makeProjectEngine(cfg)
			if err != nil {
				return a.fail(err, 1)
			}
			if separate {
				cfg, e = pc, pe
			} else if projectMutation(o.Command) || a.interactiveSearch(o) {
				return a.fail(errors.New("project_store is ephemeral; project manifests are not installed into the system store. Use frmnt run/shell, or configure project_store: frmnt for the dedicated store"), 1)
			}
		}
	}
	if o.JSON && !o.Project && (o.Command == "gc" || o.Command == "cleanup" || o.Command == "autoremove") {
		return a.gcJSON(ctx, cfg, e, o)
	}
	req := reconcile.Request{Kind: o.Command, File: o.File, Prune: o.Prune, AdoptAll: o.AdoptAll, AllowSource: o.AllowSource}
	if o.Project && e.IsolatedProjectStore && (o.Command == "apply" || o.Command == "install") {
		req.Kind = "project"
	}
	switch o.Command {
	case "browse":
		return a.browse(ctx, cfg, e, o)
	case "bundle":
		return a.bundle(ctx, cfg, e, o)
	case "edit":
		return a.edit(ctx, e, o)
	case "pin", "unpin", "services":
		return a.nativeControl(ctx, cfg, e, o)
	case "init":
		if len(o.Args) > 0 {
			return a.fail(errors.New("init accepts no arguments"), 2)
		}
		st := newStyles(a.Out)
		if o.DryRun {
			fmt.Fprintln(a.Out, st.warning("Would initialize"), st.accent(cfg.Paths.Brewfile))
			return 0
		}
		if err := e.Init(ctx); err != nil {
			return a.fail(err, 1)
		}
		fmt.Fprintln(a.Out, st.success("Initialized"), st.accent(cfg.Paths.Brewfile))
		return 0
	case "status", "plan", "diff", "apply", "gc", "autoremove", "cleanup":
		if len(o.Args) > 0 {
			return a.fail(errors.New("unexpected package arguments"), 2)
		}
		if o.Command == "status" || o.Command == "plan" || o.Command == "diff" || o.DryRun {
			r, err := e.Preview(ctx, req)
			if err != nil {
				if o.Command == "status" && errors.Is(err, os.ErrNotExist) {
					s, se := e.Observe(ctx)
					if se != nil {
						return a.fail(se, 1)
					}
					return a.status(ctx, cfg, e, o, s, nil, true)
				}
				return a.fail(err, 1)
			}
			if o.Command == "status" {
				return a.status(ctx, cfg, e, o, r.Snapshot, &r.Plan, false)
			}
			code := a.renderResult(o, cfg, r)
			if code == 0 && o.DryRun && (o.Command == "gc" || o.Command == "cleanup" || o.Command == "autoremove") {
				return a.gcStore(ctx, cfg, o)
			}
			return code
		}
		if o.Command == "cleanup" {
			o.Cache = true
			req.Kind = "gc"
		}
		if o.Select {
			selection, err := a.selectDrift(ctx, cfg, e, req)
			if err != nil {
				return a.fail(err, 1)
			}
			if selection.Cancelled {
				return 0
			}
			req.Add = selection.Adopt
			req.Remove = selection.Remove
			req.Prune = false
			req.Confirm = nil
		}
	case "install", "uninstall", "remove", "rm", "tap", "untap", "zap":
		if (o.Command == "install" || o.Command == "uninstall" || o.Command == "remove" || o.Command == "rm") &&
			len(o.Args) == 0 && o.Formulae == "" && isTTY(a.In) && isTTY(a.Out) {
			return a.browse(ctx, cfg, e, o)
		}
		add := o.Command == "install" || o.Command == "tap"
		if add {
			req.Kind = "install"
		} else {
			req.Kind = "uninstall"
		}
		if o.Command == "tap" || o.Command == "untap" {
			o.Kind = model.Tap
		}
		if o.Command == "zap" {
			o.Kind = model.Cask
			req.Zap = true
		}
		ids, err := a.packageIDs(ctx, e, o, !add)
		if err != nil {
			return a.fail(err, 2)
		}
		if add {
			req.Add = ids
		} else {
			req.Remove = ids
		}
		if o.DryRun {
			r, err := e.Preview(ctx, req)
			if err != nil {
				return a.fail(err, 1)
			}
			return a.renderResult(o, cfg, r)
		}
	case "list", "info", "search":
		return a.query(ctx, cfg, e, o)
	case "shim":
		return a.shim(cfg, o)
	case "project":
		return a.project(ctx, e, o)
	case "exec", "x", "run", "shell":
		return a.execute(ctx, cfg, e, o)
	case "upgrade", "update":
		return a.upgrade(ctx, cfg, e, o)
	case "history":
		return a.history(ctx, e, o)
	case "restore":
		return a.restore(ctx, cfg, e, o)
	case "leases":
		return a.leases(ctx, systemCfg, o)
	default:
		return a.fail(fmt.Errorf("unsupported command %q", o.Command), 2)
	}
	if req.Prune || req.Zap {
		req.Confirm = func(p plan.Plan) error {
			st := newStyles(a.Err)
			for _, v := range p.Remove {
				fmt.Fprintf(a.Err, "%s %s %s %s\n", st.danger("Remove"), st.kind(v.ID.Kind), st.bold(v.ID.Name), st.dim("("+v.Reason+")"))
			}
			prompt := "Proceed with these removals?"
			if req.Zap {
				prompt = "Zap permanently deletes application data. Proceed?"
			}
			if o.Yes || a.confirm(prompt) {
				return nil
			}
			return errors.New("drift removal declined")
		}
	}
	runCtx, stopProgress := a.withProgress(ctx, o)
	r, err := e.Run(runCtx, req)
	stopProgress()
	a.renderResult(o, cfg, r)
	if err != nil {
		return a.fail(err, 1)
	}
	if o.Command == "gc" || o.Command == "cleanup" || o.Command == "autoremove" {
		if code := a.gcStore(ctx, cfg, o); code != 0 {
			return code
		}
	}
	if o.Cache {
		return a.cache(ctx, cfg, e, o)
	}
	if o.Command == "install" {
		a.cacheNotice(ctx, cfg, e, o)
	}
	return 0
}

type gcCacheJSON struct {
	Cleaned bool `json:"cleaned"`
}

type gcJSONReport struct {
	System *reconcile.Result `json:"system,omitempty"`
	Store  *reconcile.Result `json:"store,omitempty"`
	Cache  *gcCacheJSON      `json:"cache,omitempty"`
	Errors map[string]string `json:"errors,omitempty"`
}

func (r *gcJSONReport) addError(scope string, err error) {
	if r.Errors == nil {
		r.Errors = map[string]string{}
	}
	r.Errors[scope] = err.Error()
}

// gcJSON emits one strict JSON document for multi-scope GC and its aliases,
// with separate per-store plans/results and error state.
func (a App) gcJSON(ctx context.Context, cfg config.Config, e reconcile.Engine, o options) int {
	report := gcJSONReport{}
	req := reconcile.Request{Kind: o.Command, File: o.File, Prune: o.Prune, AdoptAll: o.AdoptAll, AllowSource: o.AllowSource}
	if !o.DryRun && o.Command == "cleanup" {
		o.Cache = true
		req.Kind = "gc"
	}
	if o.DryRun {
		r, err := e.Preview(ctx, req)
		if err != nil {
			report.addError("system", err)
		} else {
			report.System = &r
		}
		_, sr, separate, err := a.projectStorePreview(ctx, cfg, o)
		if err != nil {
			report.addError("store", err)
		} else if separate {
			report.Store = &sr
		}
	} else {
		if req.Prune {
			req.Confirm = func(p plan.Plan) error {
				st := newStyles(a.Err)
				for _, v := range p.Remove {
					fmt.Fprintf(a.Err, "%s %s %s %s\n", st.danger("Remove"), st.kind(v.ID.Kind), st.bold(v.ID.Name), st.dim("("+v.Reason+")"))
				}
				if o.Yes || a.confirm("Proceed with these removals?") {
					return nil
				}
				return errors.New("drift removal declined")
			}
		}
		runCtx, stopProgress := a.withProgress(ctx, o)
		r, err := e.Run(runCtx, req)
		stopProgress()
		if err != nil {
			report.addError("system", err)
		} else {
			report.System = &r
			_, sr, separate, storeErr := a.projectStoreRun(ctx, cfg, o)
			if storeErr != nil {
				report.addError("store", storeErr)
			} else if separate {
				report.Store = &sr
			}
			if storeErr == nil && o.Cache {
				if cacheErr := a.runCache(ctx, cfg, e, o); cacheErr != nil {
					report.addError("cache", cacheErr)
				} else {
					report.Cache = &gcCacheJSON{Cleaned: true}
				}
			}
		}
	}
	if code := a.writeJSON(report); code != 0 {
		return code
	}
	if len(report.Errors) > 0 {
		for _, scope := range []string{"system", "store", "cache"} {
			if msg := report.Errors[scope]; msg != "" {
				st := newStyles(a.Err)
				fmt.Fprintln(a.Err, st.danger("frmnt:"), st.danger(scope+": "+msg))
			}
		}
		return 1
	}
	return 0
}

func (a App) renderResult(o options, cfg config.Config, r reconcile.Result) int {
	if o.JSON {
		return a.writeJSON(r)
	}
	st := newStyles(a.Out)
	if r.Operation != "" {
		if len(r.Installed) > 0 {
			fmt.Fprintln(a.Out, st.success("✓ Installed "+plural(len(r.Installed), "package", "packages")))
			for _, id := range r.Installed {
				fmt.Fprintf(a.Out, "  %s %s %s\n", st.success("+"), st.kind(id.Kind), st.bold(id.Name))
			}
		}
		if len(r.Removed) > 0 {
			fmt.Fprintln(a.Out, st.success("✓ Removed "+plural(len(r.Removed), "package", "packages")))
			for _, id := range r.Removed {
				fmt.Fprintf(a.Out, "  %s %s %s\n", st.danger("-"), st.kind(id.Kind), st.bold(id.Name))
			}
		}
		if len(r.Installed) > 0 || len(r.Removed) > 0 {
			fmt.Fprintln(a.Out)
		}
		fmt.Fprintln(a.Out, st.dim("Operation "+r.Operation))
	}
	if len(r.RequestedRetained) > 0 {
		verb := "Kept"
		if o.DryRun || r.Operation == "" {
			verb = "Would keep"
		}
		fmt.Fprintln(a.Out, st.warning(verb+" "+plural(len(r.RequestedRetained), "requested package", "requested packages")+" installed"))
		for _, action := range r.RequestedRetained {
			fmt.Fprintf(a.Out, "  %s %s %s %s %s\n", st.warning("·"), st.kind(action.ID.Kind), st.bold(action.ID.Name), st.dim("—"), st.dim(action.Reason))
		}
		fmt.Fprintln(a.Out)
	}
	manifest := cfg.Paths.Brewfile
	if o.File != "" {
		manifest = o.File
	}
	store := ""
	if cfg.Paths.Store != "" && cfg.Brew.Prefix == cfg.Paths.Store {
		store = "frmnt"
	}
	return a.render(o, statusReport{Store: store, Backend: cfg.Backend, Manifest: manifest, Inventory: r.Snapshot, Plan: &r.Plan})
}
func (a App) writeJSON(v any) int {
	enc := json.NewEncoder(a.Out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return a.fail(err, 1)
	}
	return 0
}
func (a App) confirm(message string) bool {
	if !isTTY(a.In) {
		return false
	}
	st := newStyles(a.Err)
	fmt.Fprint(a.Err, st.bold(message), " [y/N] ")
	line, _ := bufio.NewReader(a.In).ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(line), "y") || strings.EqualFold(strings.TrimSpace(line), "yes")
}
func isTTY(r any) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	st, e := f.Stat()
	return e == nil && st.Mode()&os.ModeCharDevice != 0
}
func (a App) packageIDs(ctx context.Context, e reconcile.Engine, o options, installed bool) ([]model.ID, error) {
	if len(o.Args) == 0 {
		return nil, errors.New("specify at least one package name")
	}
	var out []model.ID
	var snapshot model.Snapshot
	var err error
	if installed {
		snapshot, err = e.Observe(ctx)
		if err != nil {
			return nil, err
		}
	}
	for _, n := range o.Args {
		k := o.Kind
		if k == "" {
			k = model.Formula
		}
		id, err := model.Canonical(model.ID{Kind: k, Name: n})
		if err != nil {
			return nil, err
		}
		if installed {
			var matches []model.ID
			for _, p := range snapshot.Packages {
				if o.Kind != "" && p.ID.Kind != o.Kind {
					continue
				}
				if o.Kind == "" && p.ID.Kind != model.Formula && p.ID.Kind != model.Cask {
					continue
				}
				candidate, ce := model.Canonical(model.ID{Kind: p.ID.Kind, Name: n})
				if ce != nil {
					continue
				}
				if p.ID == candidate || (!strings.Contains(candidate.Name, "/") && p.ID.Name[strings.LastIndex(p.ID.Name, "/")+1:] == candidate.Name) {
					matches = append(matches, p.ID)
				}
			}
			if len(matches) > 1 {
				return nil, fmt.Errorf("ambiguous package %q; use a qualified name and kind", n)
			}
			if len(matches) == 1 {
				id = matches[0]
			} else if id.Kind == model.Formula || id.Kind == model.Cask {
				resolved, resolveErr := a.resolveNativeID(ctx, e.Config, id)
				if resolveErr == nil {
					id = resolved
				}
			}
		}
		if !installed {
			id, err = a.resolveNativeID(ctx, e.Config, id)
			if err != nil {
				return nil, err
			}
		}
		if !containsID(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}
func containsID(ids []model.ID, id model.ID) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}
func (a App) selectDrift(ctx context.Context, cfg config.Config, e reconcile.Engine, req reconcile.Request) (tui.Selection, error) {
	if !isTTY(a.In) || !isTTY(a.Out) {
		return tui.Selection{}, errors.New("interactive drift selection requires a terminal; use --adopt-all or --prune --yes")
	}
	req.Prune = true
	r, err := e.Preview(ctx, req)
	if err != nil {
		return tui.Selection{}, err
	}
	canRemove := map[model.ID]bool{}
	for _, x := range r.Plan.Remove {
		canRemove[x.ID] = true
	}
	var choices []tui.Choice
	enabled := enabledKinds(cfg)
	for _, x := range r.Plan.Drift {
		choices = append(choices, tui.Choice{ID: x.ID, Reason: x.Reason, CanAdopt: enabled[x.ID.Kind], CanRemove: canRemove[x.ID]})
	}
	return tui.Select(ctx, choices, a.In, a.Out)
}
func (a App) nativeVersion(ctx context.Context, cfg config.Config) int {
	path, env := native(cfg)
	r, err := a.Runner.Run(ctx, model.Command{Executable: path, Args: []string{"--version"}, Env: env})
	if err != nil {
		return a.fail(err, 1)
	}
	_, _ = a.Out.Write(r.Stdout)
	return 0
}
func native(c config.Config) (string, map[string]string) {
	if c.Backend == model.Malt {
		return c.Malt.Executable, map[string]string{"MALT_PREFIX": c.Malt.Prefix, "MALT_BREW_PATH": c.Brew.Executable}
	}
	return c.Brew.Executable, map[string]string{"HOMEBREW_NO_AUTO_UPDATE": "1", "HOMEBREW_NO_ANALYTICS": "1"}
}
func (a App) query(ctx context.Context, cfg config.Config, e reconcile.Engine, o options) int {
	if o.Command == "search" {
		if a.interactiveSearch(o) {
			return a.browse(ctx, cfg, e, o)
		}
		if len(o.Args) != 1 || strings.HasPrefix(o.Args[0], "-") {
			return a.fail(errors.New("search requires one query, or run on a terminal without a query to open the package browser"), 2)
		}
		path, env := native(cfg)
		args := []string{"search", o.Args[0]}
		if o.Kind == model.Formula || o.Kind == model.Cask {
			args = append(args, "--"+string(o.Kind))
		}
		r, err := a.Runner.Run(ctx, model.Command{Executable: path, Args: args, Env: env})
		if err != nil {
			return a.fail(err, 1)
		}
		a.Out.Write(r.Stdout)
		return 0
	}
	s, err := e.Observe(ctx)
	if err != nil {
		return a.fail(err, 1)
	}
	var packages []model.Package
	for _, p := range s.Packages {
		if o.Kind != "" && p.ID.Kind != o.Kind {
			continue
		}
		if o.Command == "info" {
			if len(o.Args) != 1 {
				return a.fail(errors.New("info requires one installed package"), 2)
			}
			if p.ID.Name != o.Args[0] && p.ID.Name[strings.LastIndex(p.ID.Name, "/")+1:] != o.Args[0] {
				continue
			}
		}
		packages = append(packages, p)
	}
	if o.Command == "info" && len(packages) == 0 {
		return a.fail(errors.New("package not installed in selected backend"), 1)
	}
	if o.JSON {
		if packages == nil {
			packages = []model.Package{}
		}
		return a.writeJSON(packages)
	}
	st := newStyles(a.Out)
	if o.Command == "list" && len(packages) == 0 {
		other := a.otherSummary(ctx, cfg)
		if other.Verified && other.Installed > 0 {
			fmt.Fprintf(a.Err, "%s\n", newStyles(a.Err).warning(fmt.Sprintf("Selected %s store is empty; %s has %d installed entries. Run frmnt --backend %s adopt --dry-run to preview adoption.", cfg.Backend, other.Backend, other.Installed, other.Backend)))
		}
	}
	for _, p := range packages {
		line := st.bold(p.ID.Name)
		if len(p.Versions) > 0 {
			line += " " + st.dim(strings.Join(p.Versions, " "))
		}
		fmt.Fprintln(a.Out, line)
	}
	return 0
}
func (a App) checkCask(ctx context.Context, cfg config.Config, id model.ID) error {
	if cfg.Paths.Store != "" {
		entries, err := os.ReadDir(filepath.Join(cfg.Paths.Store, "Caskroom"))
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("frmnt store cask collision check: %w", err)
		}
		if len(entries) > 0 {
			return fmt.Errorf("cannot establish disjoint app artifacts for %s while the frmnt store contains legacy casks", id.Name)
		}
	}
	other := cfg
	other.Backend = model.Homebrew
	if cfg.Backend == model.Homebrew {
		other.Backend = model.Malt
	}
	path, _ := native(other)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		prefix := other.Malt.Prefix
		if other.Backend == model.Homebrew {
			prefix = other.Brew.Prefix
		}
		if entries, e := os.ReadDir(filepath.Join(prefix, "Caskroom")); errors.Is(e, os.ErrNotExist) || (e == nil && len(entries) == 0) {
			return nil
		}
		return errors.New("other backend cask inventory unavailable")
	}
	s, err := a.inventory(ctx, other)
	if err != nil {
		return fmt.Errorf("other backend cask collision check: %w", err)
	}
	if !s.Verified {
		return errors.New("other backend cask inventory not independently verified")
	}
	for _, p := range s.Packages {
		if p.ID.Kind == model.Cask {
			return fmt.Errorf("cannot establish disjoint app artifacts for %s while %s manages casks; manage casks in one backend", id.Name, other.Backend)
		}
	}
	return nil
}
func (a App) shim(cfg config.Config, o options) int {
	if len(o.Args) != 1 {
		return a.fail(errors.New("shim requires install, uninstall, or env"), 2)
	}
	dir := filepath.Join(cfg.Paths.Data, "shims")
	name := o.Name
	if name == "" {
		name = "brew"
	}
	exe, err := os.Executable()
	if err != nil {
		return a.fail(err, 1)
	}
	exe = managedSelfLauncher(context.Background(), cfg, exe)
	st := newStyles(a.Out)
	if o.DryRun {
		fmt.Fprintln(a.Out, st.warning("Would run shim"), st.accent(o.Args[0]), st.dim(filepath.Join(dir, name)))
		return 0
	}
	switch o.Args[0] {
	case "install":
		if err := shim.PrepareDirectory(dir); err != nil {
			return a.fail(err, 1)
		}
		p, err := shim.Install(dir, name, exe, cfg.Backend)
		if err != nil {
			return a.fail(err, 1)
		}
		fmt.Fprintln(a.Out, st.success("✓ Installed owned shim"), st.accent(p))
		line, _ := shim.Env(dir)
		fmt.Fprintln(a.Out, line)
		fmt.Fprintln(a.Err, newStyles(a.Err).warning("Existing aliases and functions may take priority. Your shell configuration was not edited."))
	case "uninstall", "remove":
		if err := shim.Remove(dir, name, exe, cfg.Backend); err != nil {
			return a.fail(err, 1)
		}
		fmt.Fprintln(a.Out, st.success("✓ Removed owned shim"), st.dim(filepath.Join(dir, name)))
	case "env":
		line, err := shim.Env(dir)
		if err != nil {
			return a.fail(err, 1)
		}
		fmt.Fprintln(a.Out, line)
	default:
		return a.fail(errors.New("unknown shim operation"), 2)
	}
	return 0
}
func (a App) project(ctx context.Context, e reconcile.Engine, o options) int {
	if len(o.Args) == 0 {
		return a.fail(errors.New("project add PATH, list, or remove PATH"), 2)
	}
	st := newStyles(a.Out)
	switch o.Args[0] {
	case "list":
		d, err := e.ReadState(ctx)
		if err != nil {
			return a.fail(err, 1)
		}
		if o.JSON {
			return a.writeJSON(d.Projects)
		}
		if len(d.Projects) == 0 {
			fmt.Fprintln(a.Out, st.dim("No registered projects"))
		}
		for _, p := range d.Projects {
			fmt.Fprintln(a.Out, st.accent(p.Path))
		}
		return 0
	case "move":
		if len(o.Args) != 3 {
			return a.fail(errors.New("project move OLD NEW"), 2)
		}
		if o.DryRun {
			fmt.Fprintln(a.Out, st.warning("Would move project"), st.dim(o.Args[1]), st.dim("→"), st.accent(o.Args[2]))
			return 0
		}
		if err := e.MoveProject(ctx, o.Args[1], o.Args[2]); err != nil {
			return a.fail(err, 1)
		}
		fmt.Fprintln(a.Out, st.success("✓ Moved project"), st.accent(o.Args[2]))
		return 0
	case "add", "remove":
		if len(o.Args) != 2 {
			return a.fail(errors.New("project path required"), 2)
		}
		if o.DryRun {
			fmt.Fprintln(a.Out, st.warning("Would "+o.Args[0]), st.accent(o.Args[1]))
			return 0
		}
		if o.Args[0] == "add" {
			if err := e.RegisterProject(ctx, o.Args[1]); err != nil {
				return a.fail(err, 1)
			}
			fmt.Fprintln(a.Out, st.success("✓ Registered project"), st.accent(o.Args[1]))
			return 0
		}
		if err := e.RemoveProject(ctx, o.Args[1]); err != nil {
			return a.fail(err, 1)
		}
		fmt.Fprintln(a.Out, st.success("✓ Removed project"), st.accent(o.Args[1]))
		return 0
	}
	return a.fail(errors.New("unknown project command"), 2)
}
func (a App) history(ctx context.Context, e reconcile.Engine, o options) int {
	h, err := state.HistoryReadOnly(ctx, e.StatePath(), e.Scope())
	if err != nil {
		return a.fail(err, 1)
	}
	if o.JSON {
		return a.writeJSON(h)
	}
	st := newStyles(a.Out)
	if len(h) == 0 {
		fmt.Fprintln(a.Out, st.dim("No recorded operations"))
		return 0
	}
	for _, op := range h {
		fmt.Fprintf(a.Out, "%s  %s  %s  %s\n", st.dim(op.ID), st.dim(op.Started.Format(time.RFC3339)), st.accent(op.Kind), st.operationStatus(op.Status))
	}
	return 0
}

type leaseView struct {
	Scope   string        `json:"scope"`
	Backend model.Backend `json:"backend"`
	Prefix  string        `json:"prefix"`
	Status  string        `json:"status"`
	state.Lease
}

type leaseScope struct {
	label string
	cfg   config.Config
	scope state.Scope
}

func (a App) leases(ctx context.Context, base config.Config, o options) int {
	var scopes []leaseScope
	systemScope := reconcile.Engine{Config: base}.Scope()
	scopes = append(scopes, leaseScope{label: "system", cfg: base, scope: systemScope})
	if pc, separate, err := a.projectStoreConfig(base); err != nil {
		return a.fail(err, 1)
	} else if separate {
		projectScope := reconcile.Engine{Config: pc}.Scope()
		if projectScope != systemScope {
			label := "project store"
			if pc.StoreSourceBrewExecutable != "" || pc.ProjectStore == "" || pc.ProjectStore == "frmnt" {
				label = "frmnt store"
			}
			scopes = append(scopes, leaseScope{label: label, cfg: pc, scope: projectScope})
		}
	}
	type scopedLease struct {
		leaseScope
		lease state.Lease
	}
	var all []scopedLease
	for _, sc := range scopes {
		e := reconcile.Engine{Config: sc.cfg}
		d, err := state.LoadReadOnly(ctx, e.StatePath(), sc.scope)
		if err != nil {
			return a.fail(err, 1)
		}
		for _, l := range d.Leases {
			all = append(all, scopedLease{leaseScope: sc, lease: l})
		}
	}
	if len(o.Args) == 0 {
		if o.JSON {
			records := make([]leaseView, 0, len(all))
			for _, item := range all {
				status := "active"
				if item.lease.Retained {
					status = "retained"
				} else if active, checkErr := a.leaseActive(ctx, item.lease); checkErr != nil {
					status = "unknown"
				} else if !active {
					status = "stale"
				}
				records = append(records, leaseView{Scope: item.label, Backend: item.scope.Backend, Prefix: item.scope.Prefix, Status: status, Lease: item.lease})
			}
			return a.writeJSON(records)
		}
		st := newStyles(a.Out)
		if len(all) == 0 {
			fmt.Fprintln(a.Out, st.dim("No active execution leases"))
			return 0
		}
		for _, item := range all {
			l := item.lease
			ids := make([]string, len(l.IDs))
			for i, id := range l.IDs {
				ids[i] = string(id.Kind) + " " + id.Name
			}
			status := st.success("active")
			if l.Retained {
				status = st.warning("retained")
			} else if active, checkErr := a.leaseActive(ctx, l); checkErr != nil {
				status = st.warning("unknown")
			} else if !active {
				status = st.warning("stale")
			}
			fmt.Fprintf(a.Out, "%s  %s  %s  %s  %s\n", st.title(l.Token), status, st.dim(item.label), st.dim(fmt.Sprintf("pid=%d", l.PID)), st.bold(strings.Join(ids, ", ")))
		}
		return 0
	}
	if len(o.Args) != 2 || o.Args[0] != "release" || !o.Yes {
		return a.fail(errors.New("leases release TOKEN --yes requires you to verify the process is inactive"), 2)
	}
	var found *scopedLease
	for i := range all {
		if all[i].lease.Token == o.Args[1] {
			found = &all[i]
			break
		}
	}
	if found == nil {
		return a.fail(fmt.Errorf("lease not found: %s", o.Args[1]), 1)
	}
	st := newStyles(a.Out)
	if o.DryRun {
		fmt.Fprintln(a.Out, st.warning("Would release lease"), st.title(o.Args[1]), st.dim("("+found.label+")"))
		return 0
	}
	running, err := a.leaseProcessRunning(ctx, found.lease)
	if err != nil {
		return a.fail(fmt.Errorf("cannot verify lease owner: %w", err), 1)
	}
	if running {
		return a.fail(errors.New("lease owner is still running or process status is uncertain"), 1)
	}
	e := reconcile.Engine{Config: found.cfg}
	if err := e.Release(ctx, o.Args[1], nil); err != nil {
		return a.fail(err, 1)
	}
	fmt.Fprintln(a.Out, st.success("✓ Released lease"), st.title(o.Args[1]))
	return 0
}
func projectMutation(command string) bool {
	switch command {
	case "apply", "install", "uninstall", "remove", "rm", "tap", "untap", "zap", "gc", "cleanup", "autoremove", "upgrade", "update", "restore", "edit", "pin", "unpin", "services", "bundle", "browse":
		return true
	}
	return false
}

func (a App) gcProjects(ctx context.Context, cfg config.Config, o options) int {
	if o.Command == "cleanup" {
		o.Cache = true
	}
	preview := o
	preview.DryRun = true
	releasePlans, err := a.gcProjectReleases(ctx, cfg, preview)
	if err != nil {
		return a.fail(err, 1)
	}
	_, _, separate, err := a.makeProjectEngine(cfg)
	if err != nil {
		return a.fail(err, 1)
	}
	if !separate {
		if len(releasePlans) > 0 {
			results, err := a.gcProjectReleases(ctx, cfg, o)
			if err != nil {
				return a.fail(err, 1)
			}
			if o.JSON {
				return a.writeJSON(results)
			}
			a.renderProjectReleaseGC(results, o.DryRun)
			return 0
		}
		return a.fail(errors.New("project_store is ephemeral; project tools are removed after run/shell. Use frmnt gc to collect legacy managed packages in the system store"), 1)
	}
	if len(releasePlans) == 0 {
		return a.gcStore(ctx, cfg, o)
	}
	var nativeOutput bytes.Buffer
	native := a
	if o.JSON {
		native.Out = &nativeOutput
	}
	code := native.gcStore(ctx, cfg, o)
	if code != 0 {
		return code
	}
	results, err := a.gcProjectReleases(ctx, cfg, o)
	if err != nil {
		return a.fail(err, 1)
	}
	if o.JSON {
		report := map[string]any{"project_github": results}
		if json.Valid(nativeOutput.Bytes()) {
			report["native"] = json.RawMessage(nativeOutput.Bytes())
		}
		return a.writeJSON(report)
	}
	a.renderProjectReleaseGC(results, o.DryRun)
	return 0
}

func (a App) execute(ctx context.Context, cfg config.Config, e reconcile.Engine, o options) int {
	systemCfg, systemEngine := cfg, e
	if o.Command == "shell" && len(o.Args) == 0 {
		shell := os.Getenv("SHELL")
		if !filepath.IsAbs(shell) {
			shell = "/bin/zsh"
		}
		o.Args = []string{shell}
	}
	if len(o.Args) == 0 {
		return a.fail(errors.New("executable required"), 2)
	}
	command, args := o.Args[0], o.Args[1:]
	explicit := o.Formulae != ""
	var roots []model.ID
	var leaseRoots []model.ID
	req := reconcile.Request{Kind: "exec", Temporary: !o.Keep, AllowSource: o.AllowSource}
	ephemeralProject := false
	var beforeObserved model.Snapshot
	var projectReleases *plannedProjectReleases
	if o.Command == "run" || o.Command == "shell" {
		if o.Ephemeral || o.Keep || o.Formulae != "" {
			return a.fail(errors.New("project execution uses registered Brewfile roots; exec lifetime flags apply only to exec"), 2)
		}
		cwd, err := os.Getwd()
		if err != nil {
			return a.fail(err, 1)
		}
		if o.File != "" {
			cwd = o.File
		}
		p, err := systemEngine.Project(ctx, cwd)
		if err != nil {
			return a.fail(err, 1)
		}
		doc, err := manifest.Load(p.Path)
		if err != nil {
			return a.fail(err, 1)
		}
		projectReleases, err = a.planProjectExecutionReleases(ctx, systemCfg, o, p.Path)
		if err != nil {
			return a.fail(err, 1)
		}
		if len(doc.Entries) == 0 && projectReleases != nil && (len(projectReleases.Result.Desired) > 0 || projectReleases.Result.Pending || len(projectReleases.Result.Actions) > 0) {
			return a.runReleaseOnlyProject(ctx, systemCfg, o, projectReleases, command, args)
		}
		pc, pe, separate, err := a.makeProjectEngine(systemCfg)
		if err != nil {
			return a.fail(err, 1)
		}
		activeCfg, activeEngine := systemCfg, systemEngine
		if separate {
			activeCfg, activeEngine = pc, pe
		}
		snapshot, err := activeEngine.Observe(ctx)
		if err != nil {
			return a.fail(err, 1)
		}
		var projectEntries []manifest.Entry
		var installRoots []model.ID
		roots, projectEntries, installRoots, err = a.projectExecutionManifest(ctx, activeCfg, snapshot, doc)
		if err != nil {
			return a.fail(err, 1)
		}
		if len(roots) == 0 {
			return a.fail(errors.New("registered project contains no formula execution roots"), 2)
		}
		cfg, e = activeCfg, activeEngine
		explicit = true
		if separate {
			req.Kind = "project"
			req.File = p.Path
			req.Temporary = false
		} else {
			req.Kind = "exec"
			req.File = ""
			req.Temporary = true
			req.Add = installRoots
			req.TemporaryEntries = projectEntries
			req.AllowSource = o.AllowSource
			ephemeralProject = true
			beforeObserved = snapshot
			leaseRoots = installRoots
		}
	} else if explicit {
		if (o.Command == "exec" || o.Command == "x") && !o.Keep {
			pc, pe, separate, err := a.makeProjectEngine(systemCfg)
			if err != nil {
				return a.fail(err, 1)
			}
			if separate {
				cfg, e = pc, pe
			}
		}
		for _, name := range strings.Split(o.Formulae, ",") {
			id, err := model.Canonical(model.ID{Kind: model.Formula, Name: strings.TrimSpace(name)})
			if err != nil {
				return a.fail(err, 2)
			}
			id, err = a.resolveNativeID(ctx, cfg, id)
			if err != nil {
				return a.fail(err, 1)
			}
			if !containsID(roots, id) {
				roots = append(roots, id)
			}
		}
		req.Add = roots
	} else {
		if filepath.Base(command) != command || strings.HasPrefix(command, "-") {
			return a.fail(errors.New("script paths require --formulae"), 2)
		}
		if (o.Command == "exec" || o.Command == "x") && !o.Keep {
			pc, pe, separate, err := a.makeProjectEngine(systemCfg)
			if err != nil {
				return a.fail(err, 1)
			}
			if separate {
				cfg, e = pc, pe
			}
		}
		candidates, err := a.providerCandidates(ctx, cfg, e, command)
		if err != nil {
			return a.fail(err, 1)
		}
		if len(candidates) == 0 {
			return a.fail(fmt.Errorf("no providers for %s; use --formulae", command), 1)
		}
		id, err := a.chooseProvider(ctx, o, command, candidates)
		if err != nil {
			return a.fail(err, 1)
		}
		roots = []model.ID{id}
		req.Add = roots
	}
	if o.Keep {
		req.Kind = "install"
		req.Temporary = false
	}
	if o.DryRun {
		r, err := e.Preview(ctx, req)
		if err != nil {
			return a.fail(err, 1)
		}
		if projectReleases != nil {
			if o.JSON {
				return a.writeJSON(map[string]any{"native": r, "github": projectReleases.Result})
			}
			if code := a.renderResult(o, cfg, r); code != 0 {
				return code
			}
			a.renderReleaseResult(projectReleases.Result, true)
			return 0
		}
		return a.renderResult(o, cfg, r)
	}
	if projectReleases != nil {
		if _, err := e.Preview(ctx, req); err != nil {
			return a.fail(err, 1)
		}
		if err := a.authorizeProjectPlan(o, projectReleases); err != nil {
			return a.fail(err, 1)
		}
	}
	if err := e.Init(ctx); err != nil {
		return a.fail(err, 1)
	}
	start, err := a.Runner.Run(ctx, model.Command{Executable: "/bin/ps", Args: []string{"-p", fmt.Sprint(os.Getpid()), "-o", "lstart="}})
	if err != nil || strings.TrimSpace(string(start.Stdout)) == "" {
		return a.fail(errors.New("cannot establish execution process identity"), 1)
	}
	if len(leaseRoots) == 0 {
		leaseRoots = roots
	}
	lease, err := e.ReserveRetained(ctx, leaseRoots, os.Getpid(), strings.TrimSpace(string(start.Stdout)))
	if err != nil {
		return a.fail(err, 1)
	}
	req.OwnLease = lease
	release := func(cache []model.ID) {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := e.Release(c, lease, cache); err != nil {
			fmt.Fprintln(a.Err, newStyles(a.Err).warning("lease retained:"), err)
		}
	}
	runCtx, stopProgress := a.withProgress(ctx, o)
	r, err := e.Run(runCtx, req)
	stopProgress()
	if err != nil {
		release(nil)
		return a.fail(err, 1)
	}
	if err = e.ExtendLease(ctx, lease, r.Snapshot); err != nil {
		release(nil)
		return a.fail(err, 1)
	}
	projectSession, err := a.startProjectReleases(ctx, systemCfg, o, projectReleases)
	if err != nil {
		release(nil)
		return a.fail(err, 1)
	}
	executable, path, err := execenv.Resolve(r.Snapshot, roots, command, projectSession.path(os.Getenv("PATH")), explicit)
	if err != nil {
		a.finishProjectSession(projectSession, false)
		release(nil)
		return a.fail(err, 1)
	}
	if projectSession != nil {
		// Keep the release session first in PATH even when a native root
		// happens to export the same name. Explicit command paths are unchanged.
		path = projectSession.path(path)
		if candidate := projectSession.executable(command); candidate != "" {
			executable = candidate
		}
	}
	retain := func(message string) {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if markErr := e.RetainLease(c, lease); markErr != nil {
			fmt.Fprintln(a.Err, newStyles(a.Err).warning("could not mark lease retained:"), markErr)
		}
		fmt.Fprintln(a.Err, newStyles(a.Err).warning(message), lease)
	}
	code, uncertain, err := execenv.RunTracked(ctx, executable, path, args, a.In, a.Out, a.Err)
	a.finishProjectSession(projectSession, uncertain || err != nil || code >= 128)
	if err != nil {
		retain("execution lease retained:")
		return a.fail(err, 1)
	}
	if code >= 128 {
		retain("execution lease retained after signal:")
		return code
	}
	if uncertain {
		if isTTY(a.In) || isTTY(a.Out) || isTTY(a.Err) {
			retain("Interactive terminal execution; background descendants cannot be ruled out; lease retained:")
		} else {
			retain("Background execution could not be ruled out; lease retained:")
		}
		return code
	}
	var cache []model.ID
	if !ephemeralProject && !o.Ephemeral && !o.Keep && req.Temporary {
		cache = roots
	}
	release(cache)
	if ephemeralProject || o.Ephemeral {
		cleanup := roots
		if ephemeralProject {
			cleanup = addedPackageIDs(beforeObserved, r.Snapshot)
		}
		if len(cleanup) > 0 {
			cleanupCtx, stopCleanupProgress := a.withProgress(ctx, o)
			_, err := e.Run(cleanupCtx, reconcile.Request{Kind: "exec-gc", Remove: cleanup})
			stopCleanupProgress()
			if err != nil {
				fmt.Fprintln(a.Err, newStyles(a.Err).warning("temporary cleanup pending:"), err)
			}
		}
	}
	return code
}

func addedPackageIDs(before, after model.Snapshot) []model.ID {
	seen := map[model.ID]bool{}
	for _, p := range before.Packages {
		seen[p.ID] = true
	}
	var out []model.ID
	for _, p := range after.Packages {
		if !seen[p.ID] {
			out = append(out, p.ID)
		}
	}
	return out
}

type providerCandidate struct {
	ID        model.ID
	Installed bool
}

func (a App) providerCandidates(ctx context.Context, cfg config.Config, e reconcile.Engine, cmd string) ([]providerCandidate, error) {
	s, err := e.Observe(ctx)
	if err != nil {
		return nil, err
	}
	installedSet := map[model.ID]bool{}
	var installed []providerCandidate
	for _, p := range s.Packages {
		if p.ID.Kind != model.Formula {
			continue
		}
		installedSet[p.ID] = true
		if _, _, e := execenv.Resolve(s, []model.ID{p.ID}, cmd, "", false); e == nil {
			installed = append(installed, providerCandidate{ID: p.ID, Installed: true})
		}
	}
	if len(installed) == 1 {
		return installed, nil
	}
	if len(installed) > 1 {
		sort.Slice(installed, func(i, j int) bool { return installed[i].ID.Name < installed[j].ID.Name })
		return installed, nil
	}
	// Provider discovery uses Homebrew's shared metadata cache read-only. The
	// native `which-formula` helper invokes `brew update --auto-update` when
	// the cache is missing or stale, so never call it from a preview path.
	brewExecutable := cfg.Brew.Executable
	if cfg.StoreSourceBrewExecutable != "" {
		brewExecutable = cfg.StoreSourceBrewExecutable
	}
	r, err := a.Runner.Run(ctx, model.Command{Executable: brewExecutable, Args: []string{"--cache"}, Env: map[string]string{"HOMEBREW_NO_AUTO_UPDATE": "1", "HOMEBREW_NO_ANALYTICS": "1"}})
	if err != nil {
		return nil, fmt.Errorf("provider discovery unavailable; use --formulae: %w", err)
	}
	cacheRoot := strings.TrimSpace(string(r.Stdout))
	if !filepath.IsAbs(cacheRoot) {
		return nil, fmt.Errorf("provider discovery returned an invalid cache path; use --formulae")
	}
	metadata, err := os.ReadFile(filepath.Join(cacheRoot, "api", "internal", "executables.txt"))
	if err != nil {
		return nil, fmt.Errorf("provider metadata unavailable; use --formulae or refresh Homebrew metadata explicitly: %w", err)
	}
	var found []providerCandidate
	for _, line := range strings.Split(string(metadata), "\n") {
		entry := strings.TrimSpace(line)
		if entry == "" {
			continue
		}
		namePart, commandsText, ok := strings.Cut(entry, ":")
		if !ok {
			continue
		}
		namePart = strings.TrimSpace(namePart)
		if idx := strings.IndexByte(namePart, '('); idx >= 0 {
			namePart = namePart[:idx]
		}
		if namePart == "" {
			continue
		}
		matches := false
		for _, executable := range strings.Fields(commandsText) {
			if executable == cmd {
				matches = true
				break
			}
		}
		if !matches {
			continue
		}
		id, e := model.Canonical(model.ID{Kind: model.Formula, Name: namePart})
		if e != nil {
			return nil, fmt.Errorf("invalid provider metadata entry: %w", e)
		}
		duplicate := false
		for _, candidate := range found {
			if candidate.ID == id {
				duplicate = true
				break
			}
		}
		if !duplicate {
			found = append(found, providerCandidate{ID: id, Installed: installedSet[id]})
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].ID.Name < found[j].ID.Name })
	return found, nil
}

// chooseProvider resolves provider ambiguity like the Nix comma program: on a
// terminal it presents a fuzzy single-select picker; noninteractive callers
// receive the full candidate list and must pass --formulae explicitly.
func (a App) chooseProvider(ctx context.Context, o options, command string, candidates []providerCandidate) (model.ID, error) {
	if len(candidates) == 1 {
		return candidates[0].ID, nil
	}
	names := make([]string, len(candidates))
	choices := make([]tui.ProviderChoice, len(candidates))
	for i, c := range candidates {
		names[i] = c.ID.Name
		choices[i] = tui.ProviderChoice{ID: c.ID, Installed: c.Installed}
	}
	if !o.JSON && isTTY(a.In) && isTTY(a.Out) {
		sel, err := tui.SelectProvider(ctx, command, choices, a.In, a.Out)
		if err != nil {
			return model.ID{}, err
		}
		if sel.Cancelled {
			return model.ID{}, errors.New("provider selection cancelled")
		}
		return sel.ID, nil
	}
	return model.ID{}, fmt.Errorf("%d providers for %s (%s); use --formulae=<name> on a noninteractive terminal or run on a TTY to choose", len(candidates), command, strings.Join(names, ", "))
}
func (a App) upgrade(ctx context.Context, cfg config.Config, e reconcile.Engine, o options) int {
	st := newStyles(a.Out)
	adapter := mutate.Adapter{Config: cfg, Runner: a.Runner}
	if o.Command == "update" {
		if cfg.Paths.Store != "" && cfg.Brew.Prefix == cfg.Paths.Store {
			fmt.Fprintln(a.Out, st.dim("frmnt store shares source Homebrew metadata; nothing to update"))
			return 0
		}
		if o.DryRun {
			fmt.Fprintln(a.Out, st.warning("Would update metadata"))
			return 0
		}
		progressCtx, stopProgress := a.withProgress(ctx, o)
		ctx = progressCtx
		progress.Emit(ctx, progress.Event{Action: "Updating metadata"})
		err := e.WithState(ctx, func(_ *state.Store, _ state.Scope) error { return adapter.Update(ctx) })
		if err != nil {
			stopProgress()
			return a.fail(err, 1)
		}
		progress.Emit(ctx, progress.Event{Action: "Updating metadata", Done: true})
		stopProgress()
		a.cacheNotice(ctx, cfg, e, o)
		return 0
	}
	if o.File != "" {
		e.Config.Paths.Brewfile = o.File
	}
	ids, err := e.DesiredRoots(ctx)
	if err != nil {
		return a.fail(err, 1)
	}
	if len(o.Args) > 0 {
		requested, err := a.packageIDs(ctx, e, o, true)
		if err != nil {
			return a.fail(err, 2)
		}
		for _, r := range requested {
			if !containsID(ids, r) {
				return a.fail(fmt.Errorf("upgrade target not declared: %s", r.Name), 2)
			}
		}
		ids = requested
	}
	if o.DryRun {
		for _, id := range ids {
			if id.Kind != model.Tap {
				fmt.Fprintln(a.Out, st.warning("Would upgrade"), st.accent(id.Name))
			}
		}
		return 0
	}
	totalUpgrades := 0
	for _, id := range ids {
		if id.Kind != model.Tap {
			totalUpgrades++
		}
	}
	upgradeIndex := 0
	progressCtx, stopProgress := a.withProgress(ctx, o)
	ctx = progressCtx
	var upgraded []model.ID
	err = e.WithState(ctx, func(db *state.Store, s state.Scope) error {
		d, err := db.Load(ctx, s)
		if err != nil {
			return err
		}
		if len(d.Leases) > 0 {
			return errors.New("active execution leases prevent upgrades")
		}
		for _, id := range ids {
			if id.Kind == model.Tap {
				continue
			}
			current, err := e.DesiredRootsWithData(ctx, d)
			if err != nil {
				return err
			}
			if !containsID(current, id) {
				return fmt.Errorf("desired roots changed before upgrade: %s", id.Name)
			}
			snapshot, err := e.Observe(ctx)
			if err != nil {
				return err
			}
			if !snapshot.Verified {
				return errors.New("inventory not independently verified")
			}
			if executable, err := os.Executable(); err == nil {
				if owner, uncertain := nativeSelfOwner(snapshot, executable); uncertain || (owner != nil && *owner == id) {
					return errors.New("running frmnt's native package is protected; migrate to the signed self-managed installation before upgrading it")
				}
			}
			if id.Kind == model.Cask {
				if err = a.checkCask(ctx, cfg, id); err != nil {
					return err
				}
			}
			upgradeIndex++
			progress.Emit(ctx, progress.Event{Action: "Upgrading", ID: id, Index: upgradeIndex, Total: totalUpgrades})
			extra, err := extensions.Discover(cfg, a.Runner)
			if err != nil {
				return err
			}
			combined := extensions.Combined{Native: adapter, Extra: extra}
			if err = combined.Upgrade(ctx, id, o.AllowSource); err != nil {
				return err
			}
			snapshot, err = e.Observe(ctx)
			if err != nil || !snapshot.Verified {
				return errors.New("upgrade verification failed")
			}
			present := false
			for _, p := range snapshot.Packages {
				if p.ID == id {
					present = true
					break
				}
			}
			if !present {
				return fmt.Errorf("upgraded package absent: %s", id.Name)
			}
			action, err := e.DesiredServiceWithData(ctx, d, id)
			if err != nil {
				return err
			}
			if action != "" {
				if err = adapter.Service(ctx, id, action); err != nil {
					return err
				}
			}
			progress.Emit(ctx, progress.Event{Action: "Upgrading", ID: id, Index: upgradeIndex, Total: totalUpgrades, Done: true})
			upgraded = append(upgraded, id)
		}
		return nil
	})
	stopProgress()
	if err != nil {
		return a.fail(err, 1)
	}
	for _, id := range upgraded {
		fmt.Fprintln(a.Out, st.success("✓ Upgraded"), st.bold(id.Name))
	}
	a.cacheNotice(ctx, cfg, e, o)
	return 0
}
func (a App) runCache(ctx context.Context, cfg config.Config, e reconcile.Engine, o options) error {
	if !o.Yes && !a.confirm("Clean native cache and stale package versions?") {
		return errors.New("cache cleanup not confirmed")
	}
	progressCtx, stopProgress := a.withProgress(ctx, o)
	defer stopProgress()
	ctx = progressCtx
	progress.Emit(ctx, progress.Event{Action: "Cleaning cache"})
	err := e.WithState(ctx, func(db *state.Store, s state.Scope) error {
		d, err := db.Load(ctx, s)
		if err != nil {
			return err
		}
		if len(d.Leases) > 0 {
			return errors.New("active execution leases prevent cache cleanup")
		}
		snapshot, err := e.Observe(ctx)
		if err != nil {
			return err
		}
		if !snapshot.Verified {
			return errors.New("inventory not independently verified")
		}
		if executable, err := os.Executable(); err == nil {
			if owner, uncertain := nativeSelfOwner(snapshot, executable); owner != nil || uncertain {
				return errors.New("native cache cleanup could remove the running frmnt generation; use a separate verified installation")
			}
		}
		return (mutate.Adapter{Config: cfg, Runner: a.Runner}).CleanCache(ctx)
	})
	if err != nil {
		return err
	}
	progress.Emit(ctx, progress.Event{Action: "Cleaning cache", Done: true})
	return nil
}

func (a App) cache(ctx context.Context, cfg config.Config, e reconcile.Engine, o options) int {
	st := newStyles(a.Out)
	if o.DryRun {
		fmt.Fprintln(a.Out, st.warning("Would clean stale native cache and old versions"))
		return 0
	}
	if err := a.runCache(ctx, cfg, e, o); err != nil {
		return a.fail(err, 1)
	}
	fmt.Fprintln(a.Out, st.success("✓ Cleaned stale native cache and old versions"))
	return 0
}

func (a App) cacheNotice(ctx context.Context, cfg config.Config, e reconcile.Engine, o options) {
	path := filepath.Join(cfg.Malt.Prefix, "cache")
	if cfg.Backend == model.Homebrew {
		r, err := a.Runner.Run(ctx, model.Command{Executable: cfg.Brew.Executable, Args: []string{"--cache"}})
		if err != nil {
			return
		}
		path = strings.TrimSpace(string(r.Stdout))
	}
	if !filepath.IsAbs(path) {
		return
	}
	var total int64
	err := filepath.WalkDir(path, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			st, e := d.Info()
			if e != nil {
				return e
			}
			total += st.Size()
		}
		return nil
	})
	if err != nil {
		return
	}
	gib := float64(total) / (1 << 30)
	if gib >= float64(cfg.Cache.WarnGiB) {
		fmt.Fprintln(a.Err, newStyles(a.Err).warning(fmt.Sprintf("Package cache: %.1f GiB; consider frmnt gc --cache", gib)))
	}
	if gib >= float64(cfg.Cache.PromptGiB) && isTTY(a.In) && a.confirm("Clean cache now?") {
		o.Yes = true
		a.cache(ctx, cfg, e, o)
	}
}

func (a App) restore(ctx context.Context, cfg config.Config, e reconcile.Engine, o options) int {
	if len(o.Args) != 1 {
		return a.fail(errors.New("restore requires an operation ID"), 2)
	}
	var op state.Operation
	h, err := state.HistoryReadOnly(ctx, e.StatePath(), e.Scope())
	if err != nil {
		return a.fail(err, 1)
	}
	for _, x := range h {
		if x.ID == o.Args[0] {
			op = x
			break
		}
	}
	if op.ID == "" {
		return a.fail(errors.New("operation not found"), 1)
	}
	if op.ManifestPath == "" {
		return a.fail(errors.New("operation has no restorable manifest path"), 1)
	}
	req := reconcile.Request{Kind: "restore", File: op.ManifestPath, Replace: op.Before, ReplaceSet: true, AllowSource: o.AllowSource}
	r, err := e.Preview(ctx, req)
	if err != nil {
		return a.fail(err, 1)
	}
	a.renderResult(o, cfg, r)
	if o.DryRun {
		return 0
	}
	if !o.Yes && !a.confirm("Restore the previous Brewfile and reconcile its package membership?") {
		return a.fail(errors.New("restore declined"), 1)
	}
	runCtx, stopProgress := a.withProgress(ctx, o)
	r, err = e.Run(runCtx, req)
	stopProgress()
	a.renderResult(o, cfg, r)
	if err != nil {
		return a.fail(err, 1)
	}
	return 0
}

// Resolve official unqualified aliases through the native formula metadata
// interface before recording the canonical permanent identity. Qualified
// third-party entries are intentionally not resolved by a trust-granting command.
func (a App) resolveNativeID(ctx context.Context, cfg config.Config, id model.ID) (model.ID, error) {
	if id.Kind != model.Formula && id.Kind != model.Cask || strings.Contains(id.Name, "/") {
		return id, nil
	}
	brewExecutable := cfg.Brew.Executable
	if cfg.StoreSourceBrewExecutable != "" {
		brewExecutable = cfg.StoreSourceBrewExecutable
	}
	if _, err := os.Stat(brewExecutable); err != nil && (cfg.Backend == model.Malt || cfg.StoreSourceBrewExecutable != "") {
		return id, nil
	}
	r, err := a.Runner.Run(ctx, model.Command{Executable: brewExecutable, Args: []string{"info", "--json=v2", "--" + string(id.Kind), id.Name}, Env: map[string]string{"HOMEBREW_NO_AUTO_UPDATE": "1", "HOMEBREW_NO_ANALYTICS": "1", "HOMEBREW_NO_REQUIRE_TAP_TRUST": ""}})
	if err != nil {
		if cfg.Backend == model.Malt {
			return id, nil
		}
		return id, fmt.Errorf("cannot resolve %s: %w", id.Name, err)
	}
	var data struct {
		Formulae []struct {
			FullName string `json:"full_name"`
		} `json:"formulae"`
		Casks []struct {
			FullToken string `json:"full_token"`
		} `json:"casks"`
	}
	if err = json.Unmarshal(r.Stdout, &data); err != nil {
		return id, err
	}
	name := ""
	if id.Kind == model.Formula && len(data.Formulae) == 1 {
		name = data.Formulae[0].FullName
	}
	if id.Kind == model.Cask && len(data.Casks) == 1 {
		name = data.Casks[0].FullToken
	}
	if name == "" {
		return id, fmt.Errorf("ambiguous native identity for %s", id.Name)
	}
	return model.Canonical(model.ID{Kind: id.Kind, Name: name})
}

func (a App) bundle(ctx context.Context, cfg config.Config, e reconcile.Engine, o options) int {
	// Project registration and the target manifest were already resolved by
	// dispatch; recursive bundle aliases must not resolve the project again
	// in the derived dedicated-store scope.
	o.Project = false
	verb := "install"
	if len(o.Args) > 0 {
		verb = o.Args[0]
		o.Args = o.Args[1:]
	}
	switch verb {
	case "install", "upgrade":
		o.Command = "apply"
		return a.dispatch(ctx, cfg, e, o)
	case "add":
		o.Command = "install"
		return a.dispatch(ctx, cfg, e, o)
	case "remove":
		o.Command = "uninstall"
		return a.dispatch(ctx, cfg, e, o)
	case "cleanup":
		o.Command = "gc"
		o.Prune = true
		return a.dispatch(ctx, cfg, e, o)
	case "check":
		r, err := e.Preview(ctx, reconcile.Request{Kind: "apply", File: o.File})
		if err != nil {
			return a.fail(err, 1)
		}
		st := newStyles(a.Out)
		if len(r.Plan.Install) > 0 {
			for _, entry := range r.Plan.Install {
				fmt.Fprintln(a.Out, st.danger("Missing"), st.bold(entry.ID.Name))
			}
			return 1
		}
		fmt.Fprintln(a.Out, st.success("✓ Brewfile dependencies are present"))
		return 0
	case "list":
		p := o.File
		if p == "" {
			p = cfg.Paths.Brewfile
		}
		d, err := manifest.Load(p)
		if err != nil {
			return a.fail(err, 1)
		}
		st := newStyles(a.Out)
		for _, entry := range d.Entries {
			if o.Kind == "" || o.Kind == entry.ID.Kind {
				fmt.Fprintln(a.Out, st.bold(entry.ID.Name))
			}
		}
		return 0
	case "edit":
		o.Command = "edit"
		return a.editManifest(ctx, e, o)
	case "exec", "sh":
		if verb == "sh" {
			o.Command = "shell"
		} else {
			o.Command = "run"
		}
		return a.execute(ctx, cfg, e, o)
	default:
		return a.fail(fmt.Errorf("unsupported managed bundle operation %q", verb), 2)
	}
}
func (a App) edit(ctx context.Context, e reconcile.Engine, o options) int {
	if len(o.Args) != 0 {
		return a.fail(errors.New("edit --file and project edit accept no positional arguments"), 2)
	}
	return a.editManifest(ctx, e, o)
}

// editDirectory is independent of the native backend and can open a broken
// config for repair. A valid system Brewfile may be a dotfiles symlink; open
// the actual manifest directory so adjacent companion files remain accessible.
func (a App) editDirectory(ctx context.Context, o options) int {
	configOnly := len(o.Args) == 1 && o.Args[0] == "config"
	if len(o.Args) != 0 && !configOnly {
		return a.fail(errors.New("edit accepts only the optional config argument"), 2)
	}
	defaults, err := config.Defaults()
	if err != nil {
		return a.fail(err, 1)
	}
	configPath := defaults.Paths.Config
	if o.Config != "" {
		if !filepath.IsAbs(o.Config) {
			return a.fail(errors.New("config path must be absolute"), 2)
		}
		configPath = filepath.Clean(o.Config)
	}
	dir := filepath.Dir(configPath)
	if !configOnly {
		cfg, err := config.Load(o.Config)
		if err != nil {
			fmt.Fprintln(a.Err, "Configuration could not be loaded; opening its directory for repair:", err)
		} else {
			brewfile := cfg.Paths.Brewfile
			if resolved, err := filepath.EvalSymlinks(brewfile); err == nil {
				brewfile = resolved
			} else if !os.IsNotExist(err) {
				return a.fail(err, 1)
			}
			dir = filepath.Dir(brewfile)
		}
	}
	if o.DryRun {
		fmt.Fprintln(a.Out, newStyles(a.Out).warning("Would open"), newStyles(a.Out).accent(dir))
		return 0
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return a.fail(err, 1)
	}
	if err := a.openEditor(ctx, dir); err != nil {
		return a.fail(err, 1)
	}
	return 0
}

// openEditor opens path in $EDITOR (or $VISUAL). If no configured editor is
// available, the directory is handed to the operating system default opener.
func (a App) openEditor(ctx context.Context, path string) error {
	editor := strings.TrimSpace(os.Getenv("EDITOR"))
	if editor == "" {
		editor = strings.TrimSpace(os.Getenv("VISUAL"))
	}
	if editor != "" {
		parts := strings.Fields(editor)
		if len(parts) > 0 {
			if exe, err := exec.LookPath(parts[0]); err == nil {
				if !filepath.IsAbs(exe) {
					if exe, err = filepath.Abs(exe); err != nil {
						return err
					}
				}
				cmd := exec.CommandContext(ctx, exe, append(parts[1:], path)...)
				cmd.Stdin = a.In
				cmd.Stdout = a.Out
				cmd.Stderr = a.Err
				return cmd.Run()
			}
		}
	}
	return a.openWithOS(ctx, path)
}

func (a App) openWithOS(ctx context.Context, path string) error {
	var candidates [][]string
	switch runtime.GOOS {
	case "darwin":
		candidates = [][]string{{"open", path}, {"start", path}}
	case "windows":
		candidates = [][]string{{"cmd", "/c", "start", "", path}}
	default:
		candidates = [][]string{{"xdg-open", path}, {"start", path}}
	}
	errs := []error{fmt.Errorf("open %s with the OS opener", path)}
	for _, candidate := range candidates {
		exe, err := exec.LookPath(candidate[0])
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", candidate[0], err))
			continue
		}
		cmd := exec.CommandContext(ctx, exe, candidate[1:]...)
		cmd.Stdin = a.In
		cmd.Stdout = a.Out
		cmd.Stderr = a.Err
		if err = cmd.Run(); err == nil {
			return nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", candidate[0], err))
	}
	return errors.Join(errs...)
}

func (a App) editManifest(ctx context.Context, e reconcile.Engine, o options) int {
	path := o.File
	if path == "" {
		path = e.Config.Paths.Brewfile
	}
	if o.DryRun {
		fmt.Fprintln(a.Out, newStyles(a.Out).warning("Would edit"), newStyles(a.Out).accent(path))
		return 0
	}
	if path == e.Config.Paths.Brewfile {
		if err := e.Init(ctx); err != nil {
			return a.fail(err, 1)
		}
	}
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = "zed --wait"
	}
	parts := strings.Fields(editor)
	if len(parts) == 0 {
		return a.fail(errors.New("no editor configured"), 1)
	}
	exe, err := exec.LookPath(parts[0])
	if err != nil {
		return a.fail(err, 1)
	}
	if !filepath.IsAbs(exe) {
		exe, err = filepath.Abs(exe)
		if err != nil {
			return a.fail(err, 1)
		}
	}
	cmd := exec.CommandContext(ctx, exe, append(parts[1:], path)...)
	cmd.Stdin = a.In
	cmd.Stdout = a.Out
	cmd.Stderr = a.Err
	if err = cmd.Run(); err != nil {
		return a.fail(err, 1)
	}
	return 0
}
func (a App) nativeControl(ctx context.Context, cfg config.Config, e reconcile.Engine, o options) int {
	action := o.Command
	if action == "services" {
		if len(o.Args) < 2 {
			return a.fail(errors.New("services start|stop|restart FORMULA"), 2)
		}
		action = o.Args[0]
		o.Args = o.Args[1:]
		o.Kind = model.Formula
		if e.Config.StoreSourceBrewExecutable != "" {
			return a.fail(errors.New("services are not supported in the disposable frmnt store; manage services from the system store"), 1)
		}
	}
	ids, err := a.packageIDs(ctx, e, o, true)
	if err != nil {
		return a.fail(err, 2)
	}
	st := newStyles(a.Out)
	if o.DryRun {
		for _, id := range ids {
			fmt.Fprintln(a.Out, st.warning("Would "+action), st.accent(id.Name))
		}
		return 0
	}
	adapter := mutate.Adapter{Config: cfg, Runner: a.Runner}
	err = e.WithState(ctx, func(db *state.Store, s state.Scope) error {
		d, err := db.Load(ctx, s)
		if err != nil {
			return err
		}
		if len(d.Leases) > 0 {
			return errors.New("active execution leases prevent package controls")
		}
		snapshot, err := e.Observe(ctx)
		if err != nil {
			return err
		}
		if !snapshot.Verified {
			return errors.New("inventory unverified")
		}
		for _, id := range ids {
			switch action {
			case "pin", "unpin":
				err = adapter.Pin(ctx, id, action == "pin")
			case "start", "stop", "restart":
				err = adapter.Service(ctx, id, action)
			default:
				return errors.New("unsupported service action")
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return a.fail(err, 1)
	}
	for _, id := range ids {
		fmt.Fprintln(a.Out, st.success("✓ "+capitalize(action)), st.bold(id.Name))
	}
	return 0
}

func (a App) projectFormulaRoots(ctx context.Context, cfg config.Config, s model.Snapshot, doc manifest.Document) ([]model.ID, error) {
	roots, _, _, err := a.projectExecutionManifest(ctx, cfg, s, doc)
	return roots, err
}

func (a App) projectExecutionManifest(ctx context.Context, cfg config.Config, s model.Snapshot, doc manifest.Document) ([]model.ID, []manifest.Entry, []model.ID, error) {
	var roots []model.ID
	var entries []manifest.Entry
	var installRoots []model.ID
	for _, entry := range doc.Entries {
		switch entry.ID.Kind {
		case model.Formula:
			id := entry.ID
			present := false
			for _, p := range s.Packages {
				if p.ID == id {
					present = true
					break
				}
			}
			if !present {
				var err error
				id, err = a.resolveNativeID(ctx, cfg, id)
				if err != nil {
					return nil, nil, nil, err
				}
			}
			if !containsID(roots, id) {
				roots = append(roots, id)
			}
			if !containsID(installRoots, id) {
				installRoots = append(installRoots, id)
			}
			normalized := entry
			normalized.ID = id
			entries = append(entries, normalized)
		case model.Tap:
			if !containsID(installRoots, entry.ID) {
				installRoots = append(installRoots, entry.ID)
			}
			entries = append(entries, entry)
		}
	}
	return roots, entries, installRoots, nil
}
