//go:build windows

package epg

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// createCalendarDir creates a calendar export directory with an explicit,
// owner-only DACL in the same CreateDirectory call. Passing the security
// descriptor here — instead of tightening the path afterwards — means the
// directory never exists with the ACL it would inherit from a shared %TEMP%,
// and a path substituted between creation and lockdown cannot receive our ACL.
func createCalendarDir(dir string) (err error) {
	defer func() {
		if errors.Is(err, windows.ERROR_INVALID_FUNCTION) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) {
			err = fmt.Errorf("epg: owner-only calendar directory requires a volume with persistent ACLs: %w", err)
		}
		if err != nil {
			err = &os.PathError{Op: "create calendar directory", Path: dir, Err: err}
		}
	}()
	sid, err := calendarCurrentUserSID()
	if err != nil {
		return err
	}
	// Directories inherit OICI into children so every calendar document written
	// below stays owner-only. SYSTEM and Administrators may read and manage the
	// directory, matching calendarACLIsPrivate's accepted trustees.
	sddl := "O:" + sid.String() + "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + sid.String() + ")"
	descriptor, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return fmt.Errorf("build calendar directory security descriptor: %w", err)
	}
	name, err := calendarSecurityPath(dir)
	if err != nil {
		return err
	}
	attributes := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: descriptor,
	}
	return windows.CreateDirectory(name, attributes)
}

// calendarCurrentUserSID returns the SID of the user running this process.
func calendarCurrentUserSID() (*windows.SID, error) {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return nil, err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, err
	}
	if user.User.Sid == nil {
		return nil, errors.New("current user token has no sid")
	}
	return user.User.Sid, nil
}

// restrictCalendarDir gives an existing export directory an explicit, inheritable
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

// calendarHandleFileID validates that handle refers to a non-reparse directory
// on a disk volume and returns its robust file identity, captured from the same
// handle. The identity never relies on the legacy 64-bit file index alone,
// because ReFS can report a sentinel that collides for distinct objects.
func calendarHandleFileID(handle windows.Handle) (fileIdentity, error) {
	fileType, err := windows.GetFileType(handle)
	if err != nil {
		return fileIdentity{}, err
	}
	if fileType != windows.FILE_TYPE_DISK {
		return fileIdentity{}, errors.New("expected a disk directory")
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return fileIdentity{}, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fileIdentity{}, errors.New("refusing a reparse point")
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return fileIdentity{}, errors.New("expected a directory")
	}
	return fileIdentityFromHandle(handle)
}

func sameWindowsFileID(a, b fileIdentity) bool {
	return a == b
}

func openCalendarDirHandle(path string, access uint32) (windows.Handle, fileIdentity, error) {
	name, err := calendarSecurityPath(path)
	if err != nil {
		return 0, fileIdentity{}, err
	}
	handle, err := windows.CreateFile(
		name,
		access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return 0, fileIdentity{}, err
	}
	info, err := calendarHandleFileID(handle)
	if err != nil {
		_ = windows.CloseHandle(handle)
		return 0, fileIdentity{}, err
	}
	return handle, info, nil
}

func calendarHandleIsPrivate(handle windows.Handle) bool {
	if _, err := calendarHandleFileID(handle); err != nil {
		return false
	}
	user, err := calendarCurrentUserSID()
	if err != nil {
		return false
	}
	security, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	return err == nil && calendarACLIsPrivate(security, user)
}

func calendarDirIsPrivate(dir *os.Root, _ fs.FileInfo) bool {
	if dir == nil {
		return false
	}
	file, err := dir.Open(".")
	if err != nil {
		return false
	}
	defer file.Close()
	return calendarHandleIsPrivate(windows.Handle(file.Fd()))
}

func calendarParentDirIsTrusted(parentRoot *os.Root) bool {
	return calendarDirIsPrivate(parentRoot, nil)
}

// calendarChildNameValid reports whether name is a single path component that
// can be opened relative to a verified parent directory handle.
func calendarChildNameValid(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.ContainsAny(name, `\/:`) && !strings.ContainsRune(name, 0)
}

// calendarNTStatusError converts an NTSTATUS returned by NtCreateFile into the
// matching syscall.Errno so errors.Is(err, fs.ErrExist/fs.ErrNotExist) keeps
// working exactly like it does for every other file-system error here.
func calendarNTStatusError(err error) error {
	if err == nil {
		return nil
	}
	if status, ok := err.(windows.NTStatus); ok {
		return status.Errno()
	}
	return err
}

// calendarOpenChildHandle opens name strictly relative to the verified parent
// directory handle. Reconstructing a path from parentRoot.Name() could resolve
// under a different parent if an ancestor was re-pointed after the ACL check, so
// child creation, validation opens and cleanup never use Win32 pathname APIs.
// The handle requests only access, shares delete so os.Root handles can coexist
// with it, and is verified to be a non-reparse directory.
func calendarOpenChildHandle(parentRoot *os.Root, name string, access uint32) (windows.Handle, fileIdentity, error) {
	var zero fileIdentity
	if parentRoot == nil || !calendarChildNameValid(name) {
		return 0, zero, errors.New("epg: invalid calendar child directory name")
	}
	parent, err := parentRoot.Open(".")
	if err != nil {
		return 0, zero, err
	}
	defer parent.Close()
	objectName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return 0, zero, err
	}
	attributes := &windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: windows.Handle(parent.Fd()),
		ObjectName:    objectName,
		Attributes:    windows.OBJ_CASE_INSENSITIVE,
	}
	var handle windows.Handle
	status := windows.NtCreateFile(
		&handle,
		windows.SYNCHRONIZE|access,
		attributes,
		&windows.IO_STATUS_BLOCK{},
		nil,
		windows.FILE_ATTRIBUTE_NORMAL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_OPEN,
		windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT,
		0,
		0,
	)
	runtime.KeepAlive(parent)
	if status != nil {
		return 0, zero, calendarNTStatusError(status)
	}
	info, err := calendarHandleFileID(handle)
	if err != nil {
		_ = windows.CloseHandle(handle)
		return 0, zero, err
	}
	return handle, info, nil
}

// createCalendarDirIn creates name directly inside the pinned parent root with
// its final owner-only DACL applied by the same NtCreateFile call that creates
// the directory. The name is opened relative to the verified parent handle, so
// an ancestor swap after the parent was validated cannot redirect creation to a
// different directory, and the child never exists with an inherited ACL.
func createCalendarDirIn(parentRoot *os.Root, name string) (identity fileIdentity, err error) {
	displayPath := name
	if parentRoot != nil {
		displayPath = filepath.Join(parentRoot.Name(), name)
	}
	defer func() {
		if errors.Is(err, windows.ERROR_INVALID_FUNCTION) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) {
			err = fmt.Errorf("epg: owner-only calendar directory requires a volume with persistent ACLs: %w", err)
		}
		if err != nil {
			err = &os.PathError{Op: "create calendar directory", Path: displayPath, Err: err}
		}
	}()
	if parentRoot == nil || !calendarChildNameValid(name) {
		return fileIdentity{}, errors.New("invalid calendar directory name")
	}
	sid, err := calendarCurrentUserSID()
	if err != nil {
		return fileIdentity{}, err
	}
	// Directories inherit OICI into children so every calendar document written
	// below stays owner-only. SYSTEM and Administrators may read and manage the
	// directory, matching calendarACLIsPrivate's accepted trustees.
	sddl := "O:" + sid.String() + "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + sid.String() + ")"
	descriptor, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return fileIdentity{}, fmt.Errorf("build calendar directory security descriptor: %w", err)
	}
	parent, err := parentRoot.Open(".")
	if err != nil {
		return fileIdentity{}, err
	}
	defer parent.Close()
	// Reject volumes that would silently drop the DACL with the same friendly
	// error a path-based CreateDirectory reports there.
	var volumeFlags uint32
	if err := windows.GetVolumeInformationByHandle(windows.Handle(parent.Fd()), nil, 0, nil, nil, &volumeFlags, nil, 0); err != nil {
		return fileIdentity{}, fmt.Errorf("check volume ACL support: %w", err)
	}
	if volumeFlags&windows.FILE_PERSISTENT_ACLS == 0 {
		return fileIdentity{}, windows.ERROR_NOT_SUPPORTED
	}
	objectName, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return fileIdentity{}, err
	}
	attributes := &windows.OBJECT_ATTRIBUTES{
		Length:             uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory:      windows.Handle(parent.Fd()),
		ObjectName:         objectName,
		Attributes:         windows.OBJ_CASE_INSENSITIVE,
		SecurityDescriptor: descriptor,
	}
	var handle windows.Handle
	status := windows.NtCreateFile(
		&handle,
		windows.FILE_GENERIC_READ,
		attributes,
		&windows.IO_STATUS_BLOCK{},
		nil,
		windows.FILE_ATTRIBUTE_NORMAL,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_CREATE,
		windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT,
		0,
		0,
	)
	runtime.KeepAlive(parent)
	if status != nil {
		return fileIdentity{}, calendarNTStatusError(status)
	}
	// Capture the created object's identity from the creation handle BEFORE
	// closing it. Reopening the name afterwards would leave a race window in
	// which a same-user replacement at the path becomes the identity carried
	// into validation and failed-creation cleanup.
	identity, idErr := calendarHandleFileID(handle)
	closeErr := windows.CloseHandle(handle)
	if idErr != nil {
		return fileIdentity{}, idErr
	}
	if closeErr != nil {
		return fileIdentity{}, closeErr
	}
	return identity, nil
}

// deleteCalendarChildByID reopens name strictly relative to the verified parent
// handle with DELETE access, re-verifies the exact file identity, that the
// object is not a reparse point, and (when requirePrivate is true) that it is
// still owner-private, and only then marks that kernel object for deletion
// after verifying current-user ownership. A name that now resolves to a
// different directory is left untouched.
func deleteCalendarChildByID(parentRoot *os.Root, name string, expected fileIdentity, requirePrivate bool) {
	handle, info, err := calendarOpenChildHandle(parentRoot, name, windows.DELETE|windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL)
	if err != nil {
		return
	}
	defer windows.CloseHandle(handle)
	if !sameWindowsFileID(expected, info) {
		return
	}
	if requirePrivate && !calendarHandleIsPrivate(handle) {
		return
	}
	_ = deleteCalendarDirByHandle(handle)
}

func openCalendarDir(path string, requirePrivate bool) (*os.Root, error) {
	cleaned := filepath.Clean(path)
	handle, info, err := openCalendarDirHandle(cleaned, windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(handle)
	if requirePrivate && !calendarHandleIsPrivate(handle) {
		return nil, fmt.Errorf("epg: could not verify calendar directory %q", cleaned)
	}
	root, err := os.OpenRoot(cleaned)
	if err != nil {
		return nil, err
	}
	rf, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	rootInfo, idErr := calendarHandleFileID(windows.Handle(rf.Fd()))
	rf.Close()
	if idErr != nil || !sameWindowsFileID(info, rootInfo) {
		root.Close()
		return nil, fmt.Errorf("epg: calendar directory %q changed while opening", cleaned)
	}
	return root, nil
}

func openCalendarChildDir(parentRoot *os.Root, name string, requirePrivate bool) (*os.Root, error) {
	displayPath := name
	if parentRoot != nil {
		displayPath = filepath.Join(parentRoot.Name(), name)
	}
	handle, info, err := calendarOpenChildHandle(parentRoot, name, windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(handle)
	if requirePrivate && !calendarHandleIsPrivate(handle) {
		return nil, fmt.Errorf("epg: could not verify calendar directory %q", displayPath)
	}
	// Open the root relative to the same validated parent handle, never by
	// rebuilding a pathname from parentRoot.Name().
	root, err := parentRoot.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	rf, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	rootInfo, idErr := calendarHandleFileID(windows.Handle(rf.Fd()))
	rf.Close()
	if idErr != nil || !sameWindowsFileID(info, rootInfo) {
		root.Close()
		return nil, fmt.Errorf("epg: calendar directory %q changed while opening", displayPath)
	}
	return root, nil
}

// deleteCalendarDirByHandle marks an already-opened, owner-verified directory
// handle for deletion via SetFileInformationByHandle(FileDispositionInfo) so
// removal is bound atomically to the verified kernel object rather than a
// pathname that could have been replaced.
func deleteCalendarDirByHandle(handle windows.Handle) error {
	user, err := calendarCurrentUserSID()
	if err != nil {
		return err
	}
	security, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := security.Owner()
	if err != nil || owner == nil || !owner.Equals(user) {
		return errors.New("refusing to delete directory owned by another user")
	}
	var dispose byte = 1
	return windows.SetFileInformationByHandle(handle, windows.FileDispositionInfo, &dispose, 1)
}

func openCalendarChildDirForCreate(parentRoot *os.Root, name string, createdID fileIdentity) (*os.Root, error) {
	displayPath := name
	if parentRoot != nil {
		displayPath = filepath.Join(parentRoot.Name(), name)
	}
	// Validate through a read-only, delete-sharing handle. Holding a DELETE
	// handle across the root open is what made Windows reject every freshly
	// created directory with ERROR_SHARING_VIOLATION.
	handle, openedID, err := calendarOpenChildHandle(parentRoot, name, windows.FILE_READ_ATTRIBUTES|windows.READ_CONTROL)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(handle)
	root, err := parentRoot.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	rf, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	rootID, idErr := calendarHandleFileID(windows.Handle(rf.Fd()))
	rf.Close()
	// Both handles must describe the object whose identity was captured from
	// the creation handle. No path-based stat (whose file ID Go would load
	// lazily from the later pathname) participates in this decision.
	if idErr != nil || !sameWindowsFileID(createdID, openedID) || !sameWindowsFileID(createdID, rootID) {
		root.Close()
		return nil, fmt.Errorf("epg: calendar directory %q changed while opening", displayPath)
	}
	if !calendarHandleIsPrivate(handle) {
		// Close the validated root first, then reopen the child by parent-relative
		// handle with DELETE access and re-verify the exact identity captured at
		// creation, non-reparse attribute, and current-user ownership (without
		// requiring the ACL privacy check that just failed). The cleanup can
		// therefore never remove a directory that replaced the newly created one.
		root.Close()
		deleteCalendarChildByID(parentRoot, name, createdID, false)
		return nil, fmt.Errorf("epg: could not verify calendar directory %q", displayPath)
	}
	return root, nil
}

func removeStaleCalendarFallbackDir(parentRoot *os.Root, name string, dir *os.Root, stale fs.FileInfo) {
	if dir == nil {
		return
	}
	if stale == nil || !calendarParentDirIsTrusted(parentRoot) {
		dir.Close()
		return
	}
	rf, err := dir.Open(".")
	if err != nil {
		dir.Close()
		return
	}
	expected, idErr := calendarHandleFileID(windows.Handle(rf.Fd()))
	rf.Close()
	if idErr != nil {
		dir.Close()
		return
	}
	// Close the pinned root before cleanup. Go's path-based os.OpenRoot opens its
	// directory without FILE_SHARE_DELETE, so a DELETE handle opened while such a
	// root is live is refused with ERROR_SHARING_VIOLATION and stale fallbacks
	// were never reclaimed. The child is then reopened strictly relative to the
	// verified parent handle and must still carry the exact file ID captured from
	// the validated root before it is marked for deletion.
	dir.Close()
	deleteCalendarChildByID(parentRoot, name, expected, true)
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
