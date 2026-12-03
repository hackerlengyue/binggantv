package store

import (
	"slices"
	"strings"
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

// TestConfigSelectionPartialIndexAndReorderWrites verifies the selection index
// shape and that a reorder only rewrites rows whose seq actually changes.
func TestConfigSelectionPartialIndexAndReorderWrites(t *testing.T) {
	st, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	rows, err := st.db.Query(`EXPLAIN QUERY PLAN
		SELECT id FROM configs WHERE archive = 0 AND selected != 0
		ORDER BY seq ASC, created_at ASC LIMIT 1`)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		plan.WriteString(detail)
		plan.WriteByte('\n')
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "idx_configs_selected_order") {
		t.Fatalf("selection query does not use idx_configs_selected_order:\n%s", plan.String())
	}

	for i, id := range []string{"cfg-a", "cfg-b", "cfg-c"} {
		cfg := &model.Config{ID: id, Title: id, Type: model.ConfigTypeLocal, Seq: i}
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
	exec(`CREATE TABLE seq_writes (id TEXT)`)
	exec(`CREATE TRIGGER record_seq_writes AFTER UPDATE OF seq ON configs
		BEGIN INSERT INTO seq_writes VALUES (NEW.id); END`)
	written := func() []string {
		t.Helper()
		rows, err := st.db.Query(`SELECT id FROM seq_writes ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		exec(`DELETE FROM seq_writes`)
		return ids
	}

	// An unchanged order must not rewrite any row.
	if err := st.ReorderConfigs([]string{"cfg-a", "cfg-b", "cfg-c"}); err != nil {
		t.Fatal(err)
	}
	if got := written(); len(got) != 0 {
		t.Fatalf("unchanged reorder rewrote rows: %v", got)
	}

	// Swapping two rows rewrites exactly those two.
	if err := st.ReorderConfigs([]string{"cfg-b", "cfg-a", "cfg-c"}); err != nil {
		t.Fatal(err)
	}
	if got := written(); !slices.Equal(got, []string{"cfg-b", "cfg-a"}) {
		t.Fatalf("moved rows = %v, want [cfg-b cfg-a]", got)
	}
	if err := st.ReorderConfigs([]string{"cfg-b", "cfg-a", "cfg-c"}); err != nil {
		t.Fatal(err)
	}
	if got := written(); len(got) != 0 {
		t.Fatalf("repeated reorder rewrote rows: %v", got)
	}
}
