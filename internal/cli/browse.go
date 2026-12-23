package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"frmnt/internal/backend/homebrew"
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
	installed := installedPackageChoices(cfg, snapshot)
	installed = a.prefetchInstalledCaskDetails(ctx, cfg, installed)
	opts := tui.PackageOptions{
		Title:     title,
		Backend:   cfg.Backend,
		Prefix:    snapshot.Prefix,
		Verified:  snapshot.Verified,
		Query:     initialQuery,
		Kind:      o.Kind,
		Installed: installed,
		Search: func(searchCtx context.Context, query string, kind model.Kind) ([]tui.PackageChoice, error) {
			return a.searchPackages(searchCtx, cfg, query, kind)
		},
		Describe: func(describeCtx context.Context, id model.ID) (tui.PackageDetail, error) {
			return a.describePackage(describeCtx, cfg, id)
		},
		PreviewRemovals: func(previewCtx context.Context, ids []model.ID) (map[model.ID]string, error) {
			result, err := e.Preview(previewCtx, reconcile.Request{Kind: "uninstall", File: o.File, Remove: ids})
			if err != nil {
				return nil, err
			}
			reasons := make(map[model.ID]string)
			for _, action := range result.RequestedRetained {
				reasons[action.ID] = "Keep: " + action.Reason
			}
			for _, action := range result.Plan.Blocked {
				if containsID(ids, action.ID) {
					reasons[action.ID] = "Blocked: " + action.Reason
				}
			}
			return reasons, nil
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

const caskPrefetchBatchSize = 64

// prefetchInstalledCaskDetails fills metadata for installed casks with a
// single batched brew info call. Installed formulae and remote search results
// stay lazy and are described only when focused.
func (a App) prefetchInstalledCaskDetails(ctx context.Context, cfg config.Config, choices []tui.PackageChoice) []tui.PackageChoice {
	if a.Runner == nil || (cfg.Backend != model.Homebrew && cfg.StoreSourceBrewExecutable == "") {
		return choices
	}
	seen := map[model.ID]bool{}
	var ids []string
	for _, choice := range choices {
		if choice.ID.Kind != model.Cask || choice.ID.Name == "" || seen[choice.ID] {
			continue
		}
		// Preserve metadata already supplied by the caller.
		if choice.Description != "" || choice.Developer != "" {
			continue
		}
		seen[choice.ID] = true
		ids = append(ids, choice.ID.Name)
	}
	if len(ids) == 0 {
		return choices
	}
	sort.Strings(ids)
	details := map[model.ID]tui.PackageDetail{}
	for start := 0; start < len(ids); start += caskPrefetchBatchSize {
		end := min(start+caskPrefetchBatchSize, len(ids))
		batchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		found := a.prefetchCasks(batchCtx, cfg, ids[start:end])
		cancel()
		for id, detail := range found {
			details[id] = detail
		}
	}
	for i := range choices {
		if choice := &choices[i]; choice.ID.Kind == model.Cask {
			if detail, ok := details[choice.ID]; ok {
				if choice.Description == "" {
					choice.Description = detail.Description
				}
				if choice.Developer == "" {
					choice.Developer = detail.Developer
				}
			}
		}
	}
	return choices
}

func (a App) prefetchCasks(ctx context.Context, cfg config.Config, names []string) map[model.ID]tui.PackageDetail {
	out := map[model.ID]tui.PackageDetail{}
	if a.Runner == nil || len(names) == 0 {
		return out
	}
	executable := cfg.Brew.Executable
	if cfg.StoreSourceBrewExecutable != "" {
		executable = cfg.StoreSourceBrewExecutable
	}
	env := map[string]string{"HOMEBREW_NO_AUTO_UPDATE": "1", "HOMEBREW_NO_ANALYTICS": "1", "HOMEBREW_NO_REQUIRE_TAP_TRUST": ""}
	args := append([]string{"info", "--json=v2", "--cask"}, names...)
	r, err := a.Runner.Run(ctx, model.Command{Executable: executable, Args: args, Env: env})
	if err != nil {
		return out
	}
	var data homebrewInfoPayload
	if err = json.Unmarshal(r.Stdout, &data); err != nil {
		return out
	}
	requested := map[model.ID]bool{}
	for _, name := range names {
		if id, err := model.Canonical(model.ID{Kind: model.Cask, Name: name}); err == nil {
			requested[id] = true
		}
	}
	seen := map[model.ID]bool{}
	for _, cask := range data.Casks {
		id, err := homebrew.CanonicalPackageID(model.Cask, cask.Token, cask.FullToken, cask.Tap)
		if err != nil || !requested[id] {
			continue
		}
		if seen[id] {
			delete(out, id)
			continue
		}
		seen[id] = true
		detail := caskDetail(cask)
		if detail.Description != "" || detail.Developer != "" {
			out[id] = detail
		}
	}
	return out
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

// describePackage reads optional short metadata from Homebrew's local
// formula/cask JSON. Details are best-effort UI hints and never block browsing.
func (a App) describePackage(ctx context.Context, cfg config.Config, id model.ID) (tui.PackageDetail, error) {
	if a.Runner == nil || (id.Kind != model.Formula && id.Kind != model.Cask) {
		return tui.PackageDetail{}, nil
	}
	if cfg.Backend != model.Homebrew && cfg.StoreSourceBrewExecutable == "" {
		return tui.PackageDetail{}, nil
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
		return tui.PackageDetail{}, err
	}
	var data homebrewInfoPayload
	if err = json.Unmarshal(r.Stdout, &data); err != nil {
		return tui.PackageDetail{}, err
	}
	var detail tui.PackageDetail
	matched := false
	if id.Kind == model.Formula {
		for _, formula := range data.Formulae {
			candidate, err := homebrew.CanonicalPackageID(model.Formula, formula.Name, formula.FullName, formula.Tap)
			if err != nil || candidate != id {
				continue
			}
			if matched {
				return tui.PackageDetail{}, nil
			}
			matched = true
			detail = tui.PackageDetail{
				Description: strings.TrimSpace(formula.Desc),
				Developer:   homebrewDeveloper(formula.Tap, formula.Homepage),
			}
		}
	} else {
		for _, cask := range data.Casks {
			candidate, err := homebrew.CanonicalPackageID(model.Cask, cask.Token, cask.FullToken, cask.Tap)
			if err != nil || candidate != id {
				continue
			}
			if matched {
				return tui.PackageDetail{}, nil
			}
			matched = true
			detail = caskDetail(cask)
		}
	}
	return detail, nil
}

type homebrewInfoPayload struct {
	Formulae []struct {
		FullName string `json:"full_name"`
		Name     string `json:"name"`
		Desc     string `json:"desc"`
		Homepage string `json:"homepage"`
		Tap      string `json:"tap"`
	} `json:"formulae"`
	Casks []homebrewCaskInfo `json:"casks"`
}

type homebrewCaskInfo struct {
	FullToken string   `json:"full_token"`
	Token     string   `json:"token"`
	Desc      string   `json:"desc"`
	Homepage  string   `json:"homepage"`
	Tap       string   `json:"tap"`
	Name      []string `json:"name"`
}

func caskDetail(cask homebrewCaskInfo) tui.PackageDetail {
	developer := homebrewDeveloper(cask.Tap, cask.Homepage)
	if developer == "" && len(cask.Name) > 0 {
		developer = strings.TrimSpace(cask.Name[0])
	}
	return tui.PackageDetail{
		Description: strings.TrimSpace(cask.Desc),
		Developer:   developer,
	}
}

// homebrewDeveloper derives a concise publisher label. Homebrew metadata has
// no dedicated developer field, so third-party tap owners are used directly
// and official taps fall back to the project homepage host.
func homebrewDeveloper(tap, homepage string) string {
	owner := ""
	if before, _, ok := strings.Cut(tap, "/"); ok {
		owner = strings.TrimSpace(before)
	}
	if owner != "" && !strings.EqualFold(owner, "homebrew") {
		return owner
	}
	if homepage != "" {
		if parsed, err := url.Parse(homepage); err == nil && parsed.Host != "" {
			host := strings.ToLower(parsed.Hostname())
			if host == "github.com" || host == "www.github.com" {
				if parts := strings.Split(strings.Trim(parsed.Path, "/"), "/"); len(parts) > 0 && parts[0] != "" {
					return parts[0]
				}
			}
			host = strings.TrimPrefix(host, "www.")
			if label, _, ok := strings.Cut(host, "."); ok && label != "" && label != "github" && label != "homebrew" {
				return label
			}
		}
	}
	return owner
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
