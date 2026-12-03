package subtitle

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	utf8ACP                    = 65001
	wcNoBestFitChars           = 0x00000400
	localeNameSystemDefault    = "!x-sys-default-locale"
	localeIDefaultANSICodePage = 0x00001004
	systemCodePageKey          = `SYSTEM\CurrentControlSet\Control\Nls\CodePage`
	systemCodePageValue        = "ACP"
)

var (
	kernel32DLL         = windows.NewLazySystemDLL("kernel32.dll")
	wideCharToMultiByte = kernel32DLL.NewProc("WideCharToMultiByte")
	getLocaleInfoEx     = kernel32DLL.NewProc("GetLocaleInfoEx")

	processACPFunc         = windows.GetACP
	querySystemLocaleACP   = querySystemLocaleACPWin32
	queryRegistrySystemACP = querySystemACPRegistry
)

// systemACP returns the host system's default ANSI code page rather than this
// process's manifest-overridden GetACP() (which is 65001 when the packaged app
// enables UTF-8 activeCodePage). External narrow-argv helpers without a UTF-8
// manifest decode command-line arguments using the system default ACP.
//
// The active system ACP lives in the registry and is authoritative even when
// the process itself runs under a UTF-8 activeCodePage manifest;
// GetLocaleInfoEx(LOCALE_NAME_SYSTEM_DEFAULT, LOCALE_IDEFAULTANSICODEPAGE) can
// still report the legacy code page on such hosts. Both Win32 sources are kept
// as fallbacks for hosts where the value is unavailable.
func systemACP() uint32 {
	if cp, ok := queryRegistrySystemACP(); ok && cp != 0 {
		return cp
	}
	if cp, ok := querySystemLocaleACP(); ok && cp != 0 {
		return cp
	}
	return processACPFunc()
}

// querySystemACPRegistry reads the active system ANSI code page from
// HKLM\SYSTEM\CurrentControlSet\Control\Nls\CodePage\ACP.
func querySystemACPRegistry() (uint32, bool) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, systemCodePageKey, registry.QUERY_VALUE)
	if err != nil {
		return 0, false
	}
	defer key.Close()
	value, _, err := key.GetStringValue(systemCodePageValue)
	if err != nil {
		return 0, false
	}
	return parseLocaleCodePage(value)
}

func querySystemLocaleACPWin32() (uint32, bool) {
	if getLocaleInfoEx.Find() != nil {
		return 0, false
	}
	locale, err := windows.UTF16PtrFromString(localeNameSystemDefault)
	if err != nil {
		return 0, false
	}
	var buf [16]uint16
	n, _, _ := getLocaleInfoEx.Call(
		uintptr(unsafe.Pointer(locale)),
		uintptr(localeIDefaultANSICodePage),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if n == 0 || n > uintptr(len(buf)) {
		return 0, false
	}
	return parseLocaleCodePage(windows.UTF16ToString(buf[:n]))
}

func parseLocaleCodePage(raw string) (uint32, bool) {
	cp, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 32)
	if err != nil || cp == 0 {
		return 0, false
	}
	return uint32(cp), true
}

func punctuationCLITextSupported(text string) bool {
	return isASCII(text) || systemACP() == utf8ACP
}

func isASCII(text string) bool {
	for i := range len(text) {
		if text[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// narrowCLIPath selects a spelling the helper's narrow Windows argv can carry.
// Go and CreateProcess still receive Unicode. The check protects the helper's
// conversion to the system ACP when it starts.
func narrowCLIPath(path string) (string, error) {
	if strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("invalid helper path %q: contains a NUL character", path)
	}
	if isASCII(path) || systemACP() == utf8ACP {
		return path, nil
	}
	wide, err := windows.UTF16FromString(path)
	if err != nil {
		return "", err
	}
	if fitsWindowsACP(wide) {
		return path, nil
	}
	if n, err := windows.GetShortPathName(&wide[0], nil, 0); err == nil && n > 0 {
		short := make([]uint16, n)
		if n, err := windows.GetShortPathName(&wide[0], &short[0], n); err == nil && n < uint32(len(short)) && fitsWindowsACP(short[:n+1]) {
			return windows.UTF16ToString(short[:n]), nil
		}
	}
	return "", fmt.Errorf("Windows helper cannot open %q with the current ANSI code page and no compatible short path is available. Use an ASCII-only model folder or set TMP and TEMP to an ASCII-only folder for audio files", path)
}

func fitsWindowsACP(wide []uint16) bool {
	return fitsWindowsCodePage(wide, systemACP())
}

func fitsWindowsCodePage(wide []uint16, codePage uint32) bool {
	if len(wide) == 0 || wideCharToMultiByte.Find() != nil {
		return false
	}
	proc := wideCharToMultiByte.Addr()
	var usedDefault uint32 // Win32 BOOL
	var flags uintptr
	var usedDefaultPtr *uint32
	if windowsACPAllowsNoBestFit(codePage) {
		flags = wcNoBestFitChars
		usedDefaultPtr = &usedDefault
	}
	size, _, _ := syscall.SyscallN(proc, uintptr(codePage), flags,
		uintptr(unsafe.Pointer(&wide[0])), uintptr(len(wide)), 0, 0, 0, 0)
	if size == 0 {
		return false
	}
	encoded := make([]byte, size)
	n, _, _ := syscall.SyscallN(proc, uintptr(codePage), flags,
		uintptr(unsafe.Pointer(&wide[0])), uintptr(len(wide)),
		uintptr(unsafe.Pointer(&encoded[0])), uintptr(len(encoded)), 0, uintptr(unsafe.Pointer(usedDefaultPtr)))
	if n == 0 || usedDefault != 0 {
		return false
	}
	decoded := make([]uint16, len(wide))
	decodedLen, err := windows.MultiByteToWideChar(codePage, 0, &encoded[0], int32(n), &decoded[0], int32(len(decoded)))
	return err == nil && int(decodedLen) == len(wide) && slices.Equal(decoded, wide)
}
