package store

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"kankan/internal/model"
)

// Round 56 (Reviewer 9 P1, Audit O P2 #2): no config write may resurrect a named proxy that
// DeleteUserProxyWithRevs already removed, and favorites need an atomic batch delete.

func round56OpenStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open memory store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func round56SaveProxy(t *testing.T, st *Store, id string) {
	t.Helper()
	saved, err := st.SaveUserProxy(model.UserProxy{
		ID: id, Name: "线路 " + id, Type: "HTTP", Host: "127.0.0.1", Port: "7890",
	})
	if err != nil || saved.ID != id {
		t.Fatalf("SaveUserProxy(%s): saved=%q err=%v", id, saved.ID, err)
	}
}

// round56Prepared builds the snapshot an in-flight Add Config hands to the store.
func round56Prepared(t *testing.T, id, proxyID string) *PreparedConfigSave {
	t.Helper()
	return round56PreparedCfg(t, &model.Config{ID: id, Title: "配置 " + id, Type: model.ConfigTypeRemote, ProxyID: proxyID})
}

func round56PreparedCfg(t *testing.T, cfg *model.Config) *PreparedConfigSave {
	t.Helper()
	p, err := PrepareConfigSaveNormalized(cfg)
	if err != nil {
		t.Fatalf("PrepareConfigSaveNormalized(%s): %v", cfg.ID, err)
	}
	return p
}

func round56Row(t *testing.T, st *Store, id string) *model.Config {
	t.Helper()
	row, err := st.GetConfig(id)
	if err != nil {
		t.Fatalf("GetConfig(%s): %v", id, err)
	}
	return row
}

func TestRound56StorePreparedSaveClearsDeletedProxyID(t *testing.T) {
	st := round56OpenStore(t)
	round56SaveProxy(t, st, "px-live")

	t.Run("live proxy is preserved verbatim", func(t *testing.T) {
		live := round56Prepared(t, "cfg-live", "px-live")
		if err := st.SavePreparedConfigWithDeps(live, nil); err != nil {
			t.Fatalf("SavePreparedConfigWithDeps: %v", err)
		}
		if live.Config.ProxyID != "px-live" {
			t.Fatalf("snapshot ProxyID = %q, want px-live", live.Config.ProxyID)
		}
		if row := round56Row(t, st, "cfg-live"); row.ProxyID != "px-live" || row.DirectProxy() {
			t.Fatalf("row binding = %q direct=%v, want px-live and not direct", row.ProxyID, row.DirectProxy())
		}
	})

	t.Run("proxy deleted before commit is cleared in SQLite and on the snapshot", func(t *testing.T) {
		gone := round56Prepared(t, "cfg-gone", "px-never-existed")
		if err := st.SavePreparedConfigWithDeps(gone, nil); err != nil {
			t.Fatalf("SavePreparedConfigWithDeps: %v", err)
		}
		if gone.Config.ProxyID != "" {
			t.Fatalf("caller got back dangling ProxyID %q, want the persisted \"\"", gone.Config.ProxyID)
		}
		if gone.Config.DirectProxy() {
			t.Fatal("clearing a deleted proxy must follow the global proxy, not turn the config direct")
		}
		if row := round56Row(t, st, "cfg-gone"); row.ProxyID != "" || row.DirectProxy() {
			t.Fatalf("resurrected deleted proxy in SQLite: proxy_id=%q direct=%v", row.ProxyID, row.DirectProxy())
		}
	})

	t.Run("stale snapshot re-saved after the proxy was deleted", func(t *testing.T) {
		// The proxy existed when this snapshot was prepared, and an earlier save bound it.
		round56SaveProxy(t, st, "px-stale")
		first := round56Prepared(t, "cfg-stale", "px-stale")
		if err := st.SavePreparedConfigWithDeps(first, nil); err != nil {
			t.Fatalf("first save: %v", err)
		}
		if row := round56Row(t, st, "cfg-stale"); row.ProxyID != "px-stale" {
			t.Fatalf("precondition: row proxy_id = %q, want px-stale", row.ProxyID)
		}
		// Settings deletes it; the row that already referenced it is unbound.
		if _, err := st.DeleteUserProxyWithRevs("px-stale"); err != nil {
			t.Fatalf("DeleteUserProxyWithRevs: %v", err)
		}
		// A second in-flight save built before the delete now commits.
		stale := round56Prepared(t, "cfg-stale", "px-stale")
		if err := st.SavePreparedConfigWithDeps(stale, nil); err != nil {
			t.Fatalf("stale re-save: %v", err)
		}
		if stale.Config.ProxyID != "" {
			t.Fatalf("stale snapshot handed back ProxyID %q, want \"\"", stale.Config.ProxyID)
		}
		if row := round56Row(t, st, "cfg-stale"); row.ProxyID != "" {
			t.Fatalf("stale re-save resurrected deleted proxy in SQLite: proxy_id=%q", row.ProxyID)
		}
	})

	t.Run("global and direct bindings pass through untouched", func(t *testing.T) {
		global := round56Prepared(t, "cfg-global", "")
		if err := st.SavePreparedConfigWithDeps(global, nil); err != nil {
			t.Fatalf("save global: %v", err)
		}
		if global.Config.ProxyID != "" {
			t.Fatalf("global ProxyID = %q, want \"\"", global.Config.ProxyID)
		}
		if row := round56Row(t, st, "cfg-global"); row.ProxyID != "" || row.DirectProxy() {
			t.Fatalf("global binding changed: proxy_id=%q direct=%v", row.ProxyID, row.DirectProxy())
		}

		// Explicit direct: the flag lives in the pre-marshaled meta_data_json and must survive.
		directCfg := &model.Config{ID: "cfg-direct", Title: "直连", Type: model.ConfigTypeRemote}
		directCfg.SetDirectProxy(true)
		direct := round56PreparedCfg(t, directCfg)
		if err := st.SavePreparedConfigWithDeps(direct, nil); err != nil {
			t.Fatalf("save direct: %v", err)
		}
		if row := round56Row(t, st, "cfg-direct"); row.ProxyID != "" || !row.DirectProxy() {
			t.Fatalf("direct binding lost: proxy_id=%q direct=%v", row.ProxyID, row.DirectProxy())
		}

		// The config-form sentinel is not a proxy ID: it is never looked up nor cleared.
		sentinel := round56Prepared(t, "cfg-sentinel", directProxyChoice)
		if err := st.SavePreparedConfigWithDeps(sentinel, nil); err != nil {
			t.Fatalf("save sentinel: %v", err)
		}
		if sentinel.Config.ProxyID != directProxyChoice {
			t.Fatalf("sentinel ProxyID = %q, want %q", sentinel.Config.ProxyID, directProxyChoice)
		}
		if row := round56Row(t, st, "cfg-sentinel"); row.ProxyID != directProxyChoice {
			t.Fatalf("sentinel row proxy_id = %q, want %q", row.ProxyID, directProxyChoice)
		}
	})

	t.Run("whitespace-padded dangling id is cleared", func(t *testing.T) {
		padded := round56Prepared(t, "cfg-padded", "  px-never-existed ")
		if err := st.SavePreparedConfigWithDeps(padded, nil); err != nil {
			t.Fatalf("SavePreparedConfigWithDeps: %v", err)
		}
		if padded.Config.ProxyID != "" {
			t.Fatalf("padded dangling ProxyID = %q, want \"\"", padded.Config.ProxyID)
		}
		if row := round56Row(t, st, "cfg-padded"); row.ProxyID != "" {
			t.Fatalf("padded dangling proxy persisted: proxy_id=%q", row.ProxyID)
		}
	})

	t.Run("whitespace-padded live, direct, and blank ids are normalized", func(t *testing.T) {
		for _, tc := range []struct {
			id   string
			raw  string
			want string
		}{
			{"cfg-pad-live", "  px-live  ", "px-live"},
			{"cfg-pad-direct", " " + directProxyChoice + " ", directProxyChoice},
			{"cfg-pad-blank", "   \t  ", ""},
		} {
			p := round56Prepared(t, tc.id, tc.raw)
			if err := st.SavePreparedConfigWithDeps(p, nil); err != nil {
				t.Fatalf("SavePreparedConfigWithDeps(%s): %v", tc.id, err)
			}
			if p.Config.ProxyID != tc.want {
				t.Fatalf("%s memory ProxyID = %q, want %q", tc.id, p.Config.ProxyID, tc.want)
			}
			if row := round56Row(t, st, tc.id); row.ProxyID != tc.want {
				t.Fatalf("%s sqlite proxy_id = %q, want %q", tc.id, row.ProxyID, tc.want)
			}
		}

		// UpdateConfigProxyID also guards missing proxy IDs and trims padded live IDs.
		if _, err := st.UpdateConfigProxyID("cfg-pad-live", "  px-never-existed "); err != nil {
			t.Fatalf("UpdateConfigProxyID dangling: %v", err)
		}
		if row := round56Row(t, st, "cfg-pad-live"); row.ProxyID != "" {
			t.Fatalf("UpdateConfigProxyID persisted dangling proxy: %q", row.ProxyID)
		}
		if _, err := st.UpdateConfigProxyID("cfg-pad-live", "  px-live "); err != nil {
			t.Fatalf("UpdateConfigProxyID live: %v", err)
		}
		if row := round56Row(t, st, "cfg-pad-live"); row.ProxyID != "px-live" {
			t.Fatalf("UpdateConfigProxyID did not trim live proxy: %q", row.ProxyID)
		}
	})
}

// TestRound56StoreEveryConfigWriteGuardsProxyID covers the other config-save entry points: each
// one writes proxy_id, so each one must refuse to persist a binding to a missing proxy.
func TestRound56StoreEveryConfigWriteGuardsProxyID(t *testing.T) {
	saves := []struct {
		name string
		save func(st *Store, cfg *model.Config) error
	}{
		{"SaveConfig", func(st *Store, cfg *model.Config) error { return st.SaveConfig(cfg) }},
		{"SaveAndSelectConfig", func(st *Store, cfg *model.Config) error { return st.SaveAndSelectConfig(cfg) }},
		{"SavePreparedConfigCAS", func(st *Store, cfg *model.Config) error {
			p, err := PrepareConfigSaveNormalized(cfg)
			if err != nil {
				return err
			}
			_, err = st.SavePreparedConfigCAS(p, cfg.Rev)
			return err
		}},
		{"SavePreparedConfigCASWithDeps", func(st *Store, cfg *model.Config) error {
			p, err := PrepareConfigSaveNormalized(cfg)
			if err != nil {
				return err
			}
			_, err = st.SavePreparedConfigCASWithDeps(p, cfg.Rev, map[string]ExpectedDepState{})
			return err
		}},
		{"UpdateConfigMetadata", func(st *Store, cfg *model.Config) error {
			_, err := st.UpdateConfigMetadata(cfg)
			return err
		}},
	}
	for _, tc := range saves {
		t.Run(tc.name, func(t *testing.T) {
			st := round56OpenStore(t)
			seed := &model.Config{ID: "cfg-guard", Title: "守护", Type: model.ConfigTypeRemote}
			if err := st.SaveConfig(seed); err != nil {
				t.Fatalf("seed config: %v", err)
			}

			// The edit names a proxy that was deleted in Settings while the form stayed open.
			stale := *round56Row(t, st, "cfg-guard")
			stale.ProxyID = "px-ghost"
			if err := tc.save(st, &stale); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if stale.ProxyID != "" {
				t.Fatalf("%s handed back dangling ProxyID %q, want the persisted \"\"", tc.name, stale.ProxyID)
			}
			if row := round56Row(t, st, "cfg-guard"); row.ProxyID != "" || row.DirectProxy() {
				t.Fatalf("%s persisted a dangling binding: proxy_id=%q direct=%v", tc.name, row.ProxyID, row.DirectProxy())
			}

			// A live proxy still binds normally through the same entry point.
			round56SaveProxy(t, st, "px-real")
			live := *round56Row(t, st, "cfg-guard")
			live.ProxyID = "px-real"
			if err := tc.save(st, &live); err != nil {
				t.Fatalf("%s (live proxy): %v", tc.name, err)
			}
			if live.ProxyID != "px-real" || round56Row(t, st, "cfg-guard").ProxyID != "px-real" {
				t.Fatalf("%s dropped a live proxy binding: snapshot=%q", tc.name, live.ProxyID)
			}
		})
	}
}

// TestRound56StoreProxyDeleteRacingPreparedSaveNeverLeavesDanglingBinding races an Add Config
// commit against the Settings proxy delete. Whichever transaction runs first, the committed row
// must end up unbound: never a config pointing at a proxy that no longer exists.
func TestRound56StoreProxyDeleteRacingPreparedSaveNeverLeavesDanglingBinding(t *testing.T) {
	st := round56OpenStore(t)
	const proxyID = "px-race"

	for i := range 40 {
		cfgID := fmt.Sprintf("cfg-race-%d", i)
		round56SaveProxy(t, st, proxyID)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { // in-flight Add Config commit, off the UI thread
			defer wg.Done()
			p := &PreparedConfigSave{Config: &model.Config{ID: cfgID, Title: "并发导入", Type: model.ConfigTypeRemote, ProxyID: proxyID}}
			if err := st.SavePreparedConfigWithDeps(p, nil); err != nil {
				t.Errorf("SavePreparedConfigWithDeps(%s): %v", cfgID, err)
			}
		}()
		go func() { // Settings: delete the named proxy
			defer wg.Done()
			if _, err := st.DeleteUserProxyWithRevs(proxyID); err != nil {
				t.Errorf("DeleteUserProxyWithRevs: %v", err)
			}
		}()
		wg.Wait()
		if row := round56Row(t, st, cfgID); row.ProxyID != "" {
			t.Fatalf("round %d: config committed with a dangling binding %q", i, row.ProxyID)
		}
	}

	var dangling int
	err := st.db.QueryRow(
		`SELECT COUNT(*) FROM configs
		 WHERE proxy_id <> '' AND proxy_id <> ? AND NOT EXISTS (SELECT 1 FROM user_proxies p WHERE p.id = configs.proxy_id)`,
		directProxyChoice,
	).Scan(&dangling)
	if err != nil {
		t.Fatalf("count dangling bindings: %v", err)
	}
	if dangling != 0 {
		t.Fatalf("%d config rows reference a deleted proxy", dangling)
	}
}

// round56Favorite seeds one favorite and returns its canonical key.
func round56Favorite(t *testing.T, st *Store, name string, seq int, createdAt time.Time) string {
	t.Helper()
	fav := model.Favorite{
		Channel:   model.Channel{model.KeyName: name, model.KeyURL: "http://live.example/" + name + ".m3u8"},
		Seq:       seq,
		CreatedAt: createdAt,
	}
	fav.Key = fav.Channel.RecomputeKey()
	if err := st.UpdateFavorite("", fav); err != nil {
		t.Fatalf("seed favorite %s: %v", name, err)
	}
	return fav.Key
}

func round56FavoriteKeys(t *testing.T, st *Store) []string {
	t.Helper()
	favs, err := st.ListFavorites()
	if err != nil {
		t.Fatalf("ListFavorites: %v", err)
	}
	keys := make([]string, 0, len(favs))
	for _, f := range favs {
		keys = append(keys, f.Channel.Name())
	}
	return keys
}

func round56FavoriteRows(t *testing.T, st *Store) map[string]model.Favorite {
	t.Helper()
	favs, err := st.ListFavorites()
	if err != nil {
		t.Fatalf("ListFavorites: %v", err)
	}
	rows := make(map[string]model.Favorite, len(favs))
	for _, f := range favs {
		rows[f.Key] = f
	}
	return rows
}

func TestRound56StoreDeleteFavoritesBatch(t *testing.T) {
	st := round56OpenStore(t)
	base := time.Unix(1_700_000_000, 0)
	a := round56Favorite(t, st, "甲", 0, base)
	b := round56Favorite(t, st, "乙", 1, base.Add(time.Hour))
	c := round56Favorite(t, st, "丙", 2, base.Add(2*time.Hour))
	d := round56Favorite(t, st, "丁", 3, base.Add(3*time.Hour))
	// Persisted order differs from insertion order: 丙, 甲, 丁, 乙.
	if err := st.ReorderFavorites([]string{c, a, d, b}); err != nil {
		t.Fatalf("ReorderFavorites: %v", err)
	}
	if got := round56FavoriteKeys(t, st); !slices.Equal(got, []string{"丙", "甲", "丁", "乙"}) {
		t.Fatalf("precondition: order = %v, want [丙 甲 丁 乙]", got)
	}

	// Empty and blank-only input is a clean no-op.
	for _, keys := range [][]string{nil, {}, {"", "   ", "\t\n"}, {" ", ""}} {
		n, err := st.DeleteFavorites(keys)
		if err != nil || n != 0 {
			t.Fatalf("DeleteFavorites(%q) = (%d, %v), want (0, nil)", keys, n, err)
		}
	}
	if got := round56FavoriteKeys(t, st); !slices.Equal(got, []string{"丙", "甲", "丁", "乙"}) {
		t.Fatalf("blank input removed favorites: %v", got)
	}

	// Partial match: duplicates collapse, blanks are ignored, keys are trimmed, and missing
	// keys are skipped. Only 甲 and 乙 go.
	before := round56FavoriteRows(t, st)
	n, err := st.DeleteFavorites([]string{" " + a + " ", a, "", "no-such-favorite", b, "  ", b})
	if err != nil {
		t.Fatalf("DeleteFavorites: %v", err)
	}
	if n != 2 {
		t.Fatalf("DeleteFavorites deleted %d rows, want 2", n)
	}
	favs, err := st.ListFavorites()
	if err != nil {
		t.Fatalf("ListFavorites: %v", err)
	}
	if len(favs) != 2 || favs[0].Key != c || favs[1].Key != d {
		t.Fatalf("remaining favorites = %+v, want [丙 丁]", favs)
	}
	// Each survivor keeps its snapshot, seq, and created_at exactly as before, so the order
	// of what remains is untouched.
	for _, f := range favs {
		if got, want := fmt.Sprint(f), fmt.Sprint(before[f.Key]); got != want {
			t.Fatalf("survivor %s changed:\n got  %s\n want %s", f.Key, got, want)
		}
	}

	// Idempotent: repeating the same batch deletes nothing and changes nothing.
	for range 2 {
		n, err := st.DeleteFavorites([]string{a, b, a})
		if err != nil || n != 0 {
			t.Fatalf("repeat DeleteFavorites = (%d, %v), want (0, nil)", n, err)
		}
	}
	if got := round56FavoriteKeys(t, st); !slices.Equal(got, []string{"丙", "丁"}) {
		t.Fatalf("repeat delete changed the remaining favorites: %v", got)
	}

	// Deleting the rest empties the table; one more call stays a clean no-op.
	if n, err := st.DeleteFavorites([]string{c, d}); err != nil || n != 2 {
		t.Fatalf("DeleteFavorites(rest) = (%d, %v), want (2, nil)", n, err)
	}
	if got := round56FavoriteKeys(t, st); len(got) != 0 {
		t.Fatalf("favorites left after deleting all: %v", got)
	}
	if n, err := st.DeleteFavorites([]string{c}); err != nil || n != 0 {
		t.Fatalf("DeleteFavorites on empty table = (%d, %v), want (0, nil)", n, err)
	}
}

// TestRound56StoreDeleteFavoritesIsAtomic makes one key in the batch fail so the whole batch
// must roll back: a batch delete is all-or-nothing, never a partial removal.
func TestRound56StoreDeleteFavoritesIsAtomic(t *testing.T) {
	st := round56OpenStore(t)
	base := time.Unix(1_700_000_000, 0)
	a := round56Favorite(t, st, "甲", 0, base)
	b := round56Favorite(t, st, "乙", 1, base.Add(time.Hour))

	// A BEFORE DELETE trigger that rejects the second row aborts the statement in the middle
	// of the batch (乙 is the favorite seeded with seq = 1).
	if _, err := st.db.Exec(`CREATE TRIGGER round56_block BEFORE DELETE ON favorites
		WHEN OLD.seq = 1
		BEGIN SELECT RAISE(ABORT, 'round56 blocked'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if n, err := st.DeleteFavorites([]string{a, b}); err == nil || n != 0 {
		t.Fatalf("DeleteFavorites with a failing key = (%d, %v), want (0, error)", n, err)
	}
	if got := round56FavoriteKeys(t, st); !slices.Equal(got, []string{"甲", "乙"}) {
		t.Fatalf("failed batch deleted favorites: %v", got)
	}

	if _, err := st.db.Exec(`DROP TRIGGER round56_block`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	if n, err := st.DeleteFavorites([]string{a, b}); err != nil || n != 2 {
		t.Fatalf("DeleteFavorites after unblocking = (%d, %v), want (2, nil)", n, err)
	}

	// A closed store reports the failure instead of claiming success.
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if n, err := st.DeleteFavorites([]string{"x"}); n != 0 || err == nil {
		t.Fatalf("DeleteFavorites on closed store = (%d, %v), want (0, error)", n, err)
	}
}
