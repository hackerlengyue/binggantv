package player

import (
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"binggantv/internal/winproc"
)

var externalLookPath = winproc.LookPathEXE

func configureExternalCommand(cmd *exec.Cmd) {
	// Console builds of mpv still create a video window. SW_HIDE can hide it.
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
}

func readWindowsExternalRegistryPaths(kind ExternalPlayerKind) []string {
	return windowsExternalRegistryPaths(kind, readExternalRegistryString)
}

func windowsExternalRegistryPaths(kind ExternalPlayerKind, readRegistryString func(registry.Key, string, string, uint32) string) []string {
	if kind != ExternalVLC && kind != ExternalPotPlayer && kind != ExternalMPV {
		return nil
	}
	var paths []string
	appendEXE := func(path string) {
		if isAbsoluteWindowsEXE(path) {
			paths = append(paths, path)
		}
	}
	appendFromDir := func(dir, name string) {
		if !winproc.IsAbsoluteWindowsDrivePath(dir) {
			return
		}
		// Keep parent segments visible to the validator before any path cleaning.
		appendEXE(strings.TrimRight(dir, `/\`) + `\` + name)
	}
	names := windowsExternalNames(kind)
	for _, root := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		// Query both registry views, including HKLM\SOFTWARE\WOW6432Node.
		for _, view := range []uint32{registry.WOW64_64KEY, registry.WOW64_32KEY} {
			access := registry.QUERY_VALUE | view
			switch kind {
			case ExternalVLC:
				if dir := readRegistryString(root, `SOFTWARE\VideoLAN\VLC`, "InstallDir", access); dir != "" {
					appendFromDir(dir, "vlc.exe")
				}
			case ExternalPotPlayer:
				for _, key := range []string{`SOFTWARE\DAUM\PotPlayer64`, `SOFTWARE\DAUM\PotPlayer`} {
					path := readRegistryString(root, key, "ProgramPath", access)
					if path == "" {
						continue
					}
					dir := path
					if isAbsoluteWindowsEXE(path) {
						paths = append(paths, path)
						dir = filepath.Dir(path)
					}
					for _, name := range names {
						appendFromDir(dir, name)
					}
				}
			}
			for _, name := range names {
				key := `SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\` + name
				appendEXE(readRegistryString(root, key, "", access))
			}
		}
	}
	return paths
}

func readExternalRegistryString(root registry.Key, key, name string, access uint32) string {
	handle, err := registry.OpenKey(root, key, access)
	if err != nil {
		return ""
	}
	defer handle.Close()
	path, valueType, err := handle.GetStringValue(name)
	if err != nil {
		return ""
	}
	if valueType == registry.EXPAND_SZ {
		path, err = registry.ExpandString(path)
		if err != nil {
			return ""
		}
	}
	return strings.Trim(strings.TrimSpace(path), `"`)
}
