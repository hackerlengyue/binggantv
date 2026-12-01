package store

import (
	"testing"
	"time"

	"binggantv/internal/model"
)

func openWave6Store(t *testing.T) *Store {
	t.Helper()
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestUpdateConfigLastPlayRepairsMissingCompanion(t *testing.T) {
	st := openWave6Store(t)
	ch := model.Channel{model.KeyURL: "https://example.com/live"}
	t.Run("missing config", func(t *testing.T) {
		if err := st.UpdateConfigLastPlay("absent", ch); err == nil || err.Error() != "配置不存在：absent" {
			t.Fatalf("update missing config: %v", err)
		}
	})
	t.Run("missing companion", func(t *testing.T) {
		cfg := &model.Config{ID: "source", Channels: []model.Channel{ch}}
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec("DELETE FROM config_last_play WHERE config_id = ?", cfg.ID); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateConfigLastPlay(cfg.ID, ch); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetConfig(cfg.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.LastPlay.URL() != ch.URL() || got.Rev != cfg.Rev || got.UpdatedAt.Unix() != cfg.UpdatedAt.Unix() {
			t.Fatalf("unexpected config after companion repair: last play=%q rev=%d updated=%v", got.LastPlay.URL(), got.Rev, got.UpdatedAt)
		}
	})
}

func TestPreparedConfigAutoAssignPreservesExistingSeq(t *testing.T) {
	for _, method := range []struct {
		name string
		save func(*Store, *PreparedConfigSave, map[string]ExpectedDepState) error
	}{
		{"save", (*Store).SavePreparedConfigWithDeps},
		{"save and select", (*Store).SavePreparedAndSelectConfigWithDeps},
	} {
		t.Run(method.name, func(t *testing.T) {
			st := openWave6Store(t)
			save := func(id string, seq int, auto bool, want int) {
				t.Helper()
				p, err := PrepareConfigSave(&model.Config{ID: id, Type: model.ConfigTypeLocal, Seq: seq})
				if err != nil {
					t.Fatal(err)
				}
				p.AutoAssignSeq = auto
				if err := method.save(st, p, nil); err != nil {
					t.Fatal(err)
				}
				got, err := st.GetConfig(id)
				if err != nil {
					t.Fatal(err)
				}
				if got.Seq != want || p.Config.Seq != want {
					t.Errorf("%s seq: stored=%d prepared=%d, want %d", id, got.Seq, p.Config.Seq, want)
				}
			}
			save("original", 0, true, 0)
			save("another", 0, true, 1)
			if err := st.ReorderConfigs([]string{"another", "original"}); err != nil {
				t.Fatal(err)
			}
			save("original", 0, true, 1)
			save("original", 5, true, 1)
			save("original", 0, false, 0)
		})
	}
}

func TestMigratePlaybackProgressValidatesAndRemovesLegacyIDs(t *testing.T) {
	st := openWave6Store(t)
	save := func(id, kind string, pos float64) model.PlaybackProgress {
		t.Helper()
		p := model.PlaybackProgress{ID: id, Kind: kind, PositionSec: pos, DurationSec: 120, UpdatedAt: time.Unix(100, 0)}
		if err := st.SavePlaybackProgress(p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	assertCheckpoint := func(want model.PlaybackProgress) {
		t.Helper()
		got, ok, err := st.GetPlaybackProgress(want.ID)
		if err != nil || !ok || got != want {
			t.Errorf("checkpoint %q = %+v, %v, %v, want %+v", want.ID, got, ok, err, want)
		}
	}
	assertMissing := func(id string) {
		t.Helper()
		if got, ok, err := st.GetPlaybackProgress(id); err != nil || ok {
			t.Errorf("checkpoint %q = %+v, %v, %v, want absent", id, got, ok, err)
		}
	}

	t.Run("empty destination", func(t *testing.T) {
		old := save("old-blank", "network", 12)
		for _, id := range []string{"", " \t"} {
			if err := st.MigratePlaybackProgress(old.ID, id); err == nil {
				t.Errorf("migration to %q succeeded", id)
			}
			assertMissing(id)
		}
		assertCheckpoint(old)
	})
	t.Run("existing destination of another kind", func(t *testing.T) {
		target := save("current", "catchup", 70)
		old := save("old-network", "network", 12)
		local := save("duplicate-local", "local", 15)
		catchup := save("duplicate-catchup", "catchup", 19)
		unrelated := save("unrelated", "network", 30)
		if err := st.MigratePlaybackProgress(old.ID, target.ID, local.ID, catchup.ID, target.ID); err != nil {
			t.Fatal(err)
		}
		assertCheckpoint(target)
		assertCheckpoint(unrelated)
		for _, id := range []string{old.ID, local.ID, catchup.ID} {
			assertMissing(id)
		}
	})
	t.Run("new destination", func(t *testing.T) {
		old := save("old-local", "local", 12)
		duplicate := save("duplicate-network", "network", 15)
		if err := st.MigratePlaybackProgress(old.ID, "new", duplicate.ID); err != nil {
			t.Fatal(err)
		}
		assertMissing(old.ID)
		assertMissing(duplicate.ID)
		old.ID = "new"
		assertCheckpoint(old)
	})
}
