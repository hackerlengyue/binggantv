package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"kankan/internal/model"
)

// TestRound59UpdateConfigLastPlayIsO1 pins the APTV Ch. 3.2 last-play column: a play updates
// only last_play_json (no channels_json rewrite, no rev/updated_at churn), and the value
// survives reopen, summaries and a backup round trip together with category_map_json.
func TestRound59UpdateConfigLastPlayIsO1(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "lastplay.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	channels := []model.Channel{
		{model.KeyName: "新闻台", model.KeyURL: "http://live.example/news.m3u8", model.KeyGroupTitle: "新闻"},
		{model.KeyName: "体育台", model.KeyURL: "http://live.example/sport.m3u8", model.KeyGroupTitle: "体育"},
	}
	cfg := &model.Config{
		ID:           "cfg-last-play",
		Title:        "最后播放",
		Type:         model.ConfigTypeRemote,
		Channels:     channels,
		ChannelCount: len(channels),
		CategoryMap:  map[string]int{"新闻": 0, "体育": 1},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	var beforeChannels, beforeCatMap string
	var beforeRev, beforeUpdated int64
	if err := st.db.QueryRow(
		`SELECT channels_json, category_map_json, rev, updated_at FROM configs WHERE id = ?`, cfg.ID,
	).Scan(&beforeChannels, &beforeCatMap, &beforeRev, &beforeUpdated); err != nil {
		t.Fatalf("read pre-play row: %v", err)
	}
	if beforeChannels == "" || beforeChannels == "[]" {
		t.Fatalf("channels_json was not persisted: %q", beforeChannels)
	}

	last := model.Channel{
		model.KeyName:       "体育台",
		model.KeyURL:        "http://live.example/sport.m3u8",
		model.KeyGroupTitle: "体育",
	}
	if err := st.UpdateConfigLastPlay(cfg.ID, last); err != nil {
		t.Fatalf("UpdateConfigLastPlay: %v", err)
	}

	var afterChannels, afterCatMap string
	var afterRev, afterUpdated int64
	if err := st.db.QueryRow(
		`SELECT channels_json, category_map_json, rev, updated_at FROM configs WHERE id = ?`, cfg.ID,
	).Scan(&afterChannels, &afterCatMap, &afterRev, &afterUpdated); err != nil {
		t.Fatalf("read post-play row: %v", err)
	}
	if afterChannels != beforeChannels {
		t.Errorf("channels_json was rewritten by a play: before %d bytes, after %d bytes", len(beforeChannels), len(afterChannels))
	}
	if afterCatMap != beforeCatMap {
		t.Errorf("category_map_json changed by a play: %q -> %q", beforeCatMap, afterCatMap)
	}
	if afterRev != beforeRev || afterUpdated != beforeUpdated {
		t.Errorf("play touched rev/updated_at: rev %d -> %d, updated %d -> %d",
			beforeRev, afterRev, beforeUpdated, afterUpdated)
	}

	got, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if got.LastPlay[model.KeyName] != "体育台" || got.LastPlay[model.KeyURL] != last[model.KeyURL] {
		t.Errorf("LastPlay = %+v, want 体育台", got.LastPlay)
	}
	if got.CategoryMap["体育"] != 1 || got.CategoryMap["新闻"] != 0 {
		t.Errorf("CategoryMap = %+v, want 新闻=0 体育=1", got.CategoryMap)
	}

	summaries, err := st.ListConfigSummaries()
	if err != nil {
		t.Fatalf("ListConfigSummaries: %v", err)
	}
	var summary *model.Config
	for _, s := range summaries {
		if s.ID == cfg.ID {
			summary = s
		}
	}
	if summary == nil {
		t.Fatalf("config %s missing from summaries", cfg.ID)
	}
	if summary.LastPlay[model.KeyName] != "体育台" {
		t.Errorf("summary LastPlay = %+v, want 体育台", summary.LastPlay)
	}
	if summary.Channels != nil {
		t.Errorf("summaries must not decode channels_json, got %d channels", len(summary.Channels))
	}

	// A channel refresh is a full-content CAS save: it must rewrite the derived category map
	// but never roll back the last played channel, which UpdateConfigLastPlay owns.
	refreshCfg := &model.Config{
		ID:           cfg.ID,
		Title:        cfg.Title,
		Type:         cfg.Type,
		Channels:     append([]model.Channel{}, channels...),
		ChannelCount: len(channels),
		CategoryMap:  map[string]int{"新闻": 0, "体育": 1, "财经": 2},
	}
	prep, err := PrepareConfigSave(refreshCfg)
	if err != nil {
		t.Fatalf("PrepareConfigSave: %v", err)
	}
	refreshRev, err := st.SavePreparedConfigCAS(prep, got.Rev)
	if err != nil {
		t.Fatalf("SavePreparedConfigCAS: %v", err)
	}
	refreshed, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig after refresh: %v", err)
	}
	if refreshed.Rev != refreshRev {
		t.Errorf("rev after refresh = %d, want %d", refreshed.Rev, refreshRev)
	}
	if refreshed.LastPlay[model.KeyName] != "体育台" {
		t.Errorf("LastPlay after CAS refresh = %+v, want the play to survive", refreshed.LastPlay)
	}
	if refreshed.CategoryMap["财经"] != 2 {
		t.Errorf("CategoryMap after CAS refresh = %+v, want the refreshed map", refreshed.CategoryMap)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("re-Open: %v", err)
	}
	defer reopened.Close()
	got, err = reopened.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig after reopen: %v", err)
	}
	if got.LastPlay[model.KeyName] != "体育台" || got.CategoryMap["体育"] != 1 {
		t.Errorf("after reopen LastPlay=%+v CategoryMap=%+v", got.LastPlay, got.CategoryMap)
	}

	raw, err := reopened.ExportBackup()
	if err != nil {
		t.Fatalf("ExportBackup: %v", err)
	}
	fresh, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open fresh: %v", err)
	}
	defer fresh.Close()
	if _, err := fresh.ImportBackup(raw, BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup: %v", err)
	}
	restored, err := fresh.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig after import: %v", err)
	}
	if restored.LastPlay[model.KeyName] != "体育台" || restored.LastPlay[model.KeyURL] != last[model.KeyURL] {
		t.Errorf("restored LastPlay = %+v, want 体育台", restored.LastPlay)
	}
	if restored.CategoryMap["新闻"] != 0 || restored.CategoryMap["体育"] != 1 {
		t.Errorf("restored CategoryMap = %+v, want 新闻=0 体育=1", restored.CategoryMap)
	}

	// An empty channel clears the record; an unknown config is reported, not silently ignored.
	if err := fresh.UpdateConfigLastPlay(cfg.ID, nil); err != nil {
		t.Fatalf("clear UpdateConfigLastPlay: %v", err)
	}
	cleared, err := fresh.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig after clear: %v", err)
	}
	if len(cleared.LastPlay) != 0 {
		t.Errorf("LastPlay after clear = %+v, want empty", cleared.LastPlay)
	}
	if err := fresh.UpdateConfigLastPlay("cfg-missing", last); err == nil || !strings.Contains(err.Error(), "配置不存在") {
		t.Errorf("UpdateConfigLastPlay(missing) err = %v, want 配置不存在", err)
	}
	if err := fresh.UpdateConfigLastPlay("   ", last); err == nil {
		t.Error("UpdateConfigLastPlay accepted an empty config id")
	}
}

// TestRound59ToggleFavoriteMonotonicSeq pins the APTV Ch. 3.3 append order: each newly added
// favorite takes COALESCE(MAX(seq), -1) + 1 inside the toggle transaction, so the first is 0
// and later ones keep increasing instead of every row colliding at 0.
func TestRound59ToggleFavoriteMonotonicSeq(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	add := func(name string) {
		t.Helper()
		ch := model.Channel{
			model.KeyName: name,
			model.KeyURL:  "http://fav.example/" + name + ".m3u8",
		}
		added, err := st.ToggleFavorite(ch)
		if err != nil || !added {
			t.Fatalf("ToggleFavorite(%s) = (%v, %v), want (true, nil)", name, added, err)
		}
	}
	assertSeq := func(want []int) {
		t.Helper()
		favs, err := st.ListFavorites()
		if err != nil {
			t.Fatalf("ListFavorites: %v", err)
		}
		if len(favs) != len(want) {
			t.Fatalf("favorites = %d, want %d", len(favs), len(want))
		}
		for i, fav := range favs {
			if fav.Seq != want[i] {
				t.Errorf("favorite[%d] %q seq = %d, want %d", i, fav.Channel.Name(), fav.Seq, want[i])
			}
		}
	}

	add("一")
	add("二")
	add("三")
	assertSeq([]int{0, 1, 2})

	// Removing a middle row keeps the tail monotonic: the next add continues from the
	// surviving maximum rather than refilling the hole.
	if added, err := st.ToggleFavorite(model.Channel{
		model.KeyName: "二",
		model.KeyURL:  "http://fav.example/二.m3u8",
	}); err != nil || added {
		t.Fatalf("ToggleFavorite remove = (%v, %v), want (false, nil)", added, err)
	}
	add("四")
	assertSeq([]int{0, 2, 3})
}

// TestRound59UserProxyAllowsEmptyPort pins APTV Ch. 3.4: UserProxy.port is a nullable String,
// so an empty port means the protocol default, while any written port still has to be a
// canonical decimal in 1..65535.
func TestRound59UserProxyAllowsEmptyPort(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	httpProxy, err := st.SaveUserProxy(model.UserProxy{Name: "默认端口", Type: "HTTP", Host: "proxy.example"})
	if err != nil {
		t.Fatalf("SaveUserProxy(empty HTTP port): %v", err)
	}
	if httpProxy.Port != "" {
		t.Errorf("persisted port = %q, want empty", httpProxy.Port)
	}
	if got := httpProxy.URLString(); got != "http://proxy.example" {
		t.Errorf("URLString = %q, want http://proxy.example", got)
	}

	socksProxy, err := st.SaveUserProxy(model.UserProxy{Type: "SOCKS5", Host: "127.0.0.1"})
	if err != nil {
		t.Fatalf("SaveUserProxy(empty SOCKS5 port): %v", err)
	}
	if got := socksProxy.URLString(); got != "socks5://127.0.0.1" {
		t.Errorf("URLString = %q, want socks5://127.0.0.1", got)
	}

	// A whitespace-only port normalizes to empty rather than being stored as spaces.
	blank, err := st.SaveUserProxy(model.UserProxy{Type: "HTTP", Host: "blank.example", Port: "   "})
	if err != nil {
		t.Fatalf("SaveUserProxy(blank port): %v", err)
	}
	if blank.Port != "" {
		t.Errorf("whitespace port persisted as %q, want empty", blank.Port)
	}

	list, err := st.ListUserProxies()
	if err != nil {
		t.Fatalf("ListUserProxies: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("proxies = %d, want 3", len(list))
	}
	for _, p := range list {
		if p.Port != "" {
			t.Errorf("proxy %s port = %q, want empty", p.ID, p.Port)
		}
	}

	for _, port := range []string{"0", "99999", "abc", "-1", "+80", "08080", "65536", "80abc"} {
		t.Run("rejects/"+port, func(t *testing.T) {
			if _, err := st.SaveUserProxy(model.UserProxy{Type: "HTTP", Host: "h.example", Port: port}); err == nil {
				t.Fatalf("SaveUserProxy accepted invalid port %q", port)
			}
		})
	}
	for _, port := range []string{"1", "80", "443", "1080", "65535"} {
		t.Run("accepts/"+port, func(t *testing.T) {
			if _, err := st.SaveUserProxy(model.UserProxy{Type: "HTTP", Host: "h.example", Port: port}); err != nil {
				t.Fatalf("SaveUserProxy rejected valid port %q: %v", port, err)
			}
		})
	}

	// Backup validation follows the same rule, so an exported proxy without a port can be
	// restored instead of making the whole backup unimportable.
	raw := round56AuditBackupJSON(t, BackupPayload{UserProxies: []model.UserProxy{
		{ID: "px-empty-port", Name: "备份空端口", Type: "HTTP", Host: "backup.example"},
	}})
	if _, err := st.ImportBackup(raw, BackupRestoreMerge); err != nil {
		t.Fatalf("ImportBackup with empty proxy port: %v", err)
	}
}

// TestRound59SchemaVersion3AddsPlaybackColumns pins the 2 -> 3 migration: a database stamped
// at the previous version gains last_play_json/category_map_json on Open and keeps working.
func TestRound59SchemaVersion3AddsPlaybackColumns(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v2.db")
	raw, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	raw.SetMaxOpenConns(1)
	_, err = raw.Exec(`
CREATE TABLE configs (
	id TEXT PRIMARY KEY, title TEXT NOT NULL, config_type TEXT NOT NULL,
	channels_json TEXT NOT NULL DEFAULT '[]', created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
);
INSERT INTO configs (id, title, config_type, channels_json, created_at, updated_at)
VALUES ('cfg-v2', '旧版配置', 'remote', '[{"name":"旧频道","url":"http://old.example/1.m3u8"}]', 1700000000, 1700000000);
CREATE TABLE favorites (key TEXT PRIMARY KEY, channel_json TEXT NOT NULL, seq INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL);
PRAGMA user_version = 2;`)
	closeErr := raw.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatalf("seed v2 db: %v", err)
	}

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open v2 db: %v", err)
	}
	defer st.Close()

	var version int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != storeSchemaVersion {
		t.Fatalf("user_version = %d, want %d", version, storeSchemaVersion)
	}
	for _, column := range []string{"last_play_json", "category_map_json"} {
		var n int
		if err := st.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('configs') WHERE name = ?`, column).Scan(&n); err != nil {
			t.Fatalf("look up configs.%s: %v", column, err)
		}
		if n != 1 {
			t.Fatalf("configs.%s column missing after upgrade", column)
		}
	}

	cfg, err := st.GetConfig("cfg-v2")
	if err != nil {
		t.Fatalf("GetConfig upgraded row: %v", err)
	}
	if len(cfg.Channels) != 1 || cfg.Channels[0].Name() != "旧频道" {
		t.Fatalf("upgraded channels = %+v", cfg.Channels)
	}
	if len(cfg.LastPlay) != 0 || len(cfg.CategoryMap) != 0 {
		t.Fatalf("upgraded caches = %+v / %+v, want empty", cfg.LastPlay, cfg.CategoryMap)
	}

	last := model.Channel{model.KeyName: "旧频道", model.KeyURL: "http://old.example/1.m3u8"}
	if err := st.UpdateConfigLastPlay("cfg-v2", last); err != nil {
		t.Fatalf("UpdateConfigLastPlay on upgraded db: %v", err)
	}
	cfg, err = st.GetConfig("cfg-v2")
	if err != nil {
		t.Fatalf("GetConfig after play: %v", err)
	}
	if cfg.LastPlay[model.KeyName] != "旧频道" {
		t.Errorf("LastPlay = %+v, want 旧频道", cfg.LastPlay)
	}
}
