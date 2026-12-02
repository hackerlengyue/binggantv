//go:build !darwin && !linux && !freebsd && !netbsd && !openbsd && !dragonfly && !windows

package subtitle

import "os"

// asrFileIdentity is unavailable on platforms without a portable file identity
// pair. Callers treat an invalid identity as "cannot verify" and fail closed;
// the metadata and SHA-256 checks still apply.
type asrFileIdentity struct {
	volume uint64
	index  uint64
	valid  bool
}

func asrFileIdentityOf(string, os.FileInfo) asrFileIdentity {
	return asrFileIdentity{}
}
