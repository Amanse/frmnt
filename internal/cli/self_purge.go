package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"frmnt/internal/config"
	"frmnt/internal/githubrelease"
	"frmnt/internal/releaseengine"
	"frmnt/internal/releasemanifest"
	"frmnt/internal/releasestore"
	"frmnt/internal/shim"
)

type selfPurgeShimJournal struct {
	Schema  int              `json:"schema"`
	ShimDir string           `json:"shim_dir"`
	Shims   []selfShimRecord `json:"shims,omitempty"`
}

func selfPurgeShimJournalPath(cfg config.Config) string {
	return filepath.Join(cfg.Paths.State, "self-purge-shims.json")
}

func loadSelfPurgeShimJournal(path, expectedShimDir string) (selfPurgeShimJournal, bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return selfPurgeShimJournal{}, false, nil
	}
	if err != nil {
		return selfPurgeShimJournal{}, false, fmt.Errorf("inspect self-purge shim journal: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return selfPurgeShimJournal{}, false, errors.New("self-purge shim journal is not a regular file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return selfPurgeShimJournal{}, false, err
	}
	var j selfPurgeShimJournal
	if err := json.Unmarshal(raw, &j); err != nil {
		return selfPurgeShimJournal{}, false, fmt.Errorf("parse self-purge shim journal: %w", err)
	}
	if j.Schema != 1 || j.ShimDir == "" {
		return selfPurgeShimJournal{}, false, errors.New("invalid self-purge shim journal")
	}
	if normalizeJournalPath(j.ShimDir) != normalizeJournalPath(expectedShimDir) {
		return selfPurgeShimJournal{}, false, fmt.Errorf("pending self-purge shim journal targets shim directory %q, not %q; rerun with the original paths.data to complete cleanup", j.ShimDir, expectedShimDir)
	}
	return j, true, nil
}

func saveSelfPurgeShimJournal(path string, j selfPurgeShimJournal) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("self-purge shim journal path is not a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".self-purge-shims-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	if err := syncDirFunc(dir); err != nil {
		return fmt.Errorf("sync self-purge shim journal directory: %w", err)
	}
	return nil
}

func removeSelfPurgeShimJournal(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("self-purge shim journal path is not a regular file")
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	if err := syncDirFunc(filepath.Dir(path)); err != nil {
		return fmt.Errorf("sync self-purge shim journal deletion: %w", err)
	}
	return nil
}

// selfPurgeDeclarations reports whether a legacy GitHub self-managed entry is
// still declared or locked in the companion manifest.
func selfPurgeDeclarations(engine releaseengine.Engine) (bool, error) {
	if doc, err := releasemanifest.Load(engine.Companion); err == nil {
		for _, r := range doc.Recipes {
			if r.IsSelf() {
				return true, nil
			}
		}
	} else if !os.IsNotExist(err) {
		return false, err
	}
	if lock, err := releasemanifest.LoadLock(releasemanifest.LockPath(engine.Companion)); err == nil {
		if _, ok := lock.Find(githubrelease.SelfRepository); ok {
			return true, nil
		}
	} else if !os.IsNotExist(err) {
		return false, err
	}
	return false, nil
}

type legacySelfPurgePlan struct {
	DeactivateLegacy bool                         `json:"deactivate_legacy_github,omitempty"`
	Shims            []string                     `json:"shims_removed,omitempty"`
	Purge            releasestore.SelfPurgeResult `json:"purge"`
}

func checkReleaseEngineResult(res releaseengine.Result) error {
	if res.Pending {
		return errors.New("self purge is blocked by a pending release transaction; run frmnt apply --github to recover it first")
	}
	for _, action := range res.Actions {
		if action.Kind == "blocked" || action.Kind == "unresolved" {
			if action.Repo != "" {
				return fmt.Errorf("release %s: %s", action.Repo, action.Reason)
			}
			return errors.New(action.Reason)
		}
	}
	return nil
}

// purgeLegacySelf validates the full projected purge plan (including symlink-
// resolved executable containment, pending release transactions, store
// integrity, leases, deactivation plan, and shim eligibility) BEFORE
// confirmation or any mutation.
func (a App) purgeLegacySelf(ctx context.Context, cfg config.Config, o options) int {
	engine, store, err := a.makeReleaseEngine(cfg, o)
	if err != nil {
		return a.fail(err, 1)
	}
	executable, err := os.Executable()
	if err != nil {
		return a.fail(err, 1)
	}
	resolvedExec, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return a.fail(fmt.Errorf("resolve running executable: %w", err), 1)
	}
	if withinPath(cfg.Paths.Releases, executable) || withinPath(cfg.Paths.Releases, resolvedExec) {
		return a.fail(errors.New("self purge must run from an executable outside the legacy release store (for example the Homebrew tap frmnt)"), 1)
	}

	// Always check pending release transaction state on every purge path
	// without running broad release status, so declared-but-inactive legacy
	// self entries and unrelated unresolved declarations are not rejected.
	hasPending, err := engine.HasPendingTransaction(ctx)
	if err != nil {
		return a.fail(err, 1)
	}
	if hasPending {
		return a.fail(errors.New("self purge is blocked by a pending release transaction; run frmnt apply --github to recover it first"), 1)
	}

	shimDir := filepath.Join(cfg.Paths.Data, "shims")
	shimJournalPath := selfPurgeShimJournalPath(cfg)
	pendingShimJournal, hasPendingShimJournal, err := loadSelfPurgeShimJournal(shimJournalPath, shimDir)
	if err != nil {
		return a.fail(err, 1)
	}

	declared, err := selfPurgeDeclarations(engine)
	if err != nil {
		return a.fail(err, 1)
	}
	active, err := store.Active(ctx)
	if err != nil {
		return a.fail(err, 1)
	}
	activeLegacy := false
	for _, r := range active {
		if r.IsSelf() {
			activeLegacy = true
			break
		}
	}
	needsDeactivate := declared || activeLegacy

	// Preflight the full projected purge state before previewing or mutating.
	var preview releasestore.SelfPurgeResult
	if needsDeactivate {
		deactivateReq := releaseengine.Request{
			Kind:             "uninstall",
			Repo:             githubrelease.SelfRepository,
			DryRun:           true,
			AllowSelf:        true,
			AllowSelfRemoval: true,
		}
		res, err := engine.Run(ctx, deactivateReq)
		if err != nil {
			return a.fail(err, 1)
		}
		if err := checkReleaseEngineResult(res); err != nil {
			return a.fail(err, 1)
		}
		preview, err = store.PreviewSelfPurgeProjected(ctx, resolvedExec)
		if err != nil {
			return a.fail(err, 1)
		}
	} else {
		preview, err = store.PreviewSelfPurge(ctx, resolvedExec)
		if err != nil {
			return a.fail(err, 1)
		}
	}
	discoveredShims, err := selfShims(ctx, cfg, store)
	if err != nil {
		return a.fail(err, 1)
	}
	ownedShims, err := filterExistingOwnedShims(cfg, mergeSelfShims(discoveredShims, pendingShimJournal.Shims))
	if err != nil {
		return a.fail(err, 1)
	}

	empty := !needsDeactivate && !hasPendingShimJournal && len(ownedShims) == 0 && len(preview.Removed) == 0 && len(preview.Archives.Removed) == 0 && !preview.LauncherRemoved && preview.LauncherCopiesRemoved == 0
	if empty {
		if o.JSON {
			return a.writeJSON(preview)
		}
		fmt.Fprintln(a.Out, newStyles(a.Out).dim("No legacy GitHub self-managed recovery files found"))
		return 0
	}

	plan := legacySelfPurgePlan{
		DeactivateLegacy: needsDeactivate,
		Purge:            preview,
	}
	for _, entry := range ownedShims {
		plan.Shims = append(plan.Shims, filepath.Join(shimDir, entry.name))
	}

	if o.DryRun {
		if o.JSON {
			if needsDeactivate {
				return a.writeJSON(plan)
			}
			return a.writeJSON(preview)
		}
		if needsDeactivate {
			fmt.Fprintln(a.Out, "Would deactivate legacy GitHub self installation", githubrelease.SelfRepository)
		}
		for _, p := range plan.Shims {
			fmt.Fprintln(a.Out, "Would remove legacy shim", p)
		}
		if hasPendingShimJournal && len(plan.Shims) == 0 {
			fmt.Fprintln(a.Out, "Would finish syncing legacy shim directory", shimDir)
		}
		a.renderSelfPurge(preview, true)
		return 0
	}

	if !o.Yes {
		if needsDeactivate {
			fmt.Fprintln(a.Out, "Would deactivate legacy GitHub self installation", githubrelease.SelfRepository)
		}
		for _, p := range plan.Shims {
			fmt.Fprintln(a.Out, "Would remove legacy shim", p)
		}
		if hasPendingShimJournal && len(plan.Shims) == 0 {
			fmt.Fprintln(a.Out, "Would finish syncing legacy shim directory", shimDir)
		}
		a.renderSelfPurge(preview, true)
		if !a.confirm("Permanently remove these legacy GitHub frmnt recovery assets?") {
			return a.fail(errors.New("self recovery purge declined"), 1)
		}
	}

	// Execute optional deactivation, durable shim cleanup, and store purge
	// under one transaction lock so there is no gap between deactivation and
	// purge and no silent recovery of unrelated pending transactions.
	var result releasestore.SelfPurgeResult
	err = engine.PurgeSelfTransaction(ctx, needsDeactivate, func() error {
		_, err := store.PreviewSelfPurgeProjected(ctx, resolvedExec)
		return err
	}, func() error {
		if stillDeclared, err := selfPurgeDeclarations(engine); err != nil {
			return err
		} else if stillDeclared {
			return errors.New("legacy frmnt is still declared in companion manifest")
		}
		if _, err := store.PreviewSelfPurge(ctx, resolvedExec); err != nil {
			return err
		}
		lockedShimJournal, hasLockedShimJournal, err := loadSelfPurgeShimJournal(shimJournalPath, shimDir)
		if err != nil {
			return err
		}
		liveOwned, err := selfShims(ctx, cfg, store)
		if err != nil {
			return err
		}
		allShims := mergeSelfShims(liveOwned, lockedShimJournal.Shims)
		ownedToRemove, err := filterExistingOwnedShims(cfg, allShims)
		if err != nil {
			return err
		}
		if len(ownedToRemove) > 0 || hasLockedShimJournal {
			j := selfPurgeShimJournal{
				Schema:  1,
				ShimDir: normalizeJournalPath(shimDir),
			}
			for _, s := range allShims {
				j.Shims = append(j.Shims, selfShimRecord{Name: s.name, Path: s.path, Backend: s.backend})
			}
			if err := saveSelfPurgeShimJournal(shimJournalPath, j); err != nil {
				return err
			}
			for _, entry := range ownedToRemove {
				shimPath := filepath.Join(shimDir, entry.name)
				if _, err := os.Lstat(shimPath); errors.Is(err, os.ErrNotExist) {
					continue
				} else if err != nil {
					return err
				}
				if err := shim.Remove(shimDir, entry.name, entry.path, entry.backend); err != nil {
					return err
				}
			}
			// Durably synchronize the shim directory (or its nearest existing
			// parent if removed) BEFORE purging target generations—even if the
			// recorded shim is already absent or replaced by a new Homebrew shim.
			if err := syncPathOrParentDir(shimDir); err != nil {
				return fmt.Errorf("sync legacy shim directory before purge: %w", err)
			}
		}
		result, err = store.PurgeSelf(ctx, resolvedExec)
		if err != nil {
			return err
		}
		if hasLockedShimJournal || len(ownedToRemove) > 0 {
			if err := removeSelfPurgeShimJournal(shimJournalPath); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return a.fail(err, 1)
	}
	if o.JSON {
		return a.writeJSON(result)
	}
	a.renderSelfPurge(result, false)
	return 0
}

func (a App) renderSelfPurge(result releasestore.SelfPurgeResult, preview bool) {
	verb := "Removed"
	if preview {
		verb = "Would remove"
	}
	for _, r := range result.Removed {
		fmt.Fprintln(a.Out, verb, "self recovery", r.Tag)
	}
	a.renderArchiveCollection(result.Archives, preview)
	if result.LauncherRemoved {
		fmt.Fprintln(a.Out, verb, "standalone launcher")
	}
	if result.LauncherCopiesRemoved > 0 {
		fmt.Fprintln(a.Out, verb, result.LauncherCopiesRemoved, "retired launcher copies")
	}
	if result.HighWater > 0 {
		fmt.Fprintln(a.Out, "Retained signed upgrade high-water sequence", result.HighWater)
	}
}
