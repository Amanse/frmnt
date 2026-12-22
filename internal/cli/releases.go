package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"frmnt/internal/config"
	"frmnt/internal/githubrelease"
	"frmnt/internal/model"
	"frmnt/internal/reconcile"
	"frmnt/internal/releaseengine"
	"frmnt/internal/releasemanifest"
	"frmnt/internal/releasestore"
	"frmnt/internal/shim"
)

func releaseStore(cfg config.Config, companion string) releasestore.Store {
	return releasestore.Store{Root: cfg.Paths.Releases, Protected: []string{cfg.Brew.Prefix, cfg.Malt.Prefix, cfg.Paths.Store, cfg.Paths.State, cfg.Paths.Config, cfg.Paths.Brewfile, companion, releasemanifest.LockPath(companion)}}
}

func (a App) releaseClient(cfg config.Config, o options) (githubrelease.Client, error) {
	auth := o.GitHubAuth
	if auth == "" {
		auth = cfg.GitHubAuth
	}
	switch auth {
	case "", "anonymous":
		return githubrelease.Client{HTTP: a.ReleaseHTTP}, nil
	case "env":
		return githubrelease.Client{HTTP: a.ReleaseHTTP, Token: func(context.Context, string) (string, error) {
			value := os.Getenv("GH_TOKEN")
			if value == "" {
				value = os.Getenv("GITHUB_TOKEN")
			}
			if value == "" {
				return "", errors.New("GitHub token environment is empty")
			}
			return value, nil
		}}, nil
	case "gh":
		return githubrelease.Client{HTTP: a.ReleaseHTTP, Token: func(ctx context.Context, _ string) (string, error) {
			executable, err := exec.LookPath("gh")
			if err != nil {
				return "", err
			}
			executable, err = filepath.Abs(executable)
			if err != nil {
				return "", err
			}
			executable, err = filepath.EvalSymlinks(executable)
			if err != nil {
				return "", err
			}
			if withinPath(cfg.Paths.Releases, executable) {
				return "", errors.New("release-store gh cannot be the credential helper during release operations; use GH_TOKEN")
			}
			st, err := os.Stat(executable)
			if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
				return "", errors.New("GitHub CLI credential helper unavailable")
			}
			if a.Runner == nil {
				return "", errors.New("command runner unavailable")
			}
			result, err := a.Runner.Run(ctx, model.Command{Executable: executable, Args: []string{"auth", "token", "--hostname", "github.com"}})
			if err != nil {
				return "", errors.New("GitHub CLI authentication unavailable")
			}
			token := strings.TrimSpace(string(result.Stdout))
			if token == "" {
				return "", errors.New("GitHub CLI did not provide an authentication token")
			}
			return token, nil
		}}, nil
	default:
		return githubrelease.Client{}, errors.New("--github-auth must be anonymous, gh or env")
	}
}

func withinPath(root, path string) bool {
	_, ok := physicalAncestor(root, path)
	return ok
}

func physicalAncestor(root, path string) (string, bool) {
	if !filepath.IsAbs(root) || !filepath.IsAbs(path) {
		return "", false
	}
	rootInfo, rootErr := os.Stat(root)
	for at := filepath.Clean(path); ; at = filepath.Dir(at) {
		if strings.EqualFold(at, filepath.Clean(root)) {
			return at, true
		}
		if rootErr == nil {
			if info, err := os.Stat(at); err == nil && os.SameFile(rootInfo, info) {
				return at, true
			}
		}
		if filepath.Dir(at) == at {
			break
		}
	}
	return "", false
}

func (a App) makeReleaseEngine(cfg config.Config, o options) (releaseengine.Engine, releasestore.Store, error) {
	if err := cfg.ValidateReleasePaths(); err != nil {
		return releaseengine.Engine{}, releasestore.Store{}, err
	}
	if o.Project || o.Projects || o.File != "" {
		return releaseengine.Engine{}, releasestore.Store{}, errors.New("release-only commands currently use the global companion; project releases require their own activation scope")
	}
	companion, err := releasemanifest.CompanionPath(cfg.Paths.Brewfile, cfg.Paths.GithubManifest)
	if err != nil {
		return releaseengine.Engine{}, releasestore.Store{}, err
	}
	for _, path := range []string{cfg.Paths.Config, cfg.Paths.State, cfg.Paths.Store, cfg.Brew.Prefix, cfg.Malt.Prefix} {
		physical, e := filepath.EvalSymlinks(path)
		if e == nil {
			path = physical
		} else if !os.IsNotExist(e) {
			return releaseengine.Engine{}, releasestore.Store{}, e
		}
		if withinPath(path, companion) || withinPath(path, releasemanifest.LockPath(companion)) {
			return releaseengine.Engine{}, releasestore.Store{}, fmt.Errorf("release companion overlaps protected path %s", path)
		}
	}
	store := releaseStore(cfg, companion)
	client, err := a.releaseClient(cfg, o)
	if err != nil {
		return releaseengine.Engine{}, store, err
	}
	executable, err := os.Executable()
	if err != nil {
		return releaseengine.Engine{}, store, err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return releaseengine.Engine{}, store, err
	}
	engine := releaseengine.Engine{Companion: companion, Store: store, Resolver: client, LauncherSource: executable, LockDir: cfg.Paths.State}
	engine.BeforeActivate = func(ctx context.Context, desired []githubrelease.Resolved) error {
		current, err := store.Active(ctx)
		if err != nil {
			return err
		}
		known := map[string]bool{}
		for _, r := range current {
			for name := range r.Bins {
				known[strings.ToLower(name)] = true
			}
		}
		for _, r := range desired {
			already := false
			for _, c := range current {
				if c.Repo == r.Repo && c.SHA256 == r.SHA256 && c.Tag == r.Tag {
					already = true
				}
			}
			if r.IsSelf() && !already {
				if err := a.smokeSelf(ctx, store, r); err != nil {
					return err
				}
			}
			for name := range r.Bins {
				if known[strings.ToLower(name)] || r.IsSelf() {
					continue
				}
				if path, err := exec.LookPath(name); err == nil && !withinPath(store.BinPath(), path) {
					fmt.Fprintf(a.Err, "Release command %s may shadow %s after PATH opt-in.\n", name, path)
					if !o.Yes && !a.confirm("Activate this release command?") {
						return fmt.Errorf("PATH collision for %s; run with --yes after reviewing the conflict", name)
					}
				}
			}
		}
		return nil
	}
	return engine, store, nil
}

type selfCheck struct {
	Version          string `json:"version"`
	PublicKey        string `json:"public_key"`
	LauncherProtocol int    `json:"launcher_protocol"`
	StateSchema      int    `json:"state_schema"`
}

func (a App) smokeSelf(ctx context.Context, store releasestore.Store, r githubrelease.Resolved) error {
	if a.Runner == nil {
		return errors.New("native command runner unavailable for signed self verification")
	}
	executable, err := store.Executable(r, "frmnt")
	if err != nil {
		return err
	}
	c, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	result, err := a.Runner.Run(c, model.Command{Executable: executable, Args: []string{"__self-check"}, Env: map[string]string{"NO_COLOR": "1", "TERM": "dumb"}})
	var check selfCheck
	if err != nil || json.Unmarshal(result.Stdout, &check) != nil || check.Version != strings.TrimPrefix(r.Tag, "v") || check.PublicKey != githubrelease.OfficialPublicKeyHex || check.LauncherProtocol != 1 || check.StateSchema != 1 {
		return errors.New("signed frmnt candidate failed version/loader smoke test")
	}
	return nil
}

func releaseRecipe(o options, repo string) (githubrelease.Recipe, error) {
	version := o.GitHubTag
	if version == "" {
		version = "latest"
	}
	bins := map[string]string{}
	for _, arg := range o.GitHubBins {
		name, path, ok := strings.Cut(arg, "=")
		if !ok || name == "" || path == "" {
			return githubrelease.Recipe{}, errors.New("--bin requires command=archive/path")
		}
		if _, exists := bins[name]; exists {
			return githubrelease.Recipe{}, fmt.Errorf("duplicate export %s", name)
		}
		bins[name] = path
	}
	if o.GitHubAsset == "" || len(bins) == 0 {
		return githubrelease.Recipe{}, errors.New("new GitHub recipes require --asset NAME and --bin command=archive/path")
	}
	return (githubrelease.Recipe{Repo: repo, Version: version, Asset: o.GitHubAsset, Bins: bins, SHA256: o.GitHubSHA256, Checksums: o.GitHubChecksums}).Normalized()
}

func (a App) releaseCommand(ctx context.Context, cfg config.Config, o options) int {
	if o.Command == "cleanup" {
		o.Cache = true
	}
	if (o.Project || o.Projects) && (o.Command == "gc" || o.Command == "cleanup" || o.Command == "autoremove") {
		if len(o.Args) != 0 {
			return a.fail(errors.New("project release GC accepts no package arguments"), 2)
		}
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
	var engine releaseengine.Engine
	var store releasestore.Store
	var err error
	if o.Project {
		provision := !o.DryRun && (o.Command == "apply" || o.Command == "install" || o.Command == "upgrade" || o.Command == "uninstall" || o.Command == "remove" || o.Command == "rm" || o.Command == "exec" || o.Command == "x")
		engine, store, err = a.projectReleaseEngine(ctx, cfg, o, provision)
	} else {
		engine, store, err = a.makeReleaseEngine(cfg, o)
	}
	if err != nil {
		return a.fail(err, 1)
	}
	if o.Command == "env" {
		if len(o.Args) != 0 {
			return a.fail(errors.New("env accepts no arguments"), 2)
		}
		path := store.BinPath()
		if strings.ContainsAny(path, ":\r\n") {
			return a.fail(errors.New("invalid release PATH"), 1)
		}
		if o.JSON {
			return a.writeJSON(map[string]string{"bin": path})
		}
		fmt.Fprintln(a.Out, "export PATH='"+strings.ReplaceAll(path, "'", "'\\''")+"':\"$PATH\"")
		return 0
	}
	if o.Command == "store" {
		if len(o.Args) > 1 {
			return a.fail(errors.New("store --github supports status or init"), 2)
		}
		verb := "status"
		if len(o.Args) == 1 {
			verb = o.Args[0]
		}
		if verb == "init" {
			if o.DryRun {
				fmt.Fprintln(a.Out, "Would initialize", store.Root)
				return 0
			}
			if err := store.Init(); err != nil {
				return a.fail(err, 1)
			}
		} else if verb != "status" {
			return a.fail(errors.New("store --github supports status or init"), 2)
		}
		ready, err := store.Inspect()
		if err != nil {
			return a.fail(err, 1)
		}
		if o.JSON {
			return a.writeJSON(map[string]any{"root": store.Root, "ready": ready})
		}
		fmt.Fprintln(a.Out, store.Root, "ready", ready)
		return 0
	}
	if o.Command == "self" {
		if o.Project {
			return a.fail(errors.New("self management is global-only"), 2)
		}
		return a.selfCommand(ctx, cfg, o, engine, store)
	}
	if o.SelfFrom != "" || o.KeepPackages || o.Prune || o.AdoptAll || o.Select || o.AllowSource || o.Formulae != "" {
		return a.fail(errors.New("unsupported option for GitHub release commands"), 2)
	}
	if o.Command == "x" || o.Command == "exec" {
		return a.releaseExec(ctx, cfg, o, engine, store)
	}
	if o.Command == "leases" {
		if len(o.Args) == 0 {
			leases, err := store.Leases(ctx)
			if err != nil {
				return a.fail(err, 1)
			}
			if o.JSON {
				return a.writeJSON(leases)
			}
			for _, lease := range leases {
				fmt.Fprintln(a.Out, lease.Token, lease.Release.Repo, lease.Release.Tag, "pid", lease.PID)
			}
			return 0
		}
		if len(o.Args) != 2 || o.Args[0] != "release" || !o.Yes || o.DryRun {
			return a.fail(errors.New("leases --github release TOKEN requires --yes after verifying descendants are inactive"), 2)
		}
		if err := store.ReleaseLease(ctx, o.Args[1]); err != nil {
			return a.fail(err, 1)
		}
		return 0
	}
	if o.Command == "gc" || o.Command == "cleanup" || o.Command == "autoremove" {
		if len(o.Args) != 0 {
			return a.fail(errors.New("GitHub gc accepts no package arguments"), 2)
		}
		return a.releaseGC(ctx, o, engine, store)
	}
	if o.Command == "install" && len(o.Args) == 1 && o.GitHubAsset == "" && len(o.GitHubBins) == 0 {
		repo, err := githubrelease.CanonicalRepo(o.Args[0])
		if err != nil {
			return a.fail(err, 2)
		}
		var known bool
		if doc, err := releasemanifest.Load(engine.Companion); err == nil {
			for _, r := range doc.Recipes {
				if r.Repo == repo {
					known = true
				}
			}
		} else if !os.IsNotExist(err) {
			return a.fail(err, 1)
		}
		if !known && repo != githubrelease.SelfRepository {
			if o.DryRun {
				client, err := a.releaseClient(cfg, o)
				if err != nil {
					return a.fail(err, 1)
				}
				assets, err := client.Candidates(ctx, repo, o.GitHubTag)
				if err != nil {
					return a.fail(err, 1)
				}
				if o.JSON {
					return a.writeJSON(map[string]any{"repository": repo, "candidates": assets, "unresolved": true})
				}
				for _, asset := range assets {
					fmt.Fprintln(a.Out, asset.Tag, asset.Name)
				}
				fmt.Fprintln(a.Out, "Asset and command export selection required before installation.")
				return 0
			}
			recipe, resolved, err := a.guideReleaseRecipe(ctx, cfg, o, repo)
			if err != nil {
				return a.fail(err, 1)
			}
			engine.Resolver = guidedReleaseResolver{delegate: engine.Resolver, resolved: resolved}
			o.GitHubAsset = recipe.Asset
			o.GitHubBins = nil
			for name, path := range recipe.Bins {
				o.GitHubBins = append(o.GitHubBins, name+"="+path)
			}
		}
	}
	req, err := a.releaseRequest(o, engine)
	if err != nil {
		return a.fail(err, 2)
	}
	return a.runReleaseRequest(ctx, o, engine, req, store)
}

func (a App) releaseRequest(o options, engine releaseengine.Engine) (releaseengine.Request, error) {
	req := releaseengine.Request{Kind: o.Command, DryRun: o.DryRun}
	if o.Command != "install" && (o.GitHubTag != "" || o.Latest || o.GitHubAsset != "" || len(o.GitHubBins) != 0 || o.GitHubSHA256 != "" || o.GitHubChecksums != "") {
		return req, errors.New("recipe options require install; edit the companion to change a version pin")
	}
	switch o.Command {
	case "status", "list", "plan", "diff", "apply":
		if len(o.Args) > 0 {
			return req, errors.New("unexpected release package arguments")
		}
		if o.Command == "list" {
			req.Kind = "status"
		}
		if o.Command == "diff" {
			req.Kind = "plan"
		}
	case "install":
		if len(o.Args) != 1 {
			return req, errors.New("install --github requires owner/repo")
		}
		repo, err := githubrelease.CanonicalRepo(o.Args[0])
		if err != nil {
			return req, err
		}
		if repo == githubrelease.SelfRepository {
			return req, errors.New("use frmnt self install for the official package")
		}
		req.Repo = repo
		if o.GitHubAsset == "" && len(o.GitHubBins) == 0 {
			if o.GitHubTag != "" || o.Latest || o.GitHubSHA256 != "" || o.GitHubChecksums != "" {
				return req, errors.New("provide the full recipe when overriding version or verification options; alternatively edit the companion")
			}
			doc, err := releasemanifest.Load(engine.Companion)
			if err == nil {
				for _, r := range doc.Recipes {
					if r.Repo == repo {
						req.Recipe = &r
						return req, nil
					}
				}
			}
			return req, errors.New("provide --asset and --bin for the first installation")
		}
		recipe, err := releaseRecipe(o, repo)
		if err != nil {
			return req, err
		}
		req.Recipe = &recipe
	case "uninstall", "remove", "rm", "upgrade":
		if len(o.Args) > 1 || (o.Command != "upgrade" && len(o.Args) != 1) {
			return req, errors.New("specify one GitHub owner/repo")
		}
		if o.Command != "upgrade" {
			req.Kind = "uninstall"
		}
		if len(o.Args) == 1 {
			repo, err := githubrelease.CanonicalRepo(o.Args[0])
			if err != nil {
				return req, err
			}
			if repo == githubrelease.SelfRepository {
				return req, errors.New("use frmnt self upgrade or self uninstall")
			}
			req.Repo = repo
		}
	default:
		return req, fmt.Errorf("unsupported GitHub release command %s", o.Command)
	}
	return req, nil
}

func (a App) runReleaseRequest(ctx context.Context, o options, engine releaseengine.Engine, req releaseengine.Request, store releasestore.Store) int {
	var result releaseengine.Result
	var err error
	if o.DryRun || req.Kind == "plan" || req.Kind == "status" {
		result, err = engine.Preview(ctx, req)
	} else {
		result, err = engine.Run(ctx, req)
	}
	if err != nil {
		return a.fail(err, 1)
	}
	var collected *releasestore.Collection
	if !o.DryRun && req.Kind != "plan" && req.Kind != "status" {
		var targets []githubrelease.Resolved
		for _, action := range result.Actions {
			if action.From != nil && !action.From.IsSelf() && (action.Kind == "remove" || action.Kind == "upgrade") {
				targets = append(targets, *action.From)
			}
		}
		if len(targets) > 0 {
			var collection releasestore.Collection
			err = engine.WithTransactionLock(ctx, func() error { var e error; collection, e = store.CollectSelected(ctx, targets); return e })
			collected = &collection
			if err != nil {
				fmt.Fprintln(a.Err, "release update committed; collection pending:", err)
			}
		}
	}
	if o.JSON {
		code := a.writeJSON(struct {
			releaseengine.Result
			Collection *releasestore.Collection `json:"collection,omitempty"`
		}{result, collected})
		if err != nil {
			return 1
		}
		return code
	}
	a.renderReleaseResult(result, o.DryRun || req.Kind == "plan")
	if req.Kind == "install" && !o.DryRun {
		fmt.Fprintln(a.Out, newStyles(a.Out).dim("Release commands in "+store.BinPath()+"; use frmnt env for PATH setup."))
	}
	if err != nil {
		return 1
	}
	return 0
}

func (a App) renderReleaseResult(result releaseengine.Result, preview bool) {
	st := newStyles(a.Out)
	fmt.Fprintln(a.Out, st.title("GitHub release packages"))
	if len(result.Actions) == 0 {
		fmt.Fprintln(a.Out, "  "+st.success("All in sync"))
	}
	for _, item := range result.Actions {
		change := ""
		if item.From != nil {
			change = item.From.Tag
		}
		if item.To != nil {
			if change != "" {
				change += " → "
			}
			change += item.To.Tag
		}
		fmt.Fprintf(a.Out, "  %s %s %s", st.bold(item.Kind), st.accent(item.Repo), st.dim(change))
		if item.Reason != "" {
			fmt.Fprintf(a.Out, " %s", st.dim(item.Reason))
		}
		fmt.Fprintln(a.Out)
	}
	if !preview && result.Recovered {
		fmt.Fprintln(a.Out, st.warning("Recovered an interrupted release transaction"))
	}
}

func (a App) releaseGC(ctx context.Context, o options, engine releaseengine.Engine, store releasestore.Store) int {
	var result releasestore.Collection
	var archives *releasestore.ArchiveCollection
	var err error
	if o.DryRun {
		result, err = store.PreviewCollect(ctx)
		if err == nil && o.Cache {
			var preview releasestore.ArchiveCollection
			preview, err = store.PreviewArchiveGC(ctx)
			archives = &preview
		}
	} else {
		ready, e := store.Inspect()
		if e != nil {
			return a.fail(e, 1)
		}
		if ready {
			err = engine.WithTransactionLock(ctx, func() error {
				var e error
				// Validate cache ownership before removing any payloads if it is
				// also selected. Recompute archive references after collection.
				if o.Cache {
					cached, e := store.PreviewArchiveGC(ctx)
					if e != nil {
						return e
					}
					retired, e := store.PreviewCollect(ctx)
					if e != nil {
						return e
					}
					if !o.Yes && len(retired.Removed)+len(cached.Removed) > 0 && !a.confirm("Collect retired GitHub payloads and unreferenced verified release archives?") {
						return errors.New("release cache collection declined")
					}
				}
				result, e = store.Collect(ctx)
				if e != nil {
					return e
				}
				if o.Cache {
					var collected releasestore.ArchiveCollection
					collected, e = store.CollectArchives(ctx)
					archives = &collected
				}
				return e
			})
		}
	}
	if err != nil {
		return a.fail(err, 1)
	}
	if o.JSON {
		return a.writeJSON(struct {
			releasestore.Collection
			Archives *releasestore.ArchiveCollection `json:"archives,omitempty"`
		}{result, archives})
	}
	st := newStyles(a.Out)
	for _, r := range result.Removed {
		label := "Removed"
		if o.DryRun {
			label = "Would remove"
		}
		fmt.Fprintln(a.Out, st.warning(label), r.Repo, r.Tag)
	}
	for _, r := range result.Retained {
		fmt.Fprintln(a.Out, st.dim("Retained"), r.Repo, r.Tag)
	}
	if archives != nil {
		a.renderArchiveCollection(*archives, o.DryRun)
	}
	return 0
}

func (a App) renderArchiveCollection(result releasestore.ArchiveCollection, dryRun bool) {
	var size int64
	for _, r := range result.Removed {
		size += r.Size
	}
	verb := "Removed"
	if dryRun {
		verb = "Would remove"
	}
	fmt.Fprintf(a.Out, "%s %d verified release archives (%.1f MiB)\n", verb, len(result.Removed), float64(size)/(1<<20))
	fmt.Fprintf(a.Out, "Retained %d referenced archives\n", len(result.Retained))
	if dryRun {
		fmt.Fprintln(a.Out, "Archive preview uses current references; actual cache cleanup rechecks after payload collection.")
	}
}

func (a App) shouldCombineReleases(cfg config.Config, o options) bool {
	if o.Project || o.Projects || o.File != "" || o.Kind != "" || (o.Command == "upgrade" && len(o.Args) > 0) {
		return false
	}
	switch o.Command {
	case "status", "plan", "diff", "apply", "upgrade", "gc", "cleanup", "autoremove":
	default:
		return false
	}
	if cfg.Paths.GithubManifest != "" {
		return true
	}
	companion, err := releasemanifest.CompanionPath(cfg.Paths.Brewfile, "")
	if err == nil {
		if _, err = os.Lstat(companion); !os.IsNotExist(err) {
			return true
		}
	}
	if _, err = os.Lstat(cfg.Paths.Releases); !os.IsNotExist(err) {
		return true
	}
	return false
}

func (a App) combinedReleaseCommand(ctx context.Context, cfg config.Config, native reconcile.Engine, o options) int {
	if o.Command == "cleanup" {
		o.Cache = true
	}
	engine, store, err := a.makeReleaseEngine(cfg, o)
	if err != nil {
		return a.fail(err, 1)
	}
	isGC := o.Command == "gc" || o.Command == "cleanup" || o.Command == "autoremove"
	req := releaseengine.Request{Kind: o.Command, DryRun: o.DryRun, AllowSelf: o.Command == "upgrade"}
	if req.Kind == "diff" {
		req.Kind = "plan"
	}
	if !isGC {
		preview, err := engine.Preview(ctx, req)
		if err != nil {
			return a.fail(err, 1)
		}
		if !o.DryRun && (o.Command == "apply" || o.Command == "upgrade") {
			if preview.Pending {
				return a.fail(errors.New("release transaction pending; run frmnt apply --github to recover before combining native changes"), 1)
			}
			for _, action := range preview.Actions {
				if action.Kind == "blocked" || action.Kind == "unresolved" {
					return a.fail(fmt.Errorf("release %s: %s", action.Repo, action.Reason), 1)
				}
			}
		}
	} else {
		if _, err := store.PreviewCollect(ctx); err != nil {
			return a.fail(err, 1)
		}
		if o.Cache {
			if _, err := store.PreviewArchiveGC(ctx); err != nil {
				return a.fail(err, 1)
			}
		}
		preview := o
		preview.DryRun = true
		if _, err := a.gcProjectReleases(ctx, cfg, preview); err != nil {
			return a.fail(err, 1)
		}
	}
	var nativeOut, releaseOut bytes.Buffer
	nativeApp, releaseApp := a, a
	if o.JSON {
		nativeApp.Out = &nativeOut
		releaseApp.Out = &releaseOut
	}
	code := nativeApp.dispatch(ctx, cfg, native, o)
	releaseCode := 0
	var projectResult []projectReleaseGCResult
	if code == 0 {
		if isGC {
			releaseCode = releaseApp.releaseGC(ctx, o, engine, store)
			if releaseCode == 0 {
				projectResult, err = a.gcProjectReleases(ctx, cfg, o)
				if err != nil {
					releaseCode = a.fail(err, 1)
				} else if !o.JSON {
					a.renderProjectReleaseGC(projectResult, o.DryRun)
				}
			}
		} else {
			releaseCode = releaseApp.runReleaseRequest(ctx, o, engine, req, store)
		}
	}
	if o.JSON {
		report := map[string]any{"native_exit": code, "release_exit": releaseCode}
		if json.Valid(nativeOut.Bytes()) {
			report["native"] = json.RawMessage(nativeOut.Bytes())
		}
		if json.Valid(releaseOut.Bytes()) {
			report["github"] = json.RawMessage(releaseOut.Bytes())
		}
		if isGC {
			report["project_github"] = projectResult
		}
		if a.writeJSON(report) != 0 {
			return 1
		}
	}
	if code != 0 {
		return code
	}
	return releaseCode
}

func (a App) releaseExec(ctx context.Context, cfg config.Config, o options, engine releaseengine.Engine, store releasestore.Store) int {
	if o.Keep && o.Ephemeral {
		return a.fail(errors.New("--keep and --ephemeral conflict"), 2)
	}
	if o.JSON && !o.DryRun {
		return a.fail(errors.New("--json is only supported for GitHub exec previews"), 2)
	}
	if o.GitHubAsset == "" && len(o.GitHubBins) == 0 && (o.GitHubTag != "" || o.Latest || o.GitHubSHA256 != "" || o.GitHubChecksums != "") {
		return a.fail(errors.New("version or checksum overrides require a complete --asset and --bin recipe"), 2)
	}
	if len(o.Args) < 2 {
		return a.fail(errors.New("usage: frmnt x --github owner/repo -- command [args]"), 2)
	}
	repo, err := githubrelease.CanonicalRepo(o.Args[0])
	if err != nil {
		return a.fail(err, 2)
	}
	if repo == githubrelease.SelfRepository {
		return a.fail(errors.New("the self package cannot be used as a transient tool"), 2)
	}
	var recipe githubrelease.Recipe
	if o.GitHubAsset != "" || len(o.GitHubBins) > 0 {
		recipe, err = releaseRecipe(o, repo)
	} else {
		doc, e := releasemanifest.Load(engine.Companion)
		if e != nil {
			err = e
		} else {
			for _, r := range doc.Recipes {
				if r.Repo == repo {
					recipe = r
				}
			}
			if recipe.Repo == "" {
				err = errors.New("unknown recipe; supply --asset and --bin")
			}
		}
	}
	if err != nil {
		return a.fail(err, 2)
	}
	if _, ok := recipe.Bins[o.Args[1]]; !ok {
		return a.fail(fmt.Errorf("release recipe does not export %s", o.Args[1]), 2)
	}
	if o.Keep {
		req := releaseengine.Request{Kind: "install", Repo: repo, Recipe: &recipe, DryRun: o.DryRun}
		if code := a.runReleaseRequest(ctx, o, engine, req, store); code != 0 || o.DryRun {
			return code
		}
		active, err := store.Active(ctx)
		if err != nil {
			return a.fail(err, 1)
		}
		for _, r := range active {
			if r.Repo == repo {
				code, err := store.Run(ctx, r, o.Args[1], o.Args[2:], a.In, a.Out, a.Err)
				if err != nil {
					return a.fail(err, 1)
				}
				return code
			}
		}
		return a.fail(errors.New("release did not activate"), 1)
	}
	client, err := a.releaseClient(cfg, o)
	if err != nil {
		return a.fail(err, 1)
	}
	var resolved githubrelease.Resolved
	if lock, e := releasemanifest.LoadLock(releasemanifest.LockPath(engine.Companion)); e == nil {
		if r, ok := lock.Find(repo); ok && r.Matches(recipe) == nil {
			resolved = *r
		}
	} else if !os.IsNotExist(e) {
		return a.fail(e, 1)
	}
	if resolved.Repo == "" {
		resolved, err = client.Resolve(ctx, recipe)
		if err != nil {
			return a.fail(err, 1)
		}
	}
	if o.DryRun {
		return a.writeJSON(resolved)
	}
	if _, err = store.Stage(ctx, resolved, client.Download); err != nil {
		return a.fail(err, 1)
	}
	code, err := store.Run(ctx, resolved, o.Args[1], o.Args[2:], a.In, a.Out, a.Err)
	if retireErr := store.RetireTemporary(ctx, resolved); retireErr != nil {
		fmt.Fprintln(a.Err, "release cache retained:", retireErr)
	} else if o.Ephemeral {
		if collectErr := engine.WithTransactionLock(ctx, func() error { _, err := store.CollectSelected(ctx, []githubrelease.Resolved{resolved}); return err }); collectErr != nil {
			fmt.Fprintln(a.Err, "release cleanup pending:", collectErr)
		}
	}
	if err != nil {
		return a.fail(err, 1)
	}
	return code
}

// localSelfResolver is a signed, offline bundle. Stage independently verifies
// the archive bytes before publishing a generation.
type localSelfResolver struct {
	archive  string
	resolved githubrelease.Resolved
}

func (l localSelfResolver) Resolve(_ context.Context, r githubrelease.Recipe) (githubrelease.Resolved, error) {
	if err := l.resolved.Matches(r); err != nil {
		return githubrelease.Resolved{}, err
	}
	return l.resolved, nil
}
func (l localSelfResolver) Download(ctx context.Context, r githubrelease.Resolved, w io.Writer) error {
	if r.SHA256 != l.resolved.SHA256 {
		return errors.New("local self asset differs from request")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := os.Open(l.archive)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, io.LimitReader(f, r.Size+1))
	return err
}

func (a App) selfCommand(ctx context.Context, cfg config.Config, o options, engine releaseengine.Engine, store releasestore.Store) int {
	if len(o.Args) != 1 {
		return a.fail(errors.New("self requires install, status, upgrade, rollback, uninstall or purge"), 2)
	}
	if o.GitHubAsset != "" || len(o.GitHubBins) > 0 || o.GitHubSHA256 != "" || o.GitHubChecksums != "" {
		return a.fail(errors.New("self uses the official signed release recipe"), 2)
	}
	action := o.Args[0]
	if action != "install" && action != "upgrade" && o.SelfFrom != "" {
		return a.fail(errors.New("--from is only valid for self install or upgrade"), 2)
	}
	if action != "install" && action != "upgrade" && action != "rollback" && o.GitHubTag != "" {
		return a.fail(errors.New("--tag is only valid for self install, upgrade or rollback"), 2)
	}
	if action != "upgrade" && action != "install" && o.Latest {
		return a.fail(errors.New("--latest is only valid for self install or upgrade"), 2)
	}
	if action != "uninstall" && o.KeepPackages {
		return a.fail(errors.New("--keep-packages is only valid for self uninstall"), 2)
	}
	if action == "purge" {
		return a.purgeSelf(ctx, cfg, o, engine, store)
	}
	req := releaseengine.Request{Repo: githubrelease.SelfRepository, DryRun: o.DryRun, AllowSelf: true}
	var removeShims []selfShim
	switch action {
	case "status":
		active, err := store.Active(ctx)
		if err != nil {
			return a.fail(err, 1)
		}
		current, _ := os.Executable()
		report := map[string]any{"running": current, "launcher": filepath.Join(store.BinPath(), "frmnt"), "official_key_configured": githubrelease.OfficialPublicKeyHex != ""}
		for _, r := range active {
			if r.IsSelf() {
				report["active"] = r
				break
			}
		}
		if o.JSON {
			return a.writeJSON(report)
		}
		fmt.Fprintln(a.Out, "Running", current)
		fmt.Fprintln(a.Out, "Managed command", report["launcher"])
		if r, ok := report["active"].(githubrelease.Resolved); ok {
			fmt.Fprintln(a.Out, "Installed", r.Tag)
		} else {
			fmt.Fprintln(a.Out, "No active self-managed installation")
		}
		return 0
	case "install", "upgrade":
		version := o.GitHubTag
		if version == "" {
			version = "latest"
		}
		recipe := githubrelease.SelfRecipe(version)
		req.Kind = "install"
		req.Recipe = &recipe
		if action == "upgrade" && !o.Latest && o.GitHubTag == "" && o.SelfFrom == "" {
			req.Kind = "upgrade"
			req.Recipe = nil
		} else if action == "upgrade" {
			req.Kind = "upgrade"
		}
		if o.SelfFrom != "" {
			absolute, err := filepath.Abs(o.SelfFrom)
			if err != nil {
				return a.fail(err, 1)
			}
			dir := filepath.Dir(absolute)
			readProof := func(name string, limit int64) ([]byte, error) {
				f, err := os.Open(filepath.Join(dir, name))
				if err != nil {
					return nil, err
				}
				defer f.Close()
				b, err := io.ReadAll(io.LimitReader(f, limit+1))
				if int64(len(b)) > limit {
					return nil, errors.New("local self proof too large")
				}
				return b, err
			}
			manifest, err := readProof("release-manifest.json", 64<<10)
			if err != nil {
				return a.fail(err, 1)
			}
			signature, err := readProof("release-manifest.sig", 1024)
			if err != nil {
				return a.fail(err, 1)
			}
			r, err := githubrelease.ResolveOfficialLocal(recipe, manifest, signature)
			if err != nil {
				return a.fail(err, 1)
			}
			if filepath.Base(absolute) != r.Asset {
				return a.fail(errors.New("local archive filename differs from signed release"), 1)
			}
			engine.Resolver = localSelfResolver{absolute, r}
		}
	case "rollback":
		versions, err := store.SelfVersions(ctx)
		if err != nil {
			return a.fail(err, 1)
		}
		active, err := store.Active(ctx)
		if err != nil {
			return a.fail(err, 1)
		}
		var current uint64
		for _, r := range active {
			if r.IsSelf() {
				current = r.SelfSequence()
			}
		}
		sort.Slice(versions, func(i, j int) bool { return versions[i].SelfSequence() > versions[j].SelfSequence() })
		var selected githubrelease.Resolved
		for _, r := range versions {
			if r.SelfSequence() < current && (o.GitHubTag == "" || r.Tag == o.GitHubTag) {
				selected = r
				break
			}
		}
		if selected.Repo == "" {
			return a.fail(errors.New("no verified rollback version available"), 1)
		}
		recipe := githubrelease.SelfRecipe(selected.Tag)
		selected.RecipeFingerprint, err = recipe.Fingerprint()
		if err != nil {
			return a.fail(err, 1)
		}
		req.Kind = "install"
		req.Recipe = &recipe
		req.Resolved = &selected
		req.AllowSelfRollback = true
		if !o.DryRun && !o.Yes && !a.confirm("Rollback frmnt to "+selected.Tag+"?") {
			return a.fail(errors.New("rollback declined"), 1)
		}
	case "uninstall":
		active, err := store.Active(ctx)
		if err != nil {
			return a.fail(err, 1)
		}
		for _, r := range active {
			if !r.IsSelf() && !o.KeepPackages {
				return a.fail(errors.New("other GitHub packages remain; use --keep-packages to preserve their launcher and payloads"), 1)
			}
		}
		req.Kind = "uninstall"
		req.AllowSelfRemoval = true
		removeShims, err = selfShims(ctx, cfg, store)
		if err != nil {
			return a.fail(err, 1)
		}
		for _, owned := range removeShims {
			fmt.Fprintln(a.Err, "Deactivate owned shim", filepath.Join(cfg.Paths.Data, "shims", owned.name))
		}
		if !o.DryRun && !o.Yes && !a.confirm("Deactivate frmnt and retain its verified recovery generation?") {
			return a.fail(errors.New("self uninstall declined"), 1)
		}
	default:
		return a.fail(fmt.Errorf("unsupported self command %s", action), 2)
	}
	code := a.runReleaseRequest(ctx, o, engine, req, store)
	if code == 0 && !o.DryRun && action == "uninstall" {
		for _, owned := range removeShims {
			if err := shim.Remove(filepath.Join(cfg.Paths.Data, "shims"), owned.name, owned.path, owned.backend); err != nil {
				return a.fail(fmt.Errorf("self deactivated; shim cleanup pending: %w", err), 1)
			}
		}
	}
	if code == 0 && !o.DryRun && !o.JSON && action == "uninstall" {
		fmt.Fprintln(a.Out, "Self installation deactivated. Verified recovery payloads and user state retained.")
	}
	return code
}
