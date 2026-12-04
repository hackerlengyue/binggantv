package store

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"binggantv/internal/model"
)

func seedBenchFavorites(tb testing.TB, s *Store, n int) []string {
	tb.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO favorites (key, channel_json, seq, created_at) VALUES (?, ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		tb.Fatal(err)
	}
	defer stmt.Close()
	keys := make([]string, n)
	now := time.Now().Unix()
	for i := range n {
		key := fmt.Sprintf("fav-bench-key-%04d", i)
		keys[i] = key
		chJSON := fmt.Sprintf(`{"name":"Channel %d","url":"http://live.example.com/ch%04d.m3u8","key":%q}`, i, i, key)
		if _, err := stmt.Exec(key, chJSON, i, now-int64(i)); err != nil {
			_ = tx.Rollback()
			tb.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
	return keys
}

func BenchmarkReorderFavorites500(b *testing.B) {
	s, err := Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	keys := seedBenchFavorites(b, s, 500)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		// Simulate dragging/moving a single favorite up/down by one slot.
		keys[249], keys[250] = keys[250], keys[249]
		if err := s.ReorderFavorites(keys); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDeleteFavorites500(b *testing.B) {
	s, err := Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	keys := make([]string, 500)
	for i := range keys {
		keys[i] = fmt.Sprintf("fav-bench-key-%04d", i)
	}
	_ = model.Favorite{} // keep model import unused-free if needed
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		b.StopTimer()
		seedBenchFavorites(b, s, 500)
		b.StartTimer()
		deleted, err := s.DeleteFavorites(keys)
		if err != nil || deleted != 500 {
			b.Fatalf("DeleteFavorites = %d, %v", deleted, err)
		}
	}
}
