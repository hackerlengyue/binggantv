//go:build linux

package mpvbackend

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/ebitengine/purego"
)

// lcNumeric is the LC_NUMERIC category number. glibc's bits/locale.h and musl's
// locale.h both define LC_NUMERIC as 1, so the constant is safe across the libc
// implementations a Go binary links against.
const lcNumeric = 1

// setLocaleFn mirrors libc's `char *setlocale(int category, const char *locale)`.
// A nil locale argument queries without changing anything; a nil return means
// the request failed.
type setLocaleFn func(category int32, locale *byte) *byte

// Locale state for the in-process libmpv backend.
//
// mpv_create() returns NULL unless setlocale(LC_NUMERIC, NULL) already reports
// "C" or "POSIX". On Linux the GTK startup path in mygo.App.Run()
// (gtk_init_check) hands the desktop locale - zh_CN.UTF-8, de_DE.UTF-8, ... - to
// every LC_* category, so in-process playback failed on every non-C desktop
// before this hook. The C locale is restored before libmpv is loaded and again
// immediately before mpv_create(), because GTK or a lazily loaded dependency can
// set the locale again after loadMPV() ran.
//
// setlocale changes process-wide state and libc does not serialize it, so every
// call is made under localeMu. The resolved function pointer is cached for the
// process lifetime: resolving it per create would leak a dlopen reference each
// time.
var (
	localeMu    sync.Mutex
	localeOnce  sync.Once
	setLocale   setLocaleFn
	cLocaleName = []byte("C\x00")
)

// ensureCLocaleNumeric forces LC_NUMERIC to "C" so mpv_create accepts the
// process. When libc's setlocale cannot be resolved it does nothing and lets
// mpv_create report the failure itself.
func ensureCLocaleNumeric() {
	fn := resolveSetLocale()
	if fn == nil {
		return
	}
	localeMu.Lock()
	defer localeMu.Unlock()
	fn(lcNumeric, &cLocaleName[0])
	runtime.KeepAlive(cLocaleName)
}

// resolveSetLocale caches libc's setlocale and keeps its library loaded while
// the function pointer is in use.
func resolveSetLocale() setLocaleFn {
	localeOnce.Do(func() {
		if symbol := lookupSetLocaleSymbol("libc.so.6"); symbol != 0 {
			purego.RegisterFunc(&setLocale, symbol)
		}
	})
	return setLocale
}

// lookupSetLocaleSymbol probes the glibc soname first. On musl it can find
// setlocale through the already loaded global symbols without opening another
// handle. Dlopen with an empty Go string passes a C string, not a null pointer.
func lookupSetLocaleSymbol(libcPath string) uintptr {
	handle, err := purego.Dlopen(libcPath, purego.RTLD_LAZY|purego.RTLD_LOCAL)
	if err == nil {
		if symbol, err := purego.Dlsym(handle, "setlocale"); err == nil {
			return symbol
		}
		_ = purego.Dlclose(handle)
	}
	symbol, _ := purego.Dlsym(purego.RTLD_DEFAULT, "setlocale")
	return symbol
}

// validateLinuxLibMPVOverride checks an explicit KANKAN_LIBMPV / MPV_LIBRARY
// value the way libmpv_windows.go checks its DLL overrides. The value must be an
// absolute path, so neither a relative "./libmpv.so" nor a bare "libmpv.so"
// soname can be satisfied out of the current directory. The target must be a
// regular file with group and world write permissions disabled. Stat follows
// symlinks and checks the resolved file.
func validateLinuxLibMPVOverride(raw string) (string, error) {
	override := strings.TrimSpace(raw)
	if override == "" {
		return "", errors.New("libmpv override is empty")
	}
	if !filepath.IsAbs(override) {
		return "", fmt.Errorf("libmpv override must be an absolute path: %q", override)
	}
	override = filepath.Clean(override)
	info, err := os.Stat(override)
	if err != nil {
		return "", fmt.Errorf("libmpv override %q: %w", override, err)
	}
	mode := info.Mode()
	if !mode.IsRegular() {
		return "", fmt.Errorf("libmpv override %q must be a regular file", override)
	}
	if mode&0o022 != 0 {
		return "", fmt.Errorf("libmpv override %q is group- or world-writable (%v)", override, mode)
	}
	return override, nil
}

// openLibMPVWith tries an explicitly configured copy first (AppImage, distro
// bundles), then the copies shipped next to the executable, and finally the
// system sonames through the dynamic loader, which also honours
// LD_LIBRARY_PATH. An invalid override stops discovery before opening a library.
func openLibMPVWith(openCandidate func(string, int) (uintptr, error)) (uintptr, string, error) {
	var candidates []string
	for _, env := range libMPVOverrideEnv {
		raw := os.Getenv(env)
		if raw == "" {
			continue
		}
		override, err := validateLinuxLibMPVOverride(raw)
		if err != nil {
			return 0, "", fmt.Errorf("%s: %w", env, err)
		}
		candidates = append(candidates, override)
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

	var failures []error
	seen := make(map[string]bool, len(candidates))
	for _, path := range candidates {
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		handle, err := openCandidate(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err == nil && handle != 0 {
			return handle, path, nil
		}
		failures = append(failures, fmt.Errorf("%s: %w", path, err))
	}
	return 0, "", errors.Join(failures...)
}

func loadMPV() (*mpvLib, error) {
	loadOnce.Do(func() {
		// mpv_create refuses to run under a desktop LC_NUMERIC. Restore the C
		// locale before the library is even loaded, so its own constructors and
		// the create call below both see it.
		ensureCLocaleNumeric()
		loaded, loadErr = loadLinuxMPV(purego.Dlopen, bindLinuxMPV, purego.Dlclose)
	})
	return loaded, loadErr
}

func loadLinuxMPV(dlopen func(string, int) (uintptr, error), bind func(uintptr, *mpvLib) error, dlclose func(uintptr) error) (*mpvLib, error) {
	var lib *mpvLib
	_, _, err := openLibMPVWith(func(path string, flags int) (uintptr, error) {
		handle, err := dlopen(path, flags)
		if err != nil {
			return 0, err
		}
		if handle == 0 {
			return 0, errors.New("dlopen returned null handle")
		}
		candidate := &mpvLib{}
		if err := bind(handle, candidate); err != nil {
			_ = dlclose(handle)
			return 0, err
		}
		lib = candidate
		return handle, nil
	})
	if err != nil {
		return nil, fmt.Errorf("%w: no usable libmpv: %w", errors.ErrUnsupported, err)
	}
	return lib, nil
}

func bindLinuxMPV(handle uintptr, lib *mpvLib) error {
	if err := bindRequiredLibFuncs(handle, lib); err != nil {
		return err
	}
	bindOptionalLibFunc(&lib.waitEvent, handle, "mpv_wait_event")
	bindOptionalLibFunc(&lib.observeProperty, handle, "mpv_observe_property")
	bindOptionalLibFunc(&lib.commandRet, handle, "mpv_command_ret")
	bindOptionalLibFunc(&lib.errorString, handle, "mpv_error_string")
	return nil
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
	purego.RegisterLibFunc(&lib.getProperty, handle, "mpv_get_property")
	purego.RegisterLibFunc(&lib.getPropertyString, handle, "mpv_get_property_string")
	purego.RegisterLibFunc(&lib.free, handle, "mpv_free")
	purego.RegisterLibFunc(&lib.freeNodeContents, handle, "mpv_free_node_contents")
	purego.RegisterLibFunc(&lib.command, handle, "mpv_command")
	purego.RegisterLibFunc(&lib.setWakeupCallback, handle, "mpv_set_wakeup_callback")
	purego.RegisterLibFunc(&lib.renderContextCreate, handle, "mpv_render_context_create")
	purego.RegisterLibFunc(&lib.renderContextRender, handle, "mpv_render_context_render")
	purego.RegisterLibFunc(&lib.renderContextUpdate, handle, "mpv_render_context_update")
	purego.RegisterLibFunc(&lib.renderSetUpdateCallback, handle, "mpv_render_context_set_update_callback")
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
