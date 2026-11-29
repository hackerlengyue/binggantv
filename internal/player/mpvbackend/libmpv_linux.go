//go:build linux

package mpvbackend

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego"
)

// openLibMPV tries the copies shipped next to the executable first (AppImage,
// distro bundles) and then the system sonames through the dynamic loader,
// which also honours LD_LIBRARY_PATH.
func openLibMPV() (uintptr, string, error) {
	var candidates []string
	for _, env := range []string{"KANKAN_LIBMPV", "MPV_LIBRARY"} {
		if p := os.Getenv(env); p != "" {
			candidates = append(candidates, p)
		}
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "libmpv.so.2"),
			filepath.Join(dir, "lib", "libmpv.so.2"),
			filepath.Join(dir, "libmpv.so.1"),
			filepath.Join(dir, "lib", "libmpv.so.1"),
			filepath.Join(dir, "libmpv.so"),
			filepath.Join(dir, "..", "lib", "libmpv.so.2"),
		)
	}
	candidates = append(candidates,
		"libmpv.so.2",
		"libmpv.so.1",
		"libmpv.so",
	)

	var lastErr error
	seen := make(map[string]bool, len(candidates))
	for _, path := range candidates {
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		handle, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err == nil && handle != 0 {
			return handle, path, nil
		}
		lastErr = err
	}
	return 0, "", lastErr
}

func loadMPV() (*mpvLib, error) {
	loadOnce.Do(func() {
		handle, path, dlErr := openLibMPV()
		if handle == 0 {
			loadErr = errors.Join(errors.ErrUnsupported, fmt.Errorf("libmpv not found: %v", dlErr))
			return
		}
		lib := &mpvLib{}
		if err := bindRequiredLibFuncs(handle, lib); err != nil {
			_ = purego.Dlclose(handle)
			loadErr = fmt.Errorf("%w: %s: %v", errors.ErrUnsupported, path, err)
			return
		}
		bindOptionalLibFunc(&lib.waitEvent, handle, "mpv_wait_event")
		bindOptionalLibFunc(&lib.requestLogMessages, handle, "mpv_request_log_messages")
		loaded = lib
	})
	return loaded, loadErr
}

func bindRequiredLibFuncs(handle uintptr, lib *mpvLib) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("libmpv symbol load failed: %v", r)
		}
	}()
	purego.RegisterLibFunc(&lib.create, handle, "mpv_create")
	purego.RegisterLibFunc(&lib.initialize, handle, "mpv_initialize")
	purego.RegisterLibFunc(&lib.terminateDestroy, handle, "mpv_terminate_destroy")
	purego.RegisterLibFunc(&lib.setOptionString, handle, "mpv_set_option_string")
	purego.RegisterLibFunc(&lib.setPropertyString, handle, "mpv_set_property_string")
	purego.RegisterLibFunc(&lib.getPropertyString, handle, "mpv_get_property_string")
	purego.RegisterLibFunc(&lib.free, handle, "mpv_free")
	purego.RegisterLibFunc(&lib.command, handle, "mpv_command")
	purego.RegisterLibFunc(&lib.wakeup, handle, "mpv_wakeup")
	purego.RegisterLibFunc(&lib.renderContextCreate, handle, "mpv_render_context_create")
	purego.RegisterLibFunc(&lib.renderContextRender, handle, "mpv_render_context_render")
	purego.RegisterLibFunc(&lib.renderContextUpdate, handle, "mpv_render_context_update")
	purego.RegisterLibFunc(&lib.renderContextFree, handle, "mpv_render_context_free")
	return nil
}

// bindOptionalLibFunc binds a symbol that older libmpv builds may lack. A
// missing symbol leaves the function pointer nil; callers check for nil.
func bindOptionalLibFunc(fn any, handle uintptr, name string) {
	symbol, err := purego.Dlsym(handle, name)
	if err != nil || symbol == 0 {
		return
	}
	defer func() { _ = recover() }()
	purego.RegisterFunc(fn, symbol)
}

// configureEvents enables error-level log messages so drainEvents can turn
// mpv's own diagnostics into a user-facing failure reason. END_FILE events
// are always delivered; only LOG_MESSAGE needs to be requested.
func (b *Backend) configureEvents() {
	if b.lib.requestLogMessages == nil {
		return
	}
	level := cString("error")
	b.lib.requestLogMessages(b.handle, &level[0])
	runtime.KeepAlive(level)
}

// drainEvents consumes the mpv event queue without blocking. It runs on the
// pollLoop goroutine (the only caller of mpv_wait_event), so event data
// pointers are copied immediately, before the next wait call invalidates
// them.
func (b *Backend) drainEvents() {
	if b.lib.waitEvent == nil {
		return
	}
	handle := b.handle
	if handle == 0 {
		return
	}
	pending := ""
	for n := 0; n < 64; n++ {
		eventPtr := b.lib.waitEvent(handle, 0)
		if eventPtr == nil {
			return
		}
		event := (*mpvEvent)(eventPtr)
		switch event.eventID {
		case mpvEventIDNone:
			return
		case mpvEventIDLogMessage:
			if event.data == nil {
				continue
			}
			message := (*mpvEventLogMessage)(event.data)
			if message.level == nil || message.text == nil {
				continue
			}
			if goStringFromC(unsafe.Pointer(message.level)) != "error" {
				continue
			}
			pending = goStringFromC(unsafe.Pointer(message.text))
			// mpv may deliver END_FILE on a later 100ms tick; keep the text on
			// the backend so it is not lost with this call's locals.
			b.notePendingLogError(pending)
		case mpvEventIDEndFile:
			if event.data == nil {
				continue
			}
			end := (*mpvEventEndFile)(event.data)
			if end.reason != mpvEndFileReasonError {
				continue
			}
			if pending == "" {
				pending = b.takePendingLogError()
			}
			if pending == "" {
				pending = fmt.Sprintf("mpv playback error (%d)", end.err)
			}
			b.notePlaybackError(pending)
		}
	}
}
