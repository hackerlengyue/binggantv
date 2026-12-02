//go:build !darwin && !linux && !windows

package subtitle

import (
	"errors"
	"os"
)

// renameNoReplace is the checked fallback for platforms without an atomic
// no-replace rename in the standard library. It narrows the TOCTOU window but
// cannot close it; the supported desktop targets use the atomic primitives.
func renameNoReplace(src, dst string) error {
	if _, err := os.Lstat(dst); err == nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(src, dst)
}
