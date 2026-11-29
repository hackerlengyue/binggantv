package m3u

import (
	"errors"
	"strings"
	"testing"
	"time"

	"kankan/internal/model"
)

// TestRound58AltRouteLinePreservesAllURLs pins Codex #1 P2-1: every
// '#'-delimited URL on an x-kankan-route="1" line must become its own flat
// alternate route, in input order, carrying the entry's metadata, and survive
// an export/reparse round trip. The old code kept only urls[0] and silently
// dropped the rest.
func TestRound58AltRouteLinePreservesAllURLs(t *testing.T) {
	input := "#EXTM3U\n" +
		"#EXTINF:-1,Primary\n" +
		"http://a.example/primary.m3u8\n" +
		`#EXTINF:-1 x-kankan-route="1" http-user-agent="AltUA/1.0" http-referrer="https://ref.example/" tvg-id="alt-1",Primary` + "\n" +
		"http://a.example/1.m3u8#http://b.example/2.m3u8#http://c.example/3.m3u8#http://d.example/4.m3u8#token=abc\n"

	want := []string{
		"http://a.example/1.m3u8",
		"http://b.example/2.m3u8",
		"http://c.example/3.m3u8",
		"http://d.example/4.m3u8#token=abc",
	}

	assertRoutes := func(t *testing.T, res *model.PlaylistResult) {
		t.Helper()
		if len(res.Channels) != 1 {
			t.Fatalf("channels = %d, want 1", len(res.Channels))
		}
		ch := res.Channels[0]
		if got := ch.URL(); got != "http://a.example/primary.m3u8" {
			t.Fatalf("primary URL = %q", got)
		}
		subs := ch.SubChannels()
		if len(subs) != len(want) {
			t.Fatalf("alternate routes = %d, want %d: %+v", len(subs), len(want), subs)
		}
		if got := ch.SubChannelCount(); got != len(want) {
			t.Fatalf("sub-channel count = %d, want %d", got, len(want))
		}
		seenKeys := make(map[string]struct{}, len(subs))
		for i, sub := range subs {
			if got := sub.URL(); got != want[i] {
				t.Fatalf("route[%d] URL = %q, want %q", i, got, want[i])
			}
			if got := sub[model.KeyHTTPUserAgent]; got != "AltUA/1.0" {
				t.Fatalf("route[%d] user-agent = %q, want AltUA/1.0", i, got)
			}
			if got := sub[model.KeyHTTPReferrer]; got != "https://ref.example/" {
				t.Fatalf("route[%d] referrer = %q", i, got)
			}
			if got := sub[model.KeyTvgID]; got != "alt-1" {
				t.Fatalf("route[%d] tvg-id = %q", i, got)
			}
			if got := sub.Name(); got != "Primary" {
				t.Fatalf("route[%d] name = %q, want Primary", i, got)
			}
			key := sub[model.KeyChannelKey]
			if key == "" {
				t.Fatalf("route[%d] missing channel key", i)
			}
			if _, dup := seenKeys[key]; dup {
				t.Fatalf("route[%d] key %q shared with an earlier route", i, key)
			}
			seenKeys[key] = struct{}{}
		}
	}

	res, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	assertRoutes(t, res)

	exported := ExportM3U(res)
	if got := strings.Count(exported, `x-kankan-route="1"`); got != len(want) {
		t.Fatalf("exported %d x-kankan-route entries, want %d:\n%s", got, len(want), exported)
	}
	res2, err := ParseString(exported)
	if err != nil {
		t.Fatalf("reparse export: %v", err)
	}
	assertRoutes(t, res2)
}

// TestRound58AltRouteLineCannotBypassPerChannelCap makes sure the per-channel
// route cap counts every '#'-delimited URL on an x-kankan-route="1" line. The
// old code attached only urls[0], so an arbitrarily large alt line cost one
// route; now exactly maxSubChannelsPerChannel URLs fit and one more is
// rejected instead of being truncated.
func TestRound58AltRouteLineCannotBypassPerChannelCap(t *testing.T) {
	build := func(routes int) string {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXTINF:-1,Primary\nhttp://a.example/primary.m3u8\n")
		b.WriteString(`#EXTINF:-1 x-kankan-route="1",Primary` + "\n")
		b.WriteString("http://a.example/0.m3u8")
		for i := 1; i < routes; i++ {
			b.WriteString("#http://b.example/alt.m3u8")
		}
		b.WriteString("\n")
		return b.String()
	}

	res, err := ParseString(build(maxSubChannelsPerChannel))
	if err != nil {
		t.Fatalf("exactly %d routes must parse: %v", maxSubChannelsPerChannel, err)
	}
	if got := len(res.Channels[0].SubChannels()); got != maxSubChannelsPerChannel {
		t.Fatalf("alternate routes = %d, want %d", got, maxSubChannelsPerChannel)
	}

	_, err = ParseString(build(maxSubChannelsPerChannel + 1))
	if !errors.Is(err, ErrTooManyChannels) {
		t.Fatalf("err = %v, want ErrTooManyChannels", err)
	}
}

// TestRound58AltRouteMultiURLAccumulationCap covers the cross-line variant of
// the same bypass: each alt line packs two URLs, so before the fix 2x the cap
// could accumulate while pendingSubs only grew by one entry per line.
func TestRound58AltRouteMultiURLAccumulationCap(t *testing.T) {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXTINF:-1,Primary\nhttp://a.example/primary.m3u8\n")
	for i := 0; i <= maxSubChannelsPerChannel/2; i++ {
		b.WriteString(`#EXTINF:-1 x-kankan-route="1",Primary` + "\n")
		b.WriteString("http://a.example/x.m3u8#http://b.example/y.m3u8\n")
	}
	_, err := ParseString(b.String())
	if !errors.Is(err, ErrTooManyChannels) {
		t.Fatalf("err = %v, want ErrTooManyChannels", err)
	}
}

// TestRound58AltRouteMultiURLByteCap keeps the serialized-byte budget honest
// for multi-URL alt lines: a huge inherited #EXTGRP is materialized into every
// '#'-delimited route, and all of them must count toward the cap.
func TestRound58AltRouteMultiURLByteCap(t *testing.T) {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXTGRP:")
	b.WriteString(strings.Repeat("G", 500_000))
	b.WriteString("\n#EXTINF:-1,Primary\nhttp://a.example/0.ts\n")
	b.WriteString(`#EXTINF:-1 x-kankan-route="1",Primary` + "\n")
	b.WriteString("http://a.example/1.ts")
	b.WriteString(strings.Repeat("#http://b.example/2.ts", 200))
	b.WriteString("\n")

	start := time.Now()
	_, err := ParseString(b.String())
	if !errors.Is(err, ErrPlaylistTooLarge) {
		t.Fatalf("err = %v, want ErrPlaylistTooLarge", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("rejection took %v, want a bounded run", elapsed)
	}
}
