package epg

// SecFix-01: defensive hardening regression tests for the EPG package. Each test
// pins one hostile input the earlier code accepted: oversized lenient fallback
// payloads, a pre-planted calendar export directory, and sidecar files that are
// symlinks or unbounded.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"binggantv/internal/source"
)

// secMalformedFeed builds a feed the strict decoder rejects but whose size is
// controlled by filler, so the lenient capture cap can be crossed without
// crossing the 256 MiB streaming cap.
func secMalformedFeed(size int64) []byte {
	var b bytes.Buffer
	b.WriteString(`<tv><broken`)
	const chunk = `<channel id="m"/><programme channel="c1" start="20261128080000" stop="20261128090000"><title>T</title></programme>`
	for int64(b.Len()) < size {
		b.WriteString(chunk)
	}
	return b.Bytes()
}

// TestSecFixLenientFallbackRejectsOversizedFeed proves the tolerant rescan
// refuses a malformed feed past maxLenientXMLTVBytes instead of materializing it.
// The seekable path previously re-read the whole feed into one []byte, so a
// 256 MiB guide that failed the strict decoder cost 256 MiB of heap.
func TestSecFixLenientFallbackRejectsOversizedFeed(t *testing.T) {
	feed := secMalformedFeed(maxLenientXMLTVBytes + 1)
	if int64(len(feed)) > maxXMLTVBytes {
		t.Fatalf("test premise: feed is %d bytes, over the streaming cap", len(feed))
	}

	t.Run("seekable", func(t *testing.T) {
		file, err := os.CreateTemp(t.TempDir(), "sec-lenient-*")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if _, err := file.Write(feed); err != nil {
			t.Fatal(err)
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		_, err = ParseXMLTV(file)
		if !errors.Is(err, errXMLTVLenientTooLarge) {
			t.Fatalf("oversized lenient feed err = %v, want errXMLTVLenientTooLarge", err)
		}
	})

	t.Run("non-seekable", func(t *testing.T) {
		// Wrapping the reader hides io.Seeker so the replay/spool path runs.
		_, err := ParseXMLTV(struct{ io.Reader }{bytes.NewReader(feed)})
		if !errors.Is(err, errXMLTVLenientTooLarge) {
			t.Fatalf("oversized lenient replay err = %v, want errXMLTVLenientTooLarge", err)
		}
	})

	t.Run("allocation stays bounded", func(t *testing.T) {
		// TotalAlloc is cumulative and monotonic, so the delta measures how much
		// the rejected feed actually allocated. A full capture plus the scanner's
		// copy would be well over 32 MiB; allow slack for the test's own buffers
		// but stay far below the old unbounded read.
		before := allocatedBytes()
		_, _ = ParseXMLTV(struct{ io.Reader }{bytes.NewReader(feed)})
		delta := allocatedBytes() - before
		if delta > 64<<20 {
			t.Fatalf("oversized lenient feed allocated %d bytes, want <= 64 MiB", delta)
		}
	})
}

// TestSecFixLenientFallbackAcceptsUnderCapFeed proves the cap did not break the
// salvage path for feeds that fit it.
func TestSecFixLenientFallbackAcceptsUnderCapFeed(t *testing.T) {
	feed := secMalformedFeed(1 << 20)
	guide, err := ParseXMLTV(struct{ io.Reader }{bytes.NewReader(feed)})
	if err != nil {
		t.Fatalf("under-cap lenient feed err = %v", err)
	}
	if len(guide.ProgramsByChannel["c1"]) == 0 {
		t.Fatalf("under-cap lenient feed recovered no programmes: %+v", guide.ProgramsByChannel)
	}
}

// TestSecFixStreamingStrictFeedStillAllowed proves the 16 MiB lenient cap did
// not shrink the streaming cap: a well-formed guide larger than the lenient cap
// must still parse through the strict decoder, keeping its description up to the
// per-field retention cap and dropping only the excess.
func TestSecFixStreamingStrictFeedStillAllowed(t *testing.T) {
	const descSize = maxLenientXMLTVBytes + (1 << 20)
	var sb strings.Builder
	sb.Grow(descSize + 512)
	sb.WriteString(`<tv><channel id="c1"><display-name>C1</display-name></channel>`)
	sb.WriteString(`<programme channel="c1" start="20260101120000" stop="20260101130000"><title>Big</title><desc>`)
	sb.WriteString(strings.Repeat("x", descSize))
	sb.WriteString(`</desc></programme></tv>`)

	// Both paths: the plain reader streams, the wrapped reader caps its replay.
	for name, r := range map[string]io.Reader{
		"streaming":    strings.NewReader(sb.String()),
		"non-seekable": struct{ io.Reader }{strings.NewReader(sb.String())},
	} {
		t.Run(name, func(t *testing.T) {
			guide, err := ParseXMLTV(r)
			if err != nil {
				t.Fatalf("large strict feed err = %v", err)
			}
			programs := guide.ProgramsByChannel["c1"]
			if len(programs) != 1 {
				t.Fatalf("large strict guide has %d programmes, want one", len(programs))
			}
			// The feed is accepted whole; its description is retained up to the
			// cap instead of costing descSize of heap per field.
			if got := len(programs[0].Desc); got != maxProgrammeDescBytes {
				t.Fatalf("large strict programme description kept %d bytes, want the %d-byte cap", got, maxProgrammeDescBytes)
			}
			if programs[0].Title != "Big" {
				t.Fatalf("large strict programme title = %q, want %q", programs[0].Title, "Big")
			}
		})
	}
}

// TestSecFixProgrammeTextBoundedOverflow pins the RedTeam-05b finding: <title>
// and <desc> used to be buffered without limit, so a gzip feed amplified ~500x
// could retain hundreds of MiB per field. Each subtest feeds text past the abuse
// ceiling and asserts rejection without consuming the full field.
func TestSecFixProgrammeTextBoundedOverflow(t *testing.T) {
	const bombText = maxProgrammeTextSkipBytes + (4 << 20)
	feed := secProgrammeTextFeed(bombText, `<title>`)
	// Even an unused translation must pass the token and decoded-text limits.
	feed = strings.Replace(feed, "<title>", "<title>First title</title><title>", 1)
	plain := strings.NewReader(feed)
	gz := gzipBytes(t, []byte(feed))
	if len(gz) > 64<<10 {
		t.Fatalf("test premise: %d compressed bytes is not an amplification bomb", len(gz))
	}

	for name, r := range map[string]io.Reader{
		"plain":        plain,
		"gzip":         bytes.NewReader(gz),
		"non-seekable": struct{ io.Reader }{bytes.NewReader(gz)},
	} {
		t.Run(name, func(t *testing.T) {
			guide, err := ParseXMLTV(r)
			if !errors.Is(err, errProgrammeTextTooLarge) {
				t.Fatalf("oversized <title> err = %v, want errProgrammeTextTooLarge", err)
			}
			if guide != nil {
				t.Fatal("oversized <title> still produced a guide")
			}
			if r == plain {
				// The reader may have prefetched the opening XML and part of
				// the next buffer when the decoder hit the token limit.
				if got, limit := len(feed)-plain.Len(), maxProgrammeTextSkipBytes+2*xmltvBufferSize; got > limit {
					t.Fatalf("oversized <title> consumed %d bytes, want <= %d", got, limit)
				}
			}
		})
	}
}

// TestSecFixProgrammeTextRetentionCapped proves a text element past the
// per-field cap is truncated at a rune boundary instead of aborting the whole
// guide, so one verbose field never costs more than its cap.
func TestSecFixProgrammeTextRetentionCapped(t *testing.T) {
	// The two-byte prefix shifts both caps into the middle of a three-byte rune.
	const prefix, runeText = "ab", "节"
	title := prefix + strings.Repeat(runeText, (maxProgrammeTitleBytes-len(prefix))/len(runeText)+1)
	desc := prefix + strings.Repeat(runeText, (maxProgrammeDescBytes-len(prefix))/len(runeText)+1)
	guide, err := ParseXMLTV(strings.NewReader(
		`<tv><channel id="c1"><display-name>C1</display-name></channel>` +
			`<programme channel="c1" start="20260101120000" stop="20260101130000">` +
			`<title>` + prefix + `<![CDATA[` + title[len(prefix):] + `]]></title>` +
			`<desc>` + desc + `</desc>` +
			`</programme></tv>`))
	if err != nil {
		t.Fatalf("long-but-under-ceiling text err = %v", err)
	}
	programs := guide.ProgramsByChannel["c1"]
	if len(programs) != 1 {
		t.Fatalf("guide kept %d programmes, want one", len(programs))
	}
	for _, field := range []struct {
		name, got, original string
		cap                 int
	}{
		{"title", programs[0].Title, title, maxProgrammeTitleBytes},
		{"desc", programs[0].Desc, desc, maxProgrammeDescBytes},
	} {
		wantLen := field.cap - (field.cap-len(prefix))%len(runeText)
		if !utf8.ValidString(field.got) || field.got != field.original[:wantLen] {
			t.Fatalf("%s retained %d bytes, want the first %d bytes ending at a UTF-8 boundary", field.name, len(field.got), wantLen)
		}
	}
}

// secProgrammeTextFeed builds one programme whose text field opens with tag and
// holds size bytes of 'A'.
func secProgrammeTextFeed(size int, tag string) string {
	var sb strings.Builder
	sb.Grow(size + 512)
	sb.WriteString(`<tv><channel id="c1"><display-name>C1</display-name></channel>`)
	sb.WriteString(`<programme channel="c1" start="20260101120000" stop="20260101130000">`)
	sb.WriteString(tag)
	sb.WriteString(strings.Repeat("A", size))
	sb.WriteString(`</` + tag[1:] + `</programme></tv>`)
	return sb.String()
}

// TestSecFixHybridScannerBoundsCapture proves HybridScanner.Parse refuses a
// gzip-bomb-style feed instead of expanding it into the full streaming cap.
func TestSecFixHybridScannerBoundsCapture(t *testing.T) {
	oversized := secMalformedFeed(maxHybridScanBytes + 1)
	gz := gzipBytes(t, oversized)
	if len(gz) > 1<<20 {
		t.Fatalf("test premise: bomb compressed to %d bytes, too large to be a bomb", len(gz))
	}
	if _, err := (HybridScanner{}).Parse(bytes.NewReader(gz)); !errors.Is(err, errXMLTVResponseTooLarge) {
		t.Fatalf("oversized hybrid feed err = %v, want errXMLTVResponseTooLarge", err)
	}
	// Plain payloads are bounded identically.
	if _, err := (HybridScanner{}).Parse(bytes.NewReader(oversized)); !errors.Is(err, errXMLTVResponseTooLarge) {
		t.Fatalf("oversized plain hybrid feed err = %v, want errXMLTVResponseTooLarge", err)
	}
}

// TestSecFixReplayReleasedAfterStrictSuccess proves the spooled replay capture
// is dropped as soon as the strict pass succeeds with programmes, so a valid
// feed never keeps a second copy of itself on disk.
func TestSecFixReplayReleasedAfterStrictSuccess(t *testing.T) {
	secSetTempDir(t, t.TempDir())
	// Force the replay to spill by exceeding the in-memory capture limit while
	// staying a valid, fully-parseable guide.
	const descSize = xmltvReplayMemoryLimit + (1 << 20)
	var sb strings.Builder
	sb.Grow(descSize + 512)
	sb.WriteString(`<tv><channel id="c1"><display-name>C1</display-name></channel>`)
	sb.WriteString(`<programme channel="c1" start="20260101120000" stop="20260101130000"><title>Big</title><desc>`)
	sb.WriteString(strings.Repeat("x", descSize))
	sb.WriteString(`</desc></programme></tv>`)

	input := &secXMLTVReplayProbe{Reader: strings.NewReader(sb.String()), t: t}
	guide, err := ParseXMLTV(input)
	if err != nil {
		t.Fatalf("valid large feed err = %v", err)
	}
	if len(guide.ProgramsByChannel["c1"]) != 1 {
		t.Fatalf("valid large guide lost its programme: %+v", guide.ProgramsByChannel)
	}
	if !input.sawSpool {
		t.Fatal("strict parse never spilled replay to disk")
	}
	if after := secCountSpoolFiles(t); after != 0 {
		t.Fatalf("replay spool survived a successful strict parse: %d files", after)
	}
}

type secXMLTVReplayProbe struct {
	io.Reader
	t        *testing.T
	sawSpool bool
}

func (r *secXMLTVReplayProbe) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		r.sawSpool = secCountSpoolFiles(r.t) > 0
	}
	return n, err
}

func TestSecFixReplayDiscardsCapturePastLimit(t *testing.T) {
	for _, available := range []bool{true, false} {
		name := "spool available"
		if !available {
			name = "spool unavailable"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if !available {
				dir = filepath.Join(dir, "missing")
			}
			secSetTempDir(t, dir)
			var replay xmltvReplay
			defer replay.Close()
			chunk := make([]byte, 1<<20)
			for written := 0; written < maxLenientXMLTVBytes; written += len(chunk) {
				if n, err := replay.Write(chunk); n != len(chunk) || err != nil {
					t.Fatalf("replay write = %d, %v", n, err)
				}
			}
			if (replay.file != nil) != available {
				t.Fatalf("unexpected replay spool state, available = %v", available)
			}
			if _, err := replay.Reader(); err != nil {
				t.Fatalf("exactly at the replay limit: %v", err)
			}
			_, _ = replay.Write([]byte{0})
			_, _ = replay.Write(chunk)
			if _, err := replay.Reader(); !errors.Is(err, errXMLTVLenientTooLarge) {
				t.Fatalf("replay above the limit: %v", err)
			}
			if replay.file != nil || replay.mem.Cap() != 0 {
				t.Fatal("oversized replay retained its capture")
			}
			if available {
				entries, err := os.ReadDir(dir)
				if err != nil || len(entries) != 0 {
					t.Fatalf("oversized replay left temp entries: %v, %v", entries, err)
				}
			}
		})
	}
}

func secSetTempDir(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
}

func secSetPrivateTempDir(t *testing.T, dir string) {
	t.Helper()
	secSetTempDir(t, dir)
	cacheDir := t.TempDir()
	prevCacheDir := calendarUserCacheDir
	t.Cleanup(func() { calendarUserCacheDir = prevCacheDir })
	calendarUserCacheDir = func() (string, error) { return cacheDir, nil }
	if runtime.GOOS == "windows" {
		if err := restrictCalendarDir(dir); err != nil {
			t.Fatal(err)
		}
	}
}

func requireSymlink(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	const errorPrivilegeNotHeld = syscall.Errno(1314) // Windows ERROR_PRIVILEGE_NOT_HELD
	if runtime.GOOS == "windows" && errors.Is(err, errorPrivilegeNotHeld) {
		t.Skipf("symlink privilege unavailable: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func secCountSpoolFiles(t *testing.T) int {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(os.TempDir(), "kankan-xmltv-*"))
	if err != nil {
		t.Fatal(err)
	}
	return len(matches)
}

func allocatedBytes() uint64 {
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.TotalAlloc
}

// secCalendarProbe returns a Programme that always renders successfully.
func secCalendarProbe() Programme {
	start := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	return Programme{Start: start, Stop: start.Add(time.Hour), ChannelID: "c", Title: "新闻"}
}

// TestSecFixCalendarRejectsSymlinkedDefaultDir proves a pre-planted symlink at
// $TMPDIR/kankan-calendar is never written through and never pruned: the export
// falls back to a fresh private directory instead.
func TestSecFixCalendarRejectsSymlinkedDefaultDir(t *testing.T) {
	base := t.TempDir()
	secSetPrivateTempDir(t, base)

	victim := filepath.Join(base, "victim")
	if err := os.Mkdir(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(victim, "family-calendar.ics")
	if err := os.WriteFile(foreign, []byte("foreign"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(foreign, old, old); err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(os.TempDir(), defaultCalendarDirName)
	requireSymlink(t, victim, shared)

	path, err := WriteProgrammeICSFile("", "CCTV-1", secCalendarProbe(), time.Time{})
	if err != nil {
		t.Fatalf("WriteProgrammeICSFile: %v", err)
	}
	if filepath.Dir(path) == shared || filepath.Dir(path) == victim {
		t.Fatalf("export was written into the symlinked directory: %q", path)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("export missing: %v", err)
	}
	// The symlink target is untouched: no export appeared and nothing vanished.
	entries, err := os.ReadDir(victim)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "family-calendar.ics" {
		t.Fatalf("symlink target changed: %v", entries)
	}
	// The shutdown sweep must skip the untrusted directory too.
	_ = os.Chtimes(foreign, old, old)
	CleanupCalendarTempDir()
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("CleanupCalendarTempDir followed the symlink and removed a foreign file: %v", err)
	}
	// The symlink itself is left for its owner to remove; only the fallback
	// directory is ours.
	_ = os.RemoveAll(filepath.Dir(path))
}

func TestSecFixCalendarRejectsWritableDefaultDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits do not apply on Windows")
	}
	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{{"group writable", 0o770}, {"world writable", 0o707}, {"0777", 0o777}} {
		t.Run(tc.name, func(t *testing.T) {
			secSetTempDir(t, t.TempDir())
			shared := filepath.Join(os.TempDir(), defaultCalendarDirName)
			if err := os.Mkdir(shared, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(shared, tc.mode); err != nil {
				t.Fatal(err)
			}
			stale := filepath.Join(shared, icsFilenamePrefix+"old-00000000.ics")
			secWriteStaleCalendar(t, stale, icsHeader)
			path, err := WriteProgrammeICSFile("", "CCTV-1", secCalendarProbe(), time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			if filepath.Dir(path) == shared {
				t.Fatalf("export used a writable directory: %q", path)
			}
			CleanupCalendarTempDir()
			entries, err := os.ReadDir(shared)
			if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(stale) {
				t.Fatalf("untrusted directory changed: %v, %v", entries, err)
			}
		})
	}
}

func TestSecFixCalendarPrunesOnlyGeneratedFiles(t *testing.T) {
	secSetPrivateTempDir(t, t.TempDir())
	shared := filepath.Join(os.TempDir(), defaultCalendarDirName)
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if err := restrictCalendarDir(shared); err != nil {
			t.Fatal(err)
		}
	}
	stale := filepath.Join(shared, icsFilenamePrefix+"old-00000000.ics")
	secWriteStaleCalendar(t, stale, icsHeader)
	const foreignICS = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:Example\r\nEND:VCALENDAR\r\n"
	for _, name := range []string{"family-calendar.ics", icsFilenamePrefix + "other-01234567.ics"} {
		secWriteStaleCalendar(t, filepath.Join(shared, name), foreignICS)
	}
	outside := filepath.Join(t.TempDir(), "calendar.ics")
	secWriteStaleCalendar(t, outside, icsHeader)
	link := filepath.Join(shared, icsFilenamePrefix+"linked-00000000.ics")
	var linked bool
	t.Run("symlink fixture", func(t *testing.T) {
		requireSymlink(t, outside, link)
		linked = true
	})

	path, err := WriteProgrammeICSFile("", "CCTV-1", secCalendarProbe(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(path) != shared {
		t.Fatalf("export directory = %q, want %q", filepath.Dir(path), shared)
	}
	if _, err := os.Lstat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale generated calendar was retained: %v", err)
	}
	CleanupCalendarTempDir()
	for _, name := range []string{"family-calendar.ics", icsFilenamePrefix + "other-01234567.ics"} {
		if data, err := os.ReadFile(filepath.Join(shared, name)); err != nil || string(data) != foreignICS {
			t.Fatalf("foreign calendar %q changed: %v", name, err)
		}
	}
	if linked {
		if dest, err := os.Readlink(link); err != nil || dest != outside {
			t.Fatalf("calendar symlink changed: %q, %v", dest, err)
		}
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != icsHeader {
		t.Fatalf("calendar outside the export directory changed: %v", err)
	}
}

func secWriteStaleCalendar(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

// TestSecFixSidecarRejectsSymlinks proves readEPGSidecar refuses a .hops or
// .url sidecar that is a symlink instead of reading whatever it points at.
func TestSecFixSidecarRejectsSymlinks(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte(`{"http://a.test/x.xml":"http://proxy.test:8080"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{hopsSuffix, urlSuffix} {
		t.Run(suffix, func(t *testing.T) {
			link := filepath.Join(dir, "epg-key"+suffix)
			requireSymlink(t, secret, link)
			if data, err := readEPGSidecar(link); err == nil {
				t.Fatalf("symlinked %s sidecar was read: %q", suffix, data)
			}
		})
	}
	// Directories are refused as well.
	folder := filepath.Join(dir, "epg-dir"+hopsSuffix)
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if data, err := readEPGSidecar(folder); err == nil {
		t.Fatalf("directory sidecar was read: %q", data)
	}
}

// TestSecFixSidecarRejectsOversizedFile proves a sidecar past the 1 MiB cap is
// refused before it is read into memory, while a normal one still loads.
func TestSecFixSidecarRejectsOversizedFile(t *testing.T) {
	dir := t.TempDir()
	oversized := filepath.Join(dir, "epg-big"+urlSuffix)
	if err := os.WriteFile(oversized, bytes.Repeat([]byte("u"), maxEPGSidecarBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := readEPGSidecar(oversized); err == nil {
		t.Fatalf("oversized sidecar was read: %d bytes", len(data))
	}
	// Exactly at the cap still loads.
	atCap := filepath.Join(dir, "epg-cap"+urlSuffix)
	if err := os.WriteFile(atCap, bytes.Repeat([]byte("u"), maxEPGSidecarBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := readEPGSidecar(atCap); err != nil || len(data) != maxEPGSidecarBytes {
		t.Fatalf("at-cap sidecar = %d bytes, %v", len(data), err)
	}
}

func TestSecFixCacheConsumersRejectInvalidSidecars(t *testing.T) {
	const sourceURL = "https://epg.test/guide.xml"
	for _, kind := range []string{"regular", "oversized", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			mgr := NewManager(dir, time.Hour)
			spec := SourceSpec{URL: sourceURL}
			key := guideCacheKey(spec)
			if err := os.WriteFile(filepath.Join(dir, key), []byte(round56Guide("Sec")), 0o600); err != nil {
				t.Fatal(err)
			}
			for suffix, content := range map[string]string{urlSuffix: sourceURL, hopsSuffix: `{"version":2,"stripped":false,"hops":{}}`} {
				path := filepath.Join(dir, key+suffix)
				switch kind {
				case "regular":
				case "oversized":
					content += strings.Repeat(" ", maxEPGSidecarBytes-len(content)+1)
				case "symlink":
					target := filepath.Join(t.TempDir(), "sidecar")
					requireSymlink(t, target, path)
					path = target
				}
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			valid := kind == "regular"
			wantURL := key
			if valid {
				wantURL = sourceURL
			}
			entries := mgr.ListCacheEntries()
			if len(entries) != 1 || entries[0].SourceURL != wantURL {
				t.Fatalf("cache entries = %+v, want one entry with SourceURL %q", entries, wantURL)
			}
			if fresh := mgr.hasFreshDiskGuide(spec, key, time.Now(), time.Hour, time.Hour); fresh != valid {
				t.Fatalf("hasFreshDiskGuide = %v, want %v", fresh, valid)
			}
			if guide, _, _ := mgr.readDisk(t.Context(), spec, key); (guide != nil) != valid {
				t.Fatalf("guide available from disk = %v, want %v", guide != nil, valid)
			}
		})
	}
}

// RedTeam-22 (P1): an EPG feed URL is user-supplied, but it is usually a public provider
// URL. Before this guard, a public feed that answered 302 to http://127.0.0.1:<port>/ or
// http://169.254.169.254/latest/meta-data/ made the app fetch the internal service and
// hand its body to the XMLTV/DIYP parser, i.e. a blind SSRF through the guide updater.
// A *user-typed* loopback or LAN feed keeps working, since that address was explicit.

// secEPGTransport answers the public feed URL with a 302 to target and every restricted
// destination with a valid guide, so a fetch that follows the hop would succeed.
func secEPGTransport(target string, restrictedHits *atomic.Int32) roundTripFunc {
	return func(r *http.Request) (*http.Response, error) {
		if source.IsRestrictedMediaHost(r.URL.Hostname()) {
			restrictedHits.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/xml"}},
				Body:       io.NopCloser(strings.NewReader(round56Guide("Internal"))),
				Request:    r,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     http.Header{"Location": []string{target}},
			Body:       http.NoBody,
			Request:    r,
		}, nil
	}
}

// TestSecHardeningEPGRefusesRedirectToRestrictedDestination pins the redirect half of the
// fix on the full fetch path, so the guard is proven where feeds actually load.
func TestSecHardeningEPGRefusesRedirectToRestrictedDestination(t *testing.T) {
	for _, target := range []string{
		"http://127.0.0.1:8080/guide.xml",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]/guide.xml",
		"http://192.168.1.1/guide.xml",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://[64:ff9b::7f00:1]/guide.xml",
		"http://[2002:7f00:1::]/guide.xml",
	} {
		t.Run(target, func(t *testing.T) {
			var restrictedHits atomic.Int32
			client := &http.Client{Transport: secEPGTransport(target, &restrictedHits)}
			endpoint, err := parseEndpoint("https://epg.public.example/guide.xml")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := openResponse(t.Context(), client, endpoint, nil); err == nil {
				t.Fatalf("public EPG feed followed a redirect to %s", target)
			} else if !errors.Is(err, errEPGRestrictedRedirect) {
				t.Fatalf("redirect to %s err = %v, want errEPGRestrictedRedirect", target, err)
			}
			if got := restrictedHits.Load(); got != 0 {
				t.Fatalf("the EPG fetch dialled %s %d times", target, got)
			}
		})
	}
}

// TestSecHardeningLoopbackEPGKeepsRedirects proves the guard is scoped to public origins:
// a user-typed loopback or LAN guide URL still follows its redirects, which local
// provider setups rely on.
func TestSecHardeningLoopbackEPGKeepsRedirects(t *testing.T) {
	guide := round56Guide("Local")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hop" {
			http.Redirect(w, r, "/guide.xml", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, guide)
	}))
	defer srv.Close()

	endpoint, err := parseEndpoint(srv.URL + "/hop")
	if err != nil {
		t.Fatal(err)
	}
	body, err := openResponse(t.Context(), srv.Client(), endpoint, nil)
	if err != nil {
		t.Fatalf("loopback EPG redirect err = %v, want success", err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, []byte(guide)) {
		t.Fatalf("loopback EPG redirect body = %d bytes, want %d", len(got), len(guide))
	}
}

// TestSecHardeningEPGFetchClientInstallsDialGuard pins the post-DNS half of the fix: the
// client a public feed is fetched with carries the restricted-dial guard under the redirect
// policy, so a DNS answer pointing at loopback, RFC1918 or a cloud metadata address is
// refused before it is connected to. The dial guard's own behaviour is pinned by
// internal/source's proxy SSRF tests; here the wiring and the scoping are pinned.
func TestSecHardeningEPGFetchClientInstallsDialGuard(t *testing.T) {
	publicURL, err := parseEndpoint("https://epg.public.example/guide.xml")
	if err != nil {
		t.Fatal(err)
	}
	localURL, err := parseEndpoint("http://127.0.0.1:9981/guide.xml")
	if err != nil {
		t.Fatal(err)
	}
	// A transport whose dialer only the guard can replace: the caller's copy still has it.
	dial := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("unused-dialer") }
	base := &http.Client{Transport: &http.Transport{DialContext: dial}}

	guarded := epgFetchClient(base, publicURL)
	outer, ok := guarded.Transport.(*onceCloseTransport)
	if !ok {
		t.Fatalf("public feed transport = %T, want the once-close redirect wrapper", guarded.Transport)
	}
	if _, ok := outer.base.(interface{ Unwrap() http.RoundTripper }); !ok {
		t.Fatalf("guarded transport = %T, want the restricted-dial guard under the redirect policy", outer.base)
	}
	defaultOuter, ok := epgFetchClient(nil, publicURL).Transport.(*onceCloseTransport)
	if !ok || defaultOuter.base == defaultHTTPClient.Transport {
		t.Fatal("public feed with a nil client skipped the dial guard")
	}
	if guarded.CheckRedirect == nil {
		t.Fatal("public feed client lost its redirect policy")
	}
	if base.CheckRedirect != nil || base.Timeout != 0 {
		t.Fatal("epgFetchClient mutated the caller's client")
	}
	if base.Transport.(*http.Transport).DialContext == nil {
		t.Fatal("the dial guard mutated the caller's transport")
	}

	// A restricted origin keeps a plain transport: nothing to rebind onto.
	local := epgFetchClient(base, localURL)
	if outer, ok := local.Transport.(*onceCloseTransport); !ok || outer.base != base.Transport {
		t.Fatal("a loopback guide URL was dial-guarded, breaking local providers")
	}
	fake := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("custom")
	})}
	if got := source.WithRestrictedDialGuard(fake); got != fake {
		t.Fatal("a custom RoundTripper must come back unchanged: it has no dialer to guard")
	}
}

// epgCyclicTransport's Unwrap returns itself, like a hostile custom RoundTripper.
type epgCyclicTransport struct{}

func (epgCyclicTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unused")
}
func (t *epgCyclicTransport) Unwrap() http.RoundTripper { return t }

// epgLoopTransport's Unwrap follows a pointer that can cycle between wrappers.
type epgLoopTransport struct{ next http.RoundTripper }

func (t *epgLoopTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unused")
}
func (t *epgLoopTransport) Unwrap() http.RoundTripper { return t.next }

// TestEPGRestrictedDialGuardWalkIsBounded pins Wave-6 CI #5: a custom
// RoundTripper whose Unwrap cycles used to hang epgHasRestrictedDialGuard in an
// unbounded loop during every public EPG fetch.
func TestEPGRestrictedDialGuardWalkIsBounded(t *testing.T) {
	cyclic := &epgCyclicTransport{}
	if epgHasRestrictedDialGuard(&http.Client{Transport: cyclic}) {
		t.Fatal("self-unwrapping transport reported a guard")
	}
	a := &epgLoopTransport{}
	b := &epgLoopTransport{next: a}
	a.next = b
	if epgHasRestrictedDialGuard(&http.Client{Transport: a}) {
		t.Fatal("cyclic transport pair reported a guard")
	}
	// A real guard behind a wrapper is still found.
	guarded := source.WithRestrictedDialGuard(&http.Client{Transport: &http.Transport{}})
	if !epgHasRestrictedDialGuard(&http.Client{Transport: &epgLoopTransport{next: guarded.Transport}}) {
		t.Fatal("guarded transport behind a wrapper was not found")
	}
}

// epgSliceTransport is a RoundTripper whose dynamic type is a slice, so
// comparing two transports holding it panics. An empty value unwraps to itself,
// forming the same self-cycle as epgCyclicTransport.
type epgSliceTransport []http.RoundTripper

func (epgSliceTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("unused")
}
func (t epgSliceTransport) Unwrap() http.RoundTripper {
	if len(t) == 0 {
		return t
	}
	return t[0]
}

// TestEPGRestrictedDialGuardWalkNonComparableTransport pins Wave-6 Lane W6-4D
// P3-1: epgHasRestrictedDialGuard compared the unwrapped transport with the
// current one, which panicked for a non-comparable custom RoundTripper before
// the depth bound could terminate the walk.
func TestEPGRestrictedDialGuardWalkNonComparableTransport(t *testing.T) {
	if epgHasRestrictedDialGuard(&http.Client{Transport: epgSliceTransport{}}) {
		t.Fatal("slice-backed self-unwrapping transport reported a guard")
	}
	guarded := source.WithRestrictedDialGuard(&http.Client{Transport: &http.Transport{}})
	if !epgHasRestrictedDialGuard(&http.Client{Transport: epgSliceTransport{guarded.Transport}}) {
		t.Fatal("guarded transport behind a non-comparable wrapper was not found")
	}
}

// TestEPGCrossOriginRedirectDropsCustomHost pins Wave-6 CF #2: Go preserves a
// custom req.Host across a scheme-relative redirect, so the EPG redirect hook
// must clear it when the redirect leaves the origin.
func TestEPGCrossOriginRedirectDropsCustomHost(t *testing.T) {
	var gotHost, gotSecret string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotSecret = r.Host, r.Header.Get("X-EPG-Secret")
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	targetURL, err := url.Parse(target.URL)
	if err != nil {
		t.Fatal(err)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Scheme-relative cross-origin redirect: the different port is a different origin.
		w.Header().Set("Location", "//"+targetURL.Host+"/final")
		w.WriteHeader(http.StatusFound)
	}))
	defer origin.Close()
	originURL, err := url.Parse(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := epgFetchClient(&http.Client{}, originURL)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin.URL+"/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "internal-vhost.example"
	req.Header.Set("X-EPG-Secret", "secret")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if gotHost != targetURL.Host {
		t.Fatalf("redirect target Host = %q, want %q", gotHost, targetURL.Host)
	}
	if gotSecret != "" {
		t.Fatalf("custom header leaked across origin: %q", gotSecret)
	}
}

func TestCleanupCalendarPrunesExpiredFallbackExports(t *testing.T) {
	secSetPrivateTempDir(t, t.TempDir())
	shared := filepath.Join(os.TempDir(), defaultCalendarDirName)
	if err := os.WriteFile(shared, []byte("occupy default directory name"), 0o600); err != nil {
		t.Fatal(err)
	}
	stale, err := WriteProgrammeICSFile("", "News", secCalendarProbe(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := WriteProgrammeICSFile("", "News", secCalendarProbe(), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-2 * icsShutdownStaleAge)
	if err := os.Chtimes(stale, then, then); err != nil {
		t.Fatal(err)
	}
	CleanupCalendarTempDir()
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale fallback export still exists: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("recent export was pruned: %v", err)
	}
}
