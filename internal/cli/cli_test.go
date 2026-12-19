package cli

import (
	"bytes"
	"context"
	"errors"
	"frmnt/internal/config"
	"frmnt/internal/manifest"
	"frmnt/internal/model"
	"os"
	"path/filepath"
	"reflect"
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
