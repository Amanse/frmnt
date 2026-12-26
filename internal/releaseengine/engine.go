// Package releaseengine plans and reconciles the independent GitHub release
// store. Native package membership and native state are outside its scope.
package releaseengine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"

	"frmnt/internal/githubrelease"
	"frmnt/internal/releasemanifest"
	"frmnt/internal/releasestore"
	"frmnt/internal/state"
)

const selfRepo = "amanse/frmnt"

type Store interface {
	Active(context.Context) ([]githubrelease.Resolved, error)
	Stage(context.Context, githubrelease.Resolved, releasestore.Download) (releasestore.Receipt, error)
	Activate(context.Context, []githubrelease.Resolved, []githubrelease.Resolved, string) error
}

type Resolver interface {
	Resolve(context.Context, githubrelease.Recipe) (githubrelease.Resolved, error)
	Download(context.Context, githubrelease.Resolved, io.Writer) error
}

// Companion is the physically resolved manifest path. LockDir is the private
// local state directory. One transaction lock serves the entire global store,
// even if the user changes the configured companion path.
type Engine struct {
	Companion      string
	Store          Store
	Resolver       Resolver
	LauncherSource string
	LockDir        string
	// BeforeActivate checks staged, changed releases before publication. The
	// self manager uses it to smoke-test signed candidates without switching
	// the current process's activation.
	BeforeActivate func(context.Context, []githubrelease.Resolved) error
}

// AllowSelf and AllowSelfRemoval are exclusively for the explicit, signed
// self-management CLI routes. The generic release manager cannot authorize a
// self action. An override is limited to signed self rollback/bootstrap.
type Request struct {
	Kind              string
	Repo              string
	Recipe            *githubrelease.Recipe
	DryRun            bool
	AllowSelf         bool
	AllowSelfRemoval  bool
	AllowSelfRollback bool
	Resolved          *githubrelease.Resolved
}

type Action struct {
	Kind   string                  `json:"kind"`
	Repo   string                  `json:"repo"`
	Reason string                  `json:"reason,omitempty"`
	From   *githubrelease.Resolved `json:"from,omitempty"`
	To     *githubrelease.Resolved `json:"to,omitempty"`
}

type Result struct {
	Actions         []Action                 `json:"actions"`
	Active          []githubrelease.Resolved `json:"active"`
	Desired         []githubrelease.Resolved `json:"desired"`
	ManifestChanged bool                     `json:"manifest_changed"`
	LockChanged     bool                     `json:"lock_changed"`
	Recovered       bool                     `json:"recovered"`
	Pending         bool                     `json:"pending"`
}

type snapshot struct {
	manifest []byte
	lock     []byte
	document releasemanifest.Document
	locked   releasemanifest.Lock
	active   []githubrelease.Resolved
}

type plan struct {
	result      Result
	transaction transaction
}

func normalizedRequest(req Request) (Request, error) {
	if req.Kind == "" {
		req.Kind = "apply"
	}
	switch req.Kind {
	case "apply", "plan", "status":
		if req.Repo != "" || req.Recipe != nil || req.Resolved != nil {
			return req, errors.New("apply, plan and status do not accept a release selector")
		}
	case "install", "uninstall", "upgrade":
		if req.Recipe != nil {
			r, err := req.Recipe.Normalized()
			if err != nil {
				return req, err
			}
			if req.Repo == "" {
				req.Repo = r.Repo
			}
			if req.Kind != "install" && !(req.AllowSelf && req.Kind == "upgrade" && r.Repo == selfRepo) {
				return req, errors.New("a release recipe is only accepted for installation or explicit self upgrade")
			}
			req.Recipe = &r
		}
		if req.Repo == "" && req.Kind != "upgrade" {
			return req, errors.New("a repository selector is required")
		}
	default:
		return req, fmt.Errorf("unsupported release operation %q", req.Kind)
	}
	if req.Repo != "" {
		repo, err := githubrelease.CanonicalRepo(req.Repo)
		if err != nil {
			return req, err
		}
		req.Repo = repo
		if req.Recipe != nil && req.Recipe.Repo != repo {
			return req, errors.New("recipe and selected repository disagree")
		}
		if repo == selfRepo && (req.Kind == "uninstall" && !req.AllowSelfRemoval || req.Kind != "uninstall" && !req.AllowSelf) {
			return req, errors.New("frmnt is protected; use explicit self-management")
		}
	}
	if req.Resolved != nil && (req.Repo != selfRepo || !req.AllowSelf || req.Kind != "install" && req.Kind != "upgrade") {
		return req, errors.New("a resolved override is reserved for signed self-management")
	}
	if req.AllowSelfRemoval && (req.Kind != "uninstall" || req.Repo != selfRepo) {
		return req, errors.New("self-removal authorization requires explicit self uninstall")
	}
	if req.AllowSelfRollback && (req.Resolved == nil || req.Recipe == nil || req.Recipe.Version == "latest" || req.Repo != selfRepo || !req.AllowSelf) {
		return req, errors.New("self rollback requires an exact pinned signed release")
	}
	return req, nil
}

func (e Engine) Preview(ctx context.Context, req Request) (Result, error) {
	req.DryRun = true
	return e.Run(ctx, req)
}

func (e Engine) Status(ctx context.Context) (Result, error) {
	return e.Preview(ctx, Request{Kind: "status"})
}

// HasPendingTransaction reports whether an interrupted release transaction
// journal exists, without evaluating unrelated manifest declarations.
func (e Engine) HasPendingTransaction(ctx context.Context) (bool, error) {
	if err := e.validatePaths(); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	pending, err := e.readJournal()
	if err != nil {
		return false, err
	}
	return pending != nil, nil
}

// WithTransactionLock serializes release-store collection with manifest
// publication and staging. A pending transaction might still reference an
// inactive generation, so collection must refuse it until recovery finishes.
// The callback may acquire the store lock, but must not call Engine.Run.
func (e Engine) WithTransactionLock(ctx context.Context, fn func() error) error {
	if fn == nil {
		return errors.New("release transaction action is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.prepareStateDir(); err != nil {
		return err
	}
	if err := e.checkLock(); err != nil {
		return err
	}
	lock, err := state.Acquire(ctx, e.lockPath())
	if err != nil {
		return err
	}
	defer lock.Close()
	pending, err := e.readJournal()
	if err != nil {
		return err
	}
	if pending != nil {
		return errors.New("release collection is blocked by a pending transaction; run apply to recover it first")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fn()
}

// PurgeSelfTransaction serializes optional legacy self deactivation and store
// purge under a single release transaction lock. It refuses to proceed while an
// unrelated release transaction journal is pending recovery.
func (e Engine) PurgeSelfTransaction(ctx context.Context, deactivate bool, beforeDeactivate func() error, after func() error) error {
	if after == nil {
		return errors.New("release purge action is required")
	}
	if e.Store == nil {
		return errors.New("release store is required")
	}
	if err := e.validatePaths(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.prepareStateDir(); err != nil {
		return err
	}
	if err := e.checkLock(); err != nil {
		return err
	}
	lock, err := state.Acquire(ctx, e.lockPath())
	if err != nil {
		return err
	}
	defer lock.Close()
	pending, err := e.readJournal()
	if err != nil {
		return err
	}
	if pending != nil {
		return errors.New("self purge is blocked by a pending release transaction; run apply --github to recover it first")
	}
	if deactivate {
		if beforeDeactivate != nil {
			if err := beforeDeactivate(); err != nil {
				return err
			}
		}
		req, err := normalizedRequest(Request{
			Kind:             "uninstall",
			Repo:             selfRepo,
			AllowSelf:        true,
			AllowSelfRemoval: true,
		})
		if err != nil {
			return err
		}
		s, err := e.snapshot(ctx)
		if err != nil {
			return err
		}
		p, err := e.plan(ctx, req, s)
		if err != nil {
			return err
		}
		for _, a := range p.result.Actions {
			if a.Kind == "blocked" || a.Kind == "unresolved" {
				return fmt.Errorf("release %s: %s", a.Repo, a.Reason)
			}
		}
		if p.transaction.changed() {
			if err := e.validateTransaction(p.transaction); err != nil {
				return err
			}
			if err := e.compareBefore(ctx, p.transaction); err != nil {
				return err
			}
			if err := e.publishJournal(p.transaction); err != nil {
				return err
			}
			if err := e.finish(ctx, p.transaction); err != nil {
				aborted := e.abortBefore(ctx, p.transaction)
				if aborted {
					return err
				}
				return fmt.Errorf("release transaction is pending recovery: %w", err)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return after()
}

func (e Engine) Run(ctx context.Context, request Request) (Result, error) {
	req, err := normalizedRequest(request)
	if err != nil {
		return Result{}, err
	}
	if e.Store == nil {
		return Result{}, errors.New("release store is required")
	}
	if err := e.validatePaths(); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	readOnly := req.DryRun || req.Kind == "plan" || req.Kind == "status"
	if readOnly {
		pending, err := e.readJournal()
		if err != nil {
			return Result{}, err
		}
		if pending != nil {
			active, err := e.Store.Active(ctx)
			if err != nil {
				return Result{}, err
			}
			return Result{Active: sorted(active), Desired: sorted(pending.AfterActive), Pending: true, Actions: []Action{{Kind: "blocked", Reason: "interrupted release transaction; run a non-preview release operation to recover"}}}, nil
		}
		s, err := e.snapshot(ctx)
		if err != nil {
			return Result{}, err
		}
		p, err := e.plan(ctx, req, s)
		return p.result, err
	}
	// Avoid creating transaction state for an empty native-only install. This
	// fast path is valid only if a journal is also absent.
	if req.Kind == "apply" || (req.Kind == "upgrade" && req.Repo == "") {
		pending, err := e.readJournal()
		if err != nil {
			return Result{}, err
		}
		if pending == nil {
			s, err := e.snapshot(ctx)
			if err != nil {
				return Result{}, err
			}
			if s.manifest == nil && s.lock == nil && len(s.active) == 0 {
				return Result{Actions: []Action{}, Active: []githubrelease.Resolved{}, Desired: []githubrelease.Resolved{}}, nil
			}
		}
	}
	if err := e.prepareStateDir(); err != nil {
		return Result{}, err
	}
	if err := e.checkLock(); err != nil {
		return Result{}, err
	}
	lock, err := state.Acquire(ctx, e.lockPath())
	if err != nil {
		return Result{}, err
	}
	defer lock.Close()
	recovered, err := e.recover(ctx)
	if err != nil {
		return Result{Pending: e.journalExists()}, err
	}
	s, err := e.snapshot(ctx)
	if err != nil {
		return Result{Recovered: recovered}, err
	}
	p, err := e.plan(ctx, req, s)
	p.result.Recovered = recovered
	if err != nil {
		return p.result, err
	}
	for _, a := range p.result.Actions {
		if a.Kind == "blocked" || a.Kind == "unresolved" {
			return p.result, fmt.Errorf("release %s: %s", a.Repo, a.Reason)
		}
	}
	if !p.transaction.changed() {
		return p.result, nil
	}
	if err := e.validateTransaction(p.transaction); err != nil {
		return p.result, err
	}
	staged := stageOrder(p.transaction.BeforeActive, p.transaction.AfterActive)
	for _, entry := range staged {
		if entry.Repo == selfRepo && e.BeforeActivate == nil {
			return p.result, errors.New("signed self activation requires a pre-activation health check")
		}
		var download releasestore.Download
		if e.Resolver != nil && !(req.AllowSelfRollback && entry.Repo == selfRepo) {
			download = e.Resolver.Download
		}
		if _, err := e.Store.Stage(ctx, entry, download); err != nil {
			return p.result, fmt.Errorf("stage release %s: %w", entry.Repo, err)
		}
	}
	if e.BeforeActivate != nil && len(staged) != 0 {
		if err := e.BeforeActivate(ctx, staged); err != nil {
			return p.result, err
		}
	}
	if err := e.compareBefore(ctx, p.transaction); err != nil {
		return p.result, err
	}
	if err := e.publishJournal(p.transaction); err != nil {
		p.result.Pending = e.journalExists()
		return p.result, err
	}
	if err := e.finish(ctx, p.transaction); err != nil {
		aborted := e.abortBefore(ctx, p.transaction)
		p.result.Pending = !aborted
		if active, observeErr := e.Store.Active(ctx); observeErr == nil {
			p.result.Active = sorted(active)
		}
		if aborted {
			return p.result, err
		}
		return p.result, fmt.Errorf("release transaction is pending recovery: %w", err)
	}
	p.result.Active = sorted(p.transaction.AfterActive)
	return p.result, nil
}

func (e Engine) snapshot(ctx context.Context) (snapshot, error) {
	var s snapshot
	var err error
	s.manifest, err = readFile(e.Companion, maxFileBytes, false)
	if err != nil {
		return s, fmt.Errorf("read release companion: %w", err)
	}
	s.lock, err = readFile(releasemanifest.LockPath(e.Companion), maxFileBytes, false)
	if err != nil {
		return s, fmt.Errorf("read release lock: %w", err)
	}
	s.document, err = releasemanifest.Parse(s.manifest)
	if err != nil {
		return s, err
	}
	if s.lock != nil {
		s.locked, err = releasemanifest.ParseLock(s.lock)
		if err != nil {
			return s, err
		}
	}
	s.active, err = e.Store.Active(ctx)
	if err != nil {
		return s, fmt.Errorf("read active release store: %w", err)
	}
	s.active = sorted(s.active)
	if (s.manifest == nil || s.lock == nil) && len(s.active) > 0 {
		return s, errors.New("active releases exist but the companion or lock is missing; restore the missing file before reconciliation")
	}
	if s.manifest == nil && len(s.locked.Packages) > 0 {
		return s, errors.New("release companion is missing but its lock contains packages; restore the companion before reconciliation")
	}
	seen := map[string]bool{}
	for _, r := range s.active {
		if err := r.Validate(); err != nil {
			return s, err
		}
		if seen[r.Repo] {
			return s, fmt.Errorf("duplicate active release %s", r.Repo)
		}
		seen[r.Repo] = true
		locked, ok := s.locked.Find(r.Repo)
		if !ok || !reflect.DeepEqual(*locked, r) {
			return s, fmt.Errorf("active release %s disagrees with its lock; restore the exact lock or recover its pending transaction", r.Repo)
		}
	}
	return s, nil
}

func (e Engine) plan(ctx context.Context, req Request, s snapshot) (plan, error) {
	p := plan{result: Result{Actions: []Action{}, Active: sorted(s.active), Desired: []githubrelease.Resolved{}}, transaction: transaction{Schema: 1, Companion: e.Companion, BeforeManifest: s.manifest, AfterManifest: s.manifest, BeforeLock: s.lock, AfterLock: s.lock, BeforeActive: sorted(s.active)}}
	doc := s.document
	if req.Recipe != nil {
		// Explicit self install/rollback may replace its declaration. Ordinary
		// package installation refuses to silently rewrite an existing recipe.
		if req.AllowSelf && req.Repo == selfRepo {
			if current, ok := recipeFor(doc.Recipes, selfRepo); ok && !reflect.DeepEqual(current, *req.Recipe) {
				b, err := doc.Remove(selfRepo)
				if err != nil {
					return p, err
				}
				doc, err = releasemanifest.Parse(b)
				if err != nil {
					return p, err
				}
			}
			b, err := doc.Add(*req.Recipe)
			if err != nil {
				return p, err
			}
			p.transaction.AfterManifest = b
		} else {
			b, err := doc.Add(*req.Recipe)
			if err != nil {
				return p, err
			}
			p.transaction.AfterManifest = b
		}
	}
	if req.Kind == "uninstall" {
		if req.Repo == selfRepo && !req.AllowSelfRemoval {
			return p, errors.New("self removal requires explicit authorization")
		}
		if hasRecipe(doc.Recipes, req.Repo) {
			b, err := doc.Remove(req.Repo)
			if err != nil {
				return p, err
			}
			p.transaction.AfterManifest = b
		}
	}
	var err error
	doc, err = releasemanifest.Parse(p.transaction.AfterManifest)
	if err != nil {
		return p, err
	}
	if (req.Kind == "install" || req.Kind == "upgrade") && req.Repo != "" && !hasRecipe(doc.Recipes, req.Repo) {
		return p, fmt.Errorf("no release declaration for %s", req.Repo)
	}
	lock := s.locked
	lock.Packages = append([]githubrelease.Resolved{}, lock.Packages...)
	desired := map[string]githubrelease.Resolved{}
	for _, r := range s.active {
		desired[r.Repo] = r
	}
	all := req.Repo == ""
	declared := map[string]bool{}
	for _, recipe := range doc.Recipes {
		declared[recipe.Repo] = true
		if !all && recipe.Repo != req.Repo {
			continue
		}
		old, locked := lock.Find(recipe.Repo)
		active, installed := desired[recipe.Repo]
		if recipe.Repo == selfRepo && !req.AllowSelf {
			if !installed {
				p.result.Actions = append(p.result.Actions, Action{Kind: "blocked", Repo: recipe.Repo, Reason: "use signed self install"})
			} else if !locked || old.Matches(recipe) != nil {
				p.result.Actions = append(p.result.Actions, Action{Kind: "retained", Repo: recipe.Repo, Reason: "use explicit self-management to change the manager"})
			}
			continue
		}
		useLock := locked && old.Matches(recipe) == nil
		upgrade := req.Kind == "upgrade" && recipe.Version == "latest"
		if upgrade && recipe.Repo == selfRepo && !req.AllowSelf {
			upgrade = false
		}
		var target githubrelease.Resolved
		if req.Resolved != nil && recipe.Repo == req.Repo {
			target = *req.Resolved
		} else if useLock && !upgrade {
			target = *old
		} else if req.Kind == "status" || e.Resolver == nil {
			p.result.Actions = append(p.result.Actions, Action{Kind: "unresolved", Repo: recipe.Repo, Reason: "no matching local lock; resolve the declaration with apply"})
			continue
		} else {
			target, err = e.Resolver.Resolve(ctx, recipe)
			if err != nil {
				if req.DryRun || req.Kind == "plan" {
					p.result.Actions = append(p.result.Actions, Action{Kind: "unresolved", Repo: recipe.Repo, Reason: err.Error()})
					continue
				}
				return p, fmt.Errorf("resolve release %s: %w", recipe.Repo, err)
			}
		}
		if err := target.Matches(recipe); err != nil {
			return p, fmt.Errorf("release %s does not match declaration: %w", recipe.Repo, err)
		}
		if locked && recipe.Version == "latest" && semanticDowngrade(old.Tag, target.Tag) && !req.AllowSelfRollback {
			return p, fmt.Errorf("release %s would downgrade from %s to %s; pin the desired version explicitly", recipe.Repo, old.Tag, target.Tag)
		}
		if recipe.Repo == selfRepo {
			sequence := target.SelfSequence()
			if sequence == 0 {
				return p, errors.New("self release requires signed monotonic sequence")
			}
			if locked && !req.AllowSelfRollback && (sequence < old.SelfSequence() || sequence == old.SelfSequence() && old.Tag != target.Tag) {
				return p, errors.New("self upgrade would replay an older signed release")
			}
		}
		if err := lock.Set(target); err != nil {
			return p, fmt.Errorf("release %s: %w", recipe.Repo, err)
		}
		desired[recipe.Repo] = target
		if !installed {
			p.result.Actions = append(p.result.Actions, Action{Kind: "install", Repo: target.Repo, To: copyRelease(target)})
		} else if !reflect.DeepEqual(active, target) {
			p.result.Actions = append(p.result.Actions, Action{Kind: "upgrade", Repo: target.Repo, From: copyRelease(active), To: copyRelease(target)})
		}
	}
	// Removal is based exclusively on the explicit release scope and the
	// verified active membership. Targeted operations leave other roots alone.
	for _, entry := range append([]githubrelease.Resolved{}, lock.Packages...) {
		if declared[entry.Repo] || (!all && entry.Repo != req.Repo) {
			continue
		}
		if entry.Repo == selfRepo && !req.AllowSelfRemoval {
			p.result.Actions = append(p.result.Actions, Action{Kind: "retained", Repo: selfRepo, Reason: "frmnt is protected; use self uninstall"})
			continue
		}
		if active, ok := desired[entry.Repo]; ok {
			p.result.Actions = append(p.result.Actions, Action{Kind: "remove", Repo: entry.Repo, From: copyRelease(active)})
			delete(desired, entry.Repo)
		}
		lock.Remove(entry.Repo)
	}
	for _, r := range desired {
		p.transaction.AfterActive = append(p.transaction.AfterActive, r)
	}
	p.transaction.AfterActive = sorted(p.transaction.AfterActive)
	_, hadSelf := selfEntry(p.transaction.BeforeActive)
	_, hasSelf := selfEntry(p.transaction.AfterActive)
	p.transaction.SelfRemoval = hadSelf && !hasSelf && req.AllowSelfRemoval && req.Repo == selfRepo && req.Kind == "uninstall"
	p.transaction.SelfRollback = req.AllowSelfRollback
	if p.transaction.AfterManifest != nil || s.lock != nil || len(lock.Packages) > 0 {
		// Avoid rewriting committed lock formatting when nothing changed.
		if !sameLock(s.locked, lock) || s.lock == nil {
			p.transaction.AfterLock, err = lock.Bytes()
			if err != nil {
				return p, err
			}
		}
	}
	p.result.Desired = sorted(p.transaction.AfterActive)
	if err := validateExports(p.transaction.AfterActive); err != nil {
		return p, err
	}
	p.result.ManifestChanged = !sameBytes(p.transaction.BeforeManifest, p.transaction.AfterManifest)
	p.result.LockChanged = !sameBytes(p.transaction.BeforeLock, p.transaction.AfterLock)
	sort.SliceStable(p.result.Actions, func(i, j int) bool {
		a, b := p.result.Actions[i], p.result.Actions[j]
		if a.Repo == selfRepo {
			return false
		}
		if b.Repo == selfRepo {
			return true
		}
		return a.Repo < b.Repo
	})
	return p, nil
}

func hasRecipe(recipes []githubrelease.Recipe, repo string) bool {
	_, ok := recipeFor(recipes, repo)
	return ok
}

func recipeFor(recipes []githubrelease.Recipe, repo string) (githubrelease.Recipe, bool) {
	for _, r := range recipes {
		if r.Repo == repo {
			return r, true
		}
	}
	return githubrelease.Recipe{}, false
}
func copyRelease(r githubrelease.Resolved) *githubrelease.Resolved { return &r }
func sorted(s []githubrelease.Resolved) []githubrelease.Resolved {
	out := append([]githubrelease.Resolved{}, s...)
	sort.Slice(out, func(i, j int) bool { return out[i].Repo < out[j].Repo })
	return out
}
func equalActive(a, b []githubrelease.Resolved) bool { return reflect.DeepEqual(sorted(a), sorted(b)) }
func sameLock(a, b releasemanifest.Lock) bool        { return equalActive(a.Packages, b.Packages) }
func sameBytes(a, b []byte) bool                     { return (a == nil) == (b == nil) && bytes.Equal(a, b) }

func validateExports(entries []githubrelease.Resolved) error {
	seen := map[string]string{}
	for _, r := range entries {
		for name := range r.Bins {
			folded := strings.ToLower(name)
			if prior, ok := seen[folded]; ok {
				return fmt.Errorf("release command %s conflicts between %s and %s", name, prior, r.Repo)
			}
			seen[folded] = r.Repo
		}
	}
	return nil
}
func stageOrder(before, after []githubrelease.Resolved) []githubrelease.Resolved {
	old := map[string]githubrelease.Resolved{}
	for _, r := range before {
		old[r.Repo] = r
	}
	out := []githubrelease.Resolved{}
	for _, r := range sorted(after) {
		if previous, ok := old[r.Repo]; !ok || !reflect.DeepEqual(previous, r) {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Repo != selfRepo && out[j].Repo == selfRepo })
	return out
}

// Known stable SemVer downgrades are rejected for a floating recipe. Other
// tag conventions are intentionally not ordered by guesswork.
func semanticDowngrade(old, new string) bool {
	parse := func(tag string) ([]string, bool) {
		tag = strings.TrimPrefix(tag, "v")
		tag, _, _ = strings.Cut(tag, "+")
		parts := strings.Split(tag, ".")
		if len(parts) != 3 {
			return nil, false
		}
		for _, part := range parts {
			if part == "" || len(part) > 1 && part[0] == '0' {
				return nil, false
			}
			for _, c := range part {
				if c < '0' || c > '9' {
					return nil, false
				}
			}
		}
		return parts, true
	}
	a, ok := parse(old)
	b, valid := parse(new)
	if !ok || !valid {
		return false
	}
	for i := range a {
		if len(a[i]) != len(b[i]) {
			return len(b[i]) < len(a[i])
		}
		if a[i] != b[i] {
			return b[i] < a[i]
		}
	}
	return false
}
