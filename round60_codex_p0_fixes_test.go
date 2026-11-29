package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"kankan/internal/browser"
	"kankan/internal/model"
	"kankan/internal/store"
)

// round60RawDB opens a second SQLite connection to path so a test can simulate a
// background writer or corrupt one column while the app's store stays usable.
func round60RawDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open raw sqlite connection: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// round60FileStore opens a file-backed store so a test can close it to simulate an
// unreadable database and later reopen it to inspect what was persisted.
func round60FileStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kankan.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("open store %s: %v", path, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, path
}

// round60WritableConfig is a lazy inactive local config with two saved channels.
func round60WritableConfig() *model.Config {
	return &model.Config{
		ID:    "cfg-r60-lazy-local",
		Title: "本地配置",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "原有频道甲", model.KeyURL: "http://local.example/1.m3u8"},
			{model.KeyName: "原有频道乙", model.KeyURL: "http://local.example/2.m3u8"},
		},
	}
}

// round60ActiveConfig is the selected config, keeping the lazy target inactive.
func round60ActiveConfig() *model.Config {
	return &model.Config{
		ID:       "cfg-r60-active",
		Title:    "当前配置",
		Type:     model.ConfigTypeLocal,
		Seq:      1,
		Channels: []model.Channel{{model.KeyName: "当前频道", model.KeyURL: "http://active.example/1.m3u8"}},
	}
}

// TestRound60CodexInactiveCategoryAddPreservesChannels is the P0 #1a regression: adding a
// category to a cold-start inactive config must load its persisted channels first instead of
// cloning the empty metadata summary over them.
func TestRound60CodexInactiveCategoryAddPreservesChannels(t *testing.T) {
	st := openMemoryStore(t)
	target := round60WritableConfig()
	round59SaveConfig(t, st, target, false)
	round59SaveConfig(t, st, round60ActiveConfig(), true)

	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)

	got := a.findConfigByID(target.ID)
	if got == nil {
		t.Fatal("cold start lost the inactive config")
	}
	if len(got.Channels) != 0 || a.channelsLoaded[target.ID] {
		t.Fatalf("inactive config must start as a lazy summary: channels=%d loaded=%v",
			len(got.Channels), a.channelsLoaded[target.ID])
	}

	if err := a.addCategoryToConfig(got, "新增分类"); err != nil {
		t.Fatalf("category add on a lazy config failed: %v", err)
	}
	if !a.channelsLoaded[target.ID] || len(got.Channels) != 2 {
		t.Fatalf("category add must hydrate the in-memory config: channels=%d loaded=%v",
			len(got.Channels), a.channelsLoaded[target.ID])
	}
	if !slices.Contains(got.CategoryList, "新增分类") {
		t.Fatalf("in-memory category list = %v, want 新增分类", got.CategoryList)
	}

	fresh, err := st.GetConfig(target.ID)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if len(fresh.Channels) != 2 {
		t.Fatalf("category add erased saved channels: got %d, want 2", len(fresh.Channels))
	}
	if !slices.Contains(fresh.CategoryList, "新增分类") {
		t.Fatalf("persisted category list = %v, want 新增分类", fresh.CategoryList)
	}
}

// TestRound60CodexInactiveCategoryAddReadFailureAborts proves the same P0 path never saves
// on a failed hydration: the user gets a 读取配置失败 error and SQLite keeps its channels.
func TestRound60CodexInactiveCategoryAddReadFailureAborts(t *testing.T) {
	st, path := round60FileStore(t)
	target := round60WritableConfig()
	round59SaveConfig(t, st, target, false)
	round59SaveConfig(t, st, round60ActiveConfig(), true)

	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	got := a.findConfigByID(target.ID)
	if got == nil || len(got.Channels) != 0 {
		t.Fatalf("expected a lazy summary, got %+v", got)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	err := a.addCategoryToConfig(got, "无法写入的分类")
	if err == nil {
		t.Fatal("category add on an unreadable row must fail")
	}
	if !strings.Contains(err.Error(), "读取配置失败") {
		t.Fatalf("error %q does not explain the unreadable config", err)
	}
	if a.channelsLoaded[target.ID] {
		t.Fatal("failed hydration must not mark the config as loaded")
	}
	if len(got.Channels) != 0 {
		t.Fatalf("failed hydration must not invent channels: %d", len(got.Channels))
	}

	reopened, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	fresh, err := reopened.GetConfig(target.ID)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if len(fresh.Channels) != 2 {
		t.Fatalf("failed category add erased saved channels: got %d, want 2", len(fresh.Channels))
	}
	if slices.Contains(fresh.CategoryList, "无法写入的分类") {
		t.Fatal("failed category add persisted its category")
	}
}

// TestRound60CodexInactiveBrowserSniffedChannelAddPreservesChannels covers the other P0 #1a
// caller: adding a sniffed stream must append to the chosen inactive config's saved channels.
func TestRound60CodexInactiveBrowserSniffedChannelAddPreservesChannels(t *testing.T) {
	st := openMemoryStore(t)
	target := round60WritableConfig()
	round59SaveConfig(t, st, target, false)
	// A non-writable active config makes browserWritableConfig fall through to target.
	active := &model.Config{
		ID:        "cfg-r60-active-remote",
		Title:     "远程当前配置",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "http://provider.example/list.m3u",
		Seq:       0,
		Channels:  []model.Channel{{model.KeyName: "远程频道", model.KeyURL: "http://provider.example/1.m3u8"}},
	}
	round59SaveConfig(t, st, active, true)

	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	got := a.findConfigByID(target.ID)
	if got == nil || len(got.Channels) != 0 || a.channelsLoaded[target.ID] {
		t.Fatalf("expected a lazy writable config, got %+v loaded=%v", got, a.channelsLoaded[target.ID])
	}

	stream := browser.SniffedStream{
		URL:       "http://sniff.example/live.m3u8",
		PageTitle: "嗅探频道",
		Format:    "hls",
	}
	if err := a.browserAddStreamToConfig(stream); err != nil {
		t.Fatalf("add sniffed stream to lazy config: %v", err)
	}
	if !a.channelsLoaded[target.ID] || len(got.Channels) != 3 {
		t.Fatalf("sniffed add must hydrate and append: channels=%d loaded=%v",
			len(got.Channels), a.channelsLoaded[target.ID])
	}

	fresh, err := st.GetConfig(target.ID)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if len(fresh.Channels) != 3 {
		t.Fatalf("sniffed add lost saved channels: got %d, want 3", len(fresh.Channels))
	}
	names := map[string]bool{}
	for _, ch := range fresh.Channels {
		names[ch.Name()] = true
	}
	for _, want := range []string{"原有频道甲", "原有频道乙", "嗅探频道"} {
		if !names[want] {
			t.Fatalf("persisted channels %v missing %q", names, want)
		}
	}
}

// TestRound60CodexFailedRefreshAbortsOnUnhydratedConfig is the P0 #1b regression: when the
// target row cannot be loaded, manual and batch refresh must abort that config instead of
// snapshotting its empty summary and later saving it with Invalid=true.
func TestRound60CodexFailedRefreshAbortsOnUnhydratedConfig(t *testing.T) {
	st, path := round60FileStore(t)
	target := &model.Config{
		ID:        "cfg-r60-refresh-remote",
		Title:     "远程配置",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "http://provider.example/list.m3u",
		Channels: []model.Channel{
			{model.KeyName: "远程频道甲", model.KeyURL: "http://provider.example/1.m3u8"},
			{model.KeyName: "远程频道乙", model.KeyURL: "http://provider.example/2.m3u8"},
		},
	}
	round59SaveConfig(t, st, target, false)
	round59SaveConfig(t, st, round60ActiveConfig(), true)

	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	got := a.findConfigByID(target.ID)
	if got == nil || len(got.Channels) != 0 || a.channelsLoaded[target.ID] {
		t.Fatalf("expected a lazy remote summary, got %+v loaded=%v", got, a.channelsLoaded[target.ID])
	}

	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	// Manual single-config refresh: hydrate failure aborts before any snapshot.
	a.refreshConfigAsync(got)
	if a.busyMessage != "" {
		t.Fatalf("aborted refresh left a busy state %q", a.busyMessage)
	}
	if a.channelsLoaded[target.ID] {
		t.Fatal("failed hydration must not mark the config as loaded")
	}
	if !round60HasNoticeContaining(a, "读取配置失败") {
		t.Fatalf("refresh abort did not surface the read failure: %+v", a.scopedNotices)
	}

	// Batch refresh: the same config must be counted as failed, never snapshotted.
	a.scopedNotices = nil
	a.refreshConfigIDsWithContextAsync(context.Background(), []string{target.ID}, false)
	if a.busyMessage != "" {
		t.Fatalf("aborted batch refresh left a busy state %q", a.busyMessage)
	}
	if !round60HasNoticeContaining(a, "读取配置失败") {
		t.Fatalf("batch refresh abort did not surface the read failure: %+v", a.scopedNotices)
	}

	reopened, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	fresh, err := reopened.GetConfig(target.ID)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if len(fresh.Channels) != 2 {
		t.Fatalf("aborted refresh erased saved channels: got %d, want 2", len(fresh.Channels))
	}
	if fresh.Invalid {
		t.Fatal("aborted refresh marked the config invalid")
	}
}

func round60HasNoticeContaining(a *app, want string) bool {
	for _, n := range a.scopedNotices {
		if strings.Contains(n.toast.Title, want) {
			return true
		}
	}
	return false
}

// TestRound60CodexFailedRefreshPrepareKeepsChannels pins the belt-and-suspenders guard in
// prepareRefreshedConfig and applyRefreshResult: a failed provider refresh on a summary must
// serialize the authoritative channels from SQLite, or abort when the row is unreadable.
func TestRound60CodexFailedRefreshPrepareKeepsChannels(t *testing.T) {
	t.Run("prepare loads channels", func(t *testing.T) {
		st := openMemoryStore(t)
		target := &model.Config{
			ID:        "cfg-r60-prepare-remote",
			Title:     "远程配置",
			Type:      model.ConfigTypeRemote,
			RemoteURL: "http://provider.example/list.m3u",
			Channels: []model.Channel{
				{model.KeyName: "远程频道甲", model.KeyURL: "http://provider.example/1.m3u8"},
				{model.KeyName: "远程频道乙", model.KeyURL: "http://provider.example/2.m3u8"},
			},
		}
		round59SaveConfig(t, st, target, false)
		a := newAppWithStore(st)
		t.Cleanup(a.shutdown)
		base := shallowCloneConfig(a.findConfigByID(target.ID))
		if len(base.Channels) != 0 || base.ChannelCount != 2 {
			t.Fatalf("expected a summary base, got channels=%d count=%d", len(base.Channels), base.ChannelCount)
		}
		snapshot := shallowCloneConfig(base)
		prepared, err := prepareRefreshedConfig(base, nil, snapshot, errors.New("provider down"), st)
		if err != nil {
			t.Fatalf("prepare failed refresh: %v", err)
		}
		if !prepared.Config.Invalid {
			t.Fatal("failed refresh must mark the config invalid")
		}
		if len(prepared.Config.Channels) != 2 {
			t.Fatalf("failed refresh serialized %d channels, want the 2 saved ones", len(prepared.Config.Channels))
		}
		newRev, err := st.SavePreparedConfigCAS(prepared, base.Rev)
		if err != nil {
			t.Fatalf("save prepared failed refresh: %v", err)
		}
		_ = newRev
		fresh, err := st.GetConfig(target.ID)
		if err != nil {
			t.Fatalf("reload config: %v", err)
		}
		if len(fresh.Channels) != 2 || !fresh.Invalid {
			t.Fatalf("saved failed refresh erased channels or lost invalid state: channels=%d invalid=%v",
				len(fresh.Channels), fresh.Invalid)
		}
	})

	t.Run("prepare aborts on unreadable row", func(t *testing.T) {
		st, _ := round60FileStore(t)
		target := &model.Config{
			ID:        "cfg-r60-prepare-broken",
			Title:     "远程配置",
			Type:      model.ConfigTypeRemote,
			RemoteURL: "http://provider.example/list.m3u",
			Channels:  []model.Channel{{model.KeyName: "远程频道", model.KeyURL: "http://provider.example/1.m3u8"}},
		}
		round59SaveConfig(t, st, target, false)
		a := newAppWithStore(st)
		t.Cleanup(a.shutdown)
		base := shallowCloneConfig(a.findConfigByID(target.ID))
		if err := st.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
		if _, err := prepareRefreshedConfig(base, nil, shallowCloneConfig(base), errors.New("provider down"), st); err == nil {
			t.Fatal("prepare of a summary with an unreadable row must abort")
		} else if !strings.Contains(err.Error(), "读取配置失败") {
			t.Fatalf("abort error %q does not explain the unreadable config", err)
		}
	})

	t.Run("apply refresh result loads channels", func(t *testing.T) {
		st := openMemoryStore(t)
		target := &model.Config{
			ID:        "cfg-r60-apply-remote",
			Title:     "远程配置",
			Type:      model.ConfigTypeRemote,
			RemoteURL: "http://provider.example/list.m3u",
			Channels: []model.Channel{
				{model.KeyName: "远程频道甲", model.KeyURL: "http://provider.example/1.m3u8"},
				{model.KeyName: "远程频道乙", model.KeyURL: "http://provider.example/2.m3u8"},
			},
		}
		round59SaveConfig(t, st, target, false)
		a := newAppWithStore(st)
		t.Cleanup(a.shutdown)
		live := a.findConfigByID(target.ID)
		if len(live.Channels) != 0 {
			t.Fatalf("expected a lazy summary, got %d channels", len(live.Channels))
		}
		applied, err := a.applyRefreshResult(target.ID, a.configRevs[target.ID], nil,
			shallowCloneConfig(live), errors.New("provider down"))
		if err != nil || !applied {
			t.Fatalf("apply failed refresh: applied=%v err=%v", applied, err)
		}
		fresh, err := st.GetConfig(target.ID)
		if err != nil {
			t.Fatalf("reload config: %v", err)
		}
		if len(fresh.Channels) != 2 || !fresh.Invalid {
			t.Fatalf("applyRefreshResult erased channels or lost invalid state: channels=%d invalid=%v",
				len(fresh.Channels), fresh.Invalid)
		}
	})
}

// TestRound60CodexArchiveFailedRereadInvalidatesChannels is the P0 #1c regression: when the
// full-row reread after an archive fails, the stale in-memory channels must not keep a current
// revision. They are dropped (metadata preserved) so the next mutation reloads from SQLite.
func TestRound60CodexArchiveFailedRereadInvalidatesChannels(t *testing.T) {
	st, path := round60FileStore(t)
	target := round60WritableConfig()
	round59SaveConfig(t, st, target, false)
	round59SaveConfig(t, st, round60ActiveConfig(), true)

	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	live := a.findConfigByID(target.ID)
	if live == nil || len(live.Channels) != 0 {
		t.Fatalf("expected a lazy summary, got %+v", live)
	}
	origRev := live.Rev

	raw := round60RawDB(t, path)
	// A background channel write commits before the archive and bumps the row rev.
	if _, err := raw.Exec(`UPDATE configs SET rev = rev + 1 WHERE id = ?`, target.ID); err != nil {
		t.Fatalf("simulate background rev bump: %v", err)
	}
	var channelsJSON string
	if err := raw.QueryRow(`SELECT channels_json FROM configs WHERE id = ?`, target.ID).Scan(&channelsJSON); err != nil {
		t.Fatalf("read channels_json: %v", err)
	}
	// Corrupt the channel payload so the full-row reread fails while the metadata-only
	// archive UPDATE still succeeds.
	if _, err := raw.Exec(`UPDATE configs SET channels_json = '{broken' WHERE id = ?`, target.ID); err != nil {
		t.Fatalf("corrupt channels_json: %v", err)
	}

	if err := a.toggleArchiveConfig(live); err != nil {
		t.Fatalf("archive config: %v", err)
	}
	if !live.Archive {
		t.Fatal("archive flag was not applied")
	}
	if live.Rev != origRev+2 {
		t.Fatalf("archive rev = %d, want %d", live.Rev, origRev+2)
	}
	if a.channelsLoaded[target.ID] {
		t.Fatal("failed reread must clear channelsLoaded so stale channels cannot pass CAS")
	}
	if len(live.Channels) != 0 {
		t.Fatalf("failed reread must drop stale channels, got %d", len(live.Channels))
	}
	if live.ChannelCount != 2 {
		t.Fatalf("failed reread must preserve summary metadata: ChannelCount=%d, want 2", live.ChannelCount)
	}

	// Restore the payload: the next mutation must reload it and keep the saved channels.
	if _, err := raw.Exec(`UPDATE configs SET channels_json = ? WHERE id = ?`, channelsJSON, target.ID); err != nil {
		t.Fatalf("restore channels_json: %v", err)
	}
	if err := a.addCategoryToConfig(live, "归档后分类"); err != nil {
		t.Fatalf("mutation after failed reread: %v", err)
	}
	if !a.channelsLoaded[target.ID] || len(live.Channels) != 2 {
		t.Fatalf("mutation did not reload authoritative channels: channels=%d loaded=%v",
			len(live.Channels), a.channelsLoaded[target.ID])
	}
	fresh, err := st.GetConfig(target.ID)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if len(fresh.Channels) != 2 {
		t.Fatalf("stale channels overwrote the intervening write: got %d channels, want 2", len(fresh.Channels))
	}
	if !slices.Contains(fresh.CategoryList, "归档后分类") {
		t.Fatalf("category mutation was not persisted: %v", fresh.CategoryList)
	}
}

// TestRound60CodexMetadataEditFailedRereadInvalidatesChannels covers the same P0 #1c rule on
// the Edit Config path: a metadata save that lands after a background revision bump must not
// leave stale channels with the new rev.
func TestRound60CodexMetadataEditFailedRereadInvalidatesChannels(t *testing.T) {
	st, path := round60FileStore(t)
	target := round60WritableConfig()
	round59SaveConfig(t, st, target, false)
	round59SaveConfig(t, st, round60ActiveConfig(), true)

	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	cur := a.findConfigByID(target.ID)
	if cur == nil || len(cur.Channels) != 0 {
		t.Fatalf("expected a lazy summary, got %+v", cur)
	}
	origRev := cur.Rev

	raw := round60RawDB(t, path)
	if _, err := raw.Exec(`UPDATE configs SET rev = rev + 1 WHERE id = ?`, target.ID); err != nil {
		t.Fatalf("simulate background rev bump: %v", err)
	}
	var channelsJSON string
	if err := raw.QueryRow(`SELECT channels_json FROM configs WHERE id = ?`, target.ID).Scan(&channelsJSON); err != nil {
		t.Fatalf("read channels_json: %v", err)
	}
	if _, err := raw.Exec(`UPDATE configs SET channels_json = '{broken' WHERE id = ?`, target.ID); err != nil {
		t.Fatalf("corrupt channels_json: %v", err)
	}

	a.openEditConfigModal(cur)
	a.editCfgTitle = "重命名后的配置"
	a.saveEditedConfig()
	if a.editCfgError != "" {
		t.Fatalf("metadata edit failed: %q", a.editCfgError)
	}
	if cur.Title != "重命名后的配置" {
		t.Fatalf("metadata edit did not apply the title: %q", cur.Title)
	}
	if cur.Rev != origRev+2 {
		t.Fatalf("metadata edit rev = %d, want %d", cur.Rev, origRev+2)
	}
	if a.channelsLoaded[target.ID] {
		t.Fatal("failed reread must clear channelsLoaded so stale channels cannot pass CAS")
	}
	if len(cur.Channels) != 0 {
		t.Fatalf("failed reread must drop stale channels, got %d", len(cur.Channels))
	}
	if cur.ChannelCount != 2 {
		t.Fatalf("failed reread must preserve summary metadata: ChannelCount=%d, want 2", cur.ChannelCount)
	}

	if _, err := raw.Exec(`UPDATE configs SET channels_json = ? WHERE id = ?`, channelsJSON, target.ID); err != nil {
		t.Fatalf("restore channels_json: %v", err)
	}
	if err := a.addCategoryToConfig(cur, "编辑后分类"); err != nil {
		t.Fatalf("mutation after failed reread: %v", err)
	}
	fresh, err := st.GetConfig(target.ID)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if len(fresh.Channels) != 2 {
		t.Fatalf("stale channels overwrote the intervening write: got %d channels, want 2", len(fresh.Channels))
	}
	if fresh.Title != "重命名后的配置" || !slices.Contains(fresh.CategoryList, "编辑后分类") {
		t.Fatalf("persisted metadata/category regressed: title=%q categories=%v", fresh.Title, fresh.CategoryList)
	}
}

// TestRound60CodexBannedCategoryFailedRereadInvalidatesChannels covers the audited sibling of
// the P0 #1c rule: the category-visibility toggle is also a metadata-only write, so a failed
// full-row reread must drop stale channels instead of pairing them with the new revision.
func TestRound60CodexBannedCategoryFailedRereadInvalidatesChannels(t *testing.T) {
	st, path := round60FileStore(t)
	target := round60WritableConfig()
	round59SaveConfig(t, st, target, false)
	round59SaveConfig(t, st, round60ActiveConfig(), true)

	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	live := a.findConfigByID(target.ID)
	if live == nil || len(live.Channels) != 0 {
		t.Fatalf("expected a lazy summary, got %+v", live)
	}
	origRev := live.Rev

	raw := round60RawDB(t, path)
	if _, err := raw.Exec(`UPDATE configs SET rev = rev + 1 WHERE id = ?`, target.ID); err != nil {
		t.Fatalf("simulate background rev bump: %v", err)
	}
	var channelsJSON string
	if err := raw.QueryRow(`SELECT channels_json FROM configs WHERE id = ?`, target.ID).Scan(&channelsJSON); err != nil {
		t.Fatalf("read channels_json: %v", err)
	}
	if _, err := raw.Exec(`UPDATE configs SET channels_json = '{broken' WHERE id = ?`, target.ID); err != nil {
		t.Fatalf("corrupt channels_json: %v", err)
	}

	a.toggleBanCategory(live, "被隐藏分类")
	if live.Rev != origRev+2 {
		t.Fatalf("visibility toggle rev = %d, want %d", live.Rev, origRev+2)
	}
	if !slices.Contains(live.BanCategoryList, "被隐藏分类") {
		t.Fatalf("visibility toggle was not applied: %v", live.BanCategoryList)
	}
	if a.channelsLoaded[target.ID] {
		t.Fatal("failed reread must clear channelsLoaded so stale channels cannot pass CAS")
	}
	if len(live.Channels) != 0 {
		t.Fatalf("failed reread must drop stale channels, got %d", len(live.Channels))
	}
	if live.ChannelCount != 2 {
		t.Fatalf("failed reread must preserve summary metadata: ChannelCount=%d, want 2", live.ChannelCount)
	}

	if _, err := raw.Exec(`UPDATE configs SET channels_json = ? WHERE id = ?`, channelsJSON, target.ID); err != nil {
		t.Fatalf("restore channels_json: %v", err)
	}
	if err := a.addCategoryToConfig(live, "可见性之后分类"); err != nil {
		t.Fatalf("mutation after failed reread: %v", err)
	}
	fresh, err := st.GetConfig(target.ID)
	if err != nil {
		t.Fatalf("reload config: %v", err)
	}
	if len(fresh.Channels) != 2 {
		t.Fatalf("stale channels overwrote the intervening write: got %d channels, want 2", len(fresh.Channels))
	}
	if !slices.Contains(fresh.BanCategoryList, "被隐藏分类") ||
		!slices.Contains(fresh.CategoryList, "可见性之后分类") {
		t.Fatalf("metadata regressed: ban=%v categories=%v", fresh.BanCategoryList, fresh.CategoryList)
	}
}

// TestRound60CodexActiveConfigRetriesHydration is the P2 #2 regression: a replacement config
// adopted while SQLite was unreadable must heal once the store is readable again instead of
// staying permanently empty.
func TestRound60CodexActiveConfigRetriesHydration(t *testing.T) {
	st, path := round60FileStore(t)
	active := &model.Config{
		ID:    "cfg-r60-active-retry",
		Title: "当前配置",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "当前频道甲", model.KeyURL: "http://active.example/1.m3u8"},
			{model.KeyName: "当前频道乙", model.KeyURL: "http://active.example/2.m3u8"},
		},
	}
	round59SaveConfig(t, st, active, true)

	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	cfg := a.findConfigByID(active.ID)
	if cfg == nil || len(cfg.Channels) != 2 {
		t.Fatalf("cold start must hydrate the active config, got %+v", cfg)
	}

	// Simulate a failed adoption: the active config is a summary and the store is unreadable.
	cfg.Channels = nil
	cfg.ChannelCount = 2
	delete(a.channelsLoaded, active.ID)
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if got := a.activeConfig(); got == nil || len(got.Channels) != 0 {
		t.Fatalf("expected the active config to stay a summary while the store is unreadable, got %+v", got)
	}
	if a.channelsLoaded[active.ID] {
		t.Fatal("failed hydration must not mark the active config as loaded")
	}

	reopened, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	a.store = reopened

	got := a.activeConfig()
	if got == nil || len(got.Channels) != 2 {
		t.Fatalf("activeConfig did not retry hydration after the store became readable: %+v", got)
	}
	if !a.channelsLoaded[active.ID] {
		t.Fatal("successful retry must mark the active config as loaded")
	}
}

// round60RoundTripFunc adapts a function to http.RoundTripper.
type round60RoundTripFunc func(*http.Request) (*http.Response, error)

func (f round60RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// round60PolicyClient builds a client standing in for one transport policy.
func round60PolicyClient(body string) *http.Client {
	return &http.Client{Transport: round60RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/html"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})}
}

// TestRound60CodexSmartAddPolicyKeyInvalidatesOnSystemProxyChange is the P2 #8 regression:
// the sniffer cache must be keyed by transport policy, not by *http.Client pointer, so a
// managed system-proxy client whose OS/env route changed gets a fresh classifier; the cache
// must also stay bounded and be dropped on shutdown.
func TestRound60CodexSmartAddPolicyKeyInvalidatesOnSystemProxyChange(t *testing.T) {
	for _, name := range []string{
		"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy",
		"ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy",
	} {
		t.Setenv(name, "")
	}

	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(a.shutdown)
	a.settings.useSystemHTTPProxy = true
	a.settings.useCustomProxy = false

	const probe = "http://smart-add-policy.example/live"
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:18801")
	t.Setenv("http_proxy", "http://127.0.0.1:18801")
	keyBefore := a.playlistSnifferPolicyKey(nil, probe)
	snifferBefore := a.playlistSnifferForPolicyKey(keyBefore, round60PolicyClient("<html>login</html>"))

	// The same policy reuses its sniffer even through a different client pointer: the key is
	// the route, not the pointer.
	if again := a.playlistSnifferForPolicyKey(keyBefore, round60PolicyClient("<html>other</html>")); again != snifferBefore {
		t.Fatal("the same transport policy did not reuse its PlaylistSniffer")
	}

	t.Setenv("HTTP_PROXY", "http://127.0.0.1:18802")
	t.Setenv("http_proxy", "http://127.0.0.1:18802")
	keyAfter := a.playlistSnifferPolicyKey(nil, probe)
	if keyAfter == keyBefore {
		t.Fatal("a changed system proxy kept the cached transport policy key")
	}
	if again := a.playlistSnifferForPolicyKey(keyAfter, round60PolicyClient("<html>login</html>")); again == snifferBefore {
		t.Fatal("a changed system proxy replayed the previous policy's PlaylistSniffer")
	}

	// Candidate keys honor the config's own route before the global policy.
	directCfg := &model.Config{Type: model.ConfigTypeLocal}
	directCfg.SetDirectProxy(true)
	if got := a.playlistSnifferPolicyKey(directCfg, probe); got != "direct" {
		t.Fatalf("direct config policy key = %q, want direct", got)
	}
	a.userProxies = []model.UserProxy{{
		ID: "proxy-r60", Name: "代理", Type: "HTTP", Host: "127.0.0.1", Port: "9000",
	}}
	namedCfg := &model.Config{Type: model.ConfigTypeLocal, ProxyID: "proxy-r60"}
	wantNamed := "proxy:HTTP:http://127.0.0.1:9000"
	if got := a.playlistSnifferPolicyKey(namedCfg, probe); got != wantNamed {
		t.Fatalf("named proxy policy key = %q, want %q", got, wantNamed)
	}
	directCfg2 := &model.Config{Type: model.ConfigTypeLocal}
	directCfg2.SetDirectProxy(false)
	a.settings.useSystemHTTPProxy = false
	a.settings.useCustomProxy = true
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = "127.0.0.1:9100"
	if got := a.playlistSnifferPolicyKey(directCfg2, probe); got != "proxy:HTTP:127.0.0.1:9100" {
		t.Fatalf("global custom proxy policy key = %q", got)
	}

	// Bounded: inserting many policies never grows the cache past the cap.
	for i := 0; i < maxPlaylistSniffersPerApp*3; i++ {
		a.playlistSnifferForPolicyKey(fmt.Sprintf("round60-policy-%d", i), round60PolicyClient("<html></html>"))
	}
	cache := a.playlistSnifferCache()
	cache.mu.Lock()
	entries, keys := len(cache.entries), len(cache.keys)
	cache.mu.Unlock()
	if entries > maxPlaylistSniffersPerApp || keys > maxPlaylistSniffersPerApp {
		t.Fatalf("sniffer cache grew past its bound: entries=%d keys=%d cap=%d",
			entries, keys, maxPlaylistSniffersPerApp)
	}

	// Legacy per-client isolation stays bounded too.
	for i := 0; i < maxPlaylistSniffersPerApp*3; i++ {
		a.playlistSnifferForClient(round60PolicyClient("<html></html>"))
	}
	cache.mu.Lock()
	entries, keys = len(cache.entries), len(cache.keys)
	cache.mu.Unlock()
	if entries > maxPlaylistSniffersPerApp || keys > maxPlaylistSniffersPerApp {
		t.Fatalf("client-keyed sniffer cache grew past its bound: entries=%d keys=%d", entries, keys)
	}

	// Shutdown (or an explicit policy reset) drops the whole per-app cache.
	a.clearPlaylistSniffers()
	if _, ok := playlistSnifferCaches.Load(a); ok {
		t.Fatal("clearPlaylistSniffers left the app's sniffer cache behind")
	}
}
