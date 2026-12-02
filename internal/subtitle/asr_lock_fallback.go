//go:build !darwin && !linux && !freebsd && !netbsd && !openbsd && !dragonfly && !windows

package subtitle

import "os"

// lockASRFlatFile is a best-effort fallback for platforms without a stdlib
// advisory file lock. In-process operations stay serialized by asrFlatOpMu and
// asrDirMu; only the cross-process half of the flat-weight protocol is
// unavailable here. The supported desktop targets (macOS, Linux, Windows) use
// kernel locks.
func lockASRFlatFile(*os.File) error { return nil }

func unlockASRFlatFile(*os.File) error { return nil }

func asrFlatLockBusy(error) bool { return false }
