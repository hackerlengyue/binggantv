package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
)

func TestWave9B4BackupValidatesConfigAndChannelCatchupTemplates(t *testing.T) {
	for _, tc := range []struct {
		template string
		wantOK   bool
	}{
		{"file:///fixture.ts", false},
		{"subfile,,:/fixture.ts", false},
		{"crypto:file:/fixture.ts", false},
		{"cache:fixture.ts", false},
		{"async:fixture.ts", false},
		{"concatf:fixture.list", false},
		{"pipe:0", false},
		{"fd:0", false},
		{"lavfi:testsrc", false},
		{"?start=1\r\nX-Invalid: 1", false},
		{"/timeshift/${start}.m3u8", true},
		{"?playseek=${(b)yyyyMMdd}", true},
		{"&start=12:34", true},
		{"//archive.example/fixtures/${start}.m3u8", true},
		{"http://archive.example/vod.m3u8?utc={utc:yyyyMMdd}", true},
		{"https://archive.example/vod.m3u8", true},
	} {
		t.Run(tc.template, func(t *testing.T) {
			for _, field := range []string{"config", "channel"} {
				t.Run(field, func(t *testing.T) {
					payload := secPayload(nil)
					ch := model.Channel{model.KeyURL: "https://tv.example/live.m3u8"}
					cfg := &model.Config{ID: "cfg", Title: "Fixture", Type: model.ConfigTypeRemote, Channels: []model.Channel{ch}}
					if field == "config" {
						cfg.CatchupSource = tc.template
					} else {
						ch[model.KeyCatchupSource] = tc.template
					}
					payload.Configs = append(payload.Configs, cfg)
					_, err := parseAndValidateBackup(secMarshal(t, payload))
					if tc.wantOK && err != nil {
						t.Fatal(err)
					}
					if !tc.wantOK && (err == nil || !strings.Contains(err.Error(), model.KeyCatchupSource)) {
						t.Fatalf("validation error = %v, want catchup-source rejection", err)
					}
				})
			}
		})
	}
}

func TestWave9B4BackupValidatesConfigHeaders(t *testing.T) {
	maxHeaders := make(map[string]string, maxBackupRouteKeys)
	for i := range maxBackupRouteKeys {
		maxHeaders[fmt.Sprintf("X-Fixture-%d", i)] = "value"
	}
	tooMany := make(map[string]string, maxBackupRouteKeys+1)
	for name, value := range maxHeaders {
		tooMany[name] = value
	}
	tooMany["X-Extra"] = "value"

	tests := []struct {
		name    string
		headers map[string]string
		wantOK  bool
	}{
		{"valid", map[string]string{"User-Agent": "Fixture/1.0", "Authorization": "Bearer fixture"}, true},
		{"exact count limit", maxHeaders, true},
		{"over count limit", tooMany, false},
		{"name syntax", map[string]string{"Invalid Header": "value"}, false},
		{"control in name", map[string]string{"X-\x7f": "value"}, false},
		{"CRLF in value", map[string]string{"X-Fixture": "value\r\nX-Invalid: 1"}, false},
		{"tab in value", map[string]string{"X-Fixture": "value\tvalue"}, false},
		{"Unicode control in value", map[string]string{"X-Fixture": "value\u0085value"}, false},
	}
	for _, header := range []string{"hOsT", "Content-Length", "Transfer-Encoding", "Connection", "Keep-Alive", "Proxy-Connection", "TE", "Trailer", "Upgrade"} {
		tests = append(tests, struct {
			name    string
			headers map[string]string
			wantOK  bool
		}{header, map[string]string{header: "value"}, false})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			payload := secPayload(nil)
			payload.Configs = append(payload.Configs, &model.Config{
				ID: "cfg", Title: "Fixture", Type: model.ConfigTypeRemote, Headers: tc.headers,
			})
			_, err := parseAndValidateBackup(secMarshal(t, payload))
			if tc.wantOK && err != nil {
				t.Fatal(err)
			}
			if !tc.wantOK && (err == nil || !strings.Contains(err.Error(), "请求头")) {
				t.Fatalf("validation error = %v, want config header rejection", err)
			}
		})
	}
}

func TestWave9B5BackupRejectsNonLocalFileHosts(t *testing.T) {
	for _, tc := range []struct {
		path       string
		allowed    bool
		nativePath bool
	}{
		{`\\share.example\Media\fixture.mp4`, false, true},
		{`\\?\UNC\share.example\Media\fixture.mp4`, false, true},
		{`//192.0.2.1/Media/fixture.mp4`, false, true},
		{"file://192.0.2.1/Media/fixture.mp4", false, false},
		{"file://[2001:db8::1]/Media/fixture.mp4", false, false},
		{`C:\Media\fixture.mp4`, true, true},
		{"/Media/fixture.mp4", true, true},
		{"file://LOCALHOST/Media/fixture.mp4", true, false},
		{`\\nas\Media\fixture.mp4`, true, true},
		{"file://nas/Media/fixture.mp4", true, false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			if got := isBackupLocalPath(tc.path); got != (tc.allowed && tc.nativePath) {
				t.Errorf("isBackupLocalPath = %t, want %t", got, tc.allowed && tc.nativePath)
			}
			if got := isBackupLocalMediaURL(tc.path); got != tc.allowed {
				t.Errorf("isBackupLocalMediaURL = %t, want %t", got, tc.allowed)
			}
		})
	}

	for _, field := range []string{"favorites", "recentlyPlayed", localVideoSettingKey, "configs"} {
		t.Run(field, func(t *testing.T) {
			payload := secPayload(nil)
			errorField := field
			switch field {
			case "favorites":
				payload.Favorites = []model.Favorite{{Channel: model.Channel{model.KeyURL: `\\share.example\Media\fixture.mp4`}}}
			case "recentlyPlayed":
				payload.RecentlyPlayed = []model.RecentlyPlay{{Channel: model.Channel{
					model.KeyURL:     "file:///Media/fixture.mp4",
					model.KeyTvgLogo: "file://192.0.2.1/Media/logo.png",
				}}}
			case localVideoSettingKey:
				errorField = "path"
				path, err := json.Marshal(`\\share.example\Media\fixture.mp4`)
				if err != nil {
					t.Fatal(err)
				}
				payload.Settings[field] = `[{"path":` + string(path) + `}]`
			case "configs":
				payload.Configs = append(payload.Configs, &model.Config{
					ID: "cfg", Title: "Fixture", Type: model.ConfigTypeLocal, RemoteURL: `\\share.example\Media\playlist.m3u`,
				})
			}
			st := openBookmarkTestStore(t)
			_, err := st.ImportBackup(secMarshal(t, payload), BackupRestoreReplace)
			if err == nil || !strings.Contains(err.Error(), errorField) {
				t.Fatalf("import error = %v, want rejection of %s", err, field)
			}
		})
	}
}

func TestWave9B6BookmarkReorderSurvivesOlderBackupMerge(t *testing.T) {
	st := openBookmarkTestStore(t)
	// Reordering must advance the stored timestamp even when the wall clock has not caught up.
	originalTime := time.Now().Truncate(time.Second).Add(time.Hour)
	for _, id := range []string{"first", "second"} {
		_, err := st.UpsertBrowserBookmark(model.BrowserBookmark{
			RecordID: id, URL: "https://bookmarks.example/" + id, ModifiedAt: originalTime,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	oldBackup, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ReorderBrowserBookmarks([]string{"second", "first"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(oldBackup, BackupRestoreMerge); err != nil {
		t.Fatal(err)
	}
	bookmarks, err := st.ListBrowserBookmarks()
	if err != nil {
		t.Fatal(err)
	}
	if len(bookmarks) != 2 || bookmarks[0].RecordID != "second" || bookmarks[1].RecordID != "first" {
		t.Fatalf("bookmark order after merging older backup = %+v", bookmarks)
	}
	for _, b := range bookmarks {
		if !b.ModifiedAt.After(originalTime) {
			t.Errorf("bookmark %s timestamp = %v, want after %v", b.RecordID, b.ModifiedAt, originalTime)
		}
	}

	reorderedBackup, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertBrowserBookmark(model.BrowserBookmark{RecordID: "first", URL: bookmarks[1].URL, Title: "Updated"}); err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveBrowserBookmark("second"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(reorderedBackup, BackupRestoreMerge); err != nil {
		t.Fatal(err)
	}
	bookmarks, err = st.ListBrowserBookmarks()
	if err != nil || len(bookmarks) != 1 || bookmarks[0].RecordID != "first" || bookmarks[0].Title != "Updated" {
		t.Fatalf("bookmark state after edit, removal and older backup merge = %+v, %v", bookmarks, err)
	}
}

func TestWave9B6BackupChecksBookmarkIDsAndCleansTitles(t *testing.T) {
	st := openBookmarkTestStore(t)
	payload := secPayload(nil)
	payload.BrowserBookmarks = []model.BrowserBookmark{
		{RecordID: "titled", URL: "https://bookmarks.example/titled", Title: " A\x00B\r\n\x7f "},
		{RecordID: "untitled", URL: "https://bookmarks.example/untitled", Title: "\x01 \r\n"},
	}
	if _, err := st.ImportBackup(secMarshal(t, payload), BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	bookmarks, err := st.ListBrowserBookmarks()
	if err != nil {
		t.Fatal(err)
	}
	if len(bookmarks) != 2 || bookmarks[0].Title != "AB" || bookmarks[1].Title != "bookmarks.example" {
		t.Fatalf("cleaned bookmarks = %+v", bookmarks)
	}
	for _, id := range []string{"bad\x00id", "leading-control\r\n", "bad\u0085id"} {
		payload.BrowserBookmarks[0].RecordID = id
		_, err := st.ImportBackup(secMarshal(t, payload), BackupRestoreReplace)
		if err == nil || !strings.Contains(err.Error(), "ID 包含控制字符") {
			t.Errorf("import error for ID %q = %v", id, err)
		}
	}
}

func TestWave9B6BookmarkMethodsCheckStore(t *testing.T) {
	const page = "https://bookmarks.example/fixture"
	for _, tc := range []struct {
		name  string
		store *Store
	}{{"nil store", nil}, {"zero store", &Store{}}} {
		t.Run(tc.name, func(t *testing.T) {
			st := tc.store
			_, listErr := st.ListBrowserBookmarks()
			_, upsertErr := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: page})
			removeErr := st.RemoveBrowserBookmark("fixture")
			removeURLErr := st.RemoveBrowserBookmarkByURL(page)
			reorderErr := st.ReorderBrowserBookmarks([]string{"fixture"})
			_, checkErr := st.IsBookmarkedURL(page)
			for method, err := range map[string]error{
				"ListBrowserBookmarks": listErr, "UpsertBrowserBookmark": upsertErr,
				"RemoveBrowserBookmark": removeErr, "RemoveBrowserBookmarkByURL": removeURLErr,
				"ReorderBrowserBookmarks": reorderErr, "IsBookmarkedURL": checkErr,
			} {
				if err == nil {
					t.Errorf("%s returned no error", method)
				}
			}
		})
	}
}
