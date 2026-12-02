//go:build darwin || linux || freebsd || netbsd || openbsd || dragonfly

package subtitle

import (
	"os"
	"syscall"
)

// asrFileIdentity is the identity the kernel assigns to one filesystem object,
// independent of its path. A replacement file created with identical bytes,
// permissions and modification time still has a different inode, so comparing
// this identity is the only reliable way to tell a fresh install apart from the
// occupant a deletion marker or publication journal was written for.
type asrFileIdentity struct {
	volume uint64
	index  uint64
	valid  bool
}

// asrFileIdentityOf reads the identity of path from its stat data. On Unix the
// device number and inode are already part of Lstat's result, so no extra
// syscall is needed.
func asrFileIdentityOf(_ string, info os.FileInfo) asrFileIdentity {
	if info == nil {
		return asrFileIdentity{}
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return asrFileIdentity{}
	}
	return asrFileIdentity{volume: uint64(st.Dev), index: uint64(st.Ino), valid: true}
}
