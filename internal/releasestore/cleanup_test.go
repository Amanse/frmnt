package releasestore

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"frmnt/internal/githubrelease"
)

func cachedFixture(t *testing.T, s Store, contents string) ArchiveRecord {
	t.Helper()
	record := ArchiveRecord{SHA256: key([]byte(contents)), Size: int64(len(contents))}
	if err := os.WriteFile(filepath.Join(s.archiveDir(), record.SHA256), []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	return record
}

func TestArchiveCollectionProtectsStagedGenerationAndRemovesOrphan(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r, asset := fixtureRelease(t)
	stageFixture(t, s, r, asset)
	orphan := cachedFixture(t, s, "unreferenced archive")
	want := ArchiveCollection{
		Removed:  []ArchiveRecord{orphan},
		Retained: []ArchiveRecord{{SHA256: r.SHA256, Size: r.Size}},
	}
	preview, err := s.PreviewArchiveGC(ctx)
	if err != nil || !reflect.DeepEqual(preview, want) {
		t.Fatalf("preview = %+v, error = %v", preview, err)
	}
	if _, err := os.Stat(filepath.Join(s.archiveDir(), orphan.SHA256)); err != nil {
		t.Fatal("preview changed the cache:", err)
	}
	result, err := s.CollectArchives(ctx)
	if err != nil || !reflect.DeepEqual(result, want) {
		t.Fatalf("collection = %+v, error = %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(s.archiveDir(), orphan.SHA256)); !os.IsNotExist(err) {
		t.Fatal("orphan was retained:", err)
	}
	if _, err := s.Verify(r); err != nil {
		t.Fatal("staged generation was damaged:", err)
	}
	result, err = s.CollectArchives(ctx)
	if err != nil || len(result.Removed) != 0 || len(result.Retained) != 1 {
		t.Fatalf("repeat collection = %+v, error = %v", result, err)
	}
}

func TestArchiveCollectionRefusesCorruptionAndForeignEntries(t *testing.T) {
	for _, kind := range []string{"foreign", "digest", "symlink", "hardlink", "staging"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			s := newStore(t)
			if err := s.Init(); err != nil {
				t.Fatal(err)
			}
			orphan := cachedFixture(t, s, "unreferenced archive")
			badPath := filepath.Join(s.archiveDir(), key([]byte("different digest")))
			var err error
			switch kind {
			case "foreign":
				err = os.WriteFile(filepath.Join(s.archiveDir(), "foreign"), []byte("keep"), 0600)
			case "digest":
				err = os.WriteFile(badPath, []byte("BAD"), 0600)
			case "symlink":
				err = os.Symlink(filepath.Join(s.archiveDir(), orphan.SHA256), badPath)
			case "hardlink":
				err = os.Link(filepath.Join(s.archiveDir(), orphan.SHA256), badPath)
			case "staging":
				err = os.Mkdir(filepath.Join(s.stagingDir(), "foreign"), 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			if result, err := s.CollectArchives(ctx); err == nil || len(result.Removed) != 0 {
				t.Fatalf("collected despite corruption: %+v %v", result, err)
			}
			if _, err = os.Lstat(filepath.Join(s.archiveDir(), orphan.SHA256)); err != nil {
				t.Fatal("valid archive was removed before validation:", err)
			}
		})
	}
}

func TestSelfPurgeKeepsOtherPackagesAndSignedHighWater(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	asset, private := officialAssets(t)
	first := selfFixture(t, private, asset, 1)
	second := selfFixture(t, private, asset, 2)
	unactivated := selfFixture(t, private, asset, 3)
	other, otherAsset := fixtureRelease(t)
	stageFixture(t, s, other, otherAsset)
	for _, release := range []githubrelease.Resolved{first, second, unactivated} {
		stageFixture(t, s, release, asset)
	}
	source := sourceBinary(t)
	old := []githubrelease.Resolved{other, first}
	current := []githubrelease.Resolved{other, second}
	if err := s.Activate(ctx, nil, old, source); err != nil {
		t.Fatal(err)
	}
	if err := s.Activate(ctx, old, current, source); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PreviewSelfPurge(ctx, source); err == nil {
		t.Fatal("active self allowed purge")
	}
	projected, err := s.PreviewSelfPurgeProjected(ctx, source)
	if err != nil || projected.HighWater != 2 || len(projected.Removed) != 3 || projected.LauncherRemoved || len(projected.Archives.Removed) != 1 {
		t.Fatalf("projected purge preview = %+v, error = %v", projected, err)
	}
	// Symlink outside the store pointing to a self binary inside the store must be rejected.
	selfPathActive, err := s.Executable(second, "frmnt")
	if err != nil {
		t.Fatal(err)
	}
	externalLink := filepath.Join(t.TempDir(), "frmnt-link")
	if err := os.Symlink(selfPathActive, externalLink); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PreviewSelfPurgeProjected(ctx, externalLink); err == nil {
		t.Fatal("symlink into release store allowed projected purge")
	}
	if err := s.DeactivateSelf(ctx, current, []githubrelease.Resolved{other}, source); err != nil {
		t.Fatal(err)
	}
	selfPath, err := s.Executable(first, "frmnt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.PreviewSelfPurge(ctx, selfPath); err == nil {
		t.Fatal("running self-store executable allowed purge")
	}
	lease, err := s.reserve(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.PreviewSelfPurge(ctx, source); err == nil {
		t.Fatal("retained self lease allowed purge")
	}
	if err = s.removeLease(lease); err != nil {
		t.Fatal(err)
	}
	preview, err := s.PreviewSelfPurge(ctx, source)
	if err != nil || preview.HighWater != 2 || len(preview.Removed) != 3 || preview.LauncherRemoved || len(preview.Archives.Removed) != 1 {
		t.Fatalf("purge preview = %+v, error = %v", preview, err)
	}
	if _, err = s.Verify(first); err != nil {
		t.Fatal("preview removed a generation:", err)
	}
	result, err := s.PurgeSelf(ctx, source)
	if err != nil || !reflect.DeepEqual(preview, result) {
		t.Fatalf("purge result = %+v, error = %v", result, err)
	}
	for _, release := range []githubrelease.Resolved{first, second, unactivated} {
		if _, err = os.Lstat(s.generation(release)); !os.IsNotExist(err) {
			t.Fatal("self generation remains:", err)
		}
	}
	if err = s.verifyLauncher(); err != nil {
		t.Fatal("other package launcher was damaged:", err)
	}
	if packages, err := s.Active(ctx); err != nil || !reflect.DeepEqual(packages, []githubrelease.Resolved{other}) {
		t.Fatalf("other package was modified: %+v %v", packages, err)
	}
	if _, err = os.Stat(filepath.Join(s.archiveDir(), other.SHA256)); err != nil {
		t.Fatal("other package archive was removed:", err)
	}
	if history, err := s.SelfVersions(ctx); err != nil || len(history) != 0 {
		t.Fatalf("deleted recovery appears in rollback: %+v %v", history, err)
	}
	stageFixture(t, s, first, asset)
	if err = s.Activate(ctx, []githubrelease.Resolved{other}, old, source); err == nil {
		t.Fatal("purge reset the signed replay high-water")
	}
	stageFixture(t, s, unactivated, asset)
	if err = s.Activate(ctx, []githubrelease.Resolved{other}, []githubrelease.Resolved{other, unactivated}, source); err != nil {
		t.Fatal("new self version failed to activate:", err)
	}
}

func TestSelfPurgeResumesPartialQuarantine(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	asset, private := officialAssets(t)
	r := selfFixture(t, private, asset, 1)
	stageFixture(t, s, r, asset)
	source := sourceBinary(t)
	if err := s.Activate(ctx, nil, []githubrelease.Resolved{r}, source); err != nil {
		t.Fatal(err)
	}
	if err := s.DeactivateSelf(ctx, []githubrelease.Resolved{r}, nil, source); err != nil {
		t.Fatal(err)
	}
	receipt, err := s.Verify(r)
	if err != nil {
		t.Fatal(err)
	}
	record, err := s.purgeRecord(s.generation(r), &receipt, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate interruption after persisting the purge identity, retiring
	// recovery, renaming the generation and removing a single member.
	if err = s.writeSelfWatermark(&r); err != nil {
		t.Fatal(err)
	}
	if err = publishMetadata(s.purgeJournal(record), record, false); err != nil {
		t.Fatal(err)
	}
	if err = s.removeRetirement(r); err != nil {
		t.Fatal(err)
	}
	if err = renameNoReplace(record.Source, s.purgeQuarantine(record)); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(s.purgeQuarantine(record), "receipt.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stage(ctx, r, func(_ context.Context, _ githubrelease.Resolved, _ io.Writer) error {
		t.Fatal("pending self purge allowed a replacement download")
		return nil
	}); err == nil || !strings.Contains(err.Error(), "self purge is pending") {
		t.Fatalf("pending self purge allowed reinstallation: %v", err)
	}
	if err := s.Activate(ctx, nil, []githubrelease.Resolved{r}, source); err == nil || !strings.Contains(err.Error(), "self purge is pending") {
		t.Fatalf("pending self purge allowed activation: %v", err)
	}
	result, err := s.PurgeSelf(ctx, source)
	if err != nil || result.HighWater != 1 || len(result.Removed) != 1 || !result.LauncherRemoved || len(result.Archives.Removed) != 1 {
		t.Fatalf("resumed purge = %+v, error = %v", result, err)
	}
	if _, err = os.Stat(s.purgeJournal(record)); !os.IsNotExist(err) {
		t.Fatal("journal remains:", err)
	}
	if _, err = os.Stat(s.purgeQuarantine(record)); !os.IsNotExist(err) {
		t.Fatal("quarantine remains:", err)
	}
	if _, err = os.Stat(s.launcherDir()); !os.IsNotExist(err) {
		t.Fatal("unused launcher remains:", err)
	}
	result, err = s.PurgeSelf(ctx, source)
	if err != nil || result.HighWater != 1 || len(result.Removed) != 0 || result.LauncherRemoved || len(result.Archives.Removed) != 0 {
		t.Fatalf("repeat purge = %+v, error = %v", result, err)
	}
}

func TestArchiveCollectionToleratesInterruptedPrivateStagingWriters(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	orphan := cachedFixture(t, s, "orphan despite interrupted writers")
	generation := filepath.Join(s.stagingDir(), "generation-12")
	launcher := filepath.Join(s.stagingDir(), "launcher-12")
	for _, dir := range []string{generation, launcher, filepath.Join(generation, "payload")} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	abandoned := []string{
		filepath.Join(generation, "receipt.json"),
		filepath.Join(launcher, ".metadata-11"),
		filepath.Join(s.stagingDir(), "download-12"),
		filepath.Join(s.stagingDir(), ".metadata-12"),
		filepath.Join(s.retiredDir(), ".metadata-12"),
		filepath.Join(s.leasesDir(), ".metadata-12"),
	}
	for _, path := range abandoned {
		if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	result, err := s.CollectArchives(ctx)
	if err != nil || !reflect.DeepEqual(result.Removed, []ArchiveRecord{orphan}) {
		t.Fatalf("collection blocked by an interrupted staging writer: %+v %v", result, err)
	}
	for _, path := range abandoned {
		if _, err = os.Lstat(path); err != nil {
			t.Fatal("unpublished staging bytes were deleted:", path, err)
		}
	}
}

func TestOrdinaryCollectionResumesPartialQuarantine(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	other, asset := fixtureRelease(t)
	r := other
	r.Repo = "example/retired"
	r.RepositoryID, r.ReleaseID, r.AssetID = 11, 12, 13
	r.Bins = map[string]string{"retired": "tool"}
	stageFixture(t, s, r, asset)
	stageFixture(t, s, other, asset)
	if err := s.Activate(ctx, nil, []githubrelease.Resolved{other}, sourceBinary(t)); err != nil {
		t.Fatal(err)
	}
	if err := s.RetireTemporary(ctx, r); err != nil {
		t.Fatal(err)
	}
	receipt, err := s.Verify(r)
	if err != nil {
		t.Fatal(err)
	}
	record, err := s.removalRecord(s.generation(r), &receipt, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = publishMetadata(s.purgeJournal(record), record, false); err != nil {
		t.Fatal(err)
	}
	if err = s.removeRetirement(r); err != nil {
		t.Fatal(err)
	}
	if err = renameNoReplace(record.Source, s.purgeQuarantine(record)); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(s.purgeQuarantine(record), "receipt.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stage(ctx, r, func(_ context.Context, _ githubrelease.Resolved, _ io.Writer) error {
		t.Fatal("pending collection allowed a replacement download")
		return nil
	}); err == nil || !strings.Contains(err.Error(), "collection is pending") {
		t.Fatalf("pending collection allowed staging: %v", err)
	}
	if code, err := RunLauncher(ctx, s.Root, "tool", []string{"-test.run=^$"}, nil, io.Discard, io.Discard); err != nil || code != 0 {
		t.Fatalf("unrelated active launcher blocked during recovery: %d %v", code, err)
	}
	if preview, err := s.PreviewArchiveGC(ctx); err != nil || len(preview.Retained) != 1 {
		t.Fatalf("archive state during pending collection: %+v %v", preview, err)
	}
	if preview, err := s.PreviewCollect(ctx); err != nil || !reflect.DeepEqual(preview.Removed, []githubrelease.Resolved{r}) {
		t.Fatalf("ordinary recovery preview missing generation: %+v %v", preview, err)
	}
	result, err := s.Collect(ctx)
	if err != nil || !reflect.DeepEqual(result.Removed, []githubrelease.Resolved{r}) {
		t.Fatalf("ordinary recovery failed: %+v %v", result, err)
	}
	for _, path := range []string{s.purgeJournal(record), s.purgeQuarantine(record)} {
		if _, err = os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("ordinary quarantine remained: %s %v", path, err)
		}
	}
	stageFixture(t, s, r, asset)
}

func TestLegacyPartialRetirementWithReceiptCanBeRecovered(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	r, asset := fixtureRelease(t)
	stageFixture(t, s, r, asset)
	if err := s.RetireTemporary(ctx, r); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(s.stagingDir(), "retired-"+generationKey(r))
	if err := renameNoReplace(s.generation(r), legacy); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(legacy, "payload", "tool")); err != nil {
		t.Fatal(err)
	}
	result, err := s.Collect(ctx)
	if err != nil || !reflect.DeepEqual(result.Removed, []githubrelease.Resolved{r}) {
		t.Fatalf("legacy collection failed: %+v %v", result, err)
	}
	if _, err := os.Lstat(legacy); !os.IsNotExist(err) {
		t.Fatalf("verified legacy quarantine remained: %v", err)
	}
}
