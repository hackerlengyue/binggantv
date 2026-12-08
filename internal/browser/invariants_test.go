package browser

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func BenchmarkSiteRuleExclude(b *testing.B) {
	pageURL, err := url.Parse("https://v.qq.com/x/cover/abc123.html")
	if err != nil {
		b.Fatal(err)
	}
	rule, _ := siteForPage(pageURL)
	if rule == nil {
		b.Fatal("expected tencent-video site rule")
	}
	target, err := url.Parse("https://cdn.video.qq.com/live/stream/segment/chunk_0001.bin")
	if err != nil {
		b.Fatal(err)
	}
	mime := "application/json; charset=utf-8"

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if rule.exclude(target, mime) {
			b.Fatal("unexpected exclude")
		}
	}
}

func TestInvariant_CookieSchemefulSiteAndContextIsolation(t *testing.T) {
	// RFC 6265bis schemeful site: scheme matters, eTLD+1 groups subdomains, IPs stay literal.
	s1, site1, ok1 := cookieSchemefulSite("https://a.sub.example.com:8443/watch")
	s2, site2, ok2 := cookieSchemefulSite("https://b.example.com/embed")
	s3, site3, ok3 := cookieSchemefulSite("http://b.example.com/embed")
	if !ok1 || !ok2 || !ok3 {
		t.Fatalf("expected valid schemeful sites, got (%v,%v,%v)", ok1, ok2, ok3)
	}
	if s1 != s2 || site1 != site2 || site1 != "example.com" {
		t.Fatalf("expected same schemeful site for subdomains: (%q,%q) vs (%q,%q)", s1, site1, s2, site2)
	}
	if s2 == s3 {
		t.Fatalf("expected http and https to be distinct schemeful sites: %q vs %q", s2, s3)
	}
	if site3 != "example.com" {
		t.Fatalf("unexpected site3 = %q", site3)
	}

	// Multi-label public suffix: a.co.uk != b.co.uk.
	_, ukA, okA := cookieSchemefulSite("https://cdn.alpha.co.uk")
	_, ukB, okB := cookieSchemefulSite("https://cdn.beta.co.uk")
	if !okA || !okB || ukA == ukB || ukA != "alpha.co.uk" || ukB != "beta.co.uk" {
		t.Fatalf("public suffix isolation broken: (%q,%v) vs (%q,%v)", ukA, okA, ukB, okB)
	}

	// IP literals remain exact hosts.
	_, ipSite, ipOK := cookieSchemefulSite("https://198.51.100.10:8080/x")
	if !ipOK || ipSite != "198.51.100.10" {
		t.Fatalf("IP schemeful site = (%q,%v)", ipSite, ipOK)
	}

	// Non-HTTP(S) schemes must fail.
	for _, bad := range []string{"file:///etc/passwd", "javascript:alert(1)", "about:blank", "data:text/html,hi", ""} {
		if _, _, ok := cookieSchemefulSite(bad); ok {
			t.Fatalf("cookieSchemefulSite(%q) unexpectedly succeeded", bad)
		}
	}

	// CookieContext isolation for opaque, unverified, and cross-site iframes.
	opaque := SniffedStream{
		pageOrigin:     "https://top.example.com",
		frameOrigin:    "https://player.other.test",
		opaqueAncestor: true,
	}
	if p, f, isOpaque := opaque.CookieContext(); p != "https://top.example.com" || f != "" || !isOpaque {
		t.Fatalf("opaqueAncestor CookieContext = (%q,%q,%v)", p, f, isOpaque)
	}

	unverified := SniffedStream{
		pageOrigin:      "https://top.example.com",
		frameOrigin:     "https://top.example.com",
		unverifiedFrame: true,
	}
	if p, f, isOpaque := unverified.CookieContext(); p != "https://top.example.com" || f != "" || !isOpaque {
		t.Fatalf("unverifiedFrame CookieContext = (%q,%q,%v)", p, f, isOpaque)
	}

	crossSite := SniffedStream{
		pageOrigin:  "https://top.example.com",
		frameOrigin: "https://embed.other.test",
	}
	if p, f, isOpaque := crossSite.CookieContext(); p != "https://top.example.com" || f != "https://embed.other.test" || isOpaque {
		t.Fatalf("crossSite CookieContext = (%q,%q,%v)", p, f, isOpaque)
	}
}

func TestInvariant_SafeAudioURLPublicToPrivateBoundary(t *testing.T) {
	const publicPage = "https://video.example.com/watch/1"
	const publicFrame = "https://player.example.com/embed/1"

	// Public-to-public audio is allowed.
	const goodAudio = "https://cdn.example.com/tracks/audio.m4a"
	if got := SafeAudioURL(publicPage, publicFrame, goodAudio); got != goodAudio {
		t.Fatalf("SafeAudioURL rejected public audio: got %q want %q", got, goodAudio)
	}

	// Public-to-private/loopback/link-local/IPv6-transition/zone/IDNA/non-web must be blocked.
	blockedTargets := []string{
		"http://127.0.0.1/audio.m4a",
		"http://127.0.0.1:8080/audio.m4a",
		"http://[::1]/audio.m4a",
		"http://[::ffff:127.0.0.1]/audio.m4a",
		"http://[::ffff:10.0.0.1]/audio.m4a",
		"http://[::ffff:192.168.1.1]/audio.m4a",
		"http://[fe80::1%25en0]/audio.m4a",
		"http://[64:ff9b::127.0.0.1]/audio.m4a",
		"http://169.254.169.254/latest/meta-data",
		"http://10.0.0.1/audio.m4a",
		"http://172.16.0.1/audio.m4a",
		"http://192.168.1.1/audio.m4a",
		"http://0.0.0.0/audio.m4a",
		"http://localhost/audio.m4a",
		"http://localhost./audio.m4a",
		"http://sub.localhost/audio.m4a",
		"http://0x7f000001/audio.m4a",
		"http://2130706433/audio.m4a",
		"http://0177.0.0.1/audio.m4a",
		"http://localtest.me./audio.m4a\r\nX-Injected: 1",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"https://cdn.example.com/" + strings.Repeat("a", 8200),
	}
	for _, target := range blockedTargets {
		if got := SafeAudioURL(publicPage, publicFrame, target); got != "" {
			t.Fatalf("SafeAudioURL allowed restricted target %q from public page: got %q", target, got)
		}
	}

	// Loopback page may access loopback audio.
	const localPage = "http://127.0.0.1:8080/player"
	const localAudio = "http://127.0.0.1:8080/audio.m4a"
	if got := SafeAudioURL(localPage, localPage, localAudio); got != localAudio {
		t.Fatalf("SafeAudioURL blocked loopback->loopback audio: got %q", got)
	}
}

func TestInvariant_NormalizeAddressInputIdempotenceAndLocalPathNonLeakage(t *testing.T) {
	validInputs := []string{
		"example.com",
		"https://example.com/watch?v=1",
		"http://127.0.0.1:8080/live",
		"m.bilibili.com/video/BV1xx411c7mD",
		"  v.qq.com/x/cover/abc.html  ",
	}
	for _, in := range validInputs {
		first, err := NormalizeAddressInput(in)
		if err != nil {
			t.Fatalf("NormalizeAddressInput(%q) error: %v", in, err)
		}
		second, err := NormalizeAddressInput(first)
		if err != nil {
			t.Fatalf("NormalizeAddressInput(first=%q) error: %v", first, err)
		}
		if first != second {
			t.Fatalf("NormalizeAddressInput not idempotent: f(%q)=%q, f(f)=%q", in, first, second)
		}
	}

	// Local filesystem paths and non-web schemes must never leak as file:// or succeed as local paths.
	localOrBad := []string{
		"/etc/passwd",
		"/Users/time/secret.txt",
		`C:\Windows\win.ini`,
		`\\fileserver\share\video.mp4`,
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:text/html,<h1>hi</h1>",
		"chrome://settings",
		"about:blank",
		"",
		"   ",
	}
	for _, bad := range localOrBad {
		out, err := NormalizeAddressInput(bad)
		if err == nil {
			if strings.HasPrefix(strings.ToLower(out), "file:") || strings.HasPrefix(strings.ToLower(out), "javascript:") || strings.HasPrefix(strings.ToLower(out), "data:") {
				t.Fatalf("NormalizeAddressInput(%q) leaked non-web URL %q", bad, out)
			}
			t.Fatalf("NormalizeAddressInput(%q) unexpectedly succeeded with %q", bad, out)
		}
	}
}

func TestInvariant_StreamCollectorStateMachine(t *testing.T) {
	c := NewStreamCollector()

	// 1. Capacity invariant: filling beyond MaxStreamsPerTab with ads never exceeds cap.
	for i := 0; i < MaxStreamsPerTab+25; i++ {
		c.Add(SniffedStream{
			URL:    fmt.Sprintf("https://ads.example.test/ad_%03d.mp4", i),
			Format: "mp4",
			Kind:   StreamAd,
		})
		if c.Count() > MaxStreamsPerTab {
			t.Fatalf("collector exceeded capacity: %d > %d", c.Count(), MaxStreamsPerTab)
		}
	}
	if c.Count() != MaxStreamsPerTab {
		t.Fatalf("expected collector full at %d, got %d", MaxStreamsPerTab, c.Count())
	}

	// 2. Priority invariant: a primary HLS stream must evict a lower-priority StreamAd when full.
	primaryURL := "https://cdn.example.test/live/main.m3u8"
	if !c.Add(SniffedStream{
		URL:    primaryURL,
		Format: "hls",
		Kind:   StreamPrimary,
	}) {
		t.Fatal("expected primary HLS stream to evict lower-priority ad")
	}
	if c.Count() > MaxStreamsPerTab {
		t.Fatalf("collector exceeded capacity after eviction: %d", c.Count())
	}
	foundPrimary := false
	for _, s := range c.List() {
		if s.URL == primaryURL {
			foundPrimary = true
			break
		}
	}
	if !foundPrimary {
		t.Fatal("primary HLS stream missing after priority eviction")
	}

	// 3. Frame-epoch retirement state machine.
	c.Clear()
	c.Add(SniffedStream{
		URL:        "https://cdn.example.test/f1_old.m3u8",
		Format:     "hls",
		Kind:       StreamPrimary,
		frame:      "frame-1",
		frameEpoch: 1,
		frameReg:   10,
	})
	c.Add(SniffedStream{
		URL:        "https://cdn.example.test/f1_cur.m3u8",
		Format:     "hls",
		Kind:       StreamPrimary,
		frame:      "frame-1",
		frameEpoch: 2,
		frameReg:   10,
	})
	c.Add(SniffedStream{
		URL:        "https://cdn.example.test/f2_keep.m3u8",
		Format:     "hls",
		Kind:       StreamPrimary,
		frame:      "frame-2",
		frameEpoch: 1,
		frameReg:   20,
	})

	if !c.RetireFrameEpochs(map[string]uint64{frameEpochKey("frame-1", 10): 2}) {
		t.Fatal("expected RetireFrameEpochs to retire frame-1 epoch 1")
	}
	remaining := make(map[string]bool)
	for _, s := range c.List() {
		remaining[s.URL] = true
	}
	if remaining["https://cdn.example.test/f1_old.m3u8"] {
		t.Fatal("stale frame-1 epoch 1 stream survived retirement")
	}
	if !remaining["https://cdn.example.test/f1_cur.m3u8"] || !remaining["https://cdn.example.test/f2_keep.m3u8"] {
		t.Fatalf("active streams unexpectedly retired: %+v", remaining)
	}
}

func TestInvariant_UAConfigValidationAndJSONRoundTrip(t *testing.T) {
	// Reject empty, whitespace, control chars, and > MaxCustomUALen.
	badUAs := []string{
		"",
		"   \t  ",
		"Bad\r\nHeader: 1",
		"Bad\nLine",
		"Bad\x00Null",
		"Bad\u2028Sep",
		"Bad\u2029Para",
		strings.Repeat("A", MaxCustomUALen+1),
	}
	for _, bad := range badUAs {
		if _, err := ValidateCustomUA(bad); err == nil {
			t.Fatalf("ValidateCustomUA(%q) unexpectedly succeeded", bad)
		}
		ua, preset := ResolveUA(UAPresetCustom, bad)
		if ua != "" || preset != UAPresetDefault {
			t.Fatalf("ResolveUA(custom, %q) = (%q,%q), want fallback to default", bad, ua, preset)
		}
	}

	// Exact ceiling and literal RANDOM(...) preservation.
	maxUA := strings.Repeat("Z", MaxCustomUALen)
	if got, err := ValidateCustomUA("  " + maxUA + "  "); err != nil || got != maxUA {
		t.Fatalf("ValidateCustomUA(max len) = (%q, %v)", got, err)
	}
	const literalRandom = "RANDOM(Mozilla/5.0)"
	if ua, preset := ResolveUA(UAPresetCustom, literalRandom); ua != literalRandom || preset != UAPresetCustom {
		t.Fatalf("ResolveUA altered literal RANDOM UA: (%q, %q)", ua, preset)
	}

	// JSON round-trip for every preset + custom.
	for _, spec := range UAPresets() {
		cfg := UAConfig{Preset: spec.ID}
		if spec.ID == UAPresetCustom {
			cfg.Custom = "KanKanCustom/2.0"
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("json.Marshal(%+v): %v", cfg, err)
		}
		got := ParseUAConfigJSON(string(raw))
		if got != cfg {
			t.Fatalf("UAConfig JSON round-trip mismatch: got %+v want %+v", got, cfg)
		}
	}
}
