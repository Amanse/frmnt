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
	case "", "ephemeral":
		return cfg, false, nil
	case "brew", "malt":
		pc := cfg
		pc.Backend = model.Backend(cfg.ProjectStore)
		pc.Paths.Brewfile = filepath.Join(cfg.Paths.Data, "project-store.Brewfile")
		return pc, true, nil
	default:
		return cfg, false, fmt.Errorf("project_store must be ephemeral, brew or malt")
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
	e.IsolatedProjectStore = true
	return pc, e, true, nil
}
