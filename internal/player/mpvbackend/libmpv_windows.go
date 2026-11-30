//go:build windows

package mpvbackend

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/windows"

	"binggantv/internal/winproc"
)

const (
	mpvFormatInt64           = 4
	mpvFormatNodeMap         = 8
	mpvEndFileReasonRedirect = 5
)

// mpvNodeList mirrors mpv_node_list from mpv/client.h.
type mpvNodeList struct {
	num    int32
	values *mpvNode
	keys   **byte
}

var (
	mpvCommandRet       func(handle uintptr, args **byte, result *mpvNode) int32
	mpvFreeNodeContents func(result *mpvNode)
	mpvErrorString      func(code int32) unsafe.Pointer
)

// isAdminInstallRoot validates the syntax of a Program Files discovery root.
func isAdminInstallRoot(root string) bool {
	return winproc.IsAbsoluteWindowsDrivePath(strings.TrimSpace(root))
}

// ensureCLocaleNumeric is a no-op on Windows: the CRT does not install the
// desktop locale into LC_NUMERIC before main, so mpv_create's setlocale check
// already passes. It exists so mpv_backend.go can call the guard on every
// platform that runs the in-process libmpv backend.
func ensureCLocaleNumeric() {}

func libMPVDLLCandidates(exeDir string) []string {
	var candidates []string
	for _, env := range []string{"KANKAN_LIBMPV", "MPV_LIBRARY"} {
		if path := strings.TrimSpace(os.Getenv(env)); path != "" {
			candidates = append(candidates, path)
		}
	}
	if filepath.IsAbs(exeDir) {
		candidates = append(candidates,
			filepath.Join(exeDir, "bin", "libmpv-2.dll"),
			filepath.Join(exeDir, "bin", "mpv-2.dll"),
			filepath.Join(exeDir, "libmpv-2.dll"),
			filepath.Join(exeDir, "mpv-2.dll"),
			filepath.Join(exeDir, "lib", "libmpv-2.dll"),
			filepath.Join(exeDir, "libmpv-1.dll"),
			filepath.Join(exeDir, "mpv-1.dll"),
		)
	}
	// Only machine-wide, admin-protected install roots are probed implicitly.
	// The previous %LOCALAPPDATA%\Programs and %USERPROFILE%\scoop candidates
	// were dropped: those directories are writable by the user whose playback
	// this DLL code runs in, so probing them silently turned a per-user write
	// into native code execution. Explicit overrides still cover such installs.
	addInstall := func(env string, parts ...string) {
		root := strings.TrimSpace(os.Getenv(env))
		if !isAdminInstallRoot(root) {
			return
		}
		candidates = append(candidates, filepath.Join(append([]string{root}, parts...)...))
	}
	addInstall("ProgramFiles", "mpv.net", "libmpv-2.dll")
	addInstall("ProgramFiles", "mpv", "libmpv-2.dll")
	return candidates
}

func loadMPV() (*mpvLib, error) {
	loadOnce.Do(func() {
		exeDir := ""
		if exe, err := os.Executable(); err == nil {
			exeDir = filepath.Dir(exe)
		}
		loaded, loadErr = loadMPVDLL(libMPVDLLCandidates(exeDir))
	})
	return loaded, loadErr
}

func loadMPVDLL(candidates []string) (*mpvLib, error) {
	var failures []error
	seen := make(map[string]bool, len(candidates))
	for _, path := range candidates {
		if !filepath.IsAbs(path) {
			failures = append(failures, fmt.Errorf("libmpv DLL override must be an absolute path: %q", path))
			continue
		}
		path = filepath.Clean(path)
		key := strings.ToLower(path)
		if seen[key] {
			continue
		}
		seen[key] = true

		// Limit dependency lookup to the DLL directory and the trusted
		// default directories (application, system, and explicitly added).
		dll, err := windows.LoadLibraryEx(path, 0, windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR|windows.LOAD_LIBRARY_SEARCH_DEFAULT_DIRS)
		if err != nil {
			failures = append(failures, fmt.Errorf("load %s: %w", path, err))
			continue
		}
		lib := &mpvLib{}
		if err := bindRequiredMPVDLLFuncs(dll, lib); err != nil {
			_ = windows.FreeLibrary(dll)
			failures = append(failures, fmt.Errorf("%s: %w", path, err))
			continue
		}
		if lib.waitEvent != nil {
			_ = bindMPVDLLFunc(dll, &mpvCommandRet, "mpv_command_ret")
			_ = bindMPVDLLFunc(dll, &mpvFreeNodeContents, "mpv_free_node_contents")
			_ = bindMPVDLLFunc(dll, &mpvErrorString, "mpv_error_string")
		}
		// Keep the loader's reference for the process lifetime. Handles and
		// render contexts can continue to call the DLL after this returns.
		return lib, nil
	}
	unsupported := fmt.Errorf("%w: no usable libmpv DLL", errors.ErrUnsupported)
	return nil, errors.Join(unsupported, errors.Join(failures...))
}

func bindRequiredMPVDLLFuncs(dll windows.Handle, lib *mpvLib) error {
	required := []struct {
		dst  any
		name string
	}{
		{&lib.create, "mpv_create"},
		{&lib.initialize, "mpv_initialize"},
		{&lib.terminateDestroy, "mpv_terminate_destroy"},
		{&lib.setOptionString, "mpv_set_option_string"},
		{&lib.setPropertyString, "mpv_set_property_string"},
		{&lib.getPropertyString, "mpv_get_property_string"},
		{&lib.free, "mpv_free"},
		{&lib.command, "mpv_command"},
		{&lib.wakeup, "mpv_wakeup"},
		{&lib.renderContextCreate, "mpv_render_context_create"},
		{&lib.renderContextRender, "mpv_render_context_render"},
		{&lib.renderContextUpdate, "mpv_render_context_update"},
		{&lib.renderContextFree, "mpv_render_context_free"},
	}
	for _, symbol := range required {
		if err := bindMPVDLLFunc(dll, symbol.dst, symbol.name); err != nil {
			return err
		}
	}
	// purego passes the double timeout in argument slot two. Go's Windows
	// amd64 syscall trampoline copies that slot into XMM1. On arm64,
	// purego uses the platform's floating-point registers directly.
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
		return bindMPVDLLFunc(dll, &lib.waitEvent, "mpv_wait_event")
	}
	return nil
}

func bindMPVDLLFunc(dll windows.Handle, dst any, name string) (err error) {
	addr, err := windows.GetProcAddress(dll, name)
	if err != nil {
		return fmt.Errorf("missing %s: %w", name, err)
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("cannot bind %s: %v", name, r)
		}
	}()
	purego.RegisterFunc(dst, addr)
	return nil
}

// Keep event and playlist entry handling in step with libmpv_linux.go.
func (b *Backend) configureEvents() {
	if b.lib.waitEvent != nil && mpvCommandRet != nil && mpvFreeNodeContents != nil {
		b.loadFileWithEntryID = loadMPVPlaylistEntry
	}
}

// The command result identifies the newly inserted entry even if the old
// file is still unloading or the new file has already failed by the time
// the command returns. Older APIs may return no ID and use stats polling.
func loadMPVPlaylistEntry(handle uintptr, url string) (int64, int32) {
	command, filename, mode := cString("loadfile"), cString(url), cString("replace")
	args := [...]*byte{&command[0], &filename[0], &mode[0], nil}
	var result mpvNode
	rc := mpvCommandRet(handle, &args[0], &result)
	runtime.KeepAlive(args)
	if rc < 0 {
		return 0, rc
	}
	defer mpvFreeNodeContents(&result)
	return playlistEntryID(&result), rc
}

func playlistEntryID(result *mpvNode) int64 {
	if result.format != mpvFormatNodeMap {
		return 0
	}
	list := *(**mpvNodeList)(unsafe.Pointer(&result.u))
	if list == nil || list.num <= 0 {
		return 0
	}
	keys := unsafe.Slice(list.keys, list.num)
	values := unsafe.Slice(list.values, list.num)
	for i, key := range keys {
		if values[i].format == mpvFormatInt64 && goStringFromC(unsafe.Pointer(key)) == "playlist_entry_id" {
			return int64(values[i].u)
		}
	}
	return 0
}

// drainEvents consumes the mpv event queue without blocking. It runs on the
// pollLoop goroutine (the only caller of mpv_wait_event), so event data
// pointers are copied immediately, before the next wait call invalidates
// them.
func (b *Backend) drainEvents() {
	if b.lib.waitEvent == nil {
		return
	}
	b.openMu.Lock()
	defer b.openMu.Unlock()

	handle := b.handle
	if handle == 0 {
		return
	}
	for n := 0; n < 64; n++ {
		eventPtr := b.lib.waitEvent(handle, 0)
		if eventPtr == nil {
			return
		}
		event := (*mpvEvent)(eventPtr)
		switch event.eventID {
		case mpvEventIDNone:
			return
		case mpvEventIDEndFile:
			if event.data == nil || len(b.activePlaylistEntries) == 0 {
				continue
			}
			end := (*mpvEventEndFile)(event.data)
			if !slices.ContainsFunc(b.activePlaylistEntries, func(entries playlistEntryRange) bool {
				return end.playlistEntryID >= entries.first && end.playlistEntryID-entries.first < entries.count
			}) {
				continue
			}
			switch end.reason {
			case mpvEndFileReasonRedirect:
				// A playlist can insert more entries into this same load.
				if end.playlistInsertID > 0 && end.playlistInsertNumItems > 0 {
					b.activePlaylistEntries = append(b.activePlaylistEntries, playlistEntryRange{
						first: end.playlistInsertID,
						count: int64(end.playlistInsertNumItems),
					})
				}
			case mpvEndFileReasonError:
				// END_FILE carries an entry ID and error code. Log messages
				// carry no entry ID and are queued separately.
				message := ""
				if mpvErrorString != nil {
					message = goStringFromC(mpvErrorString(end.err))
				}
				if message == "" {
					message = fmt.Sprintf("mpv playback error (%d)", end.err)
				}
				b.notePlaybackError(message)
			}
		}
	}
}
