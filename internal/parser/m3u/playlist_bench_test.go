package m3u

import (
	"binggantv/internal/model"
	"fmt"
	"strings"
	"testing"
)

func BenchmarkParseM3U10K(b *testing.B) {
	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n")
	for i := range 10_000 {
		fmt.Fprintf(&playlist, "#EXTINF:-1 tvg-id=\"station-%d\" tvg-name=\"Station %d\" tvg-logo=\"https://example.com/logo/%d.png\" group-title=\"News\",Station %d\nhttps://example.com/live/%d.m3u8\n", i, i, i, i, i)
	}
	raw := playlist.String()
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	for b.Loop() {
		if result, err := ParseString(raw); err != nil || len(result.Channels) != 10_000 {
			b.Fatalf("unexpected playlist result: %v", err)
		}
	}
}

func BenchmarkNormalizeParsed10K(b *testing.B) {
	var playlist strings.Builder
	playlist.WriteString("#EXTM3U\n")
	for i := range 10000 {
		fmt.Fprintf(&playlist, "#EXTINF:-1 group-title=\"News\",Station %d\nhttps://example.com/%d\n", i, i)
	}
	res, err := ParseString(playlist.String())
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		cfg := model.Config{Channels: res.Channels}
		cfg.NormalizeDefaults()
	}
}

func TestParsedEntryIDsSurviveNormalization(t *testing.T) {
	res, err := ParseString("#EXTM3U\n#EXTINF:-1,First\nhttps://example.com/1\n#EXTINF:-1,Duplicate\nhttps://example.com/2\n#EXTINF:-1,Duplicate\nhttps://example.com/2\n")
	if err != nil {
		t.Fatal(err)
	}
	ch := res.Channels[0]
	if ch[model.KeyEntryID] != ch.EntryIdentitySeed() {
		t.Fatal("missing parsed identity")
	}
	if res.Channels[1].EntryID() == res.Channels[2].EntryID() {
		t.Fatal("duplicate parsed entry IDs")
	}
	cfg := model.Config{Channels: res.Channels}
	cfg.NormalizeDefaults()
	if cfg.Channels[1].EntryID() == cfg.Channels[2].EntryID() {
		t.Fatal("duplicate IDs after normalize")
	}
	cfg.Channels[0]["test-marker"] = "shared"
	if ch["test-marker"] != "shared" {
		t.Fatal("normalization copied a channel with a complete identity")
	}
}
