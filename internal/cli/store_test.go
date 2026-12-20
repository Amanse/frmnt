package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"frmnt/internal/config"
	"frmnt/internal/model"
	"frmnt/internal/reconcile"
)

type fakeStoreRunner struct {
	mu        sync.Mutex
	prefixes  map[string]string
	caches    map[string]string
	installed map[string]map[string]string
	calls     []model.Command
}

func (f *fakeStoreRunner) Run(_ context.Context, spec model.Command) (model.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, spec)
	prefix, ok := f.prefixes[spec.Executable]
	if !ok {
		return model.Result{}, fmt.Errorf("unexpected executable %s %v", spec.Executable, spec.Args)
	}
	if len(spec.Args) == 0 {
		return model.Result{}, fmt.Errorf("missing args for %s", spec.Executable)
	}
	switch spec.Args[0] {
	case "--prefix":
		return model.Result{Stdout: []byte(prefix + "\n")}, nil
	case "--cache":
		if cache, ok := f.caches[spec.Executable]; ok {
			return model.Result{Stdout: []byte(cache + "\n")}, nil
		}
		return model.Result{}, fmt.Errorf("missing cache fixture for %s", spec.Executable)
	case "info":
		for _, arg := range spec.Args {
			if arg == "--installed" {
				names := f.namesLocked(prefix)
				formulae := make([]map[string]any, 0, len(names))
				for _, name := range names {
					version := f.installed[prefix][name]
					formulae = append(formulae, map[string]any{
						"name": name, "full_name": name, "tap": "homebrew/core",
						"installed": []map[string]any{{"version": version, "installed_on_request": true, "runtime_dependencies": []any{}}},
						"pinned":    false,
					})
				}
				payload, _ := json.Marshal(map[string]any{"formulae": formulae, "casks": []any{}})
				return model.Result{Stdout: payload}, nil
			}
		}
		name := spec.Args[len(spec.Args)-1]
		payload, _ := json.Marshal(map[string]any{
			"formulae": []map[string]any{{"name": name, "full_name": name, "tap": "homebrew/core"}},
			"casks":    []any{},
		})
		return model.Result{Stdout: payload}, nil
	case "list":
		for _, arg := range spec.Args {
			if arg == "--formula" {
				return model.Result{Stdout: []byte(strings.Join(f.namesLocked(prefix), "\n"))}, nil
			}
			if arg == "--cask" {
				return model.Result{Stdout: nil}, nil
			}
		}
		return model.Result{}, fmt.Errorf("unexpected list args %v", spec.Args)
	case "tap":
		return model.Result{}, nil
	case "which-formula":
		return model.Result{}, fmt.Errorf("which-formula must not be invoked")
	case "deps":
		return model.Result{Stdout: []byte("")}, nil
	case "uninstall":
		name := spec.Args[len(spec.Args)-1]
		delete(f.installed[prefix], name)
		if err := os.RemoveAll(filepath.Join(prefix, "Cellar", name)); err != nil {
			return model.Result{}, err
		}
		return model.Result{}, nil
	case "update", "cleanup", "purge":
		return model.Result{}, nil
	default:
		return model.Result{}, fmt.Errorf("unexpected native command %s %v", spec.Executable, spec.Args)
	}
}

func (f *fakeStoreRunner) namesLocked(prefix string) []string {
	names := make([]string, 0, len(f.installed[prefix]))
	for name := range f.installed[prefix] {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (f *fakeStoreRunner) uninstalls() []model.Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []model.Command
	for _, call := range f.calls {
		if len(call.Args) > 0 && call.Args[0] == "uninstall" {
			out = append(out, call)
		}
	}
	return out
}

func (f *fakeStoreRunner) cacheQueryExecutables() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, call := range f.calls {
		if len(call.Args) > 0 && call.Args[0] == "--cache" {
			out = append(out, call.Executable)
		}
	}
	return out
}

type storeFixture struct {
	root, source, store, data, state, configPath string
	sourceBrew, storeBrew                        string
	cfg                                          config.Config
	runner                                       *fakeStoreRunner
}

func newStoreFixture(t *testing.T, installed map[string]string, initStore bool) *storeFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(root, "source")
	if err := os.MkdirAll(filepath.Join(source, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(source, "Library", "Homebrew"), 0700); err != nil {
		t.Fatal(err)
	}
	sourceBrew := filepath.Join(source, "bin", "brew")
	if err := os.WriteFile(sourceBrew, []byte("#!/bin/bash\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "Library", "Homebrew", "brew.sh"), []byte("# fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f := &storeFixture{
		root: root, source: source, store: filepath.Join(root, "store"),
		data: filepath.Join(root, "data"), state: filepath.Join(root, "state"),
		configPath: filepath.Join(root, "config.yml"), sourceBrew: sourceBrew,
	}
	f.storeBrew = filepath.Join(f.store, "bin", "brew")
	if err := os.MkdirAll(f.data, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.data, "Brewfile"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf(`backend: brew
project_store: frmnt
brew:
  prefix: %s
  executable: %s
paths:
  data: %s
  brewfile: %s
  store: %s
  state: %s
  config: %s
`, source, sourceBrew, f.data, filepath.Join(f.data, "Brewfile"), f.store, f.state, f.configPath)
	if err := os.WriteFile(f.configPath, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	f.cfg, err = config.Load(f.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if initStore {
		if err := ensureFrmntStore(f.cfg); err != nil {
			t.Fatal(err)
		}
	}
	sourceCache := filepath.Join(root, "source-cache")
	sourceAPI := filepath.Join(sourceCache, "api", "internal")
	if err := os.MkdirAll(sourceAPI, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceAPI, "executables.txt"), []byte("cowsay:cowsay\n"), 0600); err != nil {
		t.Fatal(err)
	}
	storeCache := filepath.Join(root, "store-cache")
	if err := os.MkdirAll(filepath.Join(storeCache, "api", "internal"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storeCache, "api", "internal", "executables.txt"), []byte("cowsay:cowsay\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.runner = &fakeStoreRunner{
		prefixes:  map[string]string{sourceBrew: source, f.storeBrew: f.store},
		caches:    map[string]string{sourceBrew: sourceCache, f.storeBrew: storeCache},
		installed: map[string]map[string]string{source: {}, f.store: {}},
	}
	for name, version := range installed {
		f.runner.installed[f.store][name] = version
		if initStore {
			keg := filepath.Join(f.store, "Cellar", name, version)
			if err := os.MkdirAll(keg, 0700); err != nil {
				t.Fatal(err)
			}
			receipt := fmt.Sprintf(`{"loaded_from_api":true,"installed_on_request":true,"runtime_dependencies":[],"source":{"tap":"homebrew/core","versions":{"stable":%q,"head":""}}}`, version)
			if err := os.WriteFile(filepath.Join(keg, "INSTALL_RECEIPT.json"), []byte(receipt), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return f
}

func (f *storeFixture) app(out, errOut *bytes.Buffer) App {
	return App{Runner: f.runner, In: bytes.NewReader(nil), Out: out, Err: errOut}
}

func TestStoreStatusAndInitCommands(t *testing.T) {
	f := newStoreFixture(t, nil, false)
	var out, errOut bytes.Buffer
	a := f.app(&out, &errOut)
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "store", "status", "--json"}); code != 0 {
		t.Fatalf("status code=%d %s", code, errOut.String())
	}
	var status storeStatus
	if err := json.Unmarshal(out.Bytes(), &status); err != nil || status.Ready || status.Store != "frmnt" || status.Prefix != f.store || status.Inventory != nil {
		t.Fatalf("%+v %v %s", status, err, out.String())
	}
	out.Reset()
	errOut.Reset()
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "store", "init", "--dry-run"}); code != 0 || !strings.Contains(out.String(), "Would initialize") {
		t.Fatalf("dry-run code=%d %s", code, out.String())
	}
	if _, err := os.Stat(f.store); !os.IsNotExist(err) {
		t.Fatalf("dry-run created store: %v", err)
	}
	out.Reset()
	errOut.Reset()
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "store", "init"}); code != 0 || !strings.Contains(out.String(), "frmnt store ready") {
		t.Fatalf("init code=%d %s %s", code, out.String(), errOut.String())
	}
	if !frmntStoreReady(f.cfg) {
		t.Fatal("store not ready after init")
	}
	out.Reset()
	errOut.Reset()
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "store", "init"}); code != 0 {
		t.Fatalf("second init code=%d %s", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "store", "status", "--json"}); code != 0 {
		t.Fatalf("status code=%d %s", code, errOut.String())
	}
	if err := json.Unmarshal(out.Bytes(), &status); err != nil || !status.Ready || status.Inventory == nil || len(status.Inventory.Packages) != 0 {
		t.Fatalf("%+v %v %s", status, err, out.String())
	}
	out.Reset()
	errOut.Reset()
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "store", "bogus"}); code != 2 || !strings.Contains(errOut.String(), "store supports") {
		t.Fatalf("bogus code=%d %s", code, errOut.String())
	}
}

func TestStoreInitValidationErrors(t *testing.T) {
	f := newStoreFixture(t, nil, false)
	// Missing source executable.
	cfg := f.cfg
	cfg.Brew.Executable = filepath.Join(f.source, "bin", "missing")
	cfg.Brew.Prefix = f.source
	if err := ensureFrmntStore(cfg); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("missing source: %v", err)
	}
	// Store prefix equal to backend prefix.
	cfg = f.cfg
	cfg.Paths.Store = f.source
	if err := ensureFrmntStore(cfg); err == nil || !strings.Contains(err.Error(), "must differ") {
		t.Fatalf("same prefix: %v", err)
	}
	// Store library directory exists but is not a symlink and not a clone.
	cfg = f.cfg
	if err := os.MkdirAll(filepath.Join(f.store, "Library", "Homebrew"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := ensureFrmntStore(cfg); err == nil || !strings.Contains(err.Error(), "not a symlink") {
		t.Fatalf("foreign library dir: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(f.store, "Library", "Homebrew")); err != nil {
		t.Fatal(err)
	}
	// Symlink points elsewhere.
	other := filepath.Join(f.root, "other-library")
	if err := os.MkdirAll(other, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(f.store, "Library", "Homebrew")); err != nil {
		t.Fatal(err)
	}
	if err := ensureFrmntStore(cfg); err == nil || !strings.Contains(err.Error(), "points elsewhere") {
		t.Fatalf("wrong symlink: %v", err)
	}
	if err := os.Remove(filepath.Join(f.store, "Library", "Homebrew")); err != nil {
		t.Fatal(err)
	}
	// Store brew entrypoint must not be a symlink.
	if err := os.MkdirAll(filepath.Join(f.store, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.sourceBrew, filepath.Join(f.store, "bin", "brew")); err != nil {
		t.Fatal(err)
	}
	if err := ensureFrmntStore(cfg); err == nil || !strings.Contains(err.Error(), "must not be a symlink") {
		t.Fatalf("symlink entrypoint: %v", err)
	}
	// Missing Homebrew library at source.
	cfg = f.cfg
	cfg.Paths.Store = filepath.Join(f.root, "store2")
	missingLib := filepath.Join(f.root, "source2")
	if err := os.MkdirAll(filepath.Join(missingLib, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(missingLib, "bin", "brew"), []byte("#!/bin/bash\n"), 0755); err != nil {
		t.Fatal(err)
	}
	cfg.Brew.Prefix = missingLib
	cfg.Brew.Executable = filepath.Join(missingLib, "bin", "brew")
	if err := ensureFrmntStore(cfg); err == nil || !strings.Contains(err.Error(), "cannot locate Homebrew library") {
		t.Fatalf("missing library: %v", err)
	}
}

func TestProjectStoreConfigFrmntDisablesEcosystemsAndKeepsSource(t *testing.T) {
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.ProjectStore = "frmnt"
	cfg.Manage.AppStore, cfg.Manage.VSCode, cfg.Manage.Go, cfg.Manage.Cargo = true, true, true, true
	cfg.Manage.NPM, cfg.Manage.UV, cfg.Manage.Krew = true, true, true
	pc, separate, err := (App{}).projectStoreConfig(cfg)
	if err != nil || !separate {
		t.Fatalf("%v %v", separate, err)
	}
	if pc.StoreSourceBrewExecutable != cfg.Brew.Executable {
		t.Fatalf("source metadata executable lost: %+v", pc)
	}
	if pc.Manage.AppStore || pc.Manage.VSCode || pc.Manage.Go || pc.Manage.Cargo || pc.Manage.NPM || pc.Manage.UV || pc.Manage.Krew {
		t.Fatalf("ecosystem managers leaked into frmnt store: %+v", pc.Manage)
	}
}

func TestProviderDiscoveryUsesSourceHomebrewForFrmntStore(t *testing.T) {
	f := newStoreFixture(t, nil, true)
	ctx := context.Background()
	pc, separate, err := (App{}).projectStoreConfig(f.cfg)
	if err != nil || !separate {
		t.Fatal(err)
	}
	a := f.app(&bytes.Buffer{}, &bytes.Buffer{})
	e, err := a.makeEngine(pc)
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := a.providerCandidates(ctx, pc, e, "cowsay")
	if err != nil || len(candidates) != 1 || candidates[0].ID.Name != "cowsay" || candidates[0].Installed {
		t.Fatalf("%+v %v", candidates, err)
	}
	executables := f.runner.cacheQueryExecutables()
	if len(executables) != 1 || executables[0] != f.sourceBrew {
		t.Fatalf("metadata cache query ran against %v, want source %s", executables, f.sourceBrew)
	}
}

func TestProjectAndShellRouteToFrmntStore(t *testing.T) {
	f := newStoreFixture(t, nil, true)
	projectDir := filepath.Join(f.root, "project")
	if err := os.MkdirAll(projectDir, 0700); err != nil {
		t.Fatal(err)
	}
	projectFile := filepath.Join(projectDir, "Brewfile")
	if err := os.WriteFile(projectFile, []byte("brew 'cowsay'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	a := f.app(&out, &errOut)
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "project", "add", projectFile}); code != 0 {
		t.Fatalf("project add code=%d %s", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "--project", "apply", "--dry-run", "--file", projectDir}); code != 0 {
		t.Fatalf("project apply dry-run code=%d %s", code, errOut.String())
	}
	text := out.String()
	if !strings.Contains(text, "frmnt store") || !strings.Contains(text, "cowsay") || !strings.Contains(text, "Install") {
		t.Fatalf("project apply did not target frmnt store: %s", text)
	}
	if len(f.runner.uninstalls()) != 0 {
		t.Fatal("dry-run performed package mutation")
	}
	for _, command := range []string{"shell", "run"} {
		out.Reset()
		errOut.Reset()
		args := []string{"--config", f.configPath, command, "--dry-run", "--file", projectDir}
		if command == "run" {
			args = append(args, "cowsay", "Hello")
		}
		if code := a.Run(context.Background(), args); code != 0 {
			t.Fatalf("%s dry-run code=%d %s", command, code, errOut.String())
		}
		if text := out.String(); !strings.Contains(text, "frmnt store") || !strings.Contains(text, "cowsay") {
			t.Fatalf("%s did not target frmnt store: %s", command, text)
		}
	}
	for _, args := range [][]string{{"exec", "cowsay", "Hello"}, {"sh"}, {"cleanup"}} {
		out.Reset()
		errOut.Reset()
		prefix := []string{"--config", f.configPath, "--project", "--dry-run", "--file", projectDir, "bundle"}
		if code := a.Run(context.Background(), append(prefix, args...)); code != 0 {
			t.Fatalf("project bundle %v: code=%d %s", args, code, errOut.String())
		}
	}
}

func TestGCAlwaysClearsFrmntStore(t *testing.T) {
	f := newStoreFixture(t, map[string]string{"cowsay": "3.8.4"}, true)
	var out, errOut bytes.Buffer
	a := f.app(&out, &errOut)
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "gc", "--dry-run"}); code != 0 {
		t.Fatalf("dry-run code=%d %s", code, errOut.String())
	}
	if text := out.String(); !strings.Contains(text, "frmnt store") || !strings.Contains(text, "cowsay") || !strings.Contains(text, "frmnt store cleanup") {
		t.Fatalf("gc dry-run missing store plan: %s", text)
	}
	if len(f.runner.uninstalls()) != 0 {
		t.Fatal("gc dry-run performed uninstall")
	}
	out.Reset()
	errOut.Reset()
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "gc"}); code == 0 || !strings.Contains(errOut.String(), "cleanup declined") {
		t.Fatalf("unconfirmed gc code=%d %s", code, errOut.String())
	}
	if len(f.runner.uninstalls()) != 0 {
		t.Fatal("declined gc performed uninstall")
	}
	out.Reset()
	errOut.Reset()
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "gc", "--yes"}); code != 0 {
		t.Fatalf("gc code=%d %s", code, errOut.String())
	}
	if text := out.String(); !strings.Contains(text, "Cleared frmnt store") || !strings.Contains(text, "frmnt store empty") {
		t.Fatalf("gc output missing clear result: %s", text)
	}
	uninstalls := f.runner.uninstalls()
	if len(uninstalls) != 1 || uninstalls[0].Executable != f.storeBrew || !strings.Contains(strings.Join(uninstalls[0].Args, " "), "cowsay") {
		t.Fatalf("unexpected uninstall calls: %+v", uninstalls)
	}
	// System Homebrew must never receive the store uninstall.
	if _, err := os.Stat(filepath.Join(f.source, "Cellar", "cowsay")); !os.IsNotExist(err) {
		t.Fatalf("source store touched: %v", err)
	}
	out.Reset()
	errOut.Reset()
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "gc", "--projects", "--yes"}); code != 0 {
		t.Fatalf("gc --projects code=%d %s", code, errOut.String())
	}
}

func TestGCProjectsClearsOnlyFrmntStore(t *testing.T) {
	f := newStoreFixture(t, map[string]string{"cowsay": "3.8.4"}, true)
	var out, errOut bytes.Buffer
	a := f.app(&out, &errOut)
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "gc", "--projects", "--yes"}); code != 0 {
		t.Fatalf("code=%d %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "Cleared frmnt store") {
		t.Fatalf("output: %s", out.String())
	}
	if len(f.runner.uninstalls()) != 1 {
		t.Fatalf("uninstalls: %+v", f.runner.uninstalls())
	}
}

func TestDryRunPreviewsDoNotInitializeAbsentStore(t *testing.T) {
	f := newStoreFixture(t, nil, false)
	projectDir := filepath.Join(f.root, "project")
	if err := os.MkdirAll(projectDir, 0700); err != nil {
		t.Fatal(err)
	}
	projectFile := filepath.Join(projectDir, "Brewfile")
	if err := os.WriteFile(projectFile, []byte("brew 'cowsay'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	a := f.app(&out, &errOut)
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "project", "add", projectFile}); code != 0 {
		t.Fatalf("project add code=%d %s", code, errOut.String())
	}
	for _, args := range [][]string{
		{"--config", f.configPath, "gc", "--dry-run"},
		{"--config", f.configPath, "gc", "--projects", "--dry-run"},
		{"--config", f.configPath, "--project", "apply", "--dry-run", "--file", projectDir},
		{"--config", f.configPath, "--project", "plan", "--file", projectDir},
	} {
		out.Reset()
		errOut.Reset()
		if code := a.Run(context.Background(), args); code != 0 {
			t.Fatalf("%v code=%d %s", args, code, errOut.String())
		}
		if _, err := os.Lstat(f.store); !os.IsNotExist(err) {
			t.Fatalf("%v initialized store: %v", args, err)
		}
	}
}

func TestStoreStatusObservesFrmntStoreIndependentOfRoutingMode(t *testing.T) {
	for _, mode := range []string{"malt", "ephemeral"} {
		f := newStoreFixture(t, map[string]string{"cowsay": "3.8.4"}, true)
		content, err := os.ReadFile(f.configPath)
		if err != nil {
			t.Fatal(err)
		}
		updated := strings.Replace(string(content), "project_store: frmnt", "project_store: "+mode, 1)
		if err := os.WriteFile(f.configPath, []byte(updated), 0600); err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		a := f.app(&out, &errOut)
		if code := a.Run(context.Background(), []string{"--config", f.configPath, "store", "status", "--json"}); code != 0 {
			t.Fatalf("mode %s: code=%d %s", mode, code, errOut.String())
		}
		var status storeStatus
		if err := json.Unmarshal(out.Bytes(), &status); err != nil || !status.Ready || status.Inventory == nil || len(status.Inventory.Packages) != 1 {
			t.Fatalf("mode %s: %+v %v %s", mode, status, err, out.String())
		}
	}
}

func TestStorePathSafetyAndForeignDirectories(t *testing.T) {
	f := newStoreFixture(t, nil, false)
	// Symlinked store root aliasing the source must be rejected.
	if err := os.Symlink(f.source, f.store); err != nil {
		t.Fatal(err)
	}
	if err := ensureFrmntStore(f.cfg); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlinked store root accepted: %v", err)
	}
	if err := os.Remove(f.store); err != nil {
		t.Fatal(err)
	}
	// Symlinked ancestor mapping the store inside the source prefix.
	alias := filepath.Join(f.root, "alias")
	if err := os.Symlink(f.source, alias); err != nil {
		t.Fatal(err)
	}
	cfg := f.cfg
	cfg.Paths.Store = filepath.Join(alias, "store")
	if err := ensureFrmntStore(cfg); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Fatalf("symlinked ancestor alias accepted: %v", err)
	}
	// An unowned directory with Homebrew-like git metadata is never modified
	// by automatic use and unrelated files survive explicit init.
	foreign := filepath.Join(f.root, "foreign")
	if err := os.MkdirAll(filepath.Join(foreign, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreign, ".git", "config"), []byte("url = https://github.com/Homebrew/brew\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreign, "user-data"), []byte("precious\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg = f.cfg
	cfg.Paths.Store = foreign
	if err := ensureFrmntStoreForUse(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "not owned") {
		t.Fatalf("unowned directory accepted by automatic use: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(foreign, "user-data")); err != nil || string(data) != "precious\n" {
		t.Fatalf("unrelated data modified: %q %v", data, err)
	}
}

func TestStoreRejectsNativeCaseAliases(t *testing.T) {
	f := newStoreFixture(t, nil, false)
	alias := filepath.Join(f.root, "SOURCE")
	if _, err := os.Stat(alias); os.IsNotExist(err) {
		t.Skip("filesystem is case sensitive")
	} else if err != nil {
		t.Fatal(err)
	}
	gitConfig := filepath.Join(f.source, ".git", "config")
	if err := os.MkdirAll(filepath.Dir(gitConfig), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gitConfig, []byte("url = https://github.com/Homebrew/brew\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{alias, filepath.Join(alias, "new-store")} {
		cfg := f.cfg
		cfg.Paths.Store = path
		if err := ensureFrmntStore(cfg); err == nil || !strings.Contains(err.Error(), "overlaps") {
			t.Fatalf("native case alias accepted: %s: %v", path, err)
		}
	}
	if _, err := os.Stat(gitConfig); err != nil {
		t.Fatalf("source checkout modified: %v", err)
	}
}

func TestStoreRejectsSymlinkedWriteDirectories(t *testing.T) {
	f := newStoreFixture(t, nil, true)
	for _, name := range []string{"opt", "Cellar", "config/homebrew"} {
		path := filepath.Join(f.store, name)
		if err := os.Symlink(f.source, path); err != nil {
			t.Fatal(err)
		}
		if err := ensureFrmntStoreForUse(context.Background(), f.cfg); err == nil {
			t.Fatalf("store accepted external write directory %s", name)
		}
		if ready, _, err := inspectFrmntStore(f.cfg); err == nil || ready {
			t.Fatalf("store status accepted external write directory %s", name)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLegacyStoreCasksBlockSystemCaskMutations(t *testing.T) {
	f := newStoreFixture(t, nil, true)
	if err := os.MkdirAll(filepath.Join(f.store, "Caskroom", "firefox"), 0700); err != nil {
		t.Fatal(err)
	}
	a := f.app(&bytes.Buffer{}, &bytes.Buffer{})
	if err := a.checkCask(context.Background(), f.cfg, model.ID{Kind: model.Cask, Name: "firefox"}); err == nil || !strings.Contains(err.Error(), "legacy casks") {
		t.Fatalf("legacy cask collision allowed: %v", err)
	}
}

func TestAutomaticStoreUseRequiresExplicitRepair(t *testing.T) {
	f := newStoreFixture(t, nil, false)
	link := filepath.Join(f.store, "Library", "Homebrew")
	if err := os.MkdirAll(filepath.Join(link, "cmd"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(link, "brew.sh"), []byte("# clone\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(link, "untracked"), []byte("keep me\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(f.store, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.store, ".git", "config"), []byte("url = https://github.com/Homebrew/brew\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.store, "user-data"), []byte("keep\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ensureFrmntStoreForUse(context.Background(), f.cfg); err == nil || !strings.Contains(err.Error(), "marker") {
		t.Fatalf("automatic repair accepted: %v", err)
	}
	if err := ensureFrmntStore(f.cfg); err != nil {
		t.Fatalf("explicit repair failed: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(f.store, "user-data")); err != nil || string(data) != "keep\n" {
		t.Fatalf("unrelated data removed: %q %v", data, err)
	}
	if !frmntStoreReady(f.cfg) {
		t.Fatal("store not ready after explicit repair")
	}
	backups, err := filepath.Glob(filepath.Join(f.store, ".frmnt-repair-*"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("repair backup: %v %v", backups, err)
	}
	if data, err := os.ReadFile(filepath.Join(backups[0], "Homebrew", "untracked")); err != nil || string(data) != "keep me\n" {
		t.Fatalf("repair lost untracked file: %q %v", data, err)
	}
}

func TestGCJSONIsOneStrictDocument(t *testing.T) {
	f := newStoreFixture(t, map[string]string{"cowsay": "3.8.4"}, true)
	var out, errOut bytes.Buffer
	a := f.app(&out, &errOut)
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "gc", "--dry-run", "--json"}); code != 0 {
		t.Fatalf("dry-run code=%d %s", code, errOut.String())
	}
	if !json.Valid(out.Bytes()) {
		t.Fatalf("invalid JSON: %s", out.String())
	}
	var preview gcJSONReport
	if err := json.Unmarshal(out.Bytes(), &preview); err != nil || preview.System == nil || preview.Store == nil || len(preview.Store.Plan.Remove) != 1 {
		t.Fatalf("preview report: %+v %v %s", preview, err, out.String())
	}
	out.Reset()
	errOut.Reset()
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "gc", "--yes", "--json"}); code != 0 {
		t.Fatalf("gc code=%d %s", code, errOut.String())
	}
	if !json.Valid(out.Bytes()) {
		t.Fatalf("invalid mutation JSON: %s", out.String())
	}
	var mutated gcJSONReport
	if err := json.Unmarshal(out.Bytes(), &mutated); err != nil || mutated.Store == nil || len(mutated.Store.Removed) != 1 || len(f.runner.uninstalls()) != 1 {
		t.Fatalf("mutation report: %+v %v %s", mutated, err, out.String())
	}
	out.Reset()
	errOut.Reset()
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "cleanup", "--dry-run", "--json"}); code != 0 || !json.Valid(out.Bytes()) {
		t.Fatalf("cleanup alias invalid JSON: code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "autoremove", "--dry-run", "--json"}); code != 0 || !json.Valid(out.Bytes()) {
		t.Fatalf("autoremove alias invalid JSON: code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
}

func TestLeasesListsDedicatedScopeAndReleases(t *testing.T) {
	f := newStoreFixture(t, nil, true)
	pc, separate, err := (App{}).projectStoreConfig(f.cfg)
	if err != nil || !separate {
		t.Fatalf("%v %v", separate, err)
	}
	eng := reconcile.Engine{Config: pc}
	token, err := eng.ReserveRetained(context.Background(), []model.ID{{Kind: model.Formula, Name: "cowsay"}}, 2147483647, "gone-start")
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	a := f.app(&out, &errOut)
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "leases", "--json"}); code != 0 {
		t.Fatalf("leases code=%d %s", code, errOut.String())
	}
	var records []leaseView
	if err := json.Unmarshal(out.Bytes(), &records); err != nil || len(records) != 1 || records[0].Token != token || records[0].Scope != "frmnt store" || records[0].Prefix != f.store {
		t.Fatalf("records: %+v %v %s", records, err, out.String())
	}
	out.Reset()
	errOut.Reset()
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "leases", "release", token, "--yes"}); code != 0 {
		t.Fatalf("release code=%d %s", code, errOut.String())
	}
	d, err := eng.ReadState(context.Background())
	if err != nil || len(d.Leases) != 0 {
		t.Fatalf("lease not released: %+v %v", d, err)
	}
}

func TestProjectBundleGCUpgradeUseResolvedProject(t *testing.T) {
	f := newStoreFixture(t, nil, true)
	projectDir := filepath.Join(f.root, "project")
	if err := os.MkdirAll(projectDir, 0700); err != nil {
		t.Fatal(err)
	}
	projectFile := filepath.Join(projectDir, "Brewfile")
	if err := os.WriteFile(projectFile, []byte("brew 'cowsay'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	a := f.app(&out, &errOut)
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "project", "add", projectFile}); code != 0 {
		t.Fatalf("project add code=%d %s", code, errOut.String())
	}
	for _, tc := range []struct {
		args     []string
		contains string
	}{
		{[]string{"--config", f.configPath, "--project", "bundle", "install", "--dry-run", "--file", projectDir}, "cowsay"},
		{[]string{"--config", f.configPath, "--project", "gc", "--dry-run", "--file", projectDir}, "frmnt store"},
		{[]string{"--config", f.configPath, "--project", "upgrade", "--dry-run", "--file", projectDir}, "Would upgrade"},
	} {
		out.Reset()
		errOut.Reset()
		if code := a.Run(context.Background(), tc.args); code != 0 {
			t.Fatalf("%v code=%d %s", tc.args, code, errOut.String())
		}
		if !strings.Contains(out.String(), tc.contains) {
			t.Fatalf("%v output missing %q: %s", tc.args, tc.contains, out.String())
		}
	}
}

func TestProviderMetadataMissingDoesNotUpdateSource(t *testing.T) {
	f := newStoreFixture(t, nil, true)
	cache := filepath.Join(f.root, "source-cache", "api", "internal", "executables.txt")
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	a := f.app(&out, &errOut)
	if code := a.Run(context.Background(), []string{"--config", f.configPath, "exec", "cowsay", "--dry-run"}); code == 0 || !strings.Contains(errOut.String(), "provider metadata unavailable") {
		t.Fatalf("missing metadata code=%d %s", code, errOut.String())
	}
	f.runner.mu.Lock()
	defer f.runner.mu.Unlock()
	for _, call := range f.runner.calls {
		if len(call.Args) > 0 && (call.Args[0] == "update" || call.Args[0] == "which-formula") {
			t.Fatalf("preview invoked source mutation helper: %+v", call)
		}
	}
}

func TestLegacyProjectStoreDerivedConfigValidates(t *testing.T) {
	f := newStoreFixture(t, nil, false)
	cfg := f.cfg
	cfg.Backend = model.Malt
	cfg.ProjectStore = "brew"
	pc, separate, err := (App{}).projectStoreConfig(cfg)
	if err != nil || !separate || pc.Backend != model.Homebrew {
		t.Fatalf("%+v %v %v", pc, separate, err)
	}
	if err := pc.Validate(); err != nil {
		t.Fatalf("derived legacy config invalid: %v", err)
	}
}
