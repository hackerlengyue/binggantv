package model

import (
	"net/url"
	"path"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"
)

// IsWindowsFilename reports whether name is an ordinary NTFS filename component
// portable across supported Windows versions, including names with extensions.
func IsWindowsFilename(name string) bool {
	if name == "" || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") ||
		strings.ContainsAny(name, `<>:"/\|?*`) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	// NTFS limits each filename component to 255 UTF-16 code units.
	if !utf8.ValidString(name) {
		return false
	}
	if len(name) > 255 {
		units := 0
		for _, r := range name {
			units++
			if r > 0xffff {
				units++
			}
			if units > 255 {
				return false
			}
		}
	}
	stem, _, _ := strings.Cut(name, ".")
	stem = strings.TrimRight(stem, " ")
	switch strings.ToUpper(stem) {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return false
	}
	if len(stem) > 3 && (strings.EqualFold(stem[:3], "COM") || strings.EqualFold(stem[:3], "LPT")) {
		switch stem[3:] {
		case "0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
			return false
		}
	}
	return true
}

func drivePath(s string) bool {
	return len(s) >= 3 && (s[0] >= 'a' && s[0] <= 'z' || s[0] >= 'A' && s[0] <= 'Z') &&
		s[1] == ':' && (s[2] == '/' || s[2] == '\\')
}

// LocalFileURL resolves a filesystem path or file URI against an optional
// playlist file. Drive and UNC volumes are recognized even on other platforms
// so backup validation and playlist parsing agree about portable paths.
func LocalFileURL(raw string, base *url.URL) (*url.URL, bool) {
	if raw == "" || strings.IndexFunc(raw, unicode.IsControl) >= 0 {
		return nil, false
	}
	if len(raw) >= 5 && strings.EqualFold(raw[:5], "file:") {
		u, err := url.Parse(raw)
		if err != nil || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
			!strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") || strings.ContainsRune(u.Path, '\\') ||
			strings.IndexFunc(u.Path, unicode.IsControl) >= 0 {
			return nil, false
		}
		raw = u.Path
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			raw = "//" + u.Host + raw
		} else if drivePath(raw[1:]) {
			raw = raw[1:]
		}
		base = nil
	}
	root := ""
	host := ""
	windowsPath := drivePath(raw) || strings.HasPrefix(raw, `\\`) || strings.HasPrefix(raw, "//")
	if base != nil && base.Scheme == "file" && (base.Host != "" || drivePath(strings.TrimPrefix(base.Path, "/"))) {
		windowsPath = true
	}
	// Forward-slash relative references in M3U can use URI escapes. Native
	// absolute paths and backslash paths use their literal percent characters.
	if base != nil && base.Scheme == "file" && !strings.ContainsRune(raw, '\\') && !strings.HasPrefix(raw, "/") &&
		!drivePath(raw) && strings.Contains(raw, "%") {
		if decoded, err := url.PathUnescape(raw); err == nil {
			if strings.HasPrefix(decoded, "/") || drivePath(decoded) || strings.ContainsRune(decoded, '\\') || strings.IndexFunc(decoded, unicode.IsControl) >= 0 {
				return nil, false
			}
			raw = decoded
		}
	}
	if windowsPath {
		raw = strings.ReplaceAll(raw, `\`, "/")
	}
	switch {
	case strings.HasPrefix(raw, "//"):
		var ok bool
		host, raw, ok = strings.Cut(raw[2:], "/")
		if !ok || !IsWindowsFilename(host) || strings.ContainsAny(host, "@%# ") {
			return nil, false
		}
		root, raw, _ = strings.Cut(raw, "/")
		if !IsWindowsFilename(root) || strings.EqualFold(root, "pipe") || strings.EqualFold(root, "mailslot") {
			return nil, false
		}
		root = "/" + root
	case drivePath(raw):
		root, raw = "/"+raw[:2], raw[3:]
	case base != nil && base.Scheme == "file":
		dir := path.Dir(base.Path)
		if base.Host != "" || drivePath(strings.TrimPrefix(base.Path, "/")) {
			host = base.Host
			volume, _, _ := strings.Cut(strings.TrimPrefix(base.Path, "/"), "/")
			root = "/" + volume
			dir = strings.TrimPrefix(dir, root)
		}
		if !strings.HasPrefix(raw, "/") {
			// A colon in the first segment denotes another scheme or a
			// drive-relative path, neither of which is relative to this file.
			first, _, _ := strings.Cut(raw, "/")
			if strings.Contains(first, ":") {
				return nil, false
			}
			raw = dir + "/" + raw
		}
	case !strings.HasPrefix(raw, "/"):
		return nil, false
	}
	if windowsPath || runtime.GOOS == "windows" {
		for part := range strings.SplitSeq(raw, "/") {
			if part != "" && part != "." && part != ".." && !IsWindowsFilename(part) {
				return nil, false
			}
		}
	}
	// Clean only below the volume root so ".." can never discard the drive
	// letter or redirect a UNC path into a different share.
	return &url.URL{Scheme: "file", Host: host, Path: root + path.Clean("/"+raw)}, true
}

func isASCIIAlphaByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// IsWindowsDrivePrefix reports whether s is a bare Windows drive prefix like "C:".
func IsWindowsDrivePrefix(s string) bool {
	return len(s) == 2 && isASCIIAlphaByte(s[0]) && s[1] == ':'
}

// IsWindowsDrivePath reports whether p begins with a Windows drive root like "C:\" or "C:/".
func IsWindowsDrivePath(p string) bool {
	if len(p) < 3 || !isASCIIAlphaByte(p[0]) || p[1] != ':' {
		return false
	}
	if p[2] != '\\' && p[2] != '/' {
		return false
	}
	// Reject hypothetical single-letter URL schemes such as "a://host".
	return !strings.HasPrefix(p[1:], "://")
}

// StripWindowsExtendedPrefix removes a Windows extended-length path prefix (`\\?\` or `//?/`),
// translating `\\?\UNC\server\share` back to a standard UNC path.
func StripWindowsExtendedPrefix(p string) string {
	if len(p) >= 8 && (strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `//?/`)) &&
		strings.EqualFold(p[4:7], "UNC") && (p[7] == '\\' || p[7] == '/') {
		if p[0] == '/' {
			return "//" + p[8:]
		}
		return `\\` + p[8:]
	}
	if strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `//?/`) {
		rest := p[4:]
		if IsWindowsDrivePath(rest) {
			return rest
		}
	}
	return p
}

func parseWindowsExtendedFileURL(rest, goos string) (string, bool) {
	s := rest
	if len(s) > len("localhost") && strings.EqualFold(s[:len("localhost")], "localhost") &&
		(s[len("localhost")] == '/' || s[len("localhost")] == '\\') {
		s = s[len("localhost"):]
	}
	var after string
	switch {
	case strings.HasPrefix(s, `/\\?\`):
		after = s[len(`/\\?\`):]
	case strings.HasPrefix(s, `\\?\`):
		after = s[len(`\\?\`):]
	case strings.HasPrefix(s, `/?/`):
		after = s[len(`/?/`):]
	case strings.HasPrefix(s, `?/`):
		after = s[len(`?/`):]
	case len(s) >= 5 && strings.EqualFold(s[:5], `/%3F/`):
		after = s[5:]
	case len(s) >= 4 && strings.EqualFold(s[:4], `%3F/`):
		after = s[4:]
	default:
		return "", false
	}
	if len(after) > 4 && strings.EqualFold(after[:3], "UNC") && (after[3] == '/' || after[3] == '\\') {
		tail := after[4:]
		if decoded, err := url.PathUnescape(tail); err == nil {
			tail = decoded
		}
		if tail == "" {
			return "", false
		}
		if goos == "windows" {
			return `\\` + strings.ReplaceAll(tail, "/", `\`), true
		}
		return "//" + strings.ReplaceAll(tail, `\`, "/"), true
	}
	if IsWindowsDrivePath(after) {
		decoded := after
		if d, err := url.PathUnescape(after); err == nil {
			decoded = d
		}
		if goos == "windows" {
			return strings.ReplaceAll(decoded, "/", `\`), true
		}
		return strings.ReplaceAll(decoded, `\`, "/"), true
	}
	return "", false
}

// FileURLToLocalPathForOS converts a file:// URL (including Windows drive, UNC, and
// extended-length forms) to a native local path formatted for goos.
func FileURLToLocalPathForOS(rawURL, goos string) (string, bool) {
	// Trim only leading whitespace and trailing line breaks so trailing spaces in filenames survive.
	trimmed := strings.TrimRight(strings.TrimLeft(rawURL, " \t\r\n"), "\r\n")
	if len(trimmed) < len("file://") || !strings.EqualFold(trimmed[:len("file://")], "file://") {
		return "", false
	}
	rest := trimmed[len("file://"):]

	if extPath, ok := parseWindowsExtendedFileURL(rest, goos); ok {
		return extPath, true
	}

	parseTarget := trimmed
	if IsWindowsDrivePath(rest) && strings.Contains(rest, `\`) {
		parseTarget = "file://" + strings.ReplaceAll(rest, `\`, "/")
	}

	u, err := url.Parse(parseTarget)
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return "", false
	}

	p := u.Path
	if IsWindowsDrivePrefix(u.Host) {
		if p == "" {
			return "", false
		}
		drivePath := u.Host + p
		if goos == "windows" {
			return strings.ReplaceAll(drivePath, "/", `\`), true
		}
		return drivePath, true
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		if p == "" {
			return "", false
		}
		if goos == "windows" {
			return `\\` + u.Host + strings.ReplaceAll(p, "/", `\`), true
		}
		return "//" + u.Host + p, true
	}
	if p == "" {
		return "", false
	}
	if len(p) > 1 && p[0] == '/' && (strings.HasPrefix(p[1:], `\\?\`) || strings.HasPrefix(p[1:], `//?/`)) {
		stripped := StripWindowsExtendedPrefix(p[1:])
		if goos == "windows" {
			return strings.ReplaceAll(stripped, "/", `\`), true
		}
		return strings.ReplaceAll(stripped, `\`, "/"), true
	}
	if len(p) >= 4 && p[0] == '/' && IsWindowsDrivePath(p[1:]) {
		if goos == "windows" {
			return strings.ReplaceAll(p[1:], "/", `\`), true
		}
	}
	if goos == "windows" {
		return strings.ReplaceAll(p, "/", `\`), true
	}
	return p, true
}

// NormalizeMediaInputForOS converts file:// URLs and Windows extended-length paths to
// ordinary local paths for goos while leaving network URLs untouched.
func NormalizeMediaInputForOS(raw, goos string) string {
	if strings.TrimSpace(raw) == "" {
		return raw
	}
	if localPath, ok := FileURLToLocalPathForOS(raw, goos); ok {
		return localPath
	}
	return StripWindowsExtendedPrefix(raw)
}
