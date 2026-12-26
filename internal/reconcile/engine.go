// Package reconcile applies declarative package changes under a durable scope lock.
package reconcile

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"frmnt/internal/backend/mutate"
	"frmnt/internal/config"
	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"frmnt/internal/plan"
	"frmnt/internal/progress"
	"frmnt/internal/state"
)

type zapper interface {
	Zap(context.Context, model.ID) error
}
type promoter interface {
	Promote(context.Context, model.ID, bool) error
}
type serviceMutator interface {
	Service(context.Context, model.ID, string) error
}
type Mutator interface {
	Install(context.Context, model.ID, mutate.Options) error
	Remove(context.Context, model.ID) error
}
type Engine struct {
	Config    config.Config
	Inventory func(context.Context) (model.Snapshot, error)
	Mutator   Mutator
	CheckCask func(context.Context, model.ID) error
	ResolveID func(context.Context, model.ID) (model.ID, error)
	Now       func() time.Time
	// LeaseActive reports whether a persisted execution lease still belongs
	// to a live process with the recorded start identity. Nil conservatively
	// treats every lease as active.
	LeaseActive func(context.Context, state.Lease) (bool, error)
	// IsolatedProjectStore marks an engine whose store is dedicated to
	// registered project manifests. Alternate manifests are trusted by the CLI
	// after registry lookup, and system manifests are not desired there.
	IsolatedProjectStore bool
	// Prepare runs only for authorized mutations, after read-only previews,
	// to provision or validate an execution store before state or package writes.
	Prepare func(context.Context) error
	// Dependencies returns the complete runtime dependency closure for a
	// package that is not installed yet. Unknown metadata is reported with
	// complete=false and conservatively blocks concurrent leased mutations.
	Dependencies func(context.Context, model.ID) ([]model.ID, bool, error)
}
type Request struct {
	Kind                                    string
	File                                    string
	Add, Remove                             []model.ID
	Prune, AdoptAll, AllowSource, Temporary bool
	OwnLease                                string
	uninstallScope                          []model.ID
	Replace                                 []byte
	ReplaceSet                              bool
	Zap                                     bool
	Clear                                   bool
	Confirm                                 func(plan.Plan) error
	Targeted                                *Targeted
	// TemporaryEntries carries declarative options and prerequisite taps for
	// temporary project execution without editing the system manifest.
	TemporaryEntries []manifest.Entry
}
type Result struct {
	Plan              plan.Plan      `json:"plan"`
	Snapshot          model.Snapshot `json:"snapshot"`
	Operation         string         `json:"operation,omitempty"`
	ManifestChanged   bool           `json:"manifest_changed,omitempty"`
	Installed         []model.ID     `json:"installed,omitempty"`
	Removed           []model.ID     `json:"removed,omitempty"`
	RequestedRetained []plan.Action  `json:"requested_retained,omitempty"`
}

func (e Engine) Scope() state.Scope {
	prefix := e.Config.Malt.Prefix
	if e.Config.Backend == model.Homebrew {
		prefix = e.Config.Brew.Prefix
	}
	return state.Scope{Backend: e.Config.Backend, Prefix: prefix}
}
func (e Engine) StatePath() string { return filepath.Join(e.Config.Paths.State, "state.db") }
func (e Engine) LockPath() string {
	return filepath.Join(e.Config.Paths.State, "manifest.lock")
}
func (e Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}
func (e Engine) enabled() map[model.Kind]bool {
	c := e.Config.Manage
	return map[model.Kind]bool{model.Formula: c.Formulae, model.Cask: c.Casks, model.Tap: c.Taps, "mas": c.AppStore, "vscode": c.VSCode, "go": c.Go, "cargo": c.Cargo, "npm": c.NPM, "uv": c.UV, "krew": c.Krew}
}
func (e Engine) lock(ctx context.Context) (*state.Lock, error) {
	if err := os.MkdirAll(e.Config.Paths.State, 0700); err != nil {
		return nil, err
	}
	return state.Acquire(ctx, e.LockPath())
}
func (e Engine) Observe(ctx context.Context) (model.Snapshot, error) {
	if e.Inventory == nil {
		return model.Snapshot{}, errors.New("inventory backend required")
	}
	s, err := e.Inventory(ctx)
	if err != nil {
		return s, err
	}
	scope := e.Scope()
	if s.Backend != scope.Backend || s.Prefix != scope.Prefix {
		return s, errors.New("inventory store identity differs from configured scope")
	}
	return s, nil
}
func (e Engine) target(req Request) string {
	if req.File != "" {
		return req.File
	}
	return e.Config.Paths.Brewfile
}

type desiredView struct {
	ids          []model.ID
	entries      map[model.ID]manifest.Entry
	files        map[string][]byte
	identities   map[string]os.FileInfo
	projectRoots map[string][]model.ID
}

func (e Engine) desired(target string, doc manifest.Document, data state.Data) (desiredView, error) {
	v := desiredView{entries: map[model.ID]manifest.Entry{}, files: map[string][]byte{}, identities: map[string]os.FileInfo{}, projectRoots: map[string][]model.ID{}}
	origins := map[model.ID]string{}
	add := func(path string, d manifest.Document) error {
		if e.IsolatedProjectStore && e.Config.StoreSourceBrewExecutable != "" {
			for _, entry := range d.Entries {
				if entry.ID.Kind == model.Cask {
					return fmt.Errorf("casks are not supported in the disposable frmnt store: %s", entry.ID.Name)
				}
				if action, err := serviceAction(entry); err != nil {
					return err
				} else if action != "" {
					return fmt.Errorf("services are not supported in the disposable frmnt store: %s", entry.ID.Name)
				}
			}
		}
		v.files[path] = d.Source
		fi, err := os.Stat(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		v.identities[path] = fi
		for _, entry := range d.Entries {
			if old, ok := v.entries[entry.ID]; ok && !reflect.DeepEqual(old.Options, entry.Options) {
				return fmt.Errorf("conflicting options for %s in %s and %s", entry.ID.Name, origins[entry.ID], path)
			}
			v.ids = append(v.ids, entry.ID)
			v.entries[entry.ID] = entry
			origins[entry.ID] = path
		}
		return nil
	}
	if err := add(target, doc); err != nil {
		return v, err
	}
	v.projectRoots[target] = entryIDs(doc)
	if !e.IsolatedProjectStore {
		// Existing system-store projects remain protected during migration:
		// their last-known roots are preserved even if a manifest is missing,
		// without making those projects desired system installations.
		for _, p := range data.Projects {
			if p.Path == target || p.Path == e.Config.Paths.Brewfile {
				continue
			}
			pd, err := manifest.Load(p.Path)
			if errors.Is(err, os.ErrNotExist) {
				v.projectRoots[p.Path] = append([]model.ID(nil), p.Roots...)
				continue
			}
			if err != nil {
				return v, fmt.Errorf("project manifest %s: %w", p.Path, err)
			}
			v.projectRoots[p.Path] = entryIDs(pd)
		}
	}
	// A dedicated project store only manages the selected project manifest.
	// The system store combines its global Brewfile with an explicit registered
	// alternate manifest, but never silently treats every registered project as
	// a system package declaration.
	if target != e.Config.Paths.Brewfile && !e.IsolatedProjectStore {
		d, err := manifest.Load(e.Config.Paths.Brewfile)
		if errors.Is(err, os.ErrNotExist) && len(data.Managed) == 0 && len(data.Projects) == 0 {
			v.files[e.Config.Paths.Brewfile] = nil
			v.identities[e.Config.Paths.Brewfile] = nil
		} else if err != nil {
			return v, fmt.Errorf("global Brewfile: %w", err)
		} else if err = add(e.Config.Paths.Brewfile, d); err != nil {
			return v, err
		}
	}
	return v, nil
}
func (e Engine) viewPlan(s model.Snapshot, v desiredView, d state.Data, req Request) (plan.Plan, error) {
	protected := append([]model.ID(nil), d.Exempt...)
	now := e.now()
	for _, c := range d.Claims {
		if c.Expires.After(now) {
			protected = append(protected, c.ID)
		}
	}
	for _, l := range d.Leases {
		protected = append(protected, l.IDs...)
	}
	if req.Temporary {
		protected = append(protected, req.Add...)
		v.ids = append(v.ids, req.Add...)
	}
	if !e.IsolatedProjectStore {
		for path, roots := range v.projectRoots {
			if path == e.target(req) {
				continue
			}
			protected = append(protected, roots...)
		}
	}
	if req.Clear {
		// A clearing store is disposable: ignore desired declarations, claims
		// and pins, but protect the package closure of every live, retained or
		// legacy-ambiguous execution lease.
		active := append([]model.ID(nil), s.ImplicitRoots...)
		for _, l := range d.Leases {
			active = append(active, l.IDs...)
		}
		return plan.Clear(s, active)
	}
	managed := d.Managed
	if req.Kind == "uninstall" || req.Kind == "exec-gc" {
		eligible := req.uninstallScope
		if eligible == nil {
			eligible = closure(s, req.Remove)
		}
		managed = intersection(managed, eligible)
	}
	explicit := req.Remove
	if req.Kind == "exec-gc" {
		explicit = nil
	}
	p, err := plan.Build(plan.Input{Snapshot: s, Desired: v.ids, Protected: protected, Managed: managed, Enabled: e.enabled(), AllowDrift: req.Prune, Remove: explicit})
	if err != nil {
		return p, err
	}
	if req.Temporary || req.Kind == "install" || req.Kind == "project" {
		var selected []plan.Action
		for _, a := range p.Install {
			roots := req.Add
			if req.Kind == "project" {
				roots = v.projectRoots[e.target(req)]
			}
			if contains(roots, a.ID) {
				selected = append(selected, a)
			}
		}
		p.Install = selected
		p.Remove = nil
		p.Blocked = nil
	}
	if req.Kind == "init" {
		p.Install = nil
		p.Remove = nil
		p.Blocked = nil
	}
	if req.Targeted != nil {
		p.Remove = slices.DeleteFunc(p.Remove, func(a plan.Action) bool { return a.ID.Kind != model.Formula && a.ID.Kind != model.Cask })
		p.Blocked = slices.DeleteFunc(p.Blocked, func(a plan.Action) bool { return a.ID.Kind != model.Formula && a.ID.Kind != model.Cask })
		if e.Config.Backend == model.Homebrew {
			p.Remove = slices.DeleteFunc(p.Remove, func(a plan.Action) bool {
				if strings.Contains(a.ID.Name, "/") {
					p.Blocked = append(p.Blocked, plan.Action{ID: a.ID, Reason: "Homebrew may revoke item trust during a tap-qualified uninstall. Use the frmnt CLI."})
					return true
				}
				return false
			})
		}
	}
	if (req.Kind == "uninstall" || req.Kind == "exec-gc") && len(p.Install) > 0 {
		for _, a := range p.Remove {
			a.Reason = "desired packages missing; apply before removal"
			p.Blocked = append(p.Blocked, a)
		}
		p.Remove = nil
		p.Install = nil
	}
	return p, nil
}
func edit(doc manifest.Document, req Request) (manifest.Document, error) {
	if req.ReplaceSet {
		return manifest.Parse(req.Replace)
	}
	if req.Temporary || req.Kind == "exec-gc" || req.Clear {
		return doc, nil
	}
	for _, id := range req.Add {
		b, err := doc.Add(id)
		if err != nil {
			return doc, err
		}
		doc, err = manifest.Parse(b)
		if err != nil {
			return doc, err
		}
	}
	for _, id := range req.Remove {
		b, err := doc.Remove(id)
		if err != nil {
			return doc, err
		}
		doc, err = manifest.Parse(b)
		if err != nil {
			return doc, err
		}
	}
	return doc, nil
}
func loadTarget(path string, allowMissing bool) (manifest.Document, bool, error) {
	d, err := manifest.Load(path)
	if err == nil {
		return d, true, nil
	}
	if !errors.Is(err, os.ErrNotExist) || !allowMissing {
		return d, false, err
	}
	// A broken symlink is never a missing manifest to initialize.
	if _, err := os.Lstat(path); err == nil || !errors.Is(err, os.ErrNotExist) {
		return d, false, fmt.Errorf("cannot initialize existing or inaccessible manifest: %s", path)
	}
	d, err = manifest.Parse(nil)
	return d, false, err
}
func (e Engine) prepare(ctx context.Context, s model.Snapshot, data state.Data, req Request) (before, after manifest.Document, exists bool, v desiredView, p plan.Plan, err error) {
	path := e.target(req)
	before, exists, err = loadTarget(path, len(req.Add) > 0 || req.Kind == "init" || req.AdoptAll || req.Clear || (e.IsolatedProjectStore && req.Kind == "gc"))
	if err != nil {
		return
	}
	initial, err := e.desired(path, before, data)
	if err != nil {
		return before, after, exists, v, p, err
	}
	initial, err = e.canonicalView(ctx, s, initial)
	if err != nil {
		return before, after, exists, v, p, err
	}
	if s.Verified {
		data.Managed = union(data.Managed, closure(s, enabledRoots(initial.ids, e.enabled())))
	}
	if req.Targeted != nil && req.Kind == "uninstall" {
		for _, id := range req.Remove {
			if _, declared := initial.entries[id]; !declared {
				return before, after, exists, v, p, errors.New("explicit removal target is not declared in this Brewfile")
			}
		}
	}
	if req.AdoptAll {
		var orig plan.Plan
		orig, err = e.viewPlan(s, initial, data, Request{})
		if err != nil {
			return
		}
		for _, d := range orig.Drift {
			if e.enabled()[d.ID.Kind] {
				req.Add = append(req.Add, d.ID)
			}
		}
	}
	editReq := req
	for _, entry := range before.Entries {
		canonical, e2 := e.resolve(ctx, s, entry.ID)
		if e2 != nil {
			return before, after, exists, v, p, e2
		}
		if contains(req.Remove, canonical) && !contains(editReq.Remove, entry.ID) {
			editReq.Remove = append(editReq.Remove, entry.ID)
		}
		if canonical != entry.ID && contains(editReq.Add, canonical) {
			editReq.Add = without(editReq.Add, canonical)
		}
	}
	after, err = edit(before, editReq)
	if err != nil {
		return
	}
	v, err = e.desired(path, after, data)
	if err != nil {
		return
	}
	v, err = e.canonicalView(ctx, s, v)
	if err != nil {
		return
	}
	if req.Temporary && len(req.TemporaryEntries) > 0 {
		for _, entry := range req.TemporaryEntries {
			v.entries[entry.ID] = entry
		}
	}
	p, err = e.viewPlan(s, v, data, req)
	return
}
func (e Engine) leaseIsActive(ctx context.Context, lease state.Lease) bool {
	// Retained leases and legacy payloads whose lifetime cannot be established
	// stay conservatively active until explicit release.
	if lease.Retained || lease.FormatVersion == 0 || e.LeaseActive == nil {
		return true
	}
	active, err := e.LeaseActive(ctx, lease)
	if err != nil {
		// Unknown process state is conservatively treated as active.
		return true
	}
	return active
}

func (e Engine) activeLeases(ctx context.Context, leases []state.Lease) []state.Lease {
	if e.LeaseActive == nil || len(leases) == 0 {
		return leases
	}
	kept := make([]state.Lease, 0, len(leases))
	for _, lease := range leases {
		if e.leaseIsActive(ctx, lease) {
			kept = append(kept, lease)
		}
	}
	return kept
}

// pruneStaleLeases removes leases whose recorded process identity is known to
// have exited. Unknown or active identities are retained conservatively.
func (e Engine) pruneStaleLeases(ctx context.Context, db *state.Store, scope state.Scope) error {
	if e.LeaseActive == nil {
		return nil
	}
	return db.Update(ctx, scope, func(d *state.Data) error {
		d.Leases = e.activeLeases(ctx, d.Leases)
		return nil
	})
}

func (e Engine) withStateDb(ctx context.Context, prune bool, fn func(*state.Store, state.Scope) error) error {
	if e.Prepare != nil {
		if err := e.Prepare(ctx); err != nil {
			return err
		}
	}
	lock, err := e.lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	db, err := state.Open(e.StatePath())
	if err != nil {
		return err
	}
	defer db.Close()
	scope := e.Scope()
	if prune {
		if err = e.pruneStaleLeases(ctx, db, scope); err != nil {
			return err
		}
	}
	return fn(db, scope)
}

func (e Engine) Preview(ctx context.Context, req Request) (Result, error) {
	s, err := e.Observe(ctx)
	if err != nil {
		return Result{}, err
	}
	d, err := state.LoadReadOnly(ctx, e.StatePath(), e.Scope())
	if err != nil {
		return Result{}, err
	}
	other, err := state.LoadReadOnly(ctx, e.StatePath(), e.otherScope())
	if err != nil {
		return Result{}, err
	}
	d.Leases = e.activeLeases(ctx, d.Leases)
	other.Leases = e.activeLeases(ctx, other.Leases)
	d = sharedProtection(d, other)
	_, _, _, _, p, err := e.prepare(ctx, s, d, req)
	return Result{Plan: p, Snapshot: s, RequestedRetained: requestedRetained(p, req.Remove)}, err
}

// requestedRetained surfaces the subset of the retention plan the user
// explicitly asked to remove. The rest of the installed closure can be large.
func requestedRetained(p plan.Plan, requested []model.ID) []plan.Action {
	var retained []plan.Action
	for _, action := range p.Retained {
		if contains(requested, action.ID) {
			retained = append(retained, action)
		}
	}
	return retained
}

func (e Engine) Run(ctx context.Context, req Request) (result Result, err error) {
	if e.Mutator == nil {
		return result, errors.New("mutation backend required")
	}
	if req.Kind == "" {
		req.Kind = "apply"
	}
	if e.Prepare != nil && req.Targeted == nil {
		if err = e.Prepare(ctx); err != nil {
			return result, err
		}
	}
	lock, err := e.lock(ctx)
	if err != nil {
		return result, err
	}
	defer lock.Close()
	if req.Targeted != nil {
		if err := req.Targeted.CheckTarget(ctx); err != nil {
			return result, err
		}
		prior, err := state.OperationReadOnly(ctx, e.StatePath(), e.Scope(), req.Targeted.OperationID)
		if err != nil {
			return result, err
		}
		if prior.ID != "" {
			return result, errors.New("reviewed change already has an operation record")
		}
		preview, err := e.PreviewChange(ctx, req)
		if err != nil {
			return result, err
		}
		if err := req.Targeted.CheckPlan(preview); err != nil {
			return result, err
		}
	}
	db, err := state.Open(e.StatePath())
	if err != nil {
		return result, err
	}
	defer db.Close()
	scope := e.Scope()
	var s model.Snapshot
	load := func() (state.Data, error) {
		if req.Targeted != nil {
			return e.targetedProtection(ctx, req, s, func(scope state.Scope) (state.Data, error) { return db.Load(ctx, scope) })
		}
		return e.loadProtection(ctx, db, scope)
	}
	if req.Targeted == nil {
		if err = e.pruneStaleLeases(ctx, db, scope); err != nil {
			return result, err
		}
	}
	if req.Targeted != nil {
		s, err = e.Observe(ctx)
		if err != nil {
			return result, err
		}
	}
	data, err := load()
	if err != nil {
		return result, err
	}
	if target := e.target(req); target != e.Config.Paths.Brewfile && !e.IsolatedProjectStore {
		registered := false
		for _, p := range data.Projects {
			if p.Path == target {
				registered = true
				break
			}
		}
		if !registered {
			return result, fmt.Errorf("alternate manifest must be registered as a project for mutation: %s", target)
		}
	}
	if req.Targeted == nil {
		s, err = e.Observe(ctx)
		if err != nil {
			return result, err
		}
	}
	if req.Kind == "uninstall" || req.Kind == "exec-gc" {
		req.uninstallScope = closure(s, req.Remove)
	}
	before, after, exists, v, p, err := e.prepare(ctx, s, data, req)
	if err != nil {
		return result, err
	}
	result.Plan = p
	result.Snapshot = s
	result.RequestedRetained = requestedRetained(p, req.Remove)
	if (len(p.Install) > 0 || len(p.Remove) > 0) && !s.Verified {
		return result, errors.New("native inventory must be independently verified before package changes")
	}
	oldView, err := e.desired(e.target(req), before, data)
	if err != nil {
		return result, err
	}
	oldView, err = e.canonicalView(ctx, s, oldView)
	if err != nil {
		return result, err
	}
	if s.Verified {
		data.Managed = union(data.Managed, closure(s, enabledRoots(oldView.ids, e.enabled())))
	}
	for _, a := range p.Install {
		if _, err = installOptions(v.entries[a.ID], req, a.ID); err != nil {
			return result, err
		}
		if a.ID.Kind == model.Cask {
			if e.CheckCask == nil {
				return result, errors.New("cross-backend cask collision check required")
			}
			if err = e.CheckCask(ctx, a.ID); err != nil {
				return result, err
			}
		}
	}
	for _, a := range p.Remove {
		if a.ID.Kind == model.Cask {
			if e.CheckCask == nil {
				return result, errors.New("cross-backend cask collision check required")
			}
			if err = e.CheckCask(ctx, a.ID); err != nil {
				return result, err
			}
		}
	}
	var promotions []model.ID
	if req.Kind == "install" && !req.Temporary && req.Targeted == nil {
		for _, id := range req.Add {
			if id.Kind == model.Formula && has(s, id) {
				if _, wasDeclared := oldView.entries[id]; !wasDeclared {
					promotions = append(promotions, id)
				}
			}
		}
	}
	otherLeases := make([]state.Lease, 0, len(data.Leases))
	for _, l := range data.Leases {
		if l.Token != req.OwnLease {
			otherLeases = append(otherLeases, l)
		}
	}
	var installDeps map[model.ID][]model.ID
	if len(otherLeases) > 0 && len(p.Install) > 0 {
		if req.AllowSource {
			return result, fmt.Errorf("active execution lease %s prevents source builds; build-time dependency mutations cannot be established safely", otherLeases[0].Token)
		}
		installDeps = map[model.ID][]model.ID{}
		for _, a := range p.Install {
			if e.Dependencies == nil {
				return result, fmt.Errorf("active execution lease %s prevents package changes; cannot establish the dependency set for %s", otherLeases[0].Token, a.ID.Name)
			}
			deps, complete, depErr := e.Dependencies(ctx, a.ID)
			if depErr != nil || !complete {
				return result, fmt.Errorf("active execution lease %s prevents package changes; cannot establish the dependency set for %s", otherLeases[0].Token, a.ID.Name)
			}
			installDeps[a.ID] = deps
		}
	}
	for _, l := range otherLeases {
		if conflicts := leasePlanConflicts(s, l, p, promotions, installDeps); len(conflicts) > 0 {
			names := make([]string, len(conflicts))
			for i, id := range conflicts {
				names[i] = string(id.Kind) + " " + id.Name
			}
			return result, fmt.Errorf("active execution lease %s prevents package changes affecting %s; wait for the process to exit or run frmnt leases release %s --yes after confirming it is inactive", l.Token, strings.Join(names, ", "), l.Token)
		}
	}
	if req.Zap {
		if e.Config.Backend != model.Homebrew {
			return result, errors.New("zap is supported only by native Homebrew")
		}
		for _, id := range req.Remove {
			if id.Kind != model.Cask {
				return result, errors.New("zap requires casks")
			}
		}
	}
	if (req.Prune || req.Zap) && len(p.Remove) > 0 {
		if req.Confirm == nil {
			return result, errors.New("drift removal requires a confirmed plan")
		}
		if err = req.Confirm(p); err != nil {
			return result, err
		}
	}
	checkTarget := func() error {
		if req.Targeted != nil {
			return req.Targeted.CheckTarget(ctx)
		}
		return nil
	}
	var reviewedChange Change
	if req.Targeted != nil {
		if err := checkTarget(); err != nil {
			return result, err
		}
		change, err := e.describeChange(ctx, req, s, p, before, after)
		if err != nil {
			return result, err
		}
		if err := req.Targeted.CheckPlan(change); err != nil {
			return result, err
		}
		reviewedChange = change
	}
	allowed := map[model.ID]bool{}
	for _, a := range p.Remove {
		allowed[a.ID] = true
	}
	op := state.Operation{ID: newID(), Kind: req.Kind, Status: "planned", Before: before.Source, After: after.Source, ManifestPath: e.target(req), Started: e.now()}
	if req.Targeted != nil {
		op.ID = req.Targeted.OperationID
		recordChangeOutcome(&op, result, req)
	}
	if err = db.Record(ctx, scope, op); err != nil {
		return result, err
	}
	result.Operation = op.ID
	defer func() {
		if err != nil {
			op.Status = "failed"
			op.Message = err.Error()
		} else {
			op.Status = "complete"
			op.Message = ""
		}
		if req.Targeted != nil {
			recordChangeOutcome(&op, result, req)
		}
		journalCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if recordErr := db.Record(journalCtx, scope, op); recordErr != nil {
			err = errors.Join(err, fmt.Errorf("record operation result: %w", recordErr))
		}
	}()
	path := e.target(req)
	if err = checkFiles(oldView); err != nil {
		return result, err
	}
	if !req.Temporary && !req.Clear && !(req.Kind == "gc" && !exists) && (!exists || !bytes.Equal(before.Source, after.Source)) {
		if req.Targeted == nil {
			if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return result, err
			}
		}
		old := before.Source
		if exists && old == nil {
			old = []byte{}
		}
		if err = checkTarget(); err != nil {
			return result, err
		}
		if req.Targeted != nil {
			err = manifest.WriteChecked(path, reviewedChange.ManifestPath, reviewedChange.ManifestInfo, reviewedChange.ParentInfo, old, after.Source)
		} else {
			err = manifest.Write(path, old, after.Source)
		}
		if err != nil {
			return result, err
		}
		result.ManifestChanged = true
		fi, statErr := os.Stat(path)
		if statErr != nil {
			return result, statErr
		}
		v.identities[path] = fi
	}
	if s.Verified {
		if err = db.Update(ctx, scope, func(d *state.Data) error { d.Managed = union(d.Managed, data.Managed); return nil }); err != nil {
			return result, err
		}
	}
	if err = checkFiles(v); err != nil {
		return result, err
	}
	registryScope := scope
	if req.Targeted != nil && req.Targeted.ProjectRegistry != nil {
		registryScope = *req.Targeted.ProjectRegistry
	}
	if err = db.Update(ctx, registryScope, func(d *state.Data) error { refreshProjects(d, v.projectRoots); return nil }); err != nil {
		return result, err
	}
	op.Status = "manifest_committed"
	if req.Targeted != nil {
		recordChangeOutcome(&op, result, req)
	}
	if err = db.Record(ctx, scope, op); err != nil {
		return result, err
	}
	for i, id := range promotions {
		if promote, ok := e.Mutator.(promoter); ok {
			if !s.Verified {
				return result, errors.New("inventory unverified before promotion")
			}
			o, err := installOptions(v.entries[id], req, id)
			if err != nil {
				return result, err
			}
			op.Status = "promoting"
			op.Message = id.Name
			if err = db.Record(ctx, scope, op); err != nil {
				return result, err
			}
			progress.Emit(ctx, progress.Event{Action: "Linking", ID: id, Index: i + 1, Total: len(promotions)})
			if err = promote.Promote(ctx, id, o.NoLink); err != nil {
				return result, err
			}
			progress.Emit(ctx, progress.Event{Action: "Linking", ID: id, Index: i + 1, Total: len(promotions), Done: true})
			s, err = e.Observe(ctx)
			if err != nil || !s.Verified || !has(s, id) {
				return result, errors.New("promotion could not be verified")
			}
			if err = db.Update(ctx, scope, func(d *state.Data) error {
				var kept []state.Claim
				for _, c := range d.Claims {
					if c.ID != id {
						kept = append(kept, c)
					}
				}
				d.Claims = kept
				return nil
			}); err != nil {
				return result, err
			}
		}
	}
	for i, a := range p.Install {
		if has(s, a.ID) {
			continue
		}
		if err = checkFiles(v); err != nil {
			return result, err
		}
		opt, optionErr := installOptions(v.entries[a.ID], req, a.ID)
		if optionErr != nil {
			return result, optionErr
		}
		op.Status = "installing"
		op.Message = a.ID.Name
		if err = db.Record(ctx, scope, op); err != nil {
			return result, err
		}
		s, err = e.Observe(ctx)
		if err != nil {
			return result, err
		}
		if !s.Verified {
			return result, errors.New("inventory became unverified before installation")
		}
		if has(s, a.ID) {
			continue
		}
		if err = checkFiles(v); err != nil {
			return result, err
		}
		if a.ID.Kind == model.Cask {
			if err = e.CheckCask(ctx, a.ID); err != nil {
				return result, err
			}
		}
		prev := s
		progress.Emit(ctx, progress.Event{Action: "Installing", ID: a.ID, Index: i + 1, Total: len(p.Install)})
		if err = checkTarget(); err != nil {
			return result, err
		}
		if req.Targeted != nil {
			effect, effectErr := e.installEffect(ctx, req, a.ID)
			if effectErr != nil || !slices.ContainsFunc(reviewedChange.InstallEffects, func(old installEffect) bool { return reflect.DeepEqual(old, effect) }) {
				return result, errors.New("installation recipe or dependencies changed after approval")
			}
		}
		if err = e.Mutator.Install(ctx, a.ID, opt); err != nil {
			return result, fmt.Errorf("install %s: %w", a.ID.Name, err)
		}
		s, err = e.Observe(ctx)
		if err != nil {
			return result, err
		}
		if !s.Verified || !has(s, a.ID) {
			return result, fmt.Errorf("installation could not be verified: %s", a.ID.Name)
		}
		if err = db.Update(ctx, scope, func(d *state.Data) error {
			d.Managed = union(d.Managed, intersection(added(prev, s), closure(s, []model.ID{a.ID})))
			return nil
		}); err != nil {
			return result, err
		}
		result.Snapshot = s
		result.Installed = append(result.Installed, a.ID)
		if req.Targeted != nil {
			recordChangeOutcome(&op, result, req)
			if err = db.Record(ctx, scope, op); err != nil {
				return result, err
			}
		}
		if action, serviceErr := serviceAction(v.entries[a.ID]); serviceErr != nil {
			return result, serviceErr
		} else if action != "" {
			svc, ok := e.Mutator.(serviceMutator)
			if !ok {
				return result, errors.New("service backend unavailable")
			}
			op.Status = "service"
			op.Message = action + " " + a.ID.Name
			if err = db.Record(ctx, scope, op); err != nil {
				return result, err
			}
			if err = svc.Service(ctx, a.ID, action); err != nil {
				return result, fmt.Errorf("service %s: %w", a.ID.Name, err)
			}
		}
		progress.Emit(ctx, progress.Event{Action: "Installing", ID: a.ID, Index: i + 1, Total: len(p.Install), Done: true})
	}
	// Every desired root currently observed, plus its known installed closure, is managed.
	if s.Verified {
		if err = db.Update(ctx, scope, func(d *state.Data) error {
			d.Managed = union(d.Managed, closure(s, enabledRoots(v.ids, e.enabled())))
			return nil
		}); err != nil {
			return result, err
		}
	}
	data, err = load()
	if err != nil {
		return result, err
	}
	p, err = e.viewPlan(s, v, data, req)
	if err != nil {
		return result, err
	}
	if len(p.Install) > 0 {
		return result, errors.New("desired installations still missing; removal postponed")
	}
	// Don't authorize new removals that weren't part of the original reviewed plan.
	for _, a := range p.Remove {
		if !allowed[a.ID] {
			return result, fmt.Errorf("removal plan expanded after installation: %s; rerun apply", a.ID.Name)
		}
	}
	removalTotal := len(p.Remove)
	removedCount := 0
	for len(p.Remove) > 0 {
		a := p.Remove[0]
		if !allowed[a.ID] {
			return result, fmt.Errorf("removal plan changed: %s", a.ID.Name)
		}
		if err = checkFiles(v); err != nil {
			return result, err
		}
		s, err = e.Observe(ctx)
		if err != nil {
			return result, err
		}
		data, err = load()
		if err != nil {
			return result, err
		}
		p, err = e.viewPlan(s, v, data, req)
		if err != nil {
			return result, err
		}
		if len(p.Install) > 0 {
			return result, errors.New("desired installation disappeared; removal postponed")
		}
		if len(p.Remove) == 0 {
			break
		}
		a = p.Remove[0]
		if !allowed[a.ID] {
			return result, fmt.Errorf("removal plan changed: %s", a.ID.Name)
		}
		op.Status = "removing"
		op.Message = a.ID.Name
		if err = db.Record(ctx, scope, op); err != nil {
			return result, err
		}
		if !s.Verified {
			return result, errors.New("inventory became unverified before removal")
		}
		if err = checkFiles(v); err != nil {
			return result, err
		}
		if a.ID.Kind == model.Cask {
			if err = e.CheckCask(ctx, a.ID); err != nil {
				return result, err
			}
		}
		if action, serviceErr := serviceAction(oldView.entries[a.ID]); serviceErr != nil {
			return result, serviceErr
		} else if action != "" {
			svc, ok := e.Mutator.(serviceMutator)
			if !ok {
				return result, errors.New("service backend unavailable")
			}
			if err = svc.Service(ctx, a.ID, "stop"); err != nil {
				return result, fmt.Errorf("stop service %s: %w", a.ID.Name, err)
			}
		}
		if err = checkTarget(); err != nil {
			return result, err
		}
		if req.Targeted != nil && !reviewedChange.matchesRemoval(s, a.ID) {
			return result, errors.New("installed package changed after approval")
		}
		removedCount++
		progress.Emit(ctx, progress.Event{Action: "Removing", ID: a.ID, Index: removedCount, Total: removalTotal})
		if req.Zap && contains(req.Remove, a.ID) {
			z, ok := e.Mutator.(zapper)
			if !ok {
				return result, errors.New("zap backend unavailable")
			}
			err = z.Zap(ctx, a.ID)
		} else if req.Clear && e.Config.StoreSourceBrewExecutable != "" {
			if remover, ok := e.Mutator.(interface {
				RemoveStore(context.Context, model.ID) error
			}); ok {
				err = remover.RemoveStore(ctx, a.ID)
			} else {
				err = e.Mutator.Remove(ctx, a.ID)
			}
		} else {
			err = e.Mutator.Remove(ctx, a.ID)
		}
		if err != nil {
			return result, fmt.Errorf("remove %s: %w", a.ID.Name, err)
		}
		s, err = e.Observe(ctx)
		if err != nil {
			return result, err
		}
		if !s.Verified || has(s, a.ID) {
			return result, fmt.Errorf("removal not verified: %s", a.ID.Name)
		}
		if err = db.Update(ctx, scope, func(d *state.Data) error { d.Managed = without(d.Managed, a.ID); return nil }); err != nil {
			return result, err
		}
		data, err = load()
		if err != nil {
			return result, err
		}
		p, err = e.viewPlan(s, v, data, req)
		if err != nil {
			return result, err
		}
		result.Snapshot = s
		result.Removed = append(result.Removed, a.ID)
		if req.Targeted != nil {
			recordChangeOutcome(&op, result, req)
			if err = db.Record(ctx, scope, op); err != nil {
				return result, err
			}
		}
		progress.Emit(ctx, progress.Event{Action: "Removing", ID: a.ID, Index: removedCount, Total: removalTotal, Done: true})
	}
	if req.Clear {
		present := map[model.ID]bool{}
		for _, pkg := range s.Packages {
			present[pkg.ID] = true
		}
		if err = db.Update(ctx, scope, func(d *state.Data) error {
			// Active/retained/legacy leases protect their IDs (including
			// reservations not installed yet) and must survive store clearing.
			_ = present
			var claims []state.Claim
			for _, c := range d.Claims {
				if present[c.ID] {
					claims = append(claims, c)
				}
			}
			d.Claims = claims
			return nil
		}); err != nil {
			return result, err
		}
	}
	result.Plan = p
	result.Snapshot = s
	result.RequestedRetained = requestedRetained(p, req.Remove)
	if len(p.Blocked) > 0 {
		return result, fmt.Errorf("%d removals blocked by verification or dependency protection", len(p.Blocked))
	}
	if (req.Kind == "apply" || req.Kind == "restore") && !req.Temporary && s.Verified && len(p.Install) == 0 && len(p.Remove) == 0 {
		if err = checkFiles(v); err != nil {
			return result, err
		}
		if err = supersedeInterruptedOperations(ctx, db, scope, op); err != nil {
			return result, err
		}
	}
	return result, nil
}

func supersedeInterruptedOperations(ctx context.Context, db *state.Store, scope state.Scope, current state.Operation) error {
	ops, err := db.History(ctx, scope)
	if err != nil {
		return err
	}
	for _, prev := range ops {
		if prev.ID == current.ID {
			continue
		}
		switch prev.Status {
		case "complete", "failed", "error", "recovered":
			continue
		}
		prev.Status = "recovered"
		prev.Message = fmt.Sprintf("superseded by %s %s", current.Kind, current.ID)
		if err := db.Record(ctx, scope, prev); err != nil {
			return err
		}
	}
	return nil
}
func newID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("op-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
func checkFiles(v desiredView) error {
	for path, expected := range v.files {
		fi, err := os.Stat(path)
		if v.identities[path] == nil {
			if errors.Is(err, os.ErrNotExist) {
				if _, lerr := os.Lstat(path); errors.Is(lerr, os.ErrNotExist) {
					continue
				}
			}
			return fmt.Errorf("manifest appeared during operation: %s", path)
		}
		if err != nil || !os.SameFile(fi, v.identities[path]) {
			return fmt.Errorf("manifest identity changed during operation: %s", path)
		}
		b, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(expected, b) {
			return fmt.Errorf("manifest changed during operation: %s", path)
		}
	}
	return nil
}
func has(s model.Snapshot, id model.ID) bool {
	for _, p := range s.Packages {
		if p.ID == id {
			return true
		}
	}
	return false
}
func added(before, after model.Snapshot) []model.ID {
	var out []model.ID
	for _, p := range after.Packages {
		if !has(before, p.ID) {
			out = append(out, p.ID)
		}
	}
	return out
}
func union(a, b []model.ID) []model.ID {
	out := append([]model.ID(nil), a...)
	seen := map[model.ID]bool{}
	for _, id := range a {
		seen[id] = true
	}
	for _, id := range b {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
func without(a []model.ID, id model.ID) []model.ID {
	out := make([]model.ID, 0, len(a))
	for _, x := range a {
		if x != id {
			out = append(out, x)
		}
	}
	return out
}
func leasePlanConflicts(s model.Snapshot, lease state.Lease, p plan.Plan, promotions []model.ID, installDeps map[model.ID][]model.ID) []model.ID {
	protected := map[model.ID]bool{}
	for _, id := range lease.IDs {
		protected[id] = true
	}
	for _, id := range closure(s, lease.IDs) {
		protected[id] = true
	}
	var conflicts []model.ID
	seen := map[model.ID]bool{}
	add := func(id model.ID) {
		if protected[id] && !seen[id] {
			seen[id] = true
			conflicts = append(conflicts, id)
		}
	}
	for _, a := range p.Install {
		add(a.ID)
		for _, dep := range installDeps[a.ID] {
			add(dep)
		}
	}
	for _, a := range p.Remove {
		add(a.ID)
	}
	for _, id := range promotions {
		add(id)
	}
	return conflicts
}

func closure(s model.Snapshot, roots []model.ID) []model.ID {
	pkgs := map[model.ID]model.Package{}
	for _, p := range s.Packages {
		pkgs[p.ID] = p
	}
	q := append([]model.ID(nil), roots...)
	seen := map[model.ID]bool{}
	var out []model.ID
	for len(q) > 0 {
		id := q[0]
		q = q[1:]
		p, ok := pkgs[id]
		if !ok || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
		q = append(q, p.Dependencies...)
	}
	return out
}
func installOptions(entry manifest.Entry, req Request, id model.ID) (mutate.Options, error) {
	o := mutate.Options{AllowSource: req.AllowSource && id.Kind == model.Formula, Temporary: req.Temporary && id.Kind == model.Formula && contains(req.Add, id)}
	for k, v := range entry.Options {
		switch k {
		case "trusted":
			b, ok := v.(bool)
			if !ok {
				return o, fmt.Errorf("trusted option requires bool")
			}
			o.Trusted = b
		case "link":
			b, ok := v.(bool)
			if !ok {
				return o, fmt.Errorf("link option requires bool")
			}
			o.NoLink = !b
		case "start_service", "restart_service":
			if _, err := serviceAction(entry); err != nil {
				return o, err
			}
		case "id":
			if id.Kind != "mas" {
				return o, fmt.Errorf("unsupported id option for %s", id.Name)
			}
		case "url":
			url, ok := v.(string)
			if !ok {
				return o, fmt.Errorf("tap URL requires a string")
			}
			o.TapURL = url
		default:
			return o, fmt.Errorf("unsupported managed install option %q on %s", k, entry.ID.Name)
		}
	}
	return o, nil
}

func contains(ids []model.ID, id model.ID) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}
func intersection(a, b []model.ID) []model.ID {
	var out []model.ID
	for _, id := range a {
		if contains(b, id) {
			out = append(out, id)
		}
	}
	return out
}
func enabledRoots(ids []model.ID, enabled map[model.Kind]bool) []model.ID {
	var out []model.ID
	for _, id := range ids {
		if enabled[id.Kind] {
			out = append(out, id)
		}
	}
	return out
}

func entryIDs(d manifest.Document) []model.ID {
	var out []model.ID
	for _, e := range d.Entries {
		out = union(out, []model.ID{e.ID})
	}
	return out
}
func refreshProjects(d *state.Data, roots map[string][]model.ID) {
	for i, p := range d.Projects {
		if ids, ok := roots[p.Path]; ok {
			d.Projects[i].Roots = ids
		}
	}
}

func serviceAction(entry manifest.Entry) (string, error) {
	if v, ok := entry.Options["restart_service"]; ok {
		switch fmt.Sprint(v) {
		case "true", "changed":
			return "restart", nil
		case "false":
		default:
			return "", fmt.Errorf("unsupported restart_service option for %s", entry.ID.Name)
		}
	}
	if v, ok := entry.Options["start_service"]; ok {
		b, valid := v.(bool)
		if !valid {
			return "", fmt.Errorf("start_service requires bool")
		}
		if b {
			return "start", nil
		}
	}
	return "", nil
}

func (e Engine) otherScope() state.Scope {
	if e.Config.Backend == model.Homebrew {
		return state.Scope{Backend: model.Malt, Prefix: e.Config.Malt.Prefix}
	}
	return state.Scope{Backend: model.Homebrew, Prefix: e.Config.Brew.Prefix}
}
func (e Engine) loadProtection(ctx context.Context, db *state.Store, scope state.Scope) (state.Data, error) {
	d, err := db.Load(ctx, scope)
	if err != nil {
		return d, err
	}
	other, err := db.Load(ctx, e.otherScope())
	if err != nil {
		return d, err
	}
	return sharedProtection(d, other), nil
}
func sharedProtection(d, other state.Data) state.Data {
	var candidates []model.ID
	candidates = append(candidates, other.Managed...)
	candidates = append(candidates, other.Exempt...)
	for _, p := range other.Projects {
		candidates = append(candidates, p.Roots...)
	}
	for _, c := range other.Claims {
		candidates = append(candidates, c.ID)
	}
	for _, l := range other.Leases {
		candidates = append(candidates, l.IDs...)
	}
	for _, id := range candidates {
		if id.Kind != model.Formula && id.Kind != model.Cask && id.Kind != model.Tap {
			d.Exempt = union(d.Exempt, []model.ID{id})
		}
	}
	return d
}

func (e Engine) resolve(ctx context.Context, s model.Snapshot, id model.ID) (model.ID, error) {
	if e.ResolveID == nil || has(s, id) || id.Kind != model.Formula && id.Kind != model.Cask || strings.Contains(id.Name, "/") {
		return id, nil
	}
	return e.ResolveID(ctx, id)
}
func (e Engine) canonicalView(ctx context.Context, s model.Snapshot, v desiredView) (desiredView, error) {
	entries := map[model.ID]manifest.Entry{}
	var ids []model.ID
	memo := map[model.ID]model.ID{}
	resolve := func(id model.ID) (model.ID, error) {
		if n, ok := memo[id]; ok {
			return n, nil
		}
		n, err := e.resolve(ctx, s, id)
		if err == nil {
			memo[id] = n
		}
		return n, err
	}
	for _, id := range v.ids {
		n, err := resolve(id)
		if err != nil {
			return v, err
		}
		ids = union(ids, []model.ID{n})
		if entry, ok := v.entries[id]; ok {
			if old, exists := entries[n]; exists && !reflect.DeepEqual(old.Options, entry.Options) {
				return v, fmt.Errorf("conflicting alias declarations for %s", n.Name)
			}
			entries[n] = entry
		}
	}
	for path, roots := range v.projectRoots {
		var out []model.ID
		for _, id := range roots {
			n, err := resolve(id)
			if err != nil {
				return v, err
			}
			out = union(out, []model.ID{n})
		}
		v.projectRoots[path] = out
	}
	v.ids = ids
	v.entries = entries
	return v, nil
}
