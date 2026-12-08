package winproc

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestInvariantLookPathAndOverrideRejectUnsafePaths(t *testing.T) {
	// Set up a valid temp directory on PATH with real files for every rejected name
	// so rejections prove the validator blocked them (not merely ENOENT).
	binDir := t.TempDir()
	for _, name := range []string{"tool.exe", "tool.bat", "tool.cmd", "tool.ps1", "tool.vbs", "tool.com"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("stub"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir)

	// 1. Reject UNC paths, relative paths, and parent-directory traversals.
	unsafePaths := []string{
		`\\server\share\ffmpeg.exe`,
		`//server/share/ffmpeg.exe`,
		`/\server\share\ffmpeg.exe`,
		`.\tool.exe`,
		`./tool.exe`,
		`sub\tool.exe`,
		`sub/tool.exe`,
		binDir + `/../` + filepath.Base(binDir) + `/tool.exe`,
		binDir + `\..\` + filepath.Base(binDir) + `\tool.exe`,
		`C:\dir\..\ffmpeg.exe`,
		`C:/dir/../ffmpeg.exe`,
	}
	for _, p := range unsafePaths {
		if got := resolveEXEOverride(p); got != "" {
			t.Fatalf("resolveEXEOverride(%q) = %q, want empty", p, got)
		}
		if got, err := LookPathEXE(p); err == nil || got != "" {
			t.Fatalf("LookPathEXE(%q) = (%q, %v), want error", p, got, err)
		}
	}

	// 2. Reject script extensions (.bat, .cmd, .ps1, etc.) both bare and absolute.
	for _, ext := range []string{".bat", ".BAT", ".cmd", ".CMD", ".ps1", ".PS1", ".vbs", ".com"} {
		bare := "tool" + ext
		abs := filepath.Join(binDir, "tool"+ext)
		if got, err := LookPathEXE(bare); err == nil || got != "" {
			t.Fatalf("LookPathEXE(%q) = (%q, %v), want error", bare, got, err)
		}
		if got := resolveEXEOverride(bare); got != "" {
			t.Fatalf("resolveEXEOverride(%q) = %q, want empty", bare, got)
		}
		if got := resolveEXEOverride(abs); got != "" {
			t.Fatalf("resolveEXEOverride(%q) = %q, want empty", abs, got)
		}
	}

	// 3. Reject all Windows reserved DOS device names (with and without extensions/spaces).
	reserved := []string{"CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$", "COM¹", "COM²", "COM³", "LPT¹", "LPT²", "LPT³"}
	for d := 0; d <= 9; d++ {
		reserved = append(reserved, fmt.Sprintf("COM%d", d), fmt.Sprintf("LPT%d", d))
	}
	for _, dev := range reserved {
		for _, variant := range []string{dev, dev + ".exe", dev + ".foo.exe", dev + " .exe"} {
			if !isReservedWindowsDeviceName(variant) {
				t.Fatalf("isReservedWindowsDeviceName(%q) = false, want true", variant)
			}
			abs := filepath.Join(binDir, dev+".exe")
			if isEXEFile(abs) {
				t.Fatalf("isEXEFile(%q) = true, want false for reserved device", abs)
			}
			if got := resolveEXEOverride(dev); got != "" {
				t.Fatalf("resolveEXEOverride(%q) = %q, want empty for reserved device", dev, got)
			}
			if got, err := LookPathEXE(dev + ".exe"); err == nil || got != "" {
				t.Fatalf("LookPathEXE(%q) = (%q, %v), want error for reserved device", dev+".exe", got, err)
			}
		}
	}

	// Sanity: legitimate .exe on absolute PATH still resolves.
	want := filepath.Join(binDir, "tool.exe")
	if got, err := LookPathEXE("tool.exe"); err != nil || got != want {
		t.Fatalf("LookPathEXE(tool.exe) = (%q, %v), want %q", got, err, want)
	}
	if got := resolveEXEOverride("tool"); got != want {
		t.Fatalf("resolveEXEOverride(tool) = %q, want %q", got, want)
	}
}
