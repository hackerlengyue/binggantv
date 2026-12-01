package mpvbackend

import (
	"testing"
	"time"

	"binggantv/internal/player"
)

func TestMPVUnobservedMetadataRetriesEmptyStartup(t *testing.T) {
	cache := metadataCache{unobserved: allMetadata}
	start := time.Unix(1, 0)
	statics, lists := 0, 0
	var current player.BackendSnapshot
	static := func() player.BackendSnapshot { statics++; return current }
	tracks := func() (string, bool) { lists++; return "", false }
	read := func(loadSeq uint64, elapsed time.Duration) player.BackendSnapshot {
		return cache.read(loadSeq, start.Add(elapsed), static, tracks)
	}

	read(1, 0)
	current.Width, current.Height = 1280, 720
	if got := read(1, 250*time.Millisecond); got.Width != 1280 || got.Height != 720 {
		t.Errorf("second poll dimensions = %dx%d, want 1280x720", got.Width, got.Height)
	}
	read(1, time.Second)
	if statics != 2 || lists != 1 {
		t.Errorf("read metadata %d times and tracks %d times, want 2 and 1", statics, lists)
	}
	read(1, 5250*time.Millisecond)
	if statics != 3 || lists != 2 {
		t.Errorf("five-second fallback read metadata %d times and tracks %d times, want 3 and 2", statics, lists)
	}

	current = player.BackendSnapshot{}
	read(2, 6*time.Second)
	current.AudioSampleRate = 48000
	if got := read(2, 6250*time.Millisecond); got.AudioSampleRate != 48000 {
		t.Errorf("replacement audio sample rate = %d, want 48000", got.AudioSampleRate)
	}
	read(2, 7*time.Second)
	if statics != 5 || lists != 3 {
		t.Errorf("audio startup read metadata %d times and tracks %d times, want 5 and 3", statics, lists)
	}
}
