package cli

import (
	"bytes"
	"context"
	"errors"
	"frmnt/internal/config"
	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"frmnt/internal/plan"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type noNative struct{}

func (noNative) Run(context.Context, model.Command) (model.Result, error) {
	return model.Result{}, errors.New("unexpected native command")
}
func TestOptionsPreserveChildFlags(t *testing.T) {
	o, e := parse([]string{"--backend", "malt", "exec", "--formulae=jq,yq", "./script.sh", "--flag", "--version"})
	if e != nil || o.Command != "exec" || o.Formulae != "jq,yq" || !reflect.DeepEqual(o.Args, []string{"./script.sh", "--flag", "--version"}) {
		t.Fatalf("%+v %v", o, e)
	}
}
func TestShimFreshConfiguration(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("MALT_PREFIX", filepath.Join(dir, "malt"))
	var out, errOut bytes.Buffer
	a := App{Runner: noNative{}, In: bytes.NewReader(nil), Out: &out, Err: &errOut}
	if code := a.Run(context.Background(), []string{"shim", "install", "--name", "brew"}); code != 0 {
		t.Fatalf("code=%d %s", code, errOut.String())
	}
	p := filepath.Join(dir, "data", "frmnt", "shims", "brew")
	if st, e := os.Stat(p); e != nil || st.Mode().Perm() != 0755 {
		t.Fatalf("%v %v", st, e)
	}
	if code := a.Run(context.Background(), []string{"shim", "uninstall", "--name", "brew"}); code != 0 {
		t.Fatal(errOut.String())
	}
	if _, e := os.Stat(p); !os.IsNotExist(e) {
		t.Fatal(e)
	}
}

type aliasRunner struct{}

func (aliasRunner) Run(context.Context, model.Command) (model.Result, error) {
	return model.Result{Stdout: []byte(`{"formulae":[{"full_name":"python@3"}],"casks":[]}`)}, nil
}
func TestProjectFormulaAliasRoots(t *testing.T) {
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backend = model.Homebrew
	doc, err := manifest.Parse([]byte("brew 'python'\n"))
	if err != nil {
		t.Fatal(err)
	}
	a := App{Runner: aliasRunner{}}
	roots, err := a.projectFormulaRoots(context.Background(), cfg, model.Snapshot{}, doc)
	if err != nil || !reflect.DeepEqual(roots, []model.ID{{Kind: model.Formula, Name: "python@3"}}) {
		t.Fatalf("%v %v", roots, err)
	}
}

func TestChooseProviderNoninteractiveListsCandidates(t *testing.T) {
	var out, errOut bytes.Buffer
	a := App{In: bytes.NewReader(nil), Out: &out, Err: &errOut}
	candidates := []providerCandidate{
		{ID: model.ID{Kind: model.Formula, Name: "go"}},
		{ID: model.ID{Kind: model.Formula, Name: "go@1.26"}, Installed: true},
	}
	if _, err := a.chooseProvider(context.Background(), options{}, "go", candidates); err == nil || !strings.Contains(err.Error(), "go@1.26") || !strings.Contains(err.Error(), "--formulae") {
		t.Fatalf("unexpected error: %v", err)
	}
	if id, err := a.chooseProvider(context.Background(), options{}, "go", candidates[:1]); err != nil || id.Name != "go" {
		t.Fatalf("%v %v", id, err)
	}
}

func TestDefaultCommandIsBrowseAndHelpPrintsReference(t *testing.T) {
	o, err := parse(nil)
	if err != nil || o.Command != "browse" || len(o.Args) != 0 {
		t.Fatalf("default parse = %+v %v", o, err)
	}
	for _, args := range [][]string{{"--help"}, {"-h"}, {"help"}} {
		o, err = parse(args)
		if err != nil || o.Command != "help" {
			t.Fatalf("%v parse = %+v %v", args, o, err)
		}
	}
	var out, errOut bytes.Buffer
	a := App{In: bytes.NewReader(nil), Out: &out, Err: &errOut}
	if code := a.Run(context.Background(), []string{"--help"}); code != 0 || !strings.Contains(out.String(), "store [init|status]") || !strings.Contains(out.String(), "browse [QUERY]") {
		t.Fatalf("--help code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}

func TestBareInvocationReachesPackageBrowser(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("MALT_PREFIX", filepath.Join(dir, "malt"))
	var out, errOut bytes.Buffer
	a := App{Runner: noNative{}, In: bytes.NewReader(nil), Out: &out, Err: &errOut}
	if code := a.Run(context.Background(), nil); code != 2 || !strings.Contains(errOut.String(), "package browser requires a terminal") {
		t.Fatalf("bare invocation code=%d out=%q err=%q", code, out.String(), errOut.String())
	}
}

func TestVerboseFlag(t *testing.T) {
	o, err := parse([]string{"install", "node", "--verbose"})
	if err != nil || !o.Verbose || o.Command != "install" {
		t.Fatalf("%+v %v", o, err)
	}
}

func TestRenderHidesRetainedAndGroupsWarnings(t *testing.T) {
	var out, errOut bytes.Buffer
	a := App{Out: &out, Err: &errOut}
	id := model.ID{Kind: model.Formula, Name: "huge-dependency"}
	report := statusReport{
		Backend: model.Homebrew,
		Inventory: model.Snapshot{Prefix: "/opt/homebrew", Verified: true, Warnings: []string{
			"installed dependency metadata unavailable for cask alpha",
			"installed dependency metadata unavailable for cask beta",
			"installed dependency metadata unavailable for cask gamma",
		}},
		Plan:         &plan.Plan{Retained: []plan.Action{{ID: id, Reason: "desired"}}},
		OtherBackend: &backendSummary{Backend: model.Malt, Error: "lstat /opt/malt: no such file or directory"},
	}
	if code := a.render(options{}, report); code != 0 {
		t.Fatal(code)
	}
	text := out.String()
	if strings.Contains(text, "huge-dependency") || strings.Contains(text, "Other backend") || !strings.Contains(text, "Retained: 1 packages") {
		t.Fatal(text)
	}
	if strings.Contains(errOut.String(), "gamma") || !strings.Contains(errOut.String(), "3 packages") {
		t.Fatal(errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := a.render(options{Verbose: true}, report); code != 0 {
		t.Fatal(code)
	}
	if !strings.Contains(out.String(), "huge-dependency") || !strings.Contains(out.String(), "Other backend malt: unavailable") || !strings.Contains(errOut.String(), "gamma") {
		t.Fatal(out.String(), errOut.String())
	}
}

func TestProjectStoreSelectionAndAddedIDs(t *testing.T) {
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	a := App{}
	pc, separate, err := a.projectStoreConfig(cfg)
	if err != nil || !separate || pc.Backend != model.Homebrew || pc.Brew.Prefix != cfg.Paths.Store || pc.Brew.Executable != filepath.Join(cfg.Paths.Store, "bin", "brew") || pc.Paths.Brewfile == cfg.Paths.Brewfile {
		t.Fatalf("%+v %v %v", pc, separate, err)
	}
	cfg.ProjectStore = "ephemeral"
	if _, separate, err := a.projectStoreConfig(cfg); err != nil || separate {
		t.Fatalf("ephemeral: %v %v", separate, err)
	}
	cfg.ProjectStore = "malt"
	pc, separate, err = a.projectStoreConfig(cfg)
	if err != nil || !separate || pc.Backend != model.Malt || pc.Paths.Brewfile == cfg.Paths.Brewfile {
		t.Fatalf("%+v %v %v", pc, separate, err)
	}
	before := model.Snapshot{Packages: []model.Package{{ID: model.ID{Kind: model.Formula, Name: "one"}}}}
	after := model.Snapshot{Packages: []model.Package{{ID: model.ID{Kind: model.Formula, Name: "one"}}, {ID: model.ID{Kind: model.Formula, Name: "two"}}}}
	added := addedPackageIDs(before, after)
	if len(added) != 1 || added[0].Name != "two" {
		t.Fatalf("%+v", added)
	}
}

func TestGCProjectsEphemeralIsActionable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("MALT_PREFIX", filepath.Join(dir, "malt"))
	conf := filepath.Join(dir, "config", "frmnt")
	if err := os.MkdirAll(conf, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(conf, "config.yml"), []byte("backend: brew\nproject_store: ephemeral\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	a := App{Runner: noNative{}, In: bytes.NewReader(nil), Out: &out, Err: &errOut}
	if code := a.Run(context.Background(), []string{"gc", "--projects"}); code == 0 || !strings.Contains(errOut.String(), "ephemeral") {
		t.Fatalf("code=%d %s", code, errOut.String())
	}
}

func TestEnsureFrmntStoreBootstrap(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source-brew")
	if err := os.MkdirAll(filepath.Join(src, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "Library", "Homebrew"), 0700); err != nil {
		t.Fatal(err)
	}
	script := []byte("#!/bin/bash\necho fixture\n")
	if err := os.WriteFile(filepath.Join(src, "bin", "brew"), script, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "Library", "Homebrew", "brew.sh"), []byte("# fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Brew.Prefix = src
	cfg.Brew.Executable = filepath.Join(src, "bin", "brew")
	cfg.Paths.Data = filepath.Join(dir, "data")
	cfg.Paths.Store = filepath.Join(cfg.Paths.Data, "store")
	cfg.Paths.Brewfile = filepath.Join(cfg.Paths.Data, "Brewfile")
	cfg.Paths.State = filepath.Join(dir, "state")
	cfg.Paths.Config = filepath.Join(dir, "config.yml")
	for i := 0; i < 2; i++ {
		if err := ensureFrmntStore(cfg); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(filepath.Join(cfg.Paths.Store, "bin", "brew"))
	if err != nil || !bytes.Equal(got, script) {
		t.Fatalf("%q %v", got, err)
	}
	info, err := os.Stat(filepath.Join(cfg.Paths.Store, "bin", "brew"))
	if err != nil || info.Mode().Perm()&0111 == 0 {
		t.Fatalf("%v %v", info, err)
	}
	link, err := os.Readlink(filepath.Join(cfg.Paths.Store, "Library", "Homebrew"))
	srcResolved, _ := filepath.EvalSymlinks(src)
	if err != nil || link != filepath.Join(srcResolved, "Library", "Homebrew") {
		t.Fatalf("%q %v", link, err)
	}
	if !frmntStoreReady(cfg) {
		t.Fatal("store not ready after bootstrap")
	}
}

func TestStoreInitCommand(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source-brew")
	if err := os.MkdirAll(filepath.Join(src, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "Library", "Homebrew"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "bin", "brew"), []byte("#!/bin/bash\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "Library", "Homebrew", "brew.sh"), []byte("# fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	conf := filepath.Join(dir, "config", "frmnt")
	if err := os.MkdirAll(conf, 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(conf, "config.yml")
	content := "backend: brew\nbrew:\n  prefix: " + src + "\n  executable: " + filepath.Join(src, "bin", "brew") + "\n"
	if err := os.WriteFile(configPath, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	a := App{Runner: noNative{}, In: bytes.NewReader(nil), Out: &out, Err: &errOut}
	if code := a.Run(context.Background(), []string{"store", "init"}); code != 0 {
		t.Fatalf("code=%d %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "frmnt store ready") || !frmntStoreReady(mustConfig(t, configPath)) {
		t.Fatalf("%s", out.String())
	}
}

func mustConfig(t *testing.T, path string) config.Config {
	t.Helper()
	c, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRenderSyncedHeadlineAndColor(t *testing.T) {
	var out, errOut bytes.Buffer
	resetColorEnv(t)
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("FORCE_COLOR", "1")
	a := App{Out: &out, Err: &errOut}
	report := statusReport{
		Backend:   model.Homebrew,
		Manifest:  "/tmp/Brewfile",
		Inventory: model.Snapshot{Prefix: "/opt/homebrew", Verified: true},
		Plan:      &plan.Plan{},
	}
	if code := a.render(options{}, report); code != 0 {
		t.Fatal(code)
	}
	text := out.String()
	if !strings.Contains(text, "\x1b[") {
		t.Fatalf("forced color output has no ANSI: %q", text)
	}
	firstLine := strings.SplitN(text, "\n", 2)[0]
	if !strings.Contains(firstLine, "All in sync") || !strings.Contains(firstLine, "\x1b[1;38;5;79m") {
		t.Fatalf("headline is not highlighted: %q", firstLine)
	}
	if !strings.Contains(text, "inventory verified: true") {
		t.Fatalf("missing status details: %q", text)
	}
	out.Reset()
	report.Plan = &plan.Plan{Install: []plan.Action{{ID: model.ID{Kind: model.Formula, Name: "jq"}, Reason: "desired and missing"}}}
	if code := a.render(options{}, report); code != 0 {
		t.Fatal(code)
	}
	if first := strings.SplitN(out.String(), "\n", 2)[0]; !strings.Contains(first, "Out of sync") || !strings.Contains(first, "\x1b[1;38;5;179m") {
		t.Fatalf("drift headline missing: %q", first)
	}
}

func TestRenderPlainOutputHasNoANSI(t *testing.T) {
	var out, errOut bytes.Buffer
	t.Setenv("NO_COLOR", "1")
	a := App{Out: &out, Err: &errOut}
	report := statusReport{
		Backend:   model.Malt,
		Manifest:  "/tmp/Brewfile",
		Inventory: model.Snapshot{Prefix: "/opt/malt", Verified: true},
		Plan:      &plan.Plan{},
	}
	if code := a.render(options{}, report); code != 0 {
		t.Fatal(code)
	}
	if strings.Contains(out.String(), "\x1b[") || !strings.Contains(out.String(), "All in sync") {
		t.Fatalf("unexpected plain output: %q", out.String())
	}
}

func TestProgressFrameShowsNixCounterAndLastLine(t *testing.T) {
	st := styleSet{color: false}
	id := model.ID{Kind: model.Formula, Name: "alpha"}
	parsed := parseNativeProgressLine("\x1b[31m==> Pouring alpha\x1b[0m")
	lines := progressFrame(progressSnapshot{
		action:    "Installing",
		id:        id,
		completed: 1,
		total:     2,
		stage:     parsed.stage,
		line:      parsed.text,
		frame:     5,
	}, 100, st)
	if len(lines) != 2 {
		t.Fatalf("lines: %q", lines)
	}
	if !strings.Contains(lines[0], "[1/2] Installing formula alpha") {
		t.Fatalf("header: %q", lines[0])
	}
	if strings.Contains(lines[0], "%") || strings.Contains(lines[0], "█") {
		t.Fatalf("legacy bar or percent leaked into header: %q", lines[0])
	}
	if !strings.Contains(lines[1], "pour") || !strings.Contains(lines[1], "alpha") || strings.Contains(lines[1], "\x1b") {
		t.Fatalf("detail: %q", lines[1])
	}
	for _, line := range lines {
		if len([]rune(line)) > 100 {
			t.Fatalf("line too wide: %q", line)
		}
	}
	if got := cleanProgressLine("tab\there\x07"); got != "tab here" {
		t.Fatalf("cleaned %q", got)
	}
}

func TestEnsureFrmntStoreRepairsAccidentalHomebrewClone(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source-brew")
	if err := os.MkdirAll(filepath.Join(src, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "Library", "Homebrew"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "bin", "brew"), []byte("#!/bin/bash\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "Library", "Homebrew", "brew.sh"), []byte("# fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Brew.Prefix = src
	cfg.Brew.Executable = filepath.Join(src, "bin", "brew")
	cfg.Paths.Data = filepath.Join(dir, "data")
	cfg.Paths.Store = filepath.Join(cfg.Paths.Data, "store")
	cfg.Paths.Brewfile = filepath.Join(cfg.Paths.Data, "Brewfile")
	cfg.Paths.State = filepath.Join(dir, "state")
	cfg.Paths.Config = filepath.Join(dir, "config.yml")
	// Simulate `brew update --auto-update` cloning the whole repository into
	// the store after an earlier initialization.
	if err := os.MkdirAll(filepath.Join(cfg.Paths.Store, "Library", "Homebrew", "cmd"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Paths.Store, "Library", "Homebrew", "brew.sh"), []byte("# clone library\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.Paths.Store, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Paths.Store, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/Homebrew/brew\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.Paths.Store, "Cellar", "kept", "1.0"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.Paths.Store, "docs"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Paths.Store, "README.md"), []byte("clone fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Paths.Store, "Library", "README.md"), []byte("clone fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ensureFrmntStore(cfg); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(cfg.Paths.Store, "Library", "Homebrew"))
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("clone not repaired: %v %v", info, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Paths.Store, ".git")); !os.IsNotExist(err) {
		t.Fatalf(".git not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Paths.Store, "Cellar", "kept", "1.0")); err != nil {
		t.Fatalf("installed package lost: %v", err)
	}
	for _, preserved := range []string{filepath.Join(cfg.Paths.Store, "docs"), filepath.Join(cfg.Paths.Store, "README.md"), filepath.Join(cfg.Paths.Store, "Library", "README.md")} {
		if _, err := os.Stat(preserved); err != nil {
			t.Fatalf("unrelated data removed %s: %v", preserved, err)
		}
	}
	if !frmntStoreReady(cfg) {
		t.Fatal("repaired store not ready")
	}
}

func TestAdoptRejectsUnsupportedScopeFlags(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("MALT_PREFIX", filepath.Join(dir, "malt"))
	for _, args := range [][]string{
		{"adopt", "--projects"},
		{"adopt", "--formulae=jq"},
		{"adopt", "--name", "jq"},
	} {
		var out, errOut bytes.Buffer
		a := App{Runner: noNative{}, In: bytes.NewReader(nil), Out: &out, Err: &errOut}
		if code := a.Run(context.Background(), args); code != 2 || !strings.Contains(errOut.String(), "adopt accepts") {
			t.Fatalf("%v code=%d %s", args, code, errOut.String())
		}
	}
}

func TestBackendAbsentDistinguishesPartialInstallation(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Malt.Prefix = filepath.Join(dir, "malt")
	cfg.Malt.Executable = filepath.Join(dir, "bin", "malt")
	if !backendAbsent(cfg, model.Malt) {
		t.Fatal("complete absence not detected")
	}
	if err := os.MkdirAll(cfg.Malt.Prefix, 0700); err != nil {
		t.Fatal(err)
	}
	if backendAbsent(cfg, model.Malt) {
		t.Fatal("partially installed backend treated as absent")
	}
}
