package releaseengine

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"frmnt/internal/githubrelease"
	"frmnt/internal/releasemanifest"
	"frmnt/internal/releasestore"
)

type fakeStore struct {
	active          []githubrelease.Resolved
	staged          []githubrelease.Resolved
	activations     int
	failBefore      bool
	failAfter       bool
	stageErr        error
	selfDeactivated bool
	selfRolledBack  bool
}

func (s *fakeStore) Active(context.Context) ([]githubrelease.Resolved, error) {
	return sorted(s.active), nil
}
func (s *fakeStore) Stage(_ context.Context, r githubrelease.Resolved, _ releasestore.Download) (releasestore.Receipt, error) {
	s.staged = append(s.staged, r)
	return releasestore.Receipt{}, s.stageErr
}
func (s *fakeStore) Activate(_ context.Context, before, after []githubrelease.Resolved, _ string) error {
	if !equalActive(before, s.active) {
		return errors.New("activation compare and swap mismatch")
	}
	s.activations++
	if s.failBefore && !equalActive(before, after) {
		return errors.New("conflicting export")
	}
	s.active = sorted(after)
	if s.failAfter {
		return errors.New("interrupted after activating")
	}
	return nil
}
func (s *fakeStore) DeactivateSelf(ctx context.Context, before, after []githubrelease.Resolved, launcher string) error {
	s.selfDeactivated = true
	return s.Activate(ctx, before, after, launcher)
}
func (s *fakeStore) ActivateSelfRollback(ctx context.Context, before, after []githubrelease.Resolved, launcher string) error {
	s.selfRolledBack = true
	return s.Activate(ctx, before, after, launcher)
}

type fakeResolver struct {
	latest        string
	calls         int
	changedRepo   bool
	changedAsset  bool
	fail          bool
	beforeResolve func()
}

func (r *fakeResolver) Resolve(_ context.Context, recipe githubrelease.Recipe) (githubrelease.Resolved, error) {
	r.calls++
	if r.beforeResolve != nil {
		r.beforeResolve()
	}
	if r.fail {
		return githubrelease.Resolved{}, errors.New("offline")
	}
	tag := recipe.Version
	if tag == "latest" {
		tag = r.latest
	}
	return resolved(recipe, tag, r.changedRepo, r.changedAsset)
}
func (r *fakeResolver) Download(context.Context, githubrelease.Resolved, io.Writer) error {
	return errors.New("fake downloader should not be called")
}
func resolved(recipe githubrelease.Recipe, tag string, changedRepo, changedAsset bool) (githubrelease.Resolved, error) {
	fingerprint, err := recipe.Fingerprint()
	if err != nil {
		return githubrelease.Resolved{}, err
	}
	asset, err := recipe.AssetName(tag)
	if err != nil {
		return githubrelease.Resolved{}, err
	}
	id := int64(1)
	if changedRepo {
		id++
	}
	assetID := int64(1)
	if changedAsset {
		assetID++
	}
	digest := strings.Repeat("a", 64)
	verification := "github-digest"
	if recipe.SHA256 != "" {
		digest = recipe.SHA256
		verification = "manifest-sha256"
	}
	if recipe.Checksums != "" {
		verification += "+publisher-checksums"
	}
	return githubrelease.Resolved{Repo: recipe.Repo, Tag: tag, Asset: asset, Bins: recipe.Bins, RepositoryID: id, ReleaseID: 1, AssetID: assetID, Size: 42, SHA256: digest, RecipeFingerprint: fingerprint, Verification: verification}, nil
}
func fixture(t *testing.T) (Engine, *fakeStore, *fakeResolver) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := &fakeStore{}
	resolver := &fakeResolver{latest: "v1.0.0"}
	return Engine{Companion: filepath.Join(dir, "Brewfile.frmnt"), LockDir: filepath.Join(dir, "state"), Store: store, Resolver: resolver, LauncherSource: "fixture", BeforeActivate: func(context.Context, []githubrelease.Resolved) error { return nil }}, store, resolver
}
func recipe(repo, bin string) githubrelease.Recipe {
	return githubrelease.Recipe{Repo: repo, Version: "latest", Asset: bin + "-{tag}.tar.gz", Bins: map[string]string{bin: bin}}
}
func install(t *testing.T, e Engine, r githubrelease.Recipe) Result {
	t.Helper()
	result, err := e.Run(context.Background(), Request{Kind: "install", Recipe: &r})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestPreviewAndStatusDoNotWrite(t *testing.T) {
	e, s, r := fixture(t)
	ctx := context.Background()
	tool := recipe("test/tool", "tool")
	got, err := e.Preview(ctx, Request{Kind: "install", Recipe: &tool})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Actions) != 1 || got.Actions[0].Kind != "install" || !got.ManifestChanged || !got.LockChanged {
		t.Fatalf("%+v", got)
	}
	if s.activations != 0 || len(s.staged) != 0 || r.calls != 1 {
		t.Fatal("preview mutated store")
	}
	for _, path := range []string{e.Companion, releasemanifest.LockPath(e.Companion), e.LockDir} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("dry-run created %s", path)
		}
	}
	doc, err := (releasemanifest.Document{}).Add(tool)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(e.Companion, doc, 0600); err != nil {
		t.Fatal(err)
	}
	got, err = e.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Actions) != 1 || got.Actions[0].Kind != "unresolved" || r.calls != 1 {
		t.Fatalf("%+v resolver=%d", got, r.calls)
	}
	r.fail = true
	got, err = e.Preview(ctx, Request{Kind: "plan"})
	if err != nil || got.Actions[0].Kind != "unresolved" {
		t.Fatalf("offline plan=%+v %v", got, err)
	}
}

func TestInstallApplyUpgradeAndPins(t *testing.T) {
	e, s, r := fixture(t)
	ctx := context.Background()
	tool := recipe("test/tool", "tool")
	got := install(t, e, tool)
	if len(got.Active) != 1 || got.Active[0].Tag != "v1.0.0" || r.calls != 1 || s.activations != 1 {
		t.Fatalf("%+v", got)
	}
	first, err := os.ReadFile(e.Companion)
	if err != nil {
		t.Fatal(err)
	}
	lockFirst, err := os.ReadFile(releasemanifest.LockPath(e.Companion))
	if err != nil {
		t.Fatal(err)
	}
	r.latest = "v2.0.0"
	got, err = e.Run(ctx, Request{Kind: "apply"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Actions) != 0 || r.calls != 1 || s.activations != 1 {
		t.Fatalf("apply unlocked floating release: %+v", got)
	}
	lockNow, err := os.ReadFile(releasemanifest.LockPath(e.Companion))
	if err != nil || !bytes.Equal(lockFirst, lockNow) {
		t.Fatal("lock changed on no-op apply")
	}
	got, err = e.Run(ctx, Request{Kind: "upgrade", Repo: tool.Repo})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Actions) != 1 || got.Actions[0].Kind != "upgrade" || got.Active[0].Tag != "v2.0.0" || r.calls != 2 {
		t.Fatalf("%+v", got)
	}
	current, err := os.ReadFile(e.Companion)
	if err != nil || !bytes.Equal(first, current) {
		t.Fatal("upgrade changed recipe bytes")
	}
	pin := recipe("test/pinned", "pinned")
	pin.Version = "v1.0.0"
	install(t, e, pin)
	calls := r.calls
	got, err = e.Run(ctx, Request{Kind: "upgrade", Repo: pin.Repo})
	if err != nil || len(got.Actions) != 0 || r.calls != calls {
		t.Fatalf("pinned upgrade=%+v %v calls=%d", got, err, r.calls)
	}
}

func TestTargetedUninstallDoesNotReconcileOtherDrift(t *testing.T) {
	e, s, _ := fixture(t)
	ctx := context.Background()
	one := recipe("one/tool", "one")
	two := recipe("two/tool", "two")
	install(t, e, one)
	install(t, e, two)
	doc, err := releasemanifest.Load(e.Companion)
	if err != nil {
		t.Fatal(err)
	}
	after, err := doc.Remove(one.Repo)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(e.Companion, after, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := e.Run(ctx, Request{Kind: "uninstall", Repo: two.Repo})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.active) != 1 || s.active[0].Repo != one.Repo || len(got.Actions) != 1 {
		t.Fatalf("targeted uninstall affected unrelated drift: %+v", got)
	}
	got, err = e.Run(ctx, Request{Kind: "apply"})
	if err != nil || len(got.Active) != 0 || len(got.Actions) != 1 || got.Actions[0].Kind != "remove" {
		t.Fatalf("apply=%+v %v", got, err)
	}
}

func TestReplacedIdentityAndDowngradeRejected(t *testing.T) {
	e, s, r := fixture(t)
	ctx := context.Background()
	tool := recipe("test/tool", "tool")
	install(t, e, tool)
	r.changedRepo = true
	r.latest = "v2.0.0"
	if _, err := e.Run(ctx, Request{Kind: "upgrade", Repo: tool.Repo}); err == nil {
		t.Fatal("repo replacement accepted")
	}
	r.changedRepo = false
	r.latest = "v1.0.0"
	r.changedAsset = true
	if _, err := e.Run(ctx, Request{Kind: "upgrade", Repo: tool.Repo}); err == nil {
		t.Fatal("same tag replacement accepted")
	}
	r.changedAsset = false
	r.latest = "v0.9.9"
	if _, err := e.Run(ctx, Request{Kind: "upgrade", Repo: tool.Repo}); err == nil {
		t.Fatal("latest downgrade accepted")
	}
	if s.activations != 1 || len(s.staged) != 1 {
		t.Fatal("unsafe mutation occurred")
	}
}

func TestStageAndHealthCheckFailureLeaveOriginalState(t *testing.T) {
	e, s, _ := fixture(t)
	ctx := context.Background()
	tool := recipe("test/tool", "tool")
	s.stageErr = errors.New("download failed")
	if _, err := e.Run(ctx, Request{Kind: "install", Recipe: &tool}); err == nil {
		t.Fatal("stage failure ignored")
	}
	s.stageErr = nil
	e.BeforeActivate = func(context.Context, []githubrelease.Resolved) error { return errors.New("invalid candidate") }
	if _, err := e.Run(ctx, Request{Kind: "install", Recipe: &tool}); err == nil {
		t.Fatal("health check failure ignored")
	}
	if s.activations != 0 {
		t.Fatal("failed package activated")
	}
	for _, path := range []string{e.Companion, releasemanifest.LockPath(e.Companion), e.journalPath()} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("failed staging created %s: %v", path, err)
		}
	}
}

func TestPendingActivationRecoveryAndPreview(t *testing.T) {
	e, s, r := fixture(t)
	ctx := context.Background()
	tool := recipe("test/tool", "tool")
	s.failAfter = true
	got, err := e.Run(ctx, Request{Kind: "install", Recipe: &tool})
	if err == nil || !got.Pending || len(s.active) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := os.Stat(e.Companion); !os.IsNotExist(err) {
		t.Fatalf("failed activation created manifest: %v", err)
	}
	got, err = e.Status(ctx)
	if err != nil || !got.Pending || got.Actions[0].Kind != "blocked" || s.activations != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	if err := e.WithTransactionLock(ctx, func() error { t.Fatal("collection reached pending state"); return nil }); err == nil {
		t.Fatal("pending transaction did not block collection")
	}
	if err := e.PurgeSelfTransaction(ctx, true, nil, func() error { t.Fatal("purge reached pending state"); return nil }); err == nil {
		t.Fatal("pending transaction did not block PurgeSelfTransaction")
	}
	if err := e.PurgeSelfTransaction(ctx, false, nil, func() error { t.Fatal("purge reached pending state"); return nil }); err == nil {
		t.Fatal("pending transaction did not block PurgeSelfTransaction without deactivate")
	}
	s.failAfter = false
	got, err = e.Run(ctx, Request{Kind: "apply"})
	if err != nil || !got.Recovered || got.Pending || len(got.Active) != 1 || r.calls != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err = os.Stat(e.journalPath()); !os.IsNotExist(err) {
		t.Fatalf("journal remains: %v", err)
	}
	if _, err = releasemanifest.Load(e.Companion); err != nil {
		t.Fatal(err)
	}
}

func TestWithTransactionLockSerializesCollection(t *testing.T) {
	e, _, _ := fixture(t)
	ctx := context.Background()
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- e.WithTransactionLock(ctx, func() error { close(entered); <-release; return nil }) }()
	<-entered
	bounded, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := e.WithTransactionLock(bounded, func() error { t.Fatal("collection bypassed transaction lock"); return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock contention: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := e.WithTransactionLock(ctx, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestPrecommitConflictCanAbortTransaction(t *testing.T) {
	e, s, _ := fixture(t)
	ctx := context.Background()
	tool := recipe("test/tool", "tool")
	s.failBefore = true
	got, err := e.Run(ctx, Request{Kind: "install", Recipe: &tool})
	if err == nil || got.Pending || len(s.active) != 0 {
		t.Fatalf("failed preparation not aborted: %+v %v", got, err)
	}
	if _, err = os.Stat(e.journalPath()); !os.IsNotExist(err) {
		t.Fatalf("aborted journal remains: %v", err)
	}
	s.failBefore = false
	other := recipe("other/tool", "different")
	got = install(t, e, other)
	if len(got.Active) != 1 || got.Active[0].Repo != other.Repo {
		t.Fatalf("aborted operation replayed: %+v", got)
	}
}

func TestPendingRecoveryRefusesExternalManifestEdit(t *testing.T) {
	e, s, _ := fixture(t)
	ctx := context.Background()
	tool := recipe("test/tool", "tool")
	s.failAfter = true
	if _, err := e.Run(ctx, Request{Kind: "install", Recipe: &tool}); err == nil {
		t.Fatal("expected interruption")
	}
	s.failAfter = false
	external := []byte("# changed by user\n")
	if err := os.WriteFile(e.Companion, external, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := e.Run(ctx, Request{Kind: "apply"})
	if err == nil || !got.Pending {
		t.Fatalf("%+v %v", got, err)
	}
	data, err := os.ReadFile(e.Companion)
	if err != nil || !bytes.Equal(data, external) {
		t.Fatal("recovery overwrote external edit")
	}
}

func TestMissingPreviouslyActiveInputFailsConservatively(t *testing.T) {
	e, s, _ := fixture(t)
	ctx := context.Background()
	tool := recipe("test/tool", "tool")
	install(t, e, tool)
	if err := os.Remove(e.Companion); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Run(ctx, Request{Kind: "apply"}); err == nil {
		t.Fatal("missing companion treated as empty")
	}
	if len(s.active) != 1 {
		t.Fatal("active release removed")
	}
}

func TestExternalEditDuringResolveRefusesBeforeActivation(t *testing.T) {
	e, s, r := fixture(t)
	ctx := context.Background()
	tool := recipe("test/tool", "tool")
	external := []byte("# concurrent edit\n")
	r.beforeResolve = func() {
		if err := os.WriteFile(e.Companion, external, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.Run(ctx, Request{Kind: "install", Recipe: &tool}); err == nil {
		t.Fatal("concurrent edit overwritten")
	}
	if s.activations != 0 {
		t.Fatal("activation happened against stale input")
	}
	data, err := os.ReadFile(e.Companion)
	if err != nil || !bytes.Equal(data, external) {
		t.Fatal("external edit overwritten")
	}
}

func signedFixture(t *testing.T, recipe githubrelease.Recipe, tag string, sequence uint64) githubrelease.Resolved {
	t.Helper()
	seed := bytes.Repeat([]byte{7}, ed25519.SeedSize)
	private := ed25519.NewKeyFromSeed(seed)
	previous := githubrelease.OfficialPublicKeyHex
	githubrelease.OfficialPublicKeyHex = hex.EncodeToString(private.Public().(ed25519.PublicKey))
	t.Cleanup(func() { githubrelease.OfficialPublicKeyHex = previous })
	r, err := resolved(recipe, tag, false, false)
	if err != nil {
		t.Fatal(err)
	}
	r.AssetID = int64(sequence)
	r.ReleaseID = int64(sequence)
	r.Verification = "frmnt-signature"
	m := githubrelease.OfficialManifest{Schema: 1, Repo: r.Repo, RepositoryID: r.RepositoryID, ReleaseID: r.ReleaseID, AssetID: r.AssetID, Tag: r.Tag, Sequence: sequence, Platform: "darwin/arm64", MinimumOS: "14.0", Asset: r.Asset, Size: r.Size, SHA256: r.SHA256, LauncherProtocol: 1, StateSchemaMin: 1, StateSchemaMax: 1}
	r.OfficialManifest, err = json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	r.OfficialSignature = ed25519.Sign(private, r.OfficialManifest)
	if err := r.Matches(recipe); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSelfProtectionRollbackAndExplicitRemoval(t *testing.T) {
	e, s, _ := fixture(t)
	ctx := context.Background()
	latest := githubrelease.SelfRecipe("latest")
	second := signedFixture(t, latest, "v2.0.0", 2)
	if _, err := e.Run(ctx, Request{Kind: "install", Recipe: &latest, Resolved: &second}); err == nil {
		t.Fatal("generic self install accepted")
	}
	if _, err := e.Run(ctx, Request{Kind: "install", Recipe: &latest, Resolved: &second, AllowSelf: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.Companion, []byte("# removed manually\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := e.Run(ctx, Request{Kind: "apply"})
	if err != nil || len(got.Active) != 1 || got.Actions[0].Kind != "retained" {
		t.Fatalf("self not retained: %+v %v", got, err)
	}
	if _, err := e.Run(ctx, Request{Kind: "uninstall", Repo: selfRepo}); err == nil {
		t.Fatal("generic self removal accepted")
	}
	pin := githubrelease.SelfRecipe("v1.0.0")
	first := signedFixture(t, pin, "v1.0.0", 1)
	if _, err := e.Run(ctx, Request{Kind: "upgrade", Recipe: &pin, Resolved: &first, AllowSelf: true}); err == nil {
		t.Fatal("ordinary self downgrade accepted")
	}
	got, err = e.Run(ctx, Request{Kind: "upgrade", Recipe: &pin, Resolved: &first, AllowSelf: true, AllowSelfRollback: true})
	if err != nil || !s.selfRolledBack || !reflect.DeepEqual(got.Active, []githubrelease.Resolved{first}) {
		t.Fatalf("rollback=%+v %v", got, err)
	}
	doc, err := releasemanifest.Load(e.Companion)
	if err != nil || len(doc.Recipes) != 1 || doc.Recipes[0].Version != "v1.0.0" {
		t.Fatalf("rollback did not pin: %+v %v", doc, err)
	}
	got, err = e.Run(ctx, Request{Kind: "uninstall", Repo: selfRepo, AllowSelfRemoval: true})
	if err != nil || len(got.Active) != 0 || !s.selfDeactivated {
		t.Fatalf("uninstall=%+v %v", got, err)
	}
}
