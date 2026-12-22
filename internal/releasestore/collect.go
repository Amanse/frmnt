package releasestore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"frmnt/internal/githubrelease"
)

// Collection reports retired generations whose payloads were deleted, and
// those retained by an activation, reservation or self recovery policy.
type Collection struct {
	Removed  []githubrelease.Resolved `json:"removed"`
	Retained []githubrelease.Resolved `json:"retained"`
}

// PreviewCollect is read-only. It reports collectable retired generations in
// Removed as a plan, and leaves the committed index/journal untouched.
func (s Store) PreviewCollect(ctx context.Context) (Collection, error) {
	result := Collection{Removed: []githubrelease.Resolved{}, Retained: []githubrelease.Resolved{}}
	ready, err := s.Inspect()
	if err != nil || !ready {
		return result, err
	}
	lock, err := s.readLock(ctx)
	if err != nil {
		return result, err
	}
	if lock != nil {
		defer lock.Close()
	}
	result, _, err = s.collectionPlan(ctx)
	return result, err
}

// Collect only removes previously active or explicitly retired temporary
// generations. Freshly staged payloads and unrecorded entries are never claimed
// or deleted. The caller serializes collection with its manifest transaction.
func (s Store) Collect(ctx context.Context) (Collection, error) {
	return s.collect(ctx, nil)
}

// CollectSelected restricts automatic removal after a successful reconciliation
// or one-shot execution to the exact target generations. Unrelated cached
// versions remain available until the user explicitly runs collection.
func (s Store) CollectSelected(ctx context.Context, targets []githubrelease.Resolved) (Collection, error) {
	selected := map[string]bool{}
	for _, r := range targets {
		if err := r.Validate(); err != nil {
			return Collection{}, err
		}
		selected[generationKey(r)] = true
	}
	if len(selected) == 0 {
		return Collection{Removed: []githubrelease.Resolved{}, Retained: []githubrelease.Resolved{}}, nil
	}
	return s.collect(ctx, selected)
}

func (s Store) collect(ctx context.Context, selected map[string]bool) (Collection, error) {
	result := Collection{Removed: []githubrelease.Resolved{}, Retained: []githubrelease.Resolved{}}
	ready, err := s.Inspect()
	if err != nil || !ready {
		return result, err
	}
	lock, err := s.lock(ctx)
	if err != nil {
		return result, err
	}
	defer lock.Close()
	if err = s.recoverActivation(); err != nil {
		return result, err
	}
	plan, absent, err := s.collectionPlan(ctx)
	if err != nil {
		return result, err
	}
	for _, r := range plan.Retained {
		if selected == nil || selected[generationKey(r)] {
			result.Retained = append(result.Retained, r)
		}
	}
	for _, r := range plan.Removed {
		if selected != nil && !selected[generationKey(r)] {
			continue
		}
		if err = ctx.Err(); err != nil {
			return result, err
		}
		generation := s.generation(r)
		if _, err = s.Verify(r); err != nil {
			return result, fmt.Errorf("retired generation changed before collection: %w", err)
		}
		// Retire the verified directory atomically before recursive cleanup.
		// An interruption can leave owned quarantine bytes in staging, but
		// cannot leave a half-deleted generation that blocks future activation.
		identity, err := os.Lstat(generation)
		if err != nil {
			return result, err
		}
		quarantine := filepath.Join(s.Root, "staging", "retired-"+generationKey(r))
		if err = renameNoReplace(generation, quarantine); err != nil {
			return result, err
		}
		moved, err := os.Lstat(quarantine)
		if err != nil || !os.SameFile(identity, moved) {
			return result, errors.New("retired generation identity changed during quarantine")
		}
		if err = syncDir(filepath.Dir(generation)); err != nil {
			return result, err
		}
		if err = syncDir(filepath.Dir(quarantine)); err != nil {
			return result, err
		}
		if err = os.RemoveAll(quarantine); err != nil {
			return result, err
		}
		if err = syncDir(filepath.Dir(quarantine)); err != nil {
			return result, err
		}
		result.Removed = append(result.Removed, r)
		if err = s.removeRetirement(r); err != nil {
			return result, err
		}
	}
	for _, r := range absent {
		if selected != nil && !selected[generationKey(r)] {
			continue
		}
		if err = s.removeRetirement(r); err != nil {
			return result, err
		}
	}
	return result, nil
}

func (s Store) removeRetirement(r githubrelease.Resolved) error {
	if err := os.Remove(filepath.Join(s.retiredDir(), generationKey(r)+".json")); err != nil {
		return err
	}
	return syncDir(s.retiredDir())
}

func (s Store) collectionPlan(ctx context.Context) (Collection, []githubrelease.Resolved, error) {
	result := Collection{Removed: []githubrelease.Resolved{}, Retained: []githubrelease.Resolved{}}
	index, _, err := s.loadIndex()
	if err != nil {
		return result, nil, err
	}
	if err = s.verifyIndex(index); err != nil {
		return result, nil, err
	}
	allowed := indexExports(index)
	protected := map[string]bool{}
	for _, r := range index.Packages {
		protected[generationKey(r)] = true
	}
	journal, err := s.loadJournal()
	if err != nil {
		return result, nil, err
	}
	if journal != nil {
		if !equalIndex(index, journal.Before) && !equalIndex(index, journal.After) {
			return result, nil, errors.New("activation journal disagrees with the active index")
		}
		allowed = unionExports(journal.Before, journal.After)
		for _, r := range journal.Before.Packages {
			protected[generationKey(r)] = true
		}
		for _, r := range journal.After.Packages {
			protected[generationKey(r)] = true
		}
	}
	if err = s.preflightLinks(allowed); err != nil {
		return result, nil, err
	}
	for name := range indexExports(index) {
		owned, err := s.linkOwned(name)
		if err != nil {
			return result, nil, err
		}
		if !owned && journal == nil {
			return result, nil, fmt.Errorf("active export %q is missing", name)
		}
	}
	leases, err := s.listLeases()
	if err != nil {
		return result, nil, err
	}
	for _, l := range leases {
		protected[generationKey(l.Release)] = true
	}
	entries, err := os.ReadDir(s.retiredDir())
	if err != nil {
		return result, nil, err
	}
	var absent []githubrelease.Resolved
	for _, entry := range entries {
		if err = ctx.Err(); err != nil {
			return result, nil, err
		}
		var r githubrelease.Resolved
		if err = readMetadata(filepath.Join(s.retiredDir(), entry.Name()), &r); err != nil {
			return result, nil, err
		}
		if err = r.Validate(); err != nil || entry.Name() != generationKey(r)+".json" {
			return result, nil, errors.New("invalid retirement record")
		}
		if r.IsSelf() || protected[generationKey(r)] {
			result.Retained = append(result.Retained, r)
			continue
		}
		if _, err = os.Lstat(s.generation(r)); err == nil {
			if _, err = s.Verify(r); err != nil {
				return result, nil, fmt.Errorf("cannot collect unverified retired generation %s: %w", r.Repo, err)
			}
			result.Removed = append(result.Removed, r)
		} else if os.IsNotExist(err) {
			absent = append(absent, r)
		} else {
			return result, nil, err
		}
	}
	return result, absent, nil
}

// RetireTemporary marks an explicitly staged, verified non-self generation for
// subsequent GC. If the same generation is globally active, it remains active
// and will be retired naturally when the global activation switches.
func (s Store) RetireTemporary(ctx context.Context, r githubrelease.Resolved) error {
	if r.IsSelf() {
		return errors.New("self cannot be retired as temporary")
	}
	ready, err := s.Inspect()
	if err != nil {
		return err
	}
	if !ready {
		return errors.New("release store not initialized")
	}
	lock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = s.recoverActivation(); err != nil {
		return err
	}
	index, _, err := s.loadIndex()
	if err != nil {
		return err
	}
	if _, err = s.Verify(r); err != nil {
		return err
	}
	for _, active := range index.Packages {
		if generationKey(active) == generationKey(r) {
			return nil
		}
	}
	previous, err := newIndex([]githubrelease.Resolved{r})
	if err != nil {
		return err
	}
	return s.recordRetired(previous, index)
}

// SelfVersions returns only verified official generations that were actually
// activated. A merely staged signed candidate is not a known-good rollback.
func (s Store) SelfVersions(ctx context.Context) ([]githubrelease.Resolved, error) {
	ready, err := s.Inspect()
	if err != nil || !ready {
		return nil, err
	}
	lock, err := s.readLock(ctx)
	if err != nil {
		return nil, err
	}
	if lock != nil {
		defer lock.Close()
	}
	index, _, err := s.loadIndex()
	if err != nil {
		return nil, err
	}
	return s.selfHistory(ctx, index)
}

func (s Store) selfHistory(ctx context.Context, index activationIndex) ([]githubrelease.Resolved, error) {
	versions := []githubrelease.Resolved{}
	seen := map[string]bool{}
	add := func(r githubrelease.Resolved) error {
		if !r.IsSelf() || seen[generationKey(r)] {
			return nil
		}
		if _, err := s.Verify(r); err != nil {
			return err
		}
		seen[generationKey(r)] = true
		versions = append(versions, r)
		return nil
	}
	for _, r := range index.Packages {
		if err := add(r); err != nil {
			return nil, err
		}
	}
	entries, err := os.ReadDir(s.retiredDir())
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		var r githubrelease.Resolved
		if err = readMetadata(filepath.Join(s.retiredDir(), entry.Name()), &r); err != nil {
			return nil, err
		}
		if err = r.Validate(); err != nil || entry.Name() != generationKey(r)+".json" {
			return nil, errors.New("invalid retirement record")
		}
		if err = add(r); err != nil {
			return nil, err
		}
	}
	// The active index may have switched before its retirement records were
	// published. Its previous self generation is still a known activation.
	j, err := s.loadJournal()
	if err != nil {
		return nil, err
	}
	if j != nil && equalIndex(index, j.After) {
		for _, r := range j.Before.Packages {
			if err = add(r); err != nil {
				return nil, err
			}
		}
	}
	sort.Slice(versions, func(i, j int) bool {
		if versions[i].SelfSequence() != versions[j].SelfSequence() {
			return versions[i].SelfSequence() > versions[j].SelfSequence()
		}
		return strings.Compare(generationKey(versions[i]), generationKey(versions[j])) < 0
	})
	return versions, nil
}

func sameSelfAsset(a, b githubrelease.Resolved) bool {
	return a.Repo == b.Repo && a.RepositoryID == b.RepositoryID && a.Tag == b.Tag && a.ReleaseID == b.ReleaseID && a.AssetID == b.AssetID && a.Asset == b.Asset && a.Size == b.Size && a.SHA256 == b.SHA256 && a.SelfSequence() == b.SelfSequence()
}

func (s Store) checkSelfSequence(ctx context.Context, index activationIndex, next githubrelease.Resolved, rollback bool) error {
	history, err := s.selfHistory(ctx, index)
	if err != nil {
		return err
	}
	if rollback {
		for _, r := range history {
			if sameSelfAsset(r, next) {
				return nil
			}
		}
		return errors.New("self rollback target is not a known previously activated release")
	}
	// An authorized rollback may lower the current version, but ordinary
	// upgrade still cannot silently downgrade below the known high-water mark.
	for _, r := range history {
		if next.SelfSequence() < r.SelfSequence() {
			return errors.New("self activation would replay an older signed release sequence")
		}
		if next.SelfSequence() == r.SelfSequence() && !sameSelfAsset(next, r) {
			return errors.New("conflicting official release at an already activated sequence")
		}
	}
	return nil
}
