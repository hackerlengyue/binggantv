package store

import (
	"path/filepath"
	"testing"

	"binggantv/internal/model"
)

func TestBookmarkDefaultPortsInExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bookmarks.sqlite")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.db.Exec(`INSERT INTO browser_bookmarks (record_id, title, url, position, modified_at) VALUES
		('older', 'Old', 'https://example.test/a', 1000, 1),
		('https', 'New', 'https://example.test:443/a', 2000, 2),
		('http', 'HTTP', 'http://example.test:80/a', 3000, 1)`)
	closeErr := st.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("seed legacy bookmarks: %v, %v", err, closeErr)
	}
	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	list, err := st.ListBrowserBookmarks()
	if err != nil || len(list) != 2 || list[0].RecordID != "https" ||
		list[0].URL != "https://example.test/a" || list[1].URL != "http://example.test/a" {
		t.Fatalf("normalized bookmarks = %+v, %v", list, err)
	}
	if ok, err := st.IsBookmarkedURL("https://example.test:443/a"); err != nil || !ok {
		t.Fatalf("explicit port lookup = %v, %v", ok, err)
	}
	updated, err := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://example.test:443/a", Title: "Updated"})
	if err != nil || updated.RecordID != "https" || updated.URL != list[0].URL {
		t.Fatalf("upsert same bookmark = %+v, %v", updated, err)
	}
	if err := st.RemoveBrowserBookmarkByURL("https://example.test/a"); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.IsBookmarkedURL("https://example.test:443/a"); err != nil || ok {
		t.Fatalf("removed bookmark lookup = %v, %v", ok, err)
	}
	all, err := listBrowserBookmarksQuery(st.db)
	if err != nil || !findBookmark(t, all, "older").IsRemoved {
		t.Fatalf("legacy duplicate was not tombstoned: %+v, %v", all, err)
	}
}
