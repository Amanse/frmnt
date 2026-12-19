package state

import (
	"context"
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
