package registry

import (
	"context"
	"errors"
	"frmnt/internal/model"
	"reflect"
	"testing"
)

type fake struct {
	out   string
	err   error
	calls []model.Command
}

func (f *fake) Run(_ context.Context, c model.Command) (model.Result, error) {
	f.calls = append(f.calls, c)
	return model.Result{Stdout: []byte(f.out)}, f.err
}
func TestAdapters(t *testing.T) {
	cases := []struct {
		k                        model.Kind
		n, listing               string
		install, remove, upgrade []string
	}{
		{"mas", "123", "123 Example App (1.2)\n", []string{"install", "123"}, []string{"uninstall", "123"}, []string{"upgrade", "123"}},
		{"vscode", "pub.ext", "pub.ext@1.2\n", []string{"--install-extension", "pub.ext"}, []string{"--uninstall-extension", "pub.ext"}, []string{"--install-extension", "pub.ext", "--force"}},
		{"cargo", "ripgrep", "ripgrep v1.2:\n    rg\n", []string{"install", "ripgrep"}, []string{"uninstall", "ripgrep"}, []string{"install", "ripgrep", "--force"}},
		{"npm", "@scope/pkg", `{"dependencies":{"@scope/pkg":{"version":"1.2"}}}`, []string{"install", "--global", "@scope/pkg"}, []string{"uninstall", "--global", "@scope/pkg"}, []string{"update", "--global", "@scope/pkg"}},
		{"uv", "ruff", "ruff v1.2\n- ruff\n", []string{"tool", "install", "ruff"}, []string{"tool", "uninstall", "ruff"}, []string{"tool", "upgrade", "ruff"}},
		{"krew", "ctx", "PLUGIN VERSION\nctx v1.2\n", []string{"install", "ctx"}, []string{"uninstall", "ctx"}, []string{"upgrade", "ctx"}},
	}
	for _, tc := range cases {
		t.Run(string(tc.k), func(t *testing.T) {
			f := &fake{out: tc.listing}
			a := Adapter{Runner: f, Tools: map[model.Kind]string{tc.k: "/tool"}}
			ctx := context.Background()
			pk, e := a.Inventory(ctx, tc.k)
			if e != nil || len(pk) != 1 || pk[0].ID.Name != tc.n {
				t.Fatalf("%v %v", pk, e)
			}
			id := model.ID{Kind: tc.k, Name: tc.n}
			for i, fn := range []func(context.Context, model.ID) error{a.Install, a.Remove, a.Upgrade} {
				if e := fn(ctx, id); e != nil {
					t.Fatal(e)
				}
				want := [][]string{tc.install, tc.remove, tc.upgrade}[i]
				if !reflect.DeepEqual(f.calls[len(f.calls)-1].Args, want) {
					t.Fatal(f.calls)
				}
			}
			f.out = "unexpected garbage !!!"
			if _, e = a.Inventory(ctx, tc.k); e == nil {
				t.Fatal("accepted malformed output")
			}
			f.err = errors.New("failed")
			if _, e = a.Inventory(ctx, tc.k); e == nil {
				t.Fatal("accepted failed listing")
			}
		})
	}
}
func TestProtection(t *testing.T) {
	f := &fake{}
	a := Adapter{Runner: f, Tools: map[model.Kind]string{"npm": "/tool"}}
	for _, n := range []string{"npm", "corepack", "--flag", "../x"} {
		if a.Remove(context.Background(), model.ID{Kind: "npm", Name: n}) == nil {
			t.Fatal(n)
		}
	}
	if len(f.calls) != 0 {
		t.Fatal(f.calls)
	}
}

func TestContinuationValidation(t *testing.T) {
	for _, tc := range []struct {
		k     model.Kind
		s     string
		valid bool
	}{
		{"krew", "ctx\n", true}, {"krew", "ctx v1.0\n", true}, {"krew", "ctx\n   \nother", false},
		{"cargo", "    binary\n", false}, {"cargo", "crate v1.0:\n    binary\n", true}, {"cargo", "crate v1.0:\n    !!!\n", false},
		{"uv", "- binary\n", false}, {"uv", "ruff v1.0\n- ruff\n", true}, {"uv", "ruff v1.0\n- !!!\n", false},
	} {
		f := &fake{out: tc.s}
		a := Adapter{Runner: f, Tools: map[model.Kind]string{tc.k: "/tool"}}
		_, err := a.Inventory(context.Background(), tc.k)
		if (err == nil) != tc.valid {
			t.Errorf("%s %q: %v", tc.k, tc.s, err)
		}
	}
}
