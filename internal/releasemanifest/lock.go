package releasemanifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"syscall"

	"frmnt/internal/githubrelease"
	"frmnt/internal/manifest"
)

const lockSchema = 1
const lockPlatform = "darwin/arm64"
const maxLockSize = 16 << 20

type Lock struct {
	Schema   int                      `json:"schema"`
	Platform string                   `json:"platform"`
	Packages []githubrelease.Resolved `json:"packages"`
}

func ParseLock(source []byte) (Lock, error) {
	if len(source) > maxLockSize {
		return Lock{}, errors.New("release lock exceeds size limit")
	}
	if err := rejectDuplicateJSONKeys(json.NewDecoder(bytes.NewReader(source)), 0); err != nil {
		return Lock{}, fmt.Errorf("invalid release lock: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(source))
	decoder.DisallowUnknownFields()
	var lock Lock
	if err := decoder.Decode(&lock); err != nil {
		return Lock{}, err
	}
	var rest any
	if err := decoder.Decode(&rest); !errors.Is(err, io.EOF) {
		return Lock{}, errors.New("release lock must contain exactly one JSON object")
	}
	if lock.Schema != lockSchema || lock.Platform != lockPlatform || lock.Packages == nil {
		return Lock{}, errors.New("unsupported release lock schema, platform or missing packages")
	}
	if err := lock.validate(); err != nil {
		return Lock{}, err
	}
	return lock, nil
}

func LoadLock(path string) (Lock, error) {
	source, err := ReadLock(path)
	if err != nil {
		return Lock{}, err
	}
	return ParseLock(source)
}

// ReadLock returns the exact bytes used for a guarded lockfile update.
func ReadLock(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxLockSize {
		return nil, errors.New("release lock must be a bounded regular file")
	}
	source, err := io.ReadAll(io.LimitReader(f, maxLockSize+1))
	if err != nil {
		return nil, err
	}
	if len(source) > maxLockSize {
		return nil, errors.New("release lock exceeds size limit")
	}
	return source, nil
}

func (l Lock) validate() error {
	seen := make(map[string]bool, len(l.Packages))
	for _, r := range l.Packages {
		if err := r.Validate(); err != nil {
			return err
		}
		if seen[r.Repo] {
			return fmt.Errorf("duplicate release lock entry %s", r.Repo)
		}
		seen[r.Repo] = true
	}
	return nil
}

func (l Lock) Bytes() ([]byte, error) {
	if l.Schema == 0 {
		l.Schema = lockSchema
	}
	if l.Platform == "" {
		l.Platform = lockPlatform
	}
	if l.Schema != lockSchema || l.Platform != lockPlatform {
		return nil, errors.New("unsupported release lock schema or platform")
	}
	if err := l.validate(); err != nil {
		return nil, err
	}
	l.Packages = append([]githubrelease.Resolved{}, l.Packages...)
	sort.Slice(l.Packages, func(i, j int) bool { return l.Packages[i].Repo < l.Packages[j].Repo })
	b, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func (l Lock) Find(repo string) (*githubrelease.Resolved, bool) {
	name, err := githubrelease.CanonicalRepo(repo)
	if err != nil {
		return nil, false
	}
	for _, r := range l.Packages {
		if r.Repo == name {
			return &r, true
		}
	}
	return nil, false
}

func (l *Lock) Set(r githubrelease.Resolved) error {
	if err := r.Validate(); err != nil {
		return err
	}
	for i := range l.Packages {
		if l.Packages[i].Repo == r.Repo {
			previous := l.Packages[i]
			if previous.RepositoryID != r.RepositoryID {
				return errors.New("locked repository identity changed")
			}
			if previous.Tag == r.Tag && (previous.ReleaseID != r.ReleaseID || previous.AssetID != r.AssetID || previous.Asset != r.Asset || previous.Size != r.Size || previous.SHA256 != r.SHA256) {
				return errors.New("locked release asset changed at the same tag")
			}
			l.Packages[i] = r
			return nil
		}
	}
	l.Packages = append(l.Packages, r)
	return nil
}

func (l *Lock) Remove(repo string) {
	name, err := githubrelease.CanonicalRepo(repo)
	if err != nil {
		return
	}
	for i, r := range l.Packages {
		if r.Repo == name {
			l.Packages = append(l.Packages[:i], l.Packages[i+1:]...)
			return
		}
	}
}

func WriteLock(path string, before, after []byte) error {
	if _, err := ParseLock(after); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return errors.New("release lock must be a regular file, not a symlink")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return manifest.Write(path, before, after)
}

// rejectDuplicateJSONKeys rejects ambiguous object keys before the typed
// decode. Bound nesting even for malformed input to avoid stack growth.
func rejectDuplicateJSONKeys(decoder *json.Decoder, depth int) error {
	if depth > 32 {
		return errors.New("lock nesting exceeds limit")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || seen[strings.ToLower(name)] {
				return fmt.Errorf("invalid or duplicate JSON field %q", name)
			}
			seen[strings.ToLower(name)] = true
			if err := rejectDuplicateJSONKeys(decoder, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for decoder.More() {
			if err := rejectDuplicateJSONKeys(decoder, depth+1); err != nil {
				return err
			}
		}
	default:
		return errors.New("unexpected JSON delimiter")
	}
	_, err = decoder.Token()
	return err
}
