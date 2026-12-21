package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"frmnt/internal/model"
)

func cleanEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "MALT_PREFIX"} {
		t.Setenv(key, "")
	}
	t.Setenv("HOME", t.TempDir())
}

func TestDefaultsAndEnvironment(t *testing.T) {
	cleanEnv(t)
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Backend != model.Malt || c.Malt.Prefix != "/opt/malt" || !c.Manage.Formulae || !c.Manage.Casks || !c.Manage.Taps || c.Manage.Go || c.Cache != (Cache{5, 10}) {
		t.Fatalf("%+v", c)
	}
	if c.Paths.Brewfile != filepath.Join(c.Paths.Data, "Brewfile") || c.Paths.Store != filepath.Join(c.Paths.Data, "store") {
		t.Fatal(c.Paths)
	}
	t.Setenv("MALT_PREFIX", "/custom/malt")
	t.Setenv("XDG_STATE_HOME", "/custom/state")
	c, err = Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Malt.Prefix != "/custom/malt" || c.Paths.State != "/custom/state/frmnt" {
		t.Fatal(c)
	}
}

func TestLoad(t *testing.T) {
	cleanEnv(t)
	path := filepath.Join(t.TempDir(), "config.yml")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("backend: brew\nbrew:\n  prefix: /custom/brew\n  executable: /custom/brew/bin/brew\nmalt:\n  prefix: /custom/malt\n  executable: /custom/bin/malt\nMANAGE_CASKS: false\ncache:\n  warn_gib: 2\n  prompt_gib: 3\n")
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Backend != model.Homebrew || c.Brew.Prefix != "/custom/brew" || c.Malt.Executable != "/custom/bin/malt" || c.Manage.Casks || !c.Manage.Formulae || c.Cache != (Cache{2, 3}) || c.Paths.Config != path {
		t.Fatalf("%+v", c)
	}
	for _, tc := range []struct{ yaml, contains string }{
		{"unknown: true", "field unknown"},
		{"MANAGE_TYPO: true\n", "unknown field MANAGE_TYPO"},
		{"backend: other", "backend"},
		{"malt:\n  prefix: relative", "absolute"},
		{"brew:\n  executable: /opt/malt/bin/../brew", "absolute"},
		{"cache:\n  warn_gib: -1", "threshold"},
		{"cache:\n  prompt_gib: 2", "threshold"},
		{"paths:\n  state: /same\n  data: /same", "distinct"},
		{"backend: [", "decode"},
		{"backend: malt\n---\nbackend: brew", "exactly one"},
		{"backend: malt\nbackend: brew", "decode"},
	} {
		t.Run(tc.yaml, func(t *testing.T) {
			write(tc.yaml)
			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("got %v, want %q", err, tc.contains)
			}
		})
	}
}

func TestInvalidEnvironmentAndMissingFile(t *testing.T) {
	cleanEnv(t)
	if _, err := Load(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing explicit config accepted")
	}
	if _, err := Load("relative"); err == nil {
		t.Fatal("relative config accepted")
	}
	t.Setenv("MALT_PREFIX", "relative")
	if _, err := Load(""); err == nil {
		t.Fatal("relative prefix accepted")
	}
	t.Setenv("MALT_PREFIX", "")
	t.Setenv("XDG_DATA_HOME", "relative")
	if _, err := Load(""); err == nil {
		t.Fatal("relative XDG accepted")
	}
}

func TestDataPathDerivesBrewfile(t *testing.T) {
	cleanEnv(t)
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte("paths:\n  data: /custom/data\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Paths.Brewfile != "/custom/data/Brewfile" || c.Paths.Store != "/custom/data/store" {
		t.Fatal(c.Paths)
	}
	if err := os.WriteFile(path, []byte("paths:\n  data: /custom/data\n  brewfile: /custom/other\n  store: /custom/store\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c, err = Load(path)
	if err != nil || c.Paths.Brewfile != "/custom/other" || c.Paths.Store != "/custom/store" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestRejectMalformedYAMLTypes(t *testing.T) {
	cleanEnv(t)
	path := filepath.Join(t.TempDir(), "config.yml")
	for _, input := range []string{
		"backend: null", "malt:\n  prefix: null", "MANAGE_FORMULAE: null",
		"cache:\n  warn_gib: 1.5", "cache:\n  prompt_gib: \"10\"",
		"paths:\n  brewfile: \"\\0\"", "paths: null", "null",
		"MANAGE_FORMULAE: \"false\"", "backend: &b malt\npaths:\n  data: *b",
		"brew:\n  prefix: /custom/brew", "malt:\n  prefix: /", "brew:\n  prefix: /\n  executable: /bin/brew",
	} {
		t.Run(input, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(input), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil {
				t.Fatalf("accepted %q", input)
			}
		})
	}
}

func TestProjectStoreConfig(t *testing.T) {
	cleanEnv(t)
	c, err := Load("")
	if err != nil || c.ProjectStore != "frmnt" {
		t.Fatalf("%+v %v", c, err)
	}
	path := filepath.Join(t.TempDir(), "config.yml")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("backend: brew\nproject_store: frmnt\n")
	if c, err = Load(path); err != nil || c.ProjectStore != "frmnt" {
		t.Fatalf("%+v %v", c, err)
	}
	write("backend: brew\nproject_store: ephemeral\n")
	if c, err = Load(path); err != nil || c.ProjectStore != "ephemeral" {
		t.Fatalf("%+v %v", c, err)
	}
	write("backend: brew\nproject_store: malt\n")
	if c, err = Load(path); err != nil || c.ProjectStore != "malt" {
		t.Fatalf("%+v %v", c, err)
	}
	for _, tc := range []struct{ yaml, contains string }{
		{"backend: brew\nproject_store: brew\n", "must differ"},
		{"backend: malt\nproject_store: malt\n", "must differ"},
		{"backend: brew\nproject_store: other\n", "project_store"},
		{"backend: brew\nproject_store: Frmnt\n", "project_store"},
		{"backend: brew\npaths:\n  data: /same\n  store: /same\n", "distinct"},
		{"backend: brew\npaths:\n  store: /same\n  state: /same\n", "distinct"},
		{"backend: brew\npaths:\n  store: relative\n", "absolute"},
		{"backend: brew\npaths:\n  store: null\n", "paths.store"},
	} {
		write(tc.yaml)
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), tc.contains) {
			t.Fatalf("got %v, want %q", err, tc.contains)
		}
	}
}

func TestSaveBackendValidatesCompleteConfigurationBeforeWriting(t *testing.T) {
	cleanEnv(t)
	path := filepath.Join(t.TempDir(), "config.yml")
	original := "backend: malt\nproject_store: brew\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if err := CheckBackendSave(path, model.Homebrew); err == nil || !strings.Contains(err.Error(), "must differ") {
		t.Fatalf("conflicting backend save accepted: %v", err)
	}
	if err := SaveBackend(path, model.Homebrew); err == nil {
		t.Fatal("SaveBackend accepted invalid resulting config")
	}
	after, _ := os.ReadFile(path)
	if string(after) != original {
		t.Fatalf("invalid save modified config: %q", after)
	}
	// A legacy derived project configuration remains usable in memory.
	c, err := Load(path)
	if err != nil || c.Backend != model.Malt || c.ProjectStore != "brew" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestReleasePaths(t *testing.T) {
	cleanEnv(t)
	path := filepath.Join(t.TempDir(), "config.yml")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("paths:\n  data: /custom/data\n")
	c, err := Load(path)
	if err != nil || c.Paths.Releases != "/custom/data/releases" || c.Paths.GithubManifest != "" {
		t.Fatalf("%+v %v", c.Paths, err)
	}
	write("paths:\n  data: /opt/homebrew/var/frmnt\n")
	c, err = Load(path)
	if err != nil || c.ValidateReleasePaths() == nil {
		t.Fatalf("existing native-only config must load but release scope must reject overlap: %+v %v", c.Paths, err)
	}
	write("paths:\n  releases: /custom/releases\n  github_manifest: /custom/Brewfile.frmnt\n")
	c, err = Load(path)
	if err != nil || c.Paths.Releases != "/custom/releases" || c.Paths.GithubManifest != "/custom/Brewfile.frmnt" {
		t.Fatalf("%+v %v", c.Paths, err)
	}
	for _, yaml := range []string{
		"paths:\n  releases: /opt/homebrew/releases\n",
		"paths:\n  releases: /\n",
		"paths:\n  releases: relative\n",
		"paths:\n  github_manifest: relative\n",
		"paths:\n  releases: /custom/releases\n  github_manifest: /custom/releases/Brewfile.frmnt\n",
	} {
		write(yaml)
		if _, err := Load(path); err == nil {
			t.Errorf("accepted unsafe path configuration %s", yaml)
		}
	}
}
