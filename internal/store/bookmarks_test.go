package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
)

func openBookmarkTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func findBookmark(t *testing.T, list []model.BrowserBookmark, id string) model.BrowserBookmark {
	t.Helper()
	for _, b := range list {
		if b.RecordID == id {
			return b
		}
	}
	t.Fatalf("bookmark %s not found in %+v", id, list)
	return model.BrowserBookmark{}
}

func TestValidateBookmarkURL(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "https://example.com/a", want: "https://example.com/a"},
		{in: "  http://example.com  ", want: "http://example.com"},
		{in: "HTTPS://Example.COM/Path", want: "https://example.com/Path"},
		{in: "https://user:pw@example.com/x", want: "https://user:pw@example.com/x"},
		{in: "https://exa\nmple.com/x", want: "https://example.com/x"},
		{in: "\x00https://example.com/y", want: "https://example.com/y"},
		{in: "https://example.com/live.m3u8?token=abc", want: "https://example.com/live.m3u8?token=abc"},
		{in: "javascript:alert(1)", wantErr: true},
		{in: "JavaScript:alert(1)", wantErr: true},
		{in: "data:text/html,<b>x</b>", wantErr: true},
		{in: "file:///etc/passwd", wantErr: true},
		{in: "ftp://example.com/x", wantErr: true},
		{in: "https://", wantErr: true},
		{in: "https:///path", wantErr: true},
		{in: "example.com", wantErr: true},
		{in: "https://example.com\\@evil.com", wantErr: true},
		{in: "", wantErr: true},
		{in: "   ", wantErr: true},
	}
	for _, tc := range cases {
		got, err := model.ValidateBookmarkURL(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ValidateBookmarkURL(%q) = %q, want error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ValidateBookmarkURL(%q): unexpected error %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ValidateBookmarkURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBrowserBookmarkUpsertAndList(t *testing.T) {
	st := openBookmarkTestStore(t)

	first, err := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://www.bilibili.com/video/BV1"})
	if err != nil {
		t.Fatalf("Upsert first: %v", err)
	}
	if first.RecordID == "" {
		t.Fatal("Upsert should generate a record ID")
	}
	if first.Title != "www.bilibili.com" {
		t.Fatalf("default title = %q, want host", first.Title)
	}
	if first.Position != 1000 {
		t.Fatalf("first position = %v, want 1000", first.Position)
	}
	if first.IsRemoved {
		t.Fatal("saved bookmark must not be removed")
	}
	if first.ModifiedAt.IsZero() || first.ModifiedAt.Nanosecond() != 0 {
		t.Fatalf("modifiedAt not persisted at second precision: %v", first.ModifiedAt)
	}

	iconTime := time.Unix(1700000000, 0)
	second, err := st.UpsertBrowserBookmark(model.BrowserBookmark{
		URL:            "https://v.qq.com/x",
		Title:          "腾讯视频",
		Position:       500,
		IconURL:        "https://icons.example.com/t.png",
		IconModifiedAt: iconTime,
	})
	if err != nil {
		t.Fatalf("Upsert second: %v", err)
	}
	if second.Position != 500 || second.Title != "腾讯视频" {
		t.Fatalf("unexpected second bookmark: %+v", second)
	}
	if second.IconURL != "https://icons.example.com/t.png" || !second.IconModifiedAt.Equal(iconTime) {
		t.Fatalf("icon fields not persisted: %+v", second)
	}

	list, err := st.ListBrowserBookmarks()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 || list[0].RecordID != second.RecordID || list[1].RecordID != first.RecordID {
		t.Fatalf("unexpected order: %+v", list)
	}

	// Updating without a position keeps the stored position and record ID.
	updated, err := st.UpsertBrowserBookmark(model.BrowserBookmark{RecordID: first.RecordID, URL: first.URL, Title: "B站视频"})
	if err != nil {
		t.Fatalf("Upsert update: %v", err)
	}
	if updated.RecordID != first.RecordID || updated.Title != "B站视频" {
		t.Fatalf("update changed identity: %+v", updated)
	}
	if updated.Position != 1000 {
		t.Fatalf("update moved bookmark: position %v, want 1000", updated.Position)
	}
	if again, _ := st.ListBrowserBookmarks(); len(again) != 2 {
		t.Fatalf("update duplicated row, list = %+v", again)
	}

	// Non-http icon URLs are dropped rather than stored.
	iconless, err := st.UpsertBrowserBookmark(model.BrowserBookmark{
		RecordID: second.RecordID,
		URL:      second.URL,
		Title:    "腾讯视频",
		IconURL:  "javascript:alert(1)",
	})
	if err != nil {
		t.Fatalf("Upsert icon sanitize: %v", err)
	}
	if iconless.IconURL != "" {
		t.Fatalf("dangerous icon URL stored: %q", iconless.IconURL)
	}

	// URL validation.
	if _, err := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: "javascript:alert(1)"}); err == nil {
		t.Fatal("javascript: URL should be rejected")
	}
	if _, err := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: "not a url"}); err == nil {
		t.Fatal("relative URL should be rejected")
	}

	// Host case never matters for membership checks.
	if ok, err := st.IsBookmarkedURL("HTTPS://WWW.BILIBILI.COM/video/BV1"); err != nil || !ok {
		t.Fatalf("IsBookmarkedURL case-insensitive = %v, err %v", ok, err)
	}
	if ok, err := st.IsBookmarkedURL("https://www.bilibili.com/video/OTHER"); err != nil || ok {
		t.Fatalf("IsBookmarkedURL for unknown page = %v, err %v", ok, err)
	}
	if _, err := st.IsBookmarkedURL("nope"); err == nil {
		t.Fatal("IsBookmarkedURL should reject invalid URLs")
	}
}

func TestBrowserBookmarkDeduplication(t *testing.T) {
	st := openBookmarkTestStore(t)

	first, err := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://example.com/watch?v=1", Title: "一"})
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	// Same page with a different supplied ID updates the stored record instead of adding one.
	dup, err := st.UpsertBrowserBookmark(model.BrowserBookmark{RecordID: "bmk-manual", URL: "https://example.com/watch?v=1", Title: "二"})
	if err != nil {
		t.Fatalf("Upsert duplicate: %v", err)
	}
	if dup.RecordID != first.RecordID {
		t.Fatalf("duplicate kept a new ID %q, want %q", dup.RecordID, first.RecordID)
	}
	list, _ := st.ListBrowserBookmarks()
	if len(list) != 1 || list[0].Title != "二" {
		t.Fatalf("duplicate handling wrong: %+v", list)
	}

	// Changing an existing record's URL updates that record in place.
	moved, err := st.UpsertBrowserBookmark(model.BrowserBookmark{RecordID: first.RecordID, URL: "https://example.com/watch?v=2"})
	if err != nil {
		t.Fatalf("Upsert moved: %v", err)
	}
	if moved.RecordID != first.RecordID {
		t.Fatalf("URL change created a new record: %+v", moved)
	}
	if ok, _ := st.IsBookmarkedURL("https://example.com/watch?v=1"); ok {
		t.Fatal("old URL should no longer be bookmarked")
	}
	if ok, _ := st.IsBookmarkedURL("https://example.com/watch?v=2"); !ok {
		t.Fatal("new URL should be bookmarked")
	}

	// Saving a second record onto an already-bookmarked URL removes the stale row.
	other, err := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://example.com/other"})
	if err != nil {
		t.Fatalf("Upsert other: %v", err)
	}
	merged, err := st.UpsertBrowserBookmark(model.BrowserBookmark{RecordID: other.RecordID, URL: "https://example.com/watch?v=2"})
	if err != nil {
		t.Fatalf("Upsert merge: %v", err)
	}
	if merged.RecordID != first.RecordID {
		t.Fatalf("merge returned %q, want %q", merged.RecordID, first.RecordID)
	}
	if ok, _ := st.IsBookmarkedURL("https://example.com/other"); ok {
		t.Fatal("stale duplicate row should be soft-deleted")
	}
	if list, _ := st.ListBrowserBookmarks(); len(list) != 1 {
		t.Fatalf("merge left %d active rows", len(list))
	}
}

func TestBrowserBookmarkRemoveAndReorder(t *testing.T) {
	st := openBookmarkTestStore(t)

	var added []model.BrowserBookmark
	for _, u := range []string{"https://a.example.com/1", "https://b.example.com/2", "https://c.example.com/3"} {
		b, err := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: u})
		if err != nil {
			t.Fatalf("Upsert %s: %v", u, err)
		}
		added = append(added, b)
	}
	if added[0].Position != 1000 || added[1].Position != 2000 || added[2].Position != 3000 {
		t.Fatalf("auto positions = %v, want 1000/2000/3000", []float64{added[0].Position, added[1].Position, added[2].Position})
	}

	if err := st.RemoveBrowserBookmark(added[1].RecordID); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if ok, _ := st.IsBookmarkedURL(added[1].URL); ok {
		t.Fatal("removed bookmark still reported as bookmarked")
	}
	if list, _ := st.ListBrowserBookmarks(); len(list) != 2 {
		t.Fatalf("after remove list = %+v", list)
	}
	if err := st.RemoveBrowserBookmark(added[1].RecordID); err == nil {
		t.Fatal("removing an already removed bookmark should fail")
	}
	if err := st.RemoveBrowserBookmark("   "); err == nil {
		t.Fatal("blank record ID should fail")
	}

	// Re-adding a removed record revives it with its stored position.
	revived, err := st.UpsertBrowserBookmark(model.BrowserBookmark{RecordID: added[1].RecordID, URL: added[1].URL, Title: "复活"})
	if err != nil {
		t.Fatalf("Upsert revive: %v", err)
	}
	if revived.RecordID != added[1].RecordID || revived.Position != 2000 || revived.Title != "复活" {
		t.Fatalf("revive wrong: %+v", revived)
	}

	// Reorder assigns 1000-based positions in the requested order and skips blanks/dupes.
	if err := st.ReorderBrowserBookmarks([]string{added[2].RecordID, "", added[2].RecordID, added[0].RecordID, added[1].RecordID}); err != nil {
		t.Fatalf("Reorder: %v", err)
	}
	list, err := st.ListBrowserBookmarks()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 3 || list[0].RecordID != added[2].RecordID || list[1].RecordID != added[0].RecordID || list[2].RecordID != added[1].RecordID {
		t.Fatalf("unexpected order after reorder: %+v", list)
	}
	if list[0].Position != 1000 || list[1].Position != 2000 {
		t.Fatalf("reorder positions = %v, %v, want 1000, 2000", list[0].Position, list[1].Position)
	}

	// Remove by URL.
	if err := st.RemoveBrowserBookmarkByURL("HTTPS://A.EXAMPLE.COM/1"); err != nil {
		t.Fatalf("RemoveByURL: %v", err)
	}
	if ok, _ := st.IsBookmarkedURL("https://a.example.com/1"); ok {
		t.Fatal("RemoveByURL did not remove the bookmark")
	}
	if err := st.RemoveBrowserBookmarkByURL("javascript:alert(1)"); err == nil {
		t.Fatal("RemoveByURL should validate its input")
	}
}

func TestBrowserBookmarkLimit(t *testing.T) {
	st := openBookmarkTestStore(t)

	for i := 0; i < MaxBrowserBookmarks; i++ {
		if _, err := st.UpsertBrowserBookmark(model.BrowserBookmark{
			URL:   fmt.Sprintf("https://limit.example.com/page/%d", i),
			Title: fmt.Sprintf("页面 %d", i),
		}); err != nil {
			t.Fatalf("Upsert %d: %v", i, err)
		}
	}
	if list, _ := st.ListBrowserBookmarks(); len(list) != MaxBrowserBookmarks {
		t.Fatalf("expected %d bookmarks, got %d", MaxBrowserBookmarks, len(list))
	}

	_, err := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://limit.example.com/overflow"})
	if !errors.Is(err, ErrBookmarkLimitReached) {
		t.Fatalf("overflow error = %v, want ErrBookmarkLimitReached", err)
	}
	// Re-saving an existing bookmark at the limit still works.
	list, _ := st.ListBrowserBookmarks()
	if _, err := st.UpsertBrowserBookmark(model.BrowserBookmark{RecordID: list[0].RecordID, URL: list[0].URL, Title: "改名"}); err != nil {
		t.Fatalf("update at limit failed: %v", err)
	}
	// Removing a bookmark frees a slot.
	if err := st.RemoveBrowserBookmark(list[0].RecordID); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://limit.example.com/overflow"}); err != nil {
		t.Fatalf("add after freeing a slot: %v", err)
	}

	// Reviving a tombstone is an addition too: with the limit full it is refused.
	if err := st.RemoveBrowserBookmark(list[1].RecordID); err != nil {
		t.Fatalf("Remove second: %v", err)
	}
	if _, err := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://limit.example.com/second-overflow"}); err != nil {
		t.Fatalf("add after second free: %v", err)
	}
	_, err = st.UpsertBrowserBookmark(model.BrowserBookmark{RecordID: list[1].RecordID, URL: list[1].URL})
	if !errors.Is(err, ErrBookmarkLimitReached) {
		t.Fatalf("revive at limit error = %v, want ErrBookmarkLimitReached", err)
	}
	if ok, _ := st.IsBookmarkedURL(list[1].URL); ok {
		t.Fatal("refused revive must leave the tombstone removed")
	}
}

func TestBrowserBookmarksBackupRoundtrip(t *testing.T) {
	src := openBookmarkTestStore(t)

	iconTime := time.Unix(1700000000, 0)
	first, err := src.UpsertBrowserBookmark(model.BrowserBookmark{
		URL:            "https://www.bilibili.com/video/BV1",
		Title:          "B站视频",
		Position:       1000,
		IconURL:        "https://icons.example.com/b.png",
		IconModifiedAt: iconTime,
	})
	if err != nil {
		t.Fatalf("Upsert first: %v", err)
	}
	second, err := src.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://v.qq.com/x", Title: "腾讯", Position: 2000})
	if err != nil {
		t.Fatalf("Upsert second: %v", err)
	}
	removed, err := src.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://www.youku.com/x", Title: "优酷", Position: 3000})
	if err != nil {
		t.Fatalf("Upsert removed: %v", err)
	}
	if err := src.RemoveBrowserBookmark(removed.RecordID); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	var exported BackupPayload
	if err := json.Unmarshal(raw, &exported); err != nil {
		t.Fatalf("decode exported backup: %v", err)
	}
	if len(exported.BrowserBookmarks) != 3 {
		t.Fatalf("exported %d bookmarks, want 3 (including tombstone)", len(exported.BrowserBookmarks))
	}

	dst := openBookmarkTestStore(t)
	summary, err := dst.ImportBackup(raw, BackupRestoreReplace)
	if err != nil {
		t.Fatalf("ImportBackup replace: %v", err)
	}
	if summary.BrowserBookmarks != 3 {
		t.Fatalf("summary bookmarks = %d, want 3", summary.BrowserBookmarks)
	}
	list, err := dst.ListBrowserBookmarks()
	if err != nil {
		t.Fatalf("List after import: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("active bookmarks after import = %d, want 2: %+v", len(list), list)
	}
	gotFirst := findBookmark(t, list, first.RecordID)
	if gotFirst.Title != "B站视频" || gotFirst.URL != first.URL || gotFirst.Position != 1000 {
		t.Fatalf("first bookmark not restored: %+v", gotFirst)
	}
	if gotFirst.IconURL != "https://icons.example.com/b.png" || !gotFirst.IconModifiedAt.Equal(iconTime) {
		t.Fatalf("icon not restored: %+v", gotFirst)
	}
	if gotFirst.ModifiedAt.Unix() != first.ModifiedAt.Unix() {
		t.Fatalf("modifiedAt not restored: got %v want %v", gotFirst.ModifiedAt, first.ModifiedAt)
	}
	gotSecond := findBookmark(t, list, second.RecordID)
	if gotSecond.Title != "腾讯" || gotSecond.Position != 2000 {
		t.Fatalf("second bookmark not restored: %+v", gotSecond)
	}
	if ok, _ := dst.IsBookmarkedURL(removed.URL); ok {
		t.Fatal("tombstone should stay removed after restore")
	}

	// The tombstone itself survives a second export.
	raw2, err := dst.ExportBackup()
	if err != nil {
		t.Fatalf("Export after import: %v", err)
	}
	var exported2 BackupPayload
	if err := json.Unmarshal(raw2, &exported2); err != nil {
		t.Fatalf("decode second export: %v", err)
	}
	foundTombstone := false
	for _, b := range exported2.BrowserBookmarks {
		if b.RecordID == removed.RecordID && b.IsRemoved {
			foundTombstone = true
		}
	}
	if !foundTombstone {
		t.Fatalf("tombstone missing from re-export: %+v", exported2.BrowserBookmarks)
	}

	// Merge mode keeps local bookmarks and upserts the backup's.
	dst2 := openBookmarkTestStore(t)
	local, err := dst2.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://local.example.com/", Title: "本地"})
	if err != nil {
		t.Fatalf("Upsert local: %v", err)
	}
	mergeSummary, err := dst2.ImportBackup(raw, BackupRestoreMerge)
	if err != nil {
		t.Fatalf("ImportBackup merge: %v", err)
	}
	if mergeSummary.BrowserBookmarks != 3 {
		t.Fatalf("merge summary = %d, want 3", mergeSummary.BrowserBookmarks)
	}
	merged, _ := dst2.ListBrowserBookmarks()
	if len(merged) != 3 {
		t.Fatalf("merge active count = %d, want 3: %+v", len(merged), merged)
	}
	if ok, _ := dst2.IsBookmarkedURL(local.URL); !ok {
		t.Fatal("merge dropped the local bookmark")
	}
}

func TestBrowserBookmarksBackupBackwardCompatibility(t *testing.T) {
	st := openBookmarkTestStore(t)

	// A v1 backup written before browser_bookmarks existed has no such section.
	oldPayload := `{
		"version": 1,
		"exportedAt": "2026-01-01T00:00:00Z",
		"settings": {},
		"configs": [],
		"favorites": [],
		"userProxies": []
	}`
	summary, err := st.ImportBackup([]byte(oldPayload), BackupRestoreReplace)
	if err != nil {
		t.Fatalf("ImportBackup old payload: %v", err)
	}
	if summary.BrowserBookmarks != 0 {
		t.Fatalf("old payload bookmarks = %d, want 0", summary.BrowserBookmarks)
	}
	if list, _ := st.ListBrowserBookmarks(); len(list) != 0 {
		t.Fatalf("old payload left bookmarks: %+v", list)
	}

	// The new section is accepted with minimal fields, deduplicated by record ID, and gets
	// a default title when blank.
	newPayload := `{
		"version": 1,
		"exportedAt": "2026-01-01T00:00:00Z",
		"settings": {},
		"configs": [],
		"favorites": [],
		"userProxies": [],
		"browserBookmarks": [
			{"recordId": "bmk-1", "url": "https://www.bilibili.com/video/BV1"},
			{"recordId": "bmk-2", "title": "腾讯", "url": "https://v.qq.com/x", "position": 2000},
			{"recordId": "bmk-2", "title": "腾讯视频", "url": "https://v.qq.com/x", "position": 2500}
		]
	}`
	summary, err = st.ImportBackup([]byte(newPayload), BackupRestoreReplace)
	if err != nil {
		t.Fatalf("ImportBackup new payload: %v", err)
	}
	if summary.BrowserBookmarks != 2 {
		t.Fatalf("dedup summary = %d, want 2", summary.BrowserBookmarks)
	}
	list, _ := st.ListBrowserBookmarks()
	if len(list) != 2 {
		t.Fatalf("restored bookmarks = %d, want 2: %+v", len(list), list)
	}
	minimal := findBookmark(t, list, "bmk-1")
	if minimal.Title != "www.bilibili.com" {
		t.Fatalf("default title = %q", minimal.Title)
	}
	if minimal.ModifiedAt.IsZero() {
		t.Fatal("import should fill a missing modifiedAt")
	}
	dup := findBookmark(t, list, "bmk-2")
	if dup.Title != "腾讯视频" || dup.Position != 2500 {
		t.Fatalf("later duplicate should win: %+v", dup)
	}

	// Invalid bookmark URLs reject the whole backup.
	badPayload := `{
		"version": 1,
		"exportedAt": "2026-01-01T00:00:00Z",
		"settings": {},
		"configs": [],
		"favorites": [],
		"userProxies": [],
		"browserBookmarks": [{"recordId": "x", "title": "bad", "url": "javascript:alert(1)"}]
	}`
	if _, err := st.ImportBackup([]byte(badPayload), BackupRestoreReplace); err == nil {
		t.Fatal("invalid bookmark URL should reject the backup")
	} else if !strings.Contains(err.Error(), "browserBookmarks") {
		t.Fatalf("error should name the section, got: %v", err)
	}

	// Unknown top-level keys are still rejected.
	typoPayload := `{
		"version": 1,
		"exportedAt": "2026-01-01T00:00:00Z",
		"settings": {},
		"configs": [],
		"favorites": [],
		"userProxies": [],
		"browserBookmark": []
	}`
	if _, err := st.ImportBackup([]byte(typoPayload), BackupRestoreReplace); err == nil {
		t.Fatal("unknown section should be rejected")
	}
}

// TestNormalizeBookmarkIconURL covers the Wave-6 icon URL audit: icons must obey the same
// port and canonical-round-trip rules as bookmark URLs, because a stored icon must always be
// loadable again, and userinfo in an icon URL is never legitimate.
func TestNormalizeBookmarkIconURL(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{in: "https://icons.example.com/fav.ico", want: "https://icons.example.com/fav.ico"},
		{in: "  HTTPS://Icons.Example.COM/Fav.ico  ", want: "https://icons.example.com/Fav.ico"},
		{in: "https://icons.example.com:8443/fav.ico", want: "https://icons.example.com:8443/fav.ico"},
		{in: "http://[FE80::1%25En0]/fav.ico", want: "http://[fe80::1%25En0]/fav.ico"},
		{in: "javascript:alert(1)"},
		{in: "data:image/png;base64,AAAA"},
		{in: "file:///tmp/fav.ico"},
		{in: `https://icons.example.com\@evil.example/fav.ico`},
		{in: "https://icons.example.com:/fav.ico"},
		{in: "https://icons.example.com:0/fav.ico"},
		{in: "https://icons.example.com:99999/fav.ico"},
		{in: "https://icons.example.com:70000/fav.ico"},
		{in: "http://[fe80::1%Ä]/fav.ico"},
		{in: "https://user:pw@icons.example.com/fav.ico"},
		{in: ""},
		{in: "   "},
	}
	for _, tc := range cases {
		if got := normalizeBookmarkIconURL(tc.in); got != tc.want {
			t.Errorf("normalizeBookmarkIconURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestBrowserBookmarkUpsertDropsUnroutableIconURL checks the icon normalizer at the write
// path: an icon with an out-of-range or empty port must not be persisted.
func TestBrowserBookmarkUpsertDropsUnroutableIconURL(t *testing.T) {
	st := openBookmarkTestStore(t)

	for i, icon := range []string{
		"https://icons.example.com:99999/fav.ico",
		"https://icons.example.com:/fav.ico",
		"http://[fe80::1%Ä]/fav.ico",
	} {
		b, err := st.UpsertBrowserBookmark(model.BrowserBookmark{
			URL:     fmt.Sprintf("https://page.example.com/%d", i),
			IconURL: icon,
		})
		if err != nil {
			t.Fatalf("Upsert with icon %q: %v", icon, err)
		}
		if b.IconURL != "" {
			t.Errorf("invalid icon %q stored as %q", icon, b.IconURL)
		}
	}
}

func TestLegacyBookmarkIconsNormalizedOnReadExportAndImport(t *testing.T) {
	st := openBookmarkTestStore(t)
	for i, tc := range []struct {
		icon, want string
	}{
		{"https://example.test:65536/icon.png", ""},
		{"https://[fe80::1%25eth0%2Fbad]/icon.png", ""},
		{"https://example.test:443/icon.png", "https://example.test/icon.png"},
	} {
		id := fmt.Sprint(i)
		b, err := st.UpsertBrowserBookmark(model.BrowserBookmark{
			RecordID: id, URL: "https://example.test/" + id,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec("UPDATE browser_bookmarks SET icon_url = ? WHERE record_id = ?", tc.icon, b.RecordID); err != nil {
			t.Fatal(err)
		}
		active, err := st.ListBrowserBookmarks()
		if err != nil {
			t.Fatal(err)
		}
		if got := findBookmark(t, active, b.RecordID).IconURL; got != tc.want {
			t.Errorf("listed icon %q = %q, want %q", tc.icon, got, tc.want)
		}
		data, err := st.ExportBackup()
		if err != nil {
			t.Fatal(err)
		}
		var payload BackupPayload
		if err := json.Unmarshal(data, &payload); err != nil {
			t.Fatal(err)
		}
		if got := findBookmark(t, payload.BrowserBookmarks, b.RecordID).IconURL; got != tc.want {
			t.Errorf("exported icon %q = %q, want %q", tc.icon, got, tc.want)
		}
		b.IconURL = tc.icon
		payload.BrowserBookmarks = []model.BrowserBookmark{b}
		restored := openBookmarkTestStore(t)
		if _, err := restored.ImportBackup(secMarshal(t, payload), BackupRestoreReplace); err != nil {
			t.Fatal(err)
		}
		var icon string
		if err := restored.db.QueryRow("SELECT icon_url FROM browser_bookmarks WHERE record_id = ?", b.RecordID).Scan(&icon); err != nil || icon != tc.want {
			t.Errorf("imported icon %q = %q, %v, want %q", tc.icon, icon, err, tc.want)
		}
	}
}
