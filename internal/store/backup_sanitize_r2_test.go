package store

import (
	jsonv2 "encoding/json/v2"
	"net/url"
	"strings"
	"testing"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
)

// A wrapped channel title (imported through the x-kankan-name marker) carries a
// real newline. Export scrubbing must not erase it, or a backup restore would
// silently rename "News\nHD" to "NewsHD".
func TestBackupExportPreservesWrappedChannelName(t *testing.T) {
	const src = "#EXTM3U\n#EXTINF:-1 x-kankan-name=\"News&#10;HD\" http-header=\"X-A: 1&#13;&#10;X-B: 2\",News HD\nhttps://media.example/live.m3u8\n"
	res, err := m3u.ParseBytes([]byte(src))
	if err != nil {
		t.Fatalf("parse wrapped playlist: %v", err)
	}
	if got := res.Channels[0][model.KeyName]; got != "News\nHD" {
		t.Fatalf("parsed name = %q, want the wrapped title", got)
	}
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := &model.Config{
		ID:        "wrapped",
		Title:     "Wrapped",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://source.example/list.m3u",
		Channels:  res.Channels,
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("save wrapped config: %v", err)
	}
	raw, err := st.ExportBackupSelected(AllBackupSections())
	if err != nil {
		t.Fatalf("export wrapped store: %v", err)
	}
	prep, err := parseAndValidateBackup(raw)
	if err != nil {
		t.Fatalf("exported backup failed its own validation: %v", err)
	}
	var channels []model.Channel
	if err := jsonv2.Unmarshal([]byte(prep.configs[0].channelsJSON), &channels); err != nil || len(channels) != 1 {
		t.Fatalf("exported channels = %d, err = %v", len(channels), err)
	}
	if got := channels[0][model.KeyName]; got != "News\nHD" {
		t.Fatalf("exported name = %q, want the wrapped title preserved", got)
	}
	if got := channels[0][model.KeyHTTPHeader]; got != "X-A: 1\r\nX-B: 2" {
		t.Fatalf("exported http-header = %q, want its line breaks preserved", got)
	}

	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("restore wrapped backup: %v", err)
	}
	restored, err := dst.GetConfig("wrapped")
	if err != nil || len(restored.Channels) != 1 {
		t.Fatalf("restored config = %+v, err = %v", restored, err)
	}
	if got := restored.Channels[0][model.KeyName]; got != "News\nHD" {
		t.Fatalf("restored name = %q, want the wrapped title", got)
	}
}

// A stream URL longer than the 64 KiB backup field limit is truncated on a
// valid boundary: never inside a percent escape, and always passing the same
// restore validator the exported file faces.
func TestBackupExportTruncatesLongStreamURLOnEscapeBoundary(t *testing.T) {
	const base = "https://media.example/"
	for _, escapeAt := range []int{
		maxBackupStringLen - 3, // "%20" ends exactly at the cut
		maxBackupStringLen - 2, // cut leaves "%2"
		maxBackupStringLen - 1, // cut leaves "%"
		maxBackupStringLen - 4, // "%20" fully inside the cut
	} {
		url := base + strings.Repeat("a", escapeAt-len(base)) + "%20tail"
		if idx := strings.Index(url, "%20"); idx != escapeAt {
			t.Fatalf("fixture places %%20 at %d, want %d", idx, escapeAt)
		}
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		cfg := &model.Config{
			ID:        "long-url",
			Title:     "Long URL",
			Type:      model.ConfigTypeRemote,
			RemoteURL: "https://source.example/list.m3u",
			Channels:  []model.Channel{{model.KeyName: "Ch", model.KeyURL: url}},
		}
		if err := st.SaveConfig(cfg); err != nil {
			st.Close()
			t.Fatalf("save long URL (escape at %d): %v", escapeAt, err)
		}
		raw, err := st.ExportBackupSelected(BackupSelection{Configs: true})
		if err != nil {
			st.Close()
			t.Fatalf("export long URL (escape at %d): %v", escapeAt, err)
		}
		if _, err := parseAndValidateBackup(raw); err != nil {
			st.Close()
			t.Fatalf("exported backup failed validation (escape at %d): %v", escapeAt, err)
		}
		var channels []model.Channel
		if err := jsonv2.Unmarshal([]byte(rawChannelJSON(t, raw)), &channels); err != nil || len(channels) != 1 {
			st.Close()
			t.Fatalf("exported channels = %d, err = %v", len(channels), err)
		}
		got := channels[0][model.KeyURL]
		if len(got) > maxBackupStringLen {
			st.Close()
			t.Fatalf("exported URL is %d bytes, above the %d-byte limit", len(got), maxBackupStringLen)
		}
		if strings.HasSuffix(got, "%") || strings.HasSuffix(got, "%2") {
			st.Close()
			t.Fatalf("exported URL ends inside a percent escape: %q", got[len(got)-8:])
		}
		if !m3u.IsSupportedStreamURL(got) || strings.ContainsRune(got, '\\') {
			st.Close()
			t.Fatalf("exported URL is not a valid stream address: %q", got)
		}
		dst, err := Open(":memory:")
		if err != nil {
			st.Close()
			t.Fatal(err)
		}
		if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
			dst.Close()
			st.Close()
			t.Fatalf("restore truncated URL backup (escape at %d): %v", escapeAt, err)
		}
		restored, err := dst.GetConfig("long-url")
		if err != nil || len(restored.Channels) != 1 || restored.Channels[0][model.KeyURL] != got {
			dst.Close()
			st.Close()
			t.Fatalf("restored config = %+v, err = %v", restored, err)
		}
		dst.Close()
		st.Close()
	}
}

// A cut inside userinfo cannot yield a valid URL; export drops the credentials
// and rebuilds the same destination instead of failing the whole backup.
func TestBackupExportTruncatesLongURLWithUserinfo(t *testing.T) {
	url := "https://u:" + strings.Repeat("p", maxBackupStringLen) + "@media.example/live.m3u8"
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := &model.Config{
		ID:        "long-userinfo",
		Title:     "Long userinfo",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://source.example/list.m3u",
		Channels:  []model.Channel{{model.KeyName: "Ch", model.KeyURL: url}},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("save long userinfo URL: %v", err)
	}
	raw, err := st.ExportBackupSelected(BackupSelection{Configs: true})
	if err != nil {
		t.Fatalf("export long userinfo URL: %v", err)
	}
	var channels []model.Channel
	if err := jsonv2.Unmarshal([]byte(rawChannelJSON(t, raw)), &channels); err != nil || len(channels) != 1 {
		t.Fatalf("exported channels = %d, err = %v", len(channels), err)
	}
	if got := channels[0][model.KeyURL]; got != "https://media.example/live.m3u8" {
		t.Fatalf("exported URL = %q, want the credentials dropped from the same destination", got)
	}
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("restore credential-stripped backup: %v", err)
	}
}

// rawChannelJSON returns the first config's serialized channel array from an
// exported backup payload.
func rawChannelJSON(t *testing.T, raw []byte) string {
	t.Helper()
	prep, err := parseAndValidateBackup(raw)
	if err != nil {
		t.Fatalf("revalidate backup: %v", err)
	}
	if len(prep.configs) != 1 {
		t.Fatalf("exported %d configs, want 1", len(prep.configs))
	}
	return prep.configs[0].channelsJSON
}

// Legacy ui_state_v1 drafts that strict restore refuses must not block export:
// control-only EPG URLs, oversized endpoint URLs and plain strings, control
// bytes, and unknown enum values are all normalized in the exported copy.
func TestBackupExportSanitizesRemainingUIStateBlockers(t *testing.T) {
	huge := strings.Repeat("a", maxBackupStringLen+1)
	blob := `{"epgDefaultURL":"\r\n","epgBackupURL1":"\u0000",` +
		`"subLLMBaseURL":"https://api.example/v1?x=` + huge + `",` +
		`"appearance":"` + huge + `",` +
		`"defaultPlayer":"nope","customHTTPHeaders":"X-A: ` + huge + `",` +
		`"subMSKey":"` + huge + `"}`

	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetSetting(uiStateSettingKey, blob); err != nil {
		t.Fatal(err)
	}
	raw, err := st.ExportBackupSelected(BackupSelection{Settings: true})
	if err != nil {
		t.Fatalf("export poisoned settings: %v", err)
	}
	prep, err := parseAndValidateBackup(raw)
	if err != nil {
		t.Fatalf("exported settings failed strict validation: %v", err)
	}
	assertUIStateField := func(t *testing.T, field string) any {
		t.Helper()
		var fields map[string]any
		if err := jsonv2.Unmarshal([]byte(prep.settings[uiStateSettingKey]), &fields); err != nil {
			t.Fatalf("decode exported ui_state_v1: %v", err)
		}
		value, ok := fields[field]
		if !ok {
			t.Fatalf("exported ui_state_v1 is missing %s", field)
		}
		return value
	}
	for _, field := range []string{"epgDefaultURL", "epgBackupURL1", "subLLMBaseURL"} {
		if got := assertUIStateField(t, field); got != "" {
			t.Fatalf("exported %s = %v, want it cleared", field, got)
		}
	}
	if got := assertUIStateField(t, "defaultPlayer"); got != "" {
		t.Fatalf("exported defaultPlayer = %v, want an invalid enum cleared", got)
	}
	for _, field := range []string{"appearance", "customHTTPHeaders", "subMSKey"} {
		got, _ := assertUIStateField(t, field).(string)
		if len(got) > maxBackupStringLen {
			t.Fatalf("exported %s is %d bytes, above the %d-byte limit", field, len(got), maxBackupStringLen)
		}
		if len(got) == 0 {
			t.Fatalf("exported %s was dropped instead of truncated", field)
		}
	}

	// The very same blob still faces the unmodified strict import validation.
	if _, err := st.ImportBackup(secMarshal(t, secPayload(map[string]string{uiStateSettingKey: blob})), BackupRestoreMerge); err == nil {
		t.Fatal("ImportBackup accepted the poisoned ui_state_v1 blob")
	}

	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("sanitized settings did not restore: %v", err)
	}
}

// Config metadata exported outside the channel stream must also survive the
// strict payload scanner: oversized metadata entries, invalid headers, bad EPG
// references, and invalid subscription URLs are normalized on export only.
func TestBackupExportSanitizesConfigMetadataBlockers(t *testing.T) {
	huge := strings.Repeat("m", maxBackupStringLen+1)
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := &model.Config{
		ID:               "meta-r2",
		Title:            "Metadata",
		Type:             model.ConfigTypeRemote,
		RemoteURL:        "https://source.example/list.m3u",
		EPGURL:           "\r\n",
		Headers:          map[string]string{"X-Good": "ok", "Bad Name": "x", "Host": "bad host"},
		MetaData:         map[string]string{"keep": "1", "oversized": huge, strings.Repeat("k", maxBackupStringLen+1): "v"},
		CategoryList:     []string{"Short", strings.Repeat("c", maxBackupStringLen+1)},
		MergeSourceIDs:   []string{"member-a"},
		SelectedCategory: "Short",
		Channels:         []model.Channel{{model.KeyName: "Ch", model.KeyURL: "https://media.example/live.m3u8"}},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("save metadata config: %v", err)
	}
	raw, err := st.ExportBackupSelected(BackupSelection{Configs: true})
	if err != nil {
		t.Fatalf("export metadata config: %v", err)
	}
	prep, err := parseAndValidateBackup(raw)
	if err != nil {
		t.Fatalf("exported backup failed strict validation: %v", err)
	}
	if len(prep.configs) != 1 {
		t.Fatalf("exported %d configs, want 1", len(prep.configs))
	}
	exported := prep.configs[0].Config
	if exported.EPGURL != "" {
		t.Fatalf("exported epgUrl = %q, want the CRLF-only value cleared", exported.EPGURL)
	}
	if _, ok := exported.MetaData["keep"]; !ok {
		t.Fatalf("export dropped a valid metadata entry: %v", exported.MetaData)
	}
	if _, ok := exported.MetaData["oversized"]; ok {
		t.Fatalf("export kept an oversized metadata value")
	}
	for key, value := range exported.MetaData {
		if len(key) > maxBackupStringLen || len(value) > maxBackupStringLen {
			t.Fatalf("exported metadata %q = %d bytes, above the limit", key, len(value))
		}
	}
	if got := exported.Headers["X-Good"]; got != "ok" {
		t.Fatalf("export dropped a valid header: %v", exported.Headers)
	}
	for name := range exported.Headers {
		if name == "Bad Name" || name == "Host" {
			t.Fatalf("export kept an invalid header %q", name)
		}
	}
	if len(exported.CategoryList) == 0 || exported.CategoryList[0] != "Short" {
		t.Fatalf("export changed the valid category list: %v", exported.CategoryList)
	}
	for _, category := range exported.CategoryList {
		if len(category) > maxBackupStringLen {
			t.Fatalf("exported category is %d bytes, above the limit", len(category))
		}
	}

	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("restore sanitized metadata backup: %v", err)
	}

	// An invalid subscription address is cleared on export rather than failing
	// the restore validator; strict import still refuses the original value.
	bad := &model.Config{
		ID:        "bad-remote",
		Title:     "Bad remote",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "file:///tmp/list.m3u",
		Channels:  []model.Channel{{model.KeyName: "Ch", model.KeyURL: "https://media.example/live.m3u8"}},
	}
	if err := st.SaveConfig(bad); err != nil {
		t.Fatalf("save bad remote config: %v", err)
	}
	raw, err = st.ExportBackupSelected(BackupSelection{Configs: true})
	if err != nil {
		t.Fatalf("export with invalid remote URL: %v", err)
	}
	prep, err = parseAndValidateBackup(raw)
	if err != nil {
		t.Fatalf("exported backup failed strict validation: %v", err)
	}
	for _, c := range prep.configs {
		if c.Config.ID == "bad-remote" && c.Config.RemoteURL != "" {
			t.Fatalf("exported remoteUrl = %q, want it cleared", c.Config.RemoteURL)
		}
	}
}

// A userinfo longer than the backup field limit must never let byte-prefix
// truncation turn part of the credentials into a fake destination. Export drops
// the credentials and keeps the original scheme and authority (plus as much
// path as fits), and the result still restores.
func TestBackupExportTruncationPreservesStreamAuthority(t *testing.T) {
	const userinfo = 1 << 16
	cases := []struct {
		name     string
		source   string
		wantHost string
	}{
		{
			name:     "long userinfo",
			source:   "https://" + strings.Repeat("a", userinfo) + "@media.example/live.m3u8",
			wantHost: "media.example",
		},
		{
			name:     "long userinfo with IPv6 literal",
			source:   "https://" + strings.Repeat("a", userinfo) + "@[2001:db8::1]:8443/live.m3u8",
			wantHost: "[2001:db8::1]:8443",
		},
		{
			name:     "long userinfo and long path",
			source:   "https://" + strings.Repeat("a", userinfo) + "@media.example/" + strings.Repeat("b", userinfo),
			wantHost: "media.example",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			cfg := &model.Config{
				ID:        "authority",
				Title:     "Authority",
				Type:      model.ConfigTypeRemote,
				RemoteURL: "https://source.example/list.m3u",
				Channels:  []model.Channel{{model.KeyName: "Ch", model.KeyURL: tc.source}},
			}
			if err := st.SaveConfig(cfg); err != nil {
				t.Fatalf("save long URL: %v", err)
			}
			raw, err := st.ExportBackupSelected(BackupSelection{Configs: true})
			if err != nil {
				t.Fatalf("export long URL: %v", err)
			}
			if _, err := parseAndValidateBackup(raw); err != nil {
				t.Fatalf("exported backup failed validation: %v", err)
			}
			var channels []model.Channel
			if err := jsonv2.Unmarshal([]byte(rawChannelJSON(t, raw)), &channels); err != nil || len(channels) != 1 {
				t.Fatalf("exported channels = %d, err = %v", len(channels), err)
			}
			got := channels[0][model.KeyURL]
			if len(got) > maxBackupStringLen {
				t.Fatalf("exported URL is %d bytes, above the %d-byte limit", len(got), maxBackupStringLen)
			}
			parsed, err := url.Parse(got)
			if err != nil {
				t.Fatalf("exported URL does not parse: %v (%q)", err, got)
			}
			if parsed.Scheme != "https" || parsed.Host != tc.wantHost {
				t.Fatalf("exported URL = %q, want https://%s authority", got, tc.wantHost)
			}
			if parsed.User != nil {
				t.Fatalf("exported URL kept credentials: %q", got)
			}
			if !m3u.IsSupportedStreamURL(got) {
				t.Fatalf("exported URL is not a valid stream address: %q", got)
			}
			dst, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Close()
			if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
				t.Fatalf("restore truncated backup: %v", err)
			}
			restored, err := dst.GetConfig("authority")
			if err != nil || len(restored.Channels) != 1 || restored.Channels[0][model.KeyURL] != got {
				t.Fatalf("restored config = %+v, err = %v", restored, err)
			}
		})
	}
}
