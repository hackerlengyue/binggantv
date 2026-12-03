package store

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/ncruces/go-sqlite3"

	"binggantv/internal/model"
)

// TestWave5BackupAcceptsCredentialedEPGURLs covers Audit N #1 Problem A: the settings page
// accepts EPG feeds with HTTP Basic Auth, so a backup that contains one must restore instead
// of aborting the whole import. Every unsafe-scheme/control-byte rule still applies.
func TestWave5BackupAcceptsCredentialedEPGURLs(t *testing.T) {
	for _, field := range []string{"epgDefaultURL", "epgBackupURL1", "epgBackupURL2", "epgBackupURL3"} {
		t.Run(field, func(t *testing.T) {
			blob := `{"` + field + `":"https://epg-user:epg-pass@epg.example/guide.xml","appearance":"深色"}`
			src, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			if err := src.SetSetting(uiStateSettingKey, blob); err != nil {
				t.Fatal(err)
			}
			raw, err := src.ExportBackup()
			if err != nil {
				t.Fatalf("export refused a settings value the settings page accepts: %v", err)
			}
			dst, err := Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer dst.Close()
			if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
				t.Fatalf("restore rejected a credentialed EPG URL: %v", err)
			}
			got, ok, err := dst.GetSetting(uiStateSettingKey)
			if err != nil || !ok || !strings.Contains(got, "epg-user:epg-pass@epg.example/guide.xml") {
				t.Fatalf("restored settings = %q, %v, %v", got, ok, err)
			}
		})
	}

	// Credentials do not relax the remaining safety checks: scheme, host and control bytes.
	for _, tc := range []struct {
		name string
		blob string
	}{
		{"credentials and unsupported scheme", `{"epgDefaultURL":"ftp://user:pass@epg.example/guide.xml"}`},
		{"credentials and forbidden scheme", `{"epgDefaultURL":"file:///etc/guide.xml"}`},
		{"credentials without host", `{"epgDefaultURL":"http://user:pass@/guide.xml"}`},
		{"control byte", `{"epgDefaultURL":"https://user:pass@epg.example/\u0001guide.xml"}`},
		{"encoded CR in userinfo username", `{"epgDefaultURL":"https://user%0d:pass@epg.example/guide.xml"}`},
		{"encoded LF in userinfo username", `{"epgDefaultURL":"https://user%0a:pass@epg.example/guide.xml"}`},
		{"encoded NUL in userinfo username", `{"epgDefaultURL":"https://user%00:pass@epg.example/guide.xml"}`},
		{"encoded TAB in userinfo password", `{"epgDefaultURL":"https://user:pa%09ss@epg.example/guide.xml"}`},
		{"encoded DEL in userinfo password", `{"epgDefaultURL":"https://user:pa%7fss@epg.example/guide.xml"}`},
		{"encoded CRLF in userinfo password", `{"epgDefaultURL":"https://user:pa%0d%0ass@epg.example/guide.xml"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateBackupSetting(uiStateSettingKey, tc.blob); err == nil {
				t.Fatalf("accepted unsafe EPG URL %s", tc.blob)
			}
		})
	}
	for _, raw := range []string{
		"https://user%0d:pass@epg.example/guide.xml",
		"https://user:pa%0ass@epg.example/guide.xml",
		"https://user%00:pass@epg.example/guide.xml",
	} {
		if err := ValidateBackupEPGURL(raw); err == nil {
			t.Fatalf("ValidateBackupEPGURL accepted %q", raw)
		}
		if _, err := NormalizeBackupEPGURL(raw); err == nil {
			t.Fatalf("NormalizeBackupEPGURL accepted %q", raw)
		}
	}

	// Translation endpoints keep rejecting embedded credentials (unchanged policy).
	if err := validateBackupSetting(uiStateSettingKey,
		`{"subLLMBaseURL":"https://user:pass@api.example/v1"}`); err == nil ||
		!strings.Contains(err.Error(), "用户名或口令") {
		t.Fatalf("translation endpoint credentials = %v, want rejection", err)
	}
}

// TestWave5ExportRefusesUnimportableSettings covers the second half of Audit N #1: export runs
// the same validator as import, so a settings blob the restore path rejects can never be
// published as a backup that silently cannot be restored.
func TestWave5ExportRefusesUnimportableSettings(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const blob = `{"subLLMBaseURL":"https://user:pass@api.example/v1"}`
	if err := st.SetSetting(uiStateSettingKey, blob); err != nil {
		t.Fatal(err)
	}
	data, err := st.ExportBackup()
	if err == nil || data != nil {
		t.Fatalf("export = %d bytes, %v; want a refusal", len(data), err)
	}
	if !strings.Contains(err.Error(), "恢复校验") || !strings.Contains(err.Error(), "用户名或口令") {
		t.Fatalf("export error = %v, want the import validation failure", err)
	}
}

// TestWave5BackupTokenBudgetCoversLargeChannelCatalog covers Audit N #1 Problem B: a catalog
// that fits the byte and channel budgets (here 185k channels with 11 short fields, the shape
// from the report) exceeds the old flat 4M-token limit even though a restore can accept it.
func TestWave5BackupTokenBudgetCoversLargeChannelCatalog(t *testing.T) {
	const (
		channels = 180_000
		fields   = 11
	)
	if tokens := channels * (2 + 2*fields); tokens <= maxBackupJSONTokens {
		t.Fatalf("fixture uses %d tokens, want more than the %d baseline", tokens, maxBackupJSONTokens)
	}
	var b strings.Builder
	b.Grow(channels * (fields*10 + 8))
	b.WriteString(`{"configs":[{"channels":[`)
	for i := 0; i < channels; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('{')
		for f := 0; f < fields; f++ {
			if f > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`"f`)
			b.WriteString(strconv.Itoa(f))
			b.WriteString(`":"v"`)
		}
		b.WriteByte('}')
	}
	b.WriteString(`]}]}`)
	if err := validateBackupJSON([]byte(b.String())); err != nil {
		t.Fatalf("pre-scan rejected a legal large catalog: %v", err)
	}

	// The allowance is earned only by real records/channels: a token flood that names none is
	// still rejected by the baseline budget.
	var flood strings.Builder
	flood.Grow((maxBackupJSONTokens + 4096) * 2)
	flood.WriteString(`{"favorites":[{"x":[`)
	for i := 0; i < maxBackupJSONTokens+4096; i++ {
		if i > 0 {
			flood.WriteByte(',')
		}
		flood.WriteByte('0')
	}
	flood.WriteString(`]}]}`)
	if err := validateBackupJSON([]byte(flood.String())); err == nil ||
		!strings.Contains(err.Error(), "元素数量超过上限") {
		t.Fatalf("token flood error = %v, want the budget rejection", err)
	}
}

// TestWave5SaveUserProxyPreservesIPv6Zone covers Audit K #5: a raw host-only input is not a
// URL, so a zone identifier beginning with "25" must survive saving and editing unchanged.
func TestWave5SaveUserProxyPreservesIPv6Zone(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, host := range []string{"[fe80::1%251]", "fe80::1%25eth0", "[fe80::1%25eth0]"} {
		t.Run(host, func(t *testing.T) {
			want := strings.Trim(host, "[]")
			if host == "[fe80::1%251]" {
				want = "fe80::1%251"
			}
			saved, err := st.SaveUserProxy(model.UserProxy{Type: "HTTP", Host: host, Port: "8080"})
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Trim(saved.Host, "[]"); got != want {
				t.Fatalf("saved host = %q, want %q", saved.Host, want)
			}
			parsed, err := url.Parse(saved.URLString())
			if err != nil || parsed.Hostname() != want {
				t.Fatalf("URLString round trip = %q, %v; want host %q", saved.URLString(), err, want)
			}
			// Editing an existing row (the canonical form input) keeps the same zone.
			again, err := st.SaveUserProxyCanonical(saved)
			if err != nil || again.Host != saved.Host {
				t.Fatalf("canonical re-save = %q, %v; want %q", again.Host, err, saved.Host)
			}
		})
	}
	// URL-form authorities are parsed directly by net/url.Parse: valid percent-escapes in
	// the RFC 6874 zone are decoded identically to runtime (note "%25eth%30" would FAIL
	// validateCanonicalUserProxyHost if percent-decoding never ran because "%30" contains '%'),
	// while raw unescaped '%' zone separators and invalid decoded zones are rejected.
	for _, valid := range []string{
		"http://[fe80::1%25eth%30]:8080",
		"http://[fe80::1%2525]:8080",
		"socks5://[fe80::1%25en0]:1080",
	} {
		if err := validateBackupProxyAddr(valid); err != nil {
			t.Fatalf("URL-form zoned proxy %q rejected: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"http://[fe80::1%eth0]:8080",
		"http://[fe80::1%25%25]:8080",
		"http://[fe80::1%25]:8080",
		"http://[fe80::1%25eth%200]:8080",
		"http://[fe80::1%25eth%3a0]:8080",
	} {
		if err := validateBackupProxyAddr(invalid); err == nil {
			t.Fatalf("invalid URL-form zoned proxy %q was accepted", invalid)
		}
	}
}

// TestWave5DeleteUserProxyClearsPersistedGlobalSelection covers Audit N #3: the delete
// transaction must drop a global selection that names the deleted proxy, or the app would
// resolve the stale cached address through the removed proxy after a restart.
func TestWave5DeleteUserProxyClearsPersistedGlobalSelection(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	global, err := st.SaveUserProxy(model.UserProxy{ID: "proxy-global", Type: "HTTP", Host: "127.0.0.1", Port: "8080"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.SaveUserProxy(model.UserProxy{ID: "proxy-other", Type: "SOCKS5", Host: "127.0.0.2", Port: "1080"})
	if err != nil {
		t.Fatal(err)
	}
	blob := `{"appearance":"深色","selectProxyID":"` + global.ID + `","useCustomProxy":true,"customProxyAddr":"` + global.URLString() + `","sidebarWidth":1920.5}`
	if err := st.SetSetting(uiStateSettingKey, blob); err != nil {
		t.Fatal(err)
	}

	// Deleting an unrelated proxy leaves the settings blob byte-identical.
	if err := st.DeleteUserProxy(other.ID); err != nil {
		t.Fatal(err)
	}
	if got, _, err := st.GetSetting(uiStateSettingKey); err != nil || got != blob {
		t.Fatalf("unrelated delete changed settings: %q, %v", got, err)
	}

	if err := st.DeleteUserProxy(global.ID); err != nil {
		t.Fatal(err)
	}
	raw, ok, err := st.GetSetting(uiStateSettingKey)
	if err != nil || !ok {
		t.Fatalf("settings after delete = %q, %v, %v", raw, ok, err)
	}
	var fields map[string]jsontext.Value
	if err := jsonv2.Unmarshal([]byte(raw), &fields); err != nil {
		t.Fatalf("settings after delete are not JSON: %q, %v", raw, err)
	}
	for name, want := range map[string]string{
		"selectProxyID":   `""`,
		"useCustomProxy":  `false`,
		"customProxyAddr": `""`,
		"appearance":      `"深色"`,
		"sidebarWidth":    `1920.5`,
	} {
		if got := strings.TrimSpace(string(fields[name])); got != want {
			t.Fatalf("%s = %s, want %s (blob %s)", name, got, want, raw)
		}
	}

	// The same clear applies when the persisted blob spells the member differently, because
	// the settings decoder resolves struct fields case-insensitively.
	st2, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	p2, err := st2.SaveUserProxy(model.UserProxy{ID: "proxy-case", Type: "HTTP", Host: "127.0.0.3", Port: "8081"})
	if err != nil {
		t.Fatal(err)
	}
	variant := `{"SelectProxyID":"` + p2.ID + `","UseCustomProxy":true,"CustomProxyAddr":"` + p2.URLString() + `"}`
	if err := st2.SetSetting(uiStateSettingKey, variant); err != nil {
		t.Fatal(err)
	}
	if err := st2.DeleteUserProxy(p2.ID); err != nil {
		t.Fatal(err)
	}
	raw, _, err = st2.GetSetting(uiStateSettingKey)
	if err != nil || strings.Contains(raw, p2.ID) || strings.Contains(raw, "true") {
		t.Fatalf("case-variant selection survived delete: %q, %v", raw, err)
	}

	// A malformed blob cannot name the proxy; it must not block the delete.
	st3, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st3.Close()
	p3, err := st3.SaveUserProxy(model.UserProxy{ID: "proxy-bad", Type: "HTTP", Host: "127.0.0.4", Port: "8082"})
	if err != nil {
		t.Fatal(err)
	}
	const broken = `{"selectProxyID":`
	if err := st3.SetSetting(uiStateSettingKey, broken); err != nil {
		t.Fatal(err)
	}
	if err := st3.DeleteUserProxy(p3.ID); err != nil {
		t.Fatalf("delete with malformed settings = %v", err)
	}
	if got, _, _ := st3.GetSetting(uiStateSettingKey); got != broken {
		t.Fatalf("malformed settings were rewritten: %q", got)
	}
}

// TestWave5OpenOrRecoverQuarantinesCorruptDataPage covers Audit X #2: a database whose schema
// version is current skips every migration, so damage to a favorites page used to survive
// startup and only fail much later in ListFavorites. OpenOrRecover now verifies readability.
func TestWave5OpenOrRecoverQuarantinesCorruptDataPage(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var pageSize int
	if err := st.db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		t.Fatal(err)
	}
	// Fill the favorites b-tree so the corpus of appended pages belongs to it (and its index).
	filler := strings.Repeat("x", 3000)
	for i := 0; i < 400; i++ {
		ch := model.Channel{
			model.KeyName:    "news-" + strconv.Itoa(i),
			model.KeyURL:     "https://example.test/" + strconv.Itoa(i),
			model.KeyTvgLogo: filler,
		}
		if _, err := st.ToggleFavorite(ch); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// A healthy database passes the same recovery entry point without quarantining.
	healthy, healthyBackup, err := OpenOrRecover(path)
	if err != nil || healthyBackup != "" {
		t.Fatalf("healthy OpenOrRecover = %q, %v", healthyBackup, err)
	}
	if err := healthy.Close(); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() < int64(8*pageSize) || info.Size()%int64(pageSize) != 0 {
		t.Fatalf("unexpected database size %d (page size %d)", info.Size(), pageSize)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	corruptAt := info.Size() - int64(pageSize)
	if _, err := f.WriteAt(bytes.Repeat([]byte{0xff}, pageSize), corruptAt); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// openUnchecked proves the fixture is representative: SQLite open + schema init alone
	// does not touch the damaged favorites page.
	broken, err := openUnchecked(path)
	if err != nil {
		t.Fatalf("fixture is not representative: openUnchecked rejected the damaged page: %v", err)
	}
	if err := broken.Close(); err != nil {
		t.Fatal(err)
	}

	// Direct file-backed Open must run quick_check(1) and reject the damaged page with
	// sqlite3.CORRUPT instead of returning a broken handle.
	if stDirect, err := Open(path); !errors.Is(err, sqlite3.CORRUPT) {
		if stDirect != nil {
			_ = stDirect.Close()
		}
		t.Fatalf("direct Open on corrupt data page = %v, want sqlite3.CORRUPT", err)
	}

	fresh, backupPath, err := OpenOrRecover(path)
	if err != nil {
		t.Fatalf("OpenOrRecover = %v", err)
	}
	defer fresh.Close()
	if backupPath == "" {
		t.Fatal("corrupt data page was not quarantined")
	}
	if data, err := os.ReadFile(backupPath); err != nil || int64(len(data)) != info.Size() {
		t.Fatalf("quarantined copy = %d bytes, %v; want %d", len(data), err, info.Size())
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("fresh database missing: %v", err)
	}
	if favorites, err := fresh.ListFavorites(); err != nil || len(favorites) != 0 {
		t.Fatalf("fresh database favorites = %d, %v", len(favorites), err)
	}
}

// TestWave5UpgradeV4HeaderKeysAndSafeToggle verifies that:
//  1. Upgrading a v4 database migrates favorites and recently_play rows whose http-header
//     uses an explicit empty clear ("X-Token=") or empty continuation ("X-Token=;flag") to
//     their new canonical keys without bumping user_version above 4.
//  2. Even if an unmigrated legacy row still occupies the plain channel's key mid-session,
//     ToggleFavorite verifies the stored snapshot before deleting so toggling the plain
//     channel preserves the other saved favorite instead of deleting it.
func TestWave5UpgradeV4HeaderKeysAndSafeToggle(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "v4-upgrade.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	plain := model.Channel{model.KeyName: "News", model.KeyURL: "https://example.com/live.m3u8"}
	emptyClear := plain.Clone()
	emptyClear[model.KeyHTTPHeader] = "X-Token="

	flagVal := plain.Clone()
	flagVal[model.KeyHTTPHeader] = "X-Token=flag"
	emptyCont := plain.Clone()
	emptyCont[model.KeyHTTPHeader] = "X-Token=;flag"

	plainKey := plain.Clone().RecomputeKey()
	emptyClearKey := emptyClear.Clone().RecomputeKey()
	flagKey := flagVal.Clone().RecomputeKey()
	emptyContKey := emptyCont.Clone().RecomputeKey()
	if plainKey == emptyClearKey || flagKey == emptyContKey {
		t.Fatalf("expected distinct canonical keys: plain=%q empty=%q flag=%q cont=%q", plainKey, emptyClearKey, flagKey, emptyContKey)
	}

	// Seed a v4 database (PRAGMA user_version = 4) with rows keyed under the old v4 keys.
	emptyClearJSON, _ := json.Marshal(emptyClear)
	emptyContJSON, _ := json.Marshal(emptyCont)
	if _, err := st.db.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, 0, 100), (?, ?, 1, 101)`,
		plainKey, string(emptyClearJSON), flagKey, string(emptyContJSON),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO recently_play (key, config_id, channel_json, seq, played_at) VALUES (?, 'cfg1', ?, 1, 100), (?, 'cfg1', ?, 2, 101)`,
		plainKey, string(emptyClearJSON), flagKey, string(emptyContJSON),
	); err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-upgrade v4 database (PRAGMA user_version = 4, neither the header-key
	// migration marker nor the checkpoint-identity marker) with rows keyed under the old v4
	// keys.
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

	upgraded, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen v4 fixture: %v", err)
	}
	defer upgraded.Close()

	var version int
	if err := upgraded.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != storeSchemaVersion {
		t.Fatalf("user_version after v4 header migration = %d, %v; want %d", version, err, storeSchemaVersion)
	}

	favs, err := upgraded.ListFavorites()
	if err != nil || len(favs) != 2 {
		t.Fatalf("migrated favorites = %+v, %v", favs, err)
	}
	if favs[0].Key != emptyClearKey || favs[1].Key != emptyContKey {
		t.Fatalf("migrated favorite keys = [%q, %q], want [%q, %q]", favs[0].Key, favs[1].Key, emptyClearKey, emptyContKey)
	}

	hist, err := upgraded.ListRecentlyPlayed(10)
	if err != nil || len(hist) != 2 {
		t.Fatalf("migrated history = %+v, %v", hist, err)
	}
	histKeys := map[string]bool{hist[0].Key: true, hist[1].Key: true}
	if !histKeys[emptyClearKey] || !histKeys[emptyContKey] {
		t.Fatalf("migrated history keys = %+v, want %q and %q", histKeys, emptyClearKey, emptyContKey)
	}

	// Toggling the plain channel must add it instead of deleting the X-Token= favorite.
	added, err := upgraded.ToggleFavorite(plain)
	if err != nil || !added {
		t.Fatalf("ToggleFavorite(plain) = %v, %v; want true, nil", added, err)
	}
	added, err = upgraded.ToggleFavorite(flagVal)
	if err != nil || !added {
		t.Fatalf("ToggleFavorite(flagVal) = %v, %v; want true, nil", added, err)
	}
	favs, err = upgraded.ListFavorites()
	if err != nil || len(favs) != 4 {
		t.Fatalf("favorites after toggling plain and flag = %d (%+v), want 4", len(favs), favs)
	}

	// Runtime defense-in-depth: even if an unmigrated row occupies plainKey mid-session,
	// ToggleFavorite(plain) must verify the stored snapshot and never delete the other favorite.
	stLive, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer stLive.Close()
	if _, err := stLive.db.Exec(
		`INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, 0, 200)`,
		plainKey, string(emptyClearJSON),
	); err != nil {
		t.Fatal(err)
	}
	added, err = stLive.ToggleFavorite(plain)
	if err != nil || !added {
		t.Fatalf("ToggleFavorite(plain) against unmigrated occupant = %v, %v; want true, nil", added, err)
	}
	liveFavs, err := stLive.ListFavorites()
	if err != nil || len(liveFavs) != 2 {
		t.Fatalf("unmigrated occupant was lost on toggle: %+v, err=%v", liveFavs, err)
	}
	gotKeys := map[string]bool{liveFavs[0].Key: true, liveFavs[1].Key: true}
	if !gotKeys[plainKey] || !gotKeys[emptyClearKey] {
		t.Fatalf("live favorite keys = %+v, want both %q and %q", gotKeys, plainKey, emptyClearKey)
	}
}

// TestWave5BackupRecordsCannotSubsidizeUnrelatedTokens verifies that many empty or tiny
// records/channels can never subsidize unrelated nested JSON scanning past the 4M baseline.
func TestWave5BackupRecordsCannotSubsidizeUnrelatedTokens(t *testing.T) {
	buildFlood := func(prefix, suffix string, floodCount int) []byte {
		var b strings.Builder
		b.Grow(len(prefix) + len(suffix) + floodCount*2)
		b.WriteString(prefix)
		for i := 0; i < floodCount; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('0')
		}
		b.WriteString(suffix)
		return []byte(b.String())
	}

	// 10k empty favorite objects would have granted 2.58M extra tokens under the old formula.
	// Place the unrelated flood inside a nested array ("extra":[[0,0,...]]) so record counts
	// stay well below maxBackupRecords (10,001 <= 100,000) and only the token cap can stop it.
	var favPrefix strings.Builder
	favPrefix.WriteString(`{"favorites":[`)
	for i := 0; i < 10_000; i++ {
		if i > 0 {
			favPrefix.WriteByte(',')
		}
		favPrefix.WriteString(`{}`)
	}
	favPrefix.WriteString(`],"extra":[[`)
	if err := validateBackupJSON(buildFlood(favPrefix.String(), `]]}`, maxBackupJSONTokens+100)); err == nil ||
		!strings.Contains(err.Error(), "元素数量超过上限") {
		t.Fatalf("empty favorites subsidized unrelated payload: err=%v", err)
	}

	// 50k empty channel objects would have granted 12.9M extra tokens under the old formula.
	var chPrefix strings.Builder
	chPrefix.WriteString(`{"configs":[{"channels":[`)
	for i := 0; i < 50_000; i++ {
		if i > 0 {
			chPrefix.WriteByte(',')
		}
		chPrefix.WriteString(`{}`)
	}
	chPrefix.WriteString(`]}],"extra":[[`)
	if err := validateBackupJSON(buildFlood(chPrefix.String(), `]]}`, maxBackupJSONTokens+100)); err == nil ||
		!strings.Contains(err.Error(), "元素数量超过上限") {
		t.Fatalf("empty channels subsidized unrelated payload: err=%v", err)
	}
}

// TestWave5BackupEPGURLNormalizationAndExport verifies that an existing settings-approved
// HTTP(S) EPG URL with parent dot segments is safely normalized on export so it does not
// brick backup export, while strict restore/validator rules still reject raw ".." and
// unsafe URLs.
func TestWave5BackupEPGURLNormalizationAndExport(t *testing.T) {
	if err := ValidateBackupEPGURL("https://epg.example/v1/../guide.xml"); err == nil {
		t.Fatal("ValidateBackupEPGURL accepted parent dot segment")
	}
	if err := ValidateBackupEPGURL("https://epg.example/%2e%2e/guide.xml"); err == nil {
		t.Fatal("ValidateBackupEPGURL accepted encoded parent dot segment")
	}
	if err := ValidateBackupEPGURL("https://user:pass@epg.example/guide.xml"); err != nil {
		t.Fatalf("ValidateBackupEPGURL rejected valid URL: %v", err)
	}

	for _, tc := range []struct {
		in   string
		want string
	}{
		{"https://epg.example/v1/../guide.xml", "https://epg.example/guide.xml"},
		{"https://epg.example/%2e%2e/guide.xml", "https://epg.example/guide.xml"},
		{"https://user:pass@epg.example/a/b/../guide.xml?k=1", "https://user:pass@epg.example/a/guide.xml?k=1"},
		{"https://epg.example/guide.xml", "https://epg.example/guide.xml"},
	} {
		got, err := NormalizeBackupEPGURL(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("NormalizeBackupEPGURL(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{
		"file:///etc/passwd",
		"javascript:alert(1)",
		`https://epg.example/a\..\guide.xml`,
		"https://user%0d:pass@epg.example/v1/../guide.xml",
	} {
		if _, err := NormalizeBackupEPGURL(bad); err == nil {
			t.Fatalf("NormalizeBackupEPGURL accepted unsafe URL %q", bad)
		}
	}

	src, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := src.SetSetting(uiStateSettingKey, `{"epgDefaultURL":"https://epg.example/v1/../guide.xml","appearance":"深色"}`); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup blocked by saved EPG URL with dot segment: %v", err)
	}
	dst, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup rejected exported normalized EPG URL: %v", err)
	}
	got, ok, err := dst.GetSetting(uiStateSettingKey)
	if err != nil || !ok || !strings.Contains(got, `"https://epg.example/guide.xml"`) || strings.Contains(got, "..") {
		t.Fatalf("restored EPG settings = %q, %v, %v", got, ok, err)
	}
}

// TestWave5DeleteUserProxyDuplicateKeysAndPendingUIState verifies:
//  1. ClearDeletedGlobalProxy / DeleteUserProxy matches startup's last-key-wins JSON
//     decoding for duplicate and case-variant keys, and preserves unrelated member order.
//  2. Store-side SettingsVersion + SaveUIStateIfCurrent rejects stale pre-deletion snapshots,
//     and even a racing SetSetting(ui_state_v1, stale) cannot resurrect a deleted proxy.
func TestWave5DeleteUserProxyDuplicateKeysAndPendingUIState(t *testing.T) {
	// Duplicate exact key where the LATER key selects a different proxy -> deleting p1 is a no-op.
	dupKeep := `{"z":"first","selectProxyID":"p1","selectProxyID":"p2","useCustomProxy":true,"customProxyAddr":"http://127.0.0.2:8080","a":"last"}`
	if got, changed, err := ClearDeletedGlobalProxy(dupKeep, "p1"); err != nil || changed || got != dupKeep {
		t.Fatalf("duplicate key later-wins violated: changed=%v err=%v got=%s", changed, err, got)
	}

	// Case-variant keys where a LATER variant selects a different proxy -> deleting p1 is a no-op.
	caseKeep := `{"z":"first","selectProxyID":"p1","SelectProxyID":"p2","useCustomProxy":true,"customProxyAddr":"http://127.0.0.2:8080","a":"last"}`
	if got, changed, err := ClearDeletedGlobalProxy(caseKeep, "p1"); err != nil || changed || got != caseKeep {
		t.Fatalf("case-variant later-wins violated: changed=%v err=%v got=%s", changed, err, got)
	}

	// Case-variant keys where the LATER variant selects p1 -> deleting p1 clears selection
	// and preserves unrelated members ("z" before "a") in their original order.
	caseClear := `{"z":"first","SelectProxyID":"p2","selectProxyID":"p1","useCustomProxy":true,"customProxyAddr":"http://127.0.0.1:8080","a":"last"}`
	got, changed, err := ClearDeletedGlobalProxy(caseClear, "p1")
	if err != nil || !changed {
		t.Fatalf("case-variant clear failed: changed=%v err=%v got=%s", changed, err, got)
	}
	var probe struct {
		SelectProxyID   string `json:"selectProxyID"`
		UseCustomProxy  bool   `json:"useCustomProxy"`
		CustomProxyAddr string `json:"customProxyAddr"`
	}
	if err := json.Unmarshal([]byte(got), &probe); err != nil {
		t.Fatalf("cleared JSON invalid: %v (%s)", err, got)
	}
	if probe.SelectProxyID != "" || probe.UseCustomProxy || probe.CustomProxyAddr != "" {
		t.Fatalf("cleared probe = %+v, want empty/false", probe)
	}
	if zIdx, aIdx := strings.Index(got, `"z":"first"`), strings.Index(got, `"a":"last"`); zIdx < 0 || aIdx < 0 || zIdx > aIdx {
		t.Fatalf("unrelated member order not preserved: %s", got)
	}

	// Duplicate exact key where the later key is null -> startup keeps "p1", so deleting p1 clears.
	dupNull := `{"z":"first","selectProxyID":"p1","selectProxyID":null,"useCustomProxy":true,"customProxyAddr":"http://127.0.0.1:8080","a":"last"}`
	gotNull, changedNull, err := ClearDeletedGlobalProxy(dupNull, "p1")
	if err != nil || !changedNull {
		t.Fatalf("duplicate null clear failed: changed=%v err=%v got=%s", changedNull, err, gotNull)
	}
	if strings.Contains(gotNull, `"p1"`) || strings.Contains(gotNull, `true`) {
		t.Fatalf("duplicate null left deleted proxy behind: %s", gotNull)
	}

	// Pending UI settings write racing DeleteUserProxy.
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p1, err := st.SaveUserProxy(model.UserProxy{ID: "proxy-race", Type: "HTTP", Host: "127.0.0.1", Port: "8080"})
	if err != nil {
		t.Fatal(err)
	}
	initial := `{"selectProxyID":"` + p1.ID + `","useCustomProxy":true,"customProxyAddr":"` + p1.URLString() + `","sidebarWidth":300}`
	if err := st.SetSetting(uiStateSettingKey, initial); err != nil {
		t.Fatal(err)
	}
	snapVer := st.SettingsVersion()
	staleSnapshot := `{"selectProxyID":"` + p1.ID + `","useCustomProxy":true,"customProxyAddr":"` + p1.URLString() + `","sidebarWidth":420}`

	if err := st.DeleteUserProxy(p1.ID); err != nil {
		t.Fatal(err)
	}
	afterDeleteVer := st.SettingsVersion()
	if afterDeleteVer <= snapVer {
		t.Fatalf("SettingsVersion did not advance on DeleteUserProxy: before=%d after=%d", snapVer, afterDeleteVer)
	}

	// Conditional save with pre-deletion version is rejected with ErrSettingsConflict.
	if curVer, err := st.SaveUIStateIfCurrent(snapVer, staleSnapshot); !errors.Is(err, ErrSettingsConflict) || curVer != afterDeleteVer {
		t.Fatalf("SaveUIStateIfCurrent(stale) = %d, %v; want %d, ErrSettingsConflict", curVer, err, afterDeleteVer)
	}

	// Even an unconditional racing SetSetting(ui_state_v1, staleSnapshot) must not resurrect
	// the deleted proxy selection while keeping unrelated settings like sidebarWidth.
	if err := st.SetSetting(uiStateSettingKey, staleSnapshot); err != nil {
		t.Fatal(err)
	}
	persisted, ok, err := st.GetSetting(uiStateSettingKey)
	if err != nil || !ok {
		t.Fatalf("GetSetting after stale SetSetting = %q, %v, %v", persisted, ok, err)
	}
	var after struct {
		SelectProxyID   string  `json:"selectProxyID"`
		UseCustomProxy  bool    `json:"useCustomProxy"`
		CustomProxyAddr string  `json:"customProxyAddr"`
		SidebarWidth    float64 `json:"sidebarWidth"`
	}
	if err := json.Unmarshal([]byte(persisted), &after); err != nil {
		t.Fatalf("persisted JSON invalid: %v (%s)", err, persisted)
	}
	if after.SelectProxyID != "" || after.UseCustomProxy || after.CustomProxyAddr != "" || after.SidebarWidth != 420 {
		t.Fatalf("stale SetSetting resurrected deleted proxy or dropped unrelated field: %+v (%s)", after, persisted)
	}

	// SaveUIStateIfCurrent with the current version succeeds cleanly.
	curVer := st.SettingsVersion()
	nextVer, err := st.SaveUIStateIfCurrent(curVer, `{"appearance":"浅色","sidebarWidth":450}`)
	if err != nil || nextVer <= curVer {
		t.Fatalf("SaveUIStateIfCurrent(current) = %d, %v", nextVer, err)
	}
}
