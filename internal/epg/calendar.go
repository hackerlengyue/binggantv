package epg

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"binggantv/internal/store/fileops"
)

// Calendar export ("加日历"): render a single EPG programme as an RFC 5545
// iCalendar document and hand the file to the operating system's calendar
// application.

const (
	// icsTimeFormat is the UTC DATE-TIME form required for DTSTART/DTEND/DTSTAMP.
	icsTimeFormat = "20060102T150405Z"
	// icsLineMaxOctets is the RFC 5545 physical line limit, excluding CRLF.
	icsLineMaxOctets = 75
	// icsProdID identifies documents produced by this application.
	icsProdID = "-//kankan//IPTV EPG//EN"
	icsHeader = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:" + icsProdID + "\r\n"
	// defaultCalendarDirName is the subdirectory of the OS temp directory used
	// when callers do not choose an export directory.
	defaultCalendarDirName = "kankan-calendar"
	// defaultICSStop is used when neither the programme nor its guide knows an
	// end time, so a calendar event still has a bounded duration.
	defaultICSStop = 30 * time.Minute
	// icsStaleAge is how long generated calendar files are kept on disk before
	// a later export prunes them.
	icsStaleAge = 24 * time.Hour
	// icsShutdownStaleAge is the grace period before shutdown cleanup removes
	// generated calendar files, so a file handed to the Calendar app seconds
	// earlier remains on disk while the external app imports it.
	icsShutdownStaleAge = time.Minute
	// icsFilenamePrefix marks files owned by this helper so pruning of an
	// explicit user-supplied directory only removes our own exports.
	icsFilenamePrefix = "kankan-epg-"
	// icsFilenameBaseMaxBytes keeps the basename well under the common
	// 255-byte file name limit once prefix, hash and extension are added.
	icsFilenameBaseMaxBytes = 120
)

var (
	// ErrICSProgrammeTitle reports a programme without a title to export.
	ErrICSProgrammeTitle = errors.New("epg: programme title is required for calendar export")
	// ErrICSProgrammeStart reports a programme without a start time to export.
	ErrICSProgrammeStart = errors.New("epg: programme start time is required for calendar export")
	errNonlocalICSPath   = errors.New("epg: Windows calendar file must use a local filesystem path")

	// calendarGOOS and calendarCommandRunner are package-level hooks so tests
	// can verify platform dispatch without launching a real calendar app.
	calendarGOOS          = runtime.GOOS
	calendarCommandRunner = startCalendarProcess
)

// BuildProgrammeICS renders one programme as an RFC 5545 iCalendar document.
// The event ends at prog.Stop when that is usable, otherwise at effectiveStop
// (the next programme's start for open-ended programmes), otherwise 30 minutes
// after the start. All timestamps are written in UTC. The output uses CRLF
// line endings and UTF-8-safe 75-octet folding.
func BuildProgrammeICS(channelName string, prog Programme, effectiveStop, now time.Time) (string, error) {
	title := strings.TrimSpace(stripICSControlChars(prog.Title))
	if title == "" {
		return "", ErrICSProgrammeTitle
	}
	if prog.Start.IsZero() {
		return "", ErrICSProgrammeStart
	}
	channelName = strings.TrimSpace(stripICSControlChars(channelName))
	hasDesc := strings.TrimSpace(stripICSControlChars(prog.Desc)) != ""
	start := prog.Start
	end := programmeCalendarStop(prog, effectiveStop)
	stamp := now
	if stamp.IsZero() {
		stamp = time.Now()
	}

	sum := sha256.Sum256([]byte(icsIdentityKey(channelName, prog)))
	uid := hex.EncodeToString(sum[:16]) + "@kankan.local"

	summary := title
	if channelName != "" {
		summary = channelName + " - " + title
	}

	var b strings.Builder
	b.Grow(512)
	b.WriteString(icsHeader)
	icsWriteLine(&b, "CALSCALE:GREGORIAN")
	icsWriteLine(&b, "METHOD:PUBLISH")
	icsWriteLine(&b, "BEGIN:VEVENT")
	icsWriteLine(&b, "UID:"+uid)
	icsWriteLine(&b, "DTSTAMP:"+stamp.UTC().Format(icsTimeFormat))
	icsWriteLine(&b, "DTSTART:"+start.UTC().Format(icsTimeFormat))
	icsWriteLine(&b, "DTEND:"+end.UTC().Format(icsTimeFormat))
	icsWriteLine(&b, "SUMMARY:"+escapeICSText(summary))
	if hasDesc {
		icsWriteLine(&b, "DESCRIPTION:"+escapeICSText(prog.Desc))
	}
	icsWriteLine(&b, "END:VEVENT")
	icsWriteLine(&b, "END:VCALENDAR")
	return b.String(), nil
}

// programmeCalendarStop resolves the event end, preferring an explicit stop
// over the guide-derived effective stop and finally a short default duration.
// Comparisons happen at UTC whole-second precision to match RFC 5545 DTSTART/DTEND
// serialization and ensure DTEND is always strictly after DTSTART.
func programmeCalendarStop(prog Programme, effectiveStop time.Time) time.Time {
	startSec := prog.Start.UTC().Truncate(time.Second)
	if !prog.Stop.IsZero() && prog.Stop.UTC().Truncate(time.Second).After(startSec) {
		return prog.Stop
	}
	if !effectiveStop.IsZero() && effectiveStop.UTC().Truncate(time.Second).After(startSec) {
		return effectiveStop
	}
	return startSec.Add(defaultICSStop)
}

// stripICSControlChars removes NUL and ASCII control characters (except \r/\n)
// before emptiness checks so control-character-only strings cannot produce empty
// SUMMARY/DESCRIPTION lines or dangling separators.
func stripICSControlChars(value string) string {
	return strings.Map(func(r rune) rune {
		if (r < 0x20 && r != '\n' && r != '\r') || r == 0x7f {
			return -1
		}
		return r
	}, value)
}

// icsIdentityKey builds the stable, unescaped identity used for the event UID
// and the export filename hash. Trimming and UTC formatting keep the identity
// independent of provider spelling and local time zones.
func icsIdentityKey(channelName string, prog Programme) string {
	return strings.Join([]string{
		strings.TrimSpace(channelName),
		strings.TrimSpace(prog.ChannelID),
		prog.Start.UTC().Format(icsTimeFormat),
		strings.TrimSpace(prog.Title),
	}, "\x00")
}

// escapeICSText applies RFC 5545 TEXT escaping and removes characters that
// cannot appear in iCalendar content, so provider titles can never break the
// document structure.
func escapeICSText(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	var b strings.Builder
	b.Grow(len(value))
	for _, r := range value {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == ';':
			b.WriteString(`\;`)
		case r == ',':
			b.WriteString(`\,`)
		case r < 0x20 || r == 0x7f:
			// Drop NUL and the remaining ASCII control characters (tabs
			// included); newlines were handled above.
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// icsWriteLine appends one logical content line followed by CRLF, folding it
// into physical lines of at most 75 octets.
func icsWriteLine(b *strings.Builder, line string) {
	limit := icsLineMaxOctets
	for len(line) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(line[cut]) {
			cut--
		}
		if cut == 0 {
			// Guarantee progress for invalid UTF-8 continuation bytes.
			cut = limit
		}
		b.WriteString(line[:cut])
		b.WriteString("\r\n ")
		line = line[cut:]
		limit = icsLineMaxOctets - 1 // Count the leading space.
	}
	b.WriteString(line)
	b.WriteString("\r\n")
}

// WriteProgrammeICSFile renders a programme and writes it to dir, defaulting
// to a private directory under the OS temp directory. It returns the absolute
// path of the created .ics file.
//
// The default directory must be owned by the current user and protected from
// writes by other users. If it fails validation, the export uses a new temp
// directory.
func WriteProgrammeICSFile(dir, channelName string, prog Programme, effectiveStop time.Time) (string, error) {
	content, err := BuildProgrammeICS(channelName, prog, effectiveStop, time.Now())
	if err != nil {
		return "", err
	}
	var root *os.Root
	if targetDir := strings.TrimSpace(dir); targetDir == "" {
		root, err = defaultCalendarExportDir()
	} else {
		absDir, resolveErr := filepath.Abs(targetDir)
		if resolveErr != nil {
			return "", fmt.Errorf("epg: resolve calendar directory: %w", resolveErr)
		}
		if err := os.MkdirAll(absDir, 0o700); err != nil {
			return "", fmt.Errorf("epg: create calendar directory: %w", err)
		}
		root, err = openCalendarDir(absDir, false)
	}
	if err != nil {
		return "", err
	}
	defer root.Close()
	pruneStaleICSFiles(root, time.Now().Add(-icsStaleAge))
	return writeICSFileAtomic(root, icsFilename(channelName, prog), content)
}

func defaultCalendarExportDir() (*os.Root, error) {
	shared, err := filepath.Abs(filepath.Join(os.TempDir(), defaultCalendarDirName))
	if err != nil {
		return nil, fmt.Errorf("epg: resolve calendar temp directory: %w", err)
	}
	if err := os.Mkdir(shared, 0o700); err == nil || errors.Is(err, fs.ErrExist) {
		if root, err := openCalendarDir(shared, true); err == nil {
			return root, nil
		}
	}
	return openDefaultCalendarFallback()
}

// calendarFallbackOpen validates a freshly created fallback directory. A test replaces it to
// force the rejection path without depending on an unwritable temp directory.
var calendarFallbackOpen func(dir string) (*os.Root, error) = calendarVerifyFallbackDir

func calendarVerifyFallbackDir(dir string) (*os.Root, error) {
	return openCalendarDir(dir, true)
}

// openDefaultCalendarFallback creates the fallback export directory, locks it down and
// validates it. A directory that cannot be locked down or validated is removed again: leaving
// it behind would add an empty kankan-calendar-* entry to %TEMP% on every failed export.
func openDefaultCalendarFallback() (*os.Root, error) {
	dir, err := os.MkdirTemp(os.TempDir(), defaultCalendarDirName+"-*")
	if err != nil {
		return nil, fmt.Errorf("epg: create private calendar directory: %w", err)
	}
	// MkdirTemp honours the process umask and inherits nothing owner-only on NTFS, so the
	// directory is locked down before it is validated.
	if err := restrictCalendarDir(dir); err != nil {
		_ = os.Remove(dir)
		return nil, err
	}
	root, err := calendarFallbackOpen(dir)
	if err != nil {
		_ = os.Remove(dir)
		return nil, err
	}
	return root, nil
}

// openCalendarDir pins the validated directory for subsequent file operations.
func openCalendarDir(path string, requirePrivate bool) (*os.Root, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil, fmt.Errorf("epg: calendar path %q is not a real directory", path)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) || (requirePrivate && !calendarDirIsPrivate(root, opened)) {
		root.Close()
		return nil, fmt.Errorf("epg: could not verify calendar directory %q", path)
	}
	return root, nil
}

// writeICSFileAtomic publishes a complete calendar document in the export directory.
func writeICSFileAtomic(dir *os.Root, name, content string) (string, error) {
	tmpName := ".kankan-ics-" + rand.Text()
	tmp, err := dir.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("epg: create calendar file: %w", err)
	}
	defer func() { _ = fileops.Retry(func() error { return dir.Remove(tmpName) }) }()
	_, writeErr := tmp.WriteString(content)
	closeErr := tmp.Close()
	if writeErr != nil {
		return "", fmt.Errorf("epg: write calendar file: %w", writeErr)
	}
	if closeErr != nil {
		return "", fmt.Errorf("epg: close calendar file: %w", closeErr)
	}
	if err := fileops.ReplaceIn(dir, tmpName, name); err != nil {
		return "", fmt.Errorf("epg: commit calendar file: %w", err)
	}
	return filepath.Join(dir.Name(), name), nil
}

// CleanupCalendarTempDir removes generated exports older than one minute from
// verified default and fallback directories, and removes stale empty fallbacks.
func CleanupCalendarTempDir() {
	tempDir := os.TempDir()
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-icsShutdownStaleAge)
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || (name != defaultCalendarDirName && !strings.HasPrefix(name, defaultCalendarDirName+"-")) {
			continue
		}
		path := filepath.Join(tempDir, name)
		dir, err := openCalendarDir(path, true)
		if err != nil {
			continue
		}
		var stale fs.FileInfo
		if name != defaultCalendarDirName {
			// Removing stale exports can refresh the directory's modification time.
			if info, err := dir.Stat("."); err == nil && info.ModTime().Before(cutoff) {
				stale = info
			}
		}
		pruneStaleICSFiles(dir, cutoff)
		dir.Close()
		if stale != nil {
			if current, err := os.Lstat(path); err == nil && current.IsDir() && os.SameFile(stale, current) {
				_ = os.Remove(path) // A fallback with remaining files stays in place.
			}
		}
	}
}

func pruneStaleICSFiles(dir *os.Root, cutoff time.Time) {
	info, err := dir.Stat(".")
	if err != nil || !calendarDirIsPrivate(dir, info) {
		return
	}
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.HasPrefix(name, icsFilenamePrefix) || !strings.EqualFold(filepath.Ext(name), ".ics") {
			continue
		}
		info, err := dir.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) || !isGeneratedCalendarFile(dir, name, info) {
			continue
		}
		_ = fileops.Retry(func() error { return dir.Remove(name) })
	}
}

func isGeneratedCalendarFile(dir *os.Root, name string, info fs.FileInfo) bool {
	file, err := dir.Open(name)
	if err != nil {
		return false
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return false
	}
	var header [len(icsHeader)]byte
	if _, err := io.ReadFull(file, header[:]); err != nil || string(header[:]) != icsHeader {
		return false
	}
	current, err := dir.Lstat(name)
	return err == nil && current.Mode().IsRegular() && os.SameFile(opened, current)
}

// icsFilename derives a deterministic, traversal-free filename. The original
// text is reduced to letters, digits, '-' and '_'; a hash of the programme
// identity keeps names unique and stable across exports.
func icsFilename(channelName string, prog Programme) string {
	sum := sha256.Sum256([]byte(icsIdentityKey(channelName, prog)))
	base := sanitizeICSFilenameBase(strings.TrimSpace(channelName) + " " + strings.TrimSpace(prog.Title))
	return icsFilenamePrefix + base + "-" + hex.EncodeToString(sum[:4]) + ".ics"
}

func sanitizeICSFilenameBase(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range name {
		safe := r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_')
		if !safe {
			if b.Len() > 0 && !dash {
				b.WriteByte('-')
				dash = true
			}
			continue
		}
		b.WriteRune(r)
		dash = false
	}
	base := strings.Trim(b.String(), "-_")
	if len(base) > icsFilenameBaseMaxBytes {
		base = strings.TrimRight(truncateUTF8Octets(base, icsFilenameBaseMaxBytes), "-_")
	}
	if base == "" {
		return "programme"
	}
	return base
}

// truncateUTF8Octets cuts s to at most max bytes without splitting a rune.
func truncateUTF8Octets(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func isWindowsUNCOrDevicePath(path string) bool {
	isSeparator := func(c byte) bool { return c == '\\' || c == '/' }
	return len(path) >= 2 && isSeparator(path[0]) &&
		(isSeparator(path[1]) || (len(path) >= 3 && path[1:3] == "??" && (len(path) == 3 || isSeparator(path[3]))))
}

// OpenICSFile asks the operating system to open an .ics file with the default
// calendar application.
func OpenICSFile(path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return errors.New("epg: calendar file path is empty")
	}
	// Check the raw spelling before filepath.Clean can collapse the separators.
	if calendarGOOS == "windows" && isWindowsUNCOrDevicePath(trimmed) {
		return errNonlocalICSPath
	}
	cleaned := filepath.Clean(trimmed)
	if !strings.EqualFold(filepath.Ext(cleaned), ".ics") {
		return fmt.Errorf("epg: calendar file %q must have an .ics extension", cleaned)
	}
	absPath, err := filepath.Abs(cleaned)
	if err != nil {
		return fmt.Errorf("epg: resolve calendar file %q: %w", cleaned, err)
	}
	if calendarGOOS == "windows" && isWindowsUNCOrDevicePath(absPath) {
		return errNonlocalICSPath
	}
	// Use Lstat on the leaf path so a symlink named evil.ics cannot bypass
	// the .ics extension check and dispatch a non-calendar target file.
	info, err := os.Lstat(absPath)
	if err != nil {
		return fmt.Errorf("epg: calendar file %q: %w", absPath, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("epg: calendar file %q is not a regular file", absPath)
	}
	if calendarGOOS == "windows" {
		if err := openWindowsCalendarFile(absPath); err != nil {
			return fmt.Errorf("epg: open calendar file: %w", err)
		}
		return nil
	}
	name, args, err := icsOpenCommand(calendarGOOS, absPath)
	if err != nil {
		return err
	}
	if err := calendarCommandRunner(name, args...); err != nil {
		return fmt.Errorf("epg: open calendar file: %w", err)
	}
	return nil
}

// icsOpenCommand maps a platform to its default calendar handler. Arguments are
// passed as an argv slice so paths can never be reinterpreted by a shell.
func icsOpenCommand(goos, path string) (string, []string, error) {
	switch goos {
	case "darwin":
		return "open", []string{path}, nil
	case "linux":
		return "xdg-open", []string{path}, nil
	default:
		return "", nil, fmt.Errorf("epg: opening calendar files is unsupported on %s", goos)
	}
}

// startCalendarProcess launches the platform handler and reports immediate failures
// (such as xdg-open exiting non-zero when no .ics handler is installed) without blocking
// indefinitely if a GUI calendar stays attached.
func startCalendarProcess(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(1500 * time.Millisecond)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return nil
	}
}
