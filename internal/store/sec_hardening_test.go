package store

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/ncruces/go-sqlite3"
	sqliteDriver "github.com/ncruces/go-sqlite3/driver"

	"binggantv/internal/model"
)

// secPayload builds a minimal but schema-complete version-1 backup so each test only has to
// describe the settings map it is probing.
func secPayload(settings map[string]string) BackupPayload {
	if settings == nil {
		settings = map[string]string{}
	}
	return BackupPayload{
		Version:            currentBackupVersion,
		ExportedAt:         time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
		Settings:           settings,
		Configs:            []*model.Config{},
		Favorites:          []model.Favorite{},
		UserProxies:        []model.UserProxy{},
		FusionCalibrations: []model.FusionCalibration{},
		RecentlyPlayed:     []model.RecentlyPlay{},
		PlaybackProgress:   []model.PlaybackProgress{},
	}
}

func secMarshal(t *testing.T, p BackupPayload) []byte {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal backup payload: %v", err)
	}
	return raw
}

// secUIState builds a ui_state_v1 blob from raw JSON member literals so a test can express a
// member the typed settings DTO could not represent (a non-string value, for instance).
func secUIState(members ...string) string {
	return "{" + strings.Join(members, ",") + "}"
}

// secSeedStore opens a store seeded with one config and one user setting, so a rejected import
// can be checked for "nothing was wiped".
func secSeedStore(t *testing.T, path string) *Store {
	t.Helper()
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SaveAndSelectConfig(&model.Config{
		ID:        "cfg-keep",
		Title:     "保留配置",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://keep.example/list.m3u",
	}); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	if err := st.SetSetting("theme", "dark"); err != nil {
		t.Fatalf("seed setting: %v", err)
	}
	return st
}

// TestSecFix06BackupRejectsMaliciousUIStateEgress covers P1-1: every ui_state_v1 member that
// becomes an outbound destination must be rejected at import when it is not a clean http(s)
// URL, and each rejection must leave the existing store untouched (a replace restore is the
// dangerous case: it clears every table before writing).
func TestSecFix06BackupRejectsMaliciousUIStateEgress(t *testing.T) {
	cases := []struct {
		name    string
		members []string
		want    string
	}{
		{
			name:    "llm_base_url_file_scheme",
			members: []string{`"subLLMBaseURL":"file:///etc/passwd"`},
			want:    "不支持的 URL 协议",
		},
		{
			name:    "epg_default_url_javascript_scheme",
			members: []string{`"epgDefaultURL":"javascript:alert(1)"`},
			want:    "不支持的 URL 协议",
		},
		{
			name:    "epg_backup_url2_file_scheme",
			members: []string{`"epgBackupURL2":"FILE:///Users/time/.ssh/id_rsa"`},
			want:    "不支持的 URL 协议",
		},
		{
			name:    "mtran_url_missing_host",
			members: []string{`"subMTranURL":"https://"`},
			want:    "缺少主机名",
		},
		{
			name:    "deepl_endpoint_embedded_credentials",
			members: []string{`"subDeepLEndpoint":"https://user:pass@api.deepl.com/v2/translate"`},
			want:    "不能包含用户名或口令",
		},
		{
			name:    "epg_backup_url1_header_injection",
			members: []string{`"epgBackupURL1":"https://epg.example/guide.xml\r\nX-Evil: 1"`},
			want:    "包含控制字符",
		},
		{
			name:    "llm_base_url_ftp_scheme",
			members: []string{`"subLLMBaseURL":"ftp://files.example/models"`},
			want:    "必须是 http:// 或 https:// 地址",
		},
		{
			name:    "proxy_addr_blank_chars",
			members: []string{`"customProxyAddr":"10.0.0.1 :8080"`},
			want:    "不能包含空白字符",
		},
		{
			name:    "proxy_addr_control_chars",
			members: []string{`"customProxyAddr":"10.0.0.1\t:8080"`},
			want:    "包含控制字符",
		},
		{
			name:    "proxy_addr_bad_port",
			members: []string{`"customProxyAddr":"10.0.0.1:70000"`},
			want:    "端口无效",
		},
		{
			name:    "proxy_addr_non_numeric_port",
			members: []string{`"customProxyAddr":"127.0.0.1:http"`},
			want:    "端口无效",
		},
		{
			name:    "proxy_addr_unsupported_scheme",
			members: []string{`"customProxyAddr":"file:///tmp/socket"`},
			want:    "不支持的 URL 协议",
		},
		{
			name:    "proxy_addr_embedded_credentials",
			members: []string{`"customProxyAddr":"http://user:pass@10.0.0.1:8080"`},
			want:    "不能包含用户名或口令",
		},
		{
			name:    "proxy_addr_with_path",
			members: []string{`"customProxyAddr":"10.0.0.1:8080/sneaky"`},
			want:    "只能包含主机与端口",
		},
		{
			name:    "blob_not_an_object",
			members: nil, // replaced below
			want:    "必须是 JSON 对象",
		},
		{
			name:    "blob_invalid_json",
			members: nil, // replaced below
			want:    "不是有效的 JSON 对象",
		},
		{
			name:    "url_member_wrong_json_type",
			members: []string{`"subLLMBaseURL":42`},
			want:    "必须是字符串",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := secSeedStore(t, ":memory:")
			blob := secUIState(tc.members...)
			switch tc.name {
			case "blob_not_an_object":
				blob = `["https://api.example/v1"]`
			case "blob_invalid_json":
				blob = `{"customProxyAddr": }`
			}
			raw := secMarshal(t, secPayload(map[string]string{uiStateSettingKey: blob}))

			_, err := st.ImportBackup(raw, BackupRestoreReplace)
			if err == nil {
				t.Fatalf("ImportBackup accepted a malicious %s blob: %s", uiStateSettingKey, blob)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ImportBackup error = %v, want it to mention %q", err, tc.want)
			}

			// The replace restore must have been rejected before touching any table.
			cfgs, cfgErr := st.ListConfigs()
			if cfgErr != nil || len(cfgs) != 1 || cfgs[0].ID != "cfg-keep" {
				t.Fatalf("configs after rejected import = %+v, err = %v", cfgs, cfgErr)
			}
			v, ok, getErr := st.GetSetting("theme")
			if getErr != nil || !ok || v != "dark" {
				t.Fatalf("setting after rejected import = (%q, %t, %v)", v, ok, getErr)
			}
			if _, exists, _ := st.GetSetting(uiStateSettingKey); exists {
				t.Fatalf("%s was persisted despite the rejected import", uiStateSettingKey)
			}
		})
	}
}

// TestSecFix06BackupAcceptsCleanUIStateEgress is the positive half of P1-1: the shapes the app
// itself writes (https endpoints, a socks5 proxy URL, a bracketed IPv6 authority, a cleared
// field, and a blob with no egress members at all) must still import.
func TestSecFix06BackupAcceptsCleanUIStateEgress(t *testing.T) {
	cases := []struct {
		name    string
		members []string
	}{
		{
			name: "https_endpoints_and_host_port_proxy",
			members: []string{
				`"epgDefaultURL":"https://epg.112114.xyz/"`,
				`"epgBackupURL1":"https://epg.112114.xyz/pp.xml.gz"`,
				`"subLLMBaseURL":"https://api.openai.com/v1"`,
				`"subMTranURL":"http://127.0.0.1:8989"`,
				`"subDeepLEndpoint":"https://api-free.deepl.com/v2/translate"`,
				`"customProxyAddr":"127.0.0.1:7890"`,
				`"customProxyType":"HTTP"`,
			},
		},
		{
			name: "socks5_proxy_url_and_bracketed_ipv6",
			members: []string{
				`"customProxyAddr":"socks5://[::1]:1080"`,
			},
		},
		{
			name: "cleared_and_absent_fields",
			members: []string{
				`"epgDefaultURL":""`,
				`"epgBackupURL2":"   "`,
				`"customProxyAddr":""`,
			},
		},
		{
			name:    "no_egress_members_at_all",
			members: []string{`"appearance":"深色"`, `"sidebarWidth":280`},
		},
		{
			name: "http_proxy_scheme_and_plain_hostname_proxy",
			members: []string{
				`"customProxyAddr":"proxy.example.com:3128"`,
				`"subLLMBaseURL":"http://llm.internal:8080/v1"`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := secSeedStore(t, ":memory:")
			blob := secUIState(tc.members...)
			raw := secMarshal(t, secPayload(map[string]string{
				uiStateSettingKey: blob,
				"theme":           "light",
			}))

			summary, err := st.ImportBackup(raw, BackupRestoreReplace)
			if err != nil {
				t.Fatalf("ImportBackup rejected a clean %s blob: %v", uiStateSettingKey, err)
			}
			if summary.Settings != 2 {
				t.Fatalf("restored %d settings, want 2", summary.Settings)
			}
			got, ok, getErr := st.GetSetting(uiStateSettingKey)
			if getErr != nil || !ok || got != blob {
				t.Fatalf("persisted %s = (%q, %t, %v), want the blob verbatim", uiStateSettingKey, got, ok, getErr)
			}
		})
	}
}

// TestSecFix06BackupBoundsSettingsCardinality covers the count/length half of P1-1: a backup
// with far more keys than production ever writes, an oversized key, or an oversized value must
// be rejected — and rejected by the cheap pre-scan when the shape allows it.
func TestSecFix06BackupBoundsSettingsCardinality(t *testing.T) {
	t.Run("too_many_settings", func(t *testing.T) {
		settings := make(map[string]string, maxBackupSettings+1)
		for i := 0; i <= maxBackupSettings; i++ {
			settings["synthetic.key."+strings.Repeat("k", i%7)+string(rune('a'+i%26))+string(rune('a'+i/26))] = "v"
		}
		if len(settings) <= maxBackupSettings {
			t.Fatalf("fixture built %d keys, need more than %d", len(settings), maxBackupSettings)
		}
		st := secSeedStore(t, ":memory:")
		_, err := st.ImportBackup(secMarshal(t, secPayload(settings)), BackupRestoreReplace)
		if err == nil || !strings.Contains(err.Error(), "备份设置数量超过上限") {
			t.Fatalf("ImportBackup error = %v, want the settings count limit", err)
		}
		if v, ok, _ := st.GetSetting("theme"); !ok || v != "dark" {
			t.Fatalf("store mutated by a rejected import: theme = %q, %t", v, ok)
		}
	})

	t.Run("key_too_long", func(t *testing.T) {
		key := strings.Repeat("k", maxBackupSettingKeyLen+1)
		st := secSeedStore(t, ":memory:")
		_, err := st.ImportBackup(secMarshal(t, secPayload(map[string]string{key: "v"})), BackupRestoreReplace)
		if err == nil || !strings.Contains(err.Error(), "键名过长") {
			t.Fatalf("ImportBackup error = %v, want the key length limit", err)
		}
	})

	t.Run("value_too_long", func(t *testing.T) {
		st := secSeedStore(t, ":memory:")
		_, err := st.ImportBackup(
			secMarshal(t, secPayload(map[string]string{"buffer": strings.Repeat("z", maxBackupSettingValueLen+1)})),
			BackupRestoreReplace,
		)
		if err == nil || !strings.Contains(err.Error(), "的值过大") {
			t.Fatalf("ImportBackup error = %v, want the value length limit", err)
		}
	})

	t.Run("key_with_control_chars", func(t *testing.T) {
		st := secSeedStore(t, ":memory:")
		_, err := st.ImportBackup(
			secMarshal(t, secPayload(map[string]string{"bad\nkey": "v"})),
			BackupRestoreReplace,
		)
		if err == nil || !strings.Contains(err.Error(), "包含控制字符") {
			t.Fatalf("ImportBackup error = %v, want the control-character rejection", err)
		}
	})

	t.Run("non_string_value_rejected_in_prescan", func(t *testing.T) {
		// The pre-scan runs on raw JSON, so a typed map could never express this; it must fail
		// there rather than after the settings section allocates.
		raw := `{"version":1,"exportedAt":"2026-03-01T00:00:00Z",` +
			`"settings":{"theme":12},"configs":[],"favorites":[],"userProxies":[]}`
		if err := validateBackupJSON([]byte(raw)); err == nil || !strings.Contains(err.Error(), "值必须是字符串") {
			t.Fatalf("validateBackupJSON error = %v, want a non-string value rejection", err)
		}
	})
}

// TestSecFix06BackupRejectsTokenFlood covers P1-2: a payload whose element count dwarfs any
// real backup must fail in the token pre-scan, before json.UnmarshalNoCopy materializes a
// decoded value per element. The fixture stays far under MaxBackupBytes, which is exactly the
// shape the byte budget alone cannot stop.
func TestSecFix06BackupRejectsTokenFlood(t *testing.T) {
	// One record whose object carries millions of distinct members: the collection counters
	// (records, channels) stay at their floor while the raw element count does not, and each
	// member is ~14 bytes, so the fixture lands far under MaxBackupBytes while unmarshaling it
	// would allocate a decoded value per member.
	const members = maxBackupJSONTokens/2 + 1024
	var b strings.Builder
	b.Grow(members * 14)
	b.WriteString(`{"configs":[],"favorites":[{`)
	for i := 0; i < members; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`"k`)
		b.WriteString(strconv.Itoa(i))
		b.WriteString(`":0`)
	}
	b.WriteString(`}],"userProxies":[]}`)
	flood := b.String()
	if len(flood) >= MaxBackupBytes {
		t.Fatalf("flood fixture is %d bytes, expected well under MaxBackupBytes (%d)", len(flood), MaxBackupBytes)
	}
	if err := validateBackupJSON([]byte(flood)); err == nil || !strings.Contains(err.Error(), "元素数量超过上限") {
		t.Fatalf("validateBackupJSON error = %v, want the token budget rejection", err)
	}

	// The byte-level entry point must surface the same failure rather than an allocation.
	if _, err := parseAndValidateBackup([]byte(flood)); err == nil || !strings.Contains(err.Error(), "元素数量超过上限") {
		t.Fatalf("parseAndValidateBackup error = %v, want the token budget rejection", err)
	}

	// A realistic small backup stays inside the budget: the pre-scan must not be trigger-happy.
	if err := validateBackupJSON(secMarshal(t, secPayload(map[string]string{"theme": "dark"}))); err != nil {
		t.Fatalf("validateBackupJSON rejected a normal backup: %v", err)
	}
}

// TestSecFix06SidecarPermissionsRetightenedMidSession covers P2-1: once SQLite has created
// -wal/-shm, widening them to 0644 (a permissive backup tool, an rsync preserving modes) must
// be undone by the next sensitive write instead of surviving until the next Open.
func TestSecFix06SidecarPermissionsRetightenedMidSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not enforced on Windows")
	}
	dbPath := filepath.Join(t.TempDir(), "kankan.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// Force the sidecars to exist, then widen exactly the way an external tool would.
	if err := st.SetSetting("ui_state_v1", `{"appearance":"深色"}`); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	widened := make([]string, 0, 2)
	for _, suffix := range []string{"-wal", "-shm"} {
		p := dbPath + suffix
		if _, statErr := os.Lstat(p); statErr != nil {
			t.Fatalf("expected %s to exist after the first write: %v", suffix, statErr)
		}
		if chmodErr := os.Chmod(p, 0o644); chmodErr != nil {
			t.Fatalf("Chmod %s 0644: %v", suffix, chmodErr)
		}
		widened = append(widened, p)
	}
	assertWide := func(t *testing.T, when string) {
		t.Helper()
		for _, p := range widened {
			info, statErr := os.Lstat(p)
			if statErr != nil {
				t.Fatalf("%s %s: %v", when, filepath.Base(p), statErr)
			}
			if perm := info.Mode().Perm(); perm != 0o644 {
				t.Fatalf("%s %s perm = %04o, want 0644 (fixture precondition)", when, filepath.Base(p), perm)
			}
		}
	}
	assertTight := func(t *testing.T, when string) {
		t.Helper()
		for _, p := range widened {
			info, statErr := os.Lstat(p)
			if statErr != nil {
				t.Fatalf("%s %s: %v", when, filepath.Base(p), statErr)
			}
			if perm := info.Mode().Perm(); perm&0o077 != 0 {
				t.Fatalf("%s %s perm = %04o, want 0600 (no group/other access)", when, filepath.Base(p), perm)
			}
		}
	}

	t.Run("set_setting", func(t *testing.T) {
		assertWide(t, "before SetSetting")
		if err := st.SetSetting("theme", "light"); err != nil {
			t.Fatalf("SetSetting: %v", err)
		}
		assertTight(t, "after SetSetting")
	})

	t.Run("save_user_proxy", func(t *testing.T) {
		for _, p := range widened {
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatalf("Chmod %s 0644: %v", filepath.Base(p), err)
			}
		}
		assertWide(t, "before SaveUserProxy")
		if _, err := st.SaveUserProxy(model.UserProxy{
			ID: "proxy-widen", Name: "代理", Type: "SOCKS5",
			Host: "10.0.0.5", Port: "1080", Username: "alice", Password: "password",
		}); err != nil {
			t.Fatalf("SaveUserProxy: %v", err)
		}
		assertTight(t, "after SaveUserProxy")
	})

	t.Run("save_config", func(t *testing.T) {
		for _, p := range widened {
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatalf("Chmod %s 0644: %v", filepath.Base(p), err)
			}
		}
		assertWide(t, "before SaveConfig")
		if err := st.SaveConfig(&model.Config{
			ID: "cfg-widen", Title: "配置", Type: model.ConfigTypeXtream,
			RemoteURL: "http://panel.example.com:8080", Username: "bob", Password: "password",
		}); err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}
		assertTight(t, "after SaveConfig")
	})

	// Bookmark writes persist full page URLs, including user:pass credentials and query
	// tokens, through the same lazily created WAL/SHM sidecars; they must retighten too.
	t.Run("upsert_browser_bookmark", func(t *testing.T) {
		for _, p := range widened {
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatalf("Chmod %s 0644: %v", filepath.Base(p), err)
			}
		}
		assertWide(t, "before UpsertBrowserBookmark")
		if _, err := st.UpsertBrowserBookmark(model.BrowserBookmark{
			URL: "https://alice:s3cret@iptv.example/watch?token=abc",
		}); err != nil {
			t.Fatalf("UpsertBrowserBookmark: %v", err)
		}
		assertTight(t, "after UpsertBrowserBookmark")
	})

	t.Run("remove_browser_bookmark", func(t *testing.T) {
		b, err := st.UpsertBrowserBookmark(model.BrowserBookmark{
			URL: "https://bob:hunter2@iptv.example/remove-me",
		})
		if err != nil {
			t.Fatalf("UpsertBrowserBookmark: %v", err)
		}
		for _, p := range widened {
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatalf("Chmod %s 0644: %v", filepath.Base(p), err)
			}
		}
		assertWide(t, "before RemoveBrowserBookmark")
		if err := st.RemoveBrowserBookmark(b.RecordID); err != nil {
			t.Fatalf("RemoveBrowserBookmark: %v", err)
		}
		assertTight(t, "after RemoveBrowserBookmark")
	})

	t.Run("remove_browser_bookmark_by_url", func(t *testing.T) {
		const target = "https://carol:hunter2@iptv.example/remove-by-url"
		if _, err := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: target}); err != nil {
			t.Fatalf("UpsertBrowserBookmark: %v", err)
		}
		for _, p := range widened {
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatalf("Chmod %s 0644: %v", filepath.Base(p), err)
			}
		}
		assertWide(t, "before RemoveBrowserBookmarkByURL")
		if err := st.RemoveBrowserBookmarkByURL(target); err != nil {
			t.Fatalf("RemoveBrowserBookmarkByURL: %v", err)
		}
		assertTight(t, "after RemoveBrowserBookmarkByURL")
	})

	t.Run("reorder_browser_bookmarks", func(t *testing.T) {
		first, err := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://dave:hunter2@iptv.example/reorder-1"})
		if err != nil {
			t.Fatalf("UpsertBrowserBookmark first: %v", err)
		}
		second, err := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://dave:hunter2@iptv.example/reorder-2"})
		if err != nil {
			t.Fatalf("UpsertBrowserBookmark second: %v", err)
		}
		for _, p := range widened {
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatalf("Chmod %s 0644: %v", filepath.Base(p), err)
			}
		}
		assertWide(t, "before ReorderBrowserBookmarks")
		if err := st.ReorderBrowserBookmarks([]string{second.RecordID, first.RecordID}); err != nil {
			t.Fatalf("ReorderBrowserBookmarks: %v", err)
		}
		assertTight(t, "after ReorderBrowserBookmarks")
	})

	t.Run("save_fusion_calibration", func(t *testing.T) {
		for _, p := range widened {
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatalf("Chmod %s 0644: %v", filepath.Base(p), err)
			}
		}
		assertWide(t, "before SaveFusionCalibration")
		if err := st.SaveFusionCalibration(model.FusionCalibration{ChannelKey: "cal-widen", VideoDelayMs: 20}); err != nil {
			t.Fatalf("SaveFusionCalibration: %v", err)
		}
		assertTight(t, "after SaveFusionCalibration")
	})

	for _, tc := range []struct {
		name, trigger string
		write         func() error
	}{
		{"bookmark insert", "BEFORE INSERT ON browser_bookmarks", func() error {
			_, err := st.UpsertBrowserBookmark(model.BrowserBookmark{URL: "https://example.test/abort"})
			return err
		}},
		{"bookmark reorder", "BEFORE UPDATE ON browser_bookmarks", func() error {
			return st.ReorderBrowserBookmarks([]string{"reorder-abort"})
		}},
		{"bookmark remove by ID", "BEFORE UPDATE ON browser_bookmarks", func() error {
			return st.RemoveBrowserBookmark("reorder-abort")
		}},
		{"bookmark remove by URL", "BEFORE UPDATE ON browser_bookmarks", func() error {
			return st.RemoveBrowserBookmarkByURL("https://example.test/reorder-abort")
		}},
		{"calibration save", "BEFORE INSERT ON fusion_calibration", func() error {
			return st.SaveFusionCalibration(model.FusionCalibration{ChannelKey: "abort"})
		}},
		{"calibration import", "BEFORE INSERT ON fusion_calibration", func() error {
			payload := secPayload(nil)
			payload.FusionCalibrations = []model.FusionCalibration{{ChannelKey: "abort"}}
			_, err := st.ImportBackup(secMarshal(t, payload), BackupRestoreMerge)
			return err
		}},
	} {
		t.Run(tc.name+" rollback", func(t *testing.T) {
			if _, err := st.UpsertBrowserBookmark(model.BrowserBookmark{
				RecordID: "reorder-abort", URL: "https://example.test/reorder-abort",
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.db.Exec("CREATE TRIGGER abort_sensitive " + tc.trigger +
				" BEGIN SELECT RAISE(ABORT, 'test sensitive write abort'); END"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := st.db.Exec("DROP TRIGGER abort_sensitive"); err != nil {
					t.Error(err)
				}
			})
			for _, p := range widened {
				if err := os.Chmod(p, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			assertWide(t, "before aborted write")
			if err := tc.write(); err == nil || !strings.Contains(err.Error(), "test sensitive write abort") {
				t.Fatalf("failed write returned %v, want trigger abort", err)
			}
			assertTight(t, "after aborted write")
		})
	}

	t.Run("import_backup", func(t *testing.T) {
		for _, p := range widened {
			if err := os.Chmod(p, 0o644); err != nil {
				t.Fatalf("Chmod %s 0644: %v", filepath.Base(p), err)
			}
		}
		assertWide(t, "before ImportBackup")
		raw := secMarshal(t, secPayload(map[string]string{
			uiStateSettingKey: `{"epgDefaultURL":"https://epg.112114.xyz/"}`,
		}))
		if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
			t.Fatalf("ImportBackup: %v", err)
		}
		assertTight(t, "after ImportBackup")
	})
}

// TestSecFix06SidecarTightenSkipsSymlinkAndInMemory checks the two safety properties of the
// sidecar helper: it never follows a symlink planted at the sidecar path, and it is a no-op for
// a store with no filesystem path.
func TestSecFix06SidecarTightenSkipsSymlinkAndInMemory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits and symlinks")
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "kankan.db")
	if err := os.WriteFile(dbPath, []byte("db"), 0o600); err != nil {
		t.Fatalf("WriteFile db: %v", err)
	}
	target := filepath.Join(dir, "outside.txt")
	if err := os.WriteFile(target, []byte("outside"), 0o644); err != nil {
		t.Fatalf("WriteFile target: %v", err)
	}
	if err := os.Symlink(target, dbPath+"-wal"); err != nil {
		t.Fatalf("Symlink -wal: %v", err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatalf("Chmod target: %v", err)
	}

	tightenSidecarPermissionsForPath(dbPath)

	info, err := os.Lstat(target)
	if err != nil {
		t.Fatalf("Lstat target: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Fatalf("symlink target perm = %04o, want 0644 (the helper must not follow links)", perm)
	}

	// In-memory and URI stores have no sidecar to tighten, and must not panic or touch the cwd.
	for _, s := range []*Store{nil, {inMemory: true}, {path: ":memory:"}, {path: "file:test.db?cache=shared"}} {
		s.tightenSidecarPermissions()
	}
}

func TestSecFix06BackupSettingAllowlist(t *testing.T) {
	st := secSeedStore(t, ":memory:")
	tests := []struct {
		name, key, value string
	}{
		{"external player", "external_player_path", "/opt/example/player"},
		{"whisper", "whisper_model_path", "/opt/example/model"},
		{"ffmpeg", "ffmpeg_bin", "/opt/example/ffmpeg"},
		{"custom proxy binary", "custom_proxy_binary", "/opt/example/proxy"},
		{"path as key", "../settings", "value"},
		{"unsupported setting value", "player.engine", "/opt/example/player"},
		{"loop through alternate case", uiStateSettingKey, `{"epgDefaultURL":"https://epg.example/","EPGDEFAULTURL":"file:///tmp/guide.xml"}`},
		{"duplicate escaped name", uiStateSettingKey, `{"appearance":"浅色","\u0061ppearance":"深色"}`},
		{"nested executable setting", uiStateSettingKey, `{"externalPlayerPath":"/opt/example/player"}`},
		{"path in player setting", uiStateSettingKey, `{"defaultPlayer":"../example/player"}`},
		{"binary name in player setting", uiStateSettingKey, `{"defaultPlayer":"player.exe"}`},
		{"encoded URL traversal", uiStateSettingKey, `{"epgDefaultURL":"https://epg.example/%2e%2e/guide.xml"}`},
		{"control-only proxy", uiStateSettingKey, `{"customProxyAddr":"\r\n"}`},
		{"invalid JSON suffix", uiStateSettingKey, `{}!`},
		{"ASR model path", channelASRSettingKey, `{"channel-key":"../models/example"}`},
		{"invalid audio index", channelAudioSettingKey, `{"channel-key":-1}`},
		{"quick play local URL", quickPlaySettingKey, `[{"url":"file:///tmp/video.mp4"}]`},
		{"quick play proxy path", quickPlaySettingKey, `[{"url":"https://media.example/live","httpProxy":"proxy.example:8080/bin/proxy"}]`},
		{"local video traversal", localVideoSettingKey, `[{"path":"/tmp/../video.mp4"}]`},
		{"quick play history count", quickPlaySettingKey, "[" + strings.Repeat(`{"url":"https://media.example/live"},`, 30) + "{}]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := secPayload(map[string]string{tt.key: tt.value})
			if _, err := st.ImportBackup(secMarshal(t, payload), BackupRestoreReplace); err == nil {
				t.Fatal("restore accepted an invalid setting")
			}
			if got, ok, err := st.GetSetting("theme"); err != nil || !ok || got != "dark" {
				t.Fatalf("replace changed the store after rejection: (%q, %t, %v)", got, ok, err)
			}
		})
	}
}

func TestSecFix06BackupRoundTripsSupportedSettings(t *testing.T) {
	st := secSeedStore(t, ":memory:")
	settings := map[string]string{
		uiStateSettingKey:      `{"defaultPlayer":"自动","customHTTPHeaders":"X-Test: one\r\nX-Demo: two","subLLMModel":"org/model","subLLMKey":"/token"}`,
		quickPlaySettingKey:    `[{"id":"qp-one","name":"Live","url":"https://media.example/live","fingerprint":"https://media.example/live\u0000\u0000\u0000"}]`,
		localVideoSettingKey:   `[{"name":"Video","path":"C:\\Media\\Video.mp4","fileSizeBytes":1024,"lastPlaybackPosition":1.2}]`,
		channelASRSettingKey:   `{"channel-key":"english"}`,
		channelAudioSettingKey: `{"channel-key":2}`,
	}
	if err := st.SetSetting("external_player_path", "/opt/example/player"); err != nil {
		t.Fatal(err)
	}
	for key, value := range settings {
		if err := st.SetSetting(key, value); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "external_player_path") {
		t.Fatal("export included an unsupported setting key")
	}
	if _, err := st.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	for key, want := range settings {
		if got, ok, err := st.GetSetting(key); err != nil || !ok || got != want {
			t.Fatalf("setting %s did not round trip: ok=%t, err=%v", key, ok, err)
		}
	}
}

func TestSecFix06BackupRejectsRemoteLocalMedia(t *testing.T) {
	st := secSeedStore(t, ":memory:")
	const media = "https://media.example/live.m3u8"
	tests := []struct {
		name    string
		kind    model.ConfigType
		channel model.Channel
		last    bool
		recent  bool
	}{
		{"remote file URL", model.ConfigTypeRemote, model.Channel{model.KeyURL: "FILE:///tmp/video.mp4"}, false, false},
		{"Xtream bare Unix path", model.ConfigTypeXtream, model.Channel{model.KeyURL: "/tmp/video.mp4", model.KeyStreamID: "42"}, false, false},
		{"Stalker Windows path", model.ConfigTypeStalker, model.Channel{model.KeyURL: `C:\Media\Video.mp4`, model.KeyStalkerCmd: "ffrt http://stalker.example/ch/42"}, false, false},
		{"scheme-relative path", model.ConfigTypeRemote, model.Channel{model.KeyURL: "//media.example/share/video.mp4"}, false, false},
		{"fusion video", model.ConfigTypeRemote, model.Channel{model.KeyURL: media, model.KeyFusionVideo: "file:///tmp/video.mp4", model.KeyFusionAudio: media}, false, false},
		{"fusion audio", model.ConfigTypeXtream, model.Channel{model.KeyURL: media, model.KeyFusionAudio: "/tmp/audio.aac"}, false, false},
		{"last-play snapshot", model.ConfigTypeStalker, model.Channel{model.KeyURL: "file:///tmp/video.mp4"}, true, false},
		{"recent snapshot", model.ConfigTypeRemote, model.Channel{model.KeyURL: "file:///tmp/video.mp4"}, false, true},
		{"sub-route", model.ConfigTypeMerge, model.Channel{model.KeyURL: media, model.KeySubChannels: `[{"url":"file:///tmp/video.mp4"}]`}, false, false},
		{"local type with remote URL", model.ConfigTypeLocal, model.Channel{model.KeyURL: "/tmp/video.mp4"}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := secPayload(nil)
			cfg := &model.Config{ID: "import", Title: "Import", Type: tt.kind, RemoteURL: "https://source.example/playlist"}
			payload.Configs = []*model.Config{cfg}
			switch {
			case tt.last:
				cfg.LastPlay = tt.channel
			case tt.recent:
				payload.RecentlyPlayed = []model.RecentlyPlay{{ConfigID: cfg.ID, Channel: tt.channel}}
			default:
				cfg.Channels = []model.Channel{tt.channel}
			}
			if _, err := st.ImportBackup(secMarshal(t, payload), BackupRestoreReplace); err == nil {
				t.Fatal("restore accepted a local address for a remote channel")
			}
			cfgs, err := st.ListConfigs()
			if err != nil || len(cfgs) != 1 || cfgs[0].ID != "cfg-keep" {
				t.Fatalf("replace changed the configs after rejection: len=%d, err=%v", len(cfgs), err)
			}
		})
	}
}

func TestSecFix06BackupPreservesSupportedStreams(t *testing.T) {
	st := secSeedStore(t, ":memory:")
	payload := secPayload(nil)
	local := model.Channel{model.KeyURL: "file:///tmp/video%20sample.mp4"}
	payload.Configs = []*model.Config{
		{ID: "local", Title: "Local", Type: model.ConfigTypeLocal, Channels: []model.Channel{
			local, {model.KeyURL: `C:\Media\Video.mp4`},
		}, LastPlay: local},
		{ID: "stalker", Title: "Stalker", Type: model.ConfigTypeStalker, Channels: []model.Channel{
			{model.KeyStalkerCmd: "ffrt http://stalker.example/ch/42"},
		}},
		{ID: "xtream", Title: "Xtream", Type: model.ConfigTypeXtream, Channels: []model.Channel{
			{model.KeyStreamID: "42"},
		}},
		{ID: "remote", Title: "Remote", Type: model.ConfigTypeRemote, Channels: []model.Channel{
			{model.KeyIsFusion: "1", model.KeyFusionVideo: "rtsp://media.example/video", model.KeyFusionAudio: "https://media.example/audio"},
			{model.KeyURL: "https://media.example/live", model.KeySubChannels: `[{"url":"rtsp://media.example/alternate"}]`},
		}},
	}
	payload.RecentlyPlayed = []model.RecentlyPlay{{ConfigID: "local", Channel: local}}
	summary, err := st.ImportBackup(secMarshal(t, payload), BackupRestoreReplace)
	if err != nil || summary.Configs != len(payload.Configs) || summary.RecentlyPlayed != 1 {
		t.Fatalf("restore = %+v, %v", summary, err)
	}
	cfg, err := st.GetConfig("local")
	if err != nil || len(cfg.Channels) != 2 || cfg.LastPlay.URL() != local.URL() {
		t.Fatalf("local routes did not round trip: %v, %v", cfg, err)
	}
}

func TestSecFix06BackupPreflightBounds(t *testing.T) {
	var channelFields strings.Builder
	for i := 0; i <= maxBackupRouteKeys; i++ {
		channelFields.WriteString(`"field` + strconv.Itoa(i) + `":"value",`)
	}
	cases := []struct{ raw, want string }{
		{`{"configs":[` + strings.Repeat("{},", maxBackupConfigs) + `{}]}`, "配置数量超过上限"},
		{`{"configs":[{"URLTvgs":[` + strings.Repeat(`"https://epg.example/",`, maxBackupEPGURLs) + `"https://epg.example/"]}]}`, "EPG 地址数量超过上限"},
		{`{"recentlyPlayed":[{"channel":{"url":"` + strings.Repeat("x", maxBackupStringLen+1) + `"}}]}`, "字符串过长"},
		{`{"userProxies":[{"name":"` + strings.Repeat(`\u0061`, maxBackupStringLen+1) + `"}]}`, "字符串过长"},
		{`{"configs":[{"seq":` + strings.Repeat("1", 129) + `}]}`, "数字过长"},
		{`{"settings":{"theme":[]}}`, "值必须是字符串"},
		{`{"configs":[{"channels":[{` + strings.TrimSuffix(channelFields.String(), ",") + `}]}]}`, "频道字段数量超过上限"},
	}
	for _, tt := range cases {
		t.Run(tt.want, func(t *testing.T) {
			if err := validateBackupJSON([]byte(tt.raw)); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("preflight error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestSecFix06StoreRejectsDatabaseSymlinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX symlinks and permission bits")
	}
	for _, name := range []string{"directory", "database", "-wal", "-shm", "-journal"} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, "data")
			targetDir := filepath.Join(base, "outside")
			if err := os.Mkdir(targetDir, 0o755); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(targetDir, "target")
			if err := os.WriteFile(target, []byte("untouched"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(target, 0o644); err != nil {
				t.Fatal(err)
			}
			dbPath := filepath.Join(dir, "app.db")
			if name == "directory" {
				if err := os.Symlink(targetDir, dir); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				link := dbPath
				if name != "database" {
					link += name
				}
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			}
			if st, err := Open(dbPath); err == nil {
				_ = st.Close()
				t.Fatal("opened a database with a symlink in its private files")
			}
			info, err := os.Stat(target)
			if err != nil || info.Mode().Perm() != 0o644 {
				t.Fatalf("symlink target permissions changed: %v, %v", info, err)
			}
			data, err := os.ReadFile(target)
			if err != nil || string(data) != "untouched" {
				t.Fatalf("symlink target contents changed: %q, %v", data, err)
			}
			if _, err := os.Stat(filepath.Join(targetDir, "app.db")); !os.IsNotExist(err) {
				t.Fatalf("database was created through symlink: %v", err)
			}
		})
	}
}

func TestSecFix06StoreRetightensAtOpenAndCheckpoint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX permission bits")
	}
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "app.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	assertMode := func(path string, want os.FileMode) {
		t.Helper()
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode().Perm() != want {
			t.Fatalf("mode of %s = %v, %v, want %04o", filepath.Base(path), fi, err, want)
		}
	}
	assertMode(dir, 0o700)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		assertMode(dbPath+suffix, 0o600)
		if err := os.Chmod(dbPath+suffix, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	assertMode(dir, 0o700)
	assertMode(dbPath, 0o600)
}

func TestSecFix06StoreRejectsSQLiteURIs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	if st, err := Open("file:" + filepath.ToSlash(path) + "?mode=rwc"); err == nil {
		_ = st.Close()
		t.Fatal("SQLite URI bypassed private path handling")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("SQLite URI created a database: %v", err)
	}
}

func TestSecFix06BackupErrorsRedactInput(t *testing.T) {
	const secret = "SEC_FIX_TEST_CREDENTIAL"
	tests := []BackupPayload{secPayload(nil), secPayload(nil)}
	tests[0].UserProxies = []model.UserProxy{{Type: "HTTP", Host: "http://user:" + secret + "@proxy.example"}}
	tests[1].BrowserBookmarks = []model.BrowserBookmark{{URL: "https://user:" + secret + "@example.org/%ZZ"}}
	for _, payload := range tests {
		if _, err := parseAndValidateBackup(secMarshal(t, payload)); err == nil || strings.Contains(err.Error(), secret) {
			t.Fatal("expected a redacted rejection")
		}
	}
}

// secChannelBackup builds a schema-complete backup carrying a single remote config whose one
// channel is described by the given members, so the channel-field tests below stay readable.
func secChannelBackup(members model.Channel) BackupPayload {
	ch := model.Channel{model.KeyName: "频道甲", model.KeyURL: "https://media.example/live.m3u8"}
	for k, v := range members {
		ch[k] = v
	}
	payload := secPayload(nil)
	payload.Configs = []*model.Config{{
		ID:        "cfg-import",
		Title:     "导入配置",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://source.example/playlist.m3u",
		Channels:  []model.Channel{ch},
	}}
	return payload
}

// TestSecHardeningBackupRejectsChannelEgressFields covers the channel-level half of the backup
// audit: catchup-source, tvg-logo, http-proxy and socks5-proxy all reach an outbound fetch, so a
// remote config may not restore a local path or a file-reading pseudo-protocol into them.
func TestSecHardeningBackupRejectsChannelEgressFields(t *testing.T) {
	cases := []struct {
		name    string
		channel model.Channel
		want    string
	}{
		{
			name:    "tvg_logo_file_scheme",
			channel: model.Channel{model.KeyTvgLogo: "file:///etc/passwd"},
			want:    "不支持的 URL 协议",
		},
		{
			name:    "tvg_logo_local_path",
			channel: model.Channel{model.KeyTvgLogo: "/etc/passwd"},
			want:    "必须是 http:// 或 https:// 地址",
		},
		{
			name:    "tvg_logo_windows_path",
			channel: model.Channel{model.KeyTvgLogo: `C:\Windows\win.ini`},
			want:    "的地址无效",
		},
		{
			name:    "tvg_logo_protocol_relative_loopback",
			channel: model.Channel{model.KeyTvgLogo: "//127.0.0.1/logo.png"},
			want:    "必须是 http:// 或 https:// 地址",
		},
		{
			name:    "tvg_logo_protocol_relative_link_local",
			channel: model.Channel{model.KeyTvgLogo: "//169.254.169.254/logo.png"},
			want:    "必须是 http:// 或 https:// 地址",
		},
		{
			name:    "catchup_source_subfile",
			channel: model.Channel{model.KeyCatchupSource: "subfile,,:/etc/passwd"},
			want:    "不支持的 URL 协议",
		},
		{
			name:    "catchup_source_concat",
			channel: model.Channel{model.KeyCatchupSource: "concat:/etc/passwd"},
			want:    "不支持的 URL 协议",
		},
		{
			name:    "catchup_source_file_scheme",
			channel: model.Channel{model.KeyCatchupSource: "FILE:///etc/passwd"},
			want:    "不支持的 URL 协议",
		},
		{
			name:    "catchup_source_absolute_path",
			channel: model.Channel{model.KeyCatchupSource: "/etc/passwd"},
			want:    "本地路径",
		},
		{
			name:    "catchup_source_backslash",
			channel: model.Channel{model.KeyCatchupSource: `C:\temp\x.bin`},
			want:    "地址无效",
		},
		{
			name:    "catchup_source_control_chars",
			channel: model.Channel{model.KeyCatchupSource: "?start=1\r\nX-Evil: 1"},
			want:    "包含控制字符",
		},
		{
			name:    "catchup_source_unsupported_scheme",
			channel: model.Channel{model.KeyCatchupSource: "ftp://files.example/a.ts"},
			want:    "地址无效",
		},
		{
			name:    "http_proxy_local_path",
			channel: model.Channel{model.KeyHTTPProxy: "/etc/passwd"},
			want:    "代理地址无效",
		},
		{
			name:    "http_proxy_file_scheme",
			channel: model.Channel{model.KeyHTTPProxy: "file:///etc/passwd"},
			want:    "代理地址无效",
		},
		{
			name:    "http_proxy_with_path",
			channel: model.Channel{model.KeyHTTPProxy: "10.0.0.1:8080/sneaky"},
			want:    "只能包含主机与端口",
		},
		{
			name:    "socks5_proxy_file_scheme",
			channel: model.Channel{model.KeySOCKS5Proxy: "file:///etc/passwd"},
			want:    "代理地址无效",
		},
		{
			name:    "socks5_proxy_bad_scheme",
			channel: model.Channel{model.KeySOCKS5Proxy: "ftp://10.0.0.1:1080"},
			want:    "不支持的代理协议",
		},
		{
			name:    "socks5_proxy_bad_port",
			channel: model.Channel{model.KeySOCKS5Proxy: "10.0.0.1:70000"},
			want:    "代理端口无效",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := secSeedStore(t, ":memory:")
			_, err := st.ImportBackup(secMarshal(t, secChannelBackup(tc.channel)), BackupRestoreReplace)
			if err == nil {
				t.Fatalf("ImportBackup accepted a malicious channel: %v", tc.channel)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ImportBackup error = %v, want it to mention %q", err, tc.want)
			}
			// The replace restore must have been refused before touching any table.
			cfgs, cfgErr := st.ListConfigs()
			if cfgErr != nil || len(cfgs) != 1 || cfgs[0].ID != "cfg-keep" {
				t.Fatalf("configs after rejected import = %+v, err = %v", cfgs, cfgErr)
			}
		})
	}
}

// TestSecHardeningBackupAcceptsLegitimateChannelEgressFields is the positive half: the shapes the
// app itself writes (a playseek template, a relative path suffix, an absolute archive stream, an
// https logo, and host:port proxies) must keep importing for a remote config.
func TestSecHardeningBackupAcceptsLegitimateChannelEgressFields(t *testing.T) {
	cases := []struct {
		name    string
		channel model.Channel
	}{
		{
			name: "playseek_template_and_cdn_logo",
			channel: model.Channel{
				model.KeyCatchupSource: "?playseek=${(b)yyyyMMddHHmmss}-${(e)yyyyMMddHHmmss}",
				model.KeyTvgLogo:       "https://cdn.example/logo.png",
				model.KeyHTTPProxy:     "127.0.0.1:7890",
				model.KeySOCKS5Proxy:   "socks5://127.0.0.1:1080",
			},
		},
		{
			name: "bare_expansion_and_ampersand_suffix",
			channel: model.Channel{
				model.KeyCatchupSource: "${(b)yyyyMMddHHmmss}",
				model.KeyTvgLogo:       "http://logo.example/a.png?w=64&h=64",
			},
		},
		{
			name: "relative_path_and_absolute_archive_stream",
			channel: model.Channel{
				model.KeyCatchupSource: "/timeshift/play.mp4",
			},
		},
		{
			name: "absolute_archive_url",
			channel: model.Channel{
				model.KeyCatchupSource: "https://archive.example/vod.m3u8?utc={utc}&utcend={utcend}",
				model.KeyHTTPProxy:     "http://proxy.example:3128",
			},
		},
		{
			name: "empty_and_cleared_fields",
			channel: model.Channel{
				model.KeyCatchupSource: "",
				model.KeyTvgLogo:       "   ",
				model.KeyHTTPProxy:     "",
				model.KeySOCKS5Proxy:   "",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := secSeedStore(t, ":memory:")
			summary, err := st.ImportBackup(secMarshal(t, secChannelBackup(tc.channel)), BackupRestoreReplace)
			if err != nil {
				t.Fatalf("ImportBackup rejected legitimate channel fields (%v): %v", tc.channel, err)
			}
			if summary.Configs != 1 {
				t.Fatalf("restored %d configs, want 1", summary.Configs)
			}
			cfg, err := st.GetConfig("cfg-import")
			if err != nil {
				t.Fatalf("GetConfig: %v", err)
			}
			if len(cfg.Channels) != 1 {
				t.Fatalf("restored %d channels, want 1", len(cfg.Channels))
			}
		})
	}
}

// TestSecHardeningBackupAcceptsLocalChannelFieldsInLocalConfig covers the allowLocal half: a
// paved local config may still reference local artwork and a local catchup target.
func TestSecHardeningBackupAcceptsLocalChannelFieldsInLocalConfig(t *testing.T) {
	st := secSeedStore(t, ":memory:")
	payload := secPayload(nil)
	payload.Configs = []*model.Config{{
		ID:    "cfg-local",
		Title: "本地配置",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{{
			model.KeyURL:           "file:///tmp/video.mp4",
			model.KeyTvgLogo:       "file:///tmp/logo.png",
			model.KeyCatchupSource: "file:///tmp/archive.mp4",
		}},
	}}
	if _, err := st.ImportBackup(secMarshal(t, payload), BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup rejected a local config's local channel fields: %v", err)
	}
	cfg, err := st.GetConfig("cfg-local")
	if err != nil || len(cfg.Channels) != 1 {
		t.Fatalf("local config did not round trip: %v, %v", cfg, err)
	}
}

func TestSecHardeningBackupRoundTripsAuthenticatedChannelProxies(t *testing.T) {
	fixture := "sample@credential"
	fields := model.Channel{
		model.KeyHTTPProxy:   "https://" + url.UserPassword("alice", fixture).String() + "@proxy.example:3128",
		model.KeySOCKS5Proxy: "socks5h://" + url.UserPassword("bob", fixture).String() + "@[::1]:1080",
	}
	src := secSeedStore(t, ":memory:")
	if err := src.SaveConfig(secChannelBackup(fields).Configs[0]); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	dst := secSeedStore(t, ":memory:")
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup: %v", err)
	}
	cfg, err := dst.GetConfig("cfg-import")
	if err != nil || len(cfg.Channels) != 1 {
		t.Fatalf("expected one restored channel, error = %v", err)
	}
	for key, want := range fields {
		if cfg.Channels[0][key] != want {
			t.Errorf("restore changed the authenticated %s", key)
		}
	}
}

func TestSecHardeningBackupRollsBackSQLiteNoMem(t *testing.T) {
	st := secSeedStore(t, ":memory:")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := st.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = conn.Raw(func(raw any) error {
		return raw.(sqliteDriver.Conn).Raw().CreateFunction("backup_test_nomem", 0, sqlite3.INNOCUOUS,
			func(ctx sqlite3.Context, _ ...sqlite3.Value) { ctx.ResultError(sqlite3.NOMEM) })
	})
	closeErr := conn.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("register test function: %v, close: %v", err, closeErr)
	}
	if _, err := st.db.ExecContext(ctx, "CREATE TRIGGER backup_test_fail BEFORE INSERT ON kv_settings "+
		"BEGIN SELECT backup_test_nomem(); END"); err != nil {
		t.Fatal(err)
	}
	payload := secChannelBackup(nil)
	payload.Settings["theme"] = "light"
	if summary, err := st.ImportBackup(secMarshal(t, payload), BackupRestoreReplace); err == nil ||
		!strings.Contains(err.Error(), "backup import aborted: sqlite3: out of memory") || summary != (BackupRestoreSummary{}) {
		t.Fatalf("ImportBackup = %+v, %v, want a recovered SQLite NOMEM panic", summary, err)
	}
	var id string
	var count int
	if err := st.db.QueryRowContext(ctx, "SELECT COUNT(*), MIN(id) FROM configs").Scan(&count, &id); err != nil ||
		count != 1 || id != "cfg-keep" {
		t.Fatalf("configs after rollback = %d, first ID %q, error = %v", count, id, err)
	}
}

// TestSecHardeningBackupRejectsChannelOOMBomb covers the WASM-heap half of the audit: a backup
// that stays under MaxBackupBytes can still decode into enough channel records to abort the
// process. The restore must refuse it with a normal error, before opening a transaction.
func TestSecHardeningBackupRejectsChannelOOMBomb(t *testing.T) {
	t.Run("too_many_total_channels", func(t *testing.T) {
		// Split the channels across configs and keep the payload under MaxBackupBytes.
		var b strings.Builder
		b.WriteString(`{"version":1,"exportedAt":"2026-03-01T00:00:00Z","settings":{},`)
		b.WriteString(`"configs":[`)
		const perConfig = 5000
		written := 0
		for written <= maxBackupTotalChannels {
			if written > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"id":"cfg-` + strconv.Itoa(written) + `","title":"批量","configType":"remote",`)
			b.WriteString(`"remoteUrl":"https://source.example/list.m3u","channels":[`)
			for i := 0; i < perConfig; i++ {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(`{"url":"https://media.example/` + strconv.Itoa(written+i) + `.m3u8"}`)
			}
			b.WriteString(`]}`)
			written += perConfig
		}
		b.WriteString(`],"favorites":[],"userProxies":[]}`)
		raw := []byte(b.String())
		if len(raw) >= MaxBackupBytes {
			t.Fatalf("fixture is %d bytes, expected well under MaxBackupBytes (%d)", len(raw), MaxBackupBytes)
		}
		if _, err := parseAndValidateBackup(raw); err == nil || !strings.Contains(err.Error(), "备份频道数量超过上限") {
			t.Fatalf("parseAndValidateBackup error = %v, want the total channel budget rejection", err)
		}

		st := secSeedStore(t, ":memory:")
		_, err := st.ImportBackup(raw, BackupRestoreReplace)
		if err == nil || !strings.Contains(err.Error(), "备份频道数量超过上限") {
			t.Fatalf("ImportBackup error = %v, want the total channel budget rejection", err)
		}
		cfgs, cfgErr := st.ListConfigs()
		if cfgErr != nil || len(cfgs) != 1 || cfgs[0].ID != "cfg-keep" {
			t.Fatalf("configs after rejected import = %+v, err = %v", cfgs, cfgErr)
		}
	})

	t.Run("too_much_channel_payload", func(t *testing.T) {
		// Few channels, each padded close to the per-string limit, so the count stays within the
		// record budget while the marshaled payload exceeds the byte budget.
		pad := strings.Repeat("x", maxBackupStringLen-256)
		payload := secPayload(nil)
		cfg := &model.Config{
			ID:        "cfg-fat",
			Title:     "巨型配置",
			Type:      model.ConfigTypeRemote,
			RemoteURL: "https://source.example/playlist.m3u",
		}
		// 400 channels x 3 padded strings of ~64 KiB each is ~76 MiB of channel payload: under
		// MaxBackupBytes but well past maxBackupChannelPayloadBytes.
		for i := 0; i < 400; i++ {
			cfg.Channels = append(cfg.Channels, model.Channel{
				model.KeyURL:          "https://media.example/" + strconv.Itoa(i) + ".m3u8",
				model.KeyTvgName:      pad,
				model.KeyTvgCountry:   pad,
				model.KeyHTTPReferrer: pad,
			})
		}
		payload.Configs = []*model.Config{cfg}
		raw := secMarshal(t, payload)
		if len(raw) >= MaxBackupBytes {
			t.Fatalf("fixture is %d bytes, expected well under MaxBackupBytes (%d)", len(raw), MaxBackupBytes)
		}
		if _, err := parseAndValidateBackup(raw); err == nil || !strings.Contains(err.Error(), "备份频道数据超过上限") {
			t.Fatalf("parseAndValidateBackup error = %v, want the channel payload budget rejection", err)
		}

		st := secSeedStore(t, ":memory:")
		if _, err := st.ImportBackup(raw, BackupRestoreReplace); err == nil || !strings.Contains(err.Error(), "备份频道数据超过上限") {
			t.Fatalf("ImportBackup error = %v, want the channel payload budget rejection", err)
		}
		cfgs, cfgErr := st.ListConfigs()
		if cfgErr != nil || len(cfgs) != 1 || cfgs[0].ID != "cfg-keep" {
			t.Fatalf("configs after rejected import = %+v, err = %v", cfgs, cfgErr)
		}
	})
}
