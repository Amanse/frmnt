package shim

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"frmnt/internal/model"
)

func tempDir(t *testing.T) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInstallRunRemove(t *testing.T) {
	dir := tempDir(t)
	exe := filepath.Join(dir, "frmnt's executable")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nprintf '<%s>\\n' \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	path, err := Install(dir, "brew", exe, model.Malt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Install(dir, "brew", exe, model.Malt); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(path, "a b", "$(echo injected)", "'").Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "<--backend>\n<malt>\n<a b>\n<$(echo injected)>\n<'>\n" {
		t.Fatalf("%q", out)
	}
	if err := Remove(dir, "brew", exe, model.Homebrew); err == nil {
		t.Fatal("removed mismatched backend")
	}
	if err := Remove(dir, "brew", exe, model.Malt); err != nil {
		t.Fatal(err)
	}
	if err := Remove(dir, "brew", exe, model.Malt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("shim still exists")
	}
}

func TestRefuseForeign(t *testing.T) {
	dir := tempDir(t)
	exe := filepath.Join(dir, "frmnt")
	path := filepath.Join(dir, "brew")
	if err := os.WriteFile(path, []byte("foreign"), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(dir, "brew", exe, model.Homebrew); err == nil {
		t.Fatal("overwrote foreign file")
	}
	if err := Remove(dir, "brew", exe, model.Homebrew); err == nil {
		t.Fatal("removed foreign file")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, path); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(dir, "brew", exe, model.Homebrew); err == nil {
		t.Fatal("accepted symlink")
	}
	if err := Remove(dir, "brew", exe, model.Homebrew); err == nil {
		t.Fatal("removed symlink")
	}
}

func TestValidationAndEnv(t *testing.T) {
	dir := tempDir(t)
	exe := filepath.Join(dir, "frmnt")
	for _, tc := range []struct {
		name, exe string
		backend   model.Backend
	}{
		{"../brew", exe, model.Homebrew}, {"malt", exe, model.Homebrew}, {"brew", "frmnt", model.Malt}, {"brew", exe, "other"}, {"brew", exe + "\n", model.Malt},
	} {
		if _, err := Install(dir, tc.name, tc.exe, tc.backend); err == nil {
			t.Fatalf("accepted %+v", tc)
		}
	}
	quotedDir := filepath.Join(dir, "a'$(echo bad)")
	if err := os.Mkdir(quotedDir, 0700); err != nil {
		t.Fatal(err)
	}
	env, err := Env(quotedDir)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("/bin/sh", "-c", env+"; printf '%s' \"$PATH\"").Output()
	if err != nil || !strings.HasPrefix(string(out), quotedDir+":") {
		t.Fatalf("env: %q %v", out, err)
	}
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := Env(dir); err == nil {
		t.Fatal("accepted writable directory")
	}
}
