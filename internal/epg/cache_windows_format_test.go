package epg

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGuideWithWindowsLineEndingsAndUTF8BOM(t *testing.T) {
	xml := "\ufeff<?xml version=\"1.0\" encoding=\"UTF-8\"?>\r\n<tv>\r\n" +
		`<programme channel="one" start="20260102120000 +0800" stop="20260102130000 +0800"><title>午间</title></programme>` + "\r\n</tv>\r\n"
	guide, err := ParseXMLTV(strings.NewReader(xml))
	if err != nil || len(guide.ProgramsByChannel["one"]) != 1 || guide.ProgramsByChannel["one"][0].Title != "午间" {
		t.Fatalf("XMLTV = %+v, %v", guide, err)
	}
	body := "\ufeff{\r\n" + `"date":"2026-01-02","epg_data":[{"start":"12:00","end":"13:00","title":"午间"}]` + "\r\n}"
	loc, err := time.LoadLocation("Australia/Lord_Howe")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := parseDIYP([]byte(body), "", loc)
	if err != nil || len(rows) != 1 || rows[0].Title != "午间" || rows[0].Start.Location() != loc {
		t.Fatalf("DIYP = %+v, %v", rows, err)
	}
}

func TestFailedGuidePublishRestoresExactHopFile(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	key := cachePrefix + strings.Repeat("1", 64) + cacheSuffix
	dst := filepath.Join(dir, key)
	if err := os.WriteFile(dst, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	old := strings.Repeat("X", (1<<20)+1)
	if err := os.WriteFile(dst+hopsSuffix, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	// Fail after the hop replacement, during publication of the staged guide.
	m.maxDiskBytes = 0
	m.publishCacheFilesLocked(key, filepath.Join(dir, "missing"), "", map[string]string{"https://guide.test/hop": "http://proxy.test:8080"}, false)
	if data, err := os.ReadFile(dst + hopsSuffix); err != nil || string(data) != old {
		t.Fatalf("old policy lost: size %d, %v", len(data), err)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "old" {
		t.Fatalf("old guide = %q, %v", data, err)
	}
	if _, err := os.Stat(dst + hopsBackupSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rollback marker: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var leftovers []string
	for _, entry := range entries {
		// The advisory cache-directory lock file is coordination state, not a
		// staging leftover, and persists across publications by design.
		if entry.Name() == cacheDirLockName {
			continue
		}
		leftovers = append(leftovers, entry.Name())
	}
	if len(leftovers) != 2 {
		t.Fatalf("staging leftovers: %v", leftovers)
	}
}

func TestGuideURLSidecarReplacedWithoutChangingLinkedFile(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	key := cachePrefix + strings.Repeat("2", 64) + cacheSuffix
	dst := filepath.Join(dir, key)
	original := filepath.Join(dir, "other")
	if err := os.WriteFile(original, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(original, dst+urlSuffix); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	staged := filepath.Join(dir, "stage")
	if err := os.WriteFile(staged, []byte("new guide"), 0600); err != nil {
		t.Fatal(err)
	}
	m.publishCacheFilesLocked(key, staged, "https://example.test/guide.xml", nil, false)
	if data, err := os.ReadFile(original); err != nil || string(data) != "original" {
		t.Fatalf("linked source changed: %s, %v", data, err)
	}
	if data, err := os.ReadFile(dst + urlSuffix); err != nil || string(data) != "https://example.test/guide.xml" {
		t.Fatalf("sidecar = %s, %v", data, err)
	}
}

func TestGuidePruningCountsCompoundSidecars(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	m.maxDiskBytes = 30
	m.maxDiskAge = 0
	keys := []string{cachePrefix + strings.Repeat("3", 64) + cacheSuffix, cachePrefix + strings.Repeat("4", 64) + cacheSuffix}
	for _, key := range keys {
		if err := os.WriteFile(filepath.Join(dir, key), []byte("small"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	side := filepath.Join(dir, keys[0]+".redirect.meta")
	if err := os.WriteFile(side, make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	m.pruneDiskCacheLocked(keys[1])
	for _, name := range []string{side, filepath.Join(dir, keys[0])} {
		if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("old entry %q remained: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, keys[1])); err != nil {
		t.Fatal(err)
	}
}

func TestGuideKeepsPriorEntryWhenURLPublicationFails(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, time.Hour)
	key := cachePrefix + strings.Repeat("5", 64) + cacheSuffix
	dst := filepath.Join(dir, key)
	if err := os.WriteFile(dst, []byte("old guide"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dst+urlSuffix, 0700); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(dir, "stage")
	if err := os.WriteFile(staged, []byte("new guide"), 0600); err != nil {
		t.Fatal(err)
	}
	m.publishCacheFilesLocked(key, staged, "https://example.test/guide.xml", nil, false)
	if got, err := os.ReadFile(dst); err != nil || string(got) != "old guide" {
		t.Fatalf("previous guide = %q, %v", got, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if isCacheTempFile(entry) {
			t.Fatalf("leftover sidecar staging file %q", entry.Name())
		}
	}
}
