package state

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"frmnt/internal/model"
)

var testScope = Scope{Backend: model.Homebrew, Prefix: "/opt/homebrew"}
var otherScope = Scope{Backend: model.Malt, Prefix: "/opt/homebrew"}
var testID = model.ID{Kind: model.Formula, Name: "git"}
var fixedTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, e := Open(filepath.Join(t.TempDir(), "private", "state.db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func TestStatePersistenceAndIsolation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "private", "state.db")
	s, e := Open(path)
	if e != nil {
		t.Fatal(e)
	}
	if fi, e := os.Stat(path); e != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf("private file: %v %v", fi, e)
	}
	if e = s.Update(ctx, testScope, func(d *Data) error {
		d.Managed = []model.ID{testID}
		d.Claims = []Claim{{ID: testID, Expires: fixedTime}}
		d.Leases = []Lease{{Token: "token", IDs: []model.ID{testID}, PID: 123, ProcessStart: "start", Started: fixedTime}}
		d.Projects = []Project{{Path: "/project", Roots: []model.ID{testID}}}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	sentinel := errors.New("rollback")
	if e = s.Update(ctx, testScope, func(d *Data) error { d.Managed = nil; return sentinel }); !errors.Is(e, sentinel) {
		t.Fatal(e)
	}
	if d, e := s.Load(ctx, otherScope); e != nil || len(d.Managed) != 0 {
		t.Fatalf("scope leak: %+v %v", d, e)
	}
	if e = s.Close(); e != nil {
		t.Fatal(e)
	}
	s, e = Open(path)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	d, e := s.Load(ctx, testScope)
	if e != nil || len(d.Managed) != 1 || len(d.Claims) != 1 || len(d.Leases) != 1 || len(d.Projects) != 1 {
		t.Fatalf("%+v %v", d, e)
	}
}
func TestHistory(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	op := Operation{ID: "one", Kind: "install", Status: "started", Before: []byte("before"), Started: fixedTime}
	if e := s.Record(ctx, testScope, op); e != nil {
		t.Fatal(e)
	}
	op.Status = "complete"
	op.After = []byte("after")
	if e := s.Record(ctx, testScope, op); e != nil {
		t.Fatal(e)
	}
	op.ID = "two"
	op.Started = fixedTime.Add(time.Second)
	if e := s.Record(ctx, testScope, op); e != nil {
		t.Fatal(e)
	}
	ops, e := s.History(ctx, testScope)
	if e != nil || len(ops) != 2 || ops[0].ID != "two" || ops[1].Status != "complete" || string(ops[1].After) != "after" {
		t.Fatalf("%+v %v", ops, e)
	}
	ops, e = s.History(ctx, otherScope)
	if e != nil || len(ops) != 0 {
		t.Fatalf("%+v %v", ops, e)
	}
}
func TestMalformedPayloadFailsClosed(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	if _, e := s.db.Exec("INSERT INTO state(scope,payload) VALUES(?,?)", testScope.Key(), []byte("{")); e != nil {
		t.Fatal(e)
	}
	if _, e := s.Load(ctx, testScope); e == nil {
		t.Fatal("expected corrupt state error")
	}
	if e := s.Update(ctx, testScope, func(*Data) error { return nil }); e == nil {
		t.Fatal("corrupt state overwritten")
	}
	if _, e := s.db.Exec("INSERT INTO operations(scope,id,payload,started) VALUES(?,?,?,?)", testScope.Key(), "bad", []byte("null"), 0); e != nil {
		t.Fatal(e)
	}
	if _, e := s.History(ctx, testScope); e == nil {
		t.Fatal("expected corrupt operation error")
	}
}
func TestLockExclusionAndCancellation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, testScope.Key()+".lock")
	l, e := Acquire(context.Background(), path)
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if second, e := Acquire(ctx, path); !errors.Is(e, context.DeadlineExceeded) {
		if second != nil {
			second.Close()
		}
		t.Fatalf("expected cancellation: %v", e)
	}
	other, e := Acquire(context.Background(), filepath.Join(dir, otherScope.Key()+".lock"))
	if e != nil {
		t.Fatal(e)
	}
	other.Close()
	if e = l.Close(); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(path); e != nil {
		t.Fatal("lock file removed", e)
	}
	l, e = Acquire(context.Background(), path)
	if e != nil {
		t.Fatal(e)
	}
	l.Close()
}
func TestLockRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if e := os.WriteFile(target, []byte("x"), 0600); e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(dir, "link")
	if e := os.Symlink(target, path); e != nil {
		t.Fatal(e)
	}
	if l, e := Acquire(context.Background(), path); e == nil {
		l.Close()
		t.Fatal("followed symlink")
	}
}
func TestScopeKey(t *testing.T) {
	if testScope.Key() != testScope.Key() || testScope.Key() == otherScope.Key() || testScope.Key() == (Scope{Backend: model.Homebrew, Prefix: "/other"}).Key() {
		t.Fatal("invalid key")
	}
}

func TestRetainedLeasePersistsAndLegacyShapeLoads(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	if err := s.Update(ctx, testScope, func(d *Data) error {
		d.Leases = []Lease{{Token: "retained", IDs: []model.ID{testID}, PID: 123, ProcessStart: "start", Started: fixedTime, Retained: true}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d, err := s.Load(ctx, testScope)
	if err != nil || len(d.Leases) != 1 || !d.Leases[0].Retained {
		t.Fatalf("retained flag lost: %+v %v", d, err)
	}
	// Older payloads written before Retained existed must still load.
	legacy := `{"Managed":null,"Exempt":null,"Claims":null,"Leases":[{"Token":"old","IDs":[{"kind":"formula","name":"git"}],"PID":9,"ProcessStart":"start","Started":"2026-01-02T03:04:05Z"}],"Projects":null}`
	if _, err := s.db.Exec("UPDATE state SET payload=? WHERE scope=?", []byte(legacy), testScope.Key()); err != nil {
		t.Fatal(err)
	}
	d, err = s.Load(ctx, testScope)
	if err != nil || len(d.Leases) != 1 || d.Leases[0].Retained {
		t.Fatalf("legacy lease failed: %+v %v", d, err)
	}
}
