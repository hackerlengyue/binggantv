package winproc

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInvariantLookPathAndOverrideRejectUnsafePaths (W1) runs a combinatorial
// randomized fuzzer in t.TempDir() over paths, quoting, dotted-version .exe
// names, script extensions, reserved DOS device names, UNC paths, and parent
// directory traversals.
func TestInvariantLookPathAndOverrideRejectUnsafePaths(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x0001, 0x7149))

	binDir := t.TempDir()
	validNames := []string{
		"tool.exe",
		"ffmpeg-7.1.exe",
		"ffprobe.2.0.exe",
		"player.123.EXE",
		"app-v2.0.1.Exe",
	}
	badScriptNames := []string{
		"tool.bat", "tool.BAT", "tool.cmd", "tool.CMD",
		"tool.ps1", "tool.PS1", "tool.vbs", "tool.com",
		"tool.7a", "tool.exe.bat", "tool.sh", "tool.msi",
	}
	for _, name := range append(append([]string{}, validNames...), badScriptNames...) {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("stub"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Create a subdirectory so trailing-slash directory overrides also exist on disk.
	subDir := filepath.Join(binDir, "nested.exe")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "tool.exe"), []byte("stub"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	quoteWrap := func(p string) string {
		switch rng.IntN(4) {
		case 0:
			return p
		case 1:
			return `"` + p + `"`
		case 2:
			return "  " + p + "  "
		default:
			return `  " ` + p + ` "  `
		}
	}

	// 1. Combinatorial valid dotted-version .exe & quoted absolute/bare resolution.
	for trial := 0; trial < 200; trial++ {
		name := validNames[rng.IntN(len(validNames))]
		want := filepath.Join(binDir, name)

		// Bare name with .exe resolves via LookPathEXE and resolveEXEOverride.
		if got, err := LookPathEXE(name); err != nil || got != want {
			t.Fatalf("trial %d LookPathEXE(%q) = (%q, %v), want %q", trial, name, got, err, want)
		}
		if got := resolveEXEOverride(quoteWrap(name)); got != want {
			t.Fatalf("trial %d resolveEXEOverride(bare %q) = %q, want %q", trial, name, got, want)
		}
		if got := resolveEXEOverride(quoteWrap(want)); got != want {
			t.Fatalf("trial %d resolveEXEOverride(abs %q) = %q, want %q", trial, want, got, want)
		}

		// Stripping lowercase ".exe" on numeric-versioned stems (e.g. "ffmpeg-7.1")
		// MUST still resolve when the file is lowercase ".exe".
		if strings.HasSuffix(name, ".exe") {
			stem := strings.TrimSuffix(name, ".exe")
			if got := resolveEXEOverride(quoteWrap(stem)); got != want {
				t.Fatalf("trial %d resolveEXEOverride(stem %q) = %q, want %q", trial, stem, got, want)
			}
			absStem := filepath.Join(binDir, stem)
			if got := resolveEXEOverride(quoteWrap(absStem)); got != want {
				t.Fatalf("trial %d resolveEXEOverride(absStem %q) = %q, want %q", trial, absStem, got, want)
			}
		}
	}

	// 2. Combinatorial unsafe path rejections (UNC, relative, traversal, script ext, directory).
	unsafeTemplates := []string{
		`\\server\share\tool.exe`,
		`//server/share/tool.exe`,
		`/\server\share\tool.exe`,
		`.\tool.exe`,
		`./tool.exe`,
		`sub\tool.exe`,
		`sub/tool.exe`,
		binDir + `/../` + filepath.Base(binDir) + `/tool.exe`,
		binDir + `\..\` + filepath.Base(binDir) + `\tool.exe`,
		subDir + "/../tool.exe",
		subDir + `\..\tool.exe`,
		`C:\dir\..\ffmpeg.exe`,
		`C:/dir/../ffmpeg.exe`,
		subDir,
		subDir + "/",
		binDir + "/",
		"",
		"   ",
		`""`,
	}
	for _, script := range badScriptNames {
		unsafeTemplates = append(unsafeTemplates, script, filepath.Join(binDir, script))
	}
	for trial := 0; trial < 250; trial++ {
		raw := unsafeTemplates[rng.IntN(len(unsafeTemplates))]
		cand := quoteWrap(raw)
		if got := resolveEXEOverride(cand); got != "" {
			t.Fatalf("trial %d resolveEXEOverride(%q) = %q, want empty", trial, cand, got)
		}
		if got, err := LookPathEXE(raw); err == nil || got != "" {
			t.Fatalf("trial %d LookPathEXE(%q) = (%q, %v), want error", trial, raw, got, err)
		}
	}

	// 3. Exhaustive + randomized Windows reserved DOS device names.
	reserved := []string{"CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$", "COM¹", "COM²", "COM³", "LPT¹", "LPT²", "LPT³"}
	for d := 0; d <= 9; d++ {
		reserved = append(reserved, fmt.Sprintf("COM%d", d), fmt.Sprintf("LPT%d", d))
	}
	for _, dev := range reserved {
		lower := strings.ToLower(dev)
		for _, variant := range []string{
			dev, lower, dev + ".exe", lower + ".EXE",
			dev + ".1.exe", dev + " .exe", dev + "   .foo.exe",
		} {
			if !isReservedWindowsDeviceName(variant) {
				t.Fatalf("isReservedWindowsDeviceName(%q) = false, want true", variant)
			}
			abs := filepath.Join(binDir, variant)
			if isEXEFile(abs) {
				t.Fatalf("isEXEFile(%q) = true, want false for reserved device", abs)
			}
			if got := resolveEXEOverride(quoteWrap(variant)); got != "" {
				t.Fatalf("resolveEXEOverride(%q) = %q, want empty for reserved device", variant, got)
			}
			if got := resolveEXEOverride(quoteWrap(abs)); got != "" {
				t.Fatalf("resolveEXEOverride(%q) = %q, want empty for reserved device", abs, got)
			}
			if got, err := LookPathEXE(variant); err == nil || got != "" {
				t.Fatalf("LookPathEXE(%q) = (%q, %v), want error for reserved device", variant, got, err)
			}
		}
	}

	// 4. Quoted PATH entry still works, while non-absolute / traversal PATH entries are skipped.
	t.Setenv("PATH", strings.Join([]string{
		".",
		"relative/bin",
		binDir + "/../" + filepath.Base(binDir),
		`"` + binDir + `"`,
	}, string(os.PathListSeparator)))
	want := filepath.Join(binDir, "tool.exe")
	if got, err := LookPathEXE("tool.exe"); err != nil || got != want {
		t.Fatalf("LookPathEXE with quoted PATH = (%q, %v), want %q", got, err, want)
	}
}

// FuzzResolveEXEOverrideAndLookPath (W1) fuzzes resolveEXEOverride and
// LookPathEXE inside a temporary bin directory, proving every returned path is
// absolute, ends in .exe, has no parent traversal, is not a reserved device
// name, and points to an existing regular file.
func FuzzResolveEXEOverrideAndLookPath(f *testing.F) {
	f.Add("tool.exe")
	f.Add("ffmpeg-7.1")
	f.Add(`"tool.exe"`)
	f.Add("tool.bat")
	f.Add("NUL.exe")
	f.Add("COM¹.exe")
	f.Add(`\\server\share\tool.exe`)
	f.Add(`../tool.exe`)
	f.Add(`C:\dir\..\tool.exe`)
	f.Add("")

	binDir := f.TempDir()
	for _, name := range []string{"tool.exe", "ffmpeg-7.1.exe", "tool.bat", "tool.cmd"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("stub"), 0o700); err != nil {
			f.Fatal(err)
		}
	}
	f.Setenv("PATH", binDir)

	verifySafeEXE := func(t *testing.T, fn, input, got string) {
		t.Helper()
		if !isAbsoluteDiscoveryRoot(got) {
			t.Fatalf("%s(%q) returned non-absolute root %q", fn, input, got)
		}
		if !strings.EqualFold(filepath.Ext(got), ".exe") {
			t.Fatalf("%s(%q) returned non-.exe path %q", fn, input, got)
		}
		base := filepath.Base(got)
		if isReservedWindowsDeviceName(base) {
			t.Fatalf("%s(%q) returned reserved device %q", fn, input, got)
		}
		if strings.Contains(got, "..") {
			t.Fatalf("%s(%q) returned traversal path %q", fn, input, got)
		}
		info, err := os.Stat(got)
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("%s(%q) returned non-regular/missing file %q (err=%v)", fn, input, got, err)
		}
	}

	f.Fuzz(func(t *testing.T, input string) {
		if got := resolveEXEOverride(input); got != "" {
			verifySafeEXE(t, "resolveEXEOverride", input, got)
		}
		if got, err := LookPathEXE(input); err == nil {
			verifySafeEXE(t, "LookPathEXE", input, got)
		}
	})
}
