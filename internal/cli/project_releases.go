package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"frmnt/internal/config"
	"frmnt/internal/execenv"
	"frmnt/internal/githubrelease"
	"frmnt/internal/reconcile"
	"frmnt/internal/releaseengine"
	"frmnt/internal/releasemanifest"
	"frmnt/internal/releasestore"
)

func releaseProjectKey(path string) string {
	hash := sha256.Sum256([]byte(path))
	return hex.EncodeToString(hash[:])
}

// projectReleaseEngine selects the independently registered project. A dry
// run or observation cannot create a release scope or transaction directory.
func (a App) projectReleaseEngine(ctx context.Context, cfg config.Config, o options, provision bool) (releaseengine.Engine, releasestore.Store, error) {
	if o.Projects || o.Command == "self" {
		return releaseengine.Engine{}, releasestore.Store{}, errors.New("a project release command cannot manage frmnt itself or select all projects")
	}
	cwd := o.File
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return releaseengine.Engine{}, releasestore.Store{}, err
		}
	}
	project, err := (reconcile.Engine{Config: cfg}).Project(ctx, cwd)
	if err != nil {
		return releaseengine.Engine{}, releasestore.Store{}, err
	}
	return a.projectReleaseEngineForPath(ctx, cfg, o, project.Path, provision && !o.DryRun)
}

func (a App) projectReleaseEngineForPath(ctx context.Context, cfg config.Config, o options, path string, provision bool) (releaseengine.Engine, releasestore.Store, error) {
	if err := cfg.ValidateReleasePaths(); err != nil {
		return releaseengine.Engine{}, releasestore.Store{}, err
	}
	manifestPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return releaseengine.Engine{}, releasestore.Store{}, fmt.Errorf("resolve registered project Brewfile: %w", err)
	}
	companion, err := releasemanifest.CompanionPath(manifestPath, "")
	if err != nil {
		return releaseengine.Engine{}, releasestore.Store{}, err
	}
	globalCompanion, err := releasemanifest.CompanionPath(cfg.Paths.Brewfile, cfg.Paths.GithubManifest)
	if err != nil {
		return releaseengine.Engine{}, releasestore.Store{}, err
	}
	// A symlink or hardlink must not turn a project companion or lock into a
	// write to the global declarations or another registered project.
	protected := []string{cfg.Paths.Config, cfg.Paths.State, cfg.Paths.Store, cfg.Paths.Releases, cfg.Brew.Prefix, cfg.Malt.Prefix, cfg.Paths.Brewfile, globalCompanion, releasemanifest.LockPath(globalCompanion)}
	state, err := (reconcile.Engine{Config: cfg}).ReadState(ctx)
	if err != nil {
		return releaseengine.Engine{}, releasestore.Store{}, err
	}
	for _, registered := range state.Projects {
		if registered.Path == path {
			continue
		}
		other, err := releasemanifest.CompanionPath(registered.Path, "")
		if err != nil {
			return releaseengine.Engine{}, releasestore.Store{}, fmt.Errorf("resolve other registered companion %s: %w", registered.Path, err)
		}
		protected = append(protected, registered.Path, other, releasemanifest.LockPath(other))
	}
	for _, candidate := range protected {
		physical := candidate
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
			physical = resolved
		} else if !os.IsNotExist(err) {
			return releaseengine.Engine{}, releasestore.Store{}, err
		}
		for _, proposed := range []string{manifestPath, companion, releasemanifest.LockPath(companion)} {
			if withinPath(physical, proposed) || sameReleaseFile(physical, proposed) {
				return releaseengine.Engine{}, releasestore.Store{}, fmt.Errorf("project release paths overlap protected path %s", candidate)
			}
		}
	}
	if doc, err := releasemanifest.Load(companion); err == nil {
		for _, recipe := range doc.Recipes {
			if recipe.IsSelf() {
				return releaseengine.Engine{}, releasestore.Store{}, errors.New("the official frmnt package is prohibited in project releases")
			}
		}
	} else if !os.IsNotExist(err) {
		return releaseengine.Engine{}, releasestore.Store{}, err
	}
	parent := releaseStore(cfg, globalCompanion)
	parent.Protected = append(parent.Protected, manifestPath, companion, releasemanifest.LockPath(companion))
	store, err := parent.Project(ctx, manifestPath, false)
	if err != nil {
		return releaseengine.Engine{}, releasestore.Store{}, err
	}
	if active, err := store.Active(ctx); err != nil {
		return releaseengine.Engine{}, store, err
	} else if err = rejectProjectSelf(active); err != nil {
		return releaseengine.Engine{}, store, err
	}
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
	engine := releaseengine.Engine{Companion: companion, Store: store, Resolver: client, LauncherSource: executable, LockDir: filepath.Join(cfg.Paths.State, "release-projects", releaseProjectKey(manifestPath))}
	engine.BeforeActivate = func(ctx context.Context, releases []githubrelease.Resolved) error {
		return a.approveProjectReleases(o, releases)
	}
	if provision && !o.DryRun {
		if _, err = parent.Project(ctx, manifestPath, true); err != nil {
			return releaseengine.Engine{}, store, err
		}
	}
	return engine, store, nil
}

func sameReleaseFile(a, b string) bool {
	if a == b {
		return true
	}
	ai, ae := os.Stat(a)
	bi, be := os.Stat(b)
	return ae == nil && be == nil && os.SameFile(ai, bi)
}

func rejectProjectSelf(releases []githubrelease.Resolved) error {
	for _, release := range releases {
		if release.IsSelf() {
			return errors.New("the official frmnt package is prohibited in project releases")
		}
	}
	return nil
}

func (a App) approveProjectReleases(o options, releases []githubrelease.Resolved) error {
	if err := rejectProjectSelf(releases); err != nil {
		return err
	}
	if len(releases) == 0 {
		return nil
	}
	for _, release := range releases {
		names := make([]string, 0, len(release.Bins))
		for name := range release.Bins {
			names = append(names, name)
		}
		sort.Strings(names)
		fmt.Fprintf(a.Err, "Project release %s %s [%s]: %s\n", release.Repo, release.Tag, release.SHA256, strings.Join(names, ", "))
	}
	if !o.Yes && !a.confirm("Authorize these project release packages and their exports?") {
		return errors.New("project release activation declined; review the recipe and use --yes to authorize noninteractive execution")
	}
	return nil
}

type plannedProjectReleases struct {
	Path   string
	Engine releaseengine.Engine
	Store  releasestore.Store
	Result releaseengine.Result
}

// Native-only projects remain usable even where the optional release store is
// not configured. A previously recorded release scope or lock must be checked.
func projectReleasePresent(cfg config.Config, path string) (bool, error) {
	physical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false, err
	}
	companion, err := releasemanifest.CompanionPath(physical, "")
	if err != nil {
		return false, err
	}
	key := releaseProjectKey(physical)
	for _, candidate := range []string{companion, releasemanifest.LockPath(companion), filepath.Join(cfg.Paths.Releases, "projects", key), filepath.Join(cfg.Paths.State, "release-projects", key, "release-engine", "pending.json")} {
		if _, err := os.Lstat(candidate); err == nil {
			return true, nil
		} else if !os.IsNotExist(err) {
			return false, err
		}
	}
	return false, nil
}

func (a App) planProjectExecutionReleases(ctx context.Context, cfg config.Config, o options, path string) (*plannedProjectReleases, error) {
	present, err := projectReleasePresent(cfg, path)
	if err != nil || !present {
		return nil, err
	}
	engine, store, err := a.projectReleaseEngineForPath(ctx, cfg, o, path, false)
	if err != nil {
		return nil, err
	}
	result, err := engine.Preview(ctx, releaseengine.Request{Kind: "apply"})
	if err != nil {
		return nil, err
	}
	if err = rejectProjectSelf(result.Desired); err != nil {
		return nil, err
	}
	return &plannedProjectReleases{Path: path, Engine: engine, Store: store, Result: result}, nil
}

func releaseChanges(result releaseengine.Result) ([]githubrelease.Resolved, error) {
	if result.Pending {
		return nil, errors.New("project release transaction requires recovery; run frmnt --project --github apply")
	}
	var releases []githubrelease.Resolved
	for _, action := range result.Actions {
		if action.Kind == "blocked" || action.Kind == "unresolved" {
			return nil, fmt.Errorf("project release %s: %s", action.Repo, action.Reason)
		}
		if action.To != nil && (action.Kind == "install" || action.Kind == "upgrade") {
			releases = append(releases, *action.To)
		}
	}
	return releases, nil
}

func (a App) authorizeProjectPlan(o options, p *plannedProjectReleases) error {
	if p == nil {
		return nil
	}
	changed, err := releaseChanges(p.Result)
	if err != nil {
		return err
	}
	return a.approveProjectReleases(o, changed)
}

// startProjectReleases reconciles the same approved releases and reserves exact
// immutable generations before exposing their executable paths to the child.
func (a App) startProjectReleases(ctx context.Context, cfg config.Config, o options, p *plannedProjectReleases) (*projectReleaseSession, error) {
	if p == nil {
		return nil, nil
	}
	changed, err := releaseChanges(p.Result)
	if err != nil {
		return nil, err
	}
	engine, store, err := a.projectReleaseEngineForPath(ctx, cfg, o, p.Path, true)
	if err != nil {
		return nil, err
	}
	engine.BeforeActivate = func(_ context.Context, candidates []githubrelease.Resolved) error {
		if err := rejectProjectSelf(candidates); err != nil {
			return err
		}
		for _, candidate := range candidates {
			approved := false
			for _, release := range changed {
				if reflect.DeepEqual(candidate, release) {
					approved = true
					break
				}
			}
			if !approved {
				return fmt.Errorf("project release %s changed since approval; retry to review it", candidate.Repo)
			}
		}
		return nil
	}
	result, err := engine.Run(ctx, releaseengine.Request{Kind: "apply"})
	if err != nil {
		return nil, err
	}
	if !sameProjectGenerationSet(result.Active, p.Result.Desired) {
		return nil, errors.New("project release activation changed since approval; retry to review it")
	}
	if len(result.Active) == 0 {
		return nil, nil
	}
	return newProjectReleaseSession(ctx, store, result.Active)
}

func sameProjectGenerationSet(a, b []githubrelease.Resolved) bool {
	if len(a) != len(b) {
		return false
	}
	for _, r := range a {
		found := false
		for _, s := range b {
			if reflect.DeepEqual(r, s) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

type projectReleaseSession struct {
	store  releasestore.Store
	tokens []string
	dir    string
	info   os.FileInfo
	links  map[string]string
}

func newProjectReleaseSession(ctx context.Context, store releasestore.Store, releases []githubrelease.Resolved) (*projectReleaseSession, error) {
	tokens, err := store.ReserveSession(ctx, releases)
	if err != nil {
		return nil, err
	}
	session := &projectReleaseSession{store: store, tokens: tokens, links: map[string]string{}}
	fail := func(err error) (*projectReleaseSession, error) {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return nil, errors.Join(err, session.finish(cleanupCtx, false))
	}
	// Stable launcher links resolve the current generation. A session instead
	// exposes private alias links to the exact leased binaries, so concurrent
	// upgrades cannot change what a running development shell resolves.
	session.dir, err = os.MkdirTemp(store.Root, "session-")
	if err != nil {
		return fail(err)
	}
	session.info, err = os.Lstat(session.dir)
	if err != nil {
		return fail(err)
	}
	for _, release := range releases {
		for name := range release.Bins {
			path, err := store.Executable(release, name)
			if err != nil {
				return fail(err)
			}
			if err = os.Symlink(path, filepath.Join(session.dir, name)); err != nil {
				return fail(err)
			}
			session.links[name] = path
		}
	}
	return session, nil
}

func (s *projectReleaseSession) path(ambient string) string {
	if s == nil {
		return ambient
	}
	if ambient == "" {
		return s.dir
	}
	return s.dir + string(os.PathListSeparator) + ambient
}

func (s *projectReleaseSession) executable(command string) string {
	if s == nil || filepath.Base(command) != command {
		return ""
	}
	return s.links[command]
}

func (s *projectReleaseSession) finish(ctx context.Context, uncertain bool) error {
	if s == nil {
		return nil
	}
	if uncertain {
		return s.store.FinishSession(ctx, s.tokens, true)
	}
	var cleanupErr error
	if s.dir != "" && s.info != nil {
		current, err := os.Lstat(s.dir)
		if err != nil || !os.SameFile(s.info, current) {
			cleanupErr = errors.New("project session directory changed; preserving it")
		} else {
			for name, target := range s.links {
				path := filepath.Join(s.dir, name)
				actual, err := os.Readlink(path)
				if err != nil || actual != target {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("session export %s changed; preserving it", name))
					continue
				}
				cleanupErr = errors.Join(cleanupErr, os.Remove(path))
			}
			cleanupErr = errors.Join(cleanupErr, os.Remove(s.dir))
		}
	}
	return errors.Join(cleanupErr, s.store.FinishSession(ctx, s.tokens, false))
}

func (a App) finishProjectSession(s *projectReleaseSession, uncertain bool) {
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.finish(ctx, uncertain); err != nil {
		fmt.Fprintln(a.Err, "project release cleanup pending:", err)
	}
	if uncertain {
		fmt.Fprintln(a.Err, "Project release generation leases retained:", strings.Join(s.tokens, ", "))
	}
}

func resolveReleaseOnlyCommand(session *projectReleaseSession, command, ambientPath string) (string, string, error) {
	path := session.path(ambientPath)
	if candidate := session.executable(command); candidate != "" {
		return candidate, path, nil
	}
	if strings.ContainsRune(command, filepath.Separator) {
		candidate, err := filepath.Abs(command)
		if err != nil {
			return "", "", err
		}
		if info, e := os.Stat(candidate); e == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return candidate, path, nil
		}
		return "", "", fmt.Errorf("command is not executable: %s", command)
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		candidate := filepath.Join(dir, command)
		if info, e := os.Stat(candidate); e == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return candidate, path, nil
		}
	}
	return "", "", fmt.Errorf("command not found: %s", command)
}

func (a App) runReleaseOnlyProject(ctx context.Context, cfg config.Config, o options, p *plannedProjectReleases, command string, args []string) int {
	if o.DryRun {
		if o.JSON {
			return a.writeJSON(map[string]any{"github": p.Result})
		}
		a.renderReleaseResult(p.Result, true)
		return 0
	}
	if err := a.authorizeProjectPlan(o, p); err != nil {
		return a.fail(err, 1)
	}
	session, err := a.startProjectReleases(ctx, cfg, o, p)
	if err != nil {
		return a.fail(err, 1)
	}
	if session == nil {
		return a.fail(errors.New("registered project contains no release execution roots"), 2)
	}
	executable, path, err := resolveReleaseOnlyCommand(session, command, os.Getenv("PATH"))
	if err != nil {
		a.finishProjectSession(session, false)
		return a.fail(err, 1)
	}
	code, uncertain, err := execenv.RunTracked(ctx, executable, path, args, a.In, a.Out, a.Err)
	a.finishProjectSession(session, uncertain || err != nil || code >= 128)
	if err != nil {
		return a.fail(err, 1)
	}
	return code
}

type projectReleaseGCResult struct {
	Project     string                          `json:"project"`
	Deactivated []githubrelease.Resolved        `json:"deactivated"`
	Removed     []githubrelease.Resolved        `json:"removed"`
	Retained    []githubrelease.Resolved        `json:"retained"`
	Archives    *releasestore.ArchiveCollection `json:"archives,omitempty"`
}

type projectReleaseGCPlan struct {
	result projectReleaseGCResult
	engine releaseengine.Engine
	store  releasestore.Store
}

// gcProjectReleases deactivates disposable project exports without editing the
// project's declarations or lock. Exact generations leased by running shells
// or commands survive collection. Unknown and unregistered scopes are retained.
func (a App) gcProjectReleases(ctx context.Context, cfg config.Config, o options) ([]projectReleaseGCResult, error) {
	system := reconcile.Engine{Config: cfg}
	data, err := system.ReadState(ctx)
	if err != nil {
		return nil, err
	}
	paths := []string{}
	if o.Project {
		cwd := o.File
		if cwd == "" {
			cwd, err = os.Getwd()
			if err != nil {
				return nil, err
			}
		}
		project, err := system.Project(ctx, cwd)
		if err != nil {
			return nil, err
		}
		paths = append(paths, project.Path)
	} else {
		for _, project := range data.Projects {
			paths = append(paths, project.Path)
		}
	}
	sort.Strings(paths)
	plans := []projectReleaseGCPlan{}
	for _, path := range paths {
		present, err := projectReleasePresent(cfg, path)
		if err != nil {
			if !o.Project && os.IsNotExist(err) {
				fmt.Fprintln(a.Err, "Retained unavailable project release scope:", path)
				continue
			}
			return nil, err
		}
		if !present {
			continue
		}
		engine, store, err := a.projectReleaseEngineForPath(ctx, cfg, o, path, false)
		if err != nil {
			return nil, err
		}
		status, err := engine.Status(ctx)
		if err != nil {
			return nil, err
		}
		if status.Pending {
			return nil, fmt.Errorf("project release transaction pending for %s; reconcile the project before collecting", path)
		}
		active := status.Active
		collection, err := store.PreviewCollect(ctx)
		if err != nil {
			return nil, err
		}
		result := projectReleaseGCResult{Project: path, Deactivated: active, Removed: collection.Removed, Retained: collection.Retained}
		if o.Cache {
			archives, err := store.PreviewArchiveGC(ctx)
			if err != nil {
				return nil, err
			}
			result.Archives = &archives
		}
		plans = append(plans, projectReleaseGCPlan{engine: engine, store: store, result: result})
	}
	results := []projectReleaseGCResult{}
	for _, plan := range plans {
		results = append(results, plan.result)
	}
	if o.DryRun {
		return results, nil
	}
	var mutations bool
	for _, plan := range plans {
		if len(plan.result.Deactivated)+len(plan.result.Removed) > 0 || (plan.result.Archives != nil && len(plan.result.Archives.Removed) > 0) {
			mutations = true
			break
		}
	}
	if mutations && !o.Yes {
		for _, plan := range plans {
			for _, r := range plan.result.Deactivated {
				fmt.Fprintln(a.Err, "Deactivate project release", plan.result.Project, r.Repo, r.Tag)
			}
			for _, r := range plan.result.Removed {
				fmt.Fprintln(a.Err, "Collect retired release", plan.result.Project, r.Repo, r.Tag)
			}
			if plan.result.Archives != nil {
				fmt.Fprintln(a.Err, "Collect verified unreferenced project archives", plan.result.Project, len(plan.result.Archives.Removed))
			}
		}
		if !a.confirm("Clear eligible project GitHub release packages?") {
			return nil, errors.New("project release collection declined")
		}
	}
	results = results[:0]
	for _, plan := range plans {
		result := plan.result
		if len(result.Deactivated) == 0 && len(result.Removed) == 0 && (result.Archives == nil || len(result.Archives.Removed) == 0) {
			results = append(results, result)
			continue
		}
		err := plan.engine.WithTransactionLock(ctx, func() error {
			current, err := plan.store.Active(ctx)
			if err != nil {
				return err
			}
			if !sameProjectGenerationSet(current, result.Deactivated) {
				return errors.New("project release activation changed after collection preview; retry")
			}
			if o.Cache {
				if _, err = plan.store.PreviewArchiveGC(ctx); err != nil {
					return err
				}
			}
			// Complete any interrupted retirement before changing activation.
			collection, err := plan.store.Collect(ctx)
			result.Removed, result.Retained = collection.Removed, collection.Retained
			if err != nil {
				return err
			}
			if len(current) > 0 {
				if err = plan.store.Activate(ctx, current, nil, plan.engine.LauncherSource); err != nil {
					return err
				}
				collection, err = plan.store.Collect(ctx)
				result.Removed = append(result.Removed, collection.Removed...)
				result.Retained = collection.Retained
			}
			if err == nil && o.Cache {
				var archiveCollection releasestore.ArchiveCollection
				archiveCollection, err = plan.store.CollectArchives(ctx)
				result.Archives = &archiveCollection
			}
			return err
		})
		results = append(results, result)
		if err != nil {
			return results, fmt.Errorf("collect project %s: %w", result.Project, err)
		}
	}
	return results, nil
}

func (a App) renderProjectReleaseGC(results []projectReleaseGCResult, dryRun bool) {
	for _, result := range results {
		fmt.Fprintln(a.Out, "Project release store", result.Project)
		verb := "Deactivated"
		remove := "Removed"
		if dryRun {
			verb = "Would deactivate"
			remove = "Would remove retired version"
		}
		for _, r := range result.Deactivated {
			fmt.Fprintln(a.Out, verb, r.Repo, r.Tag)
		}
		for _, r := range result.Removed {
			fmt.Fprintln(a.Out, remove, r.Repo, r.Tag)
		}
		for _, r := range result.Retained {
			fmt.Fprintln(a.Out, "Retained", r.Repo, r.Tag)
		}
		if result.Archives != nil {
			a.renderArchiveCollection(*result.Archives, dryRun)
		}
		if len(result.Deactivated)+len(result.Removed)+len(result.Retained) == 0 {
			fmt.Fprintln(a.Out, "No release generations to collect")
		}
	}
}
