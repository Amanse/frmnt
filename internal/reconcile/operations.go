package reconcile

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"frmnt/internal/state"
)

// WithState serializes explicit local state changes with reconciliation and
// first clears leases whose recorded process has exited.
func (e Engine) WithState(ctx context.Context, fn func(*state.Store, state.Scope) error) error {
	return e.withStateDb(ctx, true, fn)
}
func (e Engine) ReadState(ctx context.Context) (state.Data, error) {
	return state.LoadReadOnly(ctx, e.StatePath(), e.Scope())
}
func (e Engine) Init(ctx context.Context) error {
	return e.WithState(ctx, func(_ *state.Store, _ state.Scope) error {
		p := e.Config.Paths.Brewfile
		if _, err := manifest.Load(p); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("cannot initialize existing manifest path %s", p)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			return err
		}
		return manifest.Write(p, nil, []byte{})
	})
}
func projectPath(path string) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(p); err == nil && fi.IsDir() {
		p = filepath.Join(p, "Brewfile")
	}
	return filepath.Clean(p), nil
}
func (e Engine) RegisterProject(ctx context.Context, path string) error {
	p, err := projectPath(path)
	if err != nil {
		return err
	}
	if p == e.Config.Paths.Brewfile {
		return errors.New("global manifest is already managed")
	}
	d, err := manifest.Load(p)
	if err != nil {
		return err
	}
	var roots []model.ID
	for _, entry := range d.Entries {
		roots = union(roots, []model.ID{entry.ID})
	}
	return e.WithState(ctx, func(db *state.Store, s state.Scope) error {
		return db.Update(ctx, s, func(data *state.Data) error {
			for i, project := range data.Projects {
				if project.Path == p {
					data.Projects[i].Roots = roots
					return nil
				}
			}
			data.Projects = append(data.Projects, state.Project{Path: p, Roots: roots})
			return nil
		})
	})
}
func (e Engine) RemoveProject(ctx context.Context, path string) error {
	p, err := projectPath(path)
	if err != nil {
		return err
	}
	return e.WithState(ctx, func(db *state.Store, s state.Scope) error {
		return db.Update(ctx, s, func(data *state.Data) error {
			for i, project := range data.Projects {
				if project.Path == p {
					data.Projects = append(data.Projects[:i], data.Projects[i+1:]...)
					return nil
				}
			}
			return fmt.Errorf("project not registered: %s", p)
		})
	})
}
func (e Engine) Project(ctx context.Context, dir string) (state.Project, error) {
	d, err := e.ReadState(ctx)
	if err != nil {
		return state.Project{}, err
	}
	p, err := filepath.Abs(dir)
	if err != nil {
		return state.Project{}, err
	}
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		p = filepath.Dir(p)
	}
	for {
		for _, project := range d.Projects {
			if filepath.Dir(project.Path) == p {
				return project, nil
			}
		}
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	return state.Project{}, errors.New("no registered project in this directory")
}
func (e Engine) Reserve(ctx context.Context, ids []model.ID, pid int, start string) (string, error) {
	return e.reserve(ctx, ids, pid, start, false)
}

// ReserveRetained records an execution reservation that is protected from the
// moment it is created, so a wrapper crash before child completion cannot make
// its package closure look stale.
func (e Engine) ReserveRetained(ctx context.Context, ids []model.ID, pid int, start string) (string, error) {
	return e.reserve(ctx, ids, pid, start, true)
}

func (e Engine) reserve(ctx context.Context, ids []model.ID, pid int, start string, retained bool) (string, error) {
	token := newID()
	err := e.WithState(ctx, func(db *state.Store, s state.Scope) error {
		return db.Update(ctx, s, func(d *state.Data) error {
			d.Leases = append(d.Leases, state.Lease{Token: token, IDs: union(nil, ids), PID: pid, ProcessStart: start, Started: e.now(), Retained: retained, FormatVersion: 1})
			return nil
		})
	})
	return token, err
}

// RetainLease marks a lease as explicitly retained because an execution may
// have background descendants. Retained leases are never auto-reaped.
func (e Engine) RetainLease(ctx context.Context, token string) error {
	return e.withStateDb(ctx, false, func(db *state.Store, s state.Scope) error {
		return db.Update(ctx, s, func(d *state.Data) error {
			for i := range d.Leases {
				if d.Leases[i].Token == token {
					d.Leases[i].Retained = true
					return nil
				}
			}
			return fmt.Errorf("lease not found: %s", token)
		})
	})
}
func (e Engine) ExtendLease(ctx context.Context, token string, snapshot model.Snapshot) error {
	scope := e.Scope()
	if !snapshot.Verified || snapshot.Backend != scope.Backend || snapshot.Prefix != scope.Prefix {
		return errors.New("cannot extend lease from unverified or foreign inventory")
	}
	return e.WithState(ctx, func(db *state.Store, s state.Scope) error {
		return db.Update(ctx, s, func(d *state.Data) error {
			for i, l := range d.Leases {
				if l.Token == token {
					for _, id := range l.IDs {
						if !has(snapshot, id) {
							return fmt.Errorf("leased package missing: %s", id.Name)
						}
					}
					ids := closure(snapshot, l.IDs)
					for _, p := range snapshot.Packages {
						if contains(ids, p.ID) && p.ID.Kind == model.Formula && !p.DependenciesComplete {
							return fmt.Errorf("unknown dependencies for lease: %s", p.ID.Name)
						}
					}
					d.Leases[i].IDs = union(l.IDs, ids)
					return nil
				}
			}
			return fmt.Errorf("lease not found: %s", token)
		})
	})
}
func (e Engine) Release(ctx context.Context, token string, cache []model.ID) error {
	// Release must still find a stale lease so explicit cleanup can report
	// success rather than pruning it out from under the targeted token.
	return e.withStateDb(ctx, false, func(db *state.Store, s state.Scope) error {
		return db.Update(ctx, s, func(d *state.Data) error {
			found := false
			for i, l := range d.Leases {
				if l.Token == token {
					d.Leases = append(d.Leases[:i], d.Leases[i+1:]...)
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("lease not found: %s", token)
			}
			for _, id := range cache {
				expiry := e.now().Add(7 * 24 * time.Hour)
				match := false
				for i, c := range d.Claims {
					if c.ID == id {
						if c.Expires.Before(expiry) {
							d.Claims[i].Expires = expiry
						}
						match = true
						break
					}
				}
				if !match {
					d.Claims = append(d.Claims, state.Claim{ID: id, Expires: expiry})
				}
			}
			return nil
		})
	})
}
func (e Engine) DesiredRoots(ctx context.Context) ([]model.ID, error) {
	d, err := e.ReadState(ctx)
	if err != nil {
		return nil, err
	}
	return e.DesiredRootsWithData(ctx, d)
}
func (e Engine) DesiredRootsWithData(ctx context.Context, d state.Data) ([]model.ID, error) {
	doc, err := manifest.Load(e.Config.Paths.Brewfile)
	if err != nil {
		return nil, err
	}
	v, err := e.desired(e.Config.Paths.Brewfile, doc, d)
	if err != nil {
		return nil, err
	}
	snapshot, err := e.Observe(ctx)
	if err != nil {
		return nil, err
	}
	v, err = e.canonicalView(ctx, snapshot, v)
	if err != nil {
		return nil, err
	}
	ids := union(nil, enabledRoots(v.ids, e.enabled()))
	sort.Slice(ids, func(i, j int) bool {
		if ids[i].Kind != ids[j].Kind {
			return ids[i].Kind < ids[j].Kind
		}
		return ids[i].Name < ids[j].Name
	})
	return ids, nil
}
func (e Engine) DesiredServiceWithData(ctx context.Context, d state.Data, id model.ID) (string, error) {
	doc, err := manifest.Load(e.Config.Paths.Brewfile)
	if err != nil {
		return "", err
	}
	v, err := e.desired(e.Config.Paths.Brewfile, doc, d)
	if err != nil {
		return "", err
	}
	snapshot, err := e.Observe(ctx)
	if err != nil {
		return "", err
	}
	v, err = e.canonicalView(ctx, snapshot, v)
	if err != nil {
		return "", err
	}
	return serviceAction(v.entries[id])
}
func (e Engine) MoveProject(ctx context.Context, oldPath, newPath string) error {
	old, err := projectPath(oldPath)
	if err != nil {
		return err
	}
	next, err := projectPath(newPath)
	if err != nil {
		return err
	}
	doc, err := manifest.Load(next)
	if err != nil {
		return err
	}
	roots := entryIDs(doc)
	return e.WithState(ctx, func(db *state.Store, s state.Scope) error {
		return db.Update(ctx, s, func(d *state.Data) error {
			for _, p := range d.Projects {
				if p.Path == next && next != old {
					return errors.New("destination already registered")
				}
			}
			for i, p := range d.Projects {
				if p.Path == old {
					d.Projects[i] = state.Project{Path: next, Roots: roots}
					return nil
				}
			}
			return fmt.Errorf("project not registered: %s", old)
		})
	})
}
