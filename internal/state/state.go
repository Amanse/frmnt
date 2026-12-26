// Package state stores scoped authorization and operation history locally.
package state

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"time"

	"frmnt/internal/model"
	_ "github.com/mattn/go-sqlite3"
)

type Scope struct {
	Backend model.Backend
	Prefix  string
}
type Claim struct {
	ID      model.ID
	Expires time.Time
}
type Lease struct {
	Token        string
	IDs          []model.ID
	PID          int
	ProcessStart string
	Started      time.Time
	// Retained marks a lease kept because background descendants could not be
	// ruled out. It is never auto-reaped and requires explicit release.
	Retained bool `json:",omitempty"`
	// FormatVersion distinguishes current leases from legacy leases written
	// before retained/uncertain lifetimes were tracked. Zero is treated as
	// conservatively protected until explicit release.
	FormatVersion int `json:",omitempty"`
}
type Project struct {
	Path  string
	Roots []model.ID
}
type Data struct {
	Managed  []model.ID
	Exempt   []model.ID
	Claims   []Claim
	Leases   []Lease
	Projects []Project
}
type Operation struct {
	ID            string
	Kind          string
	Status        string
	Before, After []byte
	Message       string
	ManifestPath  string `json:"ManifestPath,omitempty"`
	Started       time.Time
}

// Key hashes a length-delimited representation so distinct scopes cannot alias.
func (s Scope) Key() string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%d:%s%d:%s", len(s.Backend), s.Backend, len(s.Prefix), s.Prefix)))
	return hex.EncodeToString(h[:])
}
func (s Scope) validate() error {
	if (s.Backend != model.Homebrew && s.Backend != model.Malt) || !filepath.IsAbs(s.Prefix) || s.Prefix == string(filepath.Separator) || filepath.Clean(s.Prefix) != s.Prefix || strings.ContainsRune(s.Prefix, 0) {
		return errors.New("invalid state scope")
	}
	return nil
}

type Store struct{ db *sql.DB }

// Open creates a private SQLite database. Existing data is never reset on error.
func Open(path string) (*Store, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("state path must be absolute")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(path); err == nil {
		if !fi.Mode().IsRegular() {
			return nil, errors.New("state path is not a regular file")
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	if err = f.Chmod(0600); err != nil {
		f.Close()
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("_busy_timeout", "5000")
	q.Set("_journal_mode", "WAL")
	q.Set("_synchronous", "FULL")
	q.Set("_txlock", "immediate")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err = s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open state: %w", err)
	}
	return s, nil
}
func (s *Store) migrate() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err = tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0:
		var count int
		if err = tx.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return errors.New("unrecognized unversioned database")
		}
		_, err = tx.Exec(`CREATE TABLE state (scope TEXT PRIMARY KEY, payload BLOB NOT NULL);
CREATE TABLE operations (scope TEXT NOT NULL, id TEXT NOT NULL, payload BLOB NOT NULL, started INTEGER NOT NULL, PRIMARY KEY(scope,id));
CREATE INDEX operations_recent ON operations(scope,started DESC);
PRAGMA user_version=1;`)
		if err != nil {
			return err
		}
	case 1:
		// The schema is verified below for both new and existing databases.

	default:
		return fmt.Errorf("unsupported schema version %d", version)
	}
	if err = verifySchema(context.Background(), tx); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) Close() error { return s.db.Close() }

func decode(b []byte, dst any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return errors.New("trailing JSON data")
	}
	if bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		return errors.New("null payload")
	}
	return nil
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func load(ctx context.Context, q queryer, scope Scope) (Data, error) {
	var d Data
	if err := scope.validate(); err != nil {
		return d, err
	}
	var b []byte
	err := q.QueryRowContext(ctx, "SELECT payload FROM state WHERE scope=?", scope.Key()).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	if err = checkShape(b, reflect.TypeOf(d)); err != nil {
		return Data{}, fmt.Errorf("invalid state shape: %w", err)
	}
	if err = decode(b, &d); err != nil {
		return Data{}, fmt.Errorf("invalid state payload: %w", err)
	}
	if err = validateData(d); err != nil {
		return Data{}, fmt.Errorf("invalid state: %w", err)
	}
	return d, nil
}
func (s *Store) Load(ctx context.Context, scope Scope) (Data, error) { return load(ctx, s.db, scope) }
func (s *Store) Update(ctx context.Context, scope Scope, fn func(*Data) error) error {
	if fn == nil {
		return errors.New("nil update callback")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	d, err := load(ctx, tx, scope)
	if err != nil {
		return err
	}
	if err = fn(&d); err != nil {
		return err
	}
	if err = validateData(d); err != nil {
		return err
	}
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO state(scope,payload) VALUES(?,?) ON CONFLICT(scope) DO UPDATE SET payload=excluded.payload", scope.Key(), b)
	if err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) Record(ctx context.Context, scope Scope, op Operation) error {
	if err := scope.validate(); err != nil {
		return err
	}
	if err := validateOperation(op); err != nil {
		return err
	}
	b, err := json.Marshal(op)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var old []byte
	err = tx.QueryRowContext(ctx, "SELECT payload FROM operations WHERE scope=? AND id=?", scope.Key(), op.ID).Scan(&old)
	if err == nil {
		var previous Operation
		if err = checkShape(old, reflect.TypeOf(previous)); err != nil {
			return fmt.Errorf("invalid existing operation shape: %w", err)
		}
		if err = decode(old, &previous); err != nil {
			return fmt.Errorf("invalid existing operation: %w", err)
		}
		if err = validateOperation(previous); err != nil {
			return err
		}
		if previous.ID != op.ID || previous.Kind != op.Kind || previous.ManifestPath != op.ManifestPath || !previous.Started.Equal(op.Started) || previous.Status == "" {
			return errors.New("operation identity mismatch")
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO operations(scope,id,payload,started) VALUES(?,?,?,?) ON CONFLICT(scope,id) DO UPDATE SET payload=excluded.payload`, scope.Key(), op.ID, b, op.Started.UnixNano())
	if err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) History(ctx context.Context, scope Scope) ([]Operation, error) {
	if err := scope.validate(); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT id,payload FROM operations WHERE scope=? ORDER BY started DESC,id DESC", scope.Key())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ops []Operation
	for rows.Next() {
		var id string
		var b []byte
		var op Operation
		if err = rows.Scan(&id, &b); err != nil {
			return nil, err
		}
		op, err = decodeOperation(id, b)
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return ops, nil
}

func decodeOperation(id string, b []byte) (Operation, error) {
	var op Operation
	if err := checkShape(b, reflect.TypeOf(op)); err != nil {
		return Operation{}, fmt.Errorf("invalid operation %q shape: %w", id, err)
	}
	if err := decode(b, &op); err != nil {
		return Operation{}, fmt.Errorf("invalid operation %q: %w", id, err)
	}
	if op.ID != id || validateOperation(op) != nil {
		return Operation{}, fmt.Errorf("invalid operation %q", id)
	}
	return op, nil
}
