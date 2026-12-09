//go:build !darwin && !linux && !freebsd && !netbsd && !openbsd && !dragonfly && !windows

package fileops

import "os"

func TryLockFileExclusive(*os.File) error { return nil }

func UnlockFile(*os.File) error { return nil }

func IsLockBusy(error) bool { return false }

func LockPath(string, bool) (func(), error) { return func() {}, nil }

func TryLockPath(string, bool) (func(), bool, error) { return func() {}, true, nil }
