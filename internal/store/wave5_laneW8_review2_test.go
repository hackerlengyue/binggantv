package store

import (
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
)

// TestWave5ObjectValuedChannelsDoNotGrantTokenExemption covers Review #2 finding 2: only an
// object entered directly as an element of a "channels" array is a channel snapshot. Nested
// objects inside an object-valued "channels" member must stay on the baseline token budget, so
// a payload that hides millions of field tokens there is rejected in the pre-scan.
func TestWave5ObjectValuedChannelsDoNotGrantTokenExemption(t *testing.T) {
	const (
		nestedObjects = 16_000
		fieldsPer     = 128
	)
	var b strings.Builder
	b.Grow(nestedObjects*fieldsPer*5 + 1024)
	b.WriteString(`{"configs":[{"channels":{`)
	for i := 0; i < nestedObjects; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`"k`)
		b.WriteString(strconv.Itoa(i))
		b.WriteString(`":{`)
		for f := 0; f < fieldsPer; f++ {
			if f > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`"f`)
			b.WriteString(strconv.Itoa(f))
			b.WriteString(`":""`)
		}
		b.WriteString(`}`)
	}
	b.WriteString(`}}]}`)
	err := validateBackupJSON([]byte(b.String()))
	if err == nil || !strings.Contains(err.Error(), "元素数量超过上限") {
		t.Fatalf("object-valued channels flood = %v, want the baseline token budget rejection", err)
	}

	// The same field shape inside a real channels array is a recognized channel snapshot and
	// remains exempt from the baseline budget (its own channel-count limits still apply).
	var ok strings.Builder
	ok.WriteString(`{"configs":[{"channels":[{`)
	for f := 0; f < 120; f++ {
		if f > 0 {
			ok.WriteByte(',')
		}
		ok.WriteString(`"f`)
		ok.WriteString(strconv.Itoa(f))
		ok.WriteString(`":""`)
	}
	ok.WriteString(`}]}]}`)
	if err := validateBackupJSON([]byte(ok.String())); err != nil {
		t.Fatalf("real channel snapshot rejected: %v", err)
	}
}

// TestWave5SettingsRevisionSharedAcrossHandles covers Review #2 findings 3 and 10: the
// settings revision lives in SQLite, so a second Store handle's proxy deletion invalidates a
// snapshot captured by the first handle, and every settings mutation advances it inside the
// same transaction as the write.
func TestWave5SettingsRevisionSharedAcrossHandles(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "settings.db")
	a, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	proxy, err := a.SaveUserProxy(model.UserProxy{ID: "proxy-shared", Type: "HTTP", Host: "127.0.0.1", Port: "8080"})
	if err != nil {
		t.Fatal(err)
	}
	blob := `{"selectProxyID":"` + proxy.ID + `","useCustomProxy":true,"customProxyAddr":"` + proxy.URLString() + `","sidebarWidth":300}`
	if err := a.SetSetting(uiStateSettingKey, blob); err != nil {
		t.Fatal(err)
	}
	before := a.SettingsVersion()
	if before == 0 {
		t.Fatal("settings revision did not advance on SetSetting")
	}
	if got := b.SettingsVersion(); got != before {
		t.Fatalf("second handle revision = %d, want the persisted %d", got, before)
	}

	if err := b.DeleteUserProxy(proxy.ID); err != nil {
		t.Fatal(err)
	}
	afterDelete := a.SettingsVersion()
	if afterDelete <= before {
		t.Fatalf("revision did not advance across handles: before=%d after=%d", before, afterDelete)
	}

	stale := `{"selectProxyID":"` + proxy.ID + `","useCustomProxy":true,"customProxyAddr":"` + proxy.URLString() + `","sidebarWidth":420}`
	cur, err := a.SaveUIStateIfCurrent(before, stale)
	if !errors.Is(err, ErrSettingsConflict) {
		t.Fatalf("SaveUIStateIfCurrent with a pre-deletion revision = %d, %v; want ErrSettingsConflict", cur, err)
	}
	if cur != afterDelete {
		t.Fatalf("conflict reported revision %d, want %d", cur, afterDelete)
	}
	persisted, ok, err := a.GetSetting(uiStateSettingKey)
	if err != nil || !ok {
		t.Fatalf("settings after conflict = %q, %v, %v", persisted, ok, err)
	}
	if strings.Contains(persisted, proxy.ID) {
		t.Fatalf("stale save resurrected the deleted proxy selection: %s", persisted)
	}

	// The current revision still succeeds and advances again.
	next, err := b.SaveUIStateIfCurrent(afterDelete, `{"appearance":"浅色"}`)
	if err != nil || next <= afterDelete {
		t.Fatalf("SaveUIStateIfCurrent(current) = %d, %v; want > %d", next, err, afterDelete)
	}
	if got := a.SettingsVersion(); got != next {
		t.Fatalf("revision after successful save = %d, want %d", got, next)
	}
}

// TestWave5RestoreClearsProxySelectionAbsentFromCatalogue covers Review #2 finding 4: a restore
// must not persist a global proxy selection whose named proxy is missing from the restored
// user_proxies table.
func TestWave5RestoreClearsProxySelectionAbsentFromCatalogue(t *testing.T) {
	settingsBlob := `{"selectProxyID":"proxy-ghost","useCustomProxy":true,"customProxyAddr":"http://127.0.0.1:8080","appearance":"深色"}`
	payload := BackupPayload{
		Version:            currentBackupVersion,
		ExportedAt:         time.Now().UTC(),
		Settings:           map[string]string{uiStateSettingKey: settingsBlob},
		Configs:            []*model.Config{},
		Favorites:          []model.Favorite{},
		UserProxies:        []model.UserProxy{},
		FusionCalibrations: nil,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("restore with dangling proxy selection = %v", err)
	}
	got, ok, err := st.GetSetting(uiStateSettingKey)
	if err != nil || !ok {
		t.Fatalf("restored settings = %q, %v, %v", got, ok, err)
	}
	var probe struct {
		SelectProxyID   string `json:"selectProxyID"`
		UseCustomProxy  bool   `json:"useCustomProxy"`
		CustomProxyAddr string `json:"customProxyAddr"`
		Appearance      string `json:"appearance"`
	}
	if err := json.Unmarshal([]byte(got), &probe); err != nil {
		t.Fatalf("restored settings are not JSON: %q, %v", got, err)
	}
	if probe.SelectProxyID != "" || probe.UseCustomProxy || probe.CustomProxyAddr != "" {
		t.Fatalf("dangling proxy selection survived restore: %+v (%s)", probe, got)
	}
	if probe.Appearance != "深色" {
		t.Fatalf("unrelated restored member lost: %+v (%s)", probe, got)
	}

	// A selection that names a restored proxy is preserved.
	proxy := model.UserProxy{ID: "proxy-live", Type: "HTTP", Host: "127.0.0.1", Port: "8081"}
	kept := `{"selectProxyID":"` + proxy.ID + `","useCustomProxy":true,"customProxyAddr":"` + proxy.URLString() + `"}`
	payload.Settings = map[string]string{uiStateSettingKey: kept}
	payload.UserProxies = []model.UserProxy{proxy}
	raw, err = json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	other, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	got, _, err = other.GetSetting(uiStateSettingKey)
	if err != nil || !strings.Contains(got, proxy.ID) {
		t.Fatalf("valid restored proxy selection lost: %q, %v", got, err)
	}
}

// TestWave5MergeRestorePreservesDistinctLegacyFavorite covers Review #2 finding 5: merging a
// canonical favorite must not overwrite a different legacy favorite that happens to occupy the
// same obsolete SQL key.
func TestWave5MergeRestorePreservesDistinctLegacyFavorite(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	plain := model.Channel{model.KeyName: "News", model.KeyURL: "https://example.com/live.m3u8"}
	headerCh := plain.Clone()
	headerCh[model.KeyHTTPHeader] = "X-Token="
	plainKey := plain.Clone().RecomputeKey()
	headerKey := headerCh.Clone().RecomputeKey()
	if plainKey == "" || plainKey == headerKey {
		t.Fatalf("fixture keys are not distinct: plain=%q header=%q", plainKey, headerKey)
	}
	headerJSON, err := json.Marshal(headerCh)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a v4 database that stored the X-Token= snapshot under the plain key.
	if _, err := st.db.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, 3, 30)`,
		plainKey, string(headerJSON),
	); err != nil {
		t.Fatal(err)
	}

	payload := BackupPayload{
		Version:     currentBackupVersion,
		ExportedAt:  time.Now().UTC(),
		Settings:    map[string]string{},
		Configs:     []*model.Config{},
		Favorites:   []model.Favorite{{Key: plainKey, Channel: plain, CreatedAt: time.Unix(100, 0)}},
		UserProxies: []model.UserProxy{},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
		t.Fatalf("merge restore = %v", err)
	}

	favorites, err := st.ListFavorites()
	if err != nil {
		t.Fatal(err)
	}
	if len(favorites) != 2 {
		t.Fatalf("favorites after merge = %d (%+v), want both records preserved", len(favorites), favorites)
	}
	byKey := make(map[string]model.Favorite, len(favorites))
	for _, fav := range favorites {
		byKey[fav.Key] = fav
	}
	kept, ok := byKey[headerKey]
	if !ok {
		t.Fatalf("legacy X-Token= favorite was not relocated to %q: %+v", headerKey, byKey)
	}
	if kept.Channel[model.KeyHTTPHeader] != "X-Token=" {
		t.Fatalf("relocated favorite lost its snapshot: %+v", kept.Channel)
	}
	merged, ok := byKey[plainKey]
	if !ok || merged.Channel[model.KeyHTTPHeader] != "" {
		t.Fatalf("incoming plain favorite missing or wrong: %+v", byKey)
	}
}

// TestWave5NormalizeEscapedEPGPath covers Review #2 finding 6: dot segments are removed on the
// escaped path, so an encoded "%2F" never becomes a segment boundary.
func TestWave5NormalizeEscapedEPGPath(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"https://epg.example/feeds/a%2Fb/../guide.xml", "https://epg.example/feeds/guide.xml"},
		{"https://epg.example/feeds/a%2Fb/guide.xml", "https://epg.example/feeds/a%2Fb/guide.xml"},
		{"https://epg.example/feeds/a%2Fb/./guide.xml", "https://epg.example/feeds/a%2Fb/guide.xml"},
		{"https://epg.example/a/b/../", "https://epg.example/a/"},
		{"https://epg.example/a/b/..", "https://epg.example/a/"},
		{"https://epg.example/%2e%2e/guide.xml", "https://epg.example/guide.xml"},
	} {
		got, err := NormalizeBackupEPGURL(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("NormalizeBackupEPGURL(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
}

// TestWave5BackupProxyURLCanEndInRootSlash covers Review #2 finding 7: a manual proxy URL with
// an optional root slash must export and restore, while any real path stays rejected.
func TestWave5BackupProxyURLCanEndInRootSlash(t *testing.T) {
	for _, ok := range []string{
		"http://proxy.example:8080",
		"http://proxy.example:8080/",
		"proxy.example:8080/",
		"socks5://proxy.example:1080/",
	} {
		if err := validateBackupProxyAddr(ok); err != nil {
			t.Fatalf("validateBackupProxyAddr(%q) = %v, want accepted", ok, err)
		}
	}
	for _, bad := range []string{
		"http://proxy.example:8080//",
		"http://proxy.example:8080/path",
		"http://proxy.example:8080/?x=1",
		"http://user:pass@proxy.example:8080/",
	} {
		if err := validateBackupProxyAddr(bad); err == nil {
			t.Fatalf("validateBackupProxyAddr(%q) was accepted", bad)
		}
	}

	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	const blob = `{"useCustomProxy":true,"customProxyAddr":"http://proxy.example:8080/"}`
	if err := src.SetSetting(uiStateSettingKey, blob); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatalf("export blocked by a root-slash proxy URL: %v", err)
	}
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("restore rejected a root-slash proxy URL: %v", err)
	}
	got, ok, err := dst.GetSetting(uiStateSettingKey)
	if err != nil || !ok || !strings.Contains(got, `"http://proxy.example:8080/"`) {
		t.Fatalf("restored proxy URL = %q, %v, %v", got, ok, err)
	}
}

// TestWave5UpgradeRekeysPlaybackProgressHeaderKeys covers Review #2 finding 8: the one-time v4
// header-key migration must also move playback_progress rows written under the old header
// identity, but only when the stored snapshots identify a single owner.
func TestWave5UpgradeRekeysPlaybackProgressHeaderKeys(t *testing.T) {
	plain := model.Channel{model.KeyName: "News", model.KeyURL: "https://example.com/live.m3u8"}
	headerCh := plain.Clone()
	headerCh[model.KeyHTTPHeader] = "X-Token="
	legacyID := "net:" + headerCh.URL()
	headerIdentity := headerCh.RequestHeaderIdentity()
	if headerIdentity == "" {
		t.Fatal("fixture has no header identity")
	}
	newID := legacyID + "\x00" + headerIdentity
	if headerCh.LegacyRequestHeaderIdentity() != "" {
		t.Fatalf("fixture legacy identity = %q, want empty", headerCh.LegacyRequestHeaderIdentity())
	}

	seed := func(t *testing.T, extraPlain bool) string {
		t.Helper()
		dbPath := filepath.Join(t.TempDir(), "progress.db")
		st, err := Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.ToggleFavorite(headerCh); err != nil {
			t.Fatal(err)
		}
		if extraPlain {
			if _, err := st.ToggleFavorite(plain); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.db.Exec(
			`INSERT INTO playback_progress (id, kind, position_sec, duration_sec, updated_at) VALUES (?, 'network', 42.5, 100, 1000)`,
			legacyID,
		); err != nil {
			t.Fatal(err)
		}
		// Simulate a database written before both migration markers existed (no header-key
		// marker and no checkpoint-identity marker), so the next Open must re-key.
		if _, err := st.db.Exec(
			`DELETE FROM kv_settings WHERE k IN (?, ?)`,
			headerKeyMigrationVersionKey, checkpointIdentityMigrationKey,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec(`PRAGMA user_version = 4`); err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		return dbPath
	}

	t.Run("unique owner is re-keyed", func(t *testing.T) {
		dbPath := seed(t, false)
		st, err := Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		progress, ok, err := st.GetPlaybackProgress(newID)
		if err != nil || !ok || progress.PositionSec != 42.5 {
			t.Fatalf("progress at new ID = %+v, %v, %v; want position 42.5", progress, ok, err)
		}
		if _, ok, err := st.GetPlaybackProgress(legacyID); err != nil || ok {
			t.Fatalf("legacy progress row still present: ok=%v err=%v", ok, err)
		}
	})

	t.Run("ambiguous owner is preserved", func(t *testing.T) {
		dbPath := seed(t, true)
		st, err := Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		progress, ok, err := st.GetPlaybackProgress(legacyID)
		if err != nil || !ok || progress.PositionSec != 42.5 {
			t.Fatalf("ambiguous progress = %+v, %v, %v; want it untouched", progress, ok, err)
		}
		if _, ok, err := st.GetPlaybackProgress(newID); err != nil || ok {
			t.Fatalf("ambiguous progress was moved to %q: ok=%v err=%v", newID, ok, err)
		}
	})
}

// TestWave5ClearDeletedGlobalProxyUnpairedSurrogate covers Review #2 finding 9: a ui_state_v1
// blob with an unpaired UTF-16 surrogate is accepted by startup's decoder, so deletion must
// still clear the stale proxy selection.
func TestWave5ClearDeletedGlobalProxyUnpairedSurrogate(t *testing.T) {
	const blob = `{"note":"bad \uD800 value","selectProxyID":"proxy-surrogate","useCustomProxy":true,"customProxyAddr":"http://127.0.0.1:8080","tail":"kept"}`
	cleaned, changed, err := ClearDeletedGlobalProxy(blob, "proxy-surrogate")
	if err != nil || !changed {
		t.Fatalf("ClearDeletedGlobalProxy = %q, %v, %v; want cleared", cleaned, changed, err)
	}
	if !strings.Contains(cleaned, `"note":"bad \uD800 value"`) || !strings.Contains(cleaned, `"tail":"kept"`) {
		t.Fatalf("unrelated members were not preserved byte-for-byte: %s", cleaned)
	}
	var probe struct {
		SelectProxyID   string `json:"selectProxyID"`
		UseCustomProxy  bool   `json:"useCustomProxy"`
		CustomProxyAddr string `json:"customProxyAddr"`
	}
	if err := json.Unmarshal([]byte(cleaned), &probe); err != nil {
		t.Fatalf("cleaned blob is not decodable: %v (%s)", err, cleaned)
	}
	if probe.SelectProxyID != "" || probe.UseCustomProxy || probe.CustomProxyAddr != "" {
		t.Fatalf("stale selection survived surrogate blob: %+v (%s)", probe, cleaned)
	}

	// The full delete path applies the same rewrite.
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	proxy, err := st.SaveUserProxy(model.UserProxy{ID: "proxy-surrogate", Type: "HTTP", Host: "127.0.0.1", Port: "8080"})
	if err != nil {
		t.Fatal(err)
	}
	stored := `{"note":"bad \uD800 value","selectProxyID":"` + proxy.ID + `","useCustomProxy":true,"customProxyAddr":"` + proxy.URLString() + `"}`
	if err := st.SetSetting(uiStateSettingKey, stored); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteUserProxy(proxy.ID); err != nil {
		t.Fatalf("delete with surrogate settings = %v", err)
	}
	got, _, err := st.GetSetting(uiStateSettingKey)
	if err != nil || strings.Contains(got, proxy.ID) || !strings.Contains(got, `bad \uD800 value`) {
		t.Fatalf("settings after delete = %q, %v", got, err)
	}
}
