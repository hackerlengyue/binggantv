package epg

// Round59: bounded EPG disk cache (age + byte budget), share-delete reads for
// Windows eviction, a token-driven XMLTV decoder, klauspost gzip, and O(log N)
// lookups for start-sorted guides.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func round59CacheKey(label string) string {
	sum := sha256.Sum256([]byte(label))
	return cachePrefix + hex.EncodeToString(sum[:]) + cacheSuffix
}

// writeRound59DiskEntry stages a committed disk cache entry: the guide file with
// its modification time, the URL sidecar, and optionally a hop sidecar.
func writeRound59DiskEntry(t *testing.T, dir, key string, size int, modTime time.Time, hops bool) {
	t.Helper()
	path := filepath.Join(dir, key)
	if err := os.WriteFile(path, bytes.Repeat([]byte("g"), size), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+urlSuffix, []byte("http://example.test/"+key), 0o600); err != nil {
		t.Fatal(err)
	}
	if hops {
		if err := os.WriteFile(path+hopsSuffix, []byte(`{"hop":"node"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func round59PendingGuide(t *testing.T, dir string, size int) string {
	t.Helper()
	file, err := os.CreateTemp(dir, cacheTempPrefix+"*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(bytes.Repeat([]byte("n"), size)); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return file.Name()
}

func round59Missing(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		t.Fatal(err)
	}
	return false
}

func TestRound59DiskCacheAgeBudgetEvictsExpiredGuidesWithSidecars(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, time.Hour)
	mgr.maxDiskAge = time.Hour
	mgr.maxDiskBytes = 1 << 30

	now := time.Now()
	expired := round59CacheKey("expired")
	recent := round59CacheKey("recent")
	writeRound59DiskEntry(t, dir, expired, 128, now.Add(-2*time.Hour), true)
	writeRound59DiskEntry(t, dir, recent, 128, now.Add(-10*time.Minute), true)
	// Pruning must invalidate the in-memory index of an evicted guide.
	mgr.entries[expired] = &guideEntry{guide: &Guide{}, lastUsed: now}
	mgr.entries[recent] = &guideEntry{guide: &Guide{}, lastUsed: now}

	newKey := round59CacheKey("new")
	pending := round59PendingGuide(t, dir, 64)
	mgr.commitDiskLocked(newKey, pending, "http://example.test/new.xml", nil)

	expiredPath := filepath.Join(dir, expired)
	for _, path := range []string{expiredPath, expiredPath + urlSuffix, expiredPath + hopsSuffix} {
		if !round59Missing(t, path) {
			t.Fatalf("expired cache file %q survived pruning", path)
		}
	}
	if mgr.entries[expired] != nil {
		t.Fatal("expired guide stayed in the in-memory cache")
	}

	recentPath := filepath.Join(dir, recent)
	for _, path := range []string{recentPath, recentPath + urlSuffix, recentPath + hopsSuffix} {
		if round59Missing(t, path) {
			t.Fatalf("recent cache file %q was pruned", path)
		}
	}
	if mgr.entries[recent] == nil {
		t.Fatal("recent guide was dropped from the in-memory cache")
	}

	newPath := filepath.Join(dir, newKey)
	if round59Missing(t, newPath) {
		t.Fatal("newly written guide was pruned")
	}
	if files, _ := mgr.CacheStats(); files != 2 {
		t.Fatalf("CacheStats files = %d, want 2", files)
	}

	// Unrelated files and interrupted-download temp files are not cache entries.
	junk := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(junk, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(dir, cacheTempPrefix+"stale")
	if err := os.WriteFile(temp, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr.commitDiskLocked(round59CacheKey("third"), round59PendingGuide(t, dir, 8), "", nil)
	for _, path := range []string{junk, temp} {
		if round59Missing(t, path) {
			t.Fatalf("non-guide file %q was pruned", path)
		}
	}
}

func TestRound59DiskCacheByteBudgetEvictsOldestGuides(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(dir, time.Hour)
	mgr.maxDiskAge = 0 // age budget disabled
	mgr.maxDiskBytes = 500

	now := time.Now()
	keys := map[string]string{
		"oldest": round59CacheKey("oldest"),
		"middle": round59CacheKey("middle"),
		"newer":  round59CacheKey("newer"),
	}
	writeRound59DiskEntry(t, dir, keys["oldest"], 100, now.Add(-3*time.Hour), true)
	writeRound59DiskEntry(t, dir, keys["middle"], 100, now.Add(-2*time.Hour), true)
	writeRound59DiskEntry(t, dir, keys["newer"], 100, now.Add(-time.Hour), true)

	newKey := round59CacheKey("new")
	mgr.commitDiskLocked(newKey, round59PendingGuide(t, dir, 50), "http://example.test/new.xml", nil)

	// Each entry is its 100-byte guide plus ~105 bytes of sidecars; the new
	// entry adds ~80 more, so only the oldest entry has to go.
	oldestPath := filepath.Join(dir, keys["oldest"])
	for _, path := range []string{oldestPath, oldestPath + urlSuffix, oldestPath + hopsSuffix} {
		if !round59Missing(t, path) {
			t.Fatalf("oldest cache file %q survived the byte budget", path)
		}
	}
	for _, discard := range []string{"middle", "newer"} {
		path := filepath.Join(dir, keys[discard])
		if round59Missing(t, path) {
			t.Fatalf("newer guide %q was evicted before the oldest", discard)
		}
		if round59Missing(t, path+hopsSuffix) {
			t.Fatalf("hop sidecar of %q was evicted early", discard)
		}
	}
	if round59Missing(t, filepath.Join(dir, newKey)) {
		t.Fatal("newly written guide was evicted")
	}
	if total := round59CacheDirBytes(t, dir); total > mgr.maxDiskBytes {
		t.Fatalf("disk cache holds %d bytes, over the %d-byte budget", total, mgr.maxDiskBytes)
	}

	// A guide whose entry cannot fit the whole budget by itself is kept in
	// memory only: it must not be published, its temp file is removed, and the
	// remaining entries are trimmed so the disk budget still holds.
	tight := NewManager(t.TempDir(), time.Hour)
	tight.maxDiskAge = 0
	tight.maxDiskBytes = 100
	writeRound59DiskEntry(t, tight.cacheDir, keys["middle"], 10, now.Add(-2*time.Hour), false)
	writeRound59DiskEntry(t, tight.cacheDir, keys["newer"], 10, now.Add(-time.Hour), false)
	tightKey := round59CacheKey("large-new")
	tightPending := round59PendingGuide(t, tight.cacheDir, 4096)
	tight.commitDiskLocked(tightKey, tightPending, "", nil)
	if !round59Missing(t, filepath.Join(tight.cacheDir, tightKey)) {
		t.Fatal("guide larger than the byte budget was published to disk")
	}
	if !round59Missing(t, tightPending) {
		t.Fatal("rejected guide left its temp file behind")
	}
	for _, leftover := range []string{urlSuffix, hopsSuffix} {
		if !round59Missing(t, filepath.Join(tight.cacheDir, tightKey+leftover)) {
			t.Fatalf("rejected guide left a %s sidecar behind", leftover)
		}
	}
	for _, discard := range []string{"middle", "newer"} {
		if !round59Missing(t, filepath.Join(tight.cacheDir, keys[discard])) {
			t.Fatalf("guide %q survived an over-budget commit", discard)
		}
	}
	if total := round59CacheDirBytes(t, tight.cacheDir); total != 0 {
		t.Fatalf("disk cache holds %d bytes after rejecting an over-budget guide, want 0", total)
	}
}

// round59CacheDirBytes totals every guide cache file and sidecar on disk.
func round59CacheDirBytes(t *testing.T, dir string) int64 {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if !isValidGuideCacheName(name) {
			base, found := strings.CutSuffix(name, filepath.Ext(name))
			if !found || !isValidGuideCacheName(base) {
				continue
			}
		}
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		total += info.Size()
	}
	return total
}

// --- XMLTV decoder parity ---------------------------------------------------

type round59XMLChannel struct {
	ID    string   `xml:"id,attr"`
	Names []string `xml:"display-name"`
}

type round59XMLProgramme struct {
	Start     string   `xml:"start,attr"`
	Stop      string   `xml:"stop,attr"`
	ChannelID string   `xml:"channel,attr"`
	Titles    []string `xml:"title"`
	Descs     []string `xml:"desc"`
}

// decodeRound59Reference is the reflection-based decoder the fast path replaced.
func decodeRound59Reference(r io.Reader) (*xmltvBuilder, error) {
	builder := newXMLTVBuilder()
	d := xml.NewDecoder(r)
	var root, closed bool
	for {
		token, err := d.Token()
		if errors.Is(err, io.EOF) {
			if !closed {
				return nil, errors.New("missing or unclosed XMLTV root")
			}
			return builder, nil
		}
		if err != nil {
			return nil, err
		}
		switch token := token.(type) {
		case xml.StartElement:
			if !root {
				if token.Name.Local != "tv" {
					return nil, errors.New("expected XMLTV tv root")
				}
				root = true
				continue
			}
			if closed {
				return nil, errors.New("element after XMLTV root")
			}
			switch token.Name.Local {
			case "channel":
				var ch round59XMLChannel
				if err := d.DecodeElement(&ch, &token); err != nil {
					return nil, err
				}
				builder.addChannel(ch.ID, ch.Names)
			case "programme":
				var p round59XMLProgramme
				if err := d.DecodeElement(&p, &token); err != nil {
					return nil, err
				}
				if err := builder.addProgramme(p.Start, p.Stop, p.ChannelID, firstText(p.Titles), firstText(p.Descs)); err != nil {
					return nil, err
				}
			default:
				if err := d.Skip(); err != nil {
					return nil, err
				}
			}
		case xml.EndElement:
			closed = true
		case xml.CharData:
			if (!root || closed) && strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(token)), "\xef\xbb\xbf")) != "" {
				return nil, errors.New("character data outside XMLTV root")
			}
		}
	}
}

const round59EntityFeed = `<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="ch&amp;1">
    <display-name>A &amp; B &lt; C &#39;D&#x27; &quot;E&quot; &apos;F&apos;</display-name>
    <display-name> <![CDATA[Second <name> & more]]> </display-name>
    <nested><display-name>Ignored</display-name></nested>
  </channel>
  <channel id="c2"><display-name>Two</display-name></channel>
  <programme start="20260101120000 +0800" stop="20260101130000 +0800" channel="ch&amp;1">
    <title>   </title>
    <title>Morning &amp; Sports &#8212; &#x4E2D;</title>
    <title>Later title</title>
    <desc><![CDATA[Results < scores & stats]]></desc>
    <desc>second desc</desc>
    <category>ignored</category>
    <nested><title>ignored title</title></nested>
  </programme>
  <programme start="20260101130000" channel="c2">
    <title>Open <b>bold</b> end</title>
    <desc>D1</desc>
  </programme>
  <programme start="not-a-time" channel="c2"><title>skipped</title></programme>
  <programme start="20260101140000"><title>missing channel</title></programme>
</tv>`

func TestRound59DecodeXMLTVEntityAndTitleParity(t *testing.T) {
	inputs := map[string]string{
		"entities": round59EntityFeed,
		"sample":   xmlGuide,
		"empty":    `<tv></tv>`,
		"attrs": `<tv><channel id="c1"><display-name>only</display-name></channel>
<programme start="20260101120000" stop="20260101130000" channel="c1"><title>&lt;tag&gt; &amp; &#x2764;</title></programme></tv>`,
		"nested": `<tv><channel id="c1"><display-name>n</display-name></channel>
<programme start="20260101120000" channel="c1"><title>A<!--c-->B<?pi x?><![CDATA[<C>]]></title><desc>  </desc><desc>D</desc></programme></tv>`,
		"bom-space": "\xef\xbb\xbf \n<tv></tv>",
	}
	for name, feed := range inputs {
		t.Run(name, func(t *testing.T) {
			got, gotErr := decodeXMLTV(strings.NewReader(feed))
			want, wantErr := decodeRound59Reference(strings.NewReader(feed))
			if (gotErr == nil) != (wantErr == nil) {
				t.Fatalf("error mismatch: fast = %v, reference = %v", gotErr, wantErr)
			}
			if gotErr != nil {
				return
			}
			if !reflect.DeepEqual(got.guide.Channels, want.guide.Channels) {
				t.Fatalf("channels = %+v, want %+v", got.guide.Channels, want.guide.Channels)
			}
			if !reflect.DeepEqual(got.guide.ProgramsByChannel, want.guide.ProgramsByChannel) {
				t.Fatalf("programmes = %+v, want %+v", got.guide.ProgramsByChannel, want.guide.ProgramsByChannel)
			}
		})
	}

	// Spot-check the entity expansions rather than trusting the reference copy.
	got, err := decodeXMLTV(strings.NewReader(round59EntityFeed))
	if err != nil {
		t.Fatal(err)
	}
	if want := []Channel{
		{ID: "ch&1", Names: []string{`A & B < C 'D' "E" 'F'`, "Second <name> & more"}},
		{ID: "c2", Names: []string{"Two"}},
	}; !reflect.DeepEqual(got.guide.Channels, want) {
		t.Fatalf("channels = %+v, want %+v", got.guide.Channels, want)
	}
	programs := got.guide.ProgramsByChannel["ch&1"]
	if len(programs) != 1 || programs[0].Title != "Morning & Sports — 中" ||
		programs[0].Desc != "Results < scores & stats" {
		t.Fatalf("programme = %+v", programs)
	}
	open := got.guide.ProgramsByChannel["c2"][0]
	if open.Title != "Open  end" || open.Desc != "D1" || !open.Stop.IsZero() {
		t.Fatalf("open programme = %+v", open)
	}
}

func TestRound59DecodeXMLTVMalformedParity(t *testing.T) {
	inputs := map[string]string{
		"mismatched":        `<tv><channel id="c"></tv>`,
		"truncated":         `<tv><programme start="20260101120000" channel="c"><title>x`,
		"truncated-root":    `<tv>`,
		"empty-input":       ``,
		"text-before-root":  `hello<tv></tv>`,
		"text-after-root":   `<tv></tv>trailing`,
		"second-root":       `<tv></tv><tv></tv>`,
		"wrong-root":        `<html><tv></tv></html>`,
		"unknown-entity":    `<tv><programme start="20260101120000" channel="c"><title>a &nbsp; b</title></programme></tv>`,
		"bare-ampersand":    `<tv><channel id="c"><display-name>A & B</display-name></channel></tv>`,
		"bad-attribute":     `<tv><channel id="c" broken></channel></tv>`,
		"unclosed-inner":    `<tv><channel id="c"><display-name>x</display-name>`,
		"programme-no-name": `<tv><programme start="20260101120000" channel="c"><title>x</title></programme></tv>`,
	}
	for name, feed := range inputs {
		t.Run(name, func(t *testing.T) {
			got, gotErr := decodeXMLTV(strings.NewReader(feed))
			want, wantErr := decodeRound59Reference(strings.NewReader(feed))
			if (gotErr == nil) != (wantErr == nil) {
				t.Fatalf("error mismatch: fast = %v, reference = %v", gotErr, wantErr)
			}
			if gotErr == nil && !reflect.DeepEqual(got.guide.ProgramsByChannel, want.guide.ProgramsByChannel) {
				t.Fatalf("programmes = %+v, want %+v", got.guide.ProgramsByChannel, want.guide.ProgramsByChannel)
			}
		})
	}
}

func round59BenchFeed(programmes int) string {
	var b strings.Builder
	b.WriteString("<tv>")
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&b, `<channel id="c%d"><display-name>Channel %d &amp; HD</display-name></channel>`, i, i)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < programmes; i++ {
		start := base.Add(time.Duration(i) * 30 * time.Minute)
		fmt.Fprintf(&b,
			`<programme start="%s +0000" stop="%s +0000" channel="c%d"><title>Show %d &amp; more</title><desc>Description %d with &lt;tags&gt;</desc></programme>`,
			start.Format("20060102150405"), start.Add(30*time.Minute).Format("20060102150405"), i%8, i, i)
	}
	b.WriteString("</tv>")
	return b.String()
}

func BenchmarkRound59DecodeXMLTV(b *testing.B) {
	feed := round59BenchFeed(4000)
	b.ReportAllocs()
	b.SetBytes(int64(len(feed)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		builder, err := decodeXMLTV(strings.NewReader(feed))
		if err != nil {
			b.Fatal(err)
		}
		if len(builder.guide.ProgramsByChannel) == 0 {
			b.Fatal("no programmes decoded")
		}
	}
}

func BenchmarkRound59DecodeXMLTVReference(b *testing.B) {
	feed := round59BenchFeed(4000)
	b.ReportAllocs()
	b.SetBytes(int64(len(feed)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		builder, err := decodeRound59Reference(strings.NewReader(feed))
		if err != nil {
			b.Fatal(err)
		}
		if len(builder.guide.ProgramsByChannel) == 0 {
			b.Fatal("no programmes decoded")
		}
	}
}

// --- Sorted lookup parity ---------------------------------------------------

func round59ProgrammeIndex(programs []Programme, p *Programme) int {
	if p == nil {
		return -1
	}
	for i := range programs {
		if &programs[i] == p {
			return i
		}
	}
	return -2
}

func TestRound59FindNowNextSortedParityAndBoundaries(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	programs := []Programme{
		{Title: "ended", Start: t0, Stop: t0.Add(time.Hour)},
		{Title: "gap", Start: t0.Add(2 * time.Hour), Stop: t0.Add(3 * time.Hour)},
		{Title: "open", Start: t0.Add(3 * time.Hour)},
	}
	for _, tc := range []struct {
		name string
		now  time.Time
		cur  string
		next string
	}{
		{"before-all", t0.Add(-time.Minute), "", "ended"},
		{"inside-first", t0.Add(30 * time.Minute), "ended", "gap"},
		{"stop-boundary", t0.Add(time.Hour), "", "gap"},
		{"gap", t0.Add(90 * time.Minute), "", "gap"},
		{"start-boundary", t0.Add(2 * time.Hour), "gap", "open"},
		{"open-start-boundary", t0.Add(3 * time.Hour), "open", ""},
		{"after-open-start", t0.Add(4 * time.Hour), "open", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cur, next := FindNowNextSorted(programs, tc.now)
			wantCur, wantNext := FindNowNext(programs, tc.now)
			if !reflect.DeepEqual(cur, wantCur) || !reflect.DeepEqual(next, wantNext) {
				t.Fatalf("sorted = (%+v, %+v), scan = (%+v, %+v)", cur, next, wantCur, wantNext)
			}
			gotCur, gotNext := "", ""
			if cur != nil {
				gotCur = cur.Title
			}
			if next != nil {
				gotNext = next.Title
			}
			if gotCur != tc.cur || gotNext != tc.next {
				t.Fatalf("current/next = %q/%q, want %q/%q", gotCur, gotNext, tc.cur, tc.next)
			}
		})
	}

	overlap := []Programme{
		{Title: "long", Start: t0, Stop: t0.Add(3 * time.Hour)},
		{Title: "later", Start: t0.Add(time.Hour), Stop: t0.Add(2 * time.Hour)},
	}
	if cur, _ := FindNowNextSorted(overlap, t0.Add(90*time.Minute)); cur == nil || cur.Title != "later" {
		t.Fatalf("overlap current = %+v, want later", cur)
	}
	if cur, _ := FindNowNextSorted(overlap, t0.Add(150*time.Minute)); cur == nil || cur.Title != "long" {
		t.Fatalf("overlap after later ended = %+v, want long", cur)
	}

	// The newest started group may hold only ended programmes; an older
	// still-running programme is then current.
	olderActive := []Programme{
		{Title: "long", Start: t0, Stop: t0.Add(4 * time.Hour)},
		{Title: "short1", Start: t0.Add(time.Hour), Stop: t0.Add(90 * time.Minute)},
		{Title: "short2", Start: t0.Add(2 * time.Hour), Stop: t0.Add(150 * time.Minute)},
	}
	if cur, _ := FindNowNextSorted(olderActive, t0.Add(3*time.Hour)); cur == nil || cur.Title != "long" {
		t.Fatalf("older active current = %+v, want long", cur)
	}

	// An open programme outside the newest start group has already ended.
	openNotNewest := []Programme{
		{Title: "open", Start: t0},
		{Title: "ended", Start: t0.Add(time.Hour), Stop: t0.Add(90 * time.Minute)},
	}
	if cur, _ := FindNowNextSorted(openNotNewest, t0.Add(2*time.Hour)); cur != nil {
		t.Fatalf("older open programme = %+v, want nil", cur)
	}

	// Equal starts: the first programme in feed order wins, open or not.
	ties := []Programme{
		{Title: "stopped", Start: t0, Stop: t0.Add(time.Hour)},
		{Title: "open", Start: t0},
	}
	if cur, _ := FindNowNextSorted(ties, t0.Add(30*time.Minute)); cur == nil || cur.Title != "stopped" {
		t.Fatalf("tie current = %+v, want stopped", cur)
	}
	ties = []Programme{
		{Title: "open", Start: t0},
		{Title: "stopped", Start: t0, Stop: t0.Add(time.Hour)},
	}
	if cur, _ := FindNowNextSorted(ties, t0.Add(30*time.Minute)); cur == nil || cur.Title != "open" {
		t.Fatalf("tie current = %+v, want open", cur)
	}

	zeroStart := []Programme{{Title: "zero", Start: time.Time{}}, {Title: "real", Start: t0, Stop: t0.Add(time.Hour)}}
	if cur, _ := FindNowNextSorted(zeroStart, t0.Add(30*time.Minute)); cur == nil || cur.Title != "real" {
		t.Fatalf("zero-start current = %+v, want real", cur)
	}
	if cur, next := FindNowNextSorted(nil, t0); cur != nil || next != nil {
		t.Fatalf("empty guide = (%+v, %+v)", cur, next)
	}
}

func TestRound59SortedQueryRandomParity(t *testing.T) {
	rng := rand.New(rand.NewSource(59))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for trial := 0; trial < 300; trial++ {
		programs := make([]Programme, rng.Intn(40))
		for i := range programs {
			programs[i].Title = fmt.Sprintf("p%d", i)
			start := base.Add(time.Duration(rng.Intn(12)*30) * time.Minute)
			programs[i].Start = start
			switch rng.Intn(4) {
			case 0:
				// open-ended
			case 1:
				programs[i].Stop = start.Add(time.Duration(rng.Intn(3)) * 30 * time.Minute)
			default:
				programs[i].Stop = start.Add(time.Duration(1+rng.Intn(3)) * 30 * time.Minute)
			}
			if rng.Intn(16) == 0 {
				programs[i].Start = time.Time{}
				programs[i].Stop = time.Time{}
			}
		}
		sortProgrammes(programs)

		for k := 0; k < 5; k++ {
			now := base.Add(time.Duration(rng.Intn(13*60)) * time.Minute)
			wantCur, wantNext := FindNowNext(programs, now)
			gotCur, gotNext := FindNowNextSorted(programs, now)
			if round59ProgrammeIndex(programs, gotCur) != round59ProgrammeIndex(programs, wantCur) ||
				round59ProgrammeIndex(programs, gotNext) != round59ProgrammeIndex(programs, wantNext) {
				t.Fatalf("trial %d now %v: sorted = (%d, %d), scan = (%d, %d); programmes %+v",
					trial, now, round59ProgrammeIndex(programs, gotCur), round59ProgrammeIndex(programs, gotNext),
					round59ProgrammeIndex(programs, wantCur), round59ProgrammeIndex(programs, wantNext), programs)
			}
		}
		for idx := -1; idx <= len(programs); idx++ {
			if got, want := EffectiveStopSorted(programs, idx), EffectiveStop(programs, idx); !got.Equal(want) {
				t.Fatalf("trial %d idx %d: EffectiveStopSorted = %v, EffectiveStop = %v; programmes %+v",
					trial, idx, got, want, programs)
			}
		}
	}
}

func BenchmarkRound59FindNowNextSorted(b *testing.B) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	programs := make([]Programme, 200_000)
	for i := range programs {
		programs[i].Start = base.Add(time.Duration(i) * time.Minute)
		if i%3 != 0 {
			programs[i].Stop = programs[i].Start.Add(time.Minute)
		}
	}
	now := base.Add(100_000 * time.Minute)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if cur, _ := FindNowNextSorted(programs, now); cur == nil {
			b.Fatal("no current programme")
		}
	}
}

func BenchmarkRound59FindNowNextScan(b *testing.B) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	programs := make([]Programme, 200_000)
	for i := range programs {
		programs[i].Start = base.Add(time.Duration(i) * time.Minute)
		if i%3 != 0 {
			programs[i].Stop = programs[i].Start.Add(time.Minute)
		}
	}
	now := base.Add(100_000 * time.Minute)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if cur, _ := FindNowNext(programs, now); cur == nil {
			b.Fatal("no current programme")
		}
	}
}
