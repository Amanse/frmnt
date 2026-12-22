package cli

import (
	"context"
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

// Purge is an explicit external-bootstrap operation. Verify the companion
// and lock independently so an inactive but still declared self package is
// not accidentally cleared before its declarative removal.
func selfPurgeDeclarations(engine releaseengine.Engine) error {
	if doc, err := releasemanifest.Load(engine.Companion); err == nil {
		for _, r := range doc.Recipes {
			if r.IsSelf() {
				return errors.New("frmnt is still declared; run self uninstall before purge")
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if lock, err := releasemanifest.LoadLock(releasemanifest.LockPath(engine.Companion)); err == nil {
		if _, ok := lock.Find(githubrelease.SelfRepository); ok {
			return errors.New("frmnt is still locked; run self uninstall before purge")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (a App) purgeSelf(ctx context.Context, cfg config.Config, o options, engine releaseengine.Engine, store releasestore.Store) int {
	executable, err := os.Executable()
	if err != nil {
		return a.fail(err, 1)
	}
	if err = selfPurgeDeclarations(engine); err != nil {
		return a.fail(err, 1)
	}
	preview, err := store.PreviewSelfPurge(ctx, executable)
	if err != nil {
		return a.fail(err, 1)
	}
	if o.DryRun {
		if o.JSON {
			return a.writeJSON(preview)
		}
		a.renderSelfPurge(preview, true)
		return 0
	}
	if !o.Yes {
		a.renderSelfPurge(preview, true)
		if !a.confirm("Permanently remove these inactive verified frmnt recovery assets?") {
			return a.fail(errors.New("self recovery purge declined"), 1)
		}
	}
	var result releasestore.SelfPurgeResult
	err = engine.WithTransactionLock(ctx, func() error {
		if err := selfPurgeDeclarations(engine); err != nil {
			return err
		}
		if _, err := store.PreviewSelfPurge(ctx, executable); err != nil {
			return err
		}
		// Refuse or remove only exact frmnt-owned shims before removing their
		// recovery targets. Other native shims in this directory are untouched.
		owned, err := selfShims(ctx, cfg, store)
		if err != nil {
			return err
		}
		for _, entry := range owned {
			if err = shim.Remove(filepath.Join(cfg.Paths.Data, "shims"), entry.name, entry.path, entry.backend); err != nil {
				return err
			}
		}
		result, err = store.PurgeSelf(ctx, executable)
		return err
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
