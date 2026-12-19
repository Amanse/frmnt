package homebrew

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"frmnt/internal/model"
)

type fakeRunner struct {
	info, taps            string
	prefix                *string
	formulaList, caskList *string
	fail                  string
	calls                 []model.Command
}

func (f *fakeRunner) Run(_ context.Context, c model.Command) (model.Result, error) {
	f.calls = append(f.calls, c)
	if len(c.Args) > 0 && (c.Args[0] == f.fail || strings.Join(c.Args, " ") == f.fail) {
		return model.Result{Stdout: []byte("[]")}, errors.New("failed")
	}
	if reflect.DeepEqual(c.Args, []string{"info", "--json=v2", "--installed"}) {
		return model.Result{Stdout: []byte(f.info)}, nil
	}
	if reflect.DeepEqual(c.Args, []string{"--prefix"}) {
		prefix := "/opt/homebrew"
		if f.prefix != nil {
			prefix = *f.prefix
		}
		return model.Result{Stdout: []byte(prefix + "\n")}, nil
	}
	if reflect.DeepEqual(c.Args, []string{"list", "--formula"}) || reflect.DeepEqual(c.Args, []string{"list", "--cask"}) {
		var inv struct {
			Formulae []formula `json:"formulae"`
			Casks    []cask    `json:"casks"`
		}
		if err := json.Unmarshal([]byte(f.info), &inv); err != nil {
			return model.Result{}, err
		}
		var names []string
		var override *string
		if c.Args[1] == "--formula" {
			for _, x := range inv.Formulae {
				names = append(names, x.Name)
			}
			override = f.formulaList
		} else {
			for _, x := range inv.Casks {
				names = append(names, x.Token)
			}
			override = f.caskList
		}
		out := strings.Join(names, "\n")
		if override != nil {
			out = *override
		}
		return model.Result{Stdout: []byte(out)}, nil
	}
	if reflect.DeepEqual(c.Args, []string{"tap"}) {
		return model.Result{Stdout: []byte(f.taps)}, nil
	}
	return model.Result{}, errors.New("unexpected command")
}

const fixture = `{
 "formulae":[
 {"name":"foo","full_name":"foo","tap":"homebrew/core","pinned":true,
 "installed":[{"version":"1","installed_on_request":false,"runtime_dependencies":[{"full_name":"oldbar"}]},
 {"version":"2","installed_on_request":true,"runtime_dependencies":[{"full_name":"third/tap/baz"}]}]},
 {"name":"bar","full_name":"bar","tap":"homebrew/core","oldnames":["oldbar"],
 "installed":[{"version":"1","installed_on_request":false,"runtime_dependencies":[]}]},
 {"name":"baz","full_name":"third/tap/baz","tap":"third/tap",
 "installed":[{"version":"3","runtime_dependencies":[]}]}
 ],
 "casks":[{"token":"foo","full_token":"foo","tap":"homebrew/cask","installed":"4","pinned":false,"depends_on":{"formula":["bar"]}}]
}`

func TestInventory(t *testing.T) {
	f := &fakeRunner{info: fixture, taps: "third/tap\n"}
	r, err := New(f, "/opt/homebrew/bin/brew", "/opt/homebrew")
	if err != nil {
		t.Fatal(err)
	}
	s, err := r.Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.Backend != model.Homebrew || s.Prefix != "/opt/homebrew" || len(s.Packages) != 5 {
		t.Fatalf("%+v", s)
	}
	pk := map[model.ID]model.Package{}
	for _, p := range s.Packages {
		pk[p.ID] = p
	}
	foo := pk[model.ID{Kind: model.Formula, Name: "foo"}]
	if !reflect.DeepEqual(foo.Versions, []string{"1", "2"}) || foo.Requested == nil || !*foo.Requested || foo.Pinned == nil || !*foo.Pinned || !foo.DependenciesComplete {
		t.Fatalf("%+v", foo)
	}
	if !reflect.DeepEqual(foo.Dependencies, []model.ID{{Kind: model.Formula, Name: "bar"}, {Kind: model.Formula, Name: "third/tap/baz"}}) {
		t.Fatalf("%+v", foo.Dependencies)
	}
	bar := pk[model.ID{Kind: model.Formula, Name: "bar"}]
	if bar.Requested == nil || *bar.Requested || !bar.DependenciesComplete || bar.Pinned != nil {
		t.Fatalf("%+v", bar)
	}
	baz := pk[model.ID{Kind: model.Formula, Name: "third/tap/baz"}]
	if baz.Requested != nil {
		t.Fatal(baz)
	}
	cask := pk[model.ID{Kind: model.Cask, Name: "foo"}]
	if cask.DependenciesComplete || cask.Requested != nil || cask.Pinned == nil || *cask.Pinned || len(s.Warnings) != 2 {
		t.Fatalf("%+v %+v", cask, s.Warnings)
	}
	if len(f.calls) != 5 {
		t.Fatal(f.calls)
	}
	for _, c := range f.calls {
		if c.Executable != "/opt/homebrew/bin/brew" || c.Env["HOMEBREW_NO_AUTO_UPDATE"] != "1" {
			t.Fatal(c)
		}
	}
}
func TestBadObservations(t *testing.T) {
	tests := []struct{ name, info, taps, fail string }{
		{"failed info", fixture, "", "info"}, {"failed tap", fixture, "", "tap"},
		{"malformed", "{", "", ""}, {"null", "null", "", ""}, {"missing list", `{"formulae":[]}`, "", ""},
		{"null list", `{"formulae":null,"casks":[]}`, "", ""},
		{"trailing", fixture + "x", "", ""},
		{"duplicate formula", strings.Replace(fixture, `"name":"bar","full_name":"bar"`, `"name":"foo","full_name":"foo"`, 1), "", ""},
		{"duplicate tap", fixture, "third/tap\nthird/tap\n", ""},
		{"invalid tap", fixture, "garbage\n", ""},
		{"no kegs", `{"formulae":[{"name":"foo","full_name":"foo","tap":"homebrew/core","installed":[]}],"casks":[]}`, "", ""},
		{"missing cask version", `{"formulae":[],"casks":[{"token":"foo","full_token":"foo","tap":"homebrew/cask"}]}`, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeRunner{info: tt.info, taps: tt.taps, fail: tt.fail}
			r, _ := New(f, "/opt/homebrew/bin/brew", "/opt/homebrew")
			if _, err := r.Inventory(context.Background()); err == nil {
				t.Fatal("expected failure")
			}
		})
	}
}
func TestUnknownDependencies(t *testing.T) {
	f := &fakeRunner{info: `{"formulae":[{"name":"foo","full_name":"foo","tap":"homebrew/core","installed":[{"version":"1"},{"version":"2","runtime_dependencies":[{"full_name":"missing"}]}]}],"casks":[]}`}
	r, _ := New(f, "/opt/homebrew/bin/brew", "/opt/homebrew")
	s, err := r.Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p := s.Packages[0]
	if p.DependenciesComplete || p.Requested != nil || len(s.Warnings) == 0 || len(p.Dependencies) != 1 {
		t.Fatalf("%+v", p)
	}
}
func TestExplicitPaths(t *testing.T) {
	for _, paths := range [][2]string{{"brew", "/opt/homebrew"}, {"//opt/homebrew/bin/brew", "/opt/homebrew"}, {"/opt/homebrew/bin/brew", "relative"}, {"/usr/local/bin/brew", "/opt/homebrew"}} {
		if _, err := New(&fakeRunner{}, paths[0], paths[1]); err == nil {
			t.Fatal(paths)
		}
	}
	if _, err := New(nil, "/opt/homebrew/bin/brew", "/opt/homebrew"); err == nil {
		t.Fatal("nil runner")
	}
}

func TestCorroboration(t *testing.T) {
	wrongPrefix := "/other/homebrew"
	empty := ""
	partial := "foo\nbar"
	extra := "foo\nbar\nthird/tap/baz\nmissing"
	duplicate := "foo\nfoo\nbar\nbaz"
	for _, tt := range []struct {
		name   string
		runner fakeRunner
	}{
		{"wrong prefix", fakeRunner{info: fixture, prefix: &wrongPrefix}},
		{"empty formula listing", fakeRunner{info: fixture, formulaList: &empty}},
		{"partial formula listing", fakeRunner{info: fixture, formulaList: &partial}},
		{"extra formula listing", fakeRunner{info: fixture, formulaList: &extra}},
		{"duplicate listing", fakeRunner{info: fixture, formulaList: &duplicate}},
		{"empty cask listing", fakeRunner{info: fixture, caskList: &empty}},
		{"empty JSON", fakeRunner{info: `{"formulae":[],"casks":[]}`, formulaList: &partial}},
		{"failed prefix", fakeRunner{info: fixture, fail: "--prefix"}},
		{"failed formula list", fakeRunner{info: fixture, fail: "list --formula"}},
		{"failed cask list", fakeRunner{info: fixture, fail: "list --cask"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _ := New(&tt.runner, "/opt/homebrew/bin/brew", "/opt/homebrew")
			if _, err := r.Inventory(context.Background()); err == nil {
				t.Fatal("expected failure")
			}
		})
	}
}

func TestThirdPartyCannotResolveBareCoreReceipt(t *testing.T) {
	f := &fakeRunner{info: `{"formulae":[
 {"name":"root","full_name":"root","tap":"homebrew/core","installed":[{"version":"1","runtime_dependencies":[{"full_name":"foo"},{"full_name":"third/tap/foo"}]}]},
 {"name":"foo","full_name":"third/tap/foo","tap":"third/tap","installed":[{"version":"1","runtime_dependencies":[]}]}
 ],"casks":[]}`}
	r, _ := New(f, "/opt/homebrew/bin/brew", "/opt/homebrew")
	s, err := r.Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range s.Packages {
		if p.ID.Name != "root" {
			continue
		}
		if p.DependenciesComplete || !reflect.DeepEqual(p.Dependencies, []model.ID{{Kind: model.Formula, Name: "foo"}, {Kind: model.Formula, Name: "third/tap/foo"}}) {
			t.Fatalf("%+v", p)
		}
		return
	}
	t.Fatal("root missing")
}

func TestMissingReceiptDoesNotProveFalseIntent(t *testing.T) {
	f := &fakeRunner{info: `{"formulae":[{"name":"foo","full_name":"foo","tap":"homebrew/core","installed":[{"version":"1","installed_on_request":false}]}],"casks":[]}`}
	r, _ := New(f, "/opt/homebrew/bin/brew", "/opt/homebrew")
	s, err := r.Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.Packages[0].Requested != nil || s.Packages[0].DependenciesComplete {
		t.Fatal(s.Packages[0])
	}
}
