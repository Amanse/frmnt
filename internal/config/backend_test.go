package config

import (
	"frmnt/internal/model"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveBackendPreservesConfig(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yml")
	original := "# user config\nbackend: malt # chosen\nproject_store: frmnt\npaths:\n  store: /custom/store\nMANAGE_CASKS: false\ncache:\n  warn_gib: 8\n  prompt_gib: 12\n"
	if err := os.WriteFile(p, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if err := SaveBackend(p, model.Homebrew); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil || cfg.Backend != model.Homebrew || cfg.Manage.Casks || cfg.Cache.WarnGiB != 8 || cfg.ProjectStore != "frmnt" || cfg.Paths.Store != "/custom/store" {
		t.Fatalf("%+v %v", cfg, err)
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), "# user config") || !strings.Contains(string(b), "# chosen") {
		t.Fatal(string(b))
	}
	if err = SaveBackend(p, model.Homebrew); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(p)
	if string(after) != string(b) {
		t.Fatal("idempotent save changed bytes")
	}
}
func TestSaveBackendMissingAndBrokenLink(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "nested", "config.yml")
	if err := SaveBackend(p, model.Homebrew); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil || cfg.Backend != model.Homebrew {
		t.Fatalf("%+v %v", cfg, err)
	}
	link := filepath.Join(dir, "broken.yml")
	if err := os.Symlink(filepath.Join(dir, "missing"), link); err != nil {
		t.Fatal(err)
	}
	if err = SaveBackend(link, model.Homebrew); err == nil {
		t.Fatal("broken symlink accepted")
	}
}
