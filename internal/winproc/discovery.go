package winproc

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	if runtime.GOOS == "windows" {
		return IsAbsoluteWindowsDrivePath(path)
	}
	return filepath.IsAbs(path)
}

// LookPathEXE searches absolute Windows PATH entries for the exact .exe name.
// Unlike exec.LookPath, it skips the working directory and ignores PATHEXT.
func LookPathEXE(name string) (string, error) {
	if strings.ContainsAny(name, `/\:`) || !strings.EqualFold(filepath.Ext(name), ".exe") {
		return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
	cwd, _ := os.Stat(".")
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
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
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if filepath.Ext(path) == "" {
		path += ".exe"
	}
	if filepath.Base(path) == path {
		resolved, _ := LookPathEXE(path)
		return resolved
	}
	if !filepath.IsAbs(path) {
		return ""
	}
	if abs := filepath.Clean(path); isEXEFile(abs) {
		return abs
	}
	return ""
}

func isEXEFile(path string) bool {
	if !filepath.IsAbs(path) || !strings.EqualFold(filepath.Ext(path), ".exe") {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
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
