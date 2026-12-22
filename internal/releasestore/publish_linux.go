package releasestore

import "golang.org/x/sys/unix"

// Keep isolated development fixtures runnable on Linux without weakening the
// exclusive publication contract.
func renameNoReplace(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
}

func swapDirectories(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_EXCHANGE)
}
