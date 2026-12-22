// Package shim manages explicitly installed, standalone frmnt command shims.
package shim

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"frmnt/internal/model"
)

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

func validPath(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p && !strings.ContainsAny(p, "\x00\r\n")
}

func directory(dir string) error {
	if !validPath(dir) || dir == string(filepath.Separator) {
		return fmt.Errorf("unsafe shim directory %q", dir)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if resolved != dir {
		return fmt.Errorf("shim directory contains symlinks: %s", dir)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("unsafe shim directory %s", dir)
	}
	return nil
}

func content(name, executable string, backend model.Backend) ([]byte, error) {
	if name != "brew" && name != "malt" {
		return nil, fmt.Errorf("unsupported shim name %q", name)
	}
	if backend != model.Homebrew && backend != model.Malt || name == "malt" && backend != model.Malt {
		return nil, fmt.Errorf("invalid backend %q for %s", backend, name)
	}
	if !validPath(executable) {
		return nil, fmt.Errorf("unsafe executable %q", executable)
	}
	return []byte("#!/bin/sh\n# frmnt-owned shim v1\nexec " + quote(executable) + " --backend " + string(backend) + " \"$@\"\n"), nil
}

// matches checks the file without following symlinks. A foreign file is never replaced.
func matches(path string, expected []byte) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0755 {
		return false, fmt.Errorf("refusing unmanaged shim %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return false, fmt.Errorf("shim changed during inspection: %s", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(expected))+1))
	if err != nil {
		return false, err
	}
	if !bytes.Equal(data, expected) {
		return false, fmt.Errorf("refusing unmanaged shim %s", path)
	}
	return true, nil
}

// Install creates a shim in an existing private directory. Existing files are never overwritten.
func Install(dir, name, executable string, backend model.Backend) (string, error) {
	data, err := content(name, executable, backend)
	if err != nil {
		return "", err
	}
	if err = directory(dir); err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if path == executable {
		return "", fmt.Errorf("shim cannot invoke itself")
	}
	if ok, err := matches(path, data); err != nil || ok {
		return path, err
	}
	f, err := os.CreateTemp(dir, ".frmnt-shim-")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(0755)
	}
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if err = os.Link(tmp, path); err != nil {
		return "", fmt.Errorf("create shim without overwrite: %w", err)
	}
	return path, nil
}

// Remove removes only an exact match for the specified generated shim.
func Remove(dir, name, executable string, backend model.Backend) error {
	data, err := content(name, executable, backend)
	if err != nil {
		return err
	}
	if err = directory(dir); err != nil {
		return err
	}
	path := filepath.Join(dir, name)
	ok, err := matches(path, data)
	if err != nil || !ok {
		return err
	}
	return os.Remove(path)
}

// Owned performs a read-only exact-content check. Foreign shims, including
// existing Malt shims, are never treated as frmnt-owned.
func Owned(dir, name, executable string, backend model.Backend) (bool, error) {
	expected, err := content(name, executable, backend)
	if err != nil {
		return false, err
	}
	if err = directory(dir); err != nil {
		return false, err
	}
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0755 {
		return false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return false, fmt.Errorf("shim changed during inspection: %s", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(len(expected))+1))
	if err != nil {
		return false, err
	}
	return bytes.Equal(data, expected), nil
}

// Env returns a shell command to prepend the shim directory to PATH for this shell.
func Env(dir string) (string, error) {
	if strings.Contains(dir, ":") {
		return "", fmt.Errorf("directory contains PATH separator")
	}
	if err := directory(dir); err != nil {
		return "", err
	}
	return "export PATH=" + quote(dir) + ":\"$PATH\"", nil
}

// PrepareDirectory creates only missing private path components and refuses symlink traversal.
func PrepareDirectory(dir string) error {
	if !validPath(dir) || dir == string(filepath.Separator) {
		return fmt.Errorf("unsafe shim directory %q", dir)
	}
	var missing []string
	at := dir
	for {
		fi, err := os.Lstat(at)
		if err == nil {
			if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("unsafe directory %s", at)
			}
			real, e := filepath.EvalSymlinks(at)
			if e != nil || real != at {
				return fmt.Errorf("shim directory traverses symlink: %s", at)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		missing = append(missing, at)
		next := filepath.Dir(at)
		if next == at {
			return err
		}
		at = next
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := directory(missing[i]); err != nil {
			return err
		}
	}
	return directory(dir)
}
