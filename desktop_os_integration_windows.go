//go:build windows

package main

import (
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	screenshotShell32     = windows.NewLazySystemDLL("shell32.dll")
	screenshotILCreate    = screenshotShell32.NewProc("ILCreateFromPathW")
	screenshotILFree      = screenshotShell32.NewProc("ILFree")
	screenshotSelectItems = screenshotShell32.NewProc("SHOpenFolderAndSelectItems")
)

func init() {
	windowsSyncFileAssociations = syncWindowsFileAssociationCommands
	windowsRecordURLSchemeOwner = recordWindowsURLSchemeOwner
	selectScreenshotInExplorer = selectWindowsScreenshot
	configureScreenshotRevealProcess = func(cmd *exec.Cmd) {
		if len(cmd.Args) == 2 && strings.HasPrefix(cmd.Args[1], "/select,") {
			cmd.SysProcAttr = &syscall.SysProcAttr{
				CmdLine: syscall.EscapeArg(cmd.Path) + " " + screenshotExplorerSelectionArg(cmd.Args[1]),
			}
		}
	}
}

func selectWindowsScreenshot(path string) bool {
	file, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	switch windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE) {
	case nil, syscall.Errno(windows.S_FALSE):
		defer windows.CoUninitialize()
	case syscall.Errno(windows.RPC_E_CHANGED_MODE):
		// This thread already has a COM apartment.
	default:
		return false
	}
	pidl, _, _ := screenshotILCreate.Call(uintptr(unsafe.Pointer(file)))
	if pidl == 0 {
		return false
	}
	defer screenshotILFree.Call(pidl)
	// A zero item count selects the item described by the absolute PIDL.
	hr, _, _ := screenshotSelectItems.Call(pidl, 0, 0, 0)
	return uint32(hr) == uint32(windows.S_OK)
}

func currentWindowsExecutable() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if realPath, err := filepath.EvalSymlinks(exe); err == nil && strings.TrimSpace(realPath) != "" {
		exe = realPath
	}
	return exe
}

func windowsExeExists(path string) bool {
	p := strings.TrimSpace(path)
	if p == "" {
		return true
	}
	info, err := os.Stat(p)
	if err == nil {
		return !info.IsDir()
	}
	// Only treat an explicit missing-file error as stale; permission or
	// transient I/O errors stay conservative so a working handler is preserved.
	return !errors.Is(err, os.ErrNotExist)
}

func readRegistryDefaultString(root registry.Key, subkey string) (val string, readable bool, exists bool) {
	key, err := registry.OpenKey(root, subkey, registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return "", true, false
		}
		return "", false, true
	}
	defer key.Close()
	s, _, err := key.GetStringValue("")
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return "", true, false
		}
		return "", false, true
	}
	return s, true, true
}

func writeHKCUDefaultString(subkey, val string) {
	if strings.TrimSpace(subkey) == "" || strings.TrimSpace(val) == "" {
		return
	}
	key, _, err := registry.CreateKey(registry.CURRENT_USER, subkey, registry.SET_VALUE)
	if err != nil {
		return
	}
	_ = key.SetStringValue("", val)
	_ = key.Close()
}

func recordWindowsURLSchemeOwner(scheme string) {
	cmd, readable, _ := readRegistryDefaultString(registry.CURRENT_USER, `Software\Classes\`+scheme+`\shell\open\command`)
	if !readable || strings.TrimSpace(cmd) == "" {
		if exe := strings.TrimSpace(currentWindowsExecutable()); exe != "" {
			cmd = windowsOpenCommandForExe(exe)
		}
	}
	if strings.TrimSpace(cmd) != "" {
		writeHKCUDefaultString(windowsURLProtocolMarkerKey(scheme), cmd)
	}
}

// HKCR merges per-user and machine-wide registrations. Claim a scheme when it
// is missing/empty, or when HKCU holds a stale registration whose exact command
// matches our recorded ownership marker AND whose old executable no longer
// exists on disk. Working installed handlers, unreadable keys, and foreign
// handlers are left untouched.
func windowsURLSchemeClaimed(scheme string) bool {
	hkcrCmd, readable, _ := readRegistryDefaultString(registry.CLASSES_ROOT, scheme+`\shell\open\command`)
	if !readable {
		return true
	}
	hkcuCmd, hkcuReadable, _ := readRegistryDefaultString(registry.CURRENT_USER, `Software\Classes\`+scheme+`\shell\open\command`)
	if !hkcuReadable {
		return true
	}
	recordedCmd, markerReadable, _ := readRegistryDefaultString(registry.CURRENT_USER, windowsURLProtocolMarkerKey(scheme))
	if !markerReadable {
		return true
	}
	exe := strings.TrimSpace(currentWindowsExecutable())
	// Seed the ownership marker when HKCU already points at this exact running
	// executable so a future portable-folder move can prove ownership cleanly.
	// Only a command whose executable boundary is certain may seed ownership:
	// an ambiguous unquoted command can be misread as a different executable.
	if strings.TrimSpace(recordedCmd) == "" && strings.TrimSpace(hkcuCmd) != "" && exe != "" &&
		windowsCommandExecutableBoundaryCertain(hkcuCmd) &&
		sameWindowsExePath(parseWindowsCommandExecutable(hkcuCmd), exe) {
		writeHKCUDefaultString(windowsURLProtocolMarkerKey(scheme), hkcuCmd)
		recordedCmd = hkcuCmd
	}
	return windowsURLSchemeClaimedState(hkcrCmd, hkcuCmd, recordedCmd, exe, windowsExeExists)
}

// syncWindowsFileAssociationCommands updates existing per-user binggantv.<ext>
// file-association command and icon paths only when our exact recorded
// ownership marker matches and the old executable no longer exists on disk.
func syncWindowsFileAssociationCommands() {
	exe := strings.TrimSpace(currentWindowsExecutable())
	if exe == "" {
		return
	}
	wantCmd := windowsOpenCommandForExe(exe)
	wantIcon := windowsDefaultIconForExe(exe)
	for _, ext := range desktopFileAssociationExts {
		progID := `Software\Classes\binggantv.` + ext
		markerKey := windowsFileAssocMarkerKey(ext)
		cmdKey, err := registry.OpenKey(registry.CURRENT_USER, progID+`\shell\open\command`, registry.QUERY_VALUE|registry.SET_VALUE)
		if err != nil {
			continue
		}
		curCmd, _, err := cmdKey.GetStringValue("")
		if err == nil {
			recordedCmd, markerReadable, _ := readRegistryDefaultString(registry.CURRENT_USER, markerKey)
			if markerReadable {
				if strings.TrimSpace(recordedCmd) == "" && windowsCommandExecutableBoundaryCertain(curCmd) &&
					sameWindowsExePath(parseWindowsCommandExecutable(curCmd), exe) {
					writeHKCUDefaultString(markerKey, curCmd)
				} else if windowsFileAssocCommandNeedsUpdate(curCmd, recordedCmd, exe, windowsExeExists) {
					if setErr := cmdKey.SetStringValue("", wantCmd); setErr != nil {
						log.Printf("kankan: update file association command %q: %v", ext, setErr)
					} else {
						writeHKCUDefaultString(markerKey, wantCmd)
						if iconKey, iconErr := registry.OpenKey(registry.CURRENT_USER, progID+`\DefaultIcon`, registry.SET_VALUE); iconErr == nil {
							_ = iconKey.SetStringValue("", wantIcon)
							_ = iconKey.Close()
						}
					}
				}
			}
		}
		_ = cmdKey.Close()
	}
}
