//go:build windows

package i18n

import (
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

var (
	windowsLocaleOnce sync.Once
	windowsLocaleVal  string
)

// platformSystemLocale queries kernel32 GetUserPreferredUILanguages (display UI language,
// falling back to GetUserDefaultLocaleName) without CGO so Windows desktop launches honor
// the Windows Display Language rather than regional formatting when LC_ALL/LANG are unset.
func platformSystemLocale() string {
	windowsLocaleOnce.Do(func() {
		kernel32 := syscall.NewLazyDLL("kernel32.dll")
		if langs := readWindowsPreferredUILanguages(kernel32); langs != "" {
			windowsLocaleVal = langs
			return
		}
		const localeNameMaxLength = 85
		buf := make([]uint16, localeNameMaxLength)
		proc := kernel32.NewProc("GetUserDefaultLocaleName")
		if err := proc.Find(); err != nil {
			return
		}
		r1, _, _ := proc.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if r1 > 0 {
			windowsLocaleVal = syscall.UTF16ToString(buf[:r1])
		}
	})
	return windowsLocaleVal
}

func readWindowsPreferredUILanguages(kernel32 *syscall.LazyDLL) string {
	const muiLanguageName = 0x08
	proc := kernel32.NewProc("GetUserPreferredUILanguages")
	if err := proc.Find(); err != nil {
		return ""
	}
	var numLangs, cchBuf uint32
	r1, _, _ := proc.Call(
		uintptr(muiLanguageName),
		uintptr(unsafe.Pointer(&numLangs)),
		0,
		uintptr(unsafe.Pointer(&cchBuf)),
	)
	if r1 == 0 || cchBuf == 0 || cchBuf > 4096 {
		return ""
	}
	buf := make([]uint16, cchBuf)
	r1, _, _ = proc.Call(
		uintptr(muiLanguageName),
		uintptr(unsafe.Pointer(&numLangs)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&cchBuf)),
	)
	if r1 == 0 {
		return ""
	}
	var out []string
	for i := 0; i < len(buf); {
		if buf[i] == 0 {
			break
		}
		start := i
		for i < len(buf) && buf[i] != 0 {
			i++
		}
		if tag := strings.TrimSpace(syscall.UTF16ToString(buf[start:i])); tag != "" {
			out = append(out, tag)
		}
		i++
	}
	return strings.Join(out, ",")
}
