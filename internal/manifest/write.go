package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Write replaces the resolved regular file atomically. A nil before denotes
// creation of an absent path. Existing files must match before exactly.
// The byte-only API cannot detect a same-content symlink retarget between
// Load and Write. Identity is checked throughout the Write operation itself.
// An uncooperative writer can still race the final check and rename.
func Write(path string, before, after []byte) error {
	if path == "" {
		return fmt.Errorf("empty manifest path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	linkInfo, err := os.Lstat(abs)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !exists && before != nil {
		return fmt.Errorf("manifest disappeared")
	}
	target := abs
	var original os.FileInfo
	mode := os.FileMode(0600)
	if exists {
		if before == nil {
			return fmt.Errorf("manifest already exists")
		}
		target, err = filepath.EvalSymlinks(abs)
		if err != nil {
			return fmt.Errorf("resolve manifest: %w", err)
		}
		original, err = os.Stat(target)
		if err != nil {
			return err
		}
		if !original.Mode().IsRegular() {
			return fmt.Errorf("manifest is not a regular file")
		}
		mode = original.Mode().Perm()
		if err = checkContent(target, original, before); err != nil {
			return err
		}
		if bytes.Equal(before, after) {
			return nil
		}
	}
	f, err := os.CreateTemp(filepath.Dir(target), ".frmnt-manifest-*")
	if err != nil {
		return err
	}
	temp := f.Name()
	defer os.Remove(temp)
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
	if !exists {
		// Link publishes without overwriting a file created after the initial check.
		if err = os.Link(temp, target); err != nil {
			return fmt.Errorf("create manifest: %w", err)
		}
		return syncDir(filepath.Dir(target))
	}
	currentLink, err := os.Lstat(abs)
	if err != nil || !os.SameFile(linkInfo, currentLink) {
		return fmt.Errorf("manifest path changed")
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil || resolved != target {
		return fmt.Errorf("manifest link changed")
	}
	if err = checkContent(target, original, before); err != nil {
		return err
	}
	if err = os.Rename(temp, target); err != nil {
		return err
	}
	return syncDir(filepath.Dir(target))
}
func checkContent(path string, original os.FileInfo, before []byte) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, original) {
		return fmt.Errorf("manifest identity changed")
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(len(before))+1))
	if err != nil {
		return err
	}
	current, err := os.Stat(path)
	if err != nil || !os.SameFile(current, original) {
		return fmt.Errorf("manifest identity changed")
	}
	if !bytes.Equal(b, before) {
		return fmt.Errorf("manifest content changed")
	}
	return nil
}
func syncDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
