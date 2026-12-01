package store

import "testing"

func TestWave16BookmarkIconURLRejectsBackslashAndUserinfo(t *testing.T) {
	for _, raw := range []string{
		`http://127.0.0.1\@media.example/icon.png`,
		`https://media.example/assets\icon.png`,
		"https://viewer@media.example/icon.png",
	} {
		if got := normalizeBookmarkIconURL(raw); got != "" {
			t.Errorf("normalizeBookmarkIconURL(%q) = %q, want empty", raw, got)
		}
	}
	if got := normalizeBookmarkIconURL(" HTTPS://media.example/icon.png "); got != "https://media.example/icon.png" {
		t.Errorf("ordinary icon URL normalized to %q", got)
	}
}
