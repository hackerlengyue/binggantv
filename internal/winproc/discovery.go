package winproc

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// IsAbsoluteWindowsDrivePath recognizes a drive-rooted Windows path on any OS.
func IsAbsoluteWindowsDrivePath(path string) bool {
	if len(path) < 3 || path[1] != ':' || (path[2] != '\\' && path[2] != '/') {
		return false
	}
	drive := path[0]
	return (drive >= 'A' && drive <= 'Z') || (drive >= 'a' && drive <= 'z')
}

func isAbsoluteDiscoveryRoot(path string) bool {
	if slices.Contains(strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' }), "..") {
		return false
	}
	if runtime.GOOS == "windows" {
		return IsAbsoluteWindowsDrivePath(path)
	}
	return filepath.IsAbs(path) && !strings.HasPrefix(path, "//") && !strings.HasPrefix(path, `/\`)
}

func trimDiscoveryPath(path string) string {
	path = strings.TrimSpace(path)
	if len(path) >= 2 && path[0] == '"' && path[len(path)-1] == '"' {
		path = strings.TrimSpace(path[1 : len(path)-1])
	}
	return path
}

// LookPathEXE searches absolute Windows PATH entries for the exact .exe name.
// Unlike exec.LookPath, it skips the working directory and ignores PATHEXT.
func LookPathEXE(name string) (string, error) {
	if strings.ContainsAny(name, `/\:`) || !strings.EqualFold(filepath.Ext(name), ".exe") {
		return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
	cwd, _ := os.Stat(".")
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		dir = trimDiscoveryPath(dir)
		if !isAbsoluteDiscoveryRoot(dir) {
			continue
		}
		path := filepath.Join(dir, name)
		if !isEXEFile(path) {
			continue
		}
		if info, err := os.Stat(dir); cwd != nil && err == nil && os.SameFile(cwd, info) {
			continue
		}
		return path, nil
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

// FindMediaTool resolves a Windows ffmpeg or ffprobe executable in priority
// order: explicit configuration, bundled copies, PATH, then common installs.
func FindMediaTool(name, override string, bundled ...string) string {
	if path := resolveEXEOverride(override); path != "" {
		return path
	}
	for _, path := range bundled {
		if isEXEFile(path) {
			return path
		}
	}
	name += ".exe"
	if path, err := LookPathEXE(name); err == nil {
		return path
	}
	for _, path := range mediaToolInstallPaths(name) {
		if isEXEFile(path) {
			return path
		}
	}
	return ""
}

// resolveEXEOverride resolves an explicitly configured executable path. A bare
// file name may come from PATH, but anything naming a directory must already be
// absolute: resolving a relative "sub\ffmpeg.exe" against the process working
// directory would let an unprivileged directory next to whatever CWD happened to
// be win the lookup, so such an override is rejected instead of absolutised.
func resolveEXEOverride(path string) string {
	path = trimDiscoveryPath(path)
	if path == "" || strings.HasSuffix(path, "/") || strings.HasSuffix(path, `\`) {
		return ""
	}
	ext := filepath.Ext(path)
	if !strings.EqualFold(ext, ".exe") {
		// Only an omitted suffix or a numeric version component may gain
		// ".exe". In particular, a script name remains invalid.
		if ext != "" && (len(ext) == 1 || strings.ContainsFunc(ext[1:], func(r rune) bool {
			return r < '0' || r > '9'
		})) {
			return ""
		}
		path += ".exe"
	}
	if !strings.ContainsAny(path, `/\:`) {
		resolved, _ := LookPathEXE(path)
		return resolved
	}
	if !isAbsoluteDiscoveryRoot(path) {
		return ""
	}
	if abs := filepath.Clean(path); isEXEFile(abs) {
		return abs
	}
	return ""
}

// isReservedWindowsDeviceName reports whether name (with or without extensions,
// e.g. "NUL.exe" or "COM1.foo.exe") names a Windows DOS device. Windows also
// reserves the superscript variants COM¹–COM³ and LPT¹–LPT³.
func isReservedWindowsDeviceName(name string) bool {
	stem := name
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	stem = strings.TrimRight(stem, " ")
	switch strings.ToUpper(stem) {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$",
		"COM0", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT0", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9",
		"COM¹", "COM²", "COM³", "LPT¹", "LPT²", "LPT³":
		return true
	}
	return false
}

func isEXEFile(path string) bool {
	if !isAbsoluteDiscoveryRoot(path) || !strings.EqualFold(filepath.Ext(path), ".exe") {
		return false
	}
	base := path
	if i := strings.LastIndexAny(path, `/\`); i >= 0 {
		base = path[i+1:]
	}
	if isReservedWindowsDeviceName(base) {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func mediaToolInstallPaths(name string) []string {
	var candidates []string
	add := func(root string, parts ...string) {
		if root = strings.TrimSpace(root); isAbsoluteDiscoveryRoot(root) {
			candidates = append(candidates, filepath.Join(append([]string{root}, parts...)...))
		}
	}
	add(os.Getenv("LOCALAPPDATA"), "Microsoft", "WinGet", "Links", name)
	add(os.Getenv("SCOOP"), "apps", "ffmpeg", "current", "bin", name)
	add(os.Getenv("USERPROFILE"), "scoop", "apps", "ffmpeg", "current", "bin", name)
	add(os.Getenv("ChocolateyInstall"), "bin", name)
	add(os.Getenv("ProgramData"), "chocolatey", "bin", name)
	return append(candidates, `C:\ProgramData\chocolatey\bin\`+name, `C:\ffmpeg\bin\`+name)
}
