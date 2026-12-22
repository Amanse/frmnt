package releasestore

import "golang.org/x/sys/unix"

// Publish without replacing an unrelated target, even if it appeared after a
// preflight check. The target platform is Apple Silicon macOS.
func renameNoReplace(from, to string) error {
	return unix.RenamexNp(from, to, unix.RENAME_EXCL)
}

func swapDirectories(from, to string) error { return unix.RenamexNp(from, to, unix.RENAME_SWAP) }
