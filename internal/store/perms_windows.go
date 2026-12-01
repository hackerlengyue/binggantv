//go:build windows

package store

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/windows"

	"binggantv/internal/model"
)

// RestrictFileToCurrentUser rewrites path's DACL so that ONLY the account running this
// process can read, write or delete it.
//
// POSIX file modes do not mean anything on NTFS: a file created with 0o600 still inherits the
// parent directory's ACL, so a database, its -wal/-shm sidecars, or a backup export written
// into a shared location such as C:\Users\Public stays readable by the builtin Users group,
// Authenticated Users and any local account. Callers that just created a credential-bearing
// file (scan_modal.go's writeFileAtomic for owner-only exports) use this directly; the store's
// own paths go through restrictPathToCurrentUser.
//
// The new DACL is applied with PROTECTED_DACL_SECURITY_INFORMATION, which severs the
// inheritance link, so a later widening of the parent directory cannot re-grant access.
func RestrictFileToCurrentUser(path string) error {
	return restrictPathToCurrentUser(path, false)
}

// CreatePrivateExportTemp creates a staging file with exclusive data and delete access
// until the caller has applied RestrictFileToCurrentUser and finished writing it.
func CreatePrivateExportTemp(dir string) (*os.File, error) {
	for {
		path := filepath.Join(dir, ".kankan-export-"+rand.Text()+".tmp")
		name, err := securityPath(path)
		if err != nil {
			return nil, err
		}
		handle, err := windows.CreateFile(name, windows.GENERIC_WRITE|windows.FILE_READ_ATTRIBUTES, 0, nil,
			windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if errors.Is(err, windows.ERROR_FILE_EXISTS) {
			continue
		}
		if err != nil {
			return nil, &os.PathError{Op: "create private export", Path: path, Err: err}
		}
		return os.NewFile(uintptr(handle), path), nil
	}
}

// restrictPathToCurrentUser gives path an explicit, inheritable-when-isDir DACL granting full
// control to the current user's SID and nothing to anybody else. On a directory the ACE is
// marked SUB_CONTAINERS_AND_OBJECTS_INHERIT so the database file and the sidecars SQLite
// creates lazily inherit the same owner-only protection.
//
// Failures are returned rather than swallowed: a database or export that could not be locked
// down is a security regression the caller must decide about, not a warning.
func restrictPathToCurrentUser(path string, isDir bool) (err error) {
	defer func() {
		if errors.Is(err, windows.ERROR_INVALID_FUNCTION) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) {
			err = fmt.Errorf("owner-only access requires a volume with persistent ACLs: %w", err)
		}
		if err != nil {
			err = &os.PathError{Op: "secure path", Path: path, Err: err}
		}
	}()
	name, err := securityPath(path)
	if err != nil {
		return err
	}
	// A metadata-only open can coexist with the exclusive export writer. Inspect and
	// update the same handle so a replacement of the final path component cannot
	// redirect the security update. READ_CONTROL is required alongside WRITE_DAC
	// when applying a protected DACL via SetSecurityInfo, and WRITE_OWNER lets an
	// elevated process normalize ownership from BUILTIN\Administrators to the user SID.
	const baseAccess = windows.WRITE_DAC | windows.READ_CONTROL | windows.FILE_READ_ATTRIBUTES
	open := func(access uint32) (windows.Handle, error) {
		return windows.CreateFile(name, access,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	}
	handle, err := open(baseAccess | windows.WRITE_OWNER)
	hasWriteOwner := err == nil
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		handle, err = open(baseAccess)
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
	if !isDir && info.NumberOfLinks > 1 {
		return errors.New("refusing to restrict a hard-linked file")
	}
	if (info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != isDir {
		return errors.New("unexpected file or directory type")
	}
	var flags uint32
	if err := windows.GetVolumeInformationByHandle(handle, nil, 0, nil, nil, &flags, nil, 0); err != nil {
		return fmt.Errorf("check volume ACL support: %w", err)
	}
	if flags&windows.FILE_PERSISTENT_ACLS == 0 {
		return windows.ERROR_NOT_SUPPORTED
	}

	dacl, sid, err := ownerOnlyDACL(isDir)
	if err != nil {
		return fmt.Errorf("build owner-only ACL: %w", err)
	}
	secInfo := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	var newOwner *windows.SID
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	if owner == nil || !owner.Equals(sid) {
		if !hasWriteOwner {
			return windows.ERROR_ACCESS_DENIED
		}
		secInfo |= windows.OWNER_SECURITY_INFORMATION
		newOwner = sid
	}
	return windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT, secInfo, newOwner, nil, dacl, nil)
}

func securityPath(path string) (*uint16, error) {
	if path == "" {
		return nil, errors.New("empty path")
	}
	if !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) && !strings.HasPrefix(path, `\??\`) {
		var err error
		path, err = windows.FullPath(path)
		if err != nil {
			return nil, err
		}
		if len(path) >= 248 {
			if strings.HasPrefix(path, `\\`) {
				path = `\\?\UNC\` + path[2:]
			} else {
				path = `\\?\` + path
			}
		}
	}
	return windows.UTF16PtrFromString(path)
}

// ownerOnlyDACL builds a single-entry DACL granting the current user full control, so the
// resulting security descriptor names exactly one trustee: no Administrators, no SYSTEM, no
// Authenticated Users. Either way the process's own account can still open the object, which
// is all SQLite and the exporters need.
func ownerOnlyDACL(isDir bool) (*windows.ACL, *windows.SID, error) {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return nil, nil, err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, nil, err
	}
	sid := user.User.Sid
	if sid == nil {
		return nil, nil, errors.New("current user token has no sid")
	}
	// TrusteeValue stores the SID address as a uintptr. Pin its backing buffer
	// until ACLFromEntries has copied the SID.
	var pin runtime.Pinner
	pin.Pin(sid)
	defer pin.Unpin()
	inheritance := uint32(windows.NO_INHERITANCE)
	if isDir {
		inheritance = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
	}
	// FILE_ALL_ACCESS (STANDARD_RIGHTS_REQUIRED | SYNCHRONIZE | 0x1FF) keeps one
	// single inheritable ACE (OI|CI) on directories rather than NTFS splitting
	// GENERIC_ALL into a non-inheriting folder ACE plus an INHERIT_ONLY ACE.
	const fileAllAccess = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1FF
	entries := []windows.EXPLICIT_ACCESS{{
		AccessPermissions: fileAllAccess,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       inheritance,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}}
	// ACLFromEntries frees the Win32 allocation and returns a copy on the Go heap.
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return nil, nil, err
	}
	return acl, sid, nil
}

// Check raw components before Windows can interpret reserved names or trim the
// final dot/space. Extended drive and UNC paths still name ordinary files.
func validWindowsDatabasePath(dbPath string) bool {
	name := filepath.ToSlash(dbPath)
	if extended, ok := strings.CutPrefix(name, "//?/"); ok {
		switch {
		case len(extended) >= 4 && strings.EqualFold(extended[:4], "UNC/"):
			name = "//" + extended[4:]
		case len(extended) >= 3 && extended[1:3] == ":/":
			name = extended
		default:
			return false
		}
	}
	if strings.HasPrefix(name, "//") {
		_, ok := model.LocalFileURL(name, nil)
		return ok && model.IsWindowsFilename(filepath.Base(name)) && !strings.HasSuffix(name, "/")
	}
	if len(name) >= 2 && name[1] == ':' && ((name[0] >= 'A' && name[0] <= 'Z') || (name[0] >= 'a' && name[0] <= 'z')) {
		name = name[2:]
	}
	if !model.IsWindowsFilename(filepath.Base(name)) || strings.HasSuffix(name, "/") {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part != "" && part != "." && part != ".." && !model.IsWindowsFilename(part) {
			return false
		}
	}
	return true
}
