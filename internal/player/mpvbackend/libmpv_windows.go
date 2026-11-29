//go:build windows

package mpvbackend

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/ebitengine/purego"
)

// mpvDLL keeps the loaded module alive for the process lifetime. libmpv
// cannot be unloaded while an mpv handle or render context exists, so there
// is nothing to FreeLibrary.
var mpvDLL *syscall.DLL

func openLibMPVDLL() (*syscall.DLL, string, error) {
	var candidates []string
	for _, env := range []string{"KANKAN_LIBMPV", "MPV_LIBRARY"} {
		if p := os.Getenv(env); p != "" {
			candidates = append(candidates, p)
		}
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "libmpv-2.dll"),
			filepath.Join(dir, "mpv-2.dll"),
			filepath.Join(dir, "libmpv-1.dll"),
			filepath.Join(dir, "mpv-1.dll"),
			filepath.Join(dir, "lib", "libmpv-2.dll"),
		)
	}
	candidates = append(candidates,
		"libmpv-2.dll",
		"mpv-2.dll",
		"libmpv-1.dll",
		"mpv-1.dll",
	)

	var lastErr error
	seen := make(map[string]bool, len(candidates))
	for _, path := range candidates {
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		dll, err := syscall.LoadDLL(path)
		if err == nil && dll != nil {
			return dll, path, nil
		}
		lastErr = err
	}
	return nil, "", lastErr
}

func loadMPV() (*mpvLib, error) {
	loadOnce.Do(func() {
		dll, path, loadDLLErr := openLibMPVDLL()
		if dll == nil {
			loadErr = errors.Join(errors.ErrUnsupported, fmt.Errorf("libmpv DLL not found: %v", loadDLLErr))
			return
		}
		mpvDLL = dll

		lib := &mpvLib{}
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
			proc, err := dll.FindProc(symbol.name)
			if err != nil {
				loadErr = fmt.Errorf("%w: %s is missing %s: %v",
					errors.ErrUnsupported, path, symbol.name, err)
				return
			}
			if err := registerProc(symbol.dst, proc); err != nil {
				loadErr = fmt.Errorf("%w: %s: %v", errors.ErrUnsupported, path, err)
				return
			}
		}
		// mpv_wait_event and mpv_request_log_messages are deliberately not
		// bound: see the comment on mpvLib.waitEvent. Polling covers their
		// role on Windows.
		loaded = lib
	})
	return loaded, loadErr
}

// registerProc binds one DLL export through purego. purego (rather than
// syscall.Proc.Call with uintptr arguments) keeps the binding typed, so
// pointer and integer conversions match the C signatures.
func registerProc(dst any, proc *syscall.Proc) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("cannot bind %s: %v", proc.Name, r)
		}
	}()
	purego.RegisterFunc(dst, proc.Addr())
	return nil
}

// configureEvents and drainEvents are no-ops on Windows: mpv_wait_event
// takes a C double timeout, and without cgo there is no way to place it in
// XMM1 (syscall.SyscallN and purego's Windows backend only fill integer
// registers). Playback failures therefore surface through the load timeout
// in pollStats instead.
func (b *Backend) configureEvents() {}

func (b *Backend) drainEvents() {}
