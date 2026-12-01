package player

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// bundledExecutablePathFn reports the path of the running executable. It is a
// package-level variable so tests can point discovery at a fixture tree.
var bundledExecutablePathFn = os.Executable

// bundledBinaryGOOS is the platform whose packaging layout discovery follows.
// It is a package-level variable so the macOS .app layout stays testable on
// every platform.
var bundledBinaryGOOS = runtime.GOOS

// FindBundledBinary returns the path of name shipped beside the running
// executable, or "" when the package carries no bundled copy. Packaged macOS
// .app bundles, Linux .AppImage payloads and Windows builds place ffmpeg and
// ffprobe next to the app, so a pinned build is preferred over whatever PATH
// happens to hold.
//
// Candidates, in order:
//   - <exeDir>/bin/<name>[.exe]
//   - <exeDir>/<name>[.exe]
//   - darwin only: <exeDir>/../Resources/bin/<name>
//   - darwin only: <exeDir>/../Resources/<name>
func FindBundledBinary(name string) string {
	name = strings.TrimSpace(name)
	if !validBundledBinaryName(name) {
		return ""
	}
	exe, err := bundledExecutablePathFn()
	if err != nil || !filepath.IsAbs(exe) {
		return ""
	}
	exeDir := filepath.Dir(exe)
	fileName := name
	if bundledBinaryGOOS == "windows" && !strings.HasSuffix(strings.ToLower(fileName), ".exe") {
		fileName += ".exe"
	}
	candidates := make([]string, 0, 4)
	candidates = append(candidates,
		filepath.Join(exeDir, "bin", fileName),
		filepath.Join(exeDir, fileName),
	)
	if bundledBinaryGOOS == "darwin" {
		// A macOS .app keeps the executable in Contents/MacOS, so packaged
		// binaries live in Contents/Resources.
		candidates = append(candidates,
			filepath.Join(exeDir, "..", "Resources", "bin", fileName),
			filepath.Join(exeDir, "..", "Resources", fileName),
		)
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return filepath.Clean(candidate)
		}
	}
	return ""
}

// validBundledBinaryName only accepts a bare file name, so a caller cannot
// escape the packaged directories with separators or "..".
func validBundledBinaryName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	return filepath.Base(name) == name && (bundledBinaryGOOS != "windows" || !strings.ContainsAny(name, `:<>"|?*`))
}
