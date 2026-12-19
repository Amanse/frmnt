package cli

import (
	"fmt"
	"path/filepath"

	"frmnt/internal/config"
	"frmnt/internal/model"
	"frmnt/internal/reconcile"
)

// projectStoreConfig returns the configuration for the dedicated project
// store when one is selected. Ephemeral mode returns separate=false and keeps
// the system store, installing project roots under temporary leases instead.
func (a App) projectStoreConfig(cfg config.Config) (config.Config, bool, error) {
	switch cfg.ProjectStore {
	case "ephemeral":
		return cfg, false, nil
	case "", "frmnt":
		pc := cfg
		pc.Backend = model.Homebrew
		pc.StoreSourceBrewExecutable = cfg.Brew.Executable
		pc.Brew.Prefix = cfg.Paths.Store
		pc.Brew.Executable = filepath.Join(cfg.Paths.Store, "bin", "brew")
		pc.Paths.Brewfile = filepath.Join(cfg.Paths.Data, "project-store.Brewfile")
		// The frmnt store is native-only; optional ecosystem managers keep
		// their independent shared stores and are not cleared by gc.
		pc.Manage.AppStore = false
		pc.Manage.VSCode = false
		pc.Manage.Go = false
		pc.Manage.Cargo = false
		pc.Manage.NPM = false
		pc.Manage.UV = false
		pc.Manage.Krew = false
		return pc, true, nil
	case "brew", "malt":
		pc := cfg
		pc.Backend = model.Backend(cfg.ProjectStore)
		pc.Paths.Brewfile = filepath.Join(cfg.Paths.Data, "project-store.Brewfile")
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
	if pc.ProjectStore == "" || pc.ProjectStore == "frmnt" {
		if err := ensureFrmntStore(cfg); err != nil {
			return pc, reconcile.Engine{}, true, err
		}
	}
	e, err := a.makeEngine(pc)
	if err != nil {
		return pc, reconcile.Engine{}, true, err
	}
	e.IsolatedProjectStore = true
	return pc, e, true, nil
}
