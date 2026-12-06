//go:build windows

package player

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	ffmpegHLSLocksSupported = true
	ffmpegHLSLockOpenFlags  = 0

	winFileDeleteChild                        uint32 = 0x00000040
	winFileDispositionDelete                  uint32 = 0x00000001
	winFileDispositionPOSIXSemantics          uint32 = 0x00000002
	winFileDispositionIgnoreReadonlyAttribute uint32 = 0x00000010
	winNtFileRenameInformation                uint32 = 10

	// Well-known SID for NT SERVICE\TrustedInstaller, which owns C:\ on Windows 10/11.
	winTrustedInstallerSIDString = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
)

type winFileRenameInformation struct {
	ReplaceIfExists byte
	RootDirectory   windows.Handle
	FileNameLength  uint32
	FileName        [windows.MAX_PATH]uint16
}

type winFileFullDirInfo struct {
	NextEntryOffset uint32
	FileIndex       uint32
	CreationTime    windows.Filetime
	LastAccessTime  windows.Filetime
	LastWriteTime   windows.Filetime
	ChangeTime      windows.Filetime
	EndOfFile       uint64
	AllocationSize  uint64
	FileAttributes  uint32
	FileNameLength  uint32
	EaSize          uint32
	FileName        [1]uint16
}

// lockNamespaceMutation is a no-op on Windows because lock-file, rename, and
// directory deletions act directly on verified kernel handles via
// NtSetInformationFile / SetFileInformationByHandle rather than re-resolving
// pathnames.
func lockNamespaceMutation(_ context.Context, _ *os.Root) (func(), error) {
	return func() {}, nil
}

func isLockContentionErr(err error) bool {
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}

func isSymlinkOpenErr(err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, windows.ERROR_CANT_ACCESS_FILE)
}

type winTokenOwner struct {
	Owner *windows.SID
}

func currentWindowsUserSID() (*windows.SID, error) {
	tok := windows.GetCurrentProcessToken()
	tokUser, err := tok.GetTokenUser()
	if err != nil {
		return nil, err
	}
	if tokUser == nil || tokUser.User.Sid == nil || !tokUser.User.Sid.IsValid() {
		return nil, errors.New("current process user SID unavailable")
	}
	return tokUser.User.Sid.Copy()
}

// currentWindowsTokenOwnerSID returns the current process token's default owner
// SID (TokenOwner). For standard users this equals TokenUser; for elevated
// Administrators Windows sets TokenOwner to BUILTIN\Administrators, which is
// the owner stamped onto files/directories created by os.Mkdir, os.Create, and
// child processes like ffmpeg.exe.
func currentWindowsTokenOwnerSID() *windows.SID {
	tok := windows.GetCurrentProcessToken()
	var needed uint32
	_ = windows.GetTokenInformation(tok, windows.TokenOwner, nil, 0, &needed)
	if needed < uint32(unsafe.Sizeof(winTokenOwner{})) {
		return nil
	}
	rawBuf := make([]uint64, (int(needed)+7)/8)
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&rawBuf[0])), len(rawBuf)*8)
	if err := windows.GetTokenInformation(tok, windows.TokenOwner, &buf[0], uint32(len(buf)), &needed); err != nil {
		return nil
	}
	to := (*winTokenOwner)(unsafe.Pointer(&buf[0]))
	if to == nil || to.Owner == nil || !to.Owner.IsValid() {
		return nil
	}
	copied, err := to.Owner.Copy()
	runtime.KeepAlive(rawBuf)
	if err != nil {
		return nil
	}
	return copied
}

func isWindowsOwnerSIDAccepted(owner, userSID *windows.SID) bool {
	if owner == nil || !owner.IsValid() || userSID == nil || !userSID.IsValid() {
		return false
	}
	if owner.Equals(userSID) {
		return true
	}
	if tokenOwnerSID := currentWindowsTokenOwnerSID(); tokenOwnerSID != nil && owner.Equals(tokenOwnerSID) {
		return true
	}
	return false
}

func ownerOnlyWindowsSD(userSID *windows.SID, isDir bool) (*windows.SECURITY_DESCRIPTOR, error) {
	sidStr := userSID.String()
	aceFlags := ""
	if isDir {
		aceFlags = "OICI"
	}
	sddl := "O:" + sidStr + "D:P(A;" + aceFlags + ";GA;;;" + sidStr + ")(A;" + aceFlags + ";GA;;;SY)"
	return windows.SecurityDescriptorFromString(sddl)
}

func ffmpegHLSNamespaceName() (string, error) {
	userSID, err := currentWindowsUserSID()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(userSID.String()))
	return "kankan-relay-s" + hex.EncodeToString(sum[:8]), nil
}

func ntStatusToError(err error) error {
	if err == nil {
		return nil
	}
	var st windows.NTStatus
	if errors.As(err, &st) {
		switch st {
		case windows.STATUS_OBJECT_NAME_COLLISION:
			return os.ErrExist
		case windows.STATUS_OBJECT_NAME_NOT_FOUND, windows.STATUS_OBJECT_PATH_NOT_FOUND:
			return os.ErrNotExist
		case windows.STATUS_REPARSE_POINT_ENCOUNTERED:
			return syscall.ELOOP
		}
		return st.Errno()
	}
	return err
}

func verifyWindowsVolumeSupportsPersistentACLs(h windows.Handle) error {
	var volFlags uint32
	if err := windows.GetVolumeInformationByHandle(h, nil, 0, nil, nil, &volFlags, nil, 0); err != nil {
		return err
	}
	if volFlags&windows.FILE_PERSISTENT_ACLS == 0 {
		return errors.New("volume does not enforce persistent ACLs")
	}
	return nil
}

type windowsDACLCheckOptions struct {
	userSID             *windows.SID
	systemSID           *windows.SID
	adminsSID           *windows.SID
	trustedInstallerSID *windows.SID
	creatorOwnerSID     *windows.SID
	privateNamespace    bool
	isAncestor          bool
	requireProtected    bool
	disallowedMask      uint32
}

func validateWindowsDACL(sd *windows.SECURITY_DESCRIPTOR, opts windowsDACLCheckOptions) error {
	control, _, err := sd.Control()
	if err != nil {
		return err
	}
	if control&windows.SE_DACL_PRESENT == 0 {
		return errors.New("directory has no DACL")
	}
	if opts.requireProtected && control&windows.SE_DACL_PROTECTED == 0 {
		return errors.New("directory DACL is not protected against inheritance")
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return errors.New("directory has unrestricted nil DACL")
	}

	hasDirectOwnerAllow := false
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return err
		}
		if ace == nil {
			return errors.New("nil ACE in directory DACL")
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			minSize := uint16(unsafe.Offsetof(ace.SidStart)) + 8
			if ace.Header.AceSize < minSize {
				return errors.New("truncated ACCESS_ALLOWED_ACE in directory DACL")
			}
			aceSID := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			if !aceSID.IsValid() {
				return errors.New("invalid SID in ACCESS_ALLOWED_ACE")
			}
			isInheritOnly := ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0

			if opts.privateNamespace {
				if aceSID.Equals(opts.userSID) {
					if !isInheritOnly {
						hasDirectOwnerAllow = true
					}
					continue
				}
				if aceSID.Equals(opts.systemSID) {
					continue
				}
				return errors.New("private namespace DACL grants access to non-owner principal")
			}

			if uint32(ace.Mask)&opts.disallowedMask == 0 {
				continue
			}
			if isInheritOnly {
				if opts.creatorOwnerSID != nil && aceSID.Equals(opts.creatorOwnerSID) {
					continue
				}
				if opts.isAncestor {
					continue
				}
			}
			if aceSID.Equals(opts.userSID) ||
				(opts.systemSID != nil && aceSID.Equals(opts.systemSID)) ||
				(opts.adminsSID != nil && aceSID.Equals(opts.adminsSID)) ||
				(opts.trustedInstallerSID != nil && aceSID.Equals(opts.trustedInstallerSID)) {
				continue
			}
			return errors.New("temp base or ancestor DACL grants mutation rights to non-owner principal")
		default:
			return fmt.Errorf("unsupported ACE type %d in directory DACL", ace.Header.AceType)
		}
	}
	if opts.privateNamespace && !hasDirectOwnerAllow {
		return errors.New("private namespace DACL lacks direct owner allow ACE")
	}
	return nil
}

func verifyTrustedTempBaseDir(baseRoot *os.Root, isAncestor bool) error {
	if baseRoot == nil {
		return errors.New("nil temp base root")
	}
	userSID, err := currentWindowsUserSID()
	if err != nil {
		return err
	}
	systemSID, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return err
	}
	adminsSID, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return err
	}
	creatorOwnerSID, err := windows.CreateWellKnownSid(windows.WinCreatorOwnerSid)
	if err != nil {
		return err
	}
	trustedInstallerSID, _ := windows.StringToSid(winTrustedInstallerSIDString)

	baseFile, err := baseRoot.Open(".")
	if err != nil {
		return err
	}
	defer baseFile.Close()
	h := windows.Handle(baseFile.Fd())
	defer runtime.KeepAlive(baseFile)

	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return err
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 ||
		fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("temp base or ancestor is not a real directory")
	}
	if err := verifyWindowsVolumeSupportsPersistentACLs(h); err != nil {
		return err
	}

	sd, err := windows.GetSecurityInfo(
		h,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION,
	)
	if err != nil {
		return err
	}
	defer runtime.KeepAlive(sd)

	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.IsValid() {
		return errors.New("temp base or ancestor owner SID unavailable")
	}
	ownerOK := owner.Equals(userSID) ||
		owner.Equals(systemSID) ||
		owner.Equals(adminsSID) ||
		(trustedInstallerSID != nil && owner.Equals(trustedInstallerSID))
	if !ownerOK {
		return errors.New("temp base or ancestor is owned by an untrusted principal")
	}

	disallowedMask := uint32(windows.GENERIC_ALL | windows.GENERIC_WRITE | windows.MAXIMUM_ALLOWED |
		windows.DELETE | windows.WRITE_DAC | windows.WRITE_OWNER | winFileDeleteChild |
		windows.FILE_WRITE_DATA)
	if !isAncestor {
		disallowedMask |= windows.FILE_APPEND_DATA | windows.FILE_WRITE_ATTRIBUTES | windows.FILE_WRITE_EA
	}
	return validateWindowsDACL(sd, windowsDACLCheckOptions{
		userSID:             userSID,
		systemSID:           systemSID,
		adminsSID:           adminsSID,
		trustedInstallerSID: trustedInstallerSID,
		creatorOwnerSID:     creatorOwnerSID,
		privateNamespace:    false,
		isAncestor:          isAncestor,
		requireProtected:    false,
		disallowedMask:      disallowedMask,
	})
}

func ntCreateAtHandle(dirH windows.Handle, name string, access, disposition, options uint32, sd *windows.SECURITY_DESCRIPTOR) (windows.Handle, error) {
	if !isSafeSinglePathComponent(name) {
		return 0, os.ErrInvalid
	}
	objName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, err
	}
	oa := &windows.OBJECT_ATTRIBUTES{
		Length:             uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory:      dirH,
		ObjectName:         objName,
		Attributes:         windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
		SecurityDescriptor: sd,
	}
	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(
		&h,
		access,
		oa,
		&iosb,
		nil,
		windows.FILE_ATTRIBUTE_NORMAL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		disposition,
		options,
		0,
		0,
	)
	if errors.Is(err, windows.STATUS_INVALID_PARAMETER) {
		oa.Attributes &^= windows.OBJ_DONT_REPARSE
		err = windows.NtCreateFile(
			&h,
			access,
			oa,
			&iosb,
			nil,
			windows.FILE_ATTRIBUTE_NORMAL,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			disposition,
			options,
			0,
			0,
		)
	}
	runtime.KeepAlive(objName)
	runtime.KeepAlive(sd)
	if err != nil {
		return 0, ntStatusToError(err)
	}
	return h, nil
}

func ntCreateAtRoot(parentRoot *os.Root, name string, access, disposition, options uint32, sd *windows.SECURITY_DESCRIPTOR) (windows.Handle, error) {
	if parentRoot == nil || !isSafeSinglePathComponent(name) {
		return 0, os.ErrInvalid
	}
	parentFile, err := parentRoot.Open(".")
	if err != nil {
		return 0, err
	}
	defer parentFile.Close()
	h, err := ntCreateAtHandle(windows.Handle(parentFile.Fd()), name, access, disposition, options, sd)
	runtime.KeepAlive(parentFile)
	return h, err
}

func setHandleDeleteDisposition(h windows.Handle) error {
	flags := winFileDispositionDelete | winFileDispositionPOSIXSemantics | winFileDispositionIgnoreReadonlyAttribute
	err := windows.SetFileInformationByHandle(
		h,
		windows.FileDispositionInfoEx,
		(*byte)(unsafe.Pointer(&flags)),
		uint32(unsafe.Sizeof(flags)),
	)
	if err != nil && (errors.Is(err, windows.ERROR_INVALID_PARAMETER) ||
		errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION)) {
		deleteFlag := byte(1)
		err = windows.SetFileInformationByHandle(
			h,
			windows.FileDispositionInfo,
			&deleteFlag,
			1,
		)
	}
	return err
}

func windowsDirIDFromHandle(h windows.Handle, fi *windows.ByHandleFileInformation) (dirID string, legacyDirID string, hasPersistentGen bool) {
	type winFileIDInfo struct {
		VolumeSerialNumber uint64
		FileID             [16]byte
	}
	var idInfo winFileIDInfo
	err := windows.GetFileInformationByHandleEx(
		h,
		windows.FileIdInfo,
		(*byte)(unsafe.Pointer(&idInfo)),
		uint32(unsafe.Sizeof(idInfo)),
	)
	if err != nil {
		// Require 128-bit NTFS FileIdInfo (which embeds the MFT sequence number)
		// plus CreationTime; without it, callers must require .kankan-hls.id.
		legacy := fmt.Sprintf("win:%x:%x:%x", fi.VolumeSerialNumber, fi.FileIndexHigh, fi.FileIndexLow)
		return "", legacy, false
	}
	legacy := fmt.Sprintf("win:%x:%x", idInfo.VolumeSerialNumber, idInfo.FileID)
	persistent := fmt.Sprintf("win:%x:%x:%x:%x", idInfo.VolumeSerialNumber, idInfo.FileID, fi.CreationTime.HighDateTime, fi.CreationTime.LowDateTime)
	return persistent, legacy, true
}

func createPrivateDirAt(parentRoot *os.Root, name string) error {
	userSID, err := currentWindowsUserSID()
	if err != nil {
		return err
	}
	sd, err := ownerOnlyWindowsSD(userSID, true)
	if err != nil {
		return err
	}
	h, err := ntCreateAtRoot(
		parentRoot,
		name,
		windows.FILE_LIST_DIRECTORY|windows.READ_CONTROL|windows.SYNCHRONIZE,
		windows.FILE_CREATE,
		windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_FOR_BACKUP_INTENT,
		sd,
	)
	if err != nil {
		return err
	}
	_ = windows.CloseHandle(h)
	return nil
}

func createPrivateMarkerFile(dirRoot *os.Root, name, content string) error {
	userSID, err := currentWindowsUserSID()
	if err != nil {
		return err
	}
	sd, err := ownerOnlyWindowsSD(userSID, false)
	if err != nil {
		return err
	}
	h, err := ntCreateAtRoot(
		dirRoot,
		name,
		windows.FILE_GENERIC_WRITE|windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL|windows.SYNCHRONIZE,
		windows.FILE_CREATE,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_FOR_BACKUP_INTENT,
		sd,
	)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(h), filepath.Join(dirRoot.Name(), name))
	if !verifyRegularFileHandleOwnedByCurrentUser(f) {
		_ = f.Close()
		return errors.New("created marker file failed handle ownership verification")
	}
	if _, err := io.WriteString(f, content); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func isWindowsHandleOwnedByCurrentUser(h windows.Handle, userSID *windows.SID) bool {
	if userSID == nil || !userSID.IsValid() {
		return false
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil || sd == nil {
		return false
	}
	defer runtime.KeepAlive(sd)
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.IsValid() {
		return false
	}
	return isWindowsOwnerSIDAccepted(owner, userSID)
}

func verifyPrivateNamespaceDir(dirFile *os.File, info os.FileInfo) error {
	if dirFile == nil || info == nil || !info.IsDir() {
		return errors.New("HLS namespace is not a directory")
	}
	userSID, err := currentWindowsUserSID()
	if err != nil {
		return err
	}
	systemSID, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return err
	}
	h := windows.Handle(dirFile.Fd())
	defer runtime.KeepAlive(dirFile)

	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return err
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 ||
		fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("HLS namespace is not a real directory")
	}
	if err := verifyWindowsVolumeSupportsPersistentACLs(h); err != nil {
		return err
	}

	sd, err := windows.GetSecurityInfo(
		h,
		windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION,
	)
	if err != nil {
		return err
	}
	defer runtime.KeepAlive(sd)

	owner, _, err := sd.Owner()
	if err != nil || !isWindowsOwnerSIDAccepted(owner, userSID) {
		return errors.New("HLS namespace directory is not strictly owned by current user")
	}
	return validateWindowsDACL(sd, windowsDACLCheckOptions{
		userSID:          userSID,
		systemSID:        systemSID,
		privateNamespace: true,
		requireProtected: true,
	})
}

func openNewFFmpegHLSLockFile(dirRoot *os.Root, name string) (*os.File, error) {
	userSID, err := currentWindowsUserSID()
	if err != nil {
		return nil, err
	}
	sd, err := ownerOnlyWindowsSD(userSID, false)
	if err != nil {
		return nil, err
	}
	h, err := ntCreateAtRoot(
		dirRoot,
		name,
		windows.FILE_GENERIC_READ|windows.FILE_GENERIC_WRITE|windows.DELETE|windows.READ_CONTROL|windows.SYNCHRONIZE,
		windows.FILE_CREATE,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_FOR_BACKUP_INTENT,
		sd,
	)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), filepath.Join(dirRoot.Name(), name))
	if !verifyRegularFileHandleOwnedByCurrentUser(f) {
		_ = f.Close()
		return nil, errors.New("created lock file failed handle ownership verification")
	}
	return f, nil
}

func openExistingFFmpegHLSLockFile(dirRoot *os.Root, name string) (*os.File, error) {
	h, err := ntCreateAtRoot(
		dirRoot,
		name,
		windows.FILE_GENERIC_READ|windows.FILE_GENERIC_WRITE|windows.DELETE|windows.READ_CONTROL|windows.SYNCHRONIZE,
		windows.FILE_OPEN,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_FOR_BACKUP_INTENT,
		nil,
	)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), filepath.Join(dirRoot.Name(), name)), nil
}

func deleteLockedFileByHandle(_ context.Context, _ *os.Root, _ string, lockFile *os.File) error {
	if lockFile == nil {
		return nil
	}
	if !verifyRegularFileHandleOwnedByCurrentUser(lockFile) {
		return errors.New("refusing to delete lock handle not owned by current user")
	}
	err := setHandleDeleteDisposition(windows.Handle(lockFile.Fd()))
	runtime.KeepAlive(lockFile)
	return err
}

// pinnedSessionDir holds ONE single DELETE-capable, FILE_SHARE_DELETE-sharing
// Windows directory handle and performs every directory operation (listing via
// FileFullDirectoryInfo, marker read, child checks, child deletes, direct
// handle rename via NtSetInformationFile, and final self-deletion via
// SetFileInformationByHandle) directly on that handle without ever calling
// os.Root.OpenRoot on the same directory or closing/reopening by pathname.
type pinnedSessionDir struct {
	file             *os.File
	info             os.FileInfo
	dirID            string
	legacyDirID      string
	hasPersistentGen bool
	userSID          *windows.SID
	pending          []string
	rawEOF           bool
	restarted        bool
}

// createPinnedStageDir atomically creates stageName with an owner-only
// protected DACL and returns that EXACT created handle as a *pinnedSessionDir
// without ever closing and reopening by pathname.
func createPinnedStageDir(_ context.Context, nsRoot *os.Root, stageName string) (*pinnedSessionDir, error) {
	if nsRoot == nil || !isSafeSinglePathComponent(stageName) {
		return nil, os.ErrInvalid
	}
	userSID, err := currentWindowsUserSID()
	if err != nil {
		return nil, err
	}
	sd, err := ownerOnlyWindowsSD(userSID, true)
	if err != nil {
		return nil, err
	}
	h, err := ntCreateAtRoot(
		nsRoot,
		stageName,
		windows.DELETE|windows.FILE_LIST_DIRECTORY|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_CREATE,
		windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_FOR_BACKUP_INTENT,
		sd,
	)
	if err != nil {
		return nil, err
	}
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 ||
		fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = windows.CloseHandle(h)
		return nil, errInvalidSessionDirType
	}
	if !isWindowsHandleOwnedByCurrentUser(h, userSID) {
		_ = windows.CloseHandle(h)
		return nil, errInvalidSessionDirOwner
	}
	dirID, legacyDirID, hasPersistentGen := windowsDirIDFromHandle(h, &fi)
	f := os.NewFile(uintptr(h), filepath.Join(nsRoot.Name(), stageName))
	openInfo, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, statErr
	}
	if !openInfo.IsDir() {
		_ = f.Close()
		return nil, errInvalidSessionDirType
	}
	return &pinnedSessionDir{
		file:             f,
		info:             openInfo,
		dirID:            dirID,
		legacyDirID:      legacyDirID,
		hasPersistentGen: hasPersistentGen,
		userSID:          userSID,
		restarted:        true,
	}, nil
}

func openPinnedSessionDir(nsRoot *os.Root, name string) (*pinnedSessionDir, error) {
	if nsRoot == nil || !isSafeSinglePathComponent(name) {
		return nil, os.ErrInvalid
	}
	lstatInfo, err := nsRoot.Lstat(name)
	if err != nil {
		return nil, err
	}
	if lstatInfo.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !lstatInfo.IsDir() {
		return nil, errInvalidSessionDirType
	}
	userSID, err := currentWindowsUserSID()
	if err != nil {
		return nil, err
	}
	h, err := ntCreateAtRoot(
		nsRoot,
		name,
		windows.DELETE|windows.FILE_LIST_DIRECTORY|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_OPEN,
		windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_FOR_BACKUP_INTENT,
		nil,
	)
	if err != nil {
		return nil, err
	}
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 ||
		fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = windows.CloseHandle(h)
		return nil, errInvalidSessionDirType
	}
	if !isWindowsHandleOwnedByCurrentUser(h, userSID) {
		_ = windows.CloseHandle(h)
		return nil, errInvalidSessionDirOwner
	}
	dirID, legacyDirID, hasPersistentGen := windowsDirIDFromHandle(h, &fi)
	f := os.NewFile(uintptr(h), filepath.Join(nsRoot.Name(), name))
	openInfo, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, statErr
	}
	if !openInfo.IsDir() || !os.SameFile(lstatInfo, openInfo) {
		_ = f.Close()
		return nil, errInvalidSessionDirType
	}
	return &pinnedSessionDir{
		file:             f,
		info:             openInfo,
		dirID:            dirID,
		legacyDirID:      legacyDirID,
		hasPersistentGen: hasPersistentGen,
		userSID:          userSID,
		restarted:        true,
	}, nil
}

func (d *pinnedSessionDir) Info() os.FileInfo {
	if d == nil {
		return nil
	}
	return d.info
}

func (d *pinnedSessionDir) DirID() string {
	if d == nil {
		return ""
	}
	return d.dirID
}

func (d *pinnedSessionDir) LegacyDirID() string {
	if d == nil {
		return ""
	}
	return d.legacyDirID
}

func (d *pinnedSessionDir) MatchesLegacyDirID(recorded string) bool {
	if d == nil || recorded == "" {
		return false
	}
	return d.legacyDirID != "" && recorded == d.legacyDirID
}

func (d *pinnedSessionDir) HasPersistentGen() bool {
	if d == nil {
		return false
	}
	return d.hasPersistentGen
}

func (d *pinnedSessionDir) Close() error {
	if d == nil || d.file == nil {
		return nil
	}
	d.pending = nil
	err := d.file.Close()
	d.file = nil
	return err
}

func (d *pinnedSessionDir) ListNames(batchSize int, restart bool) ([]string, bool, error) {
	if d == nil || d.file == nil {
		return nil, true, os.ErrClosed
	}
	if batchSize <= 0 {
		batchSize = hlsReclaimDrainBatchSize
	}
	if restart {
		d.pending = nil
		d.rawEOF = false
		d.restarted = true
	}

	var out []string
	// FILE_FULL_DIR_INFO requires 8-byte alignment for GetFileInformationByHandleEx
	// (an unaligned stack []byte triggers STATUS_DATATYPE_MISALIGNMENT / ERROR_NOACCESS).
	var rawBuf [2048]uint64
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&rawBuf[0])), len(rawBuf)*8)
	for len(out) < batchSize {
		if len(d.pending) > 0 {
			take := min(batchSize-len(out), len(d.pending))
			out = append(out, d.pending[:take]...)
			d.pending = d.pending[take:]
			continue
		}
		if d.rawEOF {
			break
		}
		class := uint32(windows.FileFullDirectoryInfo)
		if d.restarted {
			class = windows.FileFullDirectoryRestartInfo
		}
		err := windows.GetFileInformationByHandleEx(
			windows.Handle(d.file.Fd()),
			class,
			&buf[0],
			uint32(len(buf)),
		)
		runtime.KeepAlive(d.file)
		runtime.KeepAlive(&rawBuf)
		if err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) ||
				(d.restarted && errors.Is(err, windows.ERROR_FILE_NOT_FOUND)) {
				d.rawEOF = true
				d.restarted = false
				break
			}
			return nil, false, err
		}
		d.restarted = false

		offset := 0
		for {
			if offset+int(unsafe.Sizeof(winFileFullDirInfo{})) > len(buf) {
				break
			}
			entry := (*winFileFullDirInfo)(unsafe.Pointer(&buf[offset]))
			nameBytes := int(entry.FileNameLength)
			nameStart := offset + int(unsafe.Offsetof(entry.FileName))
			if nameBytes > 0 && nameBytes%2 == 0 && nameStart+nameBytes <= len(buf) {
				u16 := unsafe.Slice(&entry.FileName[0], nameBytes/2)
				name := syscall.UTF16ToString(u16)
				if name != "" && name != "." && name != ".." {
					d.pending = append(d.pending, name)
				}
			}
			if entry.NextEntryOffset == 0 {
				break
			}
			offset += int(entry.NextEntryOffset)
		}
	}
	return out, d.rawEOF && len(d.pending) == 0, nil
}

func (d *pinnedSessionDir) IsStrictlyEmpty() (bool, bool) {
	names, eof, err := d.ListNames(1, true)
	if err != nil {
		return false, true
	}
	return len(names) == 0 && eof, false
}

func (d *pinnedSessionDir) VerifyMarkerNonce(expectedNonce string) (bool, bool) {
	if d == nil || d.file == nil || !isValidSessionNonce(expectedNonce) {
		return false, false
	}
	fh, err := ntCreateAtHandle(
		windows.Handle(d.file.Fd()),
		ffmpegHLSIDFileName,
		windows.FILE_GENERIC_READ|windows.READ_CONTROL|windows.SYNCHRONIZE,
		windows.FILE_OPEN,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_FOR_BACKUP_INTENT,
		nil,
	)
	runtime.KeepAlive(d.file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || isSymlinkOpenErr(err) || errors.Is(err, syscall.EISDIR) {
			return false, false
		}
		return false, true
	}
	f := os.NewFile(uintptr(fh), ffmpegHLSIDFileName)
	defer f.Close()

	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(fh, &fi); err != nil {
		return false, true
	}
	if fi.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return false, false
	}
	if !isWindowsHandleOwnedByCurrentUser(fh, d.userSID) {
		return false, false
	}
	buf := make([]byte, maxFFmpegHLSNonceFileLen+2)
	n, readErr := f.Read(buf)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return false, true
	}
	return strings.TrimSpace(string(buf[:n])) == expectedNonce, false
}

func (d *pinnedSessionDir) VerifyChildRegularOwned(child string) (bool, bool) {
	if d == nil || d.file == nil || !isExpectedFlatHLSArtifact(child) {
		return false, false
	}
	fh, err := ntCreateAtHandle(
		windows.Handle(d.file.Fd()),
		child,
		windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL|windows.SYNCHRONIZE,
		windows.FILE_OPEN,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_FOR_BACKUP_INTENT,
		nil,
	)
	runtime.KeepAlive(d.file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, false
		}
		if isSymlinkOpenErr(err) || errors.Is(err, syscall.EISDIR) {
			return false, false
		}
		return false, true
	}
	defer windows.CloseHandle(fh)

	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(fh, &fi); err != nil {
		return false, true
	}
	if fi.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return false, false
	}
	return isWindowsHandleOwnedByCurrentUser(fh, d.userSID), false
}

func (d *pinnedSessionDir) RemoveChildFile(_ context.Context, _ *os.Root, child string) error {
	if d == nil || d.file == nil || !isSafeSinglePathComponent(child) {
		return os.ErrInvalid
	}
	if !isExpectedFlatHLSArtifact(child) {
		return errInvalidSessionDirType
	}
	fh, err := ntCreateAtHandle(
		windows.Handle(d.file.Fd()),
		child,
		windows.DELETE|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_OPEN,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_FOR_BACKUP_INTENT,
		nil,
	)
	runtime.KeepAlive(d.file)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(fh)

	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(fh, &fi); err != nil {
		return err
	}
	if fi.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return errInvalidSessionDirType
	}
	if !isWindowsHandleOwnedByCurrentUser(fh, d.userSID) {
		return errInvalidSessionDirOwner
	}
	return setHandleDeleteDisposition(fh)
}

// RenameSelfNoReplaceLocked renames the exact verified open directory handle
// d.file inside nsRoot to dstName with ReplaceIfExists=0 (never closing or
// reopening by pathname).
func (d *pinnedSessionDir) RenameSelfNoReplaceLocked(nsRoot *os.Root, _, dstName string) error {
	if d == nil || d.file == nil || nsRoot == nil || !isSafeSinglePathComponent(dstName) {
		return os.ErrInvalid
	}
	parentFile, err := nsRoot.Open(".")
	if err != nil {
		return err
	}
	defer parentFile.Close()
	err = ntRenameHandleNoReplace(windows.Handle(d.file.Fd()), windows.Handle(parentFile.Fd()), dstName)
	runtime.KeepAlive(d.file)
	runtime.KeepAlive(parentFile)
	return err
}

func (d *pinnedSessionDir) RenameSelfNoReplace(_ context.Context, nsRoot *os.Root, srcName, dstName string) error {
	return d.RenameSelfNoReplaceLocked(nsRoot, srcName, dstName)
}

func (d *pinnedSessionDir) DeleteSelf(_ context.Context, _ *os.Root, _ string) error {
	if d == nil || d.file == nil {
		return nil
	}
	defer d.Close()
	err := setHandleDeleteDisposition(windows.Handle(d.file.Fd()))
	runtime.KeepAlive(d.file)
	return err
}

func ntRenameHandleNoReplace(srcH, dstDirH windows.Handle, dstName string) error {
	p16, err := syscall.UTF16FromString(dstName)
	if err != nil {
		return err
	}
	var ri winFileRenameInformation
	if len(p16) > len(ri.FileName) {
		return os.ErrInvalid
	}
	ri.ReplaceIfExists = 0
	ri.RootDirectory = dstDirH
	ri.FileNameLength = uint32((len(p16) - 1) * 2)
	copy(ri.FileName[:], p16)

	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtSetInformationFile(
		srcH,
		&iosb,
		(*byte)(unsafe.Pointer(&ri)),
		uint32(unsafe.Sizeof(ri)),
		winNtFileRenameInformation,
	)
	return ntStatusToError(err)
}

// renameNoReplaceAt atomically renames oldName -> newName inside parentRoot
// using NtSetInformationFile(FileRenameInformation, ReplaceIfExists=0).
func renameNoReplaceAt(parentRoot *os.Root, oldName, newName string) error {
	if parentRoot == nil || !isSafeSinglePathComponent(oldName) || !isSafeSinglePathComponent(newName) {
		return os.ErrInvalid
	}
	parentFile, err := parentRoot.Open(".")
	if err != nil {
		return err
	}
	defer parentFile.Close()
	parentH := windows.Handle(parentFile.Fd())

	srcH, err := ntCreateAtHandle(
		parentH,
		oldName,
		windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_OPEN,
		windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_OPEN_FOR_BACKUP_INTENT|windows.FILE_SYNCHRONOUS_IO_NONALERT,
		nil,
	)
	if err != nil {
		runtime.KeepAlive(parentFile)
		return err
	}
	defer windows.CloseHandle(srcH)

	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(srcH, &fi); err != nil {
		runtime.KeepAlive(parentFile)
		return err
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 ||
		fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		runtime.KeepAlive(parentFile)
		return errInvalidSessionDirType
	}

	err = ntRenameHandleNoReplace(srcH, parentH, newName)
	runtime.KeepAlive(parentFile)
	return err
}

// renameNoReplaceIntoDir atomically moves srcName (regular file owned by
// current user) from srcRoot into dstDir as dstName with ReplaceIfExists=0.
func renameNoReplaceIntoDir(srcRoot *os.Root, srcName string, dstDir *pinnedSessionDir, dstName string) error {
	if srcRoot == nil || dstDir == nil || dstDir.file == nil || !isSafeSinglePathComponent(srcName) || !isSafeSinglePathComponent(dstName) {
		return os.ErrInvalid
	}
	userSID, err := currentWindowsUserSID()
	if err != nil {
		return err
	}
	srcH, err := ntCreateAtRoot(
		srcRoot,
		srcName,
		windows.DELETE|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_OPEN,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_OPEN_FOR_BACKUP_INTENT|windows.FILE_SYNCHRONOUS_IO_NONALERT,
		nil,
	)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(srcH)

	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(srcH, &fi); err != nil {
		return err
	}
	if fi.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return errInvalidSessionDirType
	}
	if !isWindowsHandleOwnedByCurrentUser(srcH, userSID) {
		return errInvalidSessionDirOwner
	}

	err = ntRenameHandleNoReplace(srcH, windows.Handle(dstDir.file.Fd()), dstName)
	runtime.KeepAlive(dstDir.file)
	return err
}

func tryLockFFmpegHLSFile(f *os.File) error {
	overlapped := new(windows.Overlapped)
	err := windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, overlapped,
	)
	runtime.KeepAlive(f)
	return err
}

func unlockFFmpegHLSFile(f *os.File) error {
	overlapped := new(windows.Overlapped)
	err := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, overlapped)
	runtime.KeepAlive(f)
	return err
}

func isFileInfoOwnedByCurrentUser(info os.FileInfo) bool {
	return info != nil
}

func verifyRegularFileHandleOwnedByCurrentUser(f *os.File) bool {
	if f == nil {
		return false
	}
	userSID, err := currentWindowsUserSID()
	if err != nil {
		return false
	}
	h := windows.Handle(f.Fd())
	defer runtime.KeepAlive(f)
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return false
	}
	if fi.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return false
	}
	return isWindowsHandleOwnedByCurrentUser(h, userSID)
}

func removeDirOnlyAt(parentRoot *os.Root, name string) error {
	return deleteEntryAt(parentRoot, name, true)
}

func removeFileOnlyAt(parentRoot *os.Root, name string) error {
	return deleteEntryAt(parentRoot, name, false)
}

func deleteEntryAt(parentRoot *os.Root, name string, wantDir bool) error {
	userSID, err := currentWindowsUserSID()
	if err != nil {
		return err
	}
	options := uint32(windows.FILE_OPEN_REPARSE_POINT | windows.FILE_OPEN_FOR_BACKUP_INTENT | windows.FILE_SYNCHRONOUS_IO_NONALERT)
	if wantDir {
		options |= windows.FILE_DIRECTORY_FILE
	} else {
		options |= windows.FILE_NON_DIRECTORY_FILE
	}
	h, err := ntCreateAtRoot(
		parentRoot,
		name,
		windows.DELETE|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
		windows.FILE_OPEN,
		options,
		nil,
	)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)

	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return err
	}
	if fi.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("refusing to delete reparse point")
	}
	isDir := fi.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	if isDir != wantDir {
		return errors.New("entry type mismatch during deletion")
	}
	if !isWindowsHandleOwnedByCurrentUser(h, userSID) {
		return errors.New("refusing to delete entry not owned by current user")
	}
	return setHandleDeleteDisposition(h)
}
