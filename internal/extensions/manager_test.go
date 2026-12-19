package extensions

import (
	"context"
	"frmnt/internal/model"
	"os"
	"path/filepath"
	"testing"
)

type fixtureRunner struct{}

func (fixtureRunner) Run(context.Context, model.Command) (model.Result, error) {
	return model.Result{Stdout: []byte(`{"dependencies":{"example":{"version":"1.0"},"npm":{"version":"2.0"}}}`)}, nil
}
func TestAppendProtectsManager(t *testing.T) {
	prefix := t.TempDir()
	tool := filepath.Join(prefix, "Cellar", "node", "1", "bin", "npm")
	os.MkdirAll(filepath.Dir(tool), 0700)
	os.WriteFile(tool, []byte("fixture"), 0700)
	node := model.ID{Kind: model.Formula, Name: "node"}
	m := Manager{Runner: fixtureRunner{}, Tools: map[model.Kind]string{"npm": tool}}
	s, err := m.Append(context.Background(), model.Snapshot{Backend: model.Homebrew, Prefix: prefix, Verified: true, Packages: []model.Package{{ID: node}}})
	if err != nil || !s.Verified || len(s.Packages) != 3 || len(s.ImplicitRoots) != 1 || s.ImplicitRoots[0] != node {
		t.Fatalf("%+v %v", s, err)
	}
	for _, p := range s.Packages {
		if p.ID.Kind == "npm" {
			if !p.DependenciesComplete || len(p.Dependencies) != 1 || p.Dependencies[0] != node || p.Pinned == nil || *p.Pinned != (p.ID.Name == "npm") {
				t.Fatal(p)
			}
		}
	}
}
