package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"frmnt/internal/config"
	"frmnt/internal/model"
	"frmnt/internal/releasemanifest"
	"frmnt/internal/releasestore"
	"frmnt/internal/shim"
)

// nativeSelfOwner protects the actual running executable rather than relying
// on a package or executable name that another formula could also use.
func nativeSelfOwner(snapshot model.Snapshot, executable string) (*model.ID, bool) {
	actual, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return nil, withinPath(snapshot.Prefix, executable)
	}
	prefix, err := filepath.EvalSymlinks(snapshot.Prefix)
	if err != nil {
		return nil, withinPath(snapshot.Prefix, actual)
	}
	matched, contained := physicalAncestor(prefix, actual)
	if !contained {
		return nil, false
	}
	relative, err := filepath.Rel(matched, actual)
	if err != nil {
		return nil, true
	}
	parts := strings.Split(relative, string(filepath.Separator))
	if len(parts) < 4 || parts[0] != "Cellar" {
		return nil, true
	}
	var owners []model.ID
	for _, p := range snapshot.Packages {
		if p.ID.Kind != model.Formula || filepath.Base(p.ID.Name) != parts[1] {
			continue
		}
		for _, version := range p.Versions {
			if version == parts[2] {
				owners = append(owners, p.ID)
				break
			}
		}
	}
	if len(owners) != 1 {
		return nil, true
	}
	return &owners[0], false
}

func managedSelfLauncher(ctx context.Context, cfg config.Config, executable string) string {
	if !withinPath(cfg.Paths.Releases, executable) {
		return executable
	}
	companion, err := releasemanifest.CompanionPath(cfg.Paths.Brewfile, cfg.Paths.GithubManifest)
	if err != nil {
		return executable
	}
	store := releaseStore(cfg, companion)
	active, err := store.Active(ctx)
	if err != nil {
		return executable
	}
	for _, r := range active {
		if !r.IsSelf() {
			continue
		}
		candidate, err := store.Executable(r, "frmnt")
		if err == nil && candidate == executable {
			return filepath.Join(store.BinPath(), "frmnt")
		}
	}
	return executable
}

type selfShim struct {
	name, path string
	backend    model.Backend
}

func selfShims(ctx context.Context, cfg config.Config, store releasestore.Store) ([]selfShim, error) {
	dir := filepath.Join(cfg.Paths.Data, "shims")
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	hasFiles := false
	for _, name := range []string{"brew", "malt"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			hasFiles = true
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	if !hasFiles {
		return nil, nil
	}
	targets := []string{filepath.Join(store.BinPath(), "frmnt")}
	versions, err := store.SelfVersions(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range versions {
		p, err := store.Executable(r, "frmnt")
		if err != nil {
			return nil, err
		}
		targets = append(targets, p)
	}
	var result []selfShim
	for _, name := range []string{"brew", "malt"} {
		found := false
		for _, target := range targets {
			for _, backend := range []model.Backend{model.Homebrew, model.Malt} {
				if name == "malt" && backend != model.Malt {
					continue
				}
				matches, err := shim.Owned(dir, name, target, backend)
				if err != nil {
					return nil, fmt.Errorf("inspect frmnt shim: %w", err)
				}
				if matches {
					result = append(result, selfShim{name, target, backend})
					found = true
					break
				}
			}
			if found {
				break
			}
		}
	}
	return result, nil
}

// tapSelfShims finds frmnt-owned shims pointing strictly at the official
// amanse/frmnt/frmnt formula's verified kegs. Prefix-bin and running paths are
// only included after proving ownership by amanse/frmnt/frmnt.
func tapSelfShims(cfg config.Config, snapshot model.Snapshot, running string) ([]selfShim, error) {
	dir := filepath.Join(cfg.Paths.Data, "shims")
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	_, formulaInstalled, versions := findSelfInventory(snapshot)
	if !formulaInstalled {
		return nil, nil
	}
	prefix, err := filepath.EvalSymlinks(snapshot.Prefix)
	if err != nil {
		return nil, err
	}
	var targets []string
	addTarget := func(p string) {
		if p == "" {
			return
		}
		for _, existing := range targets {
			if existing == p {
				return
			}
		}
		targets = append(targets, p)
	}
	for _, ver := range versions {
		kegBin := filepath.Join(prefix, "Cellar", "frmnt", ver, "bin", "frmnt")
		addTarget(kegBin)
		if raw := filepath.Join(snapshot.Prefix, "Cellar", "frmnt", ver, "bin", "frmnt"); raw != kegBin {
			addTarget(raw)
		}
	}
	ownedByOfficialTap := func(candidate string) bool {
		if candidate == "" {
			return false
		}
		owner, uncertain := nativeSelfOwner(snapshot, candidate)
		return !uncertain && owner != nil && *owner == selfFormulaID
	}
	for _, binPath := range []string{
		filepath.Join(snapshot.Prefix, "bin", "frmnt"),
		filepath.Join(prefix, "bin", "frmnt"),
	} {
		if ownedByOfficialTap(binPath) {
			addTarget(binPath)
			if resolved, err := filepath.EvalSymlinks(binPath); err == nil {
				addTarget(resolved)
			}
		}
	}
	if ownedByOfficialTap(running) {
		addTarget(running)
		if resolved, err := filepath.EvalSymlinks(running); err == nil {
			addTarget(resolved)
		}
	}
	var result []selfShim
	for _, name := range []string{"brew", "malt"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return nil, err
		}
		found := false
		for _, target := range targets {
			for _, backend := range []model.Backend{model.Homebrew, model.Malt} {
				if name == "malt" && backend != model.Malt {
					continue
				}
				matches, err := shim.Owned(dir, name, target, backend)
				if err != nil {
					return nil, fmt.Errorf("inspect frmnt shim: %w", err)
				}
				if matches {
					result = append(result, selfShim{name, target, backend})
					found = true
					break
				}
			}
			if found {
				break
			}
		}
	}
	return result, nil
}
