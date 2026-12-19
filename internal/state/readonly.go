package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
)

// LoadReadOnly observes an existing checkpointed database without creating or
// migrating anything. Active journal files make an immutable read unsafe.
func LoadReadOnly(ctx context.Context, path string, scope Scope) (Data, error) {
	if err := scope.validate(); err != nil {
		return Data{}, err
	}
	if err := ctx.Err(); err != nil {
		return Data{}, err
	}
	if !filepath.IsAbs(path) {
		return Data{}, errors.New("state path must be absolute")
	}
	before, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return Data{}, nil
	}
	if err != nil {
		return Data{}, err
	}
	if !before.Mode().IsRegular() {
		return Data{}, errors.New("state path is not a regular file")
	}
	checkJournals := func() error {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			_, err := os.Lstat(path + suffix)
			if err == nil {
				return errors.New("state has active journal files; checkpoint required for read-only access")
			}
			if !os.IsNotExist(err) {
				return err
			}
		}
		return nil
	}
	if err = checkJournals(); err != nil {
		return Data{}, err
	}
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("mode", "ro")
	q.Set("immutable", "1")
	q.Set("_query_only", "1")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return Data{}, err
	}
	defer db.Close()
	var version int
	if err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return Data{}, err
	}
	if version != 1 {
		return Data{}, fmt.Errorf("unsupported schema version %d", version)
	}
	for _, query := range []string{"SELECT scope,payload FROM state LIMIT 0", "SELECT scope,id,payload,started FROM operations LIMIT 0"} {
		rows, e := db.QueryContext(ctx, query)
		if e != nil {
			return Data{}, e
		}
		if e = rows.Close(); e != nil {
			return Data{}, e
		}
	}
	data, err := load(ctx, db, scope)
	if err != nil {
		return Data{}, err
	}
	if err = checkJournals(); err != nil {
		return Data{}, err
	}
	after, err := os.Lstat(path)
	if err != nil {
		return Data{}, err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return Data{}, errors.New("state changed during read-only access")
	}
	return data, nil
}
