package releasestore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"frmnt/internal/githubrelease"
)

func stageFixture(t *testing.T, s Store, r githubrelease.Resolved, asset []byte) {
	t.Helper()
	if _, err := s.Stage(context.Background(), r, func(_ context.Context, _ githubrelease.Resolved, w io.Writer) error {
		_, err := w.Write(asset)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func sourceBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func TestActivationReadOnlyAndForeignCollision(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if packages, err := s.Active(ctx); err != nil || len(packages) != 0 {
		t.Fatalf("absent store: %v %v", packages, err)
	}
	if _, err := os.Stat(s.Root); !os.IsNotExist(err) {
		t.Fatalf("read created store: %v", err)
	}
	r, asset := fixtureRelease(t)
	stageFixture(t, s, r, asset)
	bin := filepath.Join(s.BinPath(), "tool")
	if err := os.WriteFile(bin, []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, nil, []githubrelease.Resolved{r}, sourceBinary(t)); err == nil {
		t.Fatal("foreign export overwritten")
	}
	b, err := os.ReadFile(bin)
	if err != nil || string(b) != "foreign" {
		t.Fatalf("foreign export: %s %v", b, err)
	}
	if err = os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if err = s.Activate(ctx, nil, []githubrelease.Resolved{r}, sourceBinary(t)); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(bin); err != nil || target != s.launcherPath() {
		t.Fatalf("stable link: %s %v", target, err)
	}
	if got, err := s.Active(ctx); err != nil || !reflect.DeepEqual(got, []githubrelease.Resolved{r}) {
		t.Fatalf("active: %+v %v", got, err)
	}
	if err = s.Activate(ctx, nil, nil, sourceBinary(t)); err == nil {
		t.Fatal("stale activation compare-and-swap accepted")
	}
}

func TestActivationJournalRecoveryBothSides(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r, asset := fixtureRelease(t)
	stageFixture(t, s, r, asset)
	next := r
	next.Repo = "example/second"
	next.Bins = map[string]string{"second": "tool"}
	next.RepositoryID = 20
	next.ReleaseID = 21
	next.AssetID = 22
	stageFixture(t, s, next, asset)
	if err := s.Activate(ctx, nil, []githubrelease.Resolved{r}, sourceBinary(t)); err != nil {
		t.Fatal(err)
	}
	oldIndex, _ := newIndex([]githubrelease.Resolved{r})
	nextIndex, _ := newIndex([]githubrelease.Resolved{next})
	prepare := func() {
		t.Helper()
		if err := publishMetadata(s.journalPath(), activationJournal{activationSchema, oldIndex, nextIndex}, false); err != nil {
			t.Fatal(err)
		}
		if err := s.ensureLinks(indexExports(nextIndex)); err != nil {
			t.Fatal(err)
		}
	}
	prepare()
	if got, err := s.Active(ctx); err != nil || !reflect.DeepEqual(got, oldIndex.Packages) {
		t.Fatalf("pending before: %+v %v", got, err)
	}
	if err := s.Activate(ctx, oldIndex.Packages, oldIndex.Packages, sourceBinary(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(s.BinPath(), "second")); !os.IsNotExist(err) {
		t.Fatalf("uncommitted addition survived recovery: %v", err)
	}
	prepare()
	if err := publishMetadata(s.indexPath(), nextIndex, true); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Active(ctx); err != nil || !reflect.DeepEqual(got, nextIndex.Packages) {
		t.Fatalf("pending after: %+v %v", got, err)
	}
	if err := s.Activate(ctx, nextIndex.Packages, nextIndex.Packages, sourceBinary(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(s.BinPath(), "tool")); !os.IsNotExist(err) {
		t.Fatalf("obsolete link survived recovery: %v", err)
	}
	plan, err := s.PreviewCollect(ctx)
	if err != nil || !reflect.DeepEqual(plan.Removed, []githubrelease.Resolved{r}) {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	if _, err = s.Verify(r); err != nil {
		t.Fatalf("preview removed payload: %v", err)
	}
	got, err := s.Collect(ctx)
	if err != nil || len(got.Removed) != 1 {
		t.Fatalf("collect: %+v %v", got, err)
	}
	if _, err = os.Lstat(s.generation(r)); !os.IsNotExist(err) {
		t.Fatalf("retired payload remains: %v", err)
	}
	if _, err = s.Verify(next); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseChildProcess(t *testing.T) {
	if os.Getenv("FRMNT_RELEASE_TEST_CHILD") != "1" {
		return
	}
	args := os.Args
	for i, arg := range args {
		if arg == "--" {
			args = args[i+1:]
			break
		}
	}
	if len(args) == 2 {
		if err := os.WriteFile(args[0], []byte("running"), 0600); err != nil {
			os.Exit(111)
		}
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(args[1]); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(args[1]); err != nil {
			os.Exit(112)
		}
	}
	fmt.Println("release child completed")
	os.Exit(17)
}

func TestActivationLeaseKeepsRunningGeneration(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	t.Setenv("FRMNT_RELEASE_TEST_CHILD", "1")
	r, asset := fixtureRelease(t)
	stageFixture(t, s, r, asset)
	newer := r
	newer.Tag = "v2"
	newer.ReleaseID++
	newer.AssetID++
	stageFixture(t, s, newer, asset)
	if err := s.Activate(ctx, nil, []githubrelease.Resolved{r}, sourceBinary(t)); err != nil {
		t.Fatal(err)
	}
	signal := filepath.Join(t.TempDir(), "running")
	finish := filepath.Join(t.TempDir(), "finish")
	var output bytes.Buffer
	done := make(chan error, 1)
	go func() {
		code, err := RunLauncher(ctx, s.Root, "tool", []string{"-test.run=TestReleaseChildProcess", "--", signal, finish}, nil, &output, &output)
		if code != 17 {
			err = fmt.Errorf("child code %d: %w", code, err)
		}
		done <- err
	}()
	defer os.WriteFile(finish, nil, 0600)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(signal); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("premature child exit: %v", err)
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(signal); err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, []githubrelease.Resolved{r}, []githubrelease.Resolved{newer}, sourceBinary(t)); err != nil {
		t.Fatal(err)
	}
	result, err := s.Collect(ctx)
	if err != nil || len(result.Removed) != 0 || len(result.Retained) != 1 {
		t.Fatalf("live generation not retained: %+v %v", result, err)
	}
	if err = os.WriteFile(finish, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "release child completed") {
		t.Fatal(output.String())
	}
	if leases, err := s.Leases(ctx); err != nil || len(leases) != 0 {
		t.Fatalf("completed lease: %+v %v", leases, err)
	}
	result, err = s.Collect(ctx)
	if err != nil || len(result.Removed) != 1 {
		t.Fatalf("old generation: %+v %v", result, err)
	}
}

func TestRetainedLeaseRequiresExplicitRelease(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r, asset := fixtureRelease(t)
	stageFixture(t, s, r, asset)
	if err := s.RetireTemporary(ctx, r); err != nil {
		t.Fatal(err)
	}
	lock, err := s.lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := s.reserve(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	if err = s.ReleaseLease(ctx, lease.Token); err == nil {
		t.Fatal("live lease was released")
	}
	lease.PID = 2147483647
	lease.ProcessStart = "not a process"
	if err = publishMetadata(s.leasePath(lease.Token), lease, true); err != nil {
		t.Fatal(err)
	}
	plan, err := s.PreviewCollect(ctx)
	if err != nil || len(plan.Removed) != 0 || len(plan.Retained) != 1 {
		t.Fatalf("dead but retained: %+v %v", plan, err)
	}
	if err = s.ReleaseLease(ctx, lease.Token); err != nil {
		t.Fatal(err)
	}
	result, err := s.Collect(ctx)
	if err != nil || len(result.Removed) != 1 {
		t.Fatalf("released: %+v %v", result, err)
	}
}

func officialAssets(t *testing.T) ([]byte, ed25519.PrivateKey) {
	t.Helper()
	_, raw := fixtureRelease(t)
	var output bytes.Buffer
	z := gzip.NewWriter(&output)
	archive := tar.NewWriter(z)
	if err := archive.WriteHeader(&tar.Header{Name: "frmnt", Size: int64(len(raw)), Mode: 0700, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	previous := githubrelease.OfficialPublicKeyHex
	t.Cleanup(func() { githubrelease.OfficialPublicKeyHex = previous })
	githubrelease.OfficialPublicKeyHex = hex.EncodeToString(pub)
	return output.Bytes(), priv
}

func selfFixture(t *testing.T, key ed25519.PrivateKey, asset []byte, sequence uint64) githubrelease.Resolved {
	t.Helper()
	tag := fmt.Sprintf("v1.0.%d", sequence)
	recipe := githubrelease.SelfRecipe("latest")
	name, err := recipe.AssetName(tag)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(asset)
	m := githubrelease.OfficialManifest{Schema: 1, Repo: githubrelease.SelfRepository, RepositoryID: 1, ReleaseID: int64(sequence), AssetID: int64(sequence) + 10, Tag: tag, Sequence: sequence, Platform: "darwin/arm64", MinimumOS: "13.0", Asset: name, Size: int64(len(asset)), SHA256: hex.EncodeToString(sum[:]), LauncherProtocol: 1, StateSchemaMin: 1, StateSchemaMax: 1}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	r, err := githubrelease.ResolveOfficialLocal(recipe, raw, ed25519.Sign(key, raw))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSelfActivationRollbackAndRemoval(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	asset, key := officialAssets(t)
	first := selfFixture(t, key, asset, 1)
	second := selfFixture(t, key, asset, 2)
	unactivated := selfFixture(t, key, asset, 3)
	for _, r := range []githubrelease.Resolved{first, second, unactivated} {
		stageFixture(t, s, r, asset)
	}
	if err := s.Activate(ctx, nil, []githubrelease.Resolved{first}, sourceBinary(t)); err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, []githubrelease.Resolved{first}, []githubrelease.Resolved{second}, sourceBinary(t)); err != nil {
		t.Fatal(err)
	}
	versions, err := s.SelfVersions(ctx)
	if err != nil || len(versions) != 2 || versions[0].SelfSequence() != 2 {
		t.Fatalf("self history includes staged candidate: %+v %v", versions, err)
	}
	if err = s.Activate(ctx, []githubrelease.Resolved{second}, []githubrelease.Resolved{first}, sourceBinary(t)); err == nil {
		t.Fatal("ordinary replay accepted")
	}
	if err = s.ActivateSelfRollback(ctx, []githubrelease.Resolved{second}, []githubrelease.Resolved{first}, sourceBinary(t)); err != nil {
		t.Fatal(err)
	}
	if err = s.Activate(ctx, []githubrelease.Resolved{first}, nil, sourceBinary(t)); err == nil {
		t.Fatal("ordinary removal accepted")
	}
	if err = s.DeactivateSelf(ctx, []githubrelease.Resolved{first}, nil, sourceBinary(t)); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Lstat(filepath.Join(s.BinPath(), "frmnt")); !os.IsNotExist(err) {
		t.Fatalf("self export remains: %v", err)
	}
	if err = s.Activate(ctx, nil, []githubrelease.Resolved{first}, sourceBinary(t)); err == nil {
		t.Fatal("older signed self reinstallation accepted")
	}
	if err = s.Activate(ctx, nil, []githubrelease.Resolved{second}, sourceBinary(t)); err != nil {
		t.Fatal(err)
	}
	result, err := s.Collect(ctx)
	if err != nil || len(result.Removed) != 0 {
		t.Fatalf("self recovery deleted: %+v %v", result, err)
	}
	for _, r := range []githubrelease.Resolved{first, second, unactivated} {
		if _, err = s.Verify(r); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSignedSelfRefreshesExistingLauncher(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r, raw := fixtureRelease(t)
	stageFixture(t, s, r, raw)
	if err := s.Activate(ctx, nil, []githubrelease.Resolved{r}, "/bin/echo"); err != nil {
		t.Fatal(err)
	}
	before, err := hashFile(s.launcherPath(), githubrelease.MaxAssetBytes)
	if err != nil {
		t.Fatal(err)
	}
	asset, key := officialAssets(t)
	official := selfFixture(t, key, asset, 1)
	stageFixture(t, s, official, asset)
	if err = s.Activate(ctx, []githubrelease.Resolved{r}, []githubrelease.Resolved{r, official}, sourceBinary(t)); err != nil {
		t.Fatal(err)
	}
	after, err := hashFile(s.launcherPath(), githubrelease.MaxAssetBytes)
	if err != nil {
		t.Fatal(err)
	}
	if before.SHA256 == after.SHA256 {
		t.Fatal("obsolete launcher reused")
	}
	p, err := s.Executable(official, "frmnt")
	if err != nil {
		t.Fatal(err)
	}
	signed, err := hashFile(p, githubrelease.MaxAssetBytes)
	if err != nil {
		t.Fatal(err)
	}
	if after.SHA256 != signed.SHA256 {
		t.Fatal("launcher was not replaced by the verified signed generation")
	}
}
