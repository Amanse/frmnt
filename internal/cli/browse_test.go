package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"frmnt/internal/backend/mutate"
	"frmnt/internal/config"
	"frmnt/internal/model"
	"frmnt/internal/packages"
	"frmnt/internal/reconcile"
	"frmnt/internal/tui"
)

type browseRunner struct {
	calls []model.Command
	reply func(model.Command) (model.Result, error)
}

func (r *browseRunner) Run(_ context.Context, spec model.Command) (model.Result, error) {
	r.calls = append(r.calls, spec)
	if r.reply == nil {
		return model.Result{}, nil
	}
	return r.reply(spec)
}

func TestParseNativeSearchFiltersHeadersAndInvalidLines(t *testing.T) {
	stdout := []byte("==> Formulae\nripgrep\nripgrep-all\nripgrep\nError: ignored\nWarning: ignored\nnot valid\n")
	got := packageChoices(packages.ParseSearch(stdout, model.Formula))
	if len(got) != 2 || got[0].ID.Name != "ripgrep" || got[0].ID.Kind != model.Formula || got[1].ID.Name != "ripgrep-all" {
		t.Fatalf("parsed: %+v", got)
	}
	if got := packages.ParseSearch([]byte(""), model.Cask); len(got) != 0 {
		t.Fatalf("empty parse: %+v", got)
	}
}

func TestSearchPackagesQueriesKindsAndSourceExecutable(t *testing.T) {
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backend = model.Homebrew
	cfg.Brew.Prefix = "/opt/homebrew"
	cfg.Brew.Executable = "/opt/homebrew/bin/brew"
	runner := &browseRunner{}
	runner.reply = func(spec model.Command) (model.Result, error) {
		if len(spec.Args) == 3 && spec.Args[0] == "search" && spec.Args[1] == "ripgrep" && spec.Args[2] == "--formula" {
			return model.Result{Stdout: []byte("ripgrep\nripgrep-all\n")}, nil
		}
		if len(spec.Args) == 3 && spec.Args[2] == "--cask" {
			return model.Result{Stderr: []byte("Error: No formulae or casks found for \"ripgrep\".")}, errors.New("exit status 1")
		}
		return model.Result{}, errors.New("unexpected command")
	}
	a := App{Runner: runner}
	choices, err := a.searchPackages(context.Background(), cfg, "ripgrep", "")
	if err != nil || len(choices) != 2 || choices[0].ID.Kind != model.Formula {
		t.Fatalf("choices=%+v err=%v", choices, err)
	}
	if len(runner.calls) != 2 || runner.calls[0].Executable != cfg.Brew.Executable || runner.calls[0].Env["HOMEBREW_NO_AUTO_UPDATE"] != "1" {
		t.Fatalf("calls: %+v", runner.calls)
	}
	// Derived frmnt store metadata search must use the source Homebrew.
	runner.calls = nil
	cfg.StoreSourceBrewExecutable = "/source/bin/brew"
	cfg.Brew.Executable = "/store/bin/brew"
	cfg.Manage.Casks = false
	choices, err = a.searchPackages(context.Background(), cfg, "ripgrep", "")
	if err != nil || len(choices) != 2 {
		t.Fatalf("derived choices=%+v err=%v", choices, err)
	}
	if len(runner.calls) != 1 || runner.calls[0].Executable != "/source/bin/brew" || runner.calls[0].Args[2] != "--formula" {
		t.Fatalf("derived store search calls: %+v", runner.calls)
	}
	// Tap and extension kinds have no remote search; blank or dash queries do
	// not invoke native.
	runner.calls = nil
	if choices, err = a.searchPackages(context.Background(), cfg, "ripgrep", model.Tap); err != nil || len(choices) != 0 || len(runner.calls) != 0 {
		t.Fatalf("tap choices=%+v err=%v calls=%+v", choices, err, runner.calls)
	}
	if choices, err = a.searchPackages(context.Background(), cfg, "ripgrep", "npm"); err != nil || len(choices) != 0 || len(runner.calls) != 0 {
		t.Fatalf("extension kind choices=%+v err=%v calls=%+v", choices, err, runner.calls)
	}
	if choices, err = a.searchPackages(context.Background(), cfg, "--bad", model.Formula); err != nil || len(choices) != 0 || len(runner.calls) != 0 {
		t.Fatalf("dash query choices=%+v err=%v calls=%+v", choices, err, runner.calls)
	}
}

func TestDescribePackageUsesHomebrewMetadata(t *testing.T) {
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backend = model.Homebrew
	cfg.Brew.Prefix = "/opt/homebrew"
	cfg.Brew.Executable = "/opt/homebrew/bin/brew"
	runner := &browseRunner{reply: func(spec model.Command) (model.Result, error) {
		switch strings.Join(spec.Args, " ") {
		case "info --json=v2 --formula jq":
			return model.Result{Stdout: []byte(`{"formulae":[{"name":"jq","full_name":"jq","desc":"Lightweight JSON processor","homepage":"https://jqlang.github.io/jq/","tap":"homebrew/core"}],"casks":[]}`)}, nil
		case "info --json=v2 --cask firefox":
			return model.Result{Stdout: []byte(`{"formulae":[],"casks":[{"token":"firefox","full_token":"firefox","desc":"Web browser","homepage":"https://www.mozilla.org/firefox/","tap":"homebrew/cask","name":["Mozilla Firefox"]}]}`)}, nil
		case "info --json=v2 --formula owner/tap/custom", "info --json=v2 --formula custom":
			return model.Result{Stdout: []byte(`{"formulae":[{"name":"custom","full_name":"owner/tap/custom","desc":"Custom tool","homepage":"https://owner.example/tool","tap":"owner/tap"}],"casks":[]}`)}, nil
		default:
			return model.Result{}, errors.New("unexpected command")
		}
	}}
	a := App{Runner: runner}
	desc, err := a.describePackage(context.Background(), cfg, model.ID{Kind: model.Formula, Name: "jq"})
	if err != nil || desc.Description != "Lightweight JSON processor" || desc.Developer != "jqlang" {
		t.Fatalf("formula detail = %+v err=%v", desc, err)
	}
	desc, err = a.describePackage(context.Background(), cfg, model.ID{Kind: model.Cask, Name: "firefox"})
	if err != nil || desc.Description != "Web browser" || desc.Developer != "mozilla" {
		t.Fatalf("cask detail = %+v err=%v", desc, err)
	}
	desc, err = a.describePackage(context.Background(), cfg, model.ID{Kind: model.Formula, Name: "owner/tap/custom"})
	if err != nil || desc.Description != "Custom tool" || desc.Developer != "owner" {
		t.Fatalf("custom detail = %+v err=%v", desc, err)
	}
	if len(runner.calls) != 3 || runner.calls[0].Env["HOMEBREW_NO_AUTO_UPDATE"] != "1" {
		t.Fatalf("describe calls: %+v", runner.calls)
	}
	// Derived store metadata uses its source Homebrew executable.
	runner.calls = nil
	cfg.StoreSourceBrewExecutable = "/source/bin/brew"
	cfg.Brew.Executable = "/store/bin/brew"
	_, err = a.describePackage(context.Background(), cfg, model.ID{Kind: model.Formula, Name: "jq"})
	if err != nil || len(runner.calls) != 1 || runner.calls[0].Executable != "/source/bin/brew" {
		t.Fatalf("derived describe calls: %+v err=%v", runner.calls, err)
	}
	// Taps and non-Homebrew backends have no metadata description.
	runner.calls = nil
	cfg.Backend = model.Malt
	cfg.StoreSourceBrewExecutable = ""
	if desc, err = a.describePackage(context.Background(), cfg, model.ID{Kind: model.Formula, Name: "jq"}); err != nil || desc.Description != "" || len(runner.calls) != 0 {
		t.Fatalf("malt describe = %+v err=%v calls=%+v", desc, err, runner.calls)
	}
}

func TestPrefetchInstalledCaskDetailsBatchesCasksOnly(t *testing.T) {
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backend = model.Homebrew
	cfg.Brew.Prefix = "/opt/homebrew"
	cfg.Brew.Executable = "/opt/homebrew/bin/brew"
	runner := &browseRunner{reply: func(spec model.Command) (model.Result, error) {
		if strings.Join(spec.Args[:3], " ") != "info --json=v2 --cask" || len(spec.Args) != 5 || spec.Args[3] != "firefox" || spec.Args[4] != "google-chrome" {
			return model.Result{}, errors.New("unexpected batch command: " + strings.Join(spec.Args, " "))
		}
		return model.Result{Stdout: []byte(`{"formulae":[],"casks":[` +
			`{"token":"firefox","full_token":"firefox","desc":"Web browser","homepage":"https://www.mozilla.org/firefox/","tap":"homebrew/cask","name":["Mozilla Firefox"]},` +
			`{"token":"google-chrome","full_token":"google-chrome","desc":"Web browser","homepage":"https://www.google.com/chrome/","tap":"homebrew/cask","name":["Google Chrome"]}` +
			`]}`)}, nil
	}}
	a := App{Runner: runner}
	choices := []tui.PackageChoice{
		{ID: model.ID{Kind: model.Formula, Name: "jq"}, Installed: true},
		{ID: model.ID{Kind: model.Cask, Name: "firefox"}, Installed: true},
		{ID: model.ID{Kind: model.Cask, Name: "google-chrome"}, Installed: true},
		{ID: model.ID{Kind: model.Tap, Name: "owner/tools"}, Installed: true},
	}
	got := a.prefetchInstalledCaskDetails(context.Background(), cfg, choices)
	if len(runner.calls) != 1 {
		t.Fatalf("prefetch made %d calls, want 1 batch: %+v", len(runner.calls), runner.calls)
	}
	if runner.calls[0].Executable != cfg.Brew.Executable || runner.calls[0].Env["HOMEBREW_NO_AUTO_UPDATE"] != "1" {
		t.Fatalf("prefetch call: %+v", runner.calls[0])
	}
	for _, call := range runner.calls {
		for _, arg := range call.Args {
			if arg == "jq" {
				t.Fatalf("formula was included in cask prefetch: %+v", call.Args)
			}
		}
	}
	if got[0].Description != "" || got[0].Developer != "" {
		t.Fatalf("formula was populated by cask prefetch: %+v", got[0])
	}
	if got[1].Description != "Web browser" || got[1].Developer != "mozilla" {
		t.Fatalf("firefox detail: %+v", got[1])
	}
	if got[2].Description != "Web browser" || got[2].Developer != "google" {
		t.Fatalf("google-chrome detail: %+v", got[2])
	}
	// Derived store metadata uses its source Homebrew executable.
	runner.calls = nil
	cfg.StoreSourceBrewExecutable = "/source/bin/brew"
	cfg.Brew.Executable = "/store/bin/brew"
	fresh := []tui.PackageChoice{
		{ID: model.ID{Kind: model.Cask, Name: "firefox"}, Installed: true},
		{ID: model.ID{Kind: model.Cask, Name: "google-chrome"}, Installed: true},
	}
	a.prefetchInstalledCaskDetails(context.Background(), cfg, fresh)
	if len(runner.calls) != 1 || runner.calls[0].Executable != "/source/bin/brew" {
		t.Fatalf("derived prefetch calls: %+v", runner.calls)
	}
	// Non-Homebrew backends and empty cask sets do not invoke native commands.
	runner.calls = nil
	cfg.Backend = model.Malt
	cfg.StoreSourceBrewExecutable = ""
	a.prefetchInstalledCaskDetails(context.Background(), cfg, choices)
	if len(runner.calls) != 0 {
		t.Fatalf("malt prefetch calls: %+v", runner.calls)
	}
	runner.calls = nil
	cfg.Backend = model.Homebrew
	a.prefetchInstalledCaskDetails(context.Background(), cfg, []tui.PackageChoice{choices[0], choices[3]})
	if len(runner.calls) != 0 {
		t.Fatalf("formula/tap prefetch calls: %+v", runner.calls)
	}
}

func TestPrefetchCaskDetailsHandlesErrorsAndQualifiedNames(t *testing.T) {
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backend = model.Homebrew
	cfg.Brew.Prefix = "/opt/homebrew"
	cfg.Brew.Executable = "/opt/homebrew/bin/brew"
	runner := &browseRunner{reply: func(spec model.Command) (model.Result, error) {
		return model.Result{Stdout: []byte(`{"formulae":[],"casks":[{"token":"custom","full_token":"owner/tap/custom","desc":"Custom app","homepage":"https://example.test/custom","tap":"owner/tap","name":["Custom App"]}]}`)}, nil
	}}
	a := App{Runner: runner}
	got := a.prefetchCasks(context.Background(), cfg, []string{"owner/tap/custom"})
	if detail := got[model.ID{Kind: model.Cask, Name: "owner/tap/custom"}]; detail.Description != "Custom app" || detail.Developer != "owner" {
		t.Fatalf("qualified cask detail: %+v", got)
	}
	runner.reply = func(model.Command) (model.Result, error) {
		return model.Result{}, errors.New("metadata unavailable")
	}
	if got = a.prefetchCasks(context.Background(), cfg, []string{"firefox"}); len(got) != 0 {
		t.Fatalf("failed prefetch returned details: %+v", got)
	}
	runner.reply = func(model.Command) (model.Result, error) {
		return model.Result{Stdout: []byte("not json")}, nil
	}
	if got = a.prefetchCasks(context.Background(), cfg, []string{"firefox"}); len(got) != 0 {
		t.Fatalf("malformed prefetch returned details: %+v", got)
	}
}

func TestSearchPackagesErrorsAndDisabledKinds(t *testing.T) {
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backend = model.Homebrew
	cfg.Brew.Prefix = "/opt/homebrew"
	cfg.Brew.Executable = "/opt/homebrew/bin/brew"
	runner := &browseRunner{reply: func(model.Command) (model.Result, error) {
		return model.Result{Stderr: []byte("fatal backend error")}, errors.New("exit status 1")
	}}
	a := App{Runner: runner}
	if _, err := a.searchPackages(context.Background(), cfg, "jq", model.Formula); err == nil || !strings.Contains(err.Error(), "formula search") {
		t.Fatalf("expected search error: %v", err)
	}
	cfg.Manage.Formulae = false
	cfg.Manage.Casks = false
	runner.calls = nil
	choices, err := a.searchPackages(context.Background(), cfg, "jq", "")
	if err != nil || len(choices) != 0 || len(runner.calls) != 0 {
		t.Fatalf("disabled search: %+v %v %+v", choices, err, runner.calls)
	}
}

func TestInstalledPackageChoicesRespectsEnabledKinds(t *testing.T) {
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Manage.Casks = false
	snapshot := model.Snapshot{Packages: []model.Package{
		{ID: model.ID{Kind: model.Formula, Name: "jq"}, Versions: []string{"1.7"}},
		{ID: model.ID{Kind: model.Cask, Name: "firefox"}},
		{ID: model.ID{Kind: model.Tap, Name: "owner/tools"}},
	}}
	choices := installedPackageChoices(cfg, snapshot)
	if len(choices) != 2 || choices[0].ID.Name != "jq" || choices[0].Version != "1.7" || !choices[0].Installed || choices[1].ID.Kind != model.Tap {
		t.Fatalf("choices: %+v", choices)
	}
}

type browseBackend struct {
	snapshot model.Snapshot
	calls    []string
	fail     model.ID
}

func (b *browseBackend) packageFor(id model.ID) model.Package {
	pinned := false
	return model.Package{ID: id, Versions: []string{"1"}, DependenciesComplete: true, Pinned: &pinned}
}
func (b *browseBackend) observe(context.Context) (model.Snapshot, error) { return b.snapshot, nil }
func (b *browseBackend) Install(_ context.Context, id model.ID, _ mutate.Options) error {
	b.calls = append(b.calls, "install "+id.Name)
	if id == b.fail {
		return errors.New("fixture install failure")
	}
	b.snapshot.Packages = append(b.snapshot.Packages, b.packageFor(id))
	return nil
}
func (b *browseBackend) Remove(_ context.Context, id model.ID) error {
	b.calls = append(b.calls, "remove "+id.Name)
	for i, pkg := range b.snapshot.Packages {
		if pkg.ID == id {
			b.snapshot.Packages = append(b.snapshot.Packages[:i], b.snapshot.Packages[i+1:]...)
			break
		}
	}
	return nil
}

func browseEngineFixture(t *testing.T, manifest string, installed []model.ID) (config.Config, reconcile.Engine, *browseBackend, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backend = model.Homebrew
	cfg.Brew.Prefix = filepath.Join(dir, "brew")
	cfg.Brew.Executable = filepath.Join(cfg.Brew.Prefix, "bin", "brew")
	cfg.Malt.Prefix = filepath.Join(dir, "malt")
	cfg.Malt.Executable = filepath.Join(dir, "bin", "malt")
	cfg.Paths.Data = filepath.Join(dir, "data")
	cfg.Paths.Brewfile = filepath.Join(cfg.Paths.Data, "Brewfile")
	cfg.Paths.Store = filepath.Join(cfg.Paths.Data, "store")
	cfg.Paths.State = filepath.Join(dir, "state")
	cfg.Paths.Config = filepath.Join(dir, "config.yml")
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.Paths.Data, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.Paths.Brewfile, []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	backend := &browseBackend{snapshot: model.Snapshot{Backend: model.Homebrew, Prefix: cfg.Brew.Prefix, Verified: true}}
	for _, id := range installed {
		backend.snapshot.Packages = append(backend.snapshot.Packages, backend.packageFor(id))
	}
	engine := reconcile.Engine{
		Config: cfg, Inventory: backend.observe, Mutator: backend,
		CheckCask: func(context.Context, model.ID) error { return nil },
		Now:       func() time.Time { return time.Unix(1700000000, 0) },
	}
	var out bytes.Buffer
	return cfg, engine, backend, &out
}

func TestApplyPackageSelectionInstallThenUninstall(t *testing.T) {
	cfg, engine, backend, out := browseEngineFixture(t, "brew 'jq'\n", []model.ID{{Kind: model.Formula, Name: "jq"}})
	a := App{Out: out, Err: out}
	selection := tui.PackageSelection{
		Install: []model.ID{{Kind: model.Formula, Name: "ripgrep"}},
		Remove:  []model.ID{{Kind: model.Formula, Name: "jq"}},
	}
	if code := a.applyPackageSelection(context.Background(), cfg, engine, options{}, selection); code != 0 {
		t.Fatalf("apply code=%d output=%s", code, out.String())
	}
	if len(backend.calls) != 2 || backend.calls[0] != "install ripgrep" || backend.calls[1] != "remove jq" {
		t.Fatalf("calls: %v", backend.calls)
	}
	content, err := os.ReadFile(cfg.Paths.Brewfile)
	if err != nil || !strings.Contains(string(content), `brew 'ripgrep'`) || strings.Contains(string(content), `brew 'jq'`) {
		t.Fatalf("manifest: %q err=%v", content, err)
	}
	text := out.String()
	if !strings.Contains(text, "Installed 1 package") || !strings.Contains(text, "Removed 1 package") {
		t.Fatalf("output: %s", text)
	}
}

func TestApplyPackageSelectionResolvesInstallAlias(t *testing.T) {
	cfg, engine, backend, out := browseEngineFixture(t, "", nil)
	alias := model.ID{Kind: model.Formula, Name: "tool"}
	canonical := model.ID{Kind: model.Formula, Name: "tool@2"}
	engine.ResolveID = func(_ context.Context, id model.ID) (model.ID, error) {
		if id == alias {
			return canonical, nil
		}
		return id, nil
	}
	a := App{Out: out, Err: out}
	if code := a.applyPackageSelection(context.Background(), cfg, engine, options{}, tui.PackageSelection{Install: []model.ID{alias, canonical}}); code != 0 {
		t.Fatalf("code=%d output=%s", code, out.String())
	}
	if len(backend.calls) != 1 || backend.calls[0] != "install tool@2" {
		t.Fatalf("alias installation: %v", backend.calls)
	}
	content, err := os.ReadFile(cfg.Paths.Brewfile)
	if err != nil || string(content) != "brew 'tool@2'\n" {
		t.Fatalf("canonical declaration: %q %v", content, err)
	}
	backend.calls = nil
	if code := a.applyPackageSelection(context.Background(), cfg, engine, options{}, tui.PackageSelection{Install: []model.ID{alias}, Remove: []model.ID{canonical}}); code != 2 || len(backend.calls) != 0 {
		t.Fatalf("conflicting alias selections: code=%d calls=%v", code, backend.calls)
	}
}

func TestApplyProjectPackageSelectionInstallsOnlySelection(t *testing.T) {
	cfg, engine, backend, out := browseEngineFixture(t, "", nil)
	engine.IsolatedProjectStore = true
	path := filepath.Join(t.TempDir(), "Brewfile")
	if err := os.WriteFile(path, []byte("brew 'jq'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	a := App{Out: out, Err: out}
	selection := tui.PackageSelection{Install: []model.ID{{Kind: model.Formula, Name: "ripgrep"}}}
	if code := a.applyPackageSelection(context.Background(), cfg, engine, options{Project: true, File: path}, selection); code != 0 {
		t.Fatalf("code=%d output=%s", code, out.String())
	}
	if len(backend.calls) != 1 || backend.calls[0] != "install ripgrep" {
		t.Fatalf("project installation affected unselected roots: %v", backend.calls)
	}
}

func TestEphemeralProjectInteractiveSearchUsesMutationGuard(t *testing.T) {
	cfg, engine, _, _ := browseEngineFixture(t, "", nil)
	cfg.ProjectStore = "ephemeral"
	engine.Config = cfg
	path := filepath.Join(t.TempDir(), "Brewfile")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := engine.RegisterProject(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	engine.Inventory = func(context.Context) (model.Snapshot, error) {
		t.Error("project search alias must be blocked before system inventory")
		return model.Snapshot{}, errors.New("unexpected observation")
	}
	terminal, err := os.OpenFile(os.DevNull, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	var errOut bytes.Buffer
	a := App{In: terminal, Out: terminal, Err: &errOut}
	code := a.dispatch(context.Background(), cfg, engine, options{Command: "search", Project: true, File: path})
	if code != 1 || !strings.Contains(errOut.String(), "project_store is ephemeral") {
		t.Fatalf("expected project guard, code=%d error=%s", code, errOut.String())
	}
}

func TestApplyPackageSelectionDryRunAndFailure(t *testing.T) {
	cfg, engine, backend, out := browseEngineFixture(t, "brew 'jq'\n", []model.ID{{Kind: model.Formula, Name: "jq"}})
	a := App{Out: out, Err: out}
	selection := tui.PackageSelection{
		Install: []model.ID{{Kind: model.Formula, Name: "ripgrep"}},
		Remove:  []model.ID{{Kind: model.Formula, Name: "jq"}},
	}
	if code := a.applyPackageSelection(context.Background(), cfg, engine, options{DryRun: true}, selection); code != 0 {
		t.Fatalf("dry-run code=%d output=%s", code, out.String())
	}
	if len(backend.calls) != 0 {
		t.Fatalf("dry-run mutated: %v", backend.calls)
	}
	content, _ := os.ReadFile(cfg.Paths.Brewfile)
	if string(content) != "brew 'jq'\n" {
		t.Fatalf("dry-run changed manifest: %q", content)
	}
	text := out.String()
	if !strings.Contains(text, "ripgrep") || !strings.Contains(text, "jq") {
		t.Fatalf("dry-run output: %s", text)
	}
	// A failed install must not run the selected removal.
	_, engine, backend, out = browseEngineFixture(t, "brew 'jq'\n", []model.ID{{Kind: model.Formula, Name: "jq"}})
	backend.fail = model.ID{Kind: model.Formula, Name: "ripgrep"}
	a = App{Out: out, Err: out}
	if code := a.applyPackageSelection(context.Background(), cfg, engine, options{}, selection); code == 0 {
		t.Fatal("failed install returned success")
	}
	if len(backend.calls) != 1 || backend.calls[0] != "install ripgrep" {
		t.Fatalf("failed install also ran removal: %v", backend.calls)
	}
}

func TestBrowseRejectsNoninteractiveAndUnsupportedFlags(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("MALT_PREFIX", filepath.Join(dir, "malt"))
	for _, tc := range []struct {
		args     []string
		contains string
	}{
		{[]string{"browse", "--json"}, "interactive"},
		{[]string{"browse", "one", "two"}, "at most one"},
		{[]string{"browse", "--prune"}, "browse accepts"},
		{[]string{"browse"}, "requires a terminal"},
		{[]string{"search"}, "requires one query"},
	} {
		var out, errOut bytes.Buffer
		a := App{Runner: noNative{}, In: bytes.NewReader(nil), Out: &out, Err: &errOut}
		if code := a.Run(context.Background(), tc.args); code != 2 || !strings.Contains(errOut.String(), tc.contains) {
			t.Fatalf("%v: code=%d err=%s", tc.args, code, errOut.String())
		}
	}
}

func TestCaskMetadataKeepsCanonicalIdentityAcrossTaps(t *testing.T) {
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backend = model.Homebrew
	core := model.ID{Kind: model.Cask, Name: "shared"}
	third := model.ID{Kind: model.Cask, Name: "owner/tap/shared"}
	coreJSON := `{"token":"shared","full_token":"shared","desc":"official app","tap":"homebrew/cask"}`
	thirdJSON := `{"token":"shared","full_token":"owner/tap/shared","desc":"third-party app","tap":"owner/tap"}`
	for _, rows := range []string{coreJSON + "," + thirdJSON, thirdJSON + "," + coreJSON} {
		runner := &browseRunner{reply: func(model.Command) (model.Result, error) {
			return model.Result{Stdout: []byte(`{"casks":[` + rows + `]}`)}, nil
		}}
		a := App{Runner: runner}
		choices := a.prefetchInstalledCaskDetails(context.Background(), cfg, []tui.PackageChoice{{ID: core}, {ID: third}})
		if choices[0].Description != "official app" || choices[1].Description != "third-party app" {
			t.Fatalf("wrong prefetched details: %+v", choices)
		}
		for i, id := range []model.ID{core, third} {
			detail, err := a.describePackage(context.Background(), cfg, id)
			if err != nil || detail.Description != choices[i].Description {
				t.Fatalf("wrong lazy detail for %v: %+v %v", id, detail, err)
			}
		}
	}
}

func TestUninstallExplainsRequestedDependenciesKeptInstalled(t *testing.T) {
	stow := model.ID{Kind: model.Formula, Name: "stow"}
	deno := model.ID{Kind: model.Formula, Name: "deno"}
	zstd := model.ID{Kind: model.Formula, Name: "zstd"}
	ytdlp := model.ID{Kind: model.Formula, Name: "yt-dlp"}
	cfg, engine, backend, out := browseEngineFixture(t, "brew 'stow'\nbrew 'yt-dlp'\n", []model.ID{stow, deno, zstd, ytdlp})
	for i := range backend.snapshot.Packages {
		pkg := &backend.snapshot.Packages[i]
		switch pkg.ID {
		case ytdlp:
			pkg.Dependencies = []model.ID{deno}
		case deno:
			pkg.Dependencies = []model.ID{zstd}
		}
	}
	selection := tui.PackageSelection{Remove: []model.ID{stow, deno, zstd}}
	a := App{Out: out, Err: out}
	ctx := context.Background()
	if code := a.applyPackageSelection(ctx, cfg, engine, options{DryRun: true}, selection); code != 0 {
		t.Fatalf("preview code=%d output=%s", code, out.String())
	}
	if !strings.Contains(out.String(), "Would keep 2 requested packages installed") || !strings.Contains(out.String(), "deno — required by yt-dlp") || !strings.Contains(out.String(), "zstd — required by deno") {
		t.Fatalf("preview hid retained selections: %s", out.String())
	}
	if len(backend.calls) != 0 {
		t.Fatalf("preview mutated packages: %v", backend.calls)
	}
	out.Reset()
	if code := a.applyPackageSelection(ctx, cfg, engine, options{}, selection); code != 0 {
		t.Fatalf("apply code=%d output=%s", code, out.String())
	}
	if len(backend.calls) != 1 || backend.calls[0] != "remove stow" {
		t.Fatalf("removed a required dependency: %v", backend.calls)
	}
	for _, expected := range []string{"Removed 1 package", "Kept 2 requested packages installed", "deno — required by yt-dlp", "zstd — required by deno"} {
		if !strings.Contains(out.String(), expected) {
			t.Fatalf("missing %q in result: %s", expected, out.String())
		}
	}
	content, err := os.ReadFile(cfg.Paths.Brewfile)
	if err != nil || string(content) != "brew 'yt-dlp'\n" {
		t.Fatalf("unexpected declarations %q err=%v", content, err)
	}
	out.Reset()
	if code := a.dispatch(ctx, cfg, engine, options{Command: "uninstall", Args: []string{"deno", "zstd"}, DryRun: true, JSON: true}); code != 0 {
		t.Fatalf("CLI preview code=%d output=%s", code, out.String())
	}
	if !strings.Contains(out.String(), `"requested_retained"`) {
		t.Fatalf("structured output lacks explicit retention: %s", out.String())
	}
}
