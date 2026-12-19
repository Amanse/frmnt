package malt

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"frmnt/internal/model"
)

type fake struct {
	outputs  map[string]string
	failures map[string]error
	calls    []model.Command
}

func (f *fake) Run(ctx context.Context, c model.Command) (model.Result, error) {
	f.calls = append(f.calls, c)
	key := strings.Join(c.Args, " ")
	if err := f.failures[key]; err != nil {
		return model.Result{}, err
	}
	if key == "list --formula --quiet" || key == "list --cask --quiet" {
		if out, ok := f.outputs[key]; ok {
			return model.Result{Stdout: []byte(out)}, nil
		}
		raw := f.outputs["list --json"]
		if raw == "" {
			return model.Result{}, nil
		}
		rows, err := parseListing([]byte(raw), "")
		if err != nil {
			return model.Result{}, err
		}
		kind := model.Formula
		if key == "list --cask --quiet" {
			kind = model.Cask
		}
		var names []string
		for _, p := range rows {
			if p.ID.Kind == kind {
				names = append(names, p.ID.Name[strings.LastIndex(p.ID.Name, "/")+1:])
			}
		}
		return model.Result{Stdout: []byte(strings.Join(names, "\n"))}, nil
	}
	out, ok := f.outputs[key]
	if !ok {
		return model.Result{}, fmt.Errorf("unexpected command %s", key)
	}
	return model.Result{Stdout: []byte(out)}, nil
}
func makeReader(t *testing.T, f *fake) *Reader {
	t.Helper()
	r, err := New("/opt/homebrew/bin/malt", "/opt/malt", "/opt/homebrew/bin/brew", f)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func TestInventory(t *testing.T) {
	f := &fake{outputs: map[string]string{
		"list --json":                  `{"formulae":[{"name":"foo","version":"1","tap":"homebrew/core","pinned":true},{"name":"bar","version":"2"}],"casks":[{"token":"foo","version":"3","tap":"homebrew/cask"}]}`,
		"tap --json":                   `[{"name":"acme/tools","commit_sha":null}]`,
		"list --tap acme/tools --json": `{"installed":[{"name":"bar","type":"formula","version":"2","pinned":false}],"formulae":[{"name":"bar","version":"2","pinned":false}],"casks":[]}`,
		"deps foo --installed --json":  `[{"formula":"foo","depends_on":["bar"]}]`,
		"deps bar --installed --json":  `[{"formula":"bar","depends_on":[]}]`,
	}}
	s, err := makeReader(t, f).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.Backend != model.Malt || s.Prefix != "/opt/malt" || len(s.Packages) != 4 {
		t.Fatalf("%+v", s)
	}
	byID := map[model.ID]model.Package{}
	for _, p := range s.Packages {
		byID[p.ID] = p
	}
	foo := byID[model.ID{Kind: model.Formula, Name: "foo"}]
	if !foo.DependenciesComplete || foo.Pinned == nil || !*foo.Pinned || foo.Requested != nil || !reflect.DeepEqual(foo.Dependencies, []model.ID{{Kind: model.Formula, Name: "acme/tools/bar"}}) {
		t.Fatalf("%+v", foo)
	}
	cask := byID[model.ID{Kind: model.Cask, Name: "foo"}]
	if cask.DependenciesComplete || cask.Pinned != nil {
		t.Fatalf("%+v", cask)
	}
	for _, c := range f.calls {
		if c.Args[0] == "deps" && strings.Contains(c.Args[1], "/") {
			t.Fatalf("qualified native lookup: %+v", c)
		}
		if c.Executable != "/opt/homebrew/bin/malt" || c.Env["MALT_PREFIX"] != "/opt/malt" || c.Env["MALT_BREW_PATH"] != "/opt/homebrew/bin/brew" {
			t.Fatalf("unsafe command %+v", c)
		}
		if c.Args[0] != "list" && c.Args[0] != "tap" && c.Args[0] != "deps" {
			t.Fatal(c)
		}
	}
}
func TestEmptyCorroboration(t *testing.T) {
	for _, tc := range []struct {
		typed   string
		fail    bool
		wantErr bool
	}{
		{"", false, false}, {`{"formulae":[]}`, false, false}, {`{"formulae":[{"name":"x"}]}`, false, true}, {"garbage", false, true}, {"", true, true},
	} {
		f := &fake{outputs: map[string]string{"list --json": "", "list --formula --json": tc.typed, "list --cask --json": "", "tap --json": "[]"}, failures: map[string]error{}}
		if tc.fail {
			f.failures["list --cask --json"] = errors.New("failed")
		}
		_, err := makeReader(t, f).Inventory(context.Background())
		if (err != nil) != tc.wantErr {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
func TestInvalidListings(t *testing.T) {
	for _, list := range []string{"null", "{}", "oops", `{"formulae":[],"casks":null}`, `{"formulae":[{}],"casks":[]}`, `{"formulae":[{"name":"a"},{"name":"a"}],"casks":[]}`, `{"formulae":[{"name":"--evil"}],"casks":[]}`} {
		f := &fake{outputs: map[string]string{"list --json": list, "tap --json": "[]"}}
		if _, err := makeReader(t, f).Inventory(context.Background()); err == nil {
			t.Errorf("accepted %s", list)
		}
	}
}
func TestFailedQueriesAndAmbiguousDependencies(t *testing.T) {
	f := &fake{outputs: map[string]string{
		"list --json":                   `{"formulae":[{"name":"foo"},{"name":"x","tap":"a/b"},{"name":"x","tap":"c/d"}],"casks":[]}`,
		"tap --json":                    "[]",
		"deps foo --installed --json":   `[{"formula":"foo","depends_on":["x","missing"]}]`,
		"deps c/d/x --installed --json": "bad",
	}, failures: map[string]error{"deps a/b/x --installed --json": errors.New("failed")}}
	s, err := makeReader(t, f).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Warnings) != 5 {
		t.Fatalf("%+v", s)
	}
	for _, c := range f.calls {
		if c.Args[0] == "deps" && c.Args[1] == "x" {
			t.Fatalf("ambiguous native lookup: %+v", c)
		}
	}
	for _, p := range s.Packages {
		if p.DependenciesComplete {
			t.Fatalf("unexpected complete %+v", p)
		}
	}
	f.failures["tap --json"] = errors.New("failed")
	if _, err := makeReader(t, f).Inventory(context.Background()); err == nil {
		t.Fatal("accepted failed tap query")
	}
	f.failures["list --json"] = errors.New("failed")
	if _, err := makeReader(t, f).Inventory(context.Background()); err == nil {
		t.Fatal("accepted failed list query")
	}
}
func TestPaths(t *testing.T) {
	for _, paths := range [][3]string{{"malt", "/m", "/b"}, {"/m", "relative", "/b"}, {"/m", "/malt", "brew"}, {"/b", "/m", "/b"}, {"/m", "/", "/b"}} {
		if _, err := New(paths[0], paths[1], paths[2], &fake{}); err == nil {
			t.Errorf("accepted %v", paths)
		}
	}
}

func TestTapWithoutInstallationDatabase(t *testing.T) {
	f := &fake{outputs: map[string]string{
		"list --json": "", "list --formula --json": "", "list --cask --json": "",
		"tap --json":                   `[{"name":"acme/tools","commit_sha":null}]`,
		"list --tap acme/tools --json": "",
	}}
	s, err := makeReader(t, f).Inventory(context.Background())
	if err != nil || len(s.Packages) != 1 || s.Packages[0].ID != (model.ID{Kind: model.Tap, Name: "acme/tools"}) {
		t.Fatalf("%+v %v", s, err)
	}
	f.outputs["list --json"] = `{"installed":[{"name":"foo","type":"formula","version":"1","pinned":false}],"formulae":[{"name":"foo","version":"1","pinned":false}],"casks":[]}`
	_, err = makeReader(t, f).Inventory(context.Background())
	if err == nil {
		t.Fatal("accepted empty filtered output with installed packages")
	}
}

func TestDependencyQueryFailureRemainsIncomplete(t *testing.T) {
	f := &fake{outputs: map[string]string{
		"list --json": `{"installed":[{"name":"foo","type":"formula","version":"1","pinned":false}],"formulae":[{"name":"foo","version":"1","pinned":false}],"casks":[]}`,
		"tap --json":  "[]",
	}, failures: map[string]error{"deps foo --installed --json": errors.New("failed")}}
	s, err := makeReader(t, f).Inventory(context.Background())
	if err != nil || len(s.Packages) != 1 || s.Packages[0].DependenciesComplete {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestInstalledLegacyDisagreement(t *testing.T) {
	for _, data := range []string{
		`{"installed":[],"formulae":[{"name":"foo","version":"1"}],"casks":[]}`,
		`{"installed":[{"name":"foo","type":"formula","version":"1","pinned":true}],"formulae":[{"name":"foo","version":"1","pinned":false}],"casks":[]}`,
		`{"installed":[{"name":"foo","type":"formula","version":"1"}],"formulae":[{"name":"foo","version":"2"}],"casks":[]}`,
		`{"installed":[],"formulae":[]}`,
		`{"installed":[],"formulae":[],"casks":null}`,
		`{"installed":[{"name":"foo","type":"cask","version":"1"}],"formulae":[],"casks":[]}`,
	} {
		if _, err := parseListing([]byte(data), ""); err == nil {
			t.Errorf("accepted contradictory listing %s", data)
		}
	}
}
func TestUnknownTapProvenance(t *testing.T) {
	f := &fake{outputs: map[string]string{
		"list --json":                 `{"installed":[{"name":"foo","type":"formula","version":"1","pinned":false}],"formulae":[{"name":"foo","version":"1","pinned":false}],"casks":[]}`,
		"tap --json":                  "[]",
		"deps foo --installed --json": `[{"formula":"foo","depends_on":[]}]`,
	}}
	s, err := makeReader(t, f).Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(s.Warnings, "\n"), "Unknown tap provenance for formula: foo") {
		t.Fatalf("%+v", s)
	}
}
