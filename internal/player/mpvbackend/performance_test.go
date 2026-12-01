package mpvbackend

import (
	"binggantv/internal/player"
	"testing"
	"time"
)

func BenchmarkMPVHeaderFields(b *testing.B) {
	headers := map[string]string{
		"Accept": "*/*", "accept": "video/*", "X-Zeta": "last", "X-Test": "a,b",
		"X-Path": `C:\a,b`, "Host": "example.test", "Referer": "https://example.test/",
	}
	const want = `Accept: */*,accept: video/*,X-Path: C:\\a\,b,X-Test: a\,b,X-Zeta: last`
	b.ReportAllocs()
	for b.Loop() {
		if got := headerFields(headers); got != want {
			b.Fatalf("headerFields() = %q, want %q", got, want)
		}
	}
}

const benchmarkTracks = `[
		{"id":1,"type":"video","codec":"h264","selected":true},
		{"id":3,"type":"audio","title":"Commentary","lang":"eng","codec":"ac3","demux-channel-count":6},
		{"id":2,"type":"audio","title":"English","lang":"eng","codec":"aac","demux-channel-count":2,"selected":true},
		{"id":5,"type":"sub","title":"English SDH","lang":"eng","codec":"subrip"},
		{"id":4,"type":"sub","title":"Forced","lang":"eng","codec":"ass","selected":true}
	]`

func BenchmarkMPVTrackList(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		audio, subs := parseTrackList(benchmarkTracks)
		if len(audio) != 2 || len(subs) != 2 || audio[0].ID != 2 || subs[0].ID != 4 {
			b.Fatal("incomplete track list")
		}
	}
}

func BenchmarkMPVUnchangedMetadata(b *testing.B) {
	var cache metadataCache
	now := time.Now()
	static := func() player.BackendSnapshot { return player.BackendSnapshot{Width: 1920} }
	read := func() (string, bool) { return benchmarkTracks, true }
	cache.read(1, now, static, read) // startup has already delivered the initial metadata
	for b.Loop() {
		snap := cache.read(1, time.Now(), static, read)
		if len(snap.AudioTracks) != 2 {
			b.Fatal("missing tracks")
		}
	}
}
func TestMPVMetadataInvalidation(t *testing.T) {
	var c metadataCache
	var loadSeq uint64 = 1
	now := time.Now()
	statics, lists := 0, 0
	read := func() {
		c.read(loadSeq, now, func() player.BackendSnapshot { statics++; return player.BackendSnapshot{} }, func() (string, bool) { lists++; return benchmarkTracks, true })
	}
	read()
	read()
	c.dirty = staticMetadata
	read()
	if statics != 2 || lists != 1 || len(c.snapshot.AudioTracks) != 2 {
		t.Fatalf("read metadata %d times and tracks %d times", statics, lists)
	}
	c.dirty = trackMetadata
	read()
	loadSeq++
	read()
	if statics != 3 || lists != 3 {
		t.Fatalf("after load: metadata %d, tracks %d", statics, lists)
	}
}
