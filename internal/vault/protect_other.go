//go:build !windows

package vault

import "os"

// restrictToOwner limits path to the current user: mode 0700 for a directory,
// 0600 for a file.
func restrictToOwner(path string, isDir bool) error {
	mode := os.FileMode(0o600)
	if isDir {
		mode = 0o700
	}
	return os.Chmod(path, mode)
}
