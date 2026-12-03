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
	if got, want := punctuationCLITextSupported("你好世界"), systemACP() == utf8ACP; got != want {
		t.Fatalf("CJK punctuation input on system code page %d: supported = %t, want %t", systemACP(), got, want)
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
	if systemACP() == utf8ACP {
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
		t.Fatalf("selected path %q did not round-trip through system ACP %d", got, systemACP())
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

func TestSystemACPSeparatedFromProcessUTF8ACP(t *testing.T) {
	origProcess := processACPFunc
	origSystem := querySystemLocaleACP
	origRegistry := queryRegistrySystemACP
	t.Cleanup(func() {
		processACPFunc = origProcess
		querySystemLocaleACP = origSystem
		queryRegistrySystemACP = origRegistry
	})

	// Isolate the GetLocaleInfoEx fallback from the host's real registry value.
	queryRegistrySystemACP = func() (uint32, bool) { return 0, false }

	// Simulate a packaged UTF-8-manifested process (GetACP()==65001) on a host
	// whose system ANSI code page for legacy narrow-argv helpers is CP1252.
	processACPFunc = func() uint32 { return utf8ACP }
	querySystemLocaleACP = func() (uint32, bool) { return 1252, true }

	if got := systemACP(); got != 1252 {
		t.Fatalf("systemACP() = %d, want 1252", got)
	}
	if !punctuationCLITextSupported("hello world") {
		t.Fatal("ASCII text must remain supported")
	}
	if punctuationCLITextSupported("你好世界") {
		t.Fatal("CJK text must be rejected when system ACP is 1252 even if process GetACP is 65001")
	}

	wide, err := windows.UTF16FromString("字幕-🦄.wav")
	if err != nil {
		t.Fatal(err)
	}
	if fitsWindowsACP(wide) {
		t.Fatal("fitsWindowsACP accepted non-CP1252 path when process ACP is 65001")
	}

	nonASCIIPath := filepath.Join(t.TempDir(), "字幕-🦄.wav")
	if err := os.WriteFile(nonASCIIPath, []byte("wav"), 0o600); err != nil {
		t.Fatal(err)
	}
	gotPath, err := narrowCLIPath(nonASCIIPath)
	if err == nil {
		if gotPath == nonASCIIPath {
			t.Fatalf("narrowCLIPath bypassed CP1252 guard and returned raw Unicode path %q", gotPath)
		}
		shortWide, wErr := windows.UTF16FromString(gotPath)
		if wErr != nil || !fitsWindowsCodePage(shortWide, 1252) {
			t.Fatalf("narrowCLIPath returned %q which does not fit CP1252", gotPath)
		}
	} else if !strings.Contains(err.Error(), "ASCII-only") {
		t.Fatalf("unexpected narrowCLIPath error: %v", err)
	}

	// Fallback to process GetACP when GetLocaleInfoEx fails or reports 0.
	querySystemLocaleACP = func() (uint32, bool) { return 0, false }
	if got := systemACP(); got != utf8ACP {
		t.Fatalf("systemACP() fallback = %d, want %d", got, utf8ACP)
	}
	if !punctuationCLITextSupported("你好世界") {
		t.Fatal("UTF-8 fallback should accept non-ASCII text")
	}

	for _, tc := range []struct {
		raw  string
		want uint32
		ok   bool
	}{
		{"1252", 1252, true},
		{" 936\r\n", 936, true},
		{"65001", 65001, true},
		{"0", 0, false},
		{"", 0, false},
		{"not-a-number", 0, false},
	} {
		got, ok := parseLocaleCodePage(tc.raw)
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseLocaleCodePage(%q) = (%d, %t), want (%d, %t)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestSystemACPRegistryPrecedesLocaleAndProcess(t *testing.T) {
	origProcess := processACPFunc
	origSystem := querySystemLocaleACP
	origRegistry := queryRegistrySystemACP
	t.Cleanup(func() {
		processACPFunc = origProcess
		querySystemLocaleACP = origSystem
		queryRegistrySystemACP = origRegistry
	})

	localeCalls := 0
	querySystemLocaleACP = func() (uint32, bool) {
		localeCalls++
		return 1252, true
	}
	processACPFunc = func() uint32 { return 1252 }

	// A UTF-8 system ACP must win over the process manifest and the legacy
	// GetLocaleInfoEx answer.
	queryRegistrySystemACP = func() (uint32, bool) { return utf8ACP, true }
	if got := systemACP(); got != utf8ACP {
		t.Fatalf("systemACP() = %d, want %d from the registry", got, utf8ACP)
	}
	if !punctuationCLITextSupported("你好世界") {
		t.Fatal("registry UTF-8 system ACP must accept non-ASCII text")
	}

	// A legacy system ACP must win over a UTF-8-manifested process GetACP().
	queryRegistrySystemACP = func() (uint32, bool) { return 1252, true }
	processACPFunc = func() uint32 { return utf8ACP }
	if got := systemACP(); got != 1252 {
		t.Fatalf("systemACP() = %d, want 1252 from the registry", got)
	}
	if punctuationCLITextSupported("你好世界") {
		t.Fatal("legacy registry system ACP must reject non-ASCII text")
	}
	if localeCalls != 0 {
		t.Fatalf("GetLocaleInfoEx fallback ran %d times despite a usable registry value", localeCalls)
	}

	// Unreadable/unavailable registry value falls back to GetLocaleInfoEx.
	queryRegistrySystemACP = func() (uint32, bool) { return 0, false }
	if got := systemACP(); got != 1252 {
		t.Fatalf("systemACP() locale fallback = %d, want 1252", got)
	}
	if localeCalls != 1 {
		t.Fatalf("GetLocaleInfoEx fallback calls = %d, want 1", localeCalls)
	}

	// Both Win32 sources unavailable falls back to the process GetACP().
	querySystemLocaleACP = func() (uint32, bool) { return 0, false }
	if got := systemACP(); got != utf8ACP {
		t.Fatalf("systemACP() process fallback = %d, want %d", got, utf8ACP)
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
