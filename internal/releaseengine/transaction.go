package releaseengine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"

	"frmnt/internal/githubrelease"
	"frmnt/internal/releasemanifest"
)

const maxFileBytes = 16 << 20

// Four bounded source images plus active inventory and JSON base64 overhead.
const maxJournalBytes = 160 << 20

type transaction struct {
	Schema         int                      `json:"schema"`
	Companion      string                   `json:"companion"`
	BeforeManifest []byte                   `json:"before_manifest"`
	AfterManifest  []byte                   `json:"after_manifest"`
	BeforeLock     []byte                   `json:"before_lock"`
	AfterLock      []byte                   `json:"after_lock"`
	BeforeActive   []githubrelease.Resolved `json:"before_active"`
	AfterActive    []githubrelease.Resolved `json:"after_active"`
	SelfRemoval    bool                     `json:"self_removal"`
	SelfRollback   bool                     `json:"self_rollback"`
}

func (t transaction) changed() bool {
	return !sameBytes(t.BeforeManifest, t.AfterManifest) || !sameBytes(t.BeforeLock, t.AfterLock) || !equalActive(t.BeforeActive, t.AfterActive)
}

func absolutePath(path string) bool {
	return path != "" && filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/" && !strings.ContainsRune(path, 0)
}

// Check every existing ancestor without following a symlink. A companion
// is passed in physically resolved form and local transaction state is never
// permitted under a newly substituted symbolic link.
func checkDirectoryPath(path string) error {
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err == nil && !info.IsDir() {
			return fmt.Errorf("not a real local directory: %s", current)
		}
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if filepath.Dir(current) == current {
			return nil
		}
	}
}

func (e Engine) validatePaths() error {
	if !absolutePath(e.Companion) || !absolutePath(e.LockDir) {
		return errors.New("release companion and lock directory must be absolute clean non-root paths")
	}
	if err := checkDirectoryPath(filepath.Dir(e.Companion)); err != nil {
		return err
	}
	if err := checkDirectoryPath(e.stateDir()); err != nil {
		return err
	}
	for _, path := range []string{e.Companion, releasemanifest.LockPath(e.Companion)} {
		rel, err := filepath.Rel(e.stateDir(), path)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return errors.New("manifest cannot be inside release transaction state")
		}
		rel, err = filepath.Rel(path, e.stateDir())
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return errors.New("release transaction state cannot be inside a manifest")
		}
	}
	return nil
}

func (e Engine) stateDir() string    { return filepath.Join(e.LockDir, "release-engine") }
func (e Engine) lockPath() string    { return filepath.Join(e.stateDir(), "manifest.lock") }
func (e Engine) journalPath() string { return filepath.Join(e.stateDir(), "pending.json") }

func owned(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid()) && info.Mode().Perm()&0022 == 0
}

func (e Engine) prepareStateDir() error {
	if err := e.validatePaths(); err != nil {
		return err
	}
	if err := os.MkdirAll(e.stateDir(), 0700); err != nil {
		return err
	}
	return e.checkStateDir()
}

func (e Engine) checkStateDir() error {
	if err := checkDirectoryPath(e.stateDir()); err != nil {
		return err
	}
	info, err := os.Lstat(e.stateDir())
	if err != nil {
		return err
	}
	if !info.IsDir() || !owned(info) {
		return errors.New("release engine state directory has unsafe ownership or permissions")
	}
	return nil
}

func (e Engine) checkLock() error {
	info, err := os.Lstat(e.lockPath())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !owned(info) {
		return errors.New("release transaction lock is not an owned regular file")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 {
		return errors.New("release transaction lock must not be hard-linked")
	}
	return nil
}

// nil denotes a path proven absent. An empty existing file has non-nil bytes.
// Atomic publication relies on this distinction as well as exact content.
func readFile(path string, limit int64, private bool) ([]byte, error) {
	if err := checkDirectoryPath(filepath.Dir(path)); err != nil {
		return nil, err
	}
	link, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !link.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", path)
	}
	if private && !owned(link) {
		return nil, fmt.Errorf("unsafe local transaction file: %s", path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, link) || info.Size() > limit {
		return nil, fmt.Errorf("release file changed or exceeds bounds: %s", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("release file exceeds bounds: %s", path)
	}
	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(link, current) {
		return nil, fmt.Errorf("release file changed while reading: %s", path)
	}
	if data == nil {
		data = []byte{}
	}
	return data, nil
}

func (e Engine) readJournal() (*transaction, error) {
	if _, err := os.Lstat(e.stateDir()); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if err := e.checkStateDir(); err != nil {
		return nil, err
	}
	data, err := readFile(e.journalPath(), maxJournalBytes, true)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var t transaction
	if err := decoder.Decode(&t); err != nil {
		return nil, fmt.Errorf("invalid pending release transaction: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, errors.New("invalid trailing pending transaction data")
	}
	if err := e.validateTransaction(t); err != nil {
		return nil, err
	}
	return &t, nil
}

func (e Engine) validateTransaction(t transaction) error {
	if t.Schema != 1 || t.Companion != e.Companion {
		return fmt.Errorf("pending release transaction belongs to another schema or companion (%s); restore that configuration before recovery", t.Companion)
	}
	if t.BeforeManifest != nil && t.AfterManifest == nil || t.BeforeLock != nil && t.AfterLock == nil {
		return errors.New("release transaction must not delete manifest or lock files")
	}
	for _, side := range []struct {
		manifest, lock []byte
		active         []githubrelease.Resolved
	}{{t.BeforeManifest, t.BeforeLock, t.BeforeActive}, {t.AfterManifest, t.AfterLock, t.AfterActive}} {
		if _, err := releasemanifest.Parse(side.manifest); err != nil {
			return fmt.Errorf("invalid manifest in release transaction: %w", err)
		}
		var lock releasemanifest.Lock
		if side.lock != nil {
			var err error
			lock, err = releasemanifest.ParseLock(side.lock)
			if err != nil {
				return fmt.Errorf("invalid lock in release transaction: %w", err)
			}
		}
		if len(side.active) > 0 && (side.manifest == nil || side.lock == nil) {
			return errors.New("release transaction lacks manifest or lock for active packages")
		}
		if err := validateExports(side.active); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, active := range side.active {
			if err := active.Validate(); err != nil {
				return err
			}
			if seen[active.Repo] {
				return errors.New("duplicate active package in release transaction")
			}
			seen[active.Repo] = true
			r, ok := lock.Find(active.Repo)
			if !ok || !reflect.DeepEqual(active, *r) {
				return errors.New("release transaction active package lacks exact lock identity")
			}
		}
	}
	beforeSelf, hadSelf := selfEntry(t.BeforeActive)
	afterSelf, hasSelf := selfEntry(t.AfterActive)
	if t.SelfRemoval {
		if !hadSelf || hasSelf || !equalActive(others(t.BeforeActive), t.AfterActive) {
			return errors.New("self-removal transaction contains other changes")
		}
	} else if hadSelf && !hasSelf {
		return errors.New("ordinary release transaction may not remove frmnt")
	}
	if t.SelfRollback {
		if !hadSelf || !hasSelf || !equalActive(others(t.BeforeActive), others(t.AfterActive)) {
			return errors.New("self-rollback transaction contains other changes")
		}
	} else if hadSelf && hasSelf && afterSelf.SelfSequence() < beforeSelf.SelfSequence() {
		return errors.New("ordinary release transaction may not downgrade frmnt")
	}
	return nil
}

func selfEntry(entries []githubrelease.Resolved) (githubrelease.Resolved, bool) {
	for _, r := range entries {
		if r.Repo == selfRepo {
			return r, true
		}
	}
	return githubrelease.Resolved{}, false
}
func others(entries []githubrelease.Resolved) []githubrelease.Resolved {
	out := []githubrelease.Resolved{}
	for _, r := range entries {
		if r.Repo != selfRepo {
			out = append(out, r)
		}
	}
	return out
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (e Engine) publishJournal(t transaction) error {
	if err := e.checkStateDir(); err != nil {
		return err
	}
	if err := e.validateTransaction(t); err != nil {
		return err
	}
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	if len(data) > maxJournalBytes {
		return errors.New("release transaction exceeds journal limits")
	}
	f, err := os.CreateTemp(e.stateDir(), ".release-transaction-*")
	if err != nil {
		return err
	}
	temp := f.Name()
	defer os.Remove(temp)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	// Link is an exclusive publication. The prepared data reaches stable
	// storage before live activation or declarative files can change.
	if err := os.Link(temp, e.journalPath()); err != nil {
		return fmt.Errorf("publish release transaction: %w", err)
	}
	if err := os.Remove(temp); err != nil {
		return err
	}
	return syncDir(e.stateDir())
}

func (e Engine) compareBefore(ctx context.Context, t transaction) error {
	manifest, err := readFile(e.Companion, maxFileBytes, false)
	if err != nil {
		return err
	}
	lock, err := readFile(releasemanifest.LockPath(e.Companion), maxFileBytes, false)
	if err != nil {
		return err
	}
	active, err := e.Store.Active(ctx)
	if err != nil {
		return err
	}
	if !sameBytes(manifest, t.BeforeManifest) || !sameBytes(lock, t.BeforeLock) || !equalActive(active, t.BeforeActive) {
		return errors.New("release inputs changed during planning/staging; retry without overwriting the changes")
	}
	return nil
}

// finish is a forward recovery protocol. Any changed file must exactly match
// one journal image. Unexpected external edits leave the journal untouched;
// later operations cannot overwrite the user's changes or guess ownership.
func (e Engine) finish(ctx context.Context, t transaction) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.validateTransaction(t); err != nil {
		return err
	}
	manifest, err := readFile(e.Companion, maxFileBytes, false)
	if err != nil {
		return err
	}
	lock, err := readFile(releasemanifest.LockPath(e.Companion), maxFileBytes, false)
	if err != nil {
		return err
	}
	if !sameBytes(manifest, t.BeforeManifest) && !sameBytes(manifest, t.AfterManifest) {
		return errors.New("companion changed outside pending transaction; restore a journaled version before recovery")
	}
	if !sameBytes(lock, t.BeforeLock) && !sameBytes(lock, t.AfterLock) {
		return errors.New("release lock changed outside pending transaction; restore a journaled version before recovery")
	}
	active, err := e.Store.Active(ctx)
	if err != nil {
		return err
	}
	if !equalActive(active, t.BeforeActive) && !equalActive(active, t.AfterActive) {
		return errors.New("activation changed outside pending transaction; recovery refused")
	}
	if !equalActive(t.BeforeActive, t.AfterActive) {
		if !equalActive(active, t.AfterActive) && t.SelfRemoval {
			self, ok := e.Store.(interface {
				DeactivateSelf(context.Context, []githubrelease.Resolved, []githubrelease.Resolved, string) error
			})
			if !ok {
				return errors.New("release store does not implement explicit self removal")
			}
			err = self.DeactivateSelf(ctx, active, t.AfterActive, e.LauncherSource)
		} else if !equalActive(active, t.AfterActive) && t.SelfRollback {
			self, ok := e.Store.(interface {
				ActivateSelfRollback(context.Context, []githubrelease.Resolved, []githubrelease.Resolved, string) error
			})
			if !ok {
				return errors.New("release store does not implement signed self rollback")
			}
			err = self.ActivateSelfRollback(ctx, active, t.AfterActive, e.LauncherSource)
		} else {
			err = e.Store.Activate(ctx, active, t.AfterActive, e.LauncherSource)
		}
		if err != nil {
			return err
		}
	}
	// Recheck before writing each image. Existing files are preserved if a
	// user edited them while the activation was being published.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.writeAfter(e.Companion, t.BeforeManifest, t.AfterManifest, false); err != nil {
		return err
	}
	if err := e.writeAfter(releasemanifest.LockPath(e.Companion), t.BeforeLock, t.AfterLock, true); err != nil {
		return err
	}
	observed, err := e.Store.Active(ctx)
	if err != nil {
		return err
	}
	if !equalActive(observed, t.AfterActive) {
		return errors.New("activation did not commit the planned release membership")
	}
	return e.clearJournal(t)
}

func (e Engine) clearJournal(t transaction) error {
	journal, err := e.readJournal()
	if err != nil {
		return err
	}
	if journal == nil || !reflect.DeepEqual(*journal, t) {
		return errors.New("pending release transaction changed during commit")
	}
	if err := os.Remove(e.journalPath()); err != nil {
		return err
	}
	return syncDir(e.stateDir())
}

func (e Engine) journalExists() bool {
	_, err := os.Lstat(e.journalPath())
	return !os.IsNotExist(err)
}

// If the active map and both declaration images are still exactly unchanged,
// the store can roll back any prepared export links via its idempotent
// activation recovery. Only then may we discard the uncommitted transaction.
// A partially committed operation is deliberately left for forward recovery.
func (e Engine) abortBefore(ctx context.Context, t transaction) bool {
	if ctx.Err() != nil || e.compareBefore(ctx, t) != nil {
		return false
	}
	if !equalActive(t.BeforeActive, t.AfterActive) {
		if err := e.Store.Activate(ctx, t.BeforeActive, t.BeforeActive, e.LauncherSource); err != nil {
			return false
		}
	}
	if e.compareBefore(ctx, t) != nil {
		return false
	}
	return e.clearJournal(t) == nil
}

func (e Engine) writeAfter(path string, before, after []byte, lock bool) error {
	current, err := readFile(path, maxFileBytes, false)
	if err != nil {
		return err
	}
	if sameBytes(current, after) {
		return nil
	}
	if !sameBytes(current, before) {
		return fmt.Errorf("release transaction input changed: %s", path)
	}
	if after == nil {
		return errors.New("release transaction cannot delete an input file")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := checkDirectoryPath(filepath.Dir(path)); err != nil {
		return err
	}
	// The release companion path is already physically resolved. Unlike
	// native manifest.Write, this writer must never follow a newly introduced
	// symlink to another manifest during publication.
	if lock {
		if _, err := releasemanifest.ParseLock(after); err != nil {
			return err
		}
	} else if _, err := releasemanifest.Parse(after); err != nil {
		return err
	}
	return writePhysical(path, before, after)
}

func writePhysical(path string, before, after []byte) error {
	parent, name := filepath.Dir(path), filepath.Base(path)
	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return err
	}
	if !parentInfo.IsDir() {
		return errors.New("release manifest parent is not a real directory")
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(parentInfo, opened) {
		return errors.New("release manifest parent changed")
	}
	mode := os.FileMode(0600)
	original, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		if before != nil {
			return errors.New("release manifest disappeared")
		}
		original = nil
	} else if err != nil {
		return err
	} else if before == nil || !original.Mode().IsRegular() {
		return errors.New("release manifest path changed")
	} else {
		mode = original.Mode().Perm()
		if err := checkRootContent(root, name, original, before); err != nil {
			return err
		}
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	temporary := ".frmnt-release-" + hex.EncodeToString(nonce[:])
	f, err := root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer root.Remove(temporary)
	if err = f.Chmod(mode); err == nil {
		_, err = f.Write(after)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	currentParent, err := os.Lstat(parent)
	if err != nil || !os.SameFile(parentInfo, currentParent) {
		return errors.New("release manifest parent changed before publication")
	}
	if original == nil {
		if err := root.Link(temporary, name); err != nil {
			return err
		}
		if err := root.Remove(temporary); err != nil {
			return err
		}
	} else {
		if err := checkRootContent(root, name, original, before); err != nil {
			return err
		}
		if err := root.Rename(temporary, name); err != nil {
			return err
		}
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func checkRootContent(root *os.Root, name string, original os.FileInfo, before []byte) error {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(original, info) {
		return errors.New("release manifest identity changed")
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(before))+1))
	if err != nil {
		return err
	}
	if !bytes.Equal(data, before) {
		return errors.New("release manifest contents changed")
	}
	current, err := root.Lstat(name)
	if err != nil || !os.SameFile(info, current) {
		return errors.New("release manifest changed before publication")
	}
	return nil
}

func (e Engine) recover(ctx context.Context) (bool, error) {
	t, err := e.readJournal()
	if err != nil {
		return false, err
	}
	if t == nil {
		return false, nil
	}
	if err := e.finish(ctx, *t); err != nil {
		e.abortBefore(ctx, *t)
		return false, fmt.Errorf("recover pending GitHub release transaction: %w", err)
	}
	return true, nil
}
