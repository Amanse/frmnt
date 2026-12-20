package cli

import (
	"context"
	"fmt"
	"path/filepath"

	"frmnt/internal/config"
	"frmnt/internal/model"
	"frmnt/internal/reconcile"
)

// projectStoreConfig returns the configuration for the dedicated project
// store when one is selected. Ephemeral mode returns separate=false and keeps
// the system store, installing project roots under temporary leases instead.
func frmntStoreConfig(cfg config.Config) config.Config {
	pc := cfg
	pc.Backend = model.Homebrew
	pc.StoreSourceBrewExecutable = cfg.Brew.Executable
	pc.Brew.Prefix = cfg.Paths.Store
	pc.Brew.Executable = filepath.Join(cfg.Paths.Store, "bin", "brew")
	pc.Paths.Brewfile = filepath.Join(cfg.Paths.Data, "project-store.Brewfile")
	pc.Manage.Casks = false
	// The frmnt store is native-only; optional ecosystem managers keep
	// their independent shared stores and are not cleared by gc.
	pc.Manage.AppStore = false
	pc.Manage.VSCode = false
	pc.Manage.Go = false
	pc.Manage.Cargo = false
	pc.Manage.NPM = false
	pc.Manage.UV = false
	pc.Manage.Krew = false
	pc.DerivedProjectStore = true
	return pc
}

func (a App) projectStoreConfig(cfg config.Config) (config.Config, bool, error) {
	switch cfg.ProjectStore {
	case "ephemeral":
		return cfg, false, nil
	case "", "frmnt":
		return frmntStoreConfig(cfg), true, nil
	case "brew", "malt":
		pc := cfg
		pc.Backend = model.Backend(cfg.ProjectStore)
		pc.Paths.Brewfile = filepath.Join(cfg.Paths.Data, "project-store.Brewfile")
		pc.DerivedProjectStore = true
		return pc, true, nil
	default:
		return cfg, false, fmt.Errorf("project_store must be frmnt, ephemeral, brew or malt")
	}
}

func (a App) makeProjectEngine(cfg config.Config) (config.Config, reconcile.Engine, bool, error) {
	pc, separate, err := a.projectStoreConfig(cfg)
	if err != nil || !separate {
		return cfg, reconcile.Engine{}, separate, err
	}
	e, err := a.makeEngine(pc)
	if err != nil {
		return pc, reconcile.Engine{}, true, err
	}
	if pc.StoreSourceBrewExecutable != "" {
		baseInventory := e.Inventory
		e.Inventory = func(c context.Context) (model.Snapshot, error) {
			ready, condition, inspectErr := inspectFrmntStore(cfg)
			if inspectErr != nil {
				return model.Snapshot{}, fmt.Errorf("frmnt store %s (%s): %w", cfg.Paths.Store, condition, inspectErr)
			}
			if !ready {
				return model.Snapshot{
					Backend:  pc.Backend,
					Prefix:   pc.Brew.Prefix,
					Verified: true,
					Packages: []model.Package{},
					Warnings: []string{"frmnt store is not initialized at " + cfg.Paths.Store},
				}, nil
			}
			return baseInventory(c)
		}
		e.Prepare = func(ctx context.Context) error {
			return ensureFrmntStoreForUse(ctx, cfg)
		}
	}
	e.IsolatedProjectStore = true
	return pc, e, true, nil
}
