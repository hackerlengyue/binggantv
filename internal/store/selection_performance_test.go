package store

import (
	"slices"
	"testing"

	"binggantv/internal/model"
)

func TestConfigSelectionOnlyWritesAffectedRows(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	target := &model.Config{ID: "target", Title: "Target", Type: model.ConfigTypeLocal}
	for _, cfg := range []*model.Config{
		target,
		{ID: "duplicate", Title: "Duplicate", Type: model.ConfigTypeLocal, Seq: 1},
		{ID: "unselected", Title: "Unselected", Type: model.ConfigTypeLocal, Seq: 2},
		{ID: "archived", Title: "Archived", Type: model.ConfigTypeLocal, Archive: true, Seq: 3},
	} {
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
	}

	exec := func(query string) {
		t.Helper()
		if _, err := st.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE selection_writes (id TEXT, old_selected INTEGER, new_selected INTEGER)`)
	exec(`CREATE TRIGGER record_selection_writes AFTER UPDATE OF selected ON configs
		BEGIN INSERT INTO selection_writes VALUES (NEW.id, OLD.selected, NEW.selected); END`)
	type selectionWrite struct {
		id       string
		old, new int
	}
	assertWrites := func(want ...selectionWrite) {
		t.Helper()
		rows, err := st.db.Query(`SELECT id, old_selected, new_selected FROM selection_writes ORDER BY id, rowid`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []selectionWrite
		for rows.Next() {
			var w selectionWrite
			if err := rows.Scan(&w.id, &w.old, &w.new); err != nil {
				t.Fatal(err)
			}
			got = append(got, w)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("selection writes = %+v, want %+v", got, want)
		}
		exec(`DELETE FROM selection_writes`)
	}
	seedDuplicates := func() {
		t.Helper()
		// The archived row never holds a selection: the configs triggers clear it in the same
		// statement that would set it, so only the non-archived rows can carry stale counts.
		exec(`UPDATE configs SET selected = 2 WHERE id IN ('duplicate', 'target')`)
		exec(`DELETE FROM selection_writes`)
	}

	seedDuplicates()
	if err := st.SelectConfig("archived"); err == nil {
		t.Fatal("SelectConfig accepted an archived id")
	}
	if err := st.SelectConfig("missing"); err == nil {
		t.Fatal("SelectConfig accepted a missing id")
	}
	assertWrites()
	if err := st.SelectConfig("target"); err != nil {
		t.Fatal(err)
	}
	assertWrites(selectionWrite{"duplicate", 2, 0}, selectionWrite{"target", 2, 1})
	if err := st.SelectConfig("target"); err != nil {
		t.Fatal(err)
	}
	assertWrites()

	seedDuplicates()
	if err := st.SaveAndSelectConfig(target); err != nil {
		t.Fatal(err)
	}
	assertWrites(selectionWrite{"duplicate", 2, 0}, selectionWrite{"target", 2, 1})

	seedDuplicates()
	if id, err := st.DeleteConfigAndReconcile("missing"); err != nil || id != "target" {
		t.Fatalf("reconciled selection = %q, error = %v", id, err)
	}
	assertWrites(selectionWrite{"duplicate", 2, 0}, selectionWrite{"target", 2, 1})

	if err := st.SelectConfig(" \t "); err != nil {
		t.Fatal(err)
	}
	assertWrites(selectionWrite{"target", 1, 0})
	if err := st.SelectConfig(""); err != nil {
		t.Fatal(err)
	}
	assertWrites()
}
