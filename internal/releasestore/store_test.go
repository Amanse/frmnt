package releasestore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"frmnt/internal/githubrelease"
)

func newStore(t *testing.T) Store {
	t.Helper()
	physical, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return Store{Root: filepath.Join(physical, "releases")}
}

func fixtureRelease(t *testing.T) (githubrelease.Resolved, []byte) {
	t.Helper()
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		t.Skip("fixture requires a native Apple Silicon executable")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	asset, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	recipe := githubrelease.Recipe{Repo: "example/tool", Version: "v1", Asset: "tool", Bins: map[string]string{"tool": "tool"}}
	fingerprint, err := recipe.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(asset)
	return githubrelease.Resolved{Repo: recipe.Repo, Tag: recipe.Version, Asset: recipe.Asset, RepositoryID: 1, ReleaseID: 2, AssetID: 3, Size: int64(len(asset)), SHA256: hex.EncodeToString(sum[:]), RecipeFingerprint: fingerprint, Verification: "github-digest", Bins: recipe.Bins}, asset
}

func TestStoreInspectDoesNotProvisionAndRejectsForeignRoot(t *testing.T) {
	s := newStore(t)
	if ready, err := s.Inspect(); err != nil || ready {
		t.Fatalf("ready=%v err=%v", ready, err)
	}
	if _, err := os.Stat(s.Root); !os.IsNotExist(err) {
		t.Fatalf("inspection created store: %v", err)
	}
	if err := os.Mkdir(s.Root, 0700); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(s.Root, "foreign")
	if err := os.WriteFile(foreign, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(); err == nil {
		t.Fatal("claimed foreign root")
	}
	if b, err := os.ReadFile(foreign); err != nil || string(b) != "keep" {
		t.Fatalf("foreign file changed: %q %v", b, err)
	}
}

func TestStoreRejectsSymlinkAndPhysicalAlias(t *testing.T) {
	s := newStore(t)
	native := filepath.Join(filepath.Dir(s.Root), "Native")
	if err := os.Mkdir(native, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(native, s.Root); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(); err == nil {
		t.Fatal("symlink accepted")
	}
	s.Root = filepath.Join(filepath.Dir(s.Root), "NATIVE", "new")
	s.Protected = []string{native}
	if _, err := os.Stat(filepath.Dir(s.Root)); err == nil {
		if err = s.Init(); err == nil || !strings.Contains(err.Error(), "overlaps") {
			t.Fatalf("physical overlap accepted: %v", err)
		}
	}
}

func TestStageVerifiedArchiveAndRejectTampering(t *testing.T) {
	s := newStore(t)
	r, asset := fixtureRelease(t)
	calls := 0
	download := func(_ context.Context, _ githubrelease.Resolved, w io.Writer) error {
		calls++
		_, err := w.Write(asset)
		return err
	}
	receipt, err := s.Stage(context.Background(), r, download)
	if err != nil {
		t.Fatal(err)
	}
	if len(receipt.Files) != 1 || calls != 1 {
		t.Fatalf("files=%v calls=%d", receipt.Files, calls)
	}
	if _, err = s.Stage(context.Background(), r, nil); err != nil {
		t.Fatalf("repeat stage: %v", err)
	}
	if _, err = s.Verify(r); err != nil {
		t.Fatal(err)
	}
	other := r
	other.Tag, other.ReleaseID, other.AssetID = "v2", 4, 5
	if _, err = s.Stage(context.Background(), other, nil); err != nil {
		t.Fatalf("verified offline archive reuse failed: %v", err)
	}
	empty := filepath.Join(s.generation(r), "payload", "unexpected")
	if err = os.Mkdir(empty, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Verify(r); err == nil {
		t.Fatal("unrecorded directory accepted")
	}
	if err = os.Remove(empty); err != nil {
		t.Fatal(err)
	}
	export := filepath.Join(s.generation(r), "payload", "tool")
	if err = os.WriteFile(export, []byte("modified"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Verify(r); err == nil {
		t.Fatal("tampered generation accepted")
	}
	if _, err = s.Stage(context.Background(), r, download); err == nil || calls != 1 {
		t.Fatalf("tampered generation silently replaced: %v calls=%d", err, calls)
	}
}

func TestStageBadDigestDoesNotPublish(t *testing.T) {
	s := newStore(t)
	r, asset := fixtureRelease(t)
	r.SHA256 = strings.Repeat("0", 64)
	download := func(_ context.Context, _ githubrelease.Resolved, w io.Writer) error {
		_, err := w.Write(asset)
		return err
	}
	if _, err := s.Stage(context.Background(), r, download); err == nil {
		t.Fatal("incorrect digest accepted")
	}
	if _, err := os.Stat(s.generation(r)); !os.IsNotExist(err) {
		t.Fatalf("generation published: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Root, "archives", "sha256", r.SHA256)); !os.IsNotExist(err) {
		t.Fatalf("archive published: %v", err)
	}
}

func TestStoreRejectsUncreatedCaseAliasBeforeWriting(t *testing.T) {
	s := newStore(t)
	s.Protected = []string{filepath.Join(filepath.Dir(s.Root), "RELEASES")}
	if err := s.Init(); err == nil {
		t.Fatal("uncreated alias accepted")
	}
	if _, err := os.Lstat(s.Root); !os.IsNotExist(err) {
		t.Fatalf("created protected path: %v", err)
	}
}

func TestStoreRejectsWritableOwnedDirectories(t *testing.T) {
	s := newStore(t)
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Root, "global", "packages")
	if err := os.Chmod(path, 0777); err != nil {
		t.Fatal(err)
	}
	if ready, err := s.Inspect(); ready || err == nil {
		t.Fatalf("insecure store accepted: %v %v", ready, err)
	}
	if err := s.Init(); err == nil {
		t.Fatal("insecure directory reused")
	}
}
