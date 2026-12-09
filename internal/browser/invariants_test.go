package browser

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/net/idna"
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

func makeBenchmarkSnifferDrainJSON(itemCount int) (rawJSON, pageURL, pageTitle, userAgent string) {
	pageURL = "https://www.bilibili.com/video/BV1xx411c7mD?p=1"
	pageTitle = "Benchmark Video"
	userAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)"
	var sb strings.Builder
	sb.WriteString(`[{"__kankanPage":{"href":"`)
	sb.WriteString(pageURL)
	sb.WriteString(`","document":"doc-1","epoch":3},"__kankanFrameEpochs":{"frame-1":2,"frame-2":2},"__kankanFrameRegs":{"frame-1":11,"frame-2":12},"__kankanFrameOrigins":{"frame-1":"https://player.bilibili.com","frame-2":"https://www.bilibili.com"}}`)
	for i := 0; i < itemCount; i++ {
		sb.WriteString(`,{"url":"https://upos-sz-mirrorcos.bilivideo.com/upgcxcode/12/34/stream_`)
		sb.WriteString(fmt.Sprintf("%03d", i))
		if i%3 == 0 {
			sb.WriteString(`.m3u8?e=1700000000&uipk=5","mime":"application/vnd.apple.mpegurl","source":"site.playurl","confirmed":true,"durationSec":1840,"quality":"1080P","mediaID":"bilibili:BV1xx411c7mD","refPolicy":"strict-origin-when-cross-origin","top":true,"epoch":3,"href":"`)
			sb.WriteString(pageURL)
			sb.WriteString(`"}`)
		} else if i%3 == 1 {
			sb.WriteString(`.m4s?e=1700000000","mime":"video/mp4","source":"site.dash","confirmed":true,"durationSec":1840,"quality":"720P","mediaID":"bilibili:BV1xx411c7mD","audioURL":"https://upos-sz-mirrorcos.bilivideo.com/upgcxcode/12/34/audio_`)
			sb.WriteString(fmt.Sprintf("%03d", i))
			sb.WriteString(`.m4s?e=1700000000","refPolicy":"strict-origin-when-cross-origin","top":true,"epoch":3,"href":"`)
			sb.WriteString(pageURL)
			sb.WriteString(`"}`)
		} else {
			sb.WriteString(`.mp4?token=abc123","mime":"video/mp4","source":"fetch","refPolicy":"strict-origin-when-cross-origin","frame":"frame-1","frameReg":11,"frameOrigin":"https://player.bilibili.com","epoch":2,"href":"https://player.bilibili.com/player.html?bvid=BV1xx411c7mD"}`)
		}
	}
	sb.WriteString(`]`)
	return sb.String(), pageURL, pageTitle, userAgent
}

func BenchmarkParseSnifferDrain_200Items(b *testing.B) {
	rawJSON, pageURL, pageTitle, userAgent := makeBenchmarkSnifferDrainJSON(200)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		drain := ParseSnifferDrain(rawJSON)
		streams := drain.Streams(pageURL, pageTitle, userAgent)
		if len(streams) != 200 {
			b.Fatalf("got %d streams, want 200", len(streams))
		}
	}
}

func BenchmarkSnifferDrainStreams_200Items(b *testing.B) {
	rawJSON, pageURL, pageTitle, userAgent := makeBenchmarkSnifferDrainJSON(200)
	drain := ParseSnifferDrain(rawJSON)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		streams := drain.Streams(pageURL, pageTitle, userAgent)
		if len(streams) != 200 {
			b.Fatalf("got %d streams, want 200", len(streams))
		}
	}
}

func BenchmarkRetireFrameEpochs_100Frames(b *testing.B) {
	c := NewStreamCollector()
	c.blocked = make(map[streamCaptureKey]bool, 100)
	epochs := make(map[string]uint64, 101)
	epochs[frameRetireSyncKey] = 1
	for f := 0; f < 100; f++ {
		frame := fmt.Sprintf("frame-%03d", f)
		reg := uint64(f + 1)
		epochs[frameEpochKey(frame, reg)] = 2
		c.blocked[streamCaptureKey{
			url:      fmt.Sprintf("https://ads.example.com/b_%03d.mp4", f),
			frame:    frame,
			frameReg: reg,
			epoch:    2,
		}] = true
		if f < MaxStreamsPerTab {
			urlStr := fmt.Sprintf("https://cdn.example.com/live/s_%03d.m3u8", f)
			c.Add(SniffedStream{
				URL:        urlStr,
				Format:     "hls",
				Kind:       StreamPrimary,
				frame:      frame,
				frameReg:   reg,
				frameEpoch: 2,
			})
			// Add a second live iframe owner for the same stream.
			f2 := (f + 1) % 100
			c.Add(SniffedStream{
				URL:        urlStr,
				Format:     "hls",
				Kind:       StreamPrimary,
				frame:      fmt.Sprintf("frame-%03d", f2),
				frameReg:   uint64(f2 + 1),
				frameEpoch: 2,
			})
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if c.RetireFrameEpochs(epochs) {
			b.Fatal("unexpected retirement in steady-state benchmark")
		}
	}
}

// TestInvariant_CookieSchemefulSiteAndContextIsolation (B1) runs randomized
// property-based tests over PSL multi-label domains, IPv4/IPv6 literals, ports,
// CookieContext, PlaybackOrigin, and mediaRefererForTargets across all referrer policies.
func TestInvariant_CookieSchemefulSiteAndContextIsolation(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xB101, 0x6265))

	// 1. Randomized PSL multi-label domain / IPv4 / IPv6 / port schemeful site PBT.
	suffixes := []string{"com", "net", "org", "co.uk", "com.cn", "co.jp", "or.jp", "com.au", "co.nz"}
	labels := []string{"alpha", "beta", "gamma", "video", "cdn", "edge", "live", "watch"}
	ports := []string{"", ":80", ":443", ":8080", ":8443"}
	schemes := []string{"http", "https"}

	for trial := 0; trial < 300; trial++ {
		suf := suffixes[rng.IntN(len(suffixes))]
		regA := labels[rng.IntN(len(labels))] + fmt.Sprintf("%d", rng.IntN(20))
		regB := regA + "x"
		sub1 := labels[rng.IntN(len(labels))]
		sub2 := labels[rng.IntN(len(labels))] + "." + labels[rng.IntN(len(labels))]
		sc := schemes[rng.IntN(len(schemes))]
		otherSc := "http"
		if sc == "http" {
			otherSc = "https"
		}
		p1 := ports[rng.IntN(len(ports))]
		p2 := ports[rng.IntN(len(ports))]

		u1 := fmt.Sprintf("%s://%s.%s.%s%s/a", sc, sub1, regA, suf, p1)
		u2 := fmt.Sprintf("%s://%s.%s.%s%s/b", sc, sub2, regA, suf, p2)
		uDiffReg := fmt.Sprintf("%s://%s.%s.%s/c", sc, sub1, regB, suf)
		uDiffScheme := fmt.Sprintf("%s://%s.%s.%s/d", otherSc, sub1, regA, suf)

		s1, site1, ok1 := cookieSchemefulSite(u1)
		s2, site2, ok2 := cookieSchemefulSite(u2)
		s3, site3, ok3 := cookieSchemefulSite(uDiffReg)
		s4, site4, ok4 := cookieSchemefulSite(uDiffScheme)
		wantSite := regA + "." + suf
		if !ok1 || !ok2 || !ok3 || !ok4 {
			t.Fatalf("trial %d unexpected parse failure: (%v,%v,%v,%v)", trial, ok1, ok2, ok3, ok4)
		}
		if s1 != s2 || site1 != wantSite || site2 != wantSite {
			t.Fatalf("trial %d subdomain grouping failed: (%q,%q) vs (%q,%q) want %q", trial, s1, site1, s2, site2, wantSite)
		}
		if s3 != s1 || site3 == site1 || site3 != regB+"."+suf {
			t.Fatalf("trial %d PSL isolation failed: (%q,%q) vs (%q,%q)", trial, s3, site3, s1, site1)
		}
		if s4 == s1 || site4 != wantSite {
			t.Fatalf("trial %d scheme separation failed: (%q,%q) vs (%q,%q)", trial, s4, site4, s1, site1)
		}

		// IPv4 and IPv6 literals remain exact literal sites.
		ip4 := fmt.Sprintf("198.51.100.%d", 1+rng.IntN(250))
		_, gotIP4, okIP4 := cookieSchemefulSite(fmt.Sprintf("%s://%s%s/p", sc, ip4, p1))
		if !okIP4 || gotIP4 != ip4 {
			t.Fatalf("trial %d IPv4 literal site = (%q,%v), want %q", trial, gotIP4, okIP4, ip4)
		}
		ip6 := fmt.Sprintf("2001:db8::%x", 1+rng.IntN(0xfffe))
		_, gotIP6, okIP6 := cookieSchemefulSite(fmt.Sprintf("%s://[%s]%s/p", sc, ip6, p2))
		if !okIP6 || gotIP6 != ip6 {
			t.Fatalf("trial %d IPv6 literal site = (%q,%v), want %q", trial, gotIP6, okIP6, ip6)
		}
	}

	// Non-HTTP(S) schemes must fail.
	for _, bad := range []string{"file:///etc/passwd", "javascript:alert(1)", "about:blank", "data:text/html,hi", "ftp://example.com/a", ""} {
		if _, _, ok := cookieSchemefulSite(bad); ok {
			t.Fatalf("cookieSchemefulSite(%q) unexpectedly succeeded", bad)
		}
	}

	// 2. Randomized CookieContext & PlaybackOrigin PBT.
	for trial := 0; trial < 200; trial++ {
		pageOrigin := fmt.Sprintf("https://top%d.example.com", rng.IntN(5))
		frameOrigin := fmt.Sprintf("https://frame%d.other.test", rng.IntN(5))
		if rng.IntN(2) == 0 {
			frameOrigin = pageOrigin
		}
		targetURL := fmt.Sprintf("https://cdn%d.media.test/live.m3u8", rng.IntN(5))
		if rng.IntN(3) == 0 {
			targetURL = frameOrigin + "/live.m3u8"
		}
		if rng.IntN(6) == 0 {
			targetURL = "http://127.0.0.1:8080/secret.m3u8" // SSRF target from public page
		}
		unverified := rng.IntN(4) == 0
		opaqueAnc := rng.IntN(4) == 0
		crossSiteAnc := rng.IntN(4) == 0
		audioURL := ""
		if rng.IntN(3) == 0 {
			audioURL = fmt.Sprintf("https://audio%d.cdn.test/a.m4a", rng.IntN(4))
		}

		s := SniffedStream{
			URL:               targetURL,
			AudioURL:          audioURL,
			pageOrigin:        pageOrigin,
			frameOrigin:       frameOrigin,
			unverifiedFrame:   unverified,
			opaqueAncestor:    opaqueAnc,
			crossSiteAncestor: crossSiteAnc,
		}
		p, f, isOpaque := s.CookieContext()
		wantOpaque := unverified || opaqueAnc || crossSiteAnc
		if isOpaque != wantOpaque {
			t.Fatalf("trial %d CookieContext opaque=%v, want %v", trial, isOpaque, wantOpaque)
		}
		if wantOpaque && (p != pageOrigin || f != "") {
			t.Fatalf("trial %d opaque CookieContext = (%q,%q), want (%q,\"\")", trial, p, f, pageOrigin)
		}
		if !wantOpaque && (p != pageOrigin || f != frameOrigin) {
			t.Fatalf("trial %d verified CookieContext = (%q,%q), want (%q,%q)", trial, p, f, pageOrigin, frameOrigin)
		}

		gotPO := s.PlaybackOrigin()
		if unverified || opaqueAnc || strings.Contains(targetURL, "127.0.0.1") {
			if gotPO != "" {
				t.Fatalf("trial %d PlaybackOrigin=%q, want empty (unverified=%v opaqueAnc=%v target=%q)",
					trial, gotPO, unverified, opaqueAnc, targetURL)
			}
		} else {
			tOrigin, _ := serializedOrigin(targetURL)
			aOrigin, _ := serializedOrigin(audioURL)
			wantCross := tOrigin != frameOrigin || (audioURL != "" && aOrigin != frameOrigin)
			if wantCross && gotPO != frameOrigin {
				t.Fatalf("trial %d cross-origin PlaybackOrigin=%q, want %q", trial, gotPO, frameOrigin)
			}
			if !wantCross && gotPO != "" {
				t.Fatalf("trial %d same-origin PlaybackOrigin=%q, want empty", trial, gotPO)
			}
		}
	}

	// 3. Randomized mediaRefererForTargets across all Referrer-Policy values.
	policies := []string{"", "no-referrer", "same-origin", "origin", "strict-origin", "strict-origin-when-cross-origin", "origin-when-cross-origin", "unsafe-url"}
	for trial := 0; trial < 250; trial++ {
		refScheme := schemes[rng.IntN(len(schemes))]
		tgtScheme := schemes[rng.IntN(len(schemes))]
		refHost := fmt.Sprintf("site%d.example.com", rng.IntN(3))
		tgtHost := fmt.Sprintf("site%d.example.com", rng.IntN(3))
		policy := policies[rng.IntN(len(policies))]
		secretQuery := fmt.Sprintf("token=sec%d", trial)
		secretFrag := fmt.Sprintf("frag%d", trial)
		rawRef := fmt.Sprintf("%s://user:pass@%s/watch/ep%d?%s#%s", refScheme, refHost, trial, secretQuery, secretFrag)
		rawTarget := fmt.Sprintf("%s://%s/stream/live.m3u8", tgtScheme, tgtHost)

		got := mediaRefererForTargets(rawRef, policy, rawTarget)
		// Userinfo, query secrets, and fragments must NEVER leak in Referer.
		for _, forbidden := range []string{"user:pass", secretQuery, secretFrag} {
			if strings.Contains(got, forbidden) {
				t.Fatalf("trial %d policy=%q leaked %q in referer %q", trial, policy, forbidden, got)
			}
		}
		cross := refScheme != tgtScheme || refHost != tgtHost
		downgrade := refScheme == "https" && tgtScheme == "http"
		switch policy {
		case "no-referrer":
			if got != "" {
				t.Fatalf("trial %d no-referrer produced %q", trial, got)
			}
		case "same-origin":
			if cross && got != "" {
				t.Fatalf("trial %d same-origin leaked cross-origin referer %q", trial, got)
			}
			if !cross && got != fmt.Sprintf("%s://%s/watch/ep%d", refScheme, refHost, trial) {
				t.Fatalf("trial %d same-origin got %q", trial, got)
			}
		case "origin":
			if got != fmt.Sprintf("%s://%s/", refScheme, refHost) {
				t.Fatalf("trial %d origin got %q", trial, got)
			}
		case "strict-origin":
			if downgrade && got != "" {
				t.Fatalf("trial %d strict-origin leaked on downgrade: %q", trial, got)
			}
			if !downgrade && got != fmt.Sprintf("%s://%s/", refScheme, refHost) {
				t.Fatalf("trial %d strict-origin got %q", trial, got)
			}
		case "origin-when-cross-origin", "unsafe-url":
			if cross && got != fmt.Sprintf("%s://%s/", refScheme, refHost) {
				t.Fatalf("trial %d %s cross got %q", trial, policy, got)
			}
			if !cross && got != fmt.Sprintf("%s://%s/watch/ep%d", refScheme, refHost, trial) {
				t.Fatalf("trial %d %s same got %q", trial, policy, got)
			}
		default: // "", "strict-origin-when-cross-origin"
			if downgrade && got != "" {
				t.Fatalf("trial %d %q leaked on downgrade: %q", trial, policy, got)
			}
			if !downgrade && cross && got != fmt.Sprintf("%s://%s/", refScheme, refHost) {
				t.Fatalf("trial %d %q cross got %q", trial, policy, got)
			}
			if !downgrade && !cross && got != fmt.Sprintf("%s://%s/watch/ep%d", refScheme, refHost, trial) {
				t.Fatalf("trial %d %q same got %q", trial, policy, got)
			}
		}
	}
}

// TestInvariant_SafeAudioURLPublicToPrivateBoundary (B2) runs a randomized full
// IPv4/IPv6-transition/IMDS/IDNA/tier-lattice SSRF matrix over SniffTargetAllowed
// and SafeAudioURL.
func TestInvariant_SafeAudioURLPublicToPrivateBoundary(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xB202, 0x554F))

	type tieredEndpoint struct {
		host string
		tier hostTier
	}
	publicHosts := []tieredEndpoint{
		{"cdn.example.com", tierPublic},
		{"media.example.org.", tierPublic},
		{"198.51.100.42", tierPublic},
		{"203.0.113.7", tierPublic},
		{"[2001:db8::42]", tierPublic},
		{"xn--bcher-kva.example", tierPublic},
	}
	privateHosts := []tieredEndpoint{
		{"10.0.0.1", tierPrivate},
		{"172.16.12.34", tierPrivate},
		{"192.168.1.99", tierPrivate},
		{"100.64.0.10", tierPrivate},
		{"nas.local", tierPrivate},
		{"[fc00::1]", tierPrivate},
		{"[fd12:3456::1]", tierPrivate},
		{"[::ffff:192.168.1.1]", tierPrivate},
		{"[64:ff9b::10.0.0.5]", tierPrivate},
		{"[2002:c0a8:0101::1]", tierPrivate},
	}
	linkLocalHosts := []tieredEndpoint{
		{"169.254.169.254", tierLinkLocal},
		{"100.100.100.200", tierLinkLocal},
		{"255.255.255.255", tierLinkLocal},
		{"224.0.0.251", tierLinkLocal},
		{"[fe80::1]", tierLinkLocal},
		{"[fe80::1%25en0]", tierLinkLocal},
		{"[fd00:ec2::254]", tierLinkLocal},
		{"[::ffff:169.254.169.254]", tierLinkLocal},
		{"[64:ff9b::169.254.169.254]", tierLinkLocal},
		{"metadata.google.internal", tierLinkLocal},
		{"metadata.goog", tierLinkLocal},
		{"instance-data.ec2.internal", tierLinkLocal},
	}
	loopbackHosts := []tieredEndpoint{
		{"127.0.0.1", tierLoopback},
		{"127.12.34.56", tierLoopback},
		{"0.0.0.0", tierLoopback},
		{"0.1.2.3", tierLoopback},
		{"[::1]", tierLoopback},
		{"[::]", tierLoopback},
		{"[::ffff:127.0.0.1]", tierLoopback},
		{"[64:ff9b::127.0.0.1]", tierLoopback},
		{"[2002:7f00:0001::1]", tierLoopback},
		{"[2001:0:7f00:1::1]", tierLoopback}, // Teredo server=127.0.0.1
		{"[fe80::5efe:127.0.0.1]", tierLoopback},
		{"localhost", tierLoopback},
		{"localhost.", tierLoopback},
		{"sub.localhost", tierLoopback},
		{"0x7f000001", tierLoopback},
		{"2130706433", tierLoopback},
		{"0177.0.0.1", tierLoopback},
	}

	// Clean non-ambiguous page hosts per tier so pageHostTierOf matches exact tier.
	pageByTier := map[hostTier][]string{
		tierPublic:    {"https://video.example.com/watch", "http://198.51.100.10/watch"},
		tierPrivate:   {"http://192.168.1.50:8080/tv", "http://10.0.0.2/tv", "http://nas.local/tv"},
		tierLinkLocal: {"http://169.254.10.20/local", "http://[fe80::1]/local"},
		tierLoopback:  {"http://127.0.0.1:8080/player", "http://localhost:3000/player", "http://[::1]:8080/player"},
	}
	allTargets := append(append(append(append([]tieredEndpoint{}, publicHosts...), privateHosts...), linkLocalHosts...), loopbackHosts...)
	allTiers := []hostTier{tierPublic, tierPrivate, tierLinkLocal, tierLoopback}

	for trial := 0; trial < 350; trial++ {
		pTier := allTiers[rng.IntN(len(allTiers))]
		fTier := allTiers[rng.IntN(len(allTiers))]
		pURL := pageByTier[pTier][rng.IntN(len(pageByTier[pTier]))]
		fURL := pageByTier[fTier][rng.IntN(len(pageByTier[fTier]))]
		tgt := allTargets[rng.IntN(len(allTargets))]
		scheme := "https"
		if rng.IntN(2) == 0 {
			scheme = "http"
		}
		targetURL := fmt.Sprintf("%s://%s/tracks/audio_%d.m4a", scheme, tgt.host, trial)

		wantPageAllowed := tgt.tier == tierPublic || tierRank(tgt.tier) <= tierRank(pTier)
		gotPageAllowed := SniffTargetAllowed(pURL, targetURL)
		if gotPageAllowed != wantPageAllowed {
			t.Fatalf("trial %d SniffTargetAllowed(%q [tier=%d], %q [tier=%d]) = %v, want %v",
				trial, pURL, pTier, targetURL, tgt.tier, gotPageAllowed, wantPageAllowed)
		}

		wantFrameAllowed := tgt.tier == tierPublic || tierRank(tgt.tier) <= tierRank(fTier)
		wantAudio := ""
		if wantPageAllowed && wantFrameAllowed {
			wantAudio = targetURL
		}
		gotAudio := SafeAudioURL(pURL, fURL, targetURL)
		if gotAudio != wantAudio {
			t.Fatalf("trial %d SafeAudioURL(%q, %q, %q) = %q, want %q", trial, pURL, fURL, targetURL, gotAudio, wantAudio)
		}
	}

	// Malformed, non-web, control-injected, backslash-differential, and oversized audio URLs are ALWAYS rejected.
	alwaysBlocked := []string{
		"http://127.0.0.1\\@cdn.example.com/a.m4a",
		"http://cdn.example.com/a.m4a\r\nX-Injected: 1",
		"http://cdn.example.com/a.m4a\u202e",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:audio/mpeg;base64,AAAA",
		"https://cdn.example.com/" + strings.Repeat("a", 8200),
	}
	for _, bad := range alwaysBlocked {
		if got := SafeAudioURL("http://127.0.0.1:8080/p", "http://127.0.0.1:8080/p", bad); got != "" {
			t.Fatalf("SafeAudioURL accepted malformed/forbidden target %q: got %q", bad, got)
		}
	}
}

// FuzzNormalizeAddressInput (B2) fuzzes NormalizeAddressInput to prove idempotence
// and guarantee non-web schemes (file:, javascript:, data:) never leak out.
func FuzzNormalizeAddressInput(f *testing.F) {
	seeds := []string{
		"example.com",
		"https://example.com/watch?v=1",
		"http://127.0.0.1:8080/live",
		"m.bilibili.com/video/BV1xx411c7mD",
		"  v.qq.com/x/cover/abc.html  ",
		"/etc/passwd",
		`C:\Windows\win.ini`,
		`\\fileserver\share\video.mp4`,
		"file:///etc/passwd",
		"javascript:alert(1)",
		"data:text/html,<h1>hi</h1>",
		"chrome://settings",
		"about:blank",
		"http://127.0.0.1\\@evil.example/x",
		"",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		out, err := NormalizeAddressInput(raw)
		if err != nil {
			return
		}
		low := strings.ToLower(out)
		for _, forbidden := range []string{"file:", "javascript:", "data:", "chrome:", "about:", "blob:"} {
			if strings.HasPrefix(low, forbidden) {
				t.Fatalf("NormalizeAddressInput(%q) leaked forbidden scheme %q", raw, out)
			}
		}
		if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
			t.Fatalf("NormalizeAddressInput(%q) returned non-http(s) URL %q", raw, out)
		}
		again, err2 := NormalizeAddressInput(out)
		if err2 != nil || again != out {
			t.Fatalf("NormalizeAddressInput not idempotent: f(%q)=%q, f(f)=(%q, %v)", raw, out, again, err2)
		}
	})
}

func TestInvariant_NormalizeAddressInputIdempotenceAndLocalPathNonLeakage(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xB203, 0xADD0))
	hosts := []string{"example.com", "m.bilibili.com", "v.qq.com", "127.0.0.1:8080", "live.douyin.com"}
	paths := []string{"", "/", "/watch?v=1", "/video/BV1xx411c7mD?p=2", "/x/cover/abc.html"}
	for trial := 0; trial < 200; trial++ {
		h := hosts[rng.IntN(len(hosts))]
		p := paths[rng.IntN(len(paths))]
		var in string
		switch rng.IntN(4) {
		case 0:
			in = h + p
		case 1:
			in = "https://" + h + p
		case 2:
			in = "http://" + h + p
		case 3:
			in = "  " + h + p + "  "
		}
		first, err := NormalizeAddressInput(in)
		if err != nil {
			t.Fatalf("trial %d NormalizeAddressInput(%q) error: %v", trial, in, err)
		}
		second, err := NormalizeAddressInput(first)
		if err != nil || second != first {
			t.Fatalf("trial %d NormalizeAddressInput not idempotent: f(%q)=%q, f(f)=(%q,%v)", trial, in, first, second, err)
		}
	}

	localOrBad := []string{
		"/etc/passwd", "/Users/time/secret.txt", `C:\Windows\win.ini`,
		`\\fileserver\share\video.mp4`, "file:///etc/passwd", "javascript:alert(1)",
		"data:text/html,<h1>hi</h1>", "chrome://settings", "about:blank", "", "   ",
	}
	for _, bad := range localOrBad {
		if out, err := NormalizeAddressInput(bad); err == nil {
			t.Fatalf("NormalizeAddressInput(%q) unexpectedly succeeded with %q", bad, out)
		}
	}
}

// TestInvariant_StreamCollectorStateMachine (B3) runs a randomized 200-step
// stateful command-sequence oracle over StreamCollector across 1..6 frames,
// epochs 1..5, priorities {StreamAd, StreamBackup, StreamPrimary}, multi-iframe
// shared streams, untrusted audio rejection, and incremental/full-sync retirements.
func TestInvariant_StreamCollectorStateMachine(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xB303, 0xC011))
	kinds := []StreamKind{StreamAd, StreamBackup, StreamPrimary}
	formats := map[StreamKind]string{StreamAd: "mp4", StreamBackup: "ts", StreamPrimary: "hls"}

	checkCollectorInvariants := func(t *testing.T, c *StreamCollector, trial, step int) {
		t.Helper()
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.streams) > MaxStreamsPerTab {
			t.Fatalf("trial %d step %d exceeded MaxStreamsPerTab: %d", trial, step, len(c.streams))
		}
		if len(c.streams) != len(c.keys) || len(c.streams) != len(c.owners) || len(c.streams) != len(c.index) {
			t.Fatalf("trial %d step %d parallel slice/index desync: streams=%d keys=%d owners=%d index=%d",
				trial, step, len(c.streams), len(c.keys), len(c.owners), len(c.index))
		}
		for i, k := range c.keys {
			if idx, ok := c.index[k]; !ok || idx != i {
				t.Fatalf("trial %d step %d index mismatch for key %q: got (%d,%v) want %d", trial, step, k, idx, ok, i)
			}
			if len(c.owners[i]) == 0 {
				t.Fatalf("trial %d step %d stream %q has 0 owners", trial, step, k)
			}
		}
	}

	for trial := 0; trial < 10; trial++ {
		c := NewStreamCollector()
		numFrames := 1 + rng.IntN(6) // 1..6 frames
		frameReg := make([]uint64, numFrames)
		frameEpoch := make([]uint64, numFrames)
		for f := 0; f < numFrames; f++ {
			frameReg[f] = uint64(1 + rng.IntN(3))
			frameEpoch[f] = 1
		}

		for step := 0; step < 200; step++ {
			op := rng.IntN(10)
			switch {
			case op < 6: // Add stream (single or shared across frames, mixed priorities, sometimes with untrusted audio)
				fIdx := rng.IntN(numFrames)
				urlBucket := rng.IntN(MaxStreamsPerTab + 20)
				kind := kinds[rng.IntN(len(kinds))]
				epoch := uint64(1 + rng.IntN(5))
				frameID := fmt.Sprintf("frame-%d", fIdx)
				top := rng.IntN(5) == 0
				reg := frameReg[fIdx]
				if top {
					frameID, reg = "", 0
				}
				rawAudio := ""
				if rng.IntN(4) == 0 {
					// Untrusted private audio on a public page must be stripped by SafeAudioURL.
					candAudio := "http://127.0.0.1:8080/internal_audio.m4a"
					if rng.IntN(2) == 0 {
						candAudio = fmt.Sprintf("https://cdn.example.test/audio_%d.m4a", urlBucket)
					}
					rawAudio = SafeAudioURL("https://public.example.test/watch", "https://public.example.test/watch", candAudio)
					if strings.Contains(candAudio, "127.0.0.1") && rawAudio != "" {
						t.Fatalf("trial %d step %d untrusted loopback audio survived SafeAudioURL: %q", trial, step, rawAudio)
					}
				}
				urlStr := fmt.Sprintf("https://cdn.example.test/stream_%03d.%s", urlBucket, formats[kind])
				c.Add(SniffedStream{
					URL:        urlStr,
					AudioURL:   rawAudio,
					Format:     formats[kind],
					Kind:       kind,
					frame:      frameID,
					frameEpoch: epoch,
					frameReg:   reg,
					topFrame:   top,
				})
				// Verify no untrusted loopback audio ever entered the collector.
				for _, s := range c.List() {
					if strings.Contains(s.AudioURL, "127.0.0.1") {
						t.Fatalf("trial %d step %d untrusted audio persisted in collector: %+v", trial, step, s)
					}
				}
			case op < 8: // Incremental RetireFrameEpochs on 1..2 frames
				epochs := make(map[string]uint64)
				fIdx := rng.IntN(numFrames)
				if frameEpoch[fIdx] < 5 {
					frameEpoch[fIdx]++
				}
				fID := fmt.Sprintf("frame-%d", fIdx)
				reg := frameReg[fIdx]
				epochs[frameEpochKey(fID, reg)] = frameEpoch[fIdx]
				c.RetireFrameEpochs(epochs)
				// Verify NO surviving owner for (fID, reg) has epoch < frameEpoch[fIdx].
				c.mu.Lock()
				for _, owners := range c.owners {
					for _, o := range owners {
						if o.frame == fID && o.frameReg == reg && o.frameEpoch < frameEpoch[fIdx] {
							c.mu.Unlock()
							t.Fatalf("trial %d step %d stale owner survived retirement: %+v < epoch %d", trial, step, o, frameEpoch[fIdx])
						}
					}
				}
				c.mu.Unlock()
			case op == 8: // Full-sync RetireFrameEpochs dropping a random registration while preserving live ones
				epochs := map[string]uint64{frameRetireSyncKey: 1}
				droppedIdx := rng.IntN(numFrames)
				droppedID := fmt.Sprintf("frame-%d", droppedIdx)
				droppedReg := frameReg[droppedIdx]
				for f := 0; f < numFrames; f++ {
					if f == droppedIdx {
						continue
					}
					epochs[frameEpochKey(fmt.Sprintf("frame-%d", f), frameReg[f])] = frameEpoch[f]
				}
				c.RetireFrameEpochs(epochs)
				c.mu.Lock()
				for _, owners := range c.owners {
					for _, o := range owners {
						if o.frame == droppedID && o.frameReg == droppedReg {
							c.mu.Unlock()
							t.Fatalf("trial %d step %d full-sync failed to retire omitted (%s, reg=%d)", trial, step, droppedID, droppedReg)
						}
					}
				}
				c.mu.Unlock()
				// Re-register dropped frame under a new registration token.
				frameReg[droppedIdx]++
				frameEpoch[droppedIdx] = 1
			case op == 9: // Explicit multi-iframe shared stream retirement promotion check
				sharedURL := fmt.Sprintf("https://cdn.example.test/shared_%d_%d.m3u8", trial, step)
				c.Add(SniffedStream{
					URL: sharedURL, Format: "hls", Kind: StreamPrimary,
					frame: "shared-A", frameReg: 901, frameEpoch: 1,
				})
				c.Add(SniffedStream{
					URL: sharedURL, Format: "hls", Kind: StreamPrimary,
					frame: "shared-B", frameReg: 902, frameEpoch: 1,
				})
				// Retiring shared-A must keep sharedURL alive via shared-B.
				c.RetireFrameEpochs(map[string]uint64{frameEpochKey("shared-A", 901): 2})
				if c.Count() < MaxStreamsPerTab {
					found := false
					for _, s := range c.List() {
						if s.URL == sharedURL {
							found = true
							if s.frame == "shared-A" {
								t.Fatalf("trial %d step %d retired owner shared-A remained active owner", trial, step)
							}
						}
					}
					if !found {
						t.Fatalf("trial %d step %d multi-iframe shared stream lost when only one owner retired", trial, step)
					}
				}
				// Retiring shared-B removes sharedURL completely.
				c.RetireFrameEpochs(map[string]uint64{frameEpochKey("shared-B", 902): 2})
				for _, s := range c.List() {
					if s.URL == sharedURL {
						t.Fatalf("trial %d step %d shared stream survived retirement of all owners", trial, step)
					}
				}
			}
			checkCollectorInvariants(t, c, trial, step)
		}

		// Capacity & priority eviction invariant when full of StreamAd.
		c.Clear()
		for i := 0; i < MaxStreamsPerTab+10; i++ {
			c.Add(SniffedStream{URL: fmt.Sprintf("https://ads.example.test/ad_%03d.mp4", i), Format: "mp4", Kind: StreamAd})
		}
		if c.Count() != MaxStreamsPerTab {
			t.Fatalf("trial %d full collector count = %d, want %d", trial, c.Count(), MaxStreamsPerTab)
		}
		primaryURL := "https://cdn.example.test/live/evict_winner.m3u8"
		if !c.Add(SniffedStream{URL: primaryURL, Format: "hls", Kind: StreamPrimary}) {
			t.Fatalf("trial %d StreamPrimary failed to evict StreamAd when full", trial)
		}
		checkCollectorInvariants(t, c, trial, 999)
	}
}

// TestInvariant_UAConfigValidationAndJSONRoundTrip (B4) runs randomized PBT over
// ValidateCustomUA, ResolveUA, and ParseUAConfigJSON.
func TestInvariant_UAConfigValidationAndJSONRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xB404, 0x0A01))
	const safeChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789/._-;() "
	badRunes := []rune{'\x00', '\r', '\n', '\x1b', '\x7f', '\u2028', '\u2029'}

	randSafeUA := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = safeChars[rng.IntN(len(safeChars))]
		}
		// Ensure non-space ends so TrimSpace doesn't shrink length unexpectedly.
		if n > 0 {
			b[0] = 'M'
			b[n-1] = 'Z'
		}
		return string(b)
	}

	presets := UAPresets()
	for trial := 0; trial < 300; trial++ {
		// 1. Valid custom UAs up to exact MaxCustomUALen pass, preserve RANDOM(...), and round-trip JSON.
		n := 1 + rng.IntN(MaxCustomUALen)
		if trial == 0 {
			n = MaxCustomUALen
		}
		ua := randSafeUA(n)
		if trial%10 == 0 {
			ua = "RANDOM(" + randSafeUA(min(40, MaxCustomUALen-8)) + ")"
		}
		got, err := ValidateCustomUA("  " + ua + "  ")
		if err != nil || got != ua {
			t.Fatalf("trial %d ValidateCustomUA(%q) = (%q, %v)", trial, ua, got, err)
		}
		resolved, preset := ResolveUA(UAPresetCustom, ua)
		if resolved != ua || preset != UAPresetCustom {
			t.Fatalf("trial %d ResolveUA(custom, %q) = (%q, %q)", trial, ua, resolved, preset)
		}
		cfg := UAConfig{Preset: UAPresetCustom, Custom: ua}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatalf("trial %d json.Marshal: %v", trial, err)
		}
		if parsed := ParseUAConfigJSON(string(raw)); parsed != cfg {
			t.Fatalf("trial %d ParseUAConfigJSON round-trip = %+v, want %+v", trial, parsed, cfg)
		}

		// 2. Dirty/oversized custom UAs MUST be rejected and fall back to UAPresetDefault.
		var dirty string
		switch rng.IntN(3) {
		case 0:
			dirty = randSafeUA(MaxCustomUALen + 1 + rng.IntN(64))
		case 1:
			r := badRunes[rng.IntN(len(badRunes))]
			dirty = "Mozilla/5.0" + string(r) + "Bad"
		case 2:
			dirty = strings.Repeat(" ", 1+rng.IntN(8))
		}
		if _, err := ValidateCustomUA(dirty); err == nil {
			t.Fatalf("trial %d ValidateCustomUA accepted dirty UA %q", trial, dirty)
		}
		if rUA, rPreset := ResolveUA(UAPresetCustom, dirty); rUA != "" || rPreset != UAPresetDefault {
			t.Fatalf("trial %d ResolveUA(custom, dirty) = (%q, %q), want fallback", trial, rUA, rPreset)
		}

		// 3. Random preset JSON round-trip.
		spec := presets[rng.IntN(len(presets))]
		pCfg := UAConfig{Preset: spec.ID}
		if spec.ID == UAPresetCustom {
			pCfg.Custom = "KanKanCustom/2.0"
		}
		pRaw, _ := json.Marshal(pCfg)
		if gotCfg := ParseUAConfigJSON(string(pRaw)); gotCfg != pCfg {
			t.Fatalf("trial %d preset round-trip = %+v, want %+v", trial, gotCfg, pCfg)
		}
	}
}

// FuzzClassifyStreamURL (B4) fuzzes ClassifyStreamURL for crash freedom,
// non-web/backslash rejection, HTML MIME rejection, ad classification safety,
// and exact equivalence with classifyParsedStreamURL.
func FuzzClassifyStreamURL(f *testing.F) {
	f.Add("https://cdn.example.com/live/main.m3u8", "application/vnd.apple.mpegurl")
	f.Add("https://ads.example.com/preroll/spot.mp4", "video/mp4")
	f.Add("https://cdn.example.com/watch?format=hls", "application/octet-stream")
	f.Add("https://cdn.example.com/page.html", "text/html")
	f.Add("rtmp://live.example.com/app/stream", "")
	f.Add("http://127.0.0.1\\@evil.example/live.m3u8", "video/mp4")
	f.Add("javascript:alert(1)", "video/mp4")
	f.Add("file:///tmp/movie.mp4", "video/mp4")

	f.Fuzz(func(t *testing.T, rawURL, mimeType string) {
		format, kind, ok := ClassifyStreamURL(rawURL, mimeType)
		trimmed := strings.TrimSpace(stripControlBytes(rawURL))
		if trimmed == "" || strings.ContainsRune(trimmed, '\\') {
			if ok {
				t.Fatalf("ClassifyStreamURL accepted empty/backslash URL %q: (%q,%q,%v)", rawURL, format, kind, ok)
			}
			return
		}
		u, err := url.Parse(trimmed)
		if err != nil {
			if ok {
				t.Fatalf("ClassifyStreamURL accepted unparseable URL %q", rawURL)
			}
			return
		}
		pf, pk, pok := classifyParsedStreamURL(u, mimeType)
		if pf != format || pk != kind || pok != ok {
			t.Fatalf("ClassifyStreamURL vs classifyParsedStreamURL diverged on (%q, %q): (%q,%q,%v) vs (%q,%q,%v)",
				rawURL, mimeType, format, kind, ok, pf, pk, pok)
		}
		scheme := strings.ToLower(u.Scheme)
		switch scheme {
		case "http", "https", "rtmp", "rtmps", "rtsp", "rtsps":
		default:
			if ok {
				t.Fatalf("ClassifyStreamURL accepted non-stream scheme %q", rawURL)
			}
		}
		baseMime, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(mimeType)), ";")
		if (scheme == "http" || scheme == "https") && (strings.TrimSpace(baseMime) == "text/html" || strings.TrimSpace(baseMime) == "application/xhtml+xml") && ok {
			t.Fatalf("ClassifyStreamURL accepted HTML MIME %q on %q", mimeType, rawURL)
		}
		if ok && format == "" {
			t.Fatalf("ClassifyStreamURL returned ok=true with empty format on %q", rawURL)
		}
	})
}

// TestProp_FastURLAndHostCanonicalizationEquivalence verifies the Track 1
// zero-alloc fast paths (parseSimpleHTTPURL and fastCanonicalASCIIHost) match
// url.Parse and idna.Lookup.ToASCII identically across randomized inputs.
func TestProp_FastURLAndHostCanonicalizationEquivalence(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xF001, 0xFA57))
	samples := []string{
		"https://upos-sz-mirrorcos.bilivideo.com/upgcxcode/12/34/stream.m3u8?e=1700000000&uipk=5",
		"http://example.com:8080/a/b/c.mp4",
		"https://example.com",
		"https://example.com?a=1",
		"https://example.com?",
		"https://example.com/a/../b.m3u8",
		"https://example.com/a/./b.m3u8",
		"https://example.com/a%20b.m3u8",
		"https://user:pass@example.com/a.m3u8",
		"https://[::1]:8080/a.m3u8",
		"HTTPS://Example.COM/a.m3u8",
		"https://example.com/a.m3u8#frag",
		"https://example.com/a.m3u8 ",
		" https://example.com/a.m3u8",
		"https://example.com/a\r\nb.m3u8",
		"https://example.com\\a.m3u8",
	}
	for _, s := range samples {
		var got url.URL
		if parseSimpleHTTPURL(s, &got) {
			want, err := url.Parse(s)
			if err != nil {
				t.Fatalf("parseSimpleHTTPURL accepted invalid URL %q: %v", s, err)
			}
			if got != *want {
				t.Fatalf("parseSimpleHTTPURL(%q) = %+v, want %+v", s, got, *want)
			}
			if !canSkipResolveReference(s, &got) {
				t.Fatalf("parseSimpleHTTPURL(%q) violated canSkipResolveReference", s)
			}
		}
	}

	const hostChars = "abcdefghijklmnopqrstuvwxyz0123456789-."
	for trial := 0; trial < 500; trial++ {
		n := 1 + rng.IntN(40)
		b := make([]byte, n)
		for i := range b {
			b[i] = hostChars[rng.IntN(len(hostChars))]
		}
		h := string(b)
		for _, preserveDot := range []bool{false, true} {
			fast, ok := fastCanonicalASCIIHost(h, preserveDot)
			if !ok {
				continue
			}
			ascii, err := idna.Lookup.ToASCII(h)
			trailing := strings.HasSuffix(ascii, ".")
			trimmed := strings.TrimSuffix(ascii, ".")
			if err != nil || trimmed == "" || len(trimmed) > 253 {
				t.Fatalf("fastCanonicalASCIIHost(%q) accepted invalid IDNA host (err=%v)", h, err)
			}
			want := trimmed
			if preserveDot && trailing {
				want = trimmed + "."
			}
			if fast != want {
				t.Fatalf("fastCanonicalASCIIHost(%q, %v) = %q, want %q", h, preserveDot, fast, want)
			}
		}
	}
}
