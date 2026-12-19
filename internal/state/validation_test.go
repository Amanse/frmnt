package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"frmnt/internal/model"
)

func TestPersistedDataValidation(t *testing.T) {
	ctx := context.Background()
	cases := []string{
		`{"Managed":[{"kind":"formula","name":"jq"}],"Leases":[null]}`,
		`{"Managed":[],"Exempt":[],"Claims":[],"Leases":[null],"Projects":[]}`,
		`{"Managed":[{"kind":"formula","name":"jq"},{"kind":"formula","name":"jq"}],"Exempt":[],"Claims":[],"Leases":[],"Projects":[]}`,
		`{"Managed":[{"kind":"invalid","name":"jq"}],"Exempt":[],"Claims":[],"Leases":[],"Projects":[]}`,
		`{"Managed":[],"Managed":[],"Exempt":[],"Claims":[],"Leases":[],"Projects":[]}`,
		`{"Managed":[],"managed":[],"Exempt":[],"Claims":[],"Leases":[],"Projects":[]}`,
		`{"Managed":[],"Exempt":[],"Claims":[{"ID":{"kind":"formula","name":"jq"},"Expires":"0001-01-01T00:00:00Z"}],"Leases":[],"Projects":[]}`,
		`{"Managed":[],"Exempt":[],"Claims":[],"Leases":[{"Token":"","IDs":[],"PID":0,"ProcessStart":"","Started":"0001-01-01T00:00:00Z"}],"Projects":[]}`,
		`{"Managed":[],"Exempt":[],"Claims":[],"Leases":[],"Projects":[{"Path":"relative","Roots":[]}]}`,
	}
	for _, payload := range cases {
		t.Run(payload, func(t *testing.T) {
			s := openTestStore(t)
			if _, err := s.db.Exec("INSERT INTO state(scope,payload) VALUES(?,?)", testScope.Key(), []byte(payload)); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Load(ctx, testScope); err == nil {
				t.Fatal("accepted malformed state")
			}
			if err := s.Update(ctx, testScope, func(*Data) error { t.Fatal("called update on malformed state"); return nil }); err == nil {
				t.Fatal("accepted malformed state")
			}
			var got []byte
			if err := s.db.QueryRow("SELECT payload FROM state WHERE scope=?", testScope.Key()).Scan(&got); err != nil || string(got) != payload {
				t.Fatalf("state changed: %s %v", got, err)
			}
		})
	}
}
func TestInvalidUpdateRejected(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	err := s.Update(ctx, testScope, func(d *Data) error { d.Managed = []model.ID{{Kind: model.Formula, Name: ""}}; return nil })
	if err == nil {
		t.Fatal("invalid update accepted")
	}
}
func TestMalformedOperationCannotBeOverwritten(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	op := Operation{ID: "bad", Kind: "install", Status: "started", Started: fixedTime}
	raw, _ := json.Marshal(op)
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "Before")
	raw, _ = json.Marshal(m)
	if _, err := s.db.Exec("INSERT INTO operations(scope,id,payload,started) VALUES(?,?,?,?)", testScope.Key(), op.ID, raw, op.Started.UnixNano()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.History(ctx, testScope); err == nil {
		t.Fatal("accepted malformed operation")
	}
	if err := s.Record(ctx, testScope, op); err == nil {
		t.Fatal("overwrote malformed operation")
	}
}
func TestReadOnly(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "missing", "state.db")
	if _, err := LoadReadOnly(ctx, path, testScope); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatal("created missing directory")
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Update(ctx, testScope, func(d *Data) error { d.Managed = []model.ID{testID}; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadReadOnly(ctx, path, testScope); err == nil {
		t.Fatal("accepted active WAL")
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	d, err := LoadReadOnly(ctx, path, testScope)
	if err != nil || len(d.Managed) != 1 || d.Managed[0] != testID {
		t.Fatalf("%+v %v", d, err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err = os.Stat(path + suffix); !os.IsNotExist(err) {
			t.Fatalf("created %s", suffix)
		}
	}
}
func TestReadOnlyRejectsUnversioned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.db")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReadOnly(context.Background(), path, testScope); err == nil {
		t.Fatal("accepted unversioned database")
	}
}

func TestCanonicalIDsAndScopes(t *testing.T) {
	for _, id := range []model.ID{
		{Kind: model.Formula, Name: "jq/"}, {Kind: model.Formula, Name: "owner/tap"},
		{Kind: model.Cask, Name: "owner//name"}, {Kind: model.Tap, Name: "owner"},
		{Kind: model.Tap, Name: "owner/tap/name"}, {Kind: model.Formula, Name: "--bad"},
		{Kind: model.Formula, Name: "../jq"}, {Kind: model.Cask, Name: "x y"},
	} {
		if validID(id) {
			t.Errorf("accepted %+v", id)
		}
	}
	for _, id := range []model.ID{
		{Kind: model.Formula, Name: "python@3.13"}, {Kind: model.Cask, Name: "owner/tap/app"},
		{Kind: model.Tap, Name: "owner/tap"},
	} {
		if !validID(id) {
			t.Errorf("rejected %+v", id)
		}
	}
	for _, scope := range []Scope{
		{Backend: "bogus", Prefix: "/opt/homebrew"}, {Backend: model.Homebrew, Prefix: "/"},
		{Backend: model.Malt, Prefix: "/opt/malt/../malt"}, {Backend: model.Malt, Prefix: "relative"},
	} {
		if err := scope.validate(); err == nil {
			t.Errorf("accepted %+v", scope)
		}
	}
}

func TestRejectMalformedVersionOneSchema(t *testing.T) {
	ctx := context.Background()
	for _, setup := range []string{
		`CREATE TABLE state(scope TEXT,payload BLOB);
   CREATE TABLE operations(scope TEXT NOT NULL,id TEXT NOT NULL,payload BLOB NOT NULL,started INTEGER NOT NULL,PRIMARY KEY(scope,id));
   CREATE INDEX operations_recent ON operations(scope,started DESC);
   INSERT INTO state VALUES('same','{}'),('same','{}');`,
		`CREATE TABLE state (scope TEXT PRIMARY KEY, payload BLOB NOT NULL);
   CREATE TABLE operations(scope TEXT NOT NULL,id TEXT NOT NULL,payload BLOB NOT NULL,started INTEGER NOT NULL);
   CREATE INDEX operations_recent ON operations(scope,started DESC);`,
		`CREATE TABLE state (scope TEXT PRIMARY KEY, payload BLOB NOT NULL);
   CREATE TABLE operations(scope TEXT NOT NULL,id TEXT NOT NULL,payload BLOB NOT NULL,started INTEGER NOT NULL,PRIMARY KEY(scope,id));
   CREATE INDEX operations_recent ON operations(scope,started DESC);
   CREATE TRIGGER unexpected AFTER INSERT ON state BEGIN DELETE FROM state; END;`,
	} {
		path := filepath.Join(t.TempDir(), "state.db")
		db, err := sql.Open("sqlite3", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(setup + " PRAGMA user_version=1;"); err != nil {
			t.Fatal(err)
		}
		if err = db.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err = LoadReadOnly(ctx, path, testScope); err == nil {
			t.Fatal("read-only accepted malformed schema")
		}
		if store, err := Open(path); err == nil {
			store.Close()
			t.Fatal("open accepted malformed schema")
		}
	}
}
