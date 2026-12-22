// Package releasestore owns immutable GitHub release payloads and verified archives.
package releasestore

import (
	"context"
	"crypto/sha256"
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
	"unicode"

	"frmnt/internal/githubrelease"
	"frmnt/internal/releasestore/archive"
	"frmnt/internal/state"
)

const (
	markerName      = ".frmnt-release-store"
	markerContents  = "frmnt release store v1\n"
	maxReceiptBytes = 16 << 20
	maxPayloadBytes = 1 << 30
	maxPayloadFiles = 20_000
)

// Store is independent of the configured Homebrew or Malt backend. Protected
// roots include both native prefixes, the native project store and state paths.
type Store struct {
	Root      string
	Protected []string
}

type FileRecord struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Mode   uint32 `json:"mode"`
}

type Receipt struct {
	Schema  int                    `json:"schema"`
	Release githubrelease.Resolved `json:"release"`
	Files   map[string]FileRecord  `json:"files"`
	Dirs    []string               `json:"directories"`
}

type Download func(context.Context, githubrelease.Resolved, io.Writer) error

func ancestor(root, path string) (bool, error) {
	rel, err := filepath.Rel(root, path)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true, nil
	}
	rootInfo, err := os.Stat(root)
	if os.IsNotExist(err) {
		// Nonexistent paths cannot be compared by inode. Conservatively
		// reject case and Unicode aliases before creating a protected path.
		return possibleAliasPrefix(root, path), nil
	}
	if err != nil {
		return false, err
	}
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err == nil && os.SameFile(rootInfo, info) {
			return true, nil
		}
		if err != nil && !os.IsNotExist(err) {
			return false, err
		}
		if filepath.Dir(current) == current {
			return false, nil
		}
	}
}

func possibleAliasPrefix(root, path string) bool {
	rootParts, pathParts := strings.Split(root, "/"), strings.Split(path, "/")
	if len(rootParts) > len(pathParts) {
		return false
	}
	nonASCII := func(value string) bool {
		return strings.ContainsFunc(value, func(r rune) bool { return r > unicode.MaxASCII })
	}
	for i, part := range rootParts {
		if !strings.EqualFold(part, pathParts[i]) && !(nonASCII(part) && nonASCII(pathParts[i])) {
			return false
		}
	}
	return true
}

// checkDirectoryPath rejects symlinked or non-directory ancestors, including
// paths that do not yet exist. No filesystem changes occur here.
func checkDirectoryPath(path string) error {
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
			return fmt.Errorf("release store path is not a real directory: %s", current)
		}
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if filepath.Dir(current) == current {
			return nil
		}
	}
}

func (s Store) validateRoot() error {
	if !filepath.IsAbs(s.Root) || filepath.Clean(s.Root) != s.Root || s.Root == "/" || strings.ContainsRune(s.Root, 0) {
		return errors.New("release store root must be a clean absolute non-root directory")
	}
	if err := checkDirectoryPath(s.Root); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	contains, err := ancestor(s.Root, home)
	if err != nil {
		return err
	}
	if contains {
		return errors.New("release store cannot contain home directory")
	}
	for _, protected := range s.Protected {
		if protected == "" {
			continue
		}
		if !filepath.IsAbs(protected) || filepath.Clean(protected) != protected {
			return fmt.Errorf("invalid protected path %q", protected)
		}
		// Resolve existing symlink aliases, including the final component where possible.
		physical, err := resolveExisting(protected)
		if err != nil {
			return err
		}
		for _, pair := range [][2]string{{s.Root, physical}, {physical, s.Root}} {
			overlap, err := ancestor(pair[0], pair[1])
			if err != nil {
				return err
			}
			if overlap {
				return fmt.Errorf("release store overlaps protected path %s", protected)
			}
		}
	}
	return nil
}

func resolveExisting(path string) (string, error) {
	var suffix []string
	for current := path; ; current = filepath.Dir(current) {
		if _, err := os.Lstat(current); err == nil {
			physical, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			for i := len(suffix) - 1; i >= 0; i-- {
				physical = filepath.Join(physical, suffix[i])
			}
			return physical, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
		if current == filepath.Dir(current) {
			return "", fmt.Errorf("cannot resolve %s", path)
		}
		suffix = append(suffix, filepath.Base(current))
	}
}

func openRegular(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !privateOwned(info) || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return nil, fmt.Errorf("expected regular file: %s", path)
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) || !privateOwned(actual) || actual.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, fmt.Errorf("file identity changed: %s", path)
	}
	return f, nil
}

func privateOwned(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && info.Mode().Perm()&0022 == 0
}

func checkOwnedDirectory(path string) error {
	if err := checkDirectoryPath(path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || !privateOwned(info) {
		return fmt.Errorf("release store directory is not privately owned: %s", path)
	}
	return nil
}

func readBounded(path string, limit int64) ([]byte, error) {
	f, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("file exceeds limit: %s", path)
	}
	return b, nil
}

func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func writeNewFile(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func (s Store) layoutDirs() []string {
	return []string{
		filepath.Join(s.Root, "global"), filepath.Join(s.Root, "global", "packages"),
		s.BinPath(), s.retiredDir(), s.leasesDir(),
		filepath.Join(s.Root, "archives"), filepath.Join(s.Root, "archives", "sha256"), filepath.Join(s.Root, "staging"),
	}
}

// Inspect reports absence without initializing anything. A nonempty or
// incomplete unowned store is an error rather than an empty inventory.
func (s Store) Inspect() (bool, error) {
	if err := s.validateRoot(); err != nil {
		return false, err
	}
	if _, err := os.Lstat(s.Root); os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if err := checkOwnedDirectory(s.Root); err != nil {
		return false, err
	}
	marker, err := readBounded(filepath.Join(s.Root, markerName), 256)
	if err != nil {
		return false, fmt.Errorf("release store ownership: %w", err)
	}
	if string(marker) != markerContents {
		return false, errors.New("unrecognized release store marker")
	}
	for _, dir := range s.layoutDirs() {
		if err := checkOwnedDirectory(dir); err != nil {
			return false, fmt.Errorf("incomplete release store: %w", err)
		}
	}
	return true, nil
}

// Init provisions an absent private store. It refuses to claim an existing
// unowned directory, even when empty. A marked incomplete store is repairable
// by recreating only the known empty directories.
func (s Store) Init() error {
	if err := s.validateRoot(); err != nil {
		return err
	}
	_, err := os.Lstat(s.Root)
	if os.IsNotExist(err) {
		if err = os.MkdirAll(filepath.Dir(s.Root), 0700); err != nil {
			return err
		}
		if err = s.validateRoot(); err != nil {
			return err
		}
		if err = os.Mkdir(s.Root, 0700); err != nil {
			return err
		}
		if err = writeNewFile(filepath.Join(s.Root, markerName), []byte(markerContents), 0600); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := checkOwnedDirectory(s.Root); err != nil {
		return err
	}
	marker, err := readBounded(filepath.Join(s.Root, markerName), 256)
	if err != nil {
		return fmt.Errorf("release store ownership: %w", err)
	}
	if string(marker) != markerContents {
		return errors.New("unrecognized release store marker")
	}
	for _, dir := range s.layoutDirs() {
		if err := checkDirectoryPath(dir); err != nil {
			return err
		}
		if err := os.Mkdir(dir, 0700); err != nil && !os.IsExist(err) {
			return err
		}
		if err := checkOwnedDirectory(dir); err != nil {
			return err
		}
	}
	_, err = s.Inspect()
	return err
}

func key(data []byte) string                        { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }
func generationKey(r githubrelease.Resolved) string { b, _ := json.Marshal(r); return key(b) }
func (s Store) generation(r githubrelease.Resolved) string {
	return filepath.Join(s.Root, "global", "packages", key([]byte(r.Repo)), generationKey(r))
}

func hashFile(path string, max int64) (FileRecord, error) {
	f, err := openRegular(path)
	if err != nil {
		return FileRecord{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return FileRecord{}, err
	}
	if info.Size() < 0 || info.Size() > max || info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return FileRecord{}, fmt.Errorf("unsupported file size or mode: %s", path)
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, max+1))
	if err != nil {
		return FileRecord{}, err
	}
	final, err := f.Stat()
	current, pathErr := os.Lstat(path)
	if err != nil || pathErr != nil || !os.SameFile(info, current) || !privateOwned(final) || final.Sys().(*syscall.Stat_t).Nlink != 1 || n != info.Size() || final.Size() != info.Size() || final.Mode() != info.Mode() || !final.ModTime().Equal(info.ModTime()) {
		return FileRecord{}, fmt.Errorf("file changed while hashing: %s", path)
	}
	return FileRecord{SHA256: hex.EncodeToString(h.Sum(nil)), Size: n, Mode: uint32(info.Mode().Perm())}, nil
}

func scanPayload(root string) (map[string]FileRecord, []string, error) {
	if err := checkOwnedDirectory(root); err != nil {
		return nil, nil, err
	}
	files := map[string]FileRecord{}
	dirs := []string{}
	var total int64
	count := 0
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		count++
		if count > maxPayloadFiles {
			return errors.New("payload exceeds file count limit")
		}
		if d.IsDir() {
			if err := checkOwnedDirectory(path); err != nil {
				return err
			}
			if path != root {
				rel, err := filepath.Rel(root, path)
				if err != nil {
					return err
				}
				dirs = append(dirs, filepath.ToSlash(rel))
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("unexpected payload file type: %s", path)
		}
		record, err := hashFile(path, maxPayloadBytes-total)
		if err != nil {
			return err
		}
		total += record.Size
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = record
		return nil
	})
	return files, dirs, err
}

// Verify establishes that a particular staged generation exactly matches its
// receipt and resolved package identity. It never activates or repairs files.
func (s Store) Verify(r githubrelease.Resolved) (Receipt, error) {
	if err := r.Validate(); err != nil {
		return Receipt{}, err
	}
	ready, err := s.Inspect()
	if err != nil {
		return Receipt{}, err
	}
	if !ready {
		return Receipt{}, os.ErrNotExist
	}
	generation := s.generation(r)
	if err := checkOwnedDirectory(generation); err != nil {
		return Receipt{}, err
	}
	if err := checkOwnedDirectory(filepath.Dir(generation)); err != nil {
		return Receipt{}, err
	}
	entries, err := os.ReadDir(generation)
	if err != nil {
		return Receipt{}, err
	}
	if len(entries) != 2 || entries[0].Name() != "payload" || entries[1].Name() != "receipt.json" {
		return Receipt{}, errors.New("release generation contains unexpected entries")
	}
	b, err := readBounded(filepath.Join(generation, "receipt.json"), maxReceiptBytes)
	if err != nil {
		return Receipt{}, err
	}
	var receipt Receipt
	if err = json.Unmarshal(b, &receipt); err != nil {
		return Receipt{}, fmt.Errorf("invalid receipt: %w", err)
	}
	if receipt.Schema != 1 || !reflect.DeepEqual(receipt.Release, r) {
		return Receipt{}, errors.New("release receipt identity mismatch")
	}
	payload := filepath.Join(generation, "payload")
	files, dirs, err := scanPayload(payload)
	if err != nil {
		return Receipt{}, err
	}
	if !reflect.DeepEqual(files, receipt.Files) || !reflect.DeepEqual(dirs, receipt.Dirs) {
		return Receipt{}, errors.New("release payload differs from receipt")
	}
	if err = archive.VerifyExports(payload, r.Bins); err != nil {
		return Receipt{}, err
	}
	return receipt, nil
}

func verifyArchive(path string, r githubrelease.Resolved) error {
	f, err := openRegular(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return verifyOpenedArchive(f, r)
}

func verifyOpenedArchive(f *os.File, r githubrelease.Resolved) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !privateOwned(info) || info.Sys().(*syscall.Stat_t).Nlink != 1 || info.Size() != r.Size {
		return errors.New("archive size or ownership differs from lock")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(f, 0, r.Size))
	if err != nil {
		return err
	}
	final, err := f.Stat()
	if err != nil || final.Size() != info.Size() || !final.ModTime().Equal(info.ModTime()) || n != r.Size || hex.EncodeToString(h.Sum(nil)) != r.SHA256 {
		return errors.New("archive size or SHA-256 differs from lock")
	}
	return nil
}

type boundedWriter struct {
	writer    io.Writer
	remaining int64
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, errors.New("download exceeds locked asset size")
	}
	n, err := w.writer.Write(p)
	w.remaining -= int64(n)
	return n, err
}

func syncPayload(root string) error {
	var directories []string
	err := filepath.WalkDir(root, func(path string, info os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			directories = append(directories, path)
			return nil
		}
		f, err := openRegular(path)
		if err != nil {
			return err
		}
		return errors.Join(f.Sync(), f.Close())
	})
	if err != nil {
		return err
	}
	for i := len(directories) - 1; i >= 0; i-- {
		if err := syncDir(directories[i]); err != nil {
			return err
		}
	}
	return nil
}

func (s Store) cachedArchive(ctx context.Context, r githubrelease.Resolved, download Download) (string, error) {
	dest := filepath.Join(s.Root, "archives", "sha256", r.SHA256)
	if err := verifyArchive(dest, r); err == nil {
		return dest, nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("cached archive: %w", err)
	}
	if download == nil {
		return "", errors.New("verified archive unavailable offline")
	}
	f, err := os.CreateTemp(filepath.Join(s.Root, "staging"), "download-*")
	if err != nil {
		return "", err
	}
	name := f.Name()
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return "", err
	}
	published := false
	defer func() {
		if !published {
			if current, err := os.Lstat(name); err == nil && os.SameFile(info, current) {
				_ = os.Remove(name)
			}
		}
	}()
	err = download(ctx, r, &boundedWriter{writer: f, remaining: r.Size})
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return "", err
	}
	if err = verifyArchive(name, r); err != nil {
		return "", err
	}
	if err = renameNoReplace(name, dest); err != nil {
		return "", err
	}
	published = true
	if err = syncDir(filepath.Dir(dest)); err != nil {
		return "", err
	}
	if err = syncDir(filepath.Dir(name)); err != nil {
		return "", err
	}
	return dest, nil
}

// Stage installs an immutable payload generation after independently verifying
// the asset digest and its executable exports. It does not publish command
// links, declare ownership in a manifest, or mutate any native package store.
func (s Store) Stage(ctx context.Context, r githubrelease.Resolved, download Download) (Receipt, error) {
	if err := ctx.Err(); err != nil {
		return Receipt{}, err
	}
	if err := r.Validate(); err != nil {
		return Receipt{}, err
	}
	if err := s.Init(); err != nil {
		return Receipt{}, err
	}
	if info, err := os.Lstat(filepath.Join(s.Root, "store.lock")); err == nil {
		if !info.Mode().IsRegular() || !privateOwned(info) || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return Receipt{}, errors.New("release store lock is not privately owned")
		}
	} else if !os.IsNotExist(err) {
		return Receipt{}, err
	}
	lock, err := state.Acquire(ctx, filepath.Join(s.Root, "store.lock"))
	if err != nil {
		return Receipt{}, err
	}
	defer lock.Close()
	if ready, err := s.Inspect(); err != nil || !ready {
		return Receipt{}, errors.Join(errors.New("release store unavailable"), err)
	}
	generation := s.generation(r)
	if _, err := os.Lstat(generation); err == nil {
		return s.Verify(r)
	} else if !os.IsNotExist(err) {
		return Receipt{}, err
	}
	if err = checkDirectoryPath(filepath.Dir(generation)); err != nil {
		return Receipt{}, err
	}
	if err = os.Mkdir(filepath.Dir(generation), 0700); err != nil && !os.IsExist(err) {
		return Receipt{}, err
	}
	if err = checkOwnedDirectory(filepath.Dir(generation)); err != nil {
		return Receipt{}, err
	}
	asset, err := s.cachedArchive(ctx, r, download)
	if err != nil {
		return Receipt{}, err
	}
	staging, err := os.MkdirTemp(filepath.Join(s.Root, "staging"), "generation-*")
	if err != nil {
		return Receipt{}, err
	}
	stagingInfo, err := os.Lstat(staging)
	if err != nil {
		return Receipt{}, err
	}
	published := false
	defer func() {
		if !published {
			if current, err := os.Lstat(staging); err == nil && os.SameFile(stagingInfo, current) {
				_ = os.RemoveAll(staging)
			}
		}
	}()
	payload := filepath.Join(staging, "payload")
	if err = os.Mkdir(payload, 0700); err != nil {
		return Receipt{}, err
	}
	assetFile, err := openRegular(asset)
	if err != nil {
		return Receipt{}, err
	}
	defer assetFile.Close()
	if err = verifyOpenedArchive(assetFile, r); err != nil {
		return Receipt{}, err
	}
	if err = archive.MaterializeFile(assetFile, r.Asset, payload, r.Bins); err != nil {
		return Receipt{}, err
	}
	if err = verifyOpenedArchive(assetFile, r); err != nil {
		return Receipt{}, err
	}
	if err = syncPayload(payload); err != nil {
		return Receipt{}, err
	}
	files, dirs, err := scanPayload(payload)
	if err != nil {
		return Receipt{}, err
	}
	receipt := Receipt{Schema: 1, Release: r, Files: files, Dirs: dirs}
	b, err := json.Marshal(receipt)
	if err != nil {
		return Receipt{}, err
	}
	if err = writeNewFile(filepath.Join(staging, "receipt.json"), b, 0600); err != nil {
		return Receipt{}, err
	}
	if err = ctx.Err(); err != nil {
		return Receipt{}, err
	}
	if _, err = os.Lstat(generation); !os.IsNotExist(err) {
		return Receipt{}, fmt.Errorf("release generation appeared during staging: %s", generation)
	}
	if err = renameNoReplace(staging, generation); err != nil {
		return Receipt{}, err
	}
	published = true
	if err = syncDir(filepath.Dir(generation)); err != nil {
		return Receipt{}, err
	}
	if err = syncDir(filepath.Dir(staging)); err != nil {
		return Receipt{}, err
	}
	return s.Verify(r)
}
