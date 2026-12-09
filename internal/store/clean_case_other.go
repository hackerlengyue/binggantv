//go:build !darwin && !windows

package store

import "path/filepath"

func dirIsCaseInsensitive(_ string) bool {
	return false
}

func dirIsNFDInsensitive(_ string) bool {
	return false
}

func canonicalOnDiskBase(dbPath string) string {
	return filepath.Base(dbPath)
}
