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
)

type fakeStoreRunner struct {
	mu        sync.Mutex
	prefixes  map[string]string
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
		return model.Result{Stdout: []byte("cowsay\n")}, nil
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

func (f *fakeStoreRunner) whichFormulaExecutables() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, call := range f.calls {
		if len(call.Args) > 0 && call.Args[0] == "which-formula" {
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
	f.runner = &fakeStoreRunner{
		prefixes:  map[string]string{sourceBrew: source, f.storeBrew: f.store},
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
	executables := f.runner.whichFormulaExecutables()
	if len(executables) != 1 || executables[0] != f.sourceBrew {
		t.Fatalf("which-formula ran against %v, want source %s", executables, f.sourceBrew)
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
