package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeEditFake(t *testing.T, dir, name, log string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$FRMNT_EDIT_TEST_LOG\"\n"
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FRMNT_EDIT_TEST_LOG", log)
	return path
}

func editTestEnvironment(t *testing.T) (root, configDir, binDir string) {
	t.Helper()
	root = t.TempDir()
	configDir = filepath.Join(root, "config", "frmnt")
	binDir = filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("MALT_PREFIX", filepath.Join(root, "malt"))
	t.Setenv("EDITOR", "")
	t.Setenv("VISUAL", "")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return root, configDir, binDir
}

func TestEditOpensConfigDirectoryInEditor(t *testing.T) {
	_, configDir, binDir := editTestEnvironment(t)
	log := filepath.Join(filepath.Dir(binDir), "editor.log")
	editor := writeEditFake(t, binDir, "my-editor", log)
	t.Setenv("EDITOR", editor+" --wait")

	var out, errOut bytes.Buffer
	a := App{Runner: noNative{}, In: strings.NewReader(""), Out: &out, Err: &errOut}
	if code := a.Run(context.Background(), []string{"edit"}); code != 0 {
		t.Fatalf("code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	content, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Split(strings.TrimSpace(string(content)), "\n"), []string{"--wait", configDir}; strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("editor args = %q, want %q", got, want)
	}
	if info, err := os.Stat(configDir); err != nil || !info.IsDir() {
		t.Fatalf("config directory was not created: %v", err)
	}
}

func TestEditFallsBackToOSOpener(t *testing.T) {
	for _, editor := range []string{"", "definitely-missing-frmnt-editor"} {
		t.Run("editor="+editor, func(t *testing.T) {
			_, configDir, binDir := editTestEnvironment(t)
			log := filepath.Join(filepath.Dir(binDir), "opener.log")
			for _, name := range []string{"open", "xdg-open", "start"} {
				writeEditFake(t, binDir, name, log)
			}
			t.Setenv("EDITOR", editor)

			var out, errOut bytes.Buffer
			a := App{Runner: noNative{}, In: strings.NewReader(""), Out: &out, Err: &errOut}
			if code := a.Run(context.Background(), []string{"edit"}); code != 0 {
				t.Fatalf("code=%d out=%s err=%s", code, out.String(), errOut.String())
			}
			content, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(string(content)); got != configDir {
				t.Fatalf("opener args = %q, want %q", got, configDir)
			}
		})
	}
}

func TestEditDryRunDoesNotOpenOrCreate(t *testing.T) {
	_, configDir, binDir := editTestEnvironment(t)
	log := filepath.Join(filepath.Dir(binDir), "dry-run.log")
	t.Setenv("EDITOR", writeEditFake(t, binDir, "dry-editor", log))

	var out, errOut bytes.Buffer
	a := App{Runner: noNative{}, In: strings.NewReader(""), Out: &out, Err: &errOut}
	if code := a.Run(context.Background(), []string{"edit", "--dry-run"}); code != 0 {
		t.Fatalf("code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), configDir) {
		t.Fatalf("dry-run output = %q, want %q", out.String(), configDir)
	}
	if _, err := os.Stat(configDir); !os.IsNotExist(err) {
		t.Fatalf("dry-run created config directory: %v", err)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("dry-run launched editor: %v", err)
	}
}

func TestEditFileStillEditsManifest(t *testing.T) {
	root, _, binDir := editTestEnvironment(t)
	log := filepath.Join(filepath.Dir(binDir), "manifest-editor.log")
	editor := writeEditFake(t, binDir, "manifest-editor", log)
	t.Setenv("EDITOR", editor)
	manifestPath := filepath.Join(root, "Brewfile")
	if err := os.WriteFile(manifestPath, []byte("brew 'jq'\n"), 0600); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	a := App{Runner: noNative{}, In: strings.NewReader(""), Out: &out, Err: &errOut}
	if code := a.Run(context.Background(), []string{"edit", "--file", manifestPath}); code != 0 {
		t.Fatalf("code=%d out=%s err=%s", code, out.String(), errOut.String())
	}
	content, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(content)); got != manifestPath {
		t.Fatalf("editor args = %q, want %q", got, manifestPath)
	}
}

func TestEditFallsBackWhenOSOpenerUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture uses POSIX commands")
	}
	root, configDir, _ := editTestEnvironment(t)
	emptyBin := filepath.Join(root, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", emptyBin)
	var out, errOut bytes.Buffer
	a := App{Runner: noNative{}, In: strings.NewReader(""), Out: &out, Err: &errOut}
	if code := a.Run(context.Background(), []string{"edit"}); code == 0 {
		t.Fatalf("expected failure with no editor or OS opener, got output %q", out.String())
	}
	if !strings.Contains(errOut.String(), configDir) && !strings.Contains(errOut.String(), "OS opener") {
		t.Fatalf("unexpected error: %s", errOut.String())
	}
}
