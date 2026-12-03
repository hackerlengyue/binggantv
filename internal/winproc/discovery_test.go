package winproc

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestLookPathEXESkipsWorkingDirectoryAndScripts(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	shims := t.TempDir()
	install := t.TempDir()
	for _, path := range []string{
		filepath.Join(cwd, "ffmpeg.exe"),
		filepath.Join(cwd, "relative", "ffmpeg.exe"),
		filepath.Join(shims, "ffmpeg.cmd"),
		filepath.Join(shims, "ffmpeg.bat"),
		filepath.Join(install, "ffmpeg.exe"),
	} {
		writeTestEXE(t, path)
	}
	t.Setenv("PATH", strings.Join([]string{"", ".", "relative", cwd, shims, install}, string(os.PathListSeparator)))
	t.Setenv("PATHEXT", ".CMD;.BAT")
	if got, err := LookPathEXE("ffmpeg.exe"); err != nil || got != filepath.Join(install, "ffmpeg.exe") {
		t.Fatalf("LookPathEXE = %q, %v", got, err)
	}
}

func TestFindMediaToolWindowsPriority(t *testing.T) {
	base := t.TempDir()
	pathDir := filepath.Join(base, "path")
	local := filepath.Join(base, "local")
	t.Setenv("PATH", pathDir)
	t.Setenv("LOCALAPPDATA", local)
	bundled := filepath.Join(base, "bin", "ffprobe.exe")
	onPath := filepath.Join(pathDir, "ffprobe.exe")
	winget := filepath.Join(local, "Microsoft", "WinGet", "Links", "ffprobe.exe")
	override := filepath.Join(base, "override", "probe.exe")
	for _, path := range []string{override, bundled, onPath, winget} {
		writeTestEXE(t, path)
	}
	if got := FindMediaTool("ffprobe", strings.TrimSuffix(override, ".exe"), bundled); got != override {
		t.Fatalf("extensionless override resolved to %q, want %q", got, override)
	}
	for _, want := range []string{bundled, onPath, winget} {
		if got := FindMediaTool("ffprobe", "", bundled); got != want {
			t.Fatalf("FindMediaTool = %q, want %q", got, want)
		}
		if err := os.Remove(want); err != nil {
			t.Fatal(err)
		}
	}
}

func writeTestEXE(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestResolveEXEOverrideRejectsRelativePaths covers SecFix-10: a configured
// executable path that names a directory must already be absolute. Resolving
// "sub\ffmpeg.exe" or "..\ffmpeg.exe" against the working directory would let
// whatever directory the process happened to start in win the lookup.
func TestResolveEXEOverrideRejectsRelativePaths(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	// Plant matching executables next to the working directory so a relative
	// resolution would otherwise succeed and the test would prove nothing.
	for _, rel := range []string{
		filepath.Join("sub", "ffmpeg.exe"),
		filepath.Join("..", "ffmpeg.exe"),
		"ffmpeg.exe",
	} {
		writeTestEXE(t, filepath.Join(cwd, rel))
	}
	for _, rel := range []string{`sub\ffmpeg.exe`, `..\ffmpeg.exe`, "sub/ffmpeg.exe", "../ffmpeg.exe"} {
		if got := resolveEXEOverride(rel); got != "" {
			t.Errorf("resolveEXEOverride(%q) = %q, want \"\" (relative override must be rejected)", rel, got)
		}
	}

	// An absolute override still resolves.
	abs := filepath.Join(cwd, "abs", "ffmpeg.exe")
	writeTestEXE(t, abs)
	if got := resolveEXEOverride(abs); got != filepath.Clean(abs) {
		t.Errorf("resolveEXEOverride(abs) = %q, want %q", got, abs)
	}
	// A bare name still goes through PATH lookup, never the working directory.
	t.Setenv("PATH", filepath.Join(cwd, "pathdir"))
	onPath := filepath.Join(cwd, "pathdir", "probe.exe")
	writeTestEXE(t, onPath)
	if got := resolveEXEOverride("probe"); got != onPath {
		t.Errorf("resolveEXEOverride(\"probe\") = %q, want %q", got, onPath)
	}
	// A bare name that only exists in the CWD is not resolvable.
	if got := resolveEXEOverride("ffmpeg"); got != "" {
		t.Errorf("resolveEXEOverride(\"ffmpeg\") = %q, want \"\" (PATH only, never CWD)", got)
	}
}

// TestMediaToolInstallPathsIgnoreRelativeRoots covers the same hardening for
// install roots read from the environment (SCOOP, USERPROFILE, LOCALAPPDATA...).
func TestMediaToolInstallPathsIgnoreRelativeRoots(t *testing.T) {
	base := t.TempDir()
	for _, env := range []string{"LOCALAPPDATA", "SCOOP", "USERPROFILE", "ChocolateyInstall", "ProgramData"} {
		t.Setenv(env, `relative-root`)
	}
	for _, path := range mediaToolInstallPaths("ffmpeg.exe") {
		if strings.Contains(path, "relative-root") {
			t.Errorf("relative environment root leaked into a candidate: %q", path)
		}
	}
	// An absolute environment root is still used, and its candidate is built
	// from that root rather than from the working directory.
	t.Setenv("LOCALAPPDATA", base)
	want := filepath.Join(base, "Microsoft", "WinGet", "Links", "ffmpeg.exe")
	if paths := mediaToolInstallPaths("ffmpeg.exe"); !slices.Contains(paths, want) {
		t.Errorf("absolute LOCALAPPDATA root missing from %q, want %q", paths, want)
	}
}

func TestIsAbsoluteWindowsDrivePath(t *testing.T) {
	for _, invalid := range []string{`tool\bin`, `C:tool\bin`, `\tool\bin`, `\\host\share`, `//host/share`, `\\?\C:\tool`} {
		if IsAbsoluteWindowsDrivePath(invalid) {
			t.Errorf("accepted invalid Windows discovery root %q", invalid)
		}
	}
	for _, valid := range []string{`C:\`, `c:\tools`, `D:/tools`} {
		if !IsAbsoluteWindowsDrivePath(valid) {
			t.Errorf("rejected Windows discovery root %q", valid)
		}
	}
}

func TestWave11EXEOverrideRejectsNetworkAndParentPaths(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "ffmpeg.exe")
	writeTestEXE(t, exe)
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	separator := string(os.PathSeparator)
	for _, path := range []string{
		`\\fixture.invalid\share\ffmpeg.exe`, "//fixture.invalid/share/ffmpeg.exe",
		`\\?\C:\bin\ffmpeg.exe`, `\\.\pipe\ffmpeg.exe`,
		filepath.Join(dir, "sub") + separator + ".." + separator + "ffmpeg.exe",
	} {
		if got := resolveEXEOverride(path); got != "" {
			t.Errorf("override %q resolved to %q", path, got)
		}
		if isEXEFile(path) {
			t.Errorf("bundled candidate %q was accepted", path)
		}
	}
	if got := resolveEXEOverride(exe); got != exe {
		t.Fatalf("local override = %q, want %q", got, exe)
	}
}

func TestDiscoveryNormalizesQuotedPathsAndVersionedOverrides(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	install := filepath.Join(t.TempDir(), "ffmpeg.7.1", "Program Files")
	for _, path := range []string{
		filepath.Join(cwd, "ffmpeg-7.1.exe"),
		filepath.Join(cwd, "sub", "ffmpeg-7.1.exe"),
		filepath.Join(install, "ffmpeg-7.1.EXE"),
		filepath.Join(install, "ffmpeg-7.1.exe"),
		filepath.Join(install, "ffmpeg.bat.exe"),
		filepath.Join(install, "ffmpeg.cmd.exe"),
		filepath.Join(install, "ffmpeg.com.exe"),
	} {
		writeTestEXE(t, path)
	}
	quoted := func(path string) string { return "  \"" + path + "\"  " }
	t.Setenv("PATH", strings.Join([]string{quoted(cwd), "sub", quoted(install)}, string(os.PathListSeparator)))
	pathVersion := filepath.Join(install, "ffmpeg-7.1.exe")
	if got, err := LookPathEXE("ffmpeg-7.1.exe"); got != pathVersion || err != nil {
		t.Errorf("quoted PATH lookup = %q, %v, want %q", got, err, pathVersion)
	}
	for _, tc := range []struct{ override, want string }{
		{quoted(filepath.Join(install, "ffmpeg-7.1.EXE")), filepath.Join(install, "ffmpeg-7.1.EXE")},
		{quoted(filepath.Join(install, "ffmpeg-7.1")), pathVersion},
		{quoted("ffmpeg-7.1"), pathVersion},
		{quoted(install + string(os.PathSeparator)), ""},
		{quoted(`sub\ffmpeg-7.1`), ""},
		{quoted(filepath.Join("sub", "ffmpeg-7.1.exe")), ""},
		{quoted("ffmpeg.bat"), ""},
		{quoted(filepath.Join(install, "ffmpeg.cmd")), ""},
		{quoted(filepath.Join(install, "ffmpeg.com")), ""},
	} {
		if got := resolveEXEOverride(tc.override); got != tc.want {
			t.Errorf("resolveEXEOverride(%q) = %q, want %q", tc.override, got, tc.want)
		}
	}
	t.Setenv("PATH", quoted(cwd))
	if got := resolveEXEOverride(quoted("ffmpeg-7.1")); got != "" {
		t.Fatalf("quoted working directory resolved to %q", got)
	}
}

func TestIsEXEFileRejectsWindowsDOSDevicesAndDirectories(t *testing.T) {
	dir := t.TempDir()
	reserved := []string{
		"NUL.exe", "nul.EXE", "NUL .exe", "NUL.extra.exe",
		"CON.exe", "AUX.exe", "PRN.exe", "CONIN$.exe", "CONOUT$.exe",
		"COM0.exe", "COM1.exe", "COM9.exe", "com1.foo.exe",
		"COM¹.exe", "COM².exe", "COM³.exe", "com².foo.exe",
		"LPT0.exe", "LPT1.exe", "LPT9.exe", "lpt9.bar.exe",
		"LPT¹.exe", "LPT².exe", "LPT³.exe", "LPT³.foo.exe",
	}
	for _, name := range reserved {
		// The pure classifier is checked on every platform.
		if !isReservedWindowsDeviceName(name) {
			t.Errorf("isReservedWindowsDeviceName(%q) = false, want true", name)
		}
		if runtime.GOOS == "windows" {
			// Creating a fixture with a DOS device name would target the device
			// itself instead of a regular file, so only the classifier runs here.
			continue
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatalf("write fixture %q: %v", name, err)
		}
		if isEXEFile(path) {
			t.Errorf("isEXEFile(%q) = true, want false for reserved DOS device name", path)
		}
		if got := resolveEXEOverride(path); got != "" {
			t.Errorf("resolveEXEOverride(%q) = %q, want empty", path, got)
		}
	}
	t.Setenv("PATH", dir)
	for _, name := range []string{"NUL.exe", "CON.exe", "COM1.exe", "LPT1.exe", "COM².exe"} {
		if got, err := LookPathEXE(name); err == nil || got != "" {
			t.Errorf("LookPathEXE(%q) = (%q, %v), want error", name, got, err)
		}
	}

	// A directory ending in .exe must be rejected.
	dirEXE := filepath.Join(dir, "ffmpeg.exe")
	if err := os.Mkdir(dirEXE, 0o755); err != nil {
		t.Fatal(err)
	}
	if isEXEFile(dirEXE) {
		t.Fatalf("isEXEFile(%q) accepted a directory", dirEXE)
	}
}
