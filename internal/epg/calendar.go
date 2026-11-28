package epg

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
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
	// defaultCalendarDirName is the subdirectory of the OS temp directory used
	// when callers do not choose an export directory.
	defaultCalendarDirName = "kankan-calendar"
	// defaultICSStop is used when neither the programme nor its guide knows an
	// end time, so a calendar event still has a bounded duration.
	defaultICSStop = 30 * time.Minute
	// icsStaleAge is how long generated calendar files are kept on disk before
	// a later export prunes them.
	icsStaleAge = 24 * time.Hour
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
	icsWriteLine(&b, "BEGIN:VCALENDAR")
	icsWriteLine(&b, "VERSION:2.0")
	icsWriteLine(&b, "PRODID:"+icsProdID)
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
	var b strings.Builder
	b.Grow(len(value))
	for _, r := range value {
		if (r < 0x20 && r != '\n' && r != '\r') || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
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
	for i, part := range foldICSLine(line) {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(part)
		b.WriteString("\r\n")
	}
}

// foldICSLine splits a logical line into chunks that fit the RFC 5545 octet
// limit without cutting a UTF-8 rune in half. Continuation chunks carry no
// leading space here; icsWriteLine adds it.
func foldICSLine(line string) []string {
	if len(line) <= icsLineMaxOctets {
		return []string{line}
	}
	var parts []string
	remaining := line
	limit := icsLineMaxOctets
	for len(remaining) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(remaining[cut]) {
			cut--
		}
		if cut == 0 {
			// Invalid UTF-8 with an oversized run of continuation bytes;
			// fall back to a hard cut rather than looping forever.
			cut = limit
		}
		parts = append(parts, remaining[:cut])
		remaining = remaining[cut:]
		// Every continuation line starts with one space, which counts
		// toward the 75-octet limit.
		limit = icsLineMaxOctets - 1
	}
	return append(parts, remaining)
}

// WriteProgrammeICSFile renders a programme and writes it to dir, defaulting
// to a private directory under the OS temp directory. It returns the absolute
// path of the created .ics file.
func WriteProgrammeICSFile(dir, channelName string, prog Programme, effectiveStop time.Time) (string, error) {
	content, err := BuildProgrammeICS(channelName, prog, effectiveStop, time.Now())
	if err != nil {
		return "", err
	}
	targetDir := strings.TrimSpace(dir)
	defaultDir := targetDir == ""
	if defaultDir {
		targetDir = filepath.Join(os.TempDir(), defaultCalendarDirName)
	}
	absDir, err := filepath.Abs(filepath.Clean(targetDir))
	if err != nil {
		return "", fmt.Errorf("epg: resolve calendar directory: %w", err)
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return "", fmt.Errorf("epg: create calendar directory: %w", err)
	}
	// The dedicated default directory is ours to sweep entirely. In an
	// explicit directory only files this helper named are considered stale.
	pruneStaleICSFiles(absDir, time.Now().Add(-icsStaleAge), !defaultDir)
	return writeICSFileAtomic(absDir, icsFilename(channelName, prog), content)
}

// writeICSFileAtomic writes content through a temporary file in the same
// directory so a calendar application never observes a partial document.
func writeICSFileAtomic(dir, name, content string) (string, error) {
	tmp, err := os.CreateTemp(dir, ".kankan-ics-*")
	if err != nil {
		return "", fmt.Errorf("epg: create calendar file: %w", err)
	}
	tmpName := tmp.Name()
	remove := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		remove()
		return "", fmt.Errorf("epg: secure calendar file: %w", err)
	}
	if _, err := tmp.WriteString(content); err != nil {
		remove()
		return "", fmt.Errorf("epg: write calendar file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("epg: close calendar file: %w", err)
	}
	path := filepath.Join(dir, name)
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("epg: commit calendar file: %w", err)
	}
	return path, nil
}

// pruneStaleICSFiles removes regular .ics files older than cutoff. When
// ownOnly is set, only files carrying icsFilenamePrefix are removed. Failures
// are ignored: pruning is opportunistic housekeeping.
func pruneStaleICSFiles(dir string, cutoff time.Time, ownOnly bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !strings.EqualFold(filepath.Ext(name), ".ics") {
			continue
		}
		if ownOnly && !strings.HasPrefix(name, icsFilenamePrefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, name))
	}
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

// OpenICSFile asks the operating system to open an .ics file with the default
// calendar application. The handler is launched directly (never through a
// shell), and the wait happens in the background so the child cannot linger as
// a zombie.
func OpenICSFile(path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return errors.New("epg: calendar file path is empty")
	}
	cleaned := filepath.Clean(trimmed)
	if !strings.EqualFold(filepath.Ext(cleaned), ".ics") {
		return fmt.Errorf("epg: calendar file %q must have an .ics extension", cleaned)
	}
	absPath, err := filepath.Abs(cleaned)
	if err != nil {
		return fmt.Errorf("epg: resolve calendar file %q: %w", cleaned, err)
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
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", path}, nil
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
