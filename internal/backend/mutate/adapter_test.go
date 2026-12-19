package mutate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"frmnt/internal/config"
	"frmnt/internal/model"
)

type fakeRunner struct {
	calls []model.Command
	reply func(model.Command) (string, error)
}

func (f *fakeRunner) Run(_ context.Context, c model.Command) (model.Result, error) {
	f.calls = append(f.calls, c)
	if f.reply == nil {
		return model.Result{}, nil
	}
	s, e := f.reply(c)
	return model.Result{Stdout: []byte(s)}, e
}
func fixture(t *testing.T, b model.Backend) (Adapter, *fakeRunner) {
	t.Helper()
	c, err := config.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	c.Backend = b
	f := &fakeRunner{}
	return Adapter{Config: c, Runner: f}, f
}
func id(k model.Kind, n string) model.ID { return model.ID{Kind: k, Name: n} }
func args(t *testing.T, f *fakeRunner, index int, want ...string) {
	t.Helper()
	if index >= len(f.calls) {
		t.Fatalf("missing call %d: %+v", index, f.calls)
	}
	if !reflect.DeepEqual(f.calls[index].Args, want) {
		t.Fatalf("call %d: %q != %q", index, f.calls[index].Args, want)
	}
}
func TestBrewTypedOperationsAndEnvironment(t *testing.T) {
	a, f := fixture(t, model.Homebrew)
	ctx := context.Background()
	if err := a.Install(ctx, id(model.Formula, "thing"), Options{AllowSource: true, Temporary: true}); err != nil {
		t.Fatal(err)
	}
	args(t, f, 0, "install", "--formula", "--skip-link", "thing")
	if err := a.Install(ctx, id(model.Cask, "owner/tools/app"), Options{Trusted: true}); err != nil {
		t.Fatal(err)
	}
	args(t, f, 1, "trust", "--cask", "owner/tools/app")
	args(t, f, 2, "install", "--cask", "owner/tools/app")
	if err := a.Install(ctx, id(model.Tap, "owner/tools"), Options{Trusted: true, TapURL: "https://example.org/owner/tools"}); err != nil {
		t.Fatal(err)
	}
	args(t, f, 3, "tap", "owner/tools", "https://example.org/owner/tools")
	args(t, f, 4, "trust", "--tap", "owner/tools")
	if err := a.Remove(ctx, id(model.Formula, "thing")); err != nil {
		t.Fatal(err)
	}
	args(t, f, 5, "uninstall", "--formula", "thing")
	if err := a.Remove(ctx, id(model.Tap, "owner/tools")); err != nil {
		t.Fatal(err)
	}
	args(t, f, 6, "untap", "owner/tools")
	if err := a.Upgrade(ctx, id(model.Cask, "app"), false); err != nil {
		t.Fatal(err)
	}
	args(t, f, 7, "upgrade", "--cask", "app")
	if err := a.Update(ctx); err != nil {
		t.Fatal(err)
	}
	args(t, f, 8, "update")
	if err := a.CleanCache(ctx); err != nil {
		t.Fatal(err)
	}
	args(t, f, 9, "cleanup", "--prune=30")
	want := map[string]string{"HOMEBREW_NO_AUTO_UPDATE": "1", "HOMEBREW_NO_INSTALL_CLEANUP": "1", "HOMEBREW_NO_AUTOREMOVE": "1", "HOMEBREW_NO_INSTALL_UPGRADE": "1"}
	for _, c := range f.calls {
		if c.Executable != a.Config.Brew.Executable || !reflect.DeepEqual(c.Env, want) {
			t.Fatalf("unsafe command: %+v", c)
		}
	}
}

const listing = `{"installed":[{"type":"formula","name":"thing","tap":"owner/tools"},{"type":"formula","name":"other","tap":"homebrew/core"}]}`

func TestMaltOperations(t *testing.T) {
	a, f := fixture(t, model.Malt)
	f.reply = func(c model.Command) (string, error) {
		if c.Args[0] == "list" {
			return listing, nil
		}
		return "", nil
	}
	ctx := context.Background()
	if err := a.Install(ctx, id(model.Formula, "owner/tools/thing"), Options{Temporary: true, Trusted: true}); err != nil {
		t.Fatal(err)
	}
	args(t, f, 0, "install", "--formula", "--isolate-deps", "owner/tools/thing")
	if err := a.Install(ctx, id(model.Cask, "app"), Options{Trusted: true}); err != nil {
		t.Fatal(err)
	}
	args(t, f, 1, "install", "--cask", "app")
	if err := a.Remove(ctx, id(model.Formula, "owner/tools/thing")); err != nil {
		t.Fatal(err)
	}
	args(t, f, 2, "list", "--formula", "--json")
	args(t, f, 3, "uninstall", "--formula", "thing")
	if err := a.Upgrade(ctx, id(model.Formula, "owner/tools/thing"), false); err != nil {
		t.Fatal(err)
	}
	args(t, f, 4, "list", "--formula", "--json")
	args(t, f, 5, "upgrade", "--formula", "thing")
	if err := a.Install(ctx, id(model.Tap, "owner/tools"), Options{TapURL: "https://git.example/owner/homebrew-tools", Trusted: true}); err != nil {
		t.Fatal(err)
	}
	args(t, f, 6, "tap", "owner/tools", "--url", "https://git.example/owner/homebrew-tools")
	if err := a.Remove(ctx, id(model.Tap, "owner/tools")); err != nil {
		t.Fatal(err)
	}
	args(t, f, 7, "untap", "owner/tools")
	if err := a.Update(ctx); err != nil {
		t.Fatal(err)
	}
	args(t, f, 8, "update")
	if err := a.CleanCache(ctx); err != nil {
		t.Fatal(err)
	}
	args(t, f, 9, "purge", "--cache=30")
	want := map[string]string{"MALT_PREFIX": a.Config.Malt.Prefix, "MALT_BREW_PATH": a.Config.Brew.Executable, "MALT_NO_VERSION_NOTIFIER": "1"}
	for _, c := range f.calls {
		if c.Executable != a.Config.Malt.Executable || !reflect.DeepEqual(c.Env, want) {
			t.Fatalf("unsafe command: %+v", c)
		}
	}
}
func TestInvalidInputsNeverRun(t *testing.T) {
	a, f := fixture(t, model.Malt)
	ctx := context.Background()
	for _, v := range []model.ID{id(model.Formula, "--force"), id(model.Formula, "foo bar"), id(model.Formula, "a/b"), id(model.Formula, "a/../x"), id(model.Tap, "single"), id("unknown", "thing"), id(model.Cask, "x\n--zap")} {
		if a.Install(ctx, v, Options{}) == nil || a.Remove(ctx, v) == nil || a.Upgrade(ctx, v, false) == nil {
			t.Fatalf("accepted %+v", v)
		}
	}
	for _, o := range []Options{{TapURL: "https://example.org/a/b"}, {Temporary: true}} {
		if a.Install(ctx, id(model.Cask, "app"), o) == nil {
			t.Fatalf("accepted %+v", o)
		}
	}
	for _, u := range []string{"http://example.org/owner/tools", "https://user@example.org/owner/tools", "https://example.org/other/tools", "https://example.org/owner/tools?x=1", "--force"} {
		if a.Install(ctx, id(model.Tap, "owner/tools"), Options{TapURL: u}) == nil {
			t.Fatalf("accepted %q", u)
		}
	}
	a.Config.Backend = "other"
	if a.Update(ctx) == nil {
		t.Fatal("accepted unknown backend")
	}
	if len(f.calls) != 0 {
		t.Fatalf("unexpected calls: %+v", f.calls)
	}
}
func TestMaltAmbiguousAndMalformedListing(t *testing.T) {
	for _, raw := range []string{"", `{}`, `{"installed":null}`, `{"installed":[{"type":"formula","name":"thing","tap":"owner/tools"},{"type":"formula","name":"thing","tap":"other/tools"}]}`, `{"installed":[{"type":"formula","name":"thing","tap":"other/tools"}]}`} {
		t.Run(raw, func(t *testing.T) {
			a, f := fixture(t, model.Malt)
			f.reply = func(model.Command) (string, error) { return raw, nil }
			if a.Remove(context.Background(), id(model.Formula, "owner/tools/thing")) == nil {
				t.Fatal("unsafe removal")
			}
			if len(f.calls) != 1 {
				t.Fatal(f.calls)
			}
		})
	}
}
func bottleJSON(name string, deps []string, tag string) string {
	b, _ := json.Marshal(map[string]any{"formulae": []any{map[string]any{"name": name, "full_name": name, "dependencies": deps, "bottle": map[string]any{"stable": map[string]any{"files": map[string]any{tag: map[string]any{"sha256": strings.Repeat("a", 64), "url": "https://example.org/bottle"}}}}}}})
	return string(b)
}
func TestBottlePreflightAndUpgrade(t *testing.T) {
	a, f := fixture(t, model.Homebrew)
	f.reply = func(c model.Command) (string, error) {
		if c.Executable == "/usr/bin/sw_vers" {
			return "15.7.1", nil
		}
		switch c.Args[0] {
		case "deps":
			return "dep", nil
		case "info":
			if c.Args[3] == "thing" {
				return bottleJSON("thing", []string{"dep"}, "arm64_sequoia"), nil
			}
			return bottleJSON("dep", []string{}, "all"), nil
		}
		return "", nil
	}
	if err := a.Upgrade(context.Background(), id(model.Formula, "thing"), false); err != nil {
		t.Fatal(err)
	}
	if f.calls[0].Executable != "/usr/bin/sw_vers" {
		t.Fatal(f.calls)
	}
	args(t, f, 1, "deps", "--formula", "--full-name", "thing")
	args(t, f, 2, "info", "--json=v2", "--formula", "thing")
	args(t, f, 3, "info", "--json=v2", "--formula", "dep")
	args(t, f, 4, "upgrade", "--formula", "--force-bottle", "thing")
}
func TestBottleFailureAndNativeFailureNoFallback(t *testing.T) {
	a, f := fixture(t, model.Homebrew)
	f.reply = func(c model.Command) (string, error) {
		if c.Executable == "/usr/bin/sw_vers" {
			return "15.7", nil
		}
		if c.Args[0] == "info" {
			return bottleJSON("thing", []string{}, "ventura"), nil
		}
		return "", nil
	}
	err := a.Install(context.Background(), id(model.Formula, "thing"), Options{})
	if err == nil || !strings.Contains(err.Error(), "allow source") {
		t.Fatalf("%v", err)
	}
	for _, c := range f.calls {
		if len(c.Args) > 0 && c.Args[0] == "install" {
			t.Fatal(c)
		}
	}
	f.calls = nil
	f.reply = func(c model.Command) (string, error) { return "", fmt.Errorf("native failure") }
	if err := a.Install(context.Background(), id(model.Formula, "thing"), Options{AllowSource: true}); err == nil {
		t.Fatal("failure swallowed")
	}
	if len(f.calls) != 1 {
		t.Fatal(f.calls)
	}
	args(t, f, 0, "install", "--formula", "thing")
	f.calls = nil
	sentinel := errors.New("failed")
	f.reply = func(model.Command) (string, error) { return "", sentinel }
	if err := a.Remove(context.Background(), id(model.Cask, "app")); !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	if len(f.calls) != 1 {
		t.Fatal(f.calls)
	}
}
