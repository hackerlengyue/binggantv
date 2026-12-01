package store

import (
	"encoding/json"
	"testing"

	"binggantv/internal/model"
)

func TestToggleFavoriteSelectsListedSnapshot(t *testing.T) {
	st := openWave6Store(t)
	original := model.Channel{model.KeyName: "News", model.KeyURL: "https://example.test/live", model.KeyGroupTitle: "Original"}
	key := original.RecomputeKey()
	fallback := original.Clone()
	fallback[model.KeyGroupTitle] = "Restored"
	for i, row := range []model.Favorite{{Key: key, Channel: original}, {Key: "old-favorite", Channel: fallback}} {
		data, err := json.Marshal(row.Channel)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.Exec("INSERT INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, 1)", row.Key, string(data), i); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := st.ListFavorites()
	if err != nil || len(rows) != 2 || rows[1].Key != "old-favorite" || rows[1].Channel.Key() != key {
		t.Fatalf("listed favorites = %+v, err = %v", rows, err)
	}
	if added, err := st.ToggleFavorite(rows[1].Channel); err != nil || added {
		t.Fatalf("toggle listed favorite = %v, %v", added, err)
	}
	rows, err = st.ListFavorites()
	if err != nil || len(rows) != 1 || rows[0].Key != key || rows[0].Channel.Group() != "Original" {
		t.Fatalf("surviving favorites = %+v, err = %v", rows, err)
	}

	// A catalog entry ID can even collide with an unrelated favorite's key.
	catalog := model.Channel{model.KeyURL: "https://example.test/other", model.KeyEntryID: key}
	for _, wantAdded := range []bool{true, false} {
		if added, err := st.ToggleFavorite(catalog); err != nil || added != wantAdded {
			t.Fatalf("toggle catalog favorite = %v, %v, want %v", added, err, wantAdded)
		}
	}
	rows, err = st.ListFavorites()
	if err != nil || len(rows) != 1 || rows[0].Key != key {
		t.Fatalf("catalog toggle affected another row: %+v, err = %v", rows, err)
	}
}
