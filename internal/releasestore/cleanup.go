package releasestore

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"

	"frmnt/internal/githubrelease"
	"frmnt/internal/releasestore/archive"
)

// ArchiveRecord describes a content-addressed, verified release archive.
type ArchiveRecord struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type ArchiveCollection struct {
	Removed  []ArchiveRecord `json:"removed"`
	Retained []ArchiveRecord `json:"retained"`
}

type SelfPurgeResult struct {
	Removed               []githubrelease.Resolved `json:"removed"`
	Archives              ArchiveCollection        `json:"archives"`
	LauncherRemoved       bool                     `json:"launcher_removed"`
	LauncherCopiesRemoved int                      `json:"launcher_copies_removed"`
	HighWater             uint64                   `json:"high_water"`
}

func emptyArchiveCollection() ArchiveCollection {
	return ArchiveCollection{Removed: []ArchiveRecord{}, Retained: []ArchiveRecord{}}
}

func emptySelfPurge() SelfPurgeResult {
	return SelfPurgeResult{Removed: []githubrelease.Resolved{}, Archives: emptyArchiveCollection()}
}

func validDigest(name string) bool {
	b, err := hex.DecodeString(name)
	return err == nil && len(b) == 32 && hex.EncodeToString(b) == name
}

func (s Store) archiveDir() string    { return filepath.Join(s.Root, "archives", "sha256") }
func (s Store) stagingDir() string    { return filepath.Join(s.Root, "staging") }
func (s Store) highWaterPath() string { return filepath.Join(s.Root, "global", "self-high-water.json") }

// selfWatermark preserves the signed identity of the highest previously
// activated release after explicit purge. It protects against replay without
// treating the deleted payload as an available rollback or cache reference.
func (s Store) selfWatermark() (*githubrelease.Resolved, error) {
	var r githubrelease.Resolved
	if err := readMetadata(s.highWaterPath(), &r); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if !r.IsSelf() || r.Validate() != nil {
		return nil, errors.New("invalid official self high-water proof")
	}
	return &r, nil
}

func (s Store) writeSelfWatermark(next *githubrelease.Resolved) error {
	if next == nil {
		return nil
	}
	if !next.IsSelf() || next.Validate() != nil {
		return errors.New("invalid official self high-water proof")
	}
	current, err := s.selfWatermark()
	if err != nil {
		return err
	}
	if current != nil {
		if current.SelfSequence() > next.SelfSequence() {
			return nil
		}
		if current.SelfSequence() == next.SelfSequence() {
			if !sameSelfAsset(*current, *next) {
				return errors.New("conflicting signed self high-water proof")
			}
			return nil
		}
	}
	return publishMetadata(s.highWaterPath(), next, current != nil)
}

// generationReceipt validates a complete generation, including an unpublished
// directory left in staging. Its receipt is local ownership metadata, not a
// substitute for a Resolved identity's signed self proof.
func generationReceipt(dir string) (Receipt, error) {
	var receipt Receipt
	if err := checkOwnedDirectory(dir); err != nil {
		return receipt, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return receipt, err
	}
	if len(entries) != 2 || entries[0].Name() != "payload" || entries[1].Name() != "receipt.json" {
		return receipt, errors.New("release generation contains unexpected entries")
	}
	if err = readMetadata(filepath.Join(dir, "receipt.json"), &receipt); err != nil {
		return receipt, err
	}
	if receipt.Schema != 1 || receipt.Release.Validate() != nil {
		return receipt, errors.New("invalid generation receipt")
	}
	payload := filepath.Join(dir, "payload")
	files, dirs, err := scanPayload(payload)
	if err != nil {
		return receipt, err
	}
	if !reflect.DeepEqual(files, receipt.Files) || !reflect.DeepEqual(dirs, receipt.Dirs) {
		return receipt, errors.New("release payload differs from receipt")
	}
	return receipt, archive.VerifyExports(payload, receipt.Release.Bins)
}

func (s Store) allGenerations(ctx context.Context) (map[string]Receipt, error) {
	out := map[string]Receipt{}
	root := filepath.Join(s.Root, "global", "packages")
	packages, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	for _, p := range packages {
		dir := filepath.Join(root, p.Name())
		if !validDigest(p.Name()) {
			return nil, fmt.Errorf("unrecognized release package entry %q", p.Name())
		}
		if err = checkOwnedDirectory(dir); err != nil {
			return nil, err
		}
		versions, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, entry := range versions {
			if err = ctx.Err(); err != nil {
				return nil, err
			}
			path := filepath.Join(dir, entry.Name())
			r, err := generationReceipt(path)
			if err != nil {
				return nil, fmt.Errorf("verify generation %s: %w", path, err)
			}
			if s.generation(r.Release) != path {
				return nil, errors.New("generation directory disagrees with its receipt")
			}
			out[path] = r
		}
	}
	return out, nil
}

func verifyLauncherDirectory(dir string) (launcherReceipt, error) {
	var receipt launcherReceipt
	if err := checkOwnedDirectory(dir); err != nil {
		return receipt, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return receipt, err
	}
	if len(entries) != 2 || entries[0].Name() != "frmnt-launcher" || entries[1].Name() != "receipt.json" {
		return receipt, errors.New("launcher directory contains unexpected entries")
	}
	if err = readMetadata(filepath.Join(dir, "receipt.json"), &receipt); err != nil {
		return receipt, err
	}
	actual, err := hashFile(filepath.Join(dir, "frmnt-launcher"), githubrelease.MaxAssetBytes)
	if err != nil || receipt.Schema != activationSchema || receipt.File != actual || actual.Mode&0100 == 0 {
		return receipt, errors.Join(errors.New("launcher differs from verified receipt"), err)
	}
	return receipt, archive.VerifyExports(dir, map[string]string{"frmnt-launcher": "frmnt-launcher"})
}

func temporaryName(name, prefix string) bool {
	suffix, ok := strings.CutPrefix(name, prefix)
	return ok && suffix != "" && strings.Trim(suffix, "0123456789") == ""
}

// An interrupted writer can leave a private temporary file. These files were
// never published and cannot be archive or activation references.
func checkAbandonedFile(path string, limit int64) error {
	_, err := hashFile(path, limit)
	return err
}

// A recognized staging directory without a receipt is not a published
// generation. Retain its bytes without granting it ownership of cache blobs.
func checkAbandonedDirectory(dir string, launcher, partialReceipt bool) error {
	if err := checkOwnedDirectory(dir); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		switch {
		case entry.Name() == "payload" && !launcher:
			if _, _, err = scanPayload(path); err != nil {
				return err
			}
		case entry.Name() == "frmnt-launcher" && launcher:
			if err = checkAbandonedFile(path, githubrelease.MaxAssetBytes); err != nil {
				return err
			}
		case entry.Name() == "receipt.json" && partialReceipt:
			if err = checkAbandonedFile(path, maxReceiptBytes); err != nil {
				return err
			}
		case temporaryName(entry.Name(), ".metadata-") && launcher:
			if err = checkAbandonedFile(path, maxReceiptBytes); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unrecognized abandoned staging entry %q", path)
		}
	}
	return nil
}

// Recognize verified staging entries and known interrupted writers. Never
// delete abandoned bytes or accept malformed, foreign or linked entries as
// ownership metadata.
func (s Store) stagingInventory(ctx context.Context, ignored map[string]bool) (map[string]Receipt, map[string]launcherReceipt, error) {
	generations := map[string]Receipt{}
	launchers := map[string]launcherReceipt{}
	entries, err := os.ReadDir(s.stagingDir())
	if err != nil {
		return nil, nil, err
	}
	for _, e := range entries {
		if err = ctx.Err(); err != nil {
			return nil, nil, err
		}
		name := e.Name()
		if ignored[name] {
			continue
		}
		path := filepath.Join(s.stagingDir(), name)
		if temporaryName(name, "download-") || temporaryName(name, ".metadata-") {
			limit := int64(maxReceiptBytes)
			if temporaryName(name, "download-") {
				limit = githubrelease.MaxAssetBytes
			}
			if err = checkAbandonedFile(path, limit); err != nil {
				return nil, nil, err
			}
			continue
		}
		launcher := temporaryName(name, "launcher-")
		retired := strings.HasPrefix(name, "retired-") && validDigest(strings.TrimPrefix(name, "retired-"))
		generation := temporaryName(name, "generation-")
		if !launcher && !retired && !generation {
			return nil, nil, fmt.Errorf("unrecognized release staging entry %q", name)
		}
		if err = checkOwnedDirectory(path); err != nil {
			return nil, nil, err
		}
		if _, err = os.Lstat(filepath.Join(path, "receipt.json")); os.IsNotExist(err) {
			if err = checkAbandonedDirectory(path, launcher, false); err != nil {
				return nil, nil, err
			}
			continue
		} else if err != nil {
			return nil, nil, err
		}
		if generation {
			// Generation receipts are written directly before publication. A
			// crash during that write can leave incomplete JSON in staging.
			raw, err := readBounded(filepath.Join(path, "receipt.json"), maxReceiptBytes)
			if err != nil {
				return nil, nil, err
			}
			if !json.Valid(raw) {
				if err = checkAbandonedDirectory(path, false, true); err != nil {
					return nil, nil, err
				}
				continue
			}
		}
		if launcher {
			r, err := verifyLauncherDirectory(path)
			if err != nil {
				return nil, nil, err
			}
			launchers[path] = r
			continue
		}
		r, err := generationReceipt(path)
		if retired && err != nil {
			// Older ordinary GC moved directories before deleting them but
			// persisted no deletion receipt. If its receipt remains, verify
			// each surviving member and reserve its archive, without removing
			// the old quarantine. New ordinary GC uses a durable journal.
			if err = readMetadata(filepath.Join(path, "receipt.json"), &r); err == nil && r.Schema == 1 && r.Release.Validate() == nil && !r.Release.IsSelf() {
				_, err = verifyPurgeRemainder(path, purgeRecord{Generation: &r})
			} else {
				err = errors.New("invalid legacy retirement quarantine receipt")
			}
		}
		if err != nil {
			return nil, nil, fmt.Errorf("verify staged generation %s: %w", path, err)
		}
		if retired && (r.Release.IsSelf() || name != "retired-"+generationKey(r.Release)) {
			return nil, nil, errors.New("retired quarantine disagrees with receipt")
		}
		generations[path] = r
	}
	return generations, launchers, nil
}

type cleanupInventory struct {
	index       activationIndex
	leases      []Lease
	generations map[string]Receipt
	launchers   map[string]launcherReceipt
	retirements map[string]githubrelease.Resolved
	archives    []ArchiveRecord
}

func (s Store) inspectCleanup(ctx context.Context, ignored map[string]bool) (cleanupInventory, error) {
	var v cleanupInventory
	index, _, err := s.loadIndex()
	if err != nil {
		return v, err
	}
	journal, err := s.loadJournal()
	if err != nil {
		return v, err
	}
	if journal != nil {
		return v, errors.New("activation pending; finish reconciliation before cleanup")
	}
	if err = s.verifyIndex(index); err != nil {
		return v, err
	}
	if err = s.preflightLinks(indexExports(index)); err != nil {
		return v, err
	}
	for name := range indexExports(index) {
		owned, err := s.linkOwned(name)
		if err != nil || !owned {
			return v, errors.Join(errors.New("active export is missing"), err)
		}
	}
	v.index = index
	v.leases, err = s.listLeases()
	if err != nil {
		return v, err
	}
	for _, l := range v.leases {
		if _, err = s.Verify(l.Release); err != nil {
			return v, fmt.Errorf("leased generation is not verified: %w", err)
		}
	}
	v.generations, err = s.allGenerations(ctx)
	if err != nil {
		return v, err
	}
	collections, collectionEntries, err := s.pendingCollections()
	if err != nil {
		return v, err
	}
	if ignored == nil {
		ignored = map[string]bool{}
	}
	for name := range collectionEntries {
		ignored[name] = true
	}
	for _, record := range collections {
		if _, _, err = s.checkPurgeTarget(record); err != nil {
			return v, err
		}
		v.generations[record.Source] = *record.Generation
	}
	staged, launchers, err := s.stagingInventory(ctx, ignored)
	if err != nil {
		return v, err
	}
	for path, r := range staged {
		v.generations[path] = r
	}
	v.launchers = launchers
	if _, err = os.Lstat(s.launcherDir()); err == nil {
		r, err := verifyLauncherDirectory(s.launcherDir())
		if err != nil {
			return v, err
		}
		v.launchers[s.launcherDir()] = r
	} else if !os.IsNotExist(err) {
		return v, err
	}
	v.retirements = map[string]githubrelease.Resolved{}
	entries, err := os.ReadDir(s.retiredDir())
	if err != nil {
		return v, err
	}
	for _, e := range entries {
		path := filepath.Join(s.retiredDir(), e.Name())
		if temporaryName(e.Name(), ".metadata-") {
			if err = checkAbandonedFile(path, maxReceiptBytes); err != nil {
				return v, err
			}
			continue
		}
		var r githubrelease.Resolved
		if err = readMetadata(path, &r); err != nil {
			return v, err
		}
		if r.Validate() != nil || e.Name() != generationKey(r)+".json" {
			return v, errors.New("invalid retirement record")
		}
		if r.IsSelf() {
			if _, ok := v.generations[s.generation(r)]; !ok && !ignored[purgeName(s.generation(r))+".json"] {
				return v, errors.New("self retirement does not have a verified recovery generation")
			}
		}
		v.retirements[e.Name()] = r
	}
	// Every cache entry must be a verified content-addressed regular file,
	// including files outside the selected deletion set.
	entries, err = os.ReadDir(s.archiveDir())
	if err != nil {
		return v, err
	}
	for _, e := range entries {
		if err = ctx.Err(); err != nil {
			return v, err
		}
		name := e.Name()
		if !validDigest(name) {
			return v, fmt.Errorf("unrecognized archive cache entry %q", name)
		}
		file, err := hashFile(filepath.Join(s.archiveDir(), name), githubrelease.MaxAssetBytes)
		if err != nil || file.SHA256 != name || file.Size <= 0 {
			return v, errors.Join(fmt.Errorf("unverified archive cache entry %q", name), err)
		}
		v.archives = append(v.archives, ArchiveRecord{SHA256: name, Size: file.Size})
	}
	// A valid digest also binds its size to every referring receipt/lease.
	sizes := map[string]int64{}
	for _, record := range v.archives {
		sizes[record.SHA256] = record.Size
	}
	verifySize := func(r githubrelease.Resolved) error {
		if size, ok := sizes[r.SHA256]; ok && size != r.Size {
			return errors.New("cached asset size disagrees with release identity")
		}
		return nil
	}
	for _, r := range v.generations {
		if err = verifySize(r.Release); err != nil {
			return v, err
		}
	}
	for _, l := range v.leases {
		if err = verifySize(l.Release); err != nil {
			return v, err
		}
	}
	if _, err = s.selfWatermark(); err != nil {
		return v, err
	}
	return v, nil
}

func (v cleanupInventory) archivePlan(excluding map[string]bool, selected map[string]bool, ignoreActiveSelf bool) ArchiveCollection {
	out := emptyArchiveCollection()
	protected := map[string]bool{}
	for path, r := range v.generations {
		if !excluding[path] {
			protected[r.Release.SHA256] = true
		}
	}
	for _, r := range v.index.Packages {
		if ignoreActiveSelf && r.IsSelf() {
			continue
		}
		protected[r.SHA256] = true
	}
	for _, l := range v.leases {
		protected[l.Release.SHA256] = true
	}
	for _, a := range v.archives {
		if selected != nil && !selected[a.SHA256] {
			continue
		}
		if protected[a.SHA256] {
			out.Retained = append(out.Retained, a)
		} else {
			out.Removed = append(out.Removed, a)
		}
	}
	return out
}

func (s Store) removeArchive(ctx context.Context, a ArchiveRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path := filepath.Join(s.archiveDir(), a.SHA256)
	if !validDigest(a.SHA256) {
		return errors.New("invalid archive identity")
	}
	file, err := hashFile(path, githubrelease.MaxAssetBytes)
	if err != nil || file.SHA256 != a.SHA256 || file.Size != a.Size {
		return errors.Join(errors.New("archive changed before collection"), err)
	}
	if err = os.Remove(path); err != nil {
		return err
	}
	return syncDir(s.archiveDir())
}

func (s Store) PreviewArchiveGC(ctx context.Context) (ArchiveCollection, error) {
	return s.archiveGC(ctx, true)
}
func (s Store) CollectArchives(ctx context.Context) (ArchiveCollection, error) {
	return s.archiveGC(ctx, false)
}

// Archive GC holds the store lock across discovery and removal. The caller
// also serializes it with release manifest transactions.
func (s Store) archiveGC(ctx context.Context, preview bool) (ArchiveCollection, error) {
	out := emptyArchiveCollection()
	ready, err := s.Inspect()
	if err != nil || !ready {
		return out, err
	}
	if preview {
		lock, err := s.readLock(ctx)
		if err != nil {
			return out, err
		}
		if lock != nil {
			defer lock.Close()
		}
	} else {
		lock, err := s.lockRecovery(ctx)
		if err != nil {
			return out, err
		}
		defer lock.Close()
	}
	if err := s.checkPendingSelfPurge(); err != nil {
		return out, err
	}
	v, err := s.inspectCleanup(ctx, nil)
	if err != nil {
		return out, err
	}
	plan := v.archivePlan(nil, nil, false)
	if preview {
		return plan, nil
	}
	out.Retained = plan.Retained
	for _, a := range plan.Removed {
		if err = s.removeArchive(ctx, a); err != nil {
			return out, err
		}
		out.Removed = append(out.Removed, a)
	}
	return out, nil
}

// A purge journal records the identity and exact content of a verified target
// before deactivating its recovery metadata. An interrupted recursive deletion
// is resumed only when every remaining entry belongs to the recorded directory.
type purgeRecord struct {
	Schema     int              `json:"schema"`
	Source     string           `json:"source"`
	Device     uint64           `json:"device"`
	Inode      uint64           `json:"inode"`
	Generation *Receipt         `json:"generation,omitempty"`
	Retirement bool             `json:"retirement,omitempty"`
	Launcher   *launcherReceipt `json:"launcher,omitempty"`
}

func purgeName(source string) string { return "self-purge-" + key([]byte(source)) }
func (r purgeRecord) name() string {
	if r.Retirement {
		return "collection-" + key([]byte(r.Source))
	}
	return purgeName(r.Source)
}
func (s Store) purgeJournal(r purgeRecord) string {
	return filepath.Join(s.stagingDir(), r.name()+".json")
}
func (s Store) purgeQuarantine(r purgeRecord) string {
	return filepath.Join(s.stagingDir(), r.name())
}

func (s Store) validatePurgeRecord(r purgeRecord) error {
	if r.Schema != 1 || r.Inode == 0 || filepath.Clean(r.Source) != r.Source || (r.Generation == nil) == (r.Launcher == nil) {
		return errors.New("invalid self purge journal")
	}
	if r.Retirement && r.Generation == nil {
		return errors.New("invalid retirement collection journal")
	}
	if r.Generation != nil {
		receipt := r.Generation
		if receipt.Schema != 1 || receipt.Release.IsSelf() == r.Retirement || receipt.Release.Validate() != nil {
			return errors.New("invalid self purge generation proof")
		}
		if r.Source != s.generation(receipt.Release) {
			name := filepath.Base(r.Source)
			if r.Retirement && !(filepath.Dir(r.Source) == s.stagingDir() && name == "retired-"+generationKey(receipt.Release)) {
				return errors.New("invalid retirement collection location")
			}
			if filepath.Dir(r.Source) != s.stagingDir() || !(name == "retired-"+generationKey(receipt.Release) || temporaryName(name, "generation-")) {
				return errors.New("invalid self purge generation location")
			}
		}
	} else {
		if r.Launcher.Schema != activationSchema || !validDigest(r.Launcher.File.SHA256) || r.Launcher.File.Size <= 0 || r.Launcher.File.Mode&0100 == 0 {
			return errors.New("invalid launcher purge proof")
		}
		if r.Source != s.launcherDir() && !(filepath.Dir(r.Source) == s.stagingDir() && temporaryName(filepath.Base(r.Source), "launcher-")) {
			return errors.New("invalid launcher purge location")
		}
	}
	return nil
}

func (s Store) purgeRecord(source string, g *Receipt, l *launcherReceipt) (purgeRecord, error) {
	return s.removalRecord(source, g, l, false)
}

func (s Store) removalRecord(source string, g *Receipt, l *launcherReceipt, retirement bool) (purgeRecord, error) {
	info, err := os.Lstat(source)
	if err != nil {
		return purgeRecord{}, err
	}
	if err = checkOwnedDirectory(source); err != nil {
		return purgeRecord{}, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return purgeRecord{}, errors.New("self purge requires directory identity")
	}
	r := purgeRecord{Schema: 1, Source: source, Device: uint64(stat.Dev), Inode: uint64(stat.Ino), Generation: g, Launcher: l, Retirement: retirement}
	return r, s.validatePurgeRecord(r)
}

func checkPurgeIdentity(path string, r purgeRecord) error {
	if err := checkOwnedDirectory(path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || uint64(stat.Dev) != r.Device || uint64(stat.Ino) != r.Inode {
		return errors.New("self purge directory identity changed")
	}
	return nil
}

func (s Store) pendingPurges() ([]purgeRecord, map[string]bool, error) {
	return s.pendingRemovals(false)
}

func (s Store) checkPendingSelfPurge() error {
	records, _, err := s.pendingPurges()
	if err != nil {
		return err
	}
	if len(records) > 0 {
		return errors.New("self purge is pending; resume frmnt self purge from an external executable")
	}
	return nil
}

func (s Store) pendingCollections() ([]purgeRecord, map[string]bool, error) {
	return s.pendingRemovals(true)
}

func (s Store) checkPendingRemoval() error {
	entries, err := os.ReadDir(s.stagingDir())
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "self-purge-") {
			return errors.New("self purge is pending; resume frmnt self purge from an external executable")
		}
		if strings.HasPrefix(entry.Name(), "collection-") {
			return errors.New("release collection is pending; resume frmnt gc --github")
		}
	}
	return nil
}

// Existing stable exports may resolve a new lease during recovery only if
// no verified removal record can delete that active generation or its
// launcher. This allows managed frmnt to resume an ordinary collection.
func (s Store) checkActiveRemovalTargets(index activationIndex) error {
	self, _, err := s.pendingPurges()
	if err != nil {
		return err
	}
	ordinary, _, err := s.pendingCollections()
	if err != nil {
		return err
	}
	for _, record := range append(self, ordinary...) {
		if record.Launcher != nil && record.Source == s.launcherDir() && len(index.Packages) > 0 {
			return errors.New("pending removal targets the active launcher")
		}
		for _, r := range index.Packages {
			if record.Generation != nil && generationKey(record.Generation.Release) == generationKey(r) {
				return errors.New("pending removal targets an active generation")
			}
		}
		if _, _, err = s.checkPurgeTarget(record); err != nil {
			return err
		}
	}
	return nil
}

func (s Store) pendingRemovals(retirement bool) ([]purgeRecord, map[string]bool, error) {
	entries, err := os.ReadDir(s.stagingDir())
	if err != nil {
		return nil, nil, err
	}
	out := []purgeRecord{}
	ignored := map[string]bool{}
	prefix := "self-purge-"
	if retirement {
		prefix = "collection-"
	}
	for _, e := range entries {
		name := e.Name()
		stem, ok := strings.CutSuffix(name, ".json")
		if !ok || !strings.HasPrefix(stem, prefix) {
			continue
		}
		var r purgeRecord
		if err = readMetadata(filepath.Join(s.stagingDir(), name), &r); err != nil {
			return nil, nil, err
		}
		if err = s.validatePurgeRecord(r); err != nil {
			return nil, nil, err
		}
		if r.Retirement != retirement || stem != r.name() {
			return nil, nil, errors.New("release removal journal disagrees with source")
		}
		out = append(out, r)
		ignored[name] = true
		ignored[stem] = true
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) && !ignored[e.Name()] {
			return nil, nil, errors.New("release removal quarantine has no verified journal")
		}
	}
	return out, ignored, nil
}

// checkPurgeTarget validates a whole source, or a directory whose verified
// entries may already have been partly removed by an interrupted purge.
func (s Store) checkPurgeTarget(r purgeRecord) (source, quarantine bool, err error) {
	_, err = os.Lstat(r.Source)
	if err == nil {
		source = true
	} else if !os.IsNotExist(err) {
		return false, false, err
	}
	q := s.purgeQuarantine(r)
	_, err = os.Lstat(q)
	if err == nil {
		quarantine = true
	} else if !os.IsNotExist(err) {
		return false, false, err
	}
	if source && quarantine {
		return false, false, errors.New("self purge source and quarantine both exist")
	}
	if source {
		if err = checkPurgeIdentity(r.Source, r); err != nil {
			return false, false, err
		}
		if r.Generation != nil {
			if r.Retirement && filepath.Dir(r.Source) == s.stagingDir() {
				if _, err = verifyPurgeRemainder(r.Source, r); err != nil {
					return false, false, err
				}
			} else {
				receipt, e := generationReceipt(r.Source)
				if e != nil || !reflect.DeepEqual(receipt, *r.Generation) {
					return false, false, errors.Join(errors.New("self purge source changed"), e)
				}
			}
		} else {
			receipt, e := verifyLauncherDirectory(r.Source)
			if e != nil || receipt != *r.Launcher {
				return false, false, errors.Join(errors.New("self purge launcher changed"), e)
			}
		}
	}
	if quarantine {
		if err = checkPurgeIdentity(q, r); err != nil {
			return false, false, err
		}
		if _, err = verifyPurgeRemainder(q, r); err != nil {
			return false, false, err
		}
	}
	return source, quarantine, nil
}

type purgeEntry struct {
	path string
	info os.FileInfo
}

func verifyPurgeRemainder(root string, r purgeRecord) ([]purgeEntry, error) {
	files := map[string]FileRecord{}
	dirs := map[string]bool{}
	if r.Generation != nil {
		dirs["payload"] = true
		for _, dir := range r.Generation.Dirs {
			dirs[filepath.Join("payload", filepath.FromSlash(dir))] = true
		}
		for name, file := range r.Generation.Files {
			files[filepath.Join("payload", filepath.FromSlash(name))] = file
		}
	} else {
		files["frmnt-launcher"] = r.Launcher.File
	}
	entries := []purgeEntry{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entries = append(entries, purgeEntry{path, info})
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if !dirs[rel] {
				return fmt.Errorf("unrecognized self purge directory %q", rel)
			}
			return checkOwnedDirectory(path)
		}
		if rel == "receipt.json" {
			if r.Generation != nil {
				var receipt Receipt
				if err = readMetadata(path, &receipt); err != nil {
					return err
				}
				if !reflect.DeepEqual(receipt, *r.Generation) {
					return errors.New("purge receipt changed")
				}
			} else {
				var receipt launcherReceipt
				if err = readMetadata(path, &receipt); err != nil {
					return err
				}
				if receipt != *r.Launcher {
					return errors.New("purge launcher receipt changed")
				}
			}
			return nil
		}
		file, ok := files[rel]
		if !ok {
			return fmt.Errorf("unrecognized self purge file %q", rel)
		}
		actual, err := hashFile(path, file.Size)
		if err != nil || actual != file {
			return errors.Join(errors.New("self purge remaining file changed"), err)
		}
		return nil
	})
	return entries, err
}

// Remove only the identities observed during full verification, in leaf-first
// order. A foreign entry added during cleanup makes directory removal fail.
func deletePurgeEntries(ctx context.Context, entries []purgeEntry) error {
	for i := len(entries) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry := entries[i]
		if err := checkDirectoryPath(filepath.Dir(entry.path)); err != nil {
			return err
		}
		current, err := os.Lstat(entry.path)
		if err != nil {
			return err
		}
		if !os.SameFile(entry.info, current) || current.Mode() != entry.info.Mode() || !privateOwned(current) {
			return errors.New("self purge entry identity changed")
		}
		if !current.IsDir() && (current.Size() != entry.info.Size() || !current.ModTime().Equal(entry.info.ModTime()) || current.Sys().(*syscall.Stat_t).Nlink != 1) {
			return errors.New("self purge entry contents changed")
		}
		if err = os.Remove(entry.path); err != nil {
			return err
		}
	}
	return nil
}

func (s Store) purgeTarget(ctx context.Context, r purgeRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	source, quarantine, err := s.checkPurgeTarget(r)
	if err != nil {
		return err
	}
	// Remove a recovery marker only after a signed high-water and purge record
	// have both been persisted. This leaves the store readable after a crash.
	if r.Generation != nil && r.Source == s.generation(r.Generation.Release) {
		release := r.Generation.Release
		retiredPath := filepath.Join(s.retiredDir(), generationKey(release)+".json")
		var old githubrelease.Resolved
		if err = readMetadata(retiredPath, &old); err == nil {
			if !reflect.DeepEqual(old, release) {
				return errors.New("self retirement record changed")
			}
			if err = s.removeRetirement(release); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	q := s.purgeQuarantine(r)
	if source {
		if err = renameNoReplace(r.Source, q); err != nil {
			return err
		}
		if err = syncDir(filepath.Dir(r.Source)); err != nil {
			return err
		}
		if err = syncDir(s.stagingDir()); err != nil {
			return err
		}
		quarantine = true
	}
	if quarantine {
		if err = checkPurgeIdentity(q, r); err != nil {
			return err
		}
		entries, err := verifyPurgeRemainder(q, r)
		if err != nil {
			return err
		}
		if err = deletePurgeEntries(ctx, entries); err != nil {
			return err
		}
		if err = syncDir(s.stagingDir()); err != nil {
			return err
		}
	}
	return nil
}

func (s Store) PreviewSelfPurge(ctx context.Context, runningExecutable string) (SelfPurgeResult, error) {
	return s.selfPurge(ctx, runningExecutable, true, false)
}

// PreviewSelfPurgeProjected validates the full purge plan as if an active
// legacy self installation were deactivated first, without mutating anything.
func (s Store) PreviewSelfPurgeProjected(ctx context.Context, runningExecutable string) (SelfPurgeResult, error) {
	return s.selfPurge(ctx, runningExecutable, true, true)
}

func (s Store) PurgeSelf(ctx context.Context, runningExecutable string) (SelfPurgeResult, error) {
	return s.selfPurge(ctx, runningExecutable, false, false)
}

func (s Store) selfPurge(ctx context.Context, runningExecutable string, preview bool, allowActiveSelf bool) (SelfPurgeResult, error) {
	out := emptySelfPurge()
	if !filepath.IsAbs(runningExecutable) {
		return out, errors.New("self purge requires an external bootstrap executable")
	}
	physical, err := filepath.EvalSymlinks(runningExecutable)
	if err != nil {
		return out, err
	}
	info, err := os.Stat(physical)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return out, errors.Join(errors.New("self purge requires a regular external executable"), err)
	}
	inside, err := ancestor(s.Root, physical)
	if err != nil {
		return out, err
	}
	if inside {
		return out, errors.New("self purge must run from an executable outside the release store")
	}
	ready, err := s.Inspect()
	if err != nil || !ready {
		return out, err
	}
	if preview {
		lock, err := s.readLock(ctx)
		if err != nil {
			return out, err
		}
		if lock != nil {
			defer lock.Close()
		}
	} else {
		lock, err := s.lockRecovery(ctx)
		if err != nil {
			return out, err
		}
		defer lock.Close()
	}
	records, ignored, err := s.pendingPurges()
	if err != nil {
		return out, err
	}
	planned := map[string]bool{}
	for _, record := range records {
		if _, _, err = s.checkPurgeTarget(record); err != nil {
			return out, err
		}
		planned[record.Source] = true
		if filepath.Dir(record.Source) == s.stagingDir() {
			ignored[filepath.Base(record.Source)] = true
		}
	}
	v, err := s.inspectCleanup(ctx, ignored)
	if err != nil {
		return out, err
	}
	activeSelf := selfOf(v.index)
	if activeSelf != nil && !allowActiveSelf {
		return out, errors.New("deactivate the active frmnt installation before self purge")
	}
	for _, l := range v.leases {
		if l.Release.IsSelf() {
			return out, errors.New("a live or retained self execution lease prevents purge")
		}
	}
	// Older activated records remain signed replay evidence even after their
	// payloads are removed. Never promote a merely staged candidate.
	water, err := s.selfWatermark()
	if err != nil {
		return out, err
	}
	if activeSelf != nil {
		if water == nil || activeSelf.SelfSequence() > water.SelfSequence() {
			copy := *activeSelf
			water = &copy
		} else if activeSelf.SelfSequence() == water.SelfSequence() && !sameSelfAsset(*activeSelf, *water) {
			return out, errors.New("conflicting activated self releases")
		}
	}
	for _, r := range v.retirements {
		if !r.IsSelf() {
			continue
		}
		if water == nil || r.SelfSequence() > water.SelfSequence() {
			copy := r
			water = &copy
		} else if r.SelfSequence() == water.SelfSequence() && !sameSelfAsset(r, *water) {
			return out, errors.New("conflicting activated self releases")
		}
	}
	if water != nil {
		out.HighWater = water.SelfSequence()
	}
	keepLauncher := len(v.leases) > 0
	for _, pkg := range v.index.Packages {
		if !pkg.IsSelf() {
			keepLauncher = true
			break
		}
	}
	for path, receipt := range v.generations {
		if !receipt.Release.IsSelf() {
			keepLauncher = true
			continue
		}
		if planned[path] {
			continue
		}
		copy := receipt
		record, err := s.purgeRecord(path, &copy, nil)
		if err != nil {
			return out, err
		}
		records = append(records, record)
		planned[path] = true
	}
	hasSelfRecovery := water != nil || len(records) > 0
	if !keepLauncher && hasSelfRecovery {
		for path, receipt := range v.launchers {
			if planned[path] {
				continue
			}
			copy := receipt
			record, err := s.purgeRecord(path, nil, &copy)
			if err != nil {
				return out, err
			}
			records = append(records, record)
			planned[path] = true
		}
	} else {
		for _, record := range records {
			if record.Launcher != nil {
				return out, errors.New("pending launcher purge cannot resume while other release packages need it")
			}
		}
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Source < records[j].Source })
	selected := map[string]bool{}
	releases := map[string]githubrelease.Resolved{}
	for _, record := range records {
		if record.Generation != nil {
			r := record.Generation.Release
			selected[r.SHA256] = true
			releases[generationKey(r)] = r
		}
	}
	for _, r := range releases {
		out.Removed = append(out.Removed, r)
	}
	sort.Slice(out.Removed, func(i, j int) bool { return generationKey(out.Removed[i]) < generationKey(out.Removed[j]) })
	if preview {
		for _, record := range records {
			if record.Launcher != nil {
				if record.Source == s.launcherDir() {
					out.LauncherRemoved = true
				} else {
					out.LauncherCopiesRemoved++
				}
			}
		}
		out.Archives = v.archivePlan(planned, selected, allowActiveSelf)
		return out, nil
	}
	// Plan everything before the first write or deletion. Durable metadata
	// permits idempotent continuation after any interrupted filesystem step.
	plan := v.archivePlan(planned, selected, false)
	if err = s.writeSelfWatermark(water); err != nil {
		return emptySelfPurge(), err
	}
	out.Removed = []githubrelease.Resolved{}
	removed := map[string]bool{}
	for _, record := range records {
		path := s.purgeJournal(record)
		var previous purgeRecord
		if err = readMetadata(path, &previous); os.IsNotExist(err) {
			if err = publishMetadata(path, record, false); err != nil {
				return out, err
			}
		} else if err != nil || !reflect.DeepEqual(previous, record) {
			return out, errors.Join(errors.New("purge journal identity changed"), err)
		}
		if err = s.purgeTarget(ctx, record); err != nil {
			return out, err
		}
		if record.Generation != nil {
			r := record.Generation.Release
			k := generationKey(r)
			if !removed[k] {
				out.Removed = append(out.Removed, r)
				removed[k] = true
			}
		} else if record.Source == s.launcherDir() {
			out.LauncherRemoved = true
		} else {
			out.LauncherCopiesRemoved++
		}
	}
	sort.Slice(out.Removed, func(i, j int) bool { return generationKey(out.Removed[i]) < generationKey(out.Removed[j]) })
	out.Archives.Retained = plan.Retained
	for _, a := range plan.Removed {
		if err = s.removeArchive(ctx, a); err != nil {
			return out, err
		}
		out.Archives.Removed = append(out.Archives.Removed, a)
	}
	for _, record := range records {
		if err = os.Remove(s.purgeJournal(record)); err != nil {
			return out, err
		}
	}
	if err = syncDir(s.stagingDir()); err != nil {
		return out, err
	}
	return out, nil
}
