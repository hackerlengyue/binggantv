//go:build windows

package mpvbackend

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/windows"
)

// isAdminInstallRoot validates the syntax of a Program Files discovery root.
func isAdminInstallRoot(root string) bool {
	return validWindowsLibMPVPath(strings.TrimSpace(root))
}

// ensureCLocaleNumeric is a no-op on Windows: the CRT does not install the
// desktop locale into LC_NUMERIC before main, so mpv_create's setlocale check
// already passes. It exists so mpv_backend.go can call the guard on every
// platform that runs the in-process libmpv backend.
func ensureCLocaleNumeric() {}

func libMPVDLLCandidates(exeDir string) []string {
	var candidates []string
	for _, env := range libMPVOverrideEnv {
		if path := strings.TrimSpace(os.Getenv(env)); path != "" {
			candidates = append(candidates, path)
		}
	}
	if validWindowsLibMPVPath(exeDir) {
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
	for _, name := range []string{"libmpv-2.dll", "mpv-2.dll"} {
		addInstall("ProgramFiles", "mpv.net", name)
		addInstall("ProgramFiles", "mpv", name)
	}
	return candidates
}

func loadMPV() (*mpvLib, error) {
	loadOnce.Do(func() {
		exeDir := ""
		if exe, err := os.Executable(); err == nil && validWindowsLibMPVPath(exe) {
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
		if !validWindowsLibMPVPath(path) {
			failures = append(failures, fmt.Errorf("libmpv DLL candidate must be an absolute path on a Windows drive without parent-directory segments: %q", path))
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
			_ = bindMPVDLLFunc(dll, &lib.observeProperty, "mpv_observe_property")
			_ = bindMPVDLLFunc(dll, &lib.commandRet, "mpv_command_ret")
			_ = bindMPVDLLFunc(dll, &lib.errorString, "mpv_error_string")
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
		{&lib.getProperty, "mpv_get_property"},
		{&lib.getPropertyString, "mpv_get_property_string"},
		{&lib.free, "mpv_free"},
		{&lib.freeNodeContents, "mpv_free_node_contents"},
		{&lib.command, "mpv_command"},
		{&lib.setWakeupCallback, "mpv_set_wakeup_callback"},
		{&lib.renderSetUpdateCallback, "mpv_render_context_set_update_callback"},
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
