//go:build windows

package epg

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// restrictCalendarDir gives the freshly created export directory an explicit, inheritable
// owner-only DACL. POSIX mode bits mean nothing on NTFS, so a kankan-calendar-* directory
// under %TEMP% keeps whatever the parent grants the Users group, Authenticated Users and every
// local account unless an explicit protected DACL replaces it here. The same single-handle
// SetSecurityInfo pattern as internal/store/perms_windows.go is used: inspect and update the
// one handle, reject a reparse point, and sever inheritance with
// PROTECTED_DACL_SECURITY_INFORMATION so a later widening of %TEMP% cannot re-grant access.
func restrictCalendarDir(dir string) (err error) {
	defer func() {
		if errors.Is(err, windows.ERROR_INVALID_FUNCTION) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) {
			err = fmt.Errorf("epg: owner-only calendar directory requires a volume with persistent ACLs: %w", err)
		}
		if err != nil {
			err = &os.PathError{Op: "secure calendar directory", Path: dir, Err: err}
		}
	}()
	name, err := calendarSecurityPath(dir)
	if err != nil {
		return err
	}
	const access = windows.WRITE_DAC | windows.READ_CONTROL | windows.FILE_READ_ATTRIBUTES
	open := func(access uint32) (windows.Handle, error) {
		return windows.CreateFile(name, access,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	}
	handle, err := open(access | windows.WRITE_OWNER)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// An existing owner can change the DACL even without WRITE_OWNER.
		handle, err = open(access)
	}
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	fileType, err := windows.GetFileType(handle)
	if err != nil {
		return err
	}
	if fileType != windows.FILE_TYPE_DISK {
		return errors.New("expected a disk file or directory")
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("refusing to restrict a reparse point")
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return errors.New("expected a directory")
	}
	var flags uint32
	if err := windows.GetVolumeInformationByHandle(handle, nil, 0, nil, nil, &flags, nil, 0); err != nil {
		return fmt.Errorf("check volume ACL support: %w", err)
	}
	if flags&windows.FILE_PERSISTENT_ACLS == 0 {
		return windows.ERROR_NOT_SUPPORTED
	}
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	sid := user.User.Sid
	if sid == nil {
		return errors.New("current user token has no sid")
	}
	security, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := security.Owner()
	if err != nil {
		return err
	}
	securityInfo := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	var newOwner *windows.SID
	if owner == nil || !owner.Equals(sid) {
		// The token's default owner can be a group. Give ownership to the user
		// as well so the directory passes validation and only that user owns its ACL.
		securityInfo |= windows.OWNER_SECURITY_INFORMATION
		newOwner = sid
	}
	dacl, err := calendarOwnerOnlyDACL(sid)
	if err != nil {
		return fmt.Errorf("build owner-only ACL: %w", err)
	}
	return windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT, securityInfo, newOwner, nil, dacl, nil)
}

// calendarSecurityPath converts dir to the \\?\-prefixed spelling SetSecurityInfo needs.
func calendarSecurityPath(dir string) (*uint16, error) {
	if dir == "" {
		return nil, errors.New("empty path")
	}
	if !strings.HasPrefix(dir, `\\?\`) && !strings.HasPrefix(dir, `\\.\`) && !strings.HasPrefix(dir, `\??\`) {
		full, err := windows.FullPath(dir)
		if err != nil {
			return nil, err
		}
		dir = full
		if strings.HasPrefix(dir, `\\`) {
			dir = `\\?\UNC\` + dir[2:]
		} else if len(dir) >= 248 {
			dir = `\\?\` + dir
		}
	}
	return windows.UTF16PtrFromString(dir)
}

// calendarOwnerOnlyDACL grants the current user full control and inherits it into every
// calendar document written below the directory, naming no other trustee.
func calendarOwnerOnlyDACL(sid *windows.SID) (*windows.ACL, error) {
	// TrusteeValue stores the SID address as a uintptr; pin its backing buffer until
	// ACLFromEntries has copied the SID.
	var pin runtime.Pinner
	pin.Pin(sid)
	defer pin.Unpin()
	entries := []windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.GENERIC_ALL,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}}
	// ACLFromEntries frees the Win32 allocation and returns a copy on the Go heap.
	return windows.ACLFromEntries(entries, nil)
}

func calendarDirIsPrivate(dir *os.Root, info fs.FileInfo) bool {
	attrs, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok || attrs.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	tokenUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	file, err := dir.Open(".")
	if err != nil {
		return false
	}
	defer file.Close()
	security, err := windows.GetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	return err == nil && calendarACLIsPrivate(security, tokenUser.User.Sid)
}

func calendarACLIsPrivate(security *windows.SECURITY_DESCRIPTOR, user *windows.SID) bool {
	owner, _, err := security.Owner()
	if err != nil || owner == nil || !owner.Equals(user) {
		return false
	}
	dacl, _, err := security.DACL()
	if err != nil || dacl == nil {
		return false
	}
	const fileDeleteChild = 0x40
	const modify = windows.GENERIC_ALL | windows.GENERIC_WRITE | windows.MAXIMUM_ALLOWED |
		windows.DELETE | windows.WRITE_DAC | windows.WRITE_OWNER | fileDeleteChild |
		windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_ATTRIBUTES | windows.FILE_WRITE_EA
	for index := uint32(0); index < uint32(dacl.AceCount); index++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, index, &ace); err != nil {
			return false
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			if ace.Mask&modify == 0 {
				continue
			}
		default:
			// Only the simple allow ACE has the SID layout used below.
			return false
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if sid.IsWellKnown(windows.WinCreatorOwnerSid) && ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		if !sid.Equals(user) && !sid.IsWellKnown(windows.WinLocalSystemSid) && !sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
			return false
		}
	}
	return true
}
