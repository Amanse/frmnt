package execenv

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"frmnt/internal/model"
)

func fixture(t *testing.T) (model.Snapshot, []model.ID) {
	t.Helper()
	prefix, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ids := []model.ID{{Kind: model.Formula, Name: "one"}, {Kind: model.Formula, Name: "two"}, {Kind: model.Formula, Name: "dep"}}
	pkgs := []model.Package{}
	for _, id := range ids {
		keg := filepath.Join(prefix, "Cellar", id.Name, "1.0")
		if err := os.MkdirAll(filepath.Join(keg, "bin"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(prefix, "opt"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(keg, filepath.Join(prefix, "opt", id.Name)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(keg, "bin", id.Name), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
			t.Fatal(err)
		}
		pkgs = append(pkgs, model.Package{ID: id, Versions: []string{"1.0"}, DependenciesComplete: true})
	}
	pkgs[0].Dependencies = []model.ID{ids[2]}
	return model.Snapshot{Backend: model.Homebrew, Prefix: prefix, Verified: true, Packages: pkgs}, ids
}

func TestResolve(t *testing.T) {
	s, ids := fixture(t)
	exe, path, err := Resolve(s, ids[:2], "one", "/usr/bin:/bin", false)
	if err != nil {
		t.Fatal(err)
	}
	if exe != filepath.Join(s.Prefix, "Cellar", "one", "1.0", "bin", "one") {
		t.Fatal(exe)
	}
	want := strings.Join([]string{filepath.Join(s.Prefix, "Cellar", "one", "1.0", "bin"), filepath.Join(s.Prefix, "Cellar", "two", "1.0", "bin"), filepath.Join(s.Prefix, "Cellar", "dep", "1.0", "bin"), "/usr/bin:/bin"}, ":")
	if path != want {
		t.Fatalf("%s != %s", path, want)
	}
	if _, _, err = Resolve(s, ids[:1], "dep", "/bin", false); err == nil {
		t.Fatal("dependency must not be implicit provider")
	}
	if _, _, err = Resolve(s, ids[:1], "sh", "/bin", true); err != nil {
		t.Fatal(err)
	}
	s.Verified = false
	if _, _, err = Resolve(s, ids[:1], "one", "", false); err == nil {
		t.Fatal("unverified")
	}
}

func TestUnsafeAndAmbiguous(t *testing.T) {
	s, ids := fixture(t)
	target := filepath.Join(s.Prefix, "Cellar", "two", "1.0", "bin", "one")
	if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Resolve(s, ids[:2], "one", "", false); err == nil {
		t.Fatal("ambiguous")
	}
	bin := filepath.Join(s.Prefix, "Cellar", "one", "1.0", "bin", "one")
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/sh", bin); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Resolve(s, ids[:1], "one", "", false); err == nil {
		t.Fatal("escaped executable")
	}
	s.Packages[2].DependenciesComplete = false
	if _, _, err := Resolve(s, ids[:1], "one", "", true); err == nil {
		t.Fatal("incomplete dependencies")
	}
}

func TestRun(t *testing.T) {
	var out, errOut bytes.Buffer
	status, err := Run(context.Background(), "/bin/sh", "/custom", []string{"-c", `read value; printf '%s|%s|%s' "$PATH" "$1" "$value"; printf error >&2; exit 7`, "sh", "a b"}, strings.NewReader("hello\n"), &out, &errOut)
	if err != nil || status != 7 || out.String() != "/custom|a b|hello" || errOut.String() != "error" {
		t.Fatalf("%d %v %q %q", status, err, out.String(), errOut.String())
	}
	status, err = Run(context.Background(), "/bin/sh", "", []string{"-c", "kill -TERM $$"}, nil, nil, nil)
	if err != nil || status != 143 {
		t.Fatalf("%d %v", status, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = Run(ctx, "/bin/sh", "", nil, nil, nil, nil); err == nil {
		t.Fatal("expected cancellation")
	}
}

func TestRetargetOptDoesNotChangeResolvedCommand(t *testing.T) {
	s, ids := fixture(t)
	exe, path, err := Resolve(s, ids[:1], "one", "", false)
	if err != nil {
		t.Fatal(err)
	}
	opt := filepath.Join(s.Prefix, "opt", "one")
	if err := os.Remove(opt); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(s.Prefix, "Cellar", "two", "1.0"), opt); err != nil {
		t.Fatal(err)
	}
	if exe != filepath.Join(s.Prefix, "Cellar", "one", "1.0", "bin", "one") || strings.Contains(path, opt) {
		t.Fatalf("unrestricted resolution: %s %s", exe, path)
	}
}

func TestRunTrackedBackground(t *testing.T) {
	var out bytes.Buffer
	code, uncertain, err := RunTracked(context.Background(), "/bin/sh", "/bin", []string{"-c", "sleep 30 </dev/null >/dev/null 2>&1 & echo $!; exit 9"}, nil, &out, nil)
	pid, parseErr := strconv.Atoi(strings.TrimSpace(out.String()))
	if parseErr != nil {
		t.Fatalf("missing child pid: %q %v", out.String(), err)
	}
	defer syscall.Kill(pid, syscall.SIGKILL)
	if err != nil || code != 9 || !uncertain {
		t.Fatalf("code=%d uncertain=%t err=%v", code, uncertain, err)
	}
}

func TestRunTrackedCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, uncertain, err := RunTracked(ctx, "/bin/sh", "/bin", []string{"-c", "sleep 30 & wait"}, nil, nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) || !uncertain {
		t.Fatalf("uncertain=%t err=%v", uncertain, err)
	}
}
