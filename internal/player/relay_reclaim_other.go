//go:build !darwin && !linux && !freebsd && !netbsd && !openbsd && !dragonfly && !windows

package player

import (
	"context"
	"os"
)

const (
	ffmpegHLSLocksSupported = false
	ffmpegHLSLockOpenFlags  = 0
)

func lockNamespaceMutation(_ context.Context, _ *os.Root) (func(), error) {
	return nil, errUnsupportedReclaimPlatform
}

func ffmpegHLSNamespaceName() (string, error) {
	return "", errUnsupportedReclaimPlatform
}

func isLockContentionErr(error) bool { return false }

func isSymlinkOpenErr(error) bool { return false }

func verifyTrustedTempBaseDir(_ *os.Root, _ bool) error {
	return errUnsupportedReclaimPlatform
}

func createPrivateDirAt(_ *os.Root, _ string) error {
	return errUnsupportedReclaimPlatform
}

func createPrivateMarkerFile(_ *os.Root, _, _ string) error {
	return errUnsupportedReclaimPlatform
}

func verifyPrivateNamespaceDir(_ *os.File, _ os.FileInfo) error {
	return errUnsupportedReclaimPlatform
}

func openNewFFmpegHLSLockFile(_ *os.Root, _ string) (*os.File, error) {
	return nil, errUnsupportedReclaimPlatform
}

func openExistingFFmpegHLSLockFile(_ *os.Root, _ string) (*os.File, error) {
	return nil, errUnsupportedReclaimPlatform
}

func deleteLockedFileByHandle(_ context.Context, _ *os.Root, _ string, _ *os.File) error {
	return errUnsupportedReclaimPlatform
}

type pinnedSessionDir struct{}

func createPinnedStageDir(_ context.Context, _ *os.Root, _ string) (*pinnedSessionDir, error) {
	return nil, errUnsupportedReclaimPlatform
}

func openPinnedSessionDir(_ *os.Root, _ string) (*pinnedSessionDir, error) {
	return nil, errUnsupportedReclaimPlatform
}

func (d *pinnedSessionDir) Info() os.FileInfo { return nil }

func (d *pinnedSessionDir) DirID() string { return "" }

func (d *pinnedSessionDir) LegacyDirID() string { return "" }

func (d *pinnedSessionDir) MatchesLegacyDirID(_ string) bool { return false }

func (d *pinnedSessionDir) HasPersistentGen() bool { return false }

func (d *pinnedSessionDir) Close() error { return nil }

func (d *pinnedSessionDir) ListNames(_ int, _ bool) ([]string, bool, error) {
	return nil, true, errUnsupportedReclaimPlatform
}

func (d *pinnedSessionDir) IsStrictlyEmpty() (bool, bool) { return false, true }

func (d *pinnedSessionDir) VerifyMarkerNonce(_ string) (bool, bool) { return false, false }

func (d *pinnedSessionDir) VerifyChildRegularOwned(_ string) (bool, bool) { return false, false }

func (d *pinnedSessionDir) RemoveChildFile(_ context.Context, _ *os.Root, _ string) error {
	return errUnsupportedReclaimPlatform
}

func (d *pinnedSessionDir) RenameSelfNoReplaceLocked(_ *os.Root, _, _ string) error {
	return errUnsupportedReclaimPlatform
}

func (d *pinnedSessionDir) RenameSelfNoReplace(_ context.Context, _ *os.Root, _, _ string) error {
	return errUnsupportedReclaimPlatform
}

func (d *pinnedSessionDir) DeleteSelf(_ context.Context, _ *os.Root, _ string) error {
	return errUnsupportedReclaimPlatform
}

func tryLockFFmpegHLSFile(*os.File) error { return errUnsupportedReclaimPlatform }

func unlockFFmpegHLSFile(*os.File) error { return errUnsupportedReclaimPlatform }

func isFileInfoOwnedByCurrentUser(_ os.FileInfo) bool { return false }

func verifyRegularFileHandleOwnedByCurrentUser(_ *os.File) bool { return false }

func renameNoReplaceAt(_ *os.Root, _, _ string) error {
	return errUnsupportedReclaimPlatform
}

func renameNoReplaceIntoDir(_ *os.Root, _ string, _ *pinnedSessionDir, _ string) error {
	return errUnsupportedReclaimPlatform
}

func removeDirOnlyAt(_ *os.Root, _ string) error {
	return errUnsupportedReclaimPlatform
}

func removeFileOnlyAt(_ *os.Root, _ string) error {
	return errUnsupportedReclaimPlatform
}
