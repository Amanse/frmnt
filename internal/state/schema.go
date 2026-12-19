package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

type schemaReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func normalizeSQL(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// Version 1 owns the complete schema. Checking the actual definitions also
// verifies primary keys, nullability and the absence of unexpected triggers.
func verifySchema(ctx context.Context, q schemaReader) error {
	expected := map[string]string{
		"state":             `CREATE TABLE state (scope TEXT PRIMARY KEY, payload BLOB NOT NULL)`,
		"operations":        `CREATE TABLE operations (scope TEXT NOT NULL, id TEXT NOT NULL, payload BLOB NOT NULL, started INTEGER NOT NULL, PRIMARY KEY(scope,id))`,
		"operations_recent": `CREATE INDEX operations_recent ON operations(scope,started DESC)`,
	}
	rows, err := q.QueryContext(ctx, `SELECT name,sql FROM sqlite_master WHERE substr(lower(name),1,7) <> 'sqlite_'`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		var definition sql.NullString
		if err = rows.Scan(&name, &definition); err != nil {
			rows.Close()
			return err
		}
		want, ok := expected[name]
		if !ok || !definition.Valid || normalizeSQL(definition.String) != normalizeSQL(want) {
			rows.Close()
			return fmt.Errorf("invalid schema object %q", name)
		}
		delete(expected, name)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if len(expected) != 0 {
		return errors.New("incomplete state schema")
	}
	rows, err = q.QueryContext(ctx, "PRAGMA quick_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var result string
		if err = rows.Scan(&result); err != nil {
			return err
		}
		if result != "ok" {
			return fmt.Errorf("state integrity check: %s", result)
		}
		count++
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if count != 1 {
		return errors.New("invalid state integrity check result")
	}
	return nil
}
