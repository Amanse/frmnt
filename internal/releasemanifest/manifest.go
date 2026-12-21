// Package releasemanifest handles the literal companion to a native Brewfile.
package releasemanifest

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"frmnt/internal/githubrelease"
	"frmnt/internal/manifest"
)

type Document struct {
	Source  []byte
	Recipes []githubrelease.Recipe
}

func Parse(source []byte) (Document, error) {
	d, err := manifest.ParseGitHub(source)
	if err != nil {
		return Document{}, err
	}
	return convert(d)
}

func Load(path string) (Document, error) {
	d, err := manifest.LoadGitHub(path)
	if err != nil {
		return Document{}, err
	}
	return convert(d)
}

func convert(d manifest.Document) (Document, error) {
	result := Document{Source: d.Source, Recipes: []githubrelease.Recipe{}}
	exports := map[string]string{}
	for _, entry := range d.Entries {
		r := githubrelease.Recipe{Repo: entry.ID.Name}
		for key, value := range entry.Options {
			if key == "bin" {
				bins, ok := value.(map[string]any)
				if !ok {
					return Document{}, fmt.Errorf("line %d: bin must be a map of command names to archive paths", entry.Line)
				}
				r.Bins = make(map[string]string, len(bins))
				for name, member := range bins {
					s, ok := member.(string)
					if !ok {
						return Document{}, fmt.Errorf("line %d: bin path for %s must be a string", entry.Line, name)
					}
					r.Bins[name] = s
				}
				continue
			}
			s, ok := value.(string)
			if !ok {
				return Document{}, fmt.Errorf("line %d: %s must be a string", entry.Line, key)
			}
			switch key {
			case "version":
				r.Version = s
			case "asset":
				r.Asset = s
			case "sha256":
				r.SHA256 = s
			case "checksums":
				r.Checksums = s
			default:
				return Document{}, fmt.Errorf("line %d: unsupported option %q", entry.Line, key)
			}
		}
		r, err := r.Normalized()
		if err != nil {
			return Document{}, fmt.Errorf("line %d: %w", entry.Line, err)
		}
		for name := range r.Bins {
			folded := strings.ToLower(name)
			if previous, ok := exports[folded]; ok {
				return Document{}, fmt.Errorf("line %d: command %s is already exported by %s", entry.Line, name, previous)
			}
			exports[folded] = r.Repo
		}
		result.Recipes = append(result.Recipes, r)
	}
	return result, nil
}

// CompanionPath derives the companion alongside the actual Brewfile target, so
// installing to a Stow-managed dotfile writes next to the native manifest. A
// missing ordinary Brewfile is allowed; a dangling symlink is an error.
func CompanionPath(brewfile, override string) (string, error) {
	path, err := resolveManifestPath(brewfile)
	if err != nil {
		return "", err
	}
	companion := path + ".frmnt"
	if override != "" {
		companion = override
	}
	companion, err = resolveManifestPath(companion)
	if err != nil {
		return "", err
	}
	nativeInfo, nativeErr := os.Stat(path)
	companionInfo, companionErr := os.Stat(companion)
	if companion == path || (nativeErr == nil && companionErr == nil && os.SameFile(nativeInfo, companionInfo)) {
		return "", errors.New("GitHub companion aliases native Brewfile")
	}
	return companion, nil
}

func resolveManifestPath(path string) (string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsRune(path, '\x00') || path == string(filepath.Separator) {
		return "", fmt.Errorf("invalid manifest path %q", path)
	}
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			path, err = filepath.EvalSymlinks(path)
			if err != nil {
				return "", fmt.Errorf("resolve manifest symlink: %w", err)
			}
		}
		info, err = os.Stat(path)
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("manifest is not a regular file")
		}
		return filepath.EvalSymlinks(path)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// Resolve every existing ancestor of a missing file, including a symlink
	// above a missing directory. Do not mistake a dangling link for absence.
	var suffix []string
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err == nil {
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", err
			}
			info, err = os.Stat(resolved)
			if err != nil {
				return "", err
			}
			if !info.IsDir() {
				return "", fmt.Errorf("manifest ancestor is not a directory")
			}
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(current) == current {
			return "", err
		}
		suffix = append(suffix, filepath.Base(current))
	}
}

func LockPath(companion string) string { return companion + ".lock" }

// Add returns new source bytes with a single declaration appended. A changed
// recipe for an existing repository requires an explicit edit rather than a
// silent replacement of the user's intent.
func (d Document) Add(recipe githubrelease.Recipe) ([]byte, error) {
	r, err := recipe.Normalized()
	if err != nil {
		return nil, err
	}
	fingerprint, err := r.Fingerprint()
	if err != nil {
		return nil, err
	}
	for _, previous := range d.Recipes {
		if previous.Repo != r.Repo {
			continue
		}
		old, err := previous.Fingerprint()
		if err != nil {
			return nil, err
		}
		if old != fingerprint {
			return nil, fmt.Errorf("conflicting recipe for %s; edit the existing declaration", r.Repo)
		}
		return bytes.Clone(d.Source), nil
	}
	line := "github " + quote(r.Repo) + ", version: " + quote(r.Version) + ", asset: " + quote(r.Asset)
	if r.SHA256 != "" {
		line += ", sha256: " + quote(r.SHA256)
	}
	if r.Checksums != "" {
		line += ", checksums: " + quote(r.Checksums)
	}
	names := make([]string, 0, len(r.Bins))
	for name := range r.Bins {
		names = append(names, name)
	}
	sort.Strings(names)
	bins := make([]string, 0, len(names))
	for _, name := range names {
		bins = append(bins, quote(name)+" => "+quote(r.Bins[name]))
	}
	line += ", bin: { " + strings.Join(bins, ", ") + " }"
	nl := "\n"
	if bytes.Contains(d.Source, []byte("\r\n")) {
		nl = "\r\n"
	}
	after := bytes.Clone(d.Source)
	if len(after) > 0 && after[len(after)-1] != '\n' {
		after = append(after, nl...)
	}
	after = append(after, line+nl...)
	if _, err := Parse(after); err != nil {
		return nil, err
	}
	return after, nil
}

func quote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'"
}

func (d Document) Remove(repo string) ([]byte, error) {
	repo, err := githubrelease.CanonicalRepo(repo)
	if err != nil {
		return nil, err
	}
	raw, err := manifest.ParseGitHub(d.Source)
	if err != nil {
		return nil, err
	}
	return raw.RemoveGitHub(repo)
}

// Write validates the new companion and uses the native guarded atomic write
// implementation, including exact matching of previous content.
func Write(path string, before, after []byte) error {
	if _, err := Parse(after); err != nil {
		return err
	}
	return manifest.Write(path, before, after)
}
