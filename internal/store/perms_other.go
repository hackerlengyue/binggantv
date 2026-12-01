//go:build !windows

package store

import "os"

// CreatePrivateExportTemp creates an owner-only staging file for an export.
func CreatePrivateExportTemp(dir string) (*os.File, error) {
	return os.CreateTemp(dir, ".kankan-export-*.tmp")
}

// restrictPathToCurrentUser is the non-Windows half of the store's privacy guarantee. The
// 0700 directory and 0600 file modes applied by privateDBDir, privateDBFile and
// writeFileAtomic already deny every account but the owner, so there is no second mechanism
// to apply and this is a deliberate no-op. Callers therefore need no build tags of their own.
func restrictPathToCurrentUser(path string, isDir bool) error {
	_, _ = path, isDir
	return nil
}

// RestrictFileToCurrentUser mirrors the Windows owner-only DACL for owner-only export paths.
// On Unix the 0600 mode the caller already set is the enforcement, so it does nothing.
func RestrictFileToCurrentUser(path string) error {
	return restrictPathToCurrentUser(path, false)
}

func validWindowsDatabasePath(string) bool { return true }
