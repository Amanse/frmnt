package releasestore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Project selects an independent activation, generation and execution lease
// scope for a registered project. The project key is hashed before use in any
// path. Planning cannot create a store or project directory.
func (s Store) Project(ctx context.Context, projectKey string, provision bool) (Store, error) {
	if projectKey == "" || len(projectKey) > 4096 || strings.ContainsRune(projectKey, 0) {
		return Store{}, errors.New("invalid release project identity")
	}
	projects := filepath.Join(s.Root, "projects")
	child := Store{Root: filepath.Join(projects, key([]byte(projectKey))), Protected: s.Protected}
	ready, err := s.Inspect()
	if err != nil {
		return Store{}, err
	}
	if !ready {
		if !provision {
			return child, nil
		}
		if err = s.Init(); err != nil {
			return Store{}, err
		}
	}
	if !provision {
		if err = checkOwnedDirectory(projects); err != nil && !os.IsNotExist(err) {
			return Store{}, err
		}
		return child, nil
	}
	lock, err := s.lock(ctx)
	if err != nil {
		return Store{}, err
	}
	defer lock.Close()
	if err = checkDirectoryPath(projects); err != nil {
		return Store{}, err
	}
	if err = os.Mkdir(projects, 0700); err != nil && !os.IsExist(err) {
		return Store{}, err
	}
	if err = checkOwnedDirectory(projects); err != nil {
		return Store{}, err
	}
	if err = syncDir(s.Root); err != nil {
		return Store{}, err
	}
	if err = child.Init(); err != nil {
		return Store{}, fmt.Errorf("initialize project release store: %w", err)
	}
	return child, nil
}
