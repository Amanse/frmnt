package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"frmnt/internal/config"
	"frmnt/internal/model"
	"frmnt/internal/plan"
	"frmnt/internal/reconcile"
	"frmnt/internal/state"
)

type storeStatus struct {
	Store      string          `json:"store"`
	Prefix     string          `json:"prefix"`
	Executable string          `json:"executable"`
	Ready      bool            `json:"ready"`
	Condition  string          `json:"condition,omitempty"`
	Inventory  *model.Snapshot `json:"inventory,omitempty"`
}

const (
	frmntStoreMarkerName    = ".frmnt-store"
	frmntStoreMarkerContent = "frmnt dedicated store v1\n"
)

type storeLayout struct {
	prefix     string // clean configured prefix
	physical   string // symlink-resolved physical prefix
	source     string // resolved source brew executable
	sourceRoot string
	library    string // resolved source Homebrew library directory
}

// resolvePhysicalPath resolves symlinks in the longest existing prefix of p,
// then appends the remaining path components. It performs no writes.
func resolvePhysicalPath(p string) (string, error) {
	p = filepath.Clean(p)
	cur := p
	var rest []string
	for {
		if _, err := os.Lstat(cur); err == nil {
			resolved, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			for i := len(rest) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, rest[i])
			}
			return filepath.Clean(resolved), nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("cannot resolve path %s", p)
		}
		rest = append(rest, filepath.Base(cur))
		cur = parent
	}
}

// pathContains also compares existing ancestors by file identity. EvalSymlinks
// alone does not normalize case or Unicode aliases on macOS volumes.
func pathContains(root, path string) (bool, error) {
	rel, err := filepath.Rel(root, path)
	if err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
		return true, nil
	}
	rootInfo, err := os.Stat(root)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err == nil && os.SameFile(rootInfo, info) {
			return true, nil
		}
		if err != nil && !os.IsNotExist(err) {
			return false, err
		}
		if filepath.Dir(current) == current {
			return false, nil
		}
	}
}

func pathsOverlap(a, b string) (bool, error) {
	contains, err := pathContains(a, b)
	if contains || err != nil {
		return contains, err
	}
	return pathContains(b, a)
}

func storeLayoutFor(cfg config.Config) (storeLayout, error) {
	var layout storeLayout
	prefix := cfg.Paths.Store
	if prefix == "" {
		return layout, errors.New("frmnt store path is empty")
	}
	if !filepath.IsAbs(prefix) || filepath.Clean(prefix) != prefix || strings.ContainsRune(prefix, '\x00') {
		return layout, fmt.Errorf("frmnt store path must be a clean absolute path: %s", prefix)
	}
	if prefix == cfg.Brew.Prefix || prefix == cfg.Malt.Prefix {
		return layout, errors.New("frmnt store path must differ from backend prefixes")
	}
	if prefix == string(filepath.Separator) {
		return layout, errors.New("frmnt store path cannot be root")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && prefix == filepath.Clean(home) {
		return layout, errors.New("frmnt store path cannot be the home directory")
	}
	source := cfg.Brew.Executable
	resolved, err := filepath.EvalSymlinks(source)
	if err != nil {
		return layout, fmt.Errorf("frmnt store source brew executable unavailable: %w", err)
	}
	st, err := os.Stat(resolved)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
		return layout, fmt.Errorf("frmnt store source brew executable is not executable: %s", source)
	}
	sourceRoot, err := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(resolved)))
	if err != nil {
		return layout, fmt.Errorf("frmnt store source prefix unavailable: %w", err)
	}
	library := filepath.Join(sourceRoot, "Library", "Homebrew")
	libInfo, err := os.Stat(filepath.Join(library, "brew.sh"))
	if err != nil || !libInfo.Mode().IsRegular() {
		return layout, fmt.Errorf("frmnt store cannot locate Homebrew library at %s: %w", library, err)
	}
	if sourceRoot == prefix {
		return layout, errors.New("frmnt store prefix must differ from source Homebrew prefix")
	}
	if info, err := os.Lstat(prefix); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return layout, fmt.Errorf("frmnt store path must not be a symlink: %s", prefix)
	} else if err != nil && !os.IsNotExist(err) {
		return layout, err
	}
	physical, err := resolvePhysicalPath(prefix)
	if err != nil {
		return layout, fmt.Errorf("resolve frmnt store path: %w", err)
	}
	// Reject physical aliases or nesting with native prefixes and sensitive roots.
	for _, candidate := range []string{sourceRoot, library, cfg.Brew.Prefix, cfg.Malt.Prefix, cfg.Paths.Brewfile, cfg.Paths.State, cfg.Paths.Config} {
		sensitivePath, err := resolvePhysicalPath(candidate)
		if err != nil {
			return layout, fmt.Errorf("resolve protected path %s: %w", candidate, err)
		}
		overlap, err := pathsOverlap(physical, sensitivePath)
		if err != nil {
			return layout, err
		}
		if overlap {
			return layout, fmt.Errorf("frmnt store path overlaps protected path %s", sensitivePath)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		contains, err := pathContains(physical, home)
		if err != nil {
			return layout, err
		}
		if contains {
			return layout, errors.New("frmnt store path cannot contain the home directory")
		}
	}
	layout = storeLayout{prefix: prefix, physical: physical, source: resolved, sourceRoot: sourceRoot, library: library}
	return layout, nil
}

func readStoreMarker(prefix string) (bool, error) {
	path := filepath.Join(prefix, frmntStoreMarkerName)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, fmt.Errorf("frmnt store ownership marker is not a regular file: %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	if string(data) != frmntStoreMarkerContent {
		return false, fmt.Errorf("frmnt store ownership marker is invalid: %s", path)
	}
	return true, nil
}

func writeStoreMarker(prefix string) error {
	path := filepath.Join(prefix, frmntStoreMarkerName)
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("frmnt store ownership marker is not a regular file: %s", path)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.CreateTemp(prefix, ".frmnt-store-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.WriteString(frmntStoreMarkerContent); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func storeCloneCheckout(prefix string) bool {
	git := filepath.Join(prefix, ".git")
	info, err := os.Lstat(git)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	config, err := os.ReadFile(filepath.Join(git, "config"))
	if err != nil {
		return false
	}
	return bytes.Contains(config, []byte("github.com/Homebrew/brew")) ||
		bytes.Contains(config, []byte("github.com/homebrew/brew"))
}

func libraryLooksHomebrew(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	brewSh, err := os.Stat(filepath.Join(path, "brew.sh"))
	return err == nil && brewSh.Mode().IsRegular()
}

// cleanupStoreClone moves an accidental checkout into a recoverable backup,
// preserving even untracked files and leaving installed Cellar packages alone.
func cleanupStoreClone(prefix string) error {
	if info, err := os.Lstat(prefix); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("frmnt store prefix must be a real directory for repair")
	}
	if !storeCloneCheckout(prefix) {
		return errors.New("frmnt store does not contain a recognized Homebrew checkout")
	}
	libraryDir := filepath.Join(prefix, "Library")
	link := filepath.Join(libraryDir, "Homebrew")
	if !libraryLooksHomebrew(link) {
		return fmt.Errorf("frmnt store library path is not a repairable Homebrew checkout: %s", link)
	}
	backup, err := os.MkdirTemp(prefix, ".frmnt-repair-")
	if err != nil {
		return err
	}
	savedLibrary := filepath.Join(backup, "Homebrew")
	if err := os.Rename(link, savedLibrary); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(prefix, ".git"), filepath.Join(backup, ".git")); err != nil {
		return errors.Join(err, os.Rename(savedLibrary, link))
	}
	return nil
}

func samePhysicalTarget(link, expected string) (bool, error) {
	target, err := os.Readlink(link)
	if err != nil {
		return false, err
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(link), target)
	}
	target = filepath.Clean(target)
	if target == filepath.Clean(expected) {
		return true, nil
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return false, nil
	}
	resolvedExpected, err := filepath.EvalSymlinks(expected)
	if err != nil {
		return false, nil
	}
	return resolvedTarget == resolvedExpected, nil
}

func ensureStoreDirs(prefix string) error {
	for _, dir := range []string{prefix, filepath.Join(prefix, "bin"), filepath.Join(prefix, "Library"), filepath.Join(prefix, "Library", "Taps")} {
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(dir, 0700); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("frmnt store path must be a real directory: %s", dir)
		}
	}
	return nil
}

// These are native write destinations. A symlink at one of these roots could
// redirect a brew mutation into a system installation or user configuration.
func validateStoreWritableDirs(prefix string) error {
	for _, name := range []string{"bin", "sbin", "Cellar", "Caskroom", "opt", "etc", "var", "share", "include", "lib", "libexec", "Frameworks", "Library", "Library/Taps", "config", "config/homebrew"} {
		path := filepath.Join(prefix, name)
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("frmnt store write directory must be a real directory: %s", path)
		}
	}
	return nil
}

func writeStoreBrew(layout storeLayout) error {
	script, err := os.ReadFile(layout.source)
	if err != nil {
		return err
	}
	dst := filepath.Join(layout.prefix, "bin", "brew")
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

// ensureFrmntStore creates or explicitly repairs the frmnt-owned store prefix.
// Existing unowned directories and accidental clones are never modified unless
// the caller selected the explicit store-init path.
func ensureFrmntStore(cfg config.Config) error {
	return ensureFrmntStoreMode(context.Background(), cfg, true)
}

// ensureFrmntStoreForUse provisions a previously absent store before an
// authorized mutation. Existing unowned or damaged stores require explicit
// `frmnt store init` repair instead of implicit destructive changes.
func ensureFrmntStoreForUse(ctx context.Context, cfg config.Config) error {
	return ensureFrmntStoreMode(ctx, cfg, false)
}

func ensureFrmntStoreMode(ctx context.Context, cfg config.Config, explicit bool) error {
	layout, err := storeLayoutFor(cfg)
	if err != nil {
		return err
	}
	lock, err := state.Acquire(ctx, filepath.Join(cfg.Paths.State, "store.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	layout, err = storeLayoutFor(cfg)
	if err != nil {
		return err
	}
	rootInfo, rootErr := os.Lstat(layout.prefix)
	if rootErr != nil && !os.IsNotExist(rootErr) {
		return rootErr
	}
	if rootErr != nil {
		if err := os.MkdirAll(filepath.Dir(layout.prefix), 0700); err != nil {
			return err
		}
		if err := os.Mkdir(layout.prefix, 0700); err != nil {
			return err
		}
		if err := writeStoreMarker(layout.prefix); err != nil {
			return err
		}
	} else {
		if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
			return fmt.Errorf("frmnt store path must be a real directory: %s", layout.prefix)
		}
		if err := validateStoreWritableDirs(layout.prefix); err != nil {
			return err
		}
		marked, err := readStoreMarker(layout.prefix)
		if err != nil {
			return err
		}
		if !marked {
			if !explicit {
				return fmt.Errorf("frmnt store path exists but is not owned by frmnt (missing marker): %s; run frmnt store init", layout.prefix)
			}
			entries, err := os.ReadDir(layout.prefix)
			if err != nil {
				return err
			}
			recognized := len(entries) == 0
			link := filepath.Join(layout.prefix, "Library", "Homebrew")
			if info, err := os.Lstat(link); err == nil {
				if info.Mode()&os.ModeSymlink != 0 {
					if same, _ := samePhysicalTarget(link, layout.library); same {
						recognized = true
					} else {
						return fmt.Errorf("frmnt store library link points elsewhere: %s", link)
					}
				} else if info.IsDir() && storeCloneCheckout(layout.prefix) && libraryLooksHomebrew(link) {
					recognized = true
				} else if !info.IsDir() || !storeCloneCheckout(layout.prefix) {
					return fmt.Errorf("frmnt store library path exists and is not a symlink: %s", link)
				}
			}
			brew := filepath.Join(layout.prefix, "bin", "brew")
			if info, err := os.Lstat(brew); err == nil {
				if info.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("frmnt store brew entrypoint must not be a symlink: %s", brew)
				}
				if !info.Mode().IsRegular() {
					return fmt.Errorf("frmnt store brew entrypoint is not a regular file: %s", brew)
				}
			}
			if !recognized {
				return fmt.Errorf("frmnt store path is not empty or a recognized frmnt store layout: %s", layout.prefix)
			}
			if err := writeStoreMarker(layout.prefix); err != nil {
				return err
			}
		}
	}
	// Validate owned/recognized layout structure before any mutation.
	if err := ensureStoreDirs(layout.prefix); err != nil {
		return err
	}
	if _, err := readStoreMarker(layout.prefix); err != nil {
		return err
	}
	link := filepath.Join(layout.prefix, "Library", "Homebrew")
	if info, err := os.Lstat(link); err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			if info.IsDir() && storeCloneCheckout(layout.prefix) {
				if !explicit {
					return fmt.Errorf("frmnt store contains an accidental Homebrew checkout at %s; run frmnt store init to repair it", link)
				}
				if err := cleanupStoreClone(layout.prefix); err != nil {
					return err
				}
				if err := os.Symlink(layout.library, link); err != nil {
					return err
				}
			} else {
				return fmt.Errorf("frmnt store library path exists and is not a symlink: %s", link)
			}
		} else {
			same, err := samePhysicalTarget(link, layout.library)
			if err != nil {
				return err
			}
			if !same {
				return fmt.Errorf("frmnt store library link points elsewhere: %s", link)
			}
		}
	} else if os.IsNotExist(err) {
		if err := os.Symlink(layout.library, link); err != nil {
			return err
		}
	} else {
		return err
	}
	if err := writeStoreBrew(layout); err != nil {
		return err
	}
	configDir := filepath.Join(layout.prefix, "config")
	info, err := os.Lstat(configDir)
	if os.IsNotExist(err) {
		if err := os.Mkdir(configDir, 0700); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("frmnt store config path must be a real directory: %s", configDir)
	}
	return nil
}

// inspectFrmntStore reports whether the configured store is ready without
// creating or repairing anything. An absent store is reported separately from
// a damaged store.
func inspectFrmntStore(cfg config.Config) (bool, string, error) {
	layout, err := storeLayoutFor(cfg)
	if err != nil {
		return false, "", err
	}
	info, err := os.Lstat(layout.prefix)
	if errors.Is(err, os.ErrNotExist) {
		return false, "not initialized", nil
	}
	if err != nil {
		return false, "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, "damaged", fmt.Errorf("frmnt store path must be a real directory: %s", layout.prefix)
	}
	if err := validateStoreWritableDirs(layout.prefix); err != nil {
		return false, "damaged", err
	}
	marked, err := readStoreMarker(layout.prefix)
	if err != nil {
		return false, "damaged", err
	}
	if !marked {
		return false, "unowned", fmt.Errorf("frmnt store path exists but is not owned by frmnt (missing marker): %s; run frmnt store init", layout.prefix)
	}
	for _, dir := range []string{filepath.Join(layout.prefix, "bin"), filepath.Join(layout.prefix, "Library"), filepath.Join(layout.prefix, "Library", "Taps")} {
		st, err := os.Lstat(dir)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return false, "damaged", fmt.Errorf("frmnt store layout is incomplete: %s", dir)
		}
	}
	link := filepath.Join(layout.prefix, "Library", "Homebrew")
	linkInfo, err := os.Lstat(link)
	if err != nil {
		return false, "damaged", fmt.Errorf("frmnt store library link is missing: %s", link)
	}
	if linkInfo.Mode()&os.ModeSymlink == 0 {
		if storeCloneCheckout(layout.prefix) && libraryLooksHomebrew(link) {
			return false, "needs repair", fmt.Errorf("frmnt store contains an accidental Homebrew checkout; run frmnt store init to repair it")
		}
		return false, "damaged", fmt.Errorf("frmnt store library path is not a symlink: %s", link)
	}
	same, err := samePhysicalTarget(link, layout.library)
	if err != nil || !same {
		return false, "damaged", fmt.Errorf("frmnt store library link points elsewhere: %s", link)
	}
	brew := filepath.Join(layout.prefix, "bin", "brew")
	brewInfo, err := os.Lstat(brew)
	if err != nil || brewInfo.Mode()&os.ModeSymlink != 0 || !brewInfo.Mode().IsRegular() || brewInfo.Mode().Perm()&0111 == 0 {
		return false, "damaged", fmt.Errorf("frmnt store brew entrypoint is not an executable regular file: %s", brew)
	}
	sourceScript, err := os.ReadFile(layout.source)
	if err != nil {
		return false, "damaged", fmt.Errorf("frmnt store source brew executable unavailable: %w", err)
	}
	storeScript, err := os.ReadFile(brew)
	if err != nil || !bytes.Equal(storeScript, sourceScript) {
		return false, "needs repair", fmt.Errorf("frmnt store brew entrypoint differs from the configured source; run frmnt store init to refresh it")
	}
	return true, "ready", nil
}

func frmntStoreReady(cfg config.Config) bool {
	ready, _, err := inspectFrmntStore(cfg)
	return err == nil && ready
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
	status := storeStatus{Store: "frmnt", Prefix: cfg.Paths.Store, Executable: filepath.Join(cfg.Paths.Store, "bin", "brew")}
	ready, condition, inspectErr := inspectFrmntStore(cfg)
	status.Ready = ready
	status.Condition = condition
	if ready {
		e, err := a.makeEngine(frmntStoreConfig(cfg))
		if err != nil {
			return a.fail(err, 1)
		}
		snapshot, err := e.Observe(ctx)
		if err != nil {
			return a.fail(err, 1)
		}
		status.Inventory = &snapshot
	}
	if o.JSON {
		enc := json.NewEncoder(a.Out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(status); err != nil {
			return a.fail(err, 1)
		}
		if inspectErr != nil {
			return a.fail(inspectErr, 1)
		}
		return 0
	}
	st := newStyles(a.Out)
	fmt.Fprintf(a.Out, "  %s %s %s\n", st.bold("frmnt store"), st.dim("•"), st.accent(status.Prefix))
	fmt.Fprintf(a.Out, "  %s %s\n", st.bold("Executable"), st.accent(status.Executable))
	if !status.Ready {
		if inspectErr != nil {
			fmt.Fprintln(a.Out, "  "+st.warning(condition)+" "+st.dim("— "+inspectErr.Error()))
			return 1
		}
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

func projectStoreRequest(pc config.Config, o options) reconcile.Request {
	if pc.StoreSourceBrewExecutable != "" {
		return reconcile.Request{Kind: "gc", Clear: true, Prune: true}
	}
	// Legacy native alternate stores are not disposable: only scoped managed
	// packages may be collected, never every package in an arbitrary prefix.
	return reconcile.Request{Kind: "gc", Prune: o.Prune}
}

// projectStorePreview previews collecting the configured dedicated project
// store.
func (a App) projectStorePreview(ctx context.Context, cfg config.Config, o options) (config.Config, reconcile.Result, bool, error) {
	pc, pe, separate, err := a.makeProjectEngine(cfg)
	if err != nil || !separate {
		return pc, reconcile.Result{}, separate, err
	}
	r, err := pe.Preview(ctx, projectStoreRequest(pc, o))
	return pc, r, true, err
}

// projectStoreRun collects the configured dedicated project store with
// progress and confirmation.
func (a App) projectStoreRun(ctx context.Context, cfg config.Config, o options) (config.Config, reconcile.Result, bool, error) {
	pc, pe, separate, err := a.makeProjectEngine(cfg)
	if err != nil || !separate {
		return pc, reconcile.Result{}, separate, err
	}
	req := projectStoreRequest(pc, o)
	req.Confirm = func(p plan.Plan) error {
		st := newStyles(a.Err)
		for _, v := range p.Remove {
			fmt.Fprintf(a.Err, "%s %s %s %s\n", st.danger("Remove"), st.kind(v.ID.Kind), st.bold(v.ID.Name), st.dim("("+v.Reason+")"))
		}
		label := "frmnt store"
		if pc.ProjectStore != "frmnt" && pc.ProjectStore != "" {
			label = "project store"
		}
		prompt := "Empty the " + label + " and remove these packages?"
		if pc.StoreSourceBrewExecutable == "" {
			prompt = "Remove these managed project-store packages?"
		}
		if o.Yes || a.confirm(prompt) {
			return nil
		}
		return errors.New(label + " cleanup declined")
	}
	runCtx, stopProgress := a.withProgress(ctx, o)
	r, err := pe.Run(runCtx, req)
	stopProgress()
	return pc, r, true, err
}

// gcStore clears the configured dedicated project/exec store. The frmnt
// store is disposable: project declarations, claims, pins and retained
// leases do not keep packages there across an explicit gc.
func (a App) gcStore(ctx context.Context, cfg config.Config, o options) int {
	if o.DryRun {
		pc, r, separate, err := a.projectStorePreview(ctx, cfg, o)
		if err != nil {
			return a.fail(err, 1)
		}
		if !separate {
			return 0
		}
		return a.renderStoreResult(o, pc, r)
	}
	pc, r, separate, err := a.projectStoreRun(ctx, cfg, o)
	if !separate && err == nil {
		return 0
	}
	if separate {
		a.renderStoreResult(o, pc, r)
	}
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
