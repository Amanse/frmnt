package verify

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"frmnt/internal/model"
)

type runnerFunc func(context.Context, model.Command) (model.Result, error)

func (f runnerFunc) Run(c context.Context, cmd model.Command) (model.Result, error) { return f(c, cmd) }
func put(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}
func brewFixture(t *testing.T) (string, Verifier, model.Snapshot) {
	t.Helper()
	root := t.TempDir()
	brew := filepath.Join(root, "bin", "brew")
	put(t, brew, "#!/bin/sh\n", 0755)
	put(t, filepath.Join(root, "Cellar", "foo", "1.0", "INSTALL_RECEIPT.json"), `{"installed_on_request":true,"runtime_dependencies":[],"source":{"tap":"homebrew/core","versions":{"stable":"1.0"}}}`, 0644)
	put(t, filepath.Join(root, "Caskroom", "bar", ".metadata", "INSTALL_RECEIPT.json"), `{"installed_on_request":false,"loaded_from_api":true,"source":{"tap":"other/apps","version":"2.0,3"}}`, 0644)
	put(t, filepath.Join(root, "Caskroom", "bar", ".metadata", "2.0,3", "stamp", "Casks", "bar.json"), `{}`, 0644)
	put(t, filepath.Join(root, "Library", "Taps", "other", "homebrew-apps", ".git", "config"), "[remote \"origin\"]\n url = https://github.com/other/homebrew-apps.git\n", 0644)
	v := Verifier{BrewExecutable: brew, Runner: runnerFunc(func(_ context.Context, c model.Command) (model.Result, error) {
		if c.Executable != brew || !reflect.DeepEqual(c.Args, []string{"--prefix"}) {
			return model.Result{}, errors.New("unexpected command")
		}
		return model.Result{Stdout: []byte(root + "\n")}, nil
	})}
	s := model.Snapshot{Backend: model.Homebrew, Prefix: root, Warnings: []string{"original"}, Packages: []model.Package{
		{ID: model.ID{Kind: model.Formula, Name: "foo"}, Versions: []string{"1.0"}},
		{ID: model.ID{Kind: model.Cask, Name: "other/apps/bar"}, Versions: []string{"2.0,3"}, DependenciesComplete: true},
		{ID: model.ID{Kind: model.Tap, Name: "other/apps"}},
	}}
	return root, v, s
}
func TestBrewReceipts(t *testing.T) {
	root, v, s := brewFixture(t)
	out, err := v.Verify(context.Background(), s)
	if err != nil || !out.Verified {
		t.Fatalf("%+v %v", out, err)
	}
	if out.Packages[0].Requested == nil || !*out.Packages[0].Requested || !out.Packages[0].DependenciesComplete {
		t.Fatal(out.Packages[0])
	}
	if out.Packages[1].Requested == nil || *out.Packages[1].Requested || out.Packages[1].DependenciesComplete {
		t.Fatal(out.Packages[1])
	}
	if s.Verified || s.Packages[0].Requested != nil || !s.Packages[1].DependenciesComplete {
		t.Fatal("input modified")
	}
	// A missing receipt must never look like an empty store.
	if err := os.Remove(filepath.Join(root, "Cellar", "foo", "1.0", "INSTALL_RECEIPT.json")); err != nil {
		t.Fatal(err)
	}
	out, err = v.Verify(context.Background(), s)
	if err != nil || out.Verified || len(out.Warnings) < 2 {
		t.Fatalf("%+v %v", out, err)
	}
}
func TestBrewUncertain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(string, *Verifier, *model.Snapshot)
	}{
		{"version mismatch", func(_ string, _ *Verifier, s *model.Snapshot) { s.Packages[0].Versions = []string{"2"} }},
		{"omitted package", func(_ string, _ *Verifier, s *model.Snapshot) { s.Packages = s.Packages[1:] }},
		{"wrong source", func(root string, _ *Verifier, _ *model.Snapshot) {
			put(t, filepath.Join(root, "Cellar", "foo", "1.0", "INSTALL_RECEIPT.json"), `{"source":{"tap":"other/tools"}}`, 0644)
		}},
		{"malformed receipt", func(root string, _ *Verifier, _ *model.Snapshot) {
			put(t, filepath.Join(root, "Cellar", "foo", "1.0", "INSTALL_RECEIPT.json"), "{", 0644)
		}},
		{"wrong origin", func(root string, _ *Verifier, _ *model.Snapshot) {
			put(t, filepath.Join(root, "Library", "Taps", "other", "homebrew-apps", ".git", "config"), "[remote \"origin\"]\nurl=https://github.com/evil/homebrew-apps", 0644)
		}},
		{"runner failure", func(_ string, v *Verifier, _ *model.Snapshot) {
			v.Runner = runnerFunc(func(context.Context, model.Command) (model.Result, error) {
				return model.Result{}, errors.New("failed")
			})
		}},
		{"wrong prefix", func(root string, v *Verifier, _ *model.Snapshot) {
			v.Runner = runnerFunc(func(context.Context, model.Command) (model.Result, error) {
				return model.Result{Stdout: []byte(filepath.Dir(root))}, nil
			})
		}},
		{"different executable", func(root string, v *Verifier, _ *model.Snapshot) {
			v.BrewExecutable = filepath.Join(root, "bin", "other")
			put(t, v.BrewExecutable, "x", 0755)
		}},
		{"symlink receipt", func(root string, _ *Verifier, _ *model.Snapshot) {
			p := filepath.Join(root, "Cellar", "foo", "1.0", "INSTALL_RECEIPT.json")
			os.Rename(p, p+".copy")
			if err := os.Symlink(p+".copy", p); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, v, s := brewFixture(t)
			tc.mutate(root, &v, &s)
			out, err := v.Verify(context.Background(), s)
			if err != nil || out.Verified || len(out.Warnings) < 2 {
				t.Fatalf("%+v %v", out, err)
			}
		})
	}
}
func TestBrewSymlinkIdentityAndEmpty(t *testing.T) {
	root := t.TempDir()
	put(t, filepath.Join(root, "Homebrew", "bin", "brew"), "x", 0755)
	if err := os.MkdirAll(filepath.Join(root, "bin"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../Homebrew/bin/brew", filepath.Join(root, "bin", "brew")); err != nil {
		t.Fatal(err)
	}
	v := Verifier{BrewExecutable: filepath.Join(root, "bin", "brew"), Runner: runnerFunc(func(context.Context, model.Command) (model.Result, error) {
		return model.Result{Stdout: []byte(root)}, nil
	})}
	s := model.Snapshot{Backend: model.Homebrew, Prefix: root}
	out, err := v.Verify(context.Background(), s)
	if err != nil || !out.Verified {
		t.Fatalf("%+v %v", out, err)
	}
	outside := filepath.Join(t.TempDir(), "brew")
	put(t, outside, "x", 0755)
	os.Remove(v.BrewExecutable)
	if err := os.Symlink(outside, v.BrewExecutable); err != nil {
		t.Fatal(err)
	}
	out, err = v.Verify(context.Background(), s)
	if err != nil || out.Verified {
		t.Fatalf("%+v %v", out, err)
	}
}
func maltFixture(t *testing.T) (string, Verifier, model.Snapshot) {
	t.Helper()
	if _, err := os.Stat("/usr/bin/sqlite3"); err != nil {
		t.Skip("system sqlite3 unavailable")
	}
	root := t.TempDir()
	malt := filepath.Join(root, "bin", "malt")
	put(t, malt, "x", 0755)
	db := filepath.Join(root, "db", "malt.db")
	if err := os.MkdirAll(filepath.Dir(db), 0755); err != nil {
		t.Fatal(err)
	}
	sql := `CREATE TABLE schema_version(version INTEGER PRIMARY KEY);
 INSERT INTO schema_version VALUES(19);
 CREATE TABLE kegs(id INTEGER PRIMARY KEY,name TEXT,version TEXT,tap TEXT,full_name TEXT,install_reason TEXT,pinned INTEGER,revision INTEGER,cellar_path TEXT,store_sha256 TEXT);
 CREATE TABLE dependencies(keg_id INTEGER,dep_name TEXT,dep_type TEXT);
 CREATE TABLE casks(token TEXT,version TEXT,tap TEXT,pinned INTEGER,app_path TEXT);
 CREATE TABLE taps(name TEXT);
 INSERT INTO kegs VALUES(1,'foo','1','other/tools','other/tools/foo','direct',0,0,'%s/Cellar/foo/1','abc');
 INSERT INTO kegs VALUES(2,'barfoo','2','homebrew/core','barfoo','dependency',0,0,'%s/Cellar/barfoo/2','def');
 INSERT INTO dependencies VALUES(1,'barfoo','runtime');
 INSERT INTO casks VALUES('bar','2','homebrew/cask',0,'%s/Applications/bar.app');
 INSERT INTO taps VALUES('other/tools');`
	sql = fmt.Sprintf(sql, root, root, root)
	for _, r := range []struct{ path, tap, version, digest string }{{"Cellar/foo/1", "other/tools", "1", "abc"}, {"Cellar/barfoo/2", "homebrew/core", "2", "def"}} {
		put(t, filepath.Join(root, r.path, "INSTALL_RECEIPT.json"), fmt.Sprintf(`{"source":{"vendor":"malt","tap":%q,"versions":{"stable":%q}},"store_sha256":%q}`, r.tap, r.version, r.digest), 0644)
	}

	for _, dir := range []string{"Cellar/foo/1", "Cellar/barfoo/2", "Applications/bar.app"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if b, err := exec.Command("/usr/bin/sqlite3", db, sql).CombinedOutput(); err != nil {
		t.Fatalf("%s %v", b, err)
	}
	v := Verifier{MaltExecutable: malt, Runner: runnerFunc(func(ctx context.Context, c model.Command) (model.Result, error) {
		if c.Executable == malt && reflect.DeepEqual(c.Args, []string{"--version"}) {
			return model.Result{Stdout: []byte("malt 0.25.9\n")}, nil
		}
		if c.Executable != "/usr/bin/sqlite3" || len(c.Args) < 5 || c.Args[0] != "-readonly" {
			return model.Result{}, errors.New("unexpected command")
		}
		cmd := exec.CommandContext(ctx, c.Executable, c.Args...)
		b, err := cmd.Output()
		return model.Result{Stdout: b}, err
	})}
	s := model.Snapshot{Backend: model.Malt, Prefix: root, Packages: []model.Package{
		{ID: model.ID{Kind: model.Formula, Name: "other/tools/foo"}, Versions: []string{"1"}, DependenciesComplete: true, Dependencies: []model.ID{{Kind: model.Formula, Name: "barfoo"}}},
		{ID: model.ID{Kind: model.Cask, Name: "bar"}, Versions: []string{"2"}},
		{ID: model.ID{Kind: model.Formula, Name: "barfoo"}, Versions: []string{"2"}},
		{ID: model.ID{Kind: model.Tap, Name: "other/tools"}},
	}}
	return root, v, s
}
func TestMaltDatabase(t *testing.T) {
	root, v, s := maltFixture(t)
	out, err := v.Verify(context.Background(), s)
	if err != nil || !out.Verified {
		t.Fatalf("%+v %v", out, err)
	}
	if out.Packages[0].Requested == nil || !*out.Packages[0].Requested || !out.Packages[0].DependenciesComplete {
		t.Fatal(out.Packages[0])
	}
	// An unregistered tap still qualifies a package from its own DB row.
	s.Packages[0].ID.Name = "foo"
	out, err = v.Verify(context.Background(), s)
	if err != nil || out.Verified {
		t.Fatalf("%+v %v", out, err)
	}
	s.Packages[0].ID.Name = "other/tools/foo"
	if err := os.WriteFile(filepath.Join(root, "db", "malt.db-wal"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	out, err = v.Verify(context.Background(), s)
	if err != nil || out.Verified || !strings.Contains(out.Warnings[len(out.Warnings)-1], "journal") {
		t.Fatalf("%+v %v", out, err)
	}
}
func TestMaltCorruptAndSchema(t *testing.T) {
	root, v, s := maltFixture(t)
	db := filepath.Join(root, "db", "malt.db")
	if b, err := exec.Command("/usr/bin/sqlite3", db, "INSERT INTO schema_version VALUES(20)").CombinedOutput(); err != nil {
		t.Fatalf("%s %v", b, err)
	}
	out, err := v.Verify(context.Background(), s)
	if err != nil || out.Verified {
		t.Fatalf("%+v %v", out, err)
	}
	put(t, db, "bad", 0644)
	out, err = v.Verify(context.Background(), s)
	if err != nil || out.Verified {
		t.Fatalf("%+v %v", out, err)
	}
}
func TestCancellation(t *testing.T) {
	_, v, s := brewFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out, err := v.Verify(ctx, s)
	if !errors.Is(err, context.Canceled) || out.Verified {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestMaltEdgesMustAgree(t *testing.T) {
	_, v, s := maltFixture(t)
	s.Packages[0].Dependencies = nil
	out, err := v.Verify(context.Background(), s)
	if err != nil || !out.Verified || out.Packages[0].DependenciesComplete || len(out.Packages[0].Dependencies) != 1 {
		t.Fatalf("%+v %v", out, err)
	}
}
func TestCaskReceiptDependencies(t *testing.T) {
	root, v, s := brewFixture(t)
	path := filepath.Join(root, "Caskroom", "bar", ".metadata", "INSTALL_RECEIPT.json")
	put(t, path, `{"loaded_from_api":true,"runtime_dependencies":{"formula":[{"full_name":"foo"}]},"source":{"tap":"other/apps","version":"2.0,3"}}`, 0644)
	out, err := v.Verify(context.Background(), s)
	if err != nil || !out.Verified || !out.Packages[1].DependenciesComplete || !reflect.DeepEqual(out.Packages[1].Dependencies, []model.ID{{Kind: model.Formula, Name: "foo"}}) {
		t.Fatalf("%+v %v", out, err)
	}
	put(t, path, `{"loaded_from_api":true,"runtime_dependencies":{"formula":[{"full_name":"missing"}]},"source":{"tap":"other/apps","version":"2.0,3"}}`, 0644)
	out, err = v.Verify(context.Background(), s)
	if err != nil || !out.Verified || out.Packages[1].DependenciesComplete {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestMaltPinsAndDirectRead(t *testing.T) {
	root, v, s := maltFixture(t)
	yes := true
	s.Packages[0].Pinned = &yes
	out, err := v.Verify(context.Background(), s)
	if err != nil || out.Verified || !strings.Contains(out.Warnings[len(out.Warnings)-1], "pin mismatch") {
		t.Fatalf("%+v %v", out, err)
	}
	// A checkpointed WAL-mode database has a version 2 header even after
	// SQLite closes and removes its sidecars.
	db := filepath.Join(root, "db", "malt.db")
	if b, err := exec.Command("/usr/bin/sqlite3", db, "PRAGMA journal_mode=wal;").CombinedOutput(); err != nil {
		t.Fatalf("%s %v", b, err)
	}
	direct, err := v.ReadMalt(context.Background(), root)
	if err != nil || !direct.Verified || len(direct.Packages) != 4 {
		t.Fatalf("%+v %v", direct, err)
	}
	for _, p := range direct.Packages {
		if p.ID.Name == "other/tools/foo" && (p.Pinned == nil || *p.Pinned || !p.DependenciesComplete || len(p.Dependencies) != 1) {
			t.Fatal(p)
		}
	}
	if err := os.WriteFile(db+"-wal", []byte("unsafe"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = v.ReadMalt(context.Background(), root); err == nil {
		t.Fatal("accepted active WAL")
	}
}
func TestBrewReceiptIdentityAndEdges(t *testing.T) {
	root, v, s := brewFixture(t)
	path := filepath.Join(root, "Cellar", "foo", "1.0", "INSTALL_RECEIPT.json")
	put(t, path, `{"source":{"tap":"homebrew/core","versions":{"stable":"9"}},"runtime_dependencies":[]}`, 0644)
	out, err := v.Verify(context.Background(), s)
	if err != nil || out.Verified {
		t.Fatalf("%+v %v", out, err)
	}
	put(t, path, `{"source":{"tap":"homebrew/core","versions":{"stable":"1.0"}},"runtime_dependencies":[]}`, 0644)
	s.Packages[0].DependenciesComplete = true
	s.Packages[0].Dependencies = []model.ID{{Kind: model.Formula, Name: "missing"}}
	out, err = v.Verify(context.Background(), s)
	if err != nil || !out.Verified || out.Packages[0].DependenciesComplete {
		t.Fatalf("%+v %v", out, err)
	}
	cask := filepath.Join(root, "Caskroom", "bar", ".metadata", "INSTALL_RECEIPT.json")
	put(t, cask, `{"source":{"tap":"other/apps","version":"2.0,3"}}`, 0644)
	out, err = v.Verify(context.Background(), s)
	if err != nil || out.Verified {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestBrewPartialPositiveDependency(t *testing.T) {
	root, v, s := brewFixture(t)
	put(t, filepath.Join(root, "Cellar", "other", "1", "INSTALL_RECEIPT.json"), `{"source":{"tap":"homebrew/core","versions":{"stable":"1"}},"runtime_dependencies":[]}`, 0644)
	s.Packages = append(s.Packages, model.Package{ID: model.ID{Kind: model.Formula, Name: "other"}, Versions: []string{"1"}})
	s.Packages[0].DependenciesComplete = false
	s.Packages[0].Dependencies = []model.ID{{Kind: model.Formula, Name: "other"}}
	out, err := v.Verify(context.Background(), s)
	if err != nil || !out.Verified || out.Packages[0].DependenciesComplete || !reflect.DeepEqual(out.Packages[0].Dependencies, s.Packages[0].Dependencies) {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestPartialCaskDefinitionWithSourceReceipt(t *testing.T) {
	root, v, s := brewFixture(t)
	path := filepath.Join(root, "Caskroom", "bar", ".metadata", "INSTALL_RECEIPT.json")
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(canonicalRoot, "Library", "Taps", "other", "homebrew-apps", "Casks", "bar.rb")
	put(t, path, fmt.Sprintf(`{"loaded_from_api":false,"runtime_dependencies":{},"source":{"tap":"other/apps","version":"2.0,3","path":%q,"tap_git_head":"0123456789abcdef0123456789abcdef01234567"}}`, source), 0644)
	put(t, filepath.Join(root, "Caskroom", "bar", ".metadata", "2.0,3", "stamp", "Casks", "bar.json"), `{"url_specs":{}}`, 0644)
	out, err := v.Verify(context.Background(), s)
	if err != nil || !out.Verified {
		t.Fatalf("%+v %v", out, err)
	}
}
