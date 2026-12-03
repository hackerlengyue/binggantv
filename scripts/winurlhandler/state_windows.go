//go:build windows

package winurlhandler

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"

	"golang.org/x/sys/windows"
)

// stateDirectory returns the per-user private directory that holds capture
// state. os.Chmod(0600) on Windows leaves inherited ACLs in place, so the
// directory gets an explicit protected DACL: the file created inside then
// inherits access for the installing user only (plus SYSTEM and
// Administrators for recovery), never for other users on the machine.
//
// Every app-owned component is opened and validated on its own BEFORE it is
// created or its DACL is rewritten. Checking only the final directory would
// let a junction planted at the parent %LOCALAPPDATA%\BingganTV redirect the
// helper and apply its protected DACL to an arbitrary target.
func stateDirectory() (string, error) {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		var err error
		base, err = os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("cannot locate the user's local application data: %w", err)
		}
	}
	return ensureStateDirectory(base)
}

// ensureStateDirectory creates base\BingganTV\urlscheme-state one component at
// a time. Every component that already exists is opened with
// FILE_FLAG_OPEN_REPARSE_POINT and rejected when it is a reparse point (or not
// a directory); a missing component is created only after its parent passed
// that check, and is validated again immediately afterwards. Only after the
// whole app-owned chain is verified is the final directory's DACL replaced.
func ensureStateDirectory(base string) (string, error) {
	if base == "" {
		return "", fmt.Errorf("the trusted state directory base is empty")
	}
	_, err := walkStateDirectoryComponents(base, func(path string) error {
		handle, _, err := openStateComponent(path)
		if errors.Is(err, fs.ErrNotExist) {
			if err := os.Mkdir(path, 0o700); err != nil {
				return fmt.Errorf("cannot create state directory %s: %w", path, err)
			}
			handle, _, err = openStateComponent(path)
		}
		if err != nil {
			return err
		}
		windows.CloseHandle(handle)
		return nil
	})
	if err != nil {
		return "", err
	}
	dir := stateDirectoryPath(base)
	if err := restrictDirectoryToCurrentUser(dir); err != nil {
		return "", err
	}
	return dir, nil
}

func currentUserSID() (string, error) {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return "", err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", err
	}
	return user.User.Sid.String(), nil
}

// openStateComponent opens one app-owned directory component without following
// a reparse point and verifies that it is a real directory on a disk volume.
// Components are opened one step at a time, so a junction planted at any
// app-owned level (not only the final urlscheme-state directory) is rejected
// before the helper creates a subdirectory or rewrites a DACL through it.
func openStateComponent(path string) (windows.Handle, windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	name, err := stateSecurityPath(path)
	if err != nil {
		return 0, info, err
	}
	const access = windows.READ_CONTROL | windows.WRITE_DAC | windows.FILE_READ_ATTRIBUTES
	handle, err := windows.CreateFile(name, access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return 0, info, fs.ErrNotExist
		}
		return 0, info, fmt.Errorf("cannot open %s: %w", path, err)
	}
	fileType, err := windows.GetFileType(handle)
	if err != nil {
		windows.CloseHandle(handle)
		return 0, info, fmt.Errorf("cannot inspect %s: %w", path, err)
	}
	if fileType != windows.FILE_TYPE_DISK {
		windows.CloseHandle(handle)
		return 0, info, fmt.Errorf("%s is not on a disk volume", path)
	}
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		windows.CloseHandle(handle)
		return 0, info, fmt.Errorf("cannot inspect %s: %w", path, err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		windows.CloseHandle(handle)
		return 0, info, fmt.Errorf("refusing to use state directory %s: it is a reparse point", path)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		windows.CloseHandle(handle)
		return 0, info, fmt.Errorf("refusing to use %s: it is not a directory", path)
	}
	return handle, info, nil
}

// restrictDirectoryToCurrentUser replaces the directory's DACL with a
// protected, inheritable one that only names the current user, SYSTEM and
// Administrators. Reapplying it on every run also repairs a directory created
// by an older release that relied on inherited permissions.
//
// The DACL is written through a handle opened with FILE_FLAG_OPEN_REPARSE_POINT
// and verified to be a real directory that is not a reparse point. A path-based
// SetFileSecurityW would follow a junction planted at the capture directory
// instead and rewrite the security of whatever it points at.
func restrictDirectoryToCurrentUser(dir string) error {
	handle, _, err := openStateComponent(dir)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	sid, err := currentUserSID()
	if err != nil {
		return fmt.Errorf("cannot determine the current user: %w", err)
	}
	descriptor, err := windows.SecurityDescriptorFromString(stateDirectorySDDL(sid))
	if err != nil {
		return fmt.Errorf("cannot build the state directory security descriptor: %w", err)
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return fmt.Errorf("cannot read the state directory DACL: %w", err)
	}
	if dacl == nil {
		return fmt.Errorf("state directory security descriptor has no DACL")
	}
	securityInfo := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION | windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if err := windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT, securityInfo, nil, nil, dacl, nil); err != nil {
		return fmt.Errorf("cannot restrict the state directory %s: %w", dir, err)
	}
	// The DACL points into descriptor, so keep it alive across the call.
	runtime.KeepAlive(descriptor)
	return nil
}

// stateSecurityPath converts dir to the \\?\-prefixed spelling CreateFile
// needs beyond MAX_PATH, matching internal/epg/calendar_perm_windows.go.
func stateSecurityPath(dir string) (*uint16, error) {
	if dir == "" {
		return nil, fmt.Errorf("empty state directory path")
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
