//go:build windows

package i18n

import (
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

var kernel32DLL = syscall.NewLazyDLL("kernel32.dll")

const windowsLocaleCacheTTL = 5 * time.Second

type windowsLocaleCacheEntry struct {
	locale  string
	expires time.Time
}

var (
	windowsLocaleCache atomic.Pointer[windowsLocaleCacheEntry]
	windowsLocaleMu    sync.Mutex
)

// platformSystemLocale queries kernel32 GetUserPreferredUILanguages (display UI language,
// falling back to GetUserDefaultLocaleName) without CGO so Windows desktop launches honor
// the Windows Display Language. Results are briefly cached so hot UI frames avoid repeated
// Win32 syscalls while still observing runtime display language changes.
func platformSystemLocale() string {
	now := time.Now()
	if cached := windowsLocaleCache.Load(); cached != nil && now.Before(cached.expires) {
		return cached.locale
	}
	windowsLocaleMu.Lock()
	defer windowsLocaleMu.Unlock()
	now = time.Now()
	if cached := windowsLocaleCache.Load(); cached != nil && now.Before(cached.expires) {
		return cached.locale
	}
	locale := queryWindowsSystemLocale(kernel32DLL)
	windowsLocaleCache.Store(&windowsLocaleCacheEntry{
		locale:  locale,
		expires: now.Add(windowsLocaleCacheTTL),
	})
	return locale
}

func invalidatePlatformLocaleCache() {
	windowsLocaleMu.Lock()
	windowsLocaleCache.Store(nil)
	windowsLocaleMu.Unlock()
}

func queryWindowsSystemLocale(kernel32 *syscall.LazyDLL) string {
	if langs := readWindowsPreferredUILanguages(kernel32); langs != "" {
		return langs
	}
	const localeNameMaxLength = 85
	buf := make([]uint16, localeNameMaxLength)
	proc := kernel32.NewProc("GetUserDefaultLocaleName")
	if err := proc.Find(); err != nil {
		return ""
	}
	r1, _, _ := proc.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if r1 > 0 && r1 <= uintptr(len(buf)) {
		return strings.TrimSpace(syscall.UTF16ToString(buf[:r1]))
	}
	return ""
}

func readWindowsPreferredUILanguages(kernel32 *syscall.LazyDLL) string {
	const (
		muiLanguageName         = 0x08
		errorInsufficientBuffer = 122
		maxPreferredLangChars   = 4096
	)
	proc := kernel32.NewProc("GetUserPreferredUILanguages")
	if err := proc.Find(); err != nil {
		return ""
	}
	for attempt := 0; attempt < 2; attempt++ {
		var numLangs, cchBuf uint32
		r1, _, _ := proc.Call(
			uintptr(muiLanguageName),
			uintptr(unsafe.Pointer(&numLangs)),
			0,
			uintptr(unsafe.Pointer(&cchBuf)),
		)
		if r1 == 0 || cchBuf == 0 || cchBuf > maxPreferredLangChars {
			return ""
		}
		buf := make([]uint16, cchBuf)
		r1, _, lastErr := proc.Call(
			uintptr(muiLanguageName),
			uintptr(unsafe.Pointer(&numLangs)),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(unsafe.Pointer(&cchBuf)),
		)
		if r1 == 0 {
			if errno, ok := lastErr.(syscall.Errno); ok && errno == errorInsufficientBuffer {
				continue
			}
			return ""
		}
		limit := len(buf)
		if int(cchBuf) > 0 && int(cchBuf) < limit {
			limit = int(cchBuf)
		}
		return parseUTF16MultiSZ(buf[:limit])
	}
	return ""
}
