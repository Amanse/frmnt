package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"frmnt/internal/config"
	"frmnt/internal/model"
	"frmnt/internal/plan"
	"frmnt/internal/reconcile"
)

type storeStatus struct {
	Store      string          `json:"store"`
	Prefix     string          `json:"prefix"`
	Executable string          `json:"executable"`
	Ready      bool            `json:"ready"`
	Inventory  *model.Snapshot `json:"inventory,omitempty"`
}

// ensureFrmntStore creates the frmnt-owned Homebrew-based store prefix. It
// copies the source brew entrypoint so the prefix resolves to this directory
// and links the source Homebrew library read-only by reference.
func ensureFrmntStore(cfg config.Config) error {
	prefix := cfg.Paths.Store
	if prefix == "" {
		return errors.New("frmnt store path is empty")
	}
	if prefix == cfg.Brew.Prefix || prefix == cfg.Malt.Prefix {
		return errors.New("frmnt store path must differ from backend prefixes")
	}
	source := cfg.Brew.Executable
	resolved, err := filepath.EvalSymlinks(source)
	if err != nil {
		return fmt.Errorf("frmnt store source brew executable unavailable: %w", err)
	}
	st, err := os.Stat(resolved)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("frmnt store source brew executable is not executable: %s", source)
	}
	sourcePrefix := filepath.Dir(filepath.Dir(resolved))
	if sourcePrefix == prefix {
		return errors.New("frmnt store prefix must differ from source Homebrew prefix")
	}
	library := filepath.Join(sourcePrefix, "Library", "Homebrew")
	if _, err := os.Stat(filepath.Join(library, "brew.sh")); err != nil {
		return fmt.Errorf("frmnt store cannot locate Homebrew library at %s: %w", library, err)
	}
	for _, dir := range []string{prefix, filepath.Join(prefix, "bin"), filepath.Join(prefix, "Library", "Taps")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	link := filepath.Join(prefix, "Library", "Homebrew")
	if info, err := os.Lstat(link); err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			if info.IsDir() && storeCloneCheckout(prefix) {
				// A store command that triggered `brew update --auto-update`
				// can clone the full Homebrew repository into the store.
				// Replace that accidental checkout with the intended shared
				// library link while preserving installed Cellar packages.
				if err := cleanupStoreClone(prefix); err != nil {
					return err
				}
				if err := os.Symlink(library, link); err != nil {
					return err
				}
			} else {
				return fmt.Errorf("frmnt store library path exists and is not a symlink: %s", link)
			}
		} else {
			target, err := os.Readlink(link)
			if err != nil {
				return err
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(link), target)
			}
			if filepath.Clean(target) != library {
				return fmt.Errorf("frmnt store library link points elsewhere: %s", link)
			}
		}
	} else if os.IsNotExist(err) {
		if err := os.Symlink(library, link); err != nil {
			return err
		}
	} else {
		return err
	}
	script, err := os.ReadFile(resolved)
	if err != nil {
		return err
	}
	dst := filepath.Join(prefix, "bin", "brew")
	if info, err := os.Lstat(dst); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("frmnt store brew entrypoint must not be a symlink: %s", dst)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("frmnt store brew entrypoint is not a regular file: %s", dst)
		}
		if old, readErr := os.ReadFile(dst); readErr == nil && bytes.Equal(old, script) && info.Mode().Perm()&0111 != 0 {
			return nil
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".brew-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.Write(script); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Chmod(0755); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, dst)
}

// cleanupStoreClone removes accidental Homebrew repository checkout files
// from a store prefix while preserving installed packages and prefix state.
func cleanupStoreClone(prefix string) error {
	if err := os.RemoveAll(filepath.Join(prefix, ".git")); err != nil {
		return err
	}
	libraryDir := filepath.Join(prefix, "Library")
	if err := os.RemoveAll(filepath.Join(libraryDir, "Homebrew")); err != nil {
		return err
	}
	keepRoot := map[string]bool{
		"bin": true, "sbin": true, "Cellar": true, "Caskroom": true, "opt": true,
		"etc": true, "var": true, "share": true, "include": true, "lib": true,
		"libexec": true, "Frameworks": true, "Library": true,
	}
	entries, err := os.ReadDir(prefix)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if keepRoot[entry.Name()] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(prefix, entry.Name())); err != nil {
			return err
		}
	}
	// Library/Homebrew was just removed; keep only the store's Taps directory.
	libraryEntries, err := os.ReadDir(libraryDir)
	if err != nil {
		return err
	}
	for _, entry := range libraryEntries {
		if entry.Name() == "Taps" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(libraryDir, entry.Name())); err != nil {
			return err
		}
	}
	return os.MkdirAll(filepath.Join(libraryDir, "Taps"), 0700)
}

// storeCloneCheckout reports whether the store root contains the Homebrew
// repository checkout created by an accidental `brew update`, rather than the
// intended shared-library store layout.
func storeCloneCheckout(prefix string) bool {
	git := filepath.Join(prefix, ".git")
	if info, err := os.Stat(git); err != nil || !info.IsDir() {
		return false
	}
	config, err := os.ReadFile(filepath.Join(git, "config"))
	if err != nil {
		return false
	}
	return bytes.Contains(config, []byte("github.com/Homebrew/brew")) ||
		bytes.Contains(config, []byte("github.com/homebrew/brew"))
}

func frmntStoreReady(cfg config.Config) bool {
	prefix := cfg.Paths.Store
	if prefix == "" {
		return false
	}
	brew := filepath.Join(prefix, "bin", "brew")
	info, err := os.Lstat(brew)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return false
	}
	link, err := os.Lstat(filepath.Join(prefix, "Library", "Homebrew"))
	if err != nil || link.Mode()&os.ModeSymlink == 0 {
		return false
	}
	taps, err := os.Stat(filepath.Join(prefix, "Library", "Taps"))
	return err == nil && taps.IsDir()
}

func (a App) store(ctx context.Context, cfg config.Config, o options) int {
	if len(o.Args) > 0 && o.Args[0] != "status" && o.Args[0] != "init" {
		return a.fail(errors.New("store supports status or init"), 2)
	}
	action := "status"
	if len(o.Args) == 1 {
		action = o.Args[0]
	}
	if action == "init" {
		if o.DryRun {
			st := newStyles(a.Out)
			fmt.Fprintln(a.Out, st.warning("Would initialize frmnt store"), st.accent(cfg.Paths.Store))
			return 0
		}
		if err := ensureFrmntStore(cfg); err != nil {
			return a.fail(err, 1)
		}
		st := newStyles(a.Out)
		if !o.JSON {
			fmt.Fprintln(a.Out, st.success("✓ frmnt store ready"), st.accent(cfg.Paths.Store))
			return 0
		}
	}
	status := storeStatus{Store: "frmnt", Prefix: cfg.Paths.Store, Executable: filepath.Join(cfg.Paths.Store, "bin", "brew"), Ready: frmntStoreReady(cfg)}
	if status.Ready {
		pc, separate, err := a.projectStoreConfig(cfg)
		if err != nil {
			return a.fail(err, 1)
		}
		if separate {
			e, err := a.makeEngine(pc)
			if err != nil {
				return a.fail(err, 1)
			}
			snapshot, err := e.Observe(ctx)
			if err != nil {
				return a.fail(err, 1)
			}
			status.Inventory = &snapshot
		}
	}
	if o.JSON {
		enc := json.NewEncoder(a.Out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(status); err != nil {
			return a.fail(err, 1)
		}
		return 0
	}
	st := newStyles(a.Out)
	fmt.Fprintf(a.Out, "  %s %s %s\n", st.bold("frmnt store"), st.dim("•"), st.accent(status.Prefix))
	fmt.Fprintf(a.Out, "  %s %s\n", st.bold("Executable"), st.accent(status.Executable))
	if !status.Ready {
		fmt.Fprintln(a.Out, "  "+st.warning("not initialized")+" "+st.dim("— run frmnt store init; project and exec will initialize it on first use"))
		return 0
	}
	if status.Inventory != nil {
		fmt.Fprintf(a.Out, "  %s %s\n", st.success("ready"), st.dim(fmt.Sprintf("· %d installed entries · inventory verified: %t", len(status.Inventory.Packages), status.Inventory.Verified)))
	} else {
		fmt.Fprintln(a.Out, "  "+st.success("ready"))
	}
	return 0
}

// gcStore clears the configured dedicated project/exec store. The frmnt
// store is disposable: project declarations, claims, pins and retained
// leases do not keep packages there across an explicit gc.
func (a App) gcStore(ctx context.Context, cfg config.Config, o options) int {
	pc, pe, separate, err := a.makeProjectEngine(cfg)
	if err != nil {
		return a.fail(err, 1)
	}
	if !separate {
		return 0
	}
	req := reconcile.Request{Kind: "gc", Clear: true, Prune: true}
	if o.DryRun {
		r, err := pe.Preview(ctx, req)
		if err != nil {
			return a.fail(err, 1)
		}
		return a.renderStoreResult(o, pc, r)
	}
	req.Confirm = func(p plan.Plan) error {
		st := newStyles(a.Err)
		for _, v := range p.Remove {
			fmt.Fprintf(a.Err, "%s %s %s %s\n", st.danger("Remove"), st.kind(v.ID.Kind), st.bold(v.ID.Name), st.dim("("+v.Reason+")"))
		}
		label := "frmnt store"
		if pc.ProjectStore != "frmnt" && pc.ProjectStore != "" {
			label = "project store"
		}
		if o.Yes || a.confirm("Empty the "+label+" and remove these packages?") {
			return nil
		}
		return errors.New(label + " cleanup declined")
	}
	runCtx, stopProgress := a.withProgress(ctx, o)
	r, err := pe.Run(runCtx, req)
	stopProgress()
	a.renderStoreResult(o, pc, r)
	if err != nil {
		return a.fail(err, 1)
	}
	return 0
}

func (a App) renderStoreResult(o options, cfg config.Config, r reconcile.Result) int {
	if o.JSON {
		return a.renderResult(o, cfg, r)
	}
	if r.Operation != "" {
		st := newStyles(a.Out)
		if len(r.Removed) > 0 {
			fmt.Fprintln(a.Out, st.success("✓ Cleared frmnt store ("+plural(len(r.Removed), "package", "packages")+")"))
			for _, id := range r.Removed {
				fmt.Fprintf(a.Out, "  %s %s %s\n", st.danger("-"), st.kind(id.Kind), st.bold(id.Name))
			}
			fmt.Fprintln(a.Out)
		}
	}
	store := ""
	if cfg.ProjectStore == "frmnt" || cfg.ProjectStore == "" {
		store = "frmnt"
	}
	report := statusReport{Store: store, Backend: cfg.Backend, Manifest: cfg.Paths.Brewfile, Inventory: r.Snapshot, Plan: &r.Plan}
	if o.File != "" {
		report.Manifest = o.File
	}
	return a.render(o, report)
}
