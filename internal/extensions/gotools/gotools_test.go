package gotools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"frmnt/internal/model"
)

type fakeRunner struct {
	bin       string
	calls     []model.Command
	malformed bool
	change    string
	fail      bool
}

func (f *fakeRunner) Run(_ context.Context, c model.Command) (model.Result, error) {
	f.calls = append(f.calls, c)
	if f.fail {
		return model.Result{}, fmt.Errorf("failed")
	}
	if len(c.Args) == 4 && c.Args[0] == "env" {
		b, _ := json.Marshal(map[string]string{"GOBIN": f.bin, "GOPATH": "/unused"})
		return model.Result{Stdout: b}, nil
	}
	if len(c.Args) == 3 && c.Args[0] == "version" {
		p := c.Args[2]
		if f.malformed {
			return model.Result{Stdout: []byte("bad")}, nil
		}
		if f.change == p {
			if err := os.WriteFile(p, []byte("changed contents"), 0755); err != nil {
				return model.Result{}, err
			}
		}
		base := filepath.Base(p)
		if base == "alias" {
			base = "tool"
		}
		name := "example.org/tools/" + base
		return model.Result{Stdout: []byte(p + ": go1.26.8\n\tpath\t" + name + "\n\tmod\texample.org/tools\tv1.2.3\th1:abc\n")}, nil
	}
	return model.Result{}, nil
}

func fixture(t *testing.T) (Adapter, *fakeRunner, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err = os.Mkdir(bin, 0755); err != nil {
		t.Fatal(err)
	}
	f := &fakeRunner{bin: bin}
	return Adapter{Runner: f, Executable: "/selected/go"}, f, bin
}

func binary(t *testing.T, bin, name string) string {
	t.Helper()
	p := filepath.Join(bin, name)
	if err := os.WriteFile(p, []byte("fixture"), 0755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInventoryAndRemove(t *testing.T) {
	a, f, bin := fixture(t)
	p := binary(t, bin, "tool")
	other := binary(t, bin, "other")
	id := model.ID{Kind: Kind, Name: "example.org/tools/tool"}
	pkgs, err := a.Inventory(context.Background(), Kind)
	if err != nil || len(pkgs) != 2 {
		t.Fatalf("%v %v", pkgs, err)
	}
	if err = a.Remove(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("target still present")
	}
	if _, err = os.Stat(other); err != nil {
		t.Fatal(err)
	}
	if err = a.Remove(context.Background(), id); err == nil {
		t.Fatal("missing command removed")
	}
	for _, c := range f.calls {
		if c.Executable != "/selected/go" {
			t.Fatal(c)
		}
	}
}

func TestInstallRouting(t *testing.T) {
	a, f, _ := fixture(t)
	id := model.ID{Kind: Kind, Name: "example.org/tools/tool"}
	if err := a.Install(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if err := a.Upgrade(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if strings.Join(c.Args, " ") != "install example.org/tools/tool@latest" {
			t.Fatal(c)
		}
	}
	for _, name := range []string{"-flag", "example.org/a@evil", "example.org/../x", "./local", "example.org//x", "example.org/tools/...", "example.org/a...b"} {
		if err := a.Install(context.Background(), model.ID{Kind: Kind, Name: name}); err == nil {
			t.Fatalf("accepted %s", name)
		}
	}
}

func TestFailClosed(t *testing.T) {
	for _, mode := range []string{"malformed", "failure", "symlink", "changed", "directory-link", "duplicate"} {
		t.Run(mode, func(t *testing.T) {
			a, f, bin := fixture(t)
			p := binary(t, bin, "tool")
			switch mode {
			case "malformed":
				f.malformed = true
			case "failure":
				f.fail = true
			case "symlink":
				if err := os.Symlink(p, filepath.Join(bin, "link")); err != nil {
					t.Fatal(err)
				}
			case "changed":
				f.change = p
			case "directory-link":
				link := filepath.Join(filepath.Dir(bin), "link")
				if err := os.Symlink(bin, link); err != nil {
					t.Fatal(err)
				}
				f.bin = link
			case "duplicate":
				sub := filepath.Join(bin, "nested")
				if err := os.Mkdir(sub, 0755); err != nil {
					t.Fatal(err)
				}
				// Duplicate identities are checked separately in the parser-backed runner.
				if err := os.Link(p, filepath.Join(bin, "alias")); err != nil {
					t.Fatal(err)
				}
			}
			if err := a.Remove(context.Background(), model.ID{Kind: Kind, Name: "example.org/tools/tool"}); err == nil {
				t.Fatal("unsafe removal succeeded")
			}
			if _, err := os.Stat(p); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWildcardNeverInvokesRunner(t *testing.T) {
	a, f, _ := fixture(t)
	id := model.ID{Kind: Kind, Name: "example.org/tools/..."}
	for _, op := range []func(context.Context, model.ID) error{a.Install, a.Upgrade, a.Remove} {
		if err := op(context.Background(), id); err == nil {
			t.Fatal("accepted wildcard")
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("unexpected commands: %v", f.calls)
	}
}
