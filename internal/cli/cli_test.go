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
	_, separate, err := a.projectStoreConfig(cfg)
	if err != nil || separate {
		t.Fatalf("ephemeral default: %v %v", separate, err)
	}
	cfg.ProjectStore = "malt"
	pc, separate, err := a.projectStoreConfig(cfg)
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
	var out, errOut bytes.Buffer
	a := App{Runner: noNative{}, In: bytes.NewReader(nil), Out: &out, Err: &errOut}
	if code := a.Run(context.Background(), []string{"gc", "--projects"}); code == 0 || !strings.Contains(errOut.String(), "ephemeral") {
		t.Fatalf("code=%d %s", code, errOut.String())
	}
}
