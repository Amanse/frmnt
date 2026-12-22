package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"frmnt/internal/config"
	"frmnt/internal/model"
	"frmnt/internal/reconcile"
	"frmnt/internal/tui"
)

// interactiveSearch distinguishes the package browser alias from a read-only
// search query before project scoping decides whether mutation is allowed.
func (a App) interactiveSearch(o options) bool {
	return o.Command == "search" && len(o.Args) == 0 && !o.JSON && isTTY(a.In) && isTTY(a.Out)
}

// browse runs the interactive package browser. It only returns a selection to
// the caller; navigation and search never modify manifests or native state.
func (a App) browse(ctx context.Context, cfg config.Config, e reconcile.Engine, o options) int {
	if o.JSON {
		return a.fail(errors.New("package browser is interactive and does not support --json"), 2)
	}
	if o.Prune || o.Select || o.AdoptAll || o.Cache || o.Ephemeral || o.Keep || o.AllowSource || o.Name != "" || o.Formulae != "" {
		return a.fail(errors.New("browse accepts an optional query, --kind, --project, --file, --dry-run and --backend"), 2)
	}
	var initialQuery string
	switch o.Command {
	case "browse":
		if len(o.Args) > 1 {
			return a.fail(errors.New("browse accepts at most one search query"), 2)
		}
		if len(o.Args) == 1 {
			if strings.HasPrefix(o.Args[0], "-") {
				return a.fail(errors.New("browse query must not start with -"), 2)
			}
			initialQuery = o.Args[0]
		}
	case "search", "install", "uninstall", "remove", "rm":
		if len(o.Args) != 0 {
			return a.fail(errors.New("package browser accepts no positional package arguments"), 2)
		}
	}
	if !isTTY(a.In) || !isTTY(a.Out) {
		return a.fail(errors.New("package browser requires a terminal; use frmnt search QUERY or frmnt install/uninstall PACKAGE"), 2)
	}
	snapshot, err := e.Observe(ctx)
	if err != nil {
		return a.fail(err, 1)
	}
	title := "Browse packages"
	if o.Command == "uninstall" || o.Command == "remove" || o.Command == "rm" {
		title = "Uninstall packages"
	} else if o.Command == "install" {
		title = "Install packages"
	} else if o.Command == "search" {
		title = "Search packages"
	}
	opts := tui.PackageOptions{
		Title:     title,
		Backend:   cfg.Backend,
		Prefix:    snapshot.Prefix,
		Verified:  snapshot.Verified,
		Query:     initialQuery,
		Kind:      o.Kind,
		Installed: installedPackageChoices(cfg, snapshot),
		Search: func(searchCtx context.Context, query string, kind model.Kind) ([]tui.PackageChoice, error) {
			return a.searchPackages(searchCtx, cfg, query, kind)
		},
		Describe: func(describeCtx context.Context, id model.ID) (string, error) {
			return a.describePackage(describeCtx, cfg, id)
		},
	}
	if !snapshot.Verified {
		opts.Notice = "Install/remove mutations will be blocked until inventory verification succeeds."
	}
	selection, err := tui.SelectPackages(ctx, opts, a.In, a.Out)
	if err != nil {
		return a.fail(err, 1)
	}
	if selection.Cancelled {
		return 0
	}
	if len(selection.Install) == 0 && len(selection.Remove) == 0 {
		fmt.Fprintln(a.Out, newStyles(a.Out).dim("No package changes selected"))
		return 0
	}
	return a.applyPackageSelection(ctx, cfg, e, o, selection)
}

func installedPackageChoices(cfg config.Config, snapshot model.Snapshot) []tui.PackageChoice {
	enabled := enabledKinds(cfg)
	choices := make([]tui.PackageChoice, 0, len(snapshot.Packages))
	for _, pkg := range snapshot.Packages {
		if !enabled[pkg.ID.Kind] {
			continue
		}
		choices = append(choices, tui.PackageChoice{
			ID:        pkg.ID,
			Installed: true,
			Version:   strings.Join(pkg.Versions, ", "),
		})
	}
	return choices
}

// searchPackages performs read-only native package searches. Homebrew/Malt
// output is parsed per kind so formula and cask results retain typed IDs.
func (a App) searchPackages(ctx context.Context, cfg config.Config, query string, kind model.Kind) ([]tui.PackageChoice, error) {
	query = strings.TrimSpace(query)
	if query == "" || strings.HasPrefix(query, "-") {
		return nil, nil
	}
	enabled := enabledKinds(cfg)
	var kinds []model.Kind
	switch kind {
	case model.Formula:
		if enabled[model.Formula] {
			kinds = append(kinds, model.Formula)
		}
	case model.Cask:
		if enabled[model.Cask] {
			kinds = append(kinds, model.Cask)
		}
	case model.Tap:
		// Native search lists formulae/casks; installed taps remain locally
		// filterable without inventing remote tap search results.
		return nil, nil
	case "":
		if enabled[model.Formula] {
			kinds = append(kinds, model.Formula)
		}
		if enabled[model.Cask] {
			kinds = append(kinds, model.Cask)
		}
	default:
		// Extension kinds are not searched through native formula/cask search.
		return nil, nil
	}
	executable, env := native(cfg)
	if cfg.StoreSourceBrewExecutable != "" {
		executable = cfg.StoreSourceBrewExecutable
	}
	var out []tui.PackageChoice
	seen := map[model.ID]bool{}
	for _, searchKind := range kinds {
		args := []string{"search", query, "--" + string(searchKind)}
		r, err := a.Runner.Run(ctx, model.Command{Executable: executable, Args: args, Env: env})
		if err != nil {
			if searchNoMatches(r) {
				continue
			}
			return nil, fmt.Errorf("%s search %q: %w", searchKind, query, err)
		}
		for _, choice := range parseNativeSearch(r.Stdout, searchKind) {
			if !seen[choice.ID] {
				seen[choice.ID] = true
				out = append(out, choice)
			}
		}
	}
	return out, nil
}

func searchNoMatches(result model.Result) bool {
	text := strings.ToLower(string(result.Stderr) + "\n" + string(result.Stdout))
	return strings.Contains(text, "no formulae or casks found") ||
		strings.Contains(text, "no formula or cask found") ||
		strings.Contains(text, "no formulae found") ||
		strings.Contains(text, "no formula found") ||
		strings.Contains(text, "no casks found") ||
		strings.Contains(text, "no cask found") ||
		strings.Contains(text, "no packages found")
}

// describePackage reads an optional short description from Homebrew's local
// metadata. Descriptions are best-effort UI hints and never block browsing.
func (a App) describePackage(ctx context.Context, cfg config.Config, id model.ID) (string, error) {
	if a.Runner == nil || (id.Kind != model.Formula && id.Kind != model.Cask) {
		return "", nil
	}
	if cfg.Backend != model.Homebrew && cfg.StoreSourceBrewExecutable == "" {
		return "", nil
	}
	executable := cfg.Brew.Executable
	if cfg.StoreSourceBrewExecutable != "" {
		executable = cfg.StoreSourceBrewExecutable
	}
	env := map[string]string{"HOMEBREW_NO_AUTO_UPDATE": "1", "HOMEBREW_NO_ANALYTICS": "1", "HOMEBREW_NO_REQUIRE_TAP_TRUST": ""}
	r, err := a.Runner.Run(ctx, model.Command{
		Executable: executable,
		Args:       []string{"info", "--json=v2", "--" + string(id.Kind), id.Name},
		Env:        env,
	})
	if err != nil {
		return "", err
	}
	var data struct {
		Formulae []struct {
			FullName string `json:"full_name"`
			Name     string `json:"name"`
			Desc     string `json:"desc"`
		} `json:"formulae"`
		Casks []struct {
			FullToken string `json:"full_token"`
			Token     string `json:"token"`
			Desc      string `json:"desc"`
		} `json:"casks"`
	}
	if err = json.Unmarshal(r.Stdout, &data); err != nil {
		return "", err
	}
	if id.Kind == model.Formula {
		for _, formula := range data.Formulae {
			if formula.FullName == id.Name || formula.Name == id.Name {
				return strings.TrimSpace(formula.Desc), nil
			}
		}
		return "", nil
	}
	for _, cask := range data.Casks {
		if cask.FullToken == id.Name || cask.Token == id.Name {
			return strings.TrimSpace(cask.Desc), nil
		}
	}
	return "", nil
}

func parseNativeSearch(stdout []byte, kind model.Kind) []tui.PackageChoice {
	var out []tui.PackageChoice
	seen := map[model.ID]bool{}
	for _, raw := range strings.Split(string(stdout), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "==>") || strings.HasPrefix(strings.ToLower(line), "error:") || strings.HasPrefix(strings.ToLower(line), "warning:") {
			continue
		}
		if strings.ContainsAny(line, " \t") {
			continue
		}
		id, err := model.Canonical(model.ID{Kind: kind, Name: line})
		if err != nil {
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, tui.PackageChoice{ID: id})
	}
	return out
}

// applyPackageSelection commits TUI-selected changes using the same
// reconciliation semantics as the corresponding install/uninstall commands.
// Install runs before uninstall when both are selected.
func (a App) applyPackageSelection(ctx context.Context, cfg config.Config, e reconcile.Engine, o options, selection tui.PackageSelection) int {
	// The native install command resolves aliases before creating a request.
	// Browser results may contain those same aliases, so normalize the complete
	// selection before changing either the manifest or the inventory.
	install := make([]model.ID, 0, len(selection.Install))
	for _, id := range selection.Install {
		if !model.IsCanonical(id) {
			return a.fail(fmt.Errorf("invalid selected package %s", id.Name), 2)
		}
		if e.ResolveID != nil && (id.Kind == model.Formula || id.Kind == model.Cask) && !strings.Contains(id.Name, "/") {
			resolved, err := e.ResolveID(ctx, id)
			if err != nil {
				return a.fail(err, 2)
			}
			if resolved.Kind != id.Kind || !model.IsCanonical(resolved) {
				return a.fail(fmt.Errorf("invalid resolved package identity for %s", id.Name), 2)
			}
			id = resolved
		}
		if containsID(selection.Remove, id) {
			return a.fail(fmt.Errorf("conflicting install and uninstall selections for %s", id.Name), 2)
		}
		if !containsID(install, id) {
			install = append(install, id)
		}
	}
	for _, op := range []struct {
		add bool
		ids []model.ID
	}{
		{add: true, ids: install},
		{add: false, ids: selection.Remove},
	} {
		if len(op.ids) == 0 {
			continue
		}
		kind := "install"
		if !op.add {
			kind = "uninstall"
		}
		req := reconcile.Request{Kind: kind, File: o.File, AllowSource: o.AllowSource}
		if op.add {
			req.Add = op.ids
		} else {
			req.Remove = op.ids
		}
		if o.DryRun {
			r, err := e.Preview(ctx, req)
			if err != nil {
				return a.fail(err, 1)
			}
			if code := a.renderResult(o, cfg, r); code != 0 {
				return code
			}
			continue
		}
		runCtx, stopProgress := a.withProgress(ctx, o)
		r, err := e.Run(runCtx, req)
		stopProgress()
		if code := a.renderResult(o, cfg, r); code != 0 {
			return code
		}
		if err != nil {
			return a.fail(err, 1)
		}
	}
	return 0
}
