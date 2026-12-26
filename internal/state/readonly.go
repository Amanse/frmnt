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
	return readOnly(ctx, path, func(db *sql.DB) (Data, error) { return load(ctx, db, scope) })
}
func HistoryReadOnly(ctx context.Context, path string, scope Scope) ([]Operation, error) {
	if err := scope.validate(); err != nil {
		return nil, err
	}
	return readOnly(ctx, path, func(db *sql.DB) ([]Operation, error) { return (&Store{db: db}).History(ctx, scope) })
}

func OperationReadOnly(ctx context.Context, path string, scope Scope, id string) (Operation, error) {
	if err := scope.validate(); err != nil {
		return Operation{}, err
	}
	return readOnly(ctx, path, func(db *sql.DB) (Operation, error) {
		var payload []byte
		err := db.QueryRowContext(ctx, "SELECT payload FROM operations WHERE scope=? AND id=?", scope.Key(), id).Scan(&payload)
		if errors.Is(err, sql.ErrNoRows) {
			return Operation{}, nil
		}
		if err != nil {
			return Operation{}, err
		}
		return decodeOperation(id, payload)
	})
}

func readOnly[T any](ctx context.Context, path string, read func(*sql.DB) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if !filepath.IsAbs(path) {
		return zero, errors.New("state path must be absolute")
	}
	before, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return zero, nil
	}
	if err != nil {
		return zero, err
	}
	if !before.Mode().IsRegular() {
		return zero, errors.New("state path is not a regular file")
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
		return zero, err
	}
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("mode", "ro")
	q.Set("immutable", "1")
	q.Set("_query_only", "1")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return zero, err
	}
	defer db.Close()
	var version int
	if err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return zero, err
	}
	if version != 1 {
		return zero, fmt.Errorf("unsupported schema version %d", version)
	}
	if err = verifySchema(ctx, db); err != nil {
		return zero, err
	}

	data, err := read(db)
	if err != nil {
		return zero, err
	}
	if err = checkJournals(); err != nil {
		return zero, err
	}
	after, err := os.Lstat(path)
	if err != nil {
		return zero, err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return zero, errors.New("state changed during read-only access")
	}
	return data, nil
}
