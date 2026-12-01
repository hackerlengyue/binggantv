package subtitle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestPunctuationCLIWindowsCodePage(t *testing.T) {
	if !punctuationCLITextSupported("hello world") {
		t.Fatal("ASCII punctuation input must be supported")
	}
	if got, want := punctuationCLITextSupported("你好世界"), windows.GetACP() == utf8ACP; got != want {
		t.Fatalf("CJK punctuation input on code page %d: supported = %t, want %t", windows.GetACP(), got, want)
	}
}

func TestNarrowCLIWindowsPath(t *testing.T) {
	const ascii = `C:\ASCII\transcript.txt`
	if got, err := narrowCLIPath(ascii); err != nil || got != ascii {
		t.Fatalf("ASCII path returned %q, %v", got, err)
	}
	base := t.TempDir()
	path := filepath.Join(base, "字幕-🦄.wav")
	if err := os.WriteFile(path, []byte("wav"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := narrowCLIPath(path)
	if windows.GetACP() == utf8ACP {
		if err != nil || got != path {
			t.Fatalf("UTF-8 ACP path returned %q, %v", got, err)
		}
		return
	}
	if err != nil {
		if !strings.Contains(err.Error(), "ASCII-only") {
			t.Fatalf("non-ACP path error lacks an actionable hint: %v", err)
		}
		return // This volume may have short name creation disabled.
	}
	wide, err := windows.UTF16FromString(got)
	if err != nil || !fitsWindowsACP(wide) {
		t.Fatalf("selected path %q did not round-trip through ACP %d", got, windows.GetACP())
	}
	longInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	shortInfo, err := os.Stat(got)
	if err != nil || !os.SameFile(longInfo, shortInfo) {
		t.Fatalf("selected path %q does not identify the original file: %v", got, err)
	}
}

func TestWave13WindowsACPExactRoundTrip(t *testing.T) {
	wide, err := windows.UTF16FromString("字幕-🦄.wav")
	if err != nil {
		t.Fatal(err)
	}
	for _, codePage := range []uint32{54936, 65001} {
		if !fitsWindowsCodePage(wide, codePage) {
			t.Errorf("Unicode path did not round-trip through code page %d", codePage)
		}
		if fitsWindowsCodePage([]uint16{0xd800, 0}, codePage) {
			t.Errorf("code page %d accepted an unpaired surrogate", codePage)
		}
	}
	if fitsWindowsCodePage(wide, 1252) {
		t.Fatal("accepted a path containing characters outside code page 1252")
	}
}
