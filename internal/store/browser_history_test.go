package store

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSanitizeBrowserHistoryURLAndDisplayRedaction(t *testing.T) {
	// Reject non-http(s), blank, backslash, and malformed URLs.
	rejected := []string{
		"",
		"about:blank",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"data:text/html,hi",
		"blob:https://example.com/1234",
		"https://a.com\\@b.com/watch",
		"https://example.com:99999/watch",
		"https://example.com/" + strings.Repeat("a", maxBrowserHistoryURLLen),
	}
	for _, raw := range rejected {
		if got, err := SanitizeBrowserHistoryURL(raw); err == nil {
			t.Errorf("SanitizeBrowserHistoryURL(%q) = %q, want error", raw, got)
		}
	}

	// Strip Basic Auth, fragments, default ports, and secret query keys (including ';' and percent-encoded keys).
	raw := "HTTPS://alice:supersecret@Example.COM:443/watch?v=42&token=tok123&access_token=acc&AUTH=xyz&api_key=k1&password=p1&sig=s1;secret=semi&%74oken=pct&page=2#section-3"
	got, err := SanitizeBrowserHistoryURL(raw)
	if err != nil {
		t.Fatalf("SanitizeBrowserHistoryURL(valid) unexpected error: %v", err)
	}
	want := "https://example.com/watch?v=42&page=2"
	if got != want {
		t.Fatalf("SanitizeBrowserHistoryURL = %q, want %q", got, want)
	}
	for _, leaked := range []string{"alice", "supersecret", "tok123", "acc", "xyz", "k1", "p1", "s1", "semi", "pct", "section-3"} {
		if strings.Contains(got, leaked) {
			t.Errorf("SanitizeBrowserHistoryURL leaked %q in %q", leaked, got)
		}
	}

	// Defense-in-depth display redaction handles both parseable and malformed URLs.
	if redacted := RedactBrowserDisplayURL("https://u:p@host.test/path?cookie=abc&id=9#frag"); redacted != "https://host.test/path?id=9" {
		t.Fatalf("RedactBrowserDisplayURL(valid) = %q", redacted)
	}
	malformed := RedactBrowserDisplayURL("https://u:p@bad host/path?secret=123&ok=1#frag")
	if strings.Contains(malformed, "u:p") || strings.Contains(malformed, "secret") || strings.Contains(malformed, "frag") {
		t.Fatalf("RedactBrowserDisplayURL(malformed) leaked sensitive parts: %q", malformed)
	}
}

func openHistoryTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestBrowserHistoryCRUDDedupCapAndBackupExclusion(t *testing.T) {
	st := openHistoryTestStore(t)

	// Schema version must remain unchanged at storeSchemaVersion (4).
	var userVersion int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&userVersion); err != nil {
		t.Fatalf("query user_version: %v", err)
	}
	if userVersion != storeSchemaVersion {
		t.Fatalf("PRAGMA user_version = %d, want %d", userVersion, storeSchemaVersion)
	}

	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	// Record first visit with empty title -> falls back to hostname.
	if err := st.RecordBrowserHistory("https://user:pass@video.example.com/live?token=abc&id=1#top", "", base); err != nil {
		t.Fatalf("RecordBrowserHistory(first): %v", err)
	}
	list, err := st.ListBrowserHistory(10)
	if err != nil {
		t.Fatalf("ListBrowserHistory: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("len(list) = %d, want 1", len(list))
	}
	if list[0].URL != "https://video.example.com/live?id=1" || list[0].Title != "video.example.com" || list[0].VisitCount != 1 {
		t.Fatalf("first entry = %+v", list[0])
	}

	// UpdateBrowserHistoryTitle updates title in place without bumping visit_count.
	if err := st.UpdateBrowserHistoryTitle("https://video.example.com/live?id=1&auth=ignored", "Live Match\r\nHD"); err != nil {
		t.Fatalf("UpdateBrowserHistoryTitle: %v", err)
	}
	list, _ = st.ListBrowserHistory(10)
	if list[0].Title != "Live MatchHD" || list[0].VisitCount != 1 {
		t.Fatalf("after title update = %+v", list[0])
	}

	// Revisit with empty title preserves existing title and increments visit_count.
	if err := st.RecordBrowserHistory("https://video.example.com/live?id=1", "", base.Add(time.Minute)); err != nil {
		t.Fatalf("RecordBrowserHistory(revisit): %v", err)
	}
	list, _ = st.ListBrowserHistory(10)
	if len(list) != 1 || list[0].Title != "Live MatchHD" || list[0].VisitCount != 2 || !list[0].VisitedAt.Equal(base.Add(time.Minute)) {
		t.Fatalf("after revisit = %+v", list[0])
	}

	// Single-entry delete.
	if err := st.DeleteBrowserHistory(list[0].ID); err != nil {
		t.Fatalf("DeleteBrowserHistory: %v", err)
	}
	list, _ = st.ListBrowserHistory(10)
	if len(list) != 0 {
		t.Fatalf("expected 0 rows after delete, got %d", len(list))
	}

	// Hard cap enforcement at MaxBrowserHistory (500): insert 525 entries and verify oldest 25 are pruned.
	for i := 0; i < MaxBrowserHistory+25; i++ {
		u := fmt.Sprintf("https://cap.example.com/page/%04d", i)
		title := fmt.Sprintf("Page %04d", i)
		if err := st.RecordBrowserHistory(u, title, base.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("RecordBrowserHistory(%d): %v", i, err)
		}
	}
	list, err = st.ListBrowserHistory(MaxBrowserHistory + 100)
	if err != nil {
		t.Fatalf("ListBrowserHistory(cap): %v", err)
	}
	if len(list) != MaxBrowserHistory {
		t.Fatalf("len(list) = %d, want %d", len(list), MaxBrowserHistory)
	}
	if list[0].URL != fmt.Sprintf("https://cap.example.com/page/%04d", MaxBrowserHistory+24) {
		t.Fatalf("newest entry = %q, want page %04d", list[0].URL, MaxBrowserHistory+24)
	}
	if list[len(list)-1].URL != "https://cap.example.com/page/0025" {
		t.Fatalf("oldest kept entry = %q, want page 0025", list[len(list)-1].URL)
	}

	// Device-local settings and browser_history must NEVER be exported in v2 backups.
	if err := st.SetSetting("browser_ua_v1", `{"preset":"mobile_ios","custom":""}`); err != nil {
		t.Fatalf("SetSetting(browser_ua_v1): %v", err)
	}
	if err := st.SetSetting("browser_history_paused_v1", "1"); err != nil {
		t.Fatalf("SetSetting(browser_history_paused_v1): %v", err)
	}
	data, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	exported := string(data)
	for _, forbidden := range []string{"browser_ua_v1", "browser_history_paused_v1", "browser_history", "cap.example.com"} {
		if strings.Contains(exported, forbidden) {
			t.Fatalf("ExportBackup unexpectedly included device-local token %q", forbidden)
		}
	}

	// ClearBrowserHistory wipes all rows.
	if err := st.ClearBrowserHistory(); err != nil {
		t.Fatalf("ClearBrowserHistory: %v", err)
	}
	list, _ = st.ListBrowserHistory(10)
	if len(list) != 0 {
		t.Fatalf("expected 0 rows after ClearBrowserHistory, got %d", len(list))
	}
}
