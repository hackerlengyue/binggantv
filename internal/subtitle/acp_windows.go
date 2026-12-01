package subtitle

import (
	"fmt"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	utf8ACP          = 65001
	wcNoBestFitChars = 0x00000400
)

var wideCharToMultiByte = windows.NewLazySystemDLL("kernel32.dll").NewProc("WideCharToMultiByte")

func punctuationCLITextSupported(text string) bool {
	return isASCII(text) || windows.GetACP() == utf8ACP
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
	if isASCII(path) || windows.GetACP() == utf8ACP {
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
	return fitsWindowsCodePage(wide, windows.GetACP())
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
