//go:build windows

package m3u

import (
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

// Windows drive types returned by GetDriveTypeW.
const (
	driveRemovable = 2
	driveFixed     = 3
	driveRemote    = 4
	driveRAMDisk   = 6
)

var procGetDriveTypeW = syscall.NewLazyDLL("kernel32.dll").NewProc("GetDriveTypeW")

// playlistLocalFilesystemTypes is unused on Windows: locality is decided by the
// drive type, not by a mount-table filesystem name.
var playlistLocalFilesystemTypes = map[string]struct{}{}

// playlistPathLocality reports whether path sits on a local fixed, removable or
// RAM disk. UNC shares and mapped network drives (DRIVE_REMOTE) are rejected,
// and an undeterminable volume is reported as unknown, so the caller keeps the
// historical last-comma split instead of probing.
func playlistPathLocality(path string) (local, known bool) {
	// Resolve relative paths first, exactly like the Linux/Darwin probes, so a
	// path is classified by the volume it actually lands on.
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	volume := filepath.VolumeName(path)
	if volume == "" {
		return false, false
	}
	// Extended-length local paths (\\?\C:\...) are ordinary drive paths, not
	// UNC shares. Strip the extended prefix before asking GetDriveTypeW. The
	// extended UNC form (\\?\UNC\server\share) stays remote.
	if len(volume) == 6 && strings.HasPrefix(volume, `\\?\`) && volume[5] == ':' {
		volume = volume[4:]
	} else if strings.HasPrefix(volume, `\\`) {
		// UNC share (\\server\share or \\?\UNC\server\share): remote by definition.
		return false, true
	}
	root, err := syscall.UTF16PtrFromString(volume + `\`)
	if err != nil {
		return false, false
	}
	kind, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(root)))
	switch uint32(kind) {
	case driveFixed, driveRemovable, driveRAMDisk:
		return true, true
	case driveRemote:
		return false, true
	default:
		// DRIVE_UNKNOWN, DRIVE_NO_ROOT_DIR or DRIVE_CDROM: do not probe.
		return false, true
	}
}
