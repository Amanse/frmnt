package releasestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"time"

	"frmnt/internal/githubrelease"
	"frmnt/internal/releasestore/archive"
	"frmnt/internal/state"
)

const activationSchema = 1

type activationIndex struct {
	Schema   int                      `json:"schema"`
	Packages []githubrelease.Resolved `json:"packages"`
}

type activationJournal struct {
	Schema int             `json:"schema"`
	Before activationIndex `json:"before"`
	After  activationIndex `json:"after"`
}

type launcherReceipt struct {
	Schema int        `json:"schema"`
	File   FileRecord `json:"file"`
}

func (s Store) BinPath() string      { return filepath.Join(s.Root, "global", "bin") }
func (s Store) launcherDir() string  { return filepath.Join(s.Root, "launcher") }
func (s Store) launcherPath() string { return filepath.Join(s.launcherDir(), "frmnt-launcher") }
func (s Store) indexPath() string    { return filepath.Join(s.Root, "global", "active.json") }
func (s Store) journalPath() string {
	return filepath.Join(s.Root, "global", "activation.pending.json")
}
func (s Store) retiredDir() string { return filepath.Join(s.Root, "global", "retired") }
func (s Store) leasesDir() string  { return filepath.Join(s.Root, "global", "leases") }

func newIndex(packages []githubrelease.Resolved) (activationIndex, error) {
	index := activationIndex{Schema: activationSchema, Packages: append([]githubrelease.Resolved{}, packages...)}
	sort.Slice(index.Packages, func(i, j int) bool { return index.Packages[i].Repo < index.Packages[j].Repo })
	repos, names := map[string]bool{}, map[string]bool{}
	for _, r := range index.Packages {
		if err := r.Validate(); err != nil {
			return activationIndex{}, err
		}
		if repos[r.Repo] {
			return activationIndex{}, fmt.Errorf("duplicate active GitHub repository %s", r.Repo)
		}
		repos[r.Repo] = true
		for name := range r.Bins {
			folded := strings.ToLower(name)
			if names[folded] {
				return activationIndex{}, fmt.Errorf("conflicting active export %q", name)
			}
			names[folded] = true
		}
	}
	return index, nil
}

func indexExports(index activationIndex) map[string]githubrelease.Resolved {
	exports := make(map[string]githubrelease.Resolved)
	for _, r := range index.Packages {
		for name := range r.Bins {
			exports[name] = r
		}
	}
	return exports
}

func equalIndex(a, b activationIndex) bool { return reflect.DeepEqual(a, b) }

func (s Store) lock(ctx context.Context) (*state.Lock, error) {
	lock, err := s.lockRecovery(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.checkPendingRemoval(); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

// Recovery and existing lease completion can acquire the store lock without
// admitting new activation, staging or execution during a pending removal.
func (s Store) lockRecovery(ctx context.Context) (*state.Lock, error) {
	path := filepath.Join(s.Root, "store.lock")
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || !privateOwned(info) || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return nil, errors.New("release store lock is not privately owned")
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	l, err := state.Acquire(ctx, path)
	if err != nil {
		return nil, err
	}
	if ready, err := s.Inspect(); err != nil || !ready {
		l.Close()
		return nil, errors.Join(errors.New("release store unavailable"), err)
	}
	f, err := openRegular(path)
	if err != nil {
		l.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// readLock never creates the store lock. The initial uninitialized store has
// no active map and can be observed empty without writing any files.
func (s Store) readLock(ctx context.Context) (*os.File, error) {
	path := filepath.Join(s.Root, "store.lock")
	f, err := openRegular(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			f.Close()
			return nil, err
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		if err == nil {
			a, ae := f.Stat()
			b, be := os.Lstat(path)
			if ae != nil || be != nil || !os.SameFile(a, b) {
				f.Close()
				return nil, errors.New("release store lock identity changed")
			}
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// Metadata is emitted by this package only. Requiring canonical JSON rejects
// duplicate keys, ambiguous input and unexpected fields without a second parser.
func readMetadata(path string, dst any) error {
	b, err := readBounded(path, maxReceiptBytes)
	if err != nil {
		return err
	}
	if err = json.Unmarshal(b, dst); err != nil {
		return fmt.Errorf("invalid release metadata: %w", err)
	}
	actual, err := json.Marshal(dst)
	if err != nil || !bytes.Equal(b, actual) {
		return errors.New("noncanonical release metadata")
	}
	return nil
}

func publishMetadata(path string, value any, replace bool) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(b) > maxReceiptBytes {
		return errors.New("release metadata exceeds size limit")
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".metadata-*")
	if err != nil {
		return err
	}
	name := file.Name()
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return err
	}
	published := false
	defer func() {
		if !published {
			if current, e := os.Lstat(name); e == nil && os.SameFile(info, current) {
				_ = os.Remove(name)
			}
		}
	}()
	_, err = file.Write(b)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if replace {
		previous, err := openRegular(path)
		if err != nil {
			return err
		}
		if err = previous.Close(); err != nil {
			return err
		}
		err = os.Rename(name, path)
	} else {
		err = renameNoReplace(name, path)
	}
	if err != nil {
		return err
	}
	published = true
	return syncDir(filepath.Dir(path))
}

func (s Store) loadIndex() (activationIndex, bool, error) {
	var index activationIndex
	if err := readMetadata(s.indexPath(), &index); err != nil {
		if os.IsNotExist(err) {
			empty, _ := newIndex(nil)
			return empty, false, nil
		}
		return index, false, err
	}
	canonical, err := newIndex(index.Packages)
	if err != nil || !equalIndex(index, canonical) {
		return index, false, errors.Join(errors.New("invalid activation index"), err)
	}
	return index, true, nil
}

func (s Store) loadJournal() (*activationJournal, error) {
	var j activationJournal
	if err := readMetadata(s.journalPath(), &j); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	before, bErr := newIndex(j.Before.Packages)
	after, aErr := newIndex(j.After.Packages)
	if bErr != nil || aErr != nil || j.Schema != activationSchema || !equalIndex(j.Before, before) || !equalIndex(j.After, after) {
		return nil, errors.New("invalid activation journal")
	}
	return &j, nil
}

func (s Store) verifyIndex(index activationIndex) error {
	for _, r := range index.Packages {
		if _, err := s.Verify(r); err != nil {
			return fmt.Errorf("active generation %s: %w", r.Repo, err)
		}
	}
	if len(index.Packages) > 0 {
		return s.verifyLauncher()
	}
	return nil
}

func (s Store) verifyLauncher() error {
	if err := checkOwnedDirectory(s.launcherDir()); err != nil {
		return err
	}
	entries, err := os.ReadDir(s.launcherDir())
	if err != nil {
		return err
	}
	if len(entries) != 2 || entries[0].Name() != "frmnt-launcher" || entries[1].Name() != "receipt.json" {
		return errors.New("launcher directory contains unexpected entries")
	}
	var receipt launcherReceipt
	if err = readMetadata(filepath.Join(s.launcherDir(), "receipt.json"), &receipt); err != nil {
		return err
	}
	actual, err := hashFile(s.launcherPath(), githubrelease.MaxAssetBytes)
	if err != nil || receipt.Schema != activationSchema || receipt.File != actual || actual.Mode&0100 == 0 {
		return errors.Join(errors.New("launcher differs from verified receipt"), err)
	}
	return archive.VerifyExports(s.launcherDir(), map[string]string{"frmnt-launcher": "frmnt-launcher"})
}

func (s Store) installLauncher(source string) error {
	if _, err := os.Lstat(s.launcherDir()); err == nil {
		return s.verifyLauncher()
	} else if !os.IsNotExist(err) {
		return err
	}
	temp, err := s.stageLauncher(source)
	if err != nil {
		return err
	}
	if err = renameNoReplace(temp, s.launcherDir()); err != nil {
		return err
	}
	if err = syncDir(filepath.Dir(s.launcherDir())); err != nil {
		return err
	}
	if err = syncDir(filepath.Dir(temp)); err != nil {
		return err
	}
	return s.verifyLauncher()
}

func (s Store) stageLauncher(source string) (string, error) {
	if !filepath.IsAbs(source) {
		return "", errors.New("absolute frmnt launcher source required")
	}
	physical, err := filepath.EvalSymlinks(source)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(physical)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Mode()&0111 == 0 || info.Size() <= 0 || info.Size() > githubrelease.MaxAssetBytes {
		return "", errors.New("invalid launcher source executable")
	}
	input, err := os.Open(physical)
	if err != nil {
		return "", err
	}
	defer input.Close()
	current, err := input.Stat()
	if err != nil || !os.SameFile(info, current) {
		return "", errors.New("launcher source changed")
	}
	temp, err := os.MkdirTemp(filepath.Join(s.Root, "staging"), "launcher-*")
	if err != nil {
		return "", err
	}
	dirInfo, err := os.Lstat(temp)
	if err != nil {
		return "", err
	}
	published := false
	defer func() {
		if !published {
			if current, e := os.Lstat(temp); e == nil && os.SameFile(dirInfo, current) {
				_ = os.RemoveAll(temp)
			}
		}
	}()
	output, err := os.OpenFile(filepath.Join(temp, "frmnt-launcher"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if err != nil {
		return "", err
	}
	n, err := io.Copy(output, io.LimitReader(input, info.Size()+1))
	if err == nil {
		err = output.Sync()
	}
	if err = errors.Join(err, output.Close()); err != nil {
		return "", err
	}
	current, err = input.Stat()
	if err != nil || n != info.Size() || current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) {
		return "", errors.New("launcher source changed during copy")
	}
	if err = archive.VerifyExports(temp, map[string]string{"frmnt-launcher": "frmnt-launcher"}); err != nil {
		return "", err
	}
	record, err := hashFile(filepath.Join(temp, "frmnt-launcher"), githubrelease.MaxAssetBytes)
	if err != nil {
		return "", err
	}
	if err = publishMetadata(filepath.Join(temp, "receipt.json"), launcherReceipt{activationSchema, record}, false); err != nil {
		return "", err
	}
	published = true
	return temp, nil
}

// RefreshLauncher migrates the launcher to the verified signed self candidate.
// The two-file directory is exchanged atomically; prior invocations may still
// use the previous executable, retained in staging for recovery.
func (s Store) refreshLauncherLocked(release githubrelease.Resolved) error {
	if !release.IsSelf() {
		return errors.New("only a verified signed self release can refresh the launcher")
	}
	if err := release.Validate(); err != nil {
		return err
	}
	source, err := s.Executable(release, "frmnt")
	if err != nil {
		return err
	}
	if _, err = os.Lstat(s.launcherDir()); os.IsNotExist(err) {
		return s.installLauncher(source)
	} else if err != nil {
		return err
	}
	if err = s.verifyLauncher(); err != nil {
		return err
	}
	expected, err := hashFile(source, githubrelease.MaxAssetBytes)
	if err != nil {
		return err
	}
	actual, err := hashFile(s.launcherPath(), githubrelease.MaxAssetBytes)
	if err != nil {
		return err
	}
	if actual.Size == expected.Size && actual.SHA256 == expected.SHA256 {
		return nil
	}
	temp, err := s.stageLauncher(source)
	if err != nil {
		return err
	}
	staged, err := hashFile(filepath.Join(temp, "frmnt-launcher"), githubrelease.MaxAssetBytes)
	if err != nil {
		return err
	}
	if staged.SHA256 != expected.SHA256 || staged.Size != expected.Size {
		return errors.New("signed launcher copy changed")
	}
	if err = swapDirectories(temp, s.launcherDir()); err != nil {
		return err
	}
	if err = syncDir(filepath.Dir(s.launcherDir())); err != nil {
		return err
	}
	if err = syncDir(filepath.Dir(temp)); err != nil {
		return err
	}
	return s.verifyLauncher()
}

func (s Store) linkOwned(name string) (bool, error) {
	path := filepath.Join(s.BinPath(), name)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() || info.Mode()&os.ModeSymlink == 0 {
		return false, fmt.Errorf("export %q conflicts with an unrelated path", name)
	}
	target, err := os.Readlink(path)
	if err != nil || target != s.launcherPath() {
		return false, fmt.Errorf("export %q is not a frmnt-owned launcher link", name)
	}
	return true, nil
}

// preflightLinks refuses arbitrary contents of the private command directory.
// Journal-owned additions or removals are the only permissible stale links.
func (s Store) preflightLinks(allowed map[string]githubrelease.Resolved) error {
	entries, err := os.ReadDir(s.BinPath())
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if _, ok := allowed[name]; !ok {
			return fmt.Errorf("unrecognized file in release bin: %q", name)
		}
		if _, err := s.linkOwned(name); err != nil {
			return err
		}
	}
	return nil
}

func (s Store) ensureLinks(exports map[string]githubrelease.Resolved) error {
	for name := range exports {
		owned, err := s.linkOwned(name)
		if err != nil {
			return err
		}
		if !owned {
			if err = os.Symlink(s.launcherPath(), filepath.Join(s.BinPath(), name)); err != nil {
				return err
			}
		}
	}
	return syncDir(s.BinPath())
}

func (s Store) removeObsoleteLinks(allowed, keep map[string]githubrelease.Resolved) error {
	for name := range allowed {
		if _, ok := keep[name]; ok {
			continue
		}
		owned, err := s.linkOwned(name)
		if err != nil {
			return err
		}
		if owned {
			if err = os.Remove(filepath.Join(s.BinPath(), name)); err != nil {
				return err
			}
		}
	}
	return syncDir(s.BinPath())
}

func unionExports(a, b activationIndex) map[string]githubrelease.Resolved {
	all := indexExports(a)
	for k, v := range indexExports(b) {
		all[k] = v
	}
	return all
}

func (s Store) recordRetired(before, after activationIndex) error {
	active := make(map[string]bool)
	for _, r := range after.Packages {
		active[generationKey(r)] = true
	}
	for _, r := range before.Packages {
		if active[generationKey(r)] {
			continue
		}
		path := filepath.Join(s.retiredDir(), generationKey(r)+".json")
		var existing githubrelease.Resolved
		if err := readMetadata(path, &existing); err == nil {
			if !reflect.DeepEqual(existing, r) {
				return errors.New("retirement record identity mismatch")
			}
		} else if os.IsNotExist(err) {
			if err = publishMetadata(path, r, false); err != nil {
				return err
			}
		} else {
			return err
		}
	}
	return nil
}

// Recover exactly one prepared transition. If the index switched, finalize the
// removals. Otherwise restore the previous public links and leave staged assets
// available to retry. No release payload is deleted during this process.
func (s Store) recoverActivation() error {
	j, err := s.loadJournal()
	if err != nil || j == nil {
		return err
	}
	index, _, err := s.loadIndex()
	if err != nil {
		return err
	}
	if !equalIndex(index, j.Before) && !equalIndex(index, j.After) {
		return errors.New("activation journal disagrees with the active index")
	}
	if err = s.verifyIndex(index); err != nil {
		return err
	}
	allowed := unionExports(j.Before, j.After)
	if err = s.preflightLinks(allowed); err != nil {
		return err
	}
	if err = s.ensureLinks(indexExports(index)); err != nil {
		return err
	}
	if equalIndex(index, j.After) {
		if err = s.recordRetired(j.Before, j.After); err != nil {
			return err
		}
	}
	if err = s.removeObsoleteLinks(allowed, indexExports(index)); err != nil {
		return err
	}
	if err = os.Remove(s.journalPath()); err != nil {
		return err
	}
	return syncDir(filepath.Dir(s.journalPath()))
}

// Active reads the committed generation map, verifies payloads and public
// exports, and never provisions the store or performs recovery writes.
func (s Store) Active(ctx context.Context) ([]githubrelease.Resolved, error) {
	ready, err := s.Inspect()
	if err != nil || !ready {
		return nil, err
	}
	lock, err := s.readLock(ctx)
	if err != nil {
		return nil, err
	}
	if lock != nil {
		defer lock.Close()
	}
	index, exists, err := s.loadIndex()
	if err != nil {
		return nil, err
	}
	j, err := s.loadJournal()
	if err != nil {
		return nil, err
	}
	if lock == nil && (exists || j != nil) {
		return nil, errors.New("active release store lock missing")
	}
	if err = s.verifyIndex(index); err != nil {
		return nil, err
	}
	allowed := indexExports(index)
	if j != nil {
		if !equalIndex(index, j.Before) && !equalIndex(index, j.After) {
			return nil, errors.New("activation journal disagrees with the active index")
		}
		allowed = unionExports(j.Before, j.After)
	}
	if err = s.preflightLinks(allowed); err != nil {
		return nil, err
	}
	for name := range indexExports(index) {
		owned, err := s.linkOwned(name)
		if err != nil {
			return nil, err
		}
		if !owned && j == nil {
			return nil, fmt.Errorf("active export %q is missing", name)
		}
	}
	return index.Packages, nil
}

func selfOf(index activationIndex) *githubrelease.Resolved {
	for _, r := range index.Packages {
		if r.IsSelf() {
			return &r
		}
	}
	return nil
}

func (s Store) Activate(ctx context.Context, before, after []githubrelease.Resolved, launcherSource string) error {
	return s.activate(ctx, before, after, launcherSource, false, false)
}
func (s Store) DeactivateSelf(ctx context.Context, before, after []githubrelease.Resolved, launcherSource string) error {
	return s.activate(ctx, before, after, launcherSource, true, false)
}
func (s Store) ActivateSelfRollback(ctx context.Context, before, after []githubrelease.Resolved, launcherSource string) error {
	return s.activate(ctx, before, after, launcherSource, false, true)
}

func sameNonSelf(before, after activationIndex) bool {
	remove := func(index activationIndex) []githubrelease.Resolved {
		out := []githubrelease.Resolved{}
		for _, r := range index.Packages {
			if !r.IsSelf() {
				out = append(out, r)
			}
		}
		return out
	}
	return reflect.DeepEqual(remove(before), remove(after))
}

func (s Store) activate(ctx context.Context, before, after []githubrelease.Resolved, launcherSource string, allowRemoval, allowRollback bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	old, err := newIndex(before)
	if err != nil {
		return err
	}
	next, err := newIndex(after)
	if err != nil {
		return err
	}
	oldSelf, nextSelf := selfOf(old), selfOf(next)
	if allowRemoval {
		if oldSelf == nil || nextSelf != nil || !sameNonSelf(old, next) {
			return errors.New("self removal must exclusively deactivate an existing self installation")
		}
	} else if oldSelf != nil && nextSelf == nil {
		return errors.New("ordinary activation may not remove frmnt")
	}
	if allowRollback {
		if oldSelf == nil || nextSelf == nil || nextSelf.SelfSequence() >= oldSelf.SelfSequence() || !sameNonSelf(old, next) {
			return errors.New("self rollback must exclusively replace the existing self installation")
		}
	}
	ready, err := s.Inspect()
	if err != nil {
		return err
	}
	if !ready {
		if len(old.Packages) == 0 && len(next.Packages) == 0 {
			return nil
		}
		return errors.New("release store has no staged payloads")
	}
	lock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = s.recoverActivation(); err != nil {
		return err
	}
	current, exists, err := s.loadIndex()
	if err != nil {
		return err
	}
	if !equalIndex(current, old) {
		return errors.New("release activation changed concurrently")
	}
	if err = s.verifyIndex(old); err != nil {
		return err
	}
	if allowRemoval {
		if err = s.checkSelfDeactivation(ctx, *oldSelf); err != nil {
			return err
		}
	}
	if nextSelf != nil && (oldSelf == nil || !reflect.DeepEqual(*oldSelf, *nextSelf)) {
		if err = s.checkSelfSequence(ctx, current, *nextSelf, allowRollback); err != nil {
			return err
		}
		if err = s.refreshLauncherLocked(*nextSelf); err != nil {
			return err
		}
	}
	if len(next.Packages) > 0 {
		if err = s.installLauncher(launcherSource); err != nil {
			return err
		}
	}
	if err = s.verifyIndex(next); err != nil {
		return err
	}
	if err = s.preflightLinks(indexExports(old)); err != nil {
		return err
	}
	// Detect case-only renames before creating a link on case-insensitive volumes.
	for name := range indexExports(next) {
		for previous := range indexExports(old) {
			if name != previous && strings.EqualFold(name, previous) {
				return fmt.Errorf("case-only export rename %q to %q requires removing the old export first", previous, name)
			}
		}
	}
	j := activationJournal{activationSchema, old, next}
	if err = publishMetadata(s.journalPath(), j, false); err != nil {
		return err
	}
	if err = s.ensureLinks(indexExports(next)); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = publishMetadata(s.indexPath(), next, exists); err != nil {
		return err
	}
	return s.recoverActivation()
}
