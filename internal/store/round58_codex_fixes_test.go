package store

// Round58 Codex sign-off fixes: a recreated config must never reuse a prior
// revision, and a backup restore must re-establish the browser bookmark
// uniqueness and active-count invariants.

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"kankan/internal/model"
)

// TestRound58CodexSaveConfigRecreateAllocatesFreshRev reproduces P0-1: a config
// deleted by a replace restore and recreated through SaveConfig under the same
// ID must receive a revision above the persistent high-water mark, so a stale
// CAS still carrying the deleted row's revision fails with ErrConfigConflict.
func TestRound58CodexSaveConfigRecreateAllocatesFreshRev(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	if err := st.SaveConfig(&model.Config{
		ID:        "cfg-recreate",
		Title:     "原始配置",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://rev.example/original.m3u",
	}); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	staleRev, err := st.GetConfigRev("cfg-recreate")
	if err != nil {
		t.Fatalf("GetConfigRev: %v", err)
	}
	if staleRev != 1 {
		t.Fatalf("seed rev = %d, want 1", staleRev)
	}

	// An in-flight refresh prepared while the row was at rev 1.
	stalePrep, err := PrepareConfigSave(&model.Config{
		ID:        "cfg-recreate",
		Title:     "过期刷新结果",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://rev.example/stale.m3u",
	})
	if err != nil {
		t.Fatalf("PrepareConfigSave: %v", err)
	}

	// A replace restore carrying no configs deletes the row; the persistent
	// revision sequence survives the wipe.
	if _, err := st.ImportBackup(round58Marshal(t, round58Payload(nil)), BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup(empty replace): %v", err)
	}
	if _, err := st.GetConfig("cfg-recreate"); err == nil {
		t.Fatal("cfg-recreate survived the empty replace restore")
	}

	// The ordinary save path recreates the same ID and must allocate its insert
	// revision above the sequence instead of restarting at 1.
	if err := st.SaveConfig(&model.Config{
		ID:        "cfg-recreate",
		Title:     "重新创建",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://rev.example/recreated.m3u",
	}); err != nil {
		t.Fatalf("SaveConfig recreate: %v", err)
	}
	recreatedRev, err := st.GetConfigRev("cfg-recreate")
	if err != nil {
		t.Fatalf("GetConfigRev after recreate: %v", err)
	}
	if recreatedRev <= staleRev {
		t.Fatalf("recreated rev = %d, want strictly above the stale rev %d", recreatedRev, staleRev)
	}

	if _, err := st.SavePreparedConfigCAS(stalePrep, staleRev); !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("stale CAS at rev %d err = %v, want ErrConfigConflict", staleRev, err)
	}
	got, err := st.GetConfig("cfg-recreate")
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if got.RemoteURL != "https://rev.example/recreated.m3u" || got.Title != "重新创建" {
		t.Fatalf("stale CAS overwrote the recreated config: %+v", got)
	}
}

// TestRound58CodexRestoreReconcilesBrowserBookmarks reproduces P1-1: restoring
// backups must never leave two active bookmarks for the same normalized URL or
// more than MaxBrowserBookmarks active entries.
func TestRound58CodexRestoreReconcilesBrowserBookmarks(t *testing.T) {
	t.Run("duplicate normalized urls", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		// The target store already holds the page under its own record ID; it is the
		// newest of the three rows and must be the one that stays visible.
		if _, err := st.UpsertBrowserBookmark(model.BrowserBookmark{
			RecordID:   "bmk-existing",
			Title:      "现有",
			URL:        "https://Example.com/page",
			Position:   1500,
			ModifiedAt: time.Unix(1700002000, 0),
		}); err != nil {
			t.Fatalf("UpsertBrowserBookmark: %v", err)
		}

		payload := round58Payload(func(p *BackupPayload) {
			p.BrowserBookmarks = []model.BrowserBookmark{
				{
					RecordID: "bmk-old", Title: "旧", URL: "HTTPS://Example.COM/page",
					Position: 1000, ModifiedAt: time.Unix(1700000000, 0),
				},
				{
					RecordID: "bmk-new", Title: "新", URL: "https://example.com/page",
					Position: 2000, ModifiedAt: time.Unix(1700001000, 0),
				},
			}
		})
		if _, err := st.ImportBackup(round58Marshal(t, payload), BackupRestoreMerge); err != nil {
			t.Fatalf("ImportBackup(merge): %v", err)
		}

		active, err := st.ListBrowserBookmarks()
		if err != nil {
			t.Fatalf("ListBrowserBookmarks: %v", err)
		}
		if len(active) != 1 || active[0].RecordID != "bmk-existing" {
			t.Fatalf("active bookmarks = %+v, want only the newest record", active)
		}
		var total, removed int
		if err := st.db.QueryRow(
			`SELECT COUNT(1), COALESCE(SUM(is_removed), 0) FROM browser_bookmarks`,
		).Scan(&total, &removed); err != nil {
			t.Fatalf("count bookmark rows: %v", err)
		}
		if total != 3 || removed != 2 {
			t.Fatalf("bookmark rows: total=%d removed=%d, want 3 and 2", total, removed)
		}
	})

	t.Run("active cap", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer st.Close()

		overflow := round58Payload(func(p *BackupPayload) {
			p.BrowserBookmarks = round58CodexBookmarks(130, 0)
		})
		if _, err := st.ImportBackup(round58Marshal(t, overflow), BackupRestoreReplace); err != nil {
			t.Fatalf("ImportBackup(replace 130): %v", err)
		}
		active, err := st.ListBrowserBookmarks()
		if err != nil {
			t.Fatalf("ListBrowserBookmarks: %v", err)
		}
		if len(active) != MaxBrowserBookmarks {
			t.Fatalf("active bookmarks = %d, want %d", len(active), MaxBrowserBookmarks)
		}
		if last := active[len(active)-1]; last.Position != float64(MaxBrowserBookmarks)*bookmarksPositionStep {
			t.Fatalf("trim kept an out-of-order tail: last position = %v", last.Position)
		}

		// Merging more bookmarks into an already full store must still end at the cap.
		more := round58Payload(func(p *BackupPayload) {
			p.BrowserBookmarks = round58CodexBookmarks(40, 1000)
		})
		if _, err := st.ImportBackup(round58Marshal(t, more), BackupRestoreMerge); err != nil {
			t.Fatalf("ImportBackup(merge 40): %v", err)
		}
		var activeCount, removedCount int
		if err := st.db.QueryRow(
			`SELECT COALESCE(SUM(CASE WHEN is_removed = 0 THEN 1 ELSE 0 END), 0),
			        COALESCE(SUM(is_removed), 0)
			 FROM browser_bookmarks`,
		).Scan(&activeCount, &removedCount); err != nil {
			t.Fatalf("count bookmark rows: %v", err)
		}
		if activeCount != MaxBrowserBookmarks {
			t.Fatalf("active bookmarks after merge = %d, want %d", activeCount, MaxBrowserBookmarks)
		}
		if activeCount+removedCount != 170 {
			t.Fatalf("bookmark rows after merge = %d, want 170", activeCount+removedCount)
		}
	})
}

// round58CodexBookmarks builds n distinct bookmarks starting at index base.
func round58CodexBookmarks(n, base int) []model.BrowserBookmark {
	out := make([]model.BrowserBookmark, 0, n)
	for i := 0; i < n; i++ {
		index := base + i
		out = append(out, model.BrowserBookmark{
			RecordID:   fmt.Sprintf("bmk-%04d", index),
			Title:      fmt.Sprintf("书签 %d", index),
			URL:        fmt.Sprintf("https://bookmarks.example/page/%d", index),
			Position:   float64(index+1) * bookmarksPositionStep,
			ModifiedAt: time.Unix(1700000000+int64(index), 0),
		})
	}
	return out
}

// r58cxStore opens a throwaway in-memory store for the CAS tests below.
func r58cxStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// r58cxFavorite returns the stored favorite with the given channel name.
func r58cxFavorite(t *testing.T, st *Store, name string) model.Favorite {
	t.Helper()
	rows, err := st.ListFavorites()
	if err != nil {
		t.Fatalf("ListFavorites: %v", err)
	}
	for _, f := range rows {
		if f.Channel.Name() == name {
			return f
		}
	}
	t.Fatalf("favorite %q not found in %d rows", name, len(rows))
	return model.Favorite{}
}

// r58cxSeedFavorite stores one favorite and returns it as ListFavorites sees it.
func r58cxSeedFavorite(t *testing.T, st *Store, name, url, group string) model.Favorite {
	t.Helper()
	ok, err := st.ToggleFavorite(model.Channel{
		model.KeyName:       name,
		model.KeyURL:        url,
		model.KeyGroupTitle: group,
	})
	if err != nil {
		t.Fatalf("ToggleFavorite(%q): %v", name, err)
	}
	if !ok {
		t.Fatalf("ToggleFavorite(%q) removed instead of added", name)
	}
	return r58cxFavorite(t, st, name)
}

// r58cxMergedFavorite builds the row a rename of src onto dest's identity would write, with a
// distinguishing logo so a successful merge is visible.
func r58cxMergedFavorite(src, dest model.Favorite, logo string) model.Favorite {
	ch := dest.Channel.Clone()
	ch[model.KeyTvgLogo] = logo
	key := ch.RecomputeKey()
	ch[model.KeyEntryID] = key
	return model.Favorite{Key: key, Channel: ch, Seq: src.Seq, CreatedAt: src.CreatedAt}
}

// TestRound58CodexFavoriteMergeRejectsConcurrentDestination covers audit D P0-2 at the store
// layer: renaming A onto B must fail when B was restored, created, or deleted after the editor
// captured its snapshot, and must leave whatever is stored now untouched.
func TestRound58CodexFavoriteMergeRejectsConcurrentDestination(t *testing.T) {
	t.Run("restored", func(t *testing.T) {
		st := r58cxStore(t)
		favA := r58cxSeedFavorite(t, st, "收藏甲", "https://fav.example/a.m3u8", "新闻")
		favB := r58cxSeedFavorite(t, st, "收藏乙", "https://fav.example/b.m3u8", "体育")
		restored := favB
		restored.Channel = favB.Channel.Clone()
		restored.Channel[model.KeyTvgLogo] = "restored-b.png"
		if _, err := st.UpdateFavoriteChecked(favB.Key, favB, restored); err != nil {
			t.Fatalf("simulate destination restore: %v", err)
		}
		updated := r58cxMergedFavorite(favA, favB, "merged.png")
		if _, err := st.MergeOrUpdateFavoriteChecked(favA.Key, favA, updated, &favB); !errors.Is(err, ErrFavoriteConflict) {
			t.Fatalf("merge onto a restored destination error = %v, want ErrFavoriteConflict", err)
		}
		rows, err := st.ListFavorites()
		if err != nil {
			t.Fatalf("ListFavorites: %v", err)
		}
		if len(rows) != 2 {
			t.Fatalf("favorites = %d, want both rows intact", len(rows))
		}
		if got := r58cxFavorite(t, st, "收藏乙"); got.Channel[model.KeyTvgLogo] != "restored-b.png" {
			t.Fatalf("restored destination was clobbered: %+v", got.Channel)
		}
		_ = r58cxFavorite(t, st, "收藏甲")
	})

	t.Run("created", func(t *testing.T) {
		st := r58cxStore(t)
		favA := r58cxSeedFavorite(t, st, "收藏甲", "https://fav.example/a.m3u8", "新闻")
		// B did not exist when the editor opened (destExpected nil); it appears concurrently.
		favB := r58cxSeedFavorite(t, st, "收藏乙", "https://fav.example/b.m3u8", "体育")
		updated := r58cxMergedFavorite(favA, favB, "merged.png")
		if _, err := st.MergeOrUpdateFavoriteChecked(favA.Key, favA, updated, nil); !errors.Is(err, ErrFavoriteConflict) {
			t.Fatalf("merge onto a concurrently created destination error = %v, want ErrFavoriteConflict", err)
		}
		rows, _ := st.ListFavorites()
		if len(rows) != 2 {
			t.Fatalf("favorites = %d, want the created destination preserved", len(rows))
		}
		if got := r58cxFavorite(t, st, "收藏乙"); got.Channel[model.KeyTvgLogo] != "" {
			t.Fatalf("created destination was overwritten: %+v", got.Channel)
		}
	})

	t.Run("deleted", func(t *testing.T) {
		st := r58cxStore(t)
		favA := r58cxSeedFavorite(t, st, "收藏甲", "https://fav.example/a.m3u8", "新闻")
		favB := r58cxSeedFavorite(t, st, "收藏乙", "https://fav.example/b.m3u8", "体育")
		if n, err := st.DeleteFavorites([]string{favB.Key}); err != nil || n != 1 {
			t.Fatalf("DeleteFavorites = %d, %v; want 1, nil", n, err)
		}
		updated := r58cxMergedFavorite(favA, favB, "merged.png")
		if _, err := st.MergeOrUpdateFavoriteChecked(favA.Key, favA, updated, &favB); !errors.Is(err, ErrFavoriteConflict) {
			t.Fatalf("merge onto a deleted destination error = %v, want ErrFavoriteConflict", err)
		}
		rows, _ := st.ListFavorites()
		if len(rows) != 1 || rows[0].Key != favA.Key {
			t.Fatalf("deleted destination's rename must not resurrect it, rows=%+v", rows)
		}
	})
}

// TestRound58CodexFavoriteMergeAcceptsUnchangedDestination verifies the same call still merges
// when the destination is exactly the snapshot the editor opened.
func TestRound58CodexFavoriteMergeAcceptsUnchangedDestination(t *testing.T) {
	st := r58cxStore(t)
	favA := r58cxSeedFavorite(t, st, "收藏甲", "https://fav.example/a.m3u8", "新闻")
	favB := r58cxSeedFavorite(t, st, "收藏乙", "https://fav.example/b.m3u8", "体育")
	updated := r58cxMergedFavorite(favA, favB, "merged.png")
	got, err := st.MergeOrUpdateFavoriteChecked(favA.Key, favA, updated, &favB)
	if err != nil {
		t.Fatalf("merge onto unchanged destination: %v", err)
	}
	if got.Key != favB.Key {
		t.Fatalf("merged key = %q, want destination key %q", got.Key, favB.Key)
	}
	rows, err := st.ListFavorites()
	if err != nil {
		t.Fatalf("ListFavorites: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("favorites = %d, want the rename to leave one row", len(rows))
	}
	if rows[0].Key != favB.Key || rows[0].Channel[model.KeyTvgLogo] != "merged.png" {
		t.Fatalf("merged row = %+v, want destination identity with the edit applied", rows[0])
	}
	if rows[0].Seq != favA.Seq {
		t.Fatalf("merged seq = %d, want the source row's seq %d", rows[0].Seq, favA.Seq)
	}
}

// TestRound58CodexConfigMetadataCheckedCAS covers audit D P0-3 at the store layer: a stale edit
// form may write over benign concurrent rev changes, but never over a restore that changed a
// metadata value after the form opened.
func TestRound58CodexConfigMetadataCheckedCAS(t *testing.T) {
	st := r58cxStore(t)
	seed := &model.Config{
		ID:        "cfg-cas",
		Title:     "原始标题",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://cas.example/a.m3u",
	}
	if err := st.SaveConfig(seed); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	live, err := st.GetConfig("cfg-cas")
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	origin := *live

	// A concurrent writer bumps rev without changing any metadata value (e.g. the proxy it
	// referenced was unbound). The edit form must still be able to save.
	if _, err := st.UpdateConfigMetadata(live); err != nil {
		t.Fatalf("benign metadata rewrite: %v", err)
	}
	meta := *live
	meta.Title = "编辑后标题"
	meta.EPGURL = "http://epg.example/cas.xml"
	newRev, err := st.UpdateConfigMetadataChecked(&meta, &origin)
	if err != nil {
		t.Fatalf("save over a benign rev-only change: %v", err)
	}
	if newRev <= origin.Rev {
		t.Fatalf("new rev = %d, want above origin rev %d", newRev, origin.Rev)
	}
	got, err := st.GetConfig("cfg-cas")
	if err != nil {
		t.Fatalf("GetConfig after save: %v", err)
	}
	if got.Title != "编辑后标题" || got.EPGURL != "http://epg.example/cas.xml" {
		t.Fatalf("saved metadata = %q / %q", got.Title, got.EPGURL)
	}
	if got.RemoteURL != "https://cas.example/a.m3u" {
		t.Fatalf("metadata-only save changed remote_url: %q", got.RemoteURL)
	}

	// A backup restore rewrites the title and EPG while the form is still open. The stale
	// form now writes a third title, which must match no row.
	origin2 := *got
	restored := *got
	restored.Title = "恢复后的标题"
	restored.EPGURL = "http://epg.example/restored.xml"
	if _, err := st.UpdateConfigMetadata(&restored); err != nil {
		t.Fatalf("simulate restore: %v", err)
	}
	stale := *got
	stale.Title = "编辑后标题"
	stale.EPGURL = "http://epg.example/cas.xml"
	if _, err := st.UpdateConfigMetadataChecked(&stale, &origin2); !errors.Is(err, ErrConfigConflict) {
		t.Fatalf("stale metadata save error = %v, want ErrConfigConflict", err)
	}
	after, err := st.GetConfig("cfg-cas")
	if err != nil {
		t.Fatalf("GetConfig after conflict: %v", err)
	}
	if after.Title != "恢复后的标题" || after.EPGURL != "http://epg.example/restored.xml" {
		t.Fatalf("stale save reverted restored metadata: %q / %q", after.Title, after.EPGURL)
	}
}
