package m3u

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// TestRound56SchemeProbeIsLinear guards Audit Z's P1: the scheme prefix checks
// used to lowercase the entire remaining line at every '#' or ',', so a crafted
// line such as "http://a/" + 200k '#' spent >13s and allocated gigabytes.
// Linear probing must stay far below the 500ms budget.
func TestRound56SchemeProbeIsLinear(t *testing.T) {
	const repeat = 200_000
	const budget = 500 * time.Millisecond

	cases := []struct {
		name    string
		content string
	}{
		{
			name:    "TXT bare URL followed by hashes",
			content: "http://a/" + strings.Repeat("#", repeat) + "\n",
		},
		{
			name:    "M3U URL followed by hashes",
			content: "#EXTM3U\n#EXTINF:-1,Hash\nhttp://a/" + strings.Repeat("#", repeat) + "\n",
		},
		{
			name:    "TXT named line with comma flood",
			content: "x," + strings.Repeat(",", repeat) + "http://a.b/c\n",
		},
		{
			name:    "TXT named line with spaced comma flood",
			content: "x," + strings.Repeat(", ", repeat/2) + "http://a.b/c\n",
		},
		{
			name:    "TXT named line with comma flood and trailing spaces",
			content: "x," + strings.Repeat(",", repeat) + "http://a.b/c" + strings.Repeat(" ", repeat/2),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			res, err := ParseString(tc.content)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("ParseString: %v", err)
			}
			if len(res.Channels) != 1 {
				t.Fatalf("channels = %d, want 1", len(res.Channels))
			}
			if got := res.Channels[0].URL(); !strings.HasPrefix(got, "http://") && !strings.HasPrefix(got, "HTTP://") {
				t.Fatalf("unexpected channel URL %q", got)
			}
			if elapsed > budget {
				t.Fatalf("parse took %v, want under %v (quadratic scheme probing?)", elapsed, budget)
			}
		})
	}
}

// TestRound56SchemeProbeHelperTruthTable pins the allocation-free prefix
// helpers to the exact semantics of the previous strings.ToLower version.
func TestRound56SchemeProbeHelperTruthTable(t *testing.T) {
	matching := []string{
		"http://a", "https://a", "rtp://a", "rtsp://a", "rtmp://a", "rtmps://a", "udp://a", "mms://a", "mmsh://a",
		"HTTP://a", "HTTPS://A", "RTP://a", "RTSP://a", "RTMP://a", "RTMPS://a", "UDP://a", "MMS://a", "MMSH://a",
	}
	for _, s := range matching {
		if !startsWithSupportedStreamScheme(s) {
			t.Fatalf("startsWithSupportedStreamScheme(%q) = false, want true", s)
		}
		if !hasStreamSchemePrefix(s) {
			t.Fatalf("hasStreamSchemePrefix(%q) = false, want true", s)
		}
	}

	// Scheme-only strings must keep the old "len(s) > len(prefix)" behaviour.
	bareSchemes := []string{
		"http://", "https://", "rtp://", "rtsp://", "rtmp://", "rtmps://", "udp://", "mms://", "mmsh://",
		"HTTP://", "HTTPS://", "RTSP://", "MMSH://",
	}
	for _, s := range bareSchemes {
		if !startsWithSupportedStreamScheme(s) {
			t.Fatalf("startsWithSupportedStreamScheme(%q) = false, want true", s)
		}
		if hasStreamSchemePrefix(s) {
			t.Fatalf("hasStreamSchemePrefix(%q) = true, want false (empty host)", s)
		}
	}

	rejecting := []string{
		"", "http:/", "http:", "httpx://a", "hls://a", "HLS://a", "mmst://a", "MMST://a", "ftp://a",
		" http://a", "#http://a", strings.Repeat("A", 1<<16), "ühttp://a",
	}
	for _, s := range rejecting {
		if startsWithSupportedStreamScheme(s) {
			t.Fatalf("startsWithSupportedStreamScheme(%q) = true, want false", s)
		}
		if hasStreamSchemePrefix(s) {
			t.Fatalf("hasStreamSchemePrefix(%q) = true, want false", s)
		}
	}

	// Only a few leading bytes may ever be inspected.
	huge := strings.Repeat("a", 1<<20)
	if got := testing.AllocsPerRun(50, func() { _ = hasStreamSchemePrefix(huge) }); got != 0 {
		t.Fatalf("hasStreamSchemePrefix allocates %.2f times per call, want 0", got)
	}
}

// TestRound56UppercaseSchemesParity verifies uppercase spellings behave exactly
// like their lowercase counterparts for every scheme, supported or not.
func TestRound56UppercaseSchemesParity(t *testing.T) {
	schemes := []string{
		"http://", "https://", "rtp://", "rtsp://", "rtmp://", "rtmps://", "udp://", "mms://", "mmsh://",
		"mmst://", "hls://", "ftp://",
	}
	for _, scheme := range schemes {
		lower := scheme + "example.com/live"
		upper := strings.ToUpper(scheme) + "example.com/live"
		if got, want := IsSupportedStreamURL(upper), IsSupportedStreamURL(lower); got != want {
			t.Fatalf("IsSupportedStreamURL(%q) = %v, want %v (case parity with %q)", upper, got, want, lower)
		}
	}

	for _, scheme := range []string{"http", "https", "rtp", "rtsp", "rtmp", "rtmps", "udp", "mms", "mmsh"} {
		if u := strings.ToUpper(scheme) + "://example.com/live"; !IsSupportedStreamURL(u) {
			t.Fatalf("IsSupportedStreamURL(%q) = false, want true for supported scheme", u)
		}
	}
	for _, scheme := range []string{"mmst", "hls", "ftp"} {
		if u := strings.ToUpper(scheme) + "://example.com/live"; IsSupportedStreamURL(u) {
			t.Fatalf("IsSupportedStreamURL(%q) = true, want false for unsupported scheme", u)
		}
	}

	urls := splitMultiRouteURLs("HTTP://a.example/live#sec=1#RTSP://b.example/live#UDP://239.0.0.1:1234")
	if len(urls) != 3 {
		t.Fatalf("uppercase multi-route URLs = %d (%v), want 3", len(urls), urls)
	}
	if urls[0] != "HTTP://a.example/live#sec=1" {
		t.Fatalf("first route = %q, want fragment-preserving primary", urls[0])
	}
}

// TestRound56MultiRouteWhitespaceParity keeps the strings.TrimSpace whitespace
// definition for route separators when only the leading side is trimmed.
func TestRound56MultiRouteWhitespaceParity(t *testing.T) {
	for _, sep := range []string{" ", "\t", "\r", "\n", "\v", "\f", " ", " "} {
		raw := "http://a.example/live#" + sep + "http://b.example/live"
		if urls := splitMultiRouteURLs(raw); len(urls) != 2 {
			t.Fatalf("separator %q: splitMultiRouteURLs returned %d URLs (%v), want 2", sep, len(urls), urls)
		}
	}
	// A '#' not followed by a supported scheme is part of the URL fragment.
	urls := splitMultiRouteURLs("http://a.example/live#sec=1")
	if len(urls) != 1 || urls[0] != "http://a.example/live#sec=1" {
		t.Fatalf("fragment handling changed: %v", urls)
	}
}

// TestRound56NormalRoutesAndCommaLines is the correctness counterpart: normal
// multi-route, comma and mixed-case lines still parse as before.
func TestRound56NormalRoutesAndCommaLines(t *testing.T) {
	txt := "央视,#genre#\n" +
		"频道A,http://a.example/1.m3u8#RTSP://b.example/1.m3u8\n" +
		"频道B,http://c.example/2.m3u8\n"
	res, err := ParseString(txt)
	if err != nil {
		t.Fatalf("ParseString TXT: %v", err)
	}
	if len(res.Channels) != 2 {
		t.Fatalf("TXT channels = %d, want 2: %+v", len(res.Channels), res.Channels)
	}
	subs := res.Channels[0].SubChannels()
	if len(subs) != 1 || subs[0].URL() != "RTSP://b.example/1.m3u8" {
		t.Fatalf("multi-route sub-channels mismatch: %+v", subs)
	}
	if res.Channels[1].Name() != "频道B" || res.Channels[1].URL() != "http://c.example/2.m3u8" {
		t.Fatalf("named TXT line mismatch: %+v", res.Channels[1])
	}

	m3u := "#EXTM3U\n#EXTINF:-1,Case\nHTTP://a.example/1.m3u8#HTTPS://b.example/1.m3u8\n"
	m3uRes, err := ParseString(m3u)
	if err != nil {
		t.Fatalf("ParseString M3U: %v", err)
	}
	if len(m3uRes.Channels) != 1 {
		t.Fatalf("M3U channels = %d, want 1", len(m3uRes.Channels))
	}
	if got := m3uRes.Channels[0].SubChannelCount(); got != 1 {
		t.Fatalf("M3U sub-channel count = %d, want 1", got)
	}
}

// TestRound56LineLengthCap verifies overlong physical lines are rejected with a
// typed error instead of being assembled in unbounded memory.
func TestRound56LineLengthCap(t *testing.T) {
	t.Run("M3U body line", func(t *testing.T) {
		content := "#EXTM3U\n#EXTINF:-1,Long\n" + strings.Repeat("a", maxPlaylistLineBytes+1) + "\n"
		start := time.Now()
		_, err := ParseString(content)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected error for overlong line")
		}
		if !errors.Is(err, ErrLineTooLong) {
			t.Fatalf("error = %v, want ErrLineTooLong", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("overlong line rejection took %v, want under 2s", elapsed)
		}
	})

	t.Run("TXT first line", func(t *testing.T) {
		content := strings.Repeat("a", maxPlaylistLineBytes+4096)
		_, err := ParseString(content)
		if err == nil || !errors.Is(err, ErrLineTooLong) {
			t.Fatalf("error = %v, want ErrLineTooLong", err)
		}
	})

	t.Run("line under cap still parsed", func(t *testing.T) {
		longURL := "http://a.example/" + strings.Repeat("c", 900_000)
		res, err := ParseString(longURL)
		if err != nil {
			t.Fatalf("ParseString long URL: %v", err)
		}
		if len(res.Channels) != 1 || res.Channels[0].URL() != longURL {
			t.Fatalf("long under-cap line mishandled: channels=%d", len(res.Channels))
		}
	})
}

// TestRound56ChannelCapRejectsHugePlaylist guards Audit Z's P2: a 60 MiB
// playlist of tiny "http://a.b/c" lines used to materialize millions of
// channel maps (~1.5 GB live heap). The cap must reject it with a clear error.
func TestRound56ChannelCapRejectsHugePlaylist(t *testing.T) {
	line := "http://a.b/c\n"
	var b strings.Builder
	b.Grow((maxParsedChannels + 1) * len(line))
	for i := 0; i < maxParsedChannels+1; i++ {
		b.WriteString(line)
	}

	start := time.Now()
	_, err := ParseString(b.String())
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error for playlist exceeding maxParsedChannels")
	}
	if !errors.Is(err, ErrTooManyChannels) {
		t.Fatalf("error = %v, want ErrTooManyChannels", err)
	}
	if elapsed > 30*time.Second {
		t.Fatalf("channel cap rejection took %v, want a bounded run", elapsed)
	}
}

// TestRound56ChannelCapCountsAlternateRoutes makes sure multi-route entries
// contribute to the same budget instead of bypassing it.
func TestRound56ChannelCapCountsAlternateRoutes(t *testing.T) {
	// Each line holds one primary plus many alternate routes; a handful of
	// lines must be enough to cross the cap without needing 250k lines.
	routes := 20_000
	line := "http://a.example/live" + strings.Repeat("#http://b.example/live", routes) + "\n"
	lines := maxParsedChannels/(routes+1) + 2
	var b strings.Builder
	b.Grow(lines * len(line))
	for i := 0; i < lines; i++ {
		b.WriteString(line)
	}

	_, err := ParseString(b.String())
	if err == nil || !errors.Is(err, ErrTooManyChannels) {
		t.Fatalf("error = %v, want ErrTooManyChannels", err)
	}
}

// TestRound56MultiRouteAmplificationGuards covers Reviewer 19's P1/P2 bypasses:
// large inherited metadata duplicated across many '#' routes or x-kankan-route="1"
// entries must be rejected immediately before cloning or JSON-marshaling.
func TestRound56MultiRouteAmplificationGuards(t *testing.T) {
	t.Run("TXT huge name + 60k routes rejected before materialization", func(t *testing.T) {
		line := strings.Repeat("A", 500_000) + ",rtp://a" + strings.Repeat("#rtp://a", 60_000)
		start := time.Now()
		_, err := ParseString(line)
		elapsed := time.Since(start)
		if !errors.Is(err, ErrTooManyChannels) {
			t.Fatalf("err = %v, want ErrTooManyChannels", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("took %v, want instant rejection", elapsed)
		}
	})

	t.Run("TXT huge name + 200 routes exceeds byte budget", func(t *testing.T) {
		line := strings.Repeat("A", 500_000) + ",rtp://a" + strings.Repeat("#rtp://a", 200)
		start := time.Now()
		_, err := ParseString(line)
		elapsed := time.Since(start)
		if !errors.Is(err, ErrPlaylistTooLarge) {
			t.Fatalf("err = %v, want ErrPlaylistTooLarge", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("took %v, want instant rejection", elapsed)
		}
	})

	t.Run("TXT huge group + 200 routes exceeds byte budget", func(t *testing.T) {
		content := strings.Repeat("G", 500_000) + ",#genre#\nrtp://a" + strings.Repeat("#rtp://a", 200) + "\n"
		start := time.Now()
		_, err := ParseString(content)
		elapsed := time.Since(start)
		if !errors.Is(err, ErrPlaylistTooLarge) {
			t.Fatalf("err = %v, want ErrPlaylistTooLarge", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("took %v, want instant rejection", elapsed)
		}
	})

	t.Run("M3U huge title + 200 multi-routes exceeds byte budget", func(t *testing.T) {
		content := "#EXTM3U\n#EXTINF:-1," + strings.Repeat("T", 500_000) + "\nrtp://a" + strings.Repeat("#rtp://a", 200) + "\n"
		start := time.Now()
		_, err := ParseString(content)
		elapsed := time.Since(start)
		if !errors.Is(err, ErrPlaylistTooLarge) {
			t.Fatalf("err = %v, want ErrPlaylistTooLarge", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("took %v, want instant rejection", elapsed)
		}
	})

	t.Run("M3U huge EXTGRP + x-kankan-route alt routes bounded", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXTGRP:")
		b.WriteString(strings.Repeat("G", 500_000))
		b.WriteString("\n#EXTINF:-1,Primary\nhttp://a.example/0.ts\n")
		for i := 1; i <= 200; i++ {
			b.WriteString("#EXTINF:-1 x-kankan-route=\"1\",Primary\nhttp://a.example/alt.ts\n")
		}
		start := time.Now()
		_, err := ParseString(b.String())
		elapsed := time.Since(start)
		if !errors.Is(err, ErrPlaylistTooLarge) {
			t.Fatalf("err = %v, want ErrPlaylistTooLarge", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("took %v, want instant rejection", elapsed)
		}
	})

	t.Run("M3U x-kankan-route per-channel cap enforced", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXTINF:-1,Primary\nhttp://a.example/0.ts\n")
		for i := 0; i < maxSubChannelsPerChannel+1; i++ {
			b.WriteString("#EXTINF:-1 x-kankan-route=\"1\",Primary\nhttp://a.example/alt.ts\n")
		}
		_, err := ParseString(b.String())
		if !errors.Is(err, ErrTooManyChannels) {
			t.Fatalf("err = %v, want ErrTooManyChannels", err)
		}
	})

	t.Run("multi-line route accumulation hits maxParsedChannels under per-channel cap", func(t *testing.T) {
		// 100 routes per line (<= 256) across enough lines to exceed 250,000 total routes.
		line := "Ch,http://a.example/0" + strings.Repeat("#http://b.example/1", 100) + "\n"
		lines := maxParsedChannels/101 + 2
		var b strings.Builder
		b.Grow(lines * len(line))
		for i := 0; i < lines; i++ {
			b.WriteString(line)
		}
		_, err := ParseString(b.String())
		if !errors.Is(err, ErrTooManyChannels) {
			t.Fatalf("err = %v, want ErrTooManyChannels", err)
		}
	})

	t.Run("TXT scheme-like comma flood stays linear", func(t *testing.T) {
		line := "Name," + strings.Repeat("http://,", 50_000) + "http://valid.example/live.m3u8"
		start := time.Now()
		_, _ = ParseString(line)
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("scheme-like comma flood took %v, want <500ms", elapsed)
		}
	})

	t.Run("readLine exact 1 MiB boundary and CRLF split across 32 KiB buffer", func(t *testing.T) {
		// Place \r at byte 32767 and \n at byte 32768 (bufio 32 KiB boundary).
		prefix := "http://a.example/"
		url32k := prefix + strings.Repeat("x", 32767-len(prefix))
		res, err := ParseString(url32k + "\r\nhttp://b.example/2.m3u8\r\n")
		if err != nil {
			t.Fatalf("32 KiB CRLF boundary ParseString: %v", err)
		}
		if len(res.Channels) != 2 || res.Channels[0].URL() != url32k || res.Channels[1].URL() != "http://b.example/2.m3u8" {
			t.Fatalf("32 KiB CRLF boundary channels = %d", len(res.Channels))
		}

		// Exact maxPlaylistLineBytes including trailing \n must succeed.
		exactURL := prefix + strings.Repeat("y", maxPlaylistLineBytes-len(prefix)-1)
		resExact, err := ParseString(exactURL + "\n")
		if err != nil {
			t.Fatalf("exact 1 MiB line failed: %v", err)
		}
		if len(resExact.Channels) != 1 || resExact.Channels[0].URL() != exactURL {
			t.Fatalf("exact 1 MiB line mismatch")
		}
	})
}
