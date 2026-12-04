package browser

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

func TestPropCookieSchemefulSite(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xc00c1e51, 0x5c4e3e))

	regDomains := []string{
		"site-a.example", "site-b.example", "media.com", "tv.org",
		"stream.co.uk", "other.co.uk", "alpha.github.io", "beta.github.io",
		"news.com.cn", "video.net",
	}
	subLabels := []string{"www", "watch", "embed", "cdn", "a.b", "edge-1", "player.v2"}
	schemes := []string{"http", "https"}

	// 1. Valid http/https origins: port invariance, subdomain equivalence, cross-scheme distinctness.
	for range 300 {
		dom := regDomains[rng.IntN(len(regDomains))]
		sub1 := subLabels[rng.IntN(len(subLabels))]
		sub2 := subLabels[rng.IntN(len(subLabels))]
		scheme := schemes[rng.IntN(2)]
		port1 := 1000 + rng.IntN(50000)
		port2 := 1000 + rng.IntN(50000)

		u1 := fmt.Sprintf(" %s://%s.%s:%d/path?q=1 ", strings.ToUpper(scheme), strings.ToUpper(sub1), dom, port1)
		u2 := fmt.Sprintf("%s://%s.%s:%d", scheme, sub2, dom, port2)
		uNoPort := fmt.Sprintf("%s://%s", scheme, dom)

		s1, site1, ok1 := cookieSchemefulSite(u1)
		s2, site2, ok2 := cookieSchemefulSite(u2)
		s3, site3, ok3 := cookieSchemefulSite(uNoPort)
		if !ok1 || !ok2 || !ok3 {
			t.Fatalf("cookieSchemefulSite rejected valid origin: (%q,%v) (%q,%v) (%q,%v)", u1, ok1, u2, ok2, uNoPort, ok3)
		}
		if s1 != scheme || s2 != scheme || s3 != scheme {
			t.Fatalf("scheme mismatch: got %q/%q/%q want %q", s1, s2, s3, scheme)
		}
		if site1 != dom || site2 != dom || site3 != dom {
			t.Fatalf("site mismatch: got %q/%q/%q want %q", site1, site2, site3, dom)
		}

		// Cross-scheme http vs https is ALWAYS cross-site even for identical host and port.
		otherScheme := "https"
		if scheme == "https" {
			otherScheme = "http"
		}
		otherOrigin := fmt.Sprintf("%s://%s.%s:%d", otherScheme, sub1, dom, port1)
		so, siteO, okO := cookieSchemefulSite(otherOrigin)
		if !okO {
			t.Fatalf("cookieSchemefulSite rejected %q", otherOrigin)
		}
		if so == s1 {
			t.Fatalf("cross-scheme %q and %q unexpectedly shared scheme %q", u1, otherOrigin, so)
		}
		if siteO != site1 {
			t.Fatalf("same host under different scheme should share site: %q vs %q", siteO, site1)
		}
	}

	// 2. IPv4 and IPv6 literals are valid sites and strictly cross-scheme between http and https.
	ips := []string{"127.0.0.1", "192.0.2.10", "10.20.30.40", "[::1]", "[2001:db8::1]"}
	for _, ip := range ips {
		sHTTP, siteHTTP, okHTTP := cookieSchemefulSite("http://" + ip + ":8080")
		sHTTPS, siteHTTPS, okHTTPS := cookieSchemefulSite("https://" + ip + ":8443")
		if !okHTTP || !okHTTPS {
			t.Fatalf("cookieSchemefulSite rejected IP literal %q", ip)
		}
		if sHTTP == sHTTPS || siteHTTP != siteHTTPS {
			t.Fatalf("IP %q: http=(%q,%q) https=(%q,%q)", ip, sHTTP, siteHTTP, sHTTPS, siteHTTPS)
		}
	}

	// 3. Opaque / non-HTTP(S) / malformed origins MUST return ok == false.
	invalidOrigins := []string{
		"", "   ", "null", "about:blank", "about:srcdoc",
		"data:text/html,<h1>hi</h1>", "blob:https://site-a.example/1234",
		"file:///tmp/index.html", "javascript:alert(1)", "ws://site-a.example",
		"wss://site-a.example", "ftp://site-a.example", "http://", "https://:443",
		"://missing-scheme.example",
	}
	for _, raw := range invalidOrigins {
		if sc, st, ok := cookieSchemefulSite(raw); ok {
			t.Fatalf("cookieSchemefulSite(%q) = (%q, %q, true), want false", raw, sc, st)
		}
	}
}

func TestPropSniffedStreamCookieContext(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x6265b15, 0xa1ce570))

	sites := []string{"site-a.example", "site-b.example", "embed-c.example", "cdn-d.co.uk", "app-e.co.uk"}
	subs := []string{"www", "watch", "player", "frame", "sub1", "sub2", "edge"}
	opaqueTokens := []string{"", "   ", "null", "about:blank", "data:text/html,hi", "blob:https://site-a.example/uuid", "file:///etc/hosts"}

	buildPayload := func(streamURL, frameOrigin string, ancestors []string) string {
		item := map[string]any{
			"url":            streamURL,
			"frame":          "f-sub",
			"frameOrigin":    frameOrigin,
			"frameAncestors": ancestors,
		}
		raw, err := json.Marshal([]any{item})
		if err != nil {
			t.Fatalf("marshal sniff payload: %v", err)
		}
		return string(raw)
	}

	for trial := range 300 {
		topScheme := "https"
		otherScheme := "http"
		if rng.IntN(2) == 0 {
			topScheme, otherScheme = "http", "https"
		}
		topSiteIdx := rng.IntN(len(sites))
		topSite := sites[topSiteIdx]
		crossSite := sites[(topSiteIdx+1+rng.IntN(len(sites)-1))%len(sites)]

		topOrigin := fmt.Sprintf("%s://%s.%s", topScheme, subs[rng.IntN(len(subs))], topSite)
		pageURL := topOrigin + "/watch/live"
		frameOrigin := fmt.Sprintf("%s://%s.%s", topScheme, subs[rng.IntN(len(subs))], topSite)
		streamURL := fmt.Sprintf("%s://media.%s/live/%d.m3u8", topScheme, topSite, trial)

		chainLen := 1 + rng.IntN(8)
		sameSiteChain := make([]string, chainLen)
		for i := range chainLen {
			sub := subs[rng.IntN(len(subs))]
			if rng.IntN(3) == 0 {
				sameSiteChain[i] = fmt.Sprintf("%s://%s.%s:%d", topScheme, sub, topSite, 8000+rng.IntN(1000))
			} else {
				sameSiteChain[i] = fmt.Sprintf("%s://%s.%s", topScheme, sub, topSite)
			}
		}

		// Property A: Same-site schemeful ancestor chain preserves first-party context (opaque == false).
		rawSame := buildPayload(streamURL, frameOrigin, sameSiteChain)
		streams := ParseSniffedJSON(rawSame, pageURL, "Test", "UA")
		if len(streams) != 1 {
			t.Fatalf("trial %d same-site: parsed %d streams, want 1", trial, len(streams))
		}
		if streams[0].opaqueAncestor {
			t.Fatalf("trial %d same-site chain %v unexpectedly set opaqueAncestor=true", trial, sameSiteChain)
		}
		gotPage, gotFrame, gotOpaque := streams[0].CookieContext()
		if gotOpaque || gotPage != topOrigin || gotFrame != frameOrigin {
			t.Fatalf("trial %d same-site CookieContext = (%q, %q, %v), want (%q, %q, false)",
				trial, gotPage, gotFrame, gotOpaque, topOrigin, frameOrigin)
		}

		// Property B: Inserting ANY empty/opaque ancestor at any index forces opaqueAncestor == true.
		badPos := rng.IntN(chainLen)
		opaqueChain := append([]string(nil), sameSiteChain...)
		opaqueChain[badPos] = opaqueTokens[rng.IntN(len(opaqueTokens))]
		streamsOpaque := ParseSniffedJSON(buildPayload(streamURL, frameOrigin, opaqueChain), pageURL, "Test", "UA")
		if len(streamsOpaque) != 1 {
			t.Fatalf("trial %d opaque-anc: parsed %d streams, want 1", trial, len(streamsOpaque))
		}
		if !streamsOpaque[0].opaqueAncestor {
			t.Fatalf("trial %d opaque ancestor %q at idx %d did not set opaqueAncestor=true", trial, opaqueChain[badPos], badPos)
		}
		if _, f, op := streamsOpaque[0].CookieContext(); !op || f != "" {
			t.Fatalf("trial %d opaque ancestor CookieContext = (frame=%q, opaque=%v), want (\"\", true)", trial, f, op)
		}

		// Property C: Inserting ANY cross-site ancestor (A -> ... -> B -> ... -> A) forces opaqueAncestor == true.
		crossChain := append([]string(nil), sameSiteChain...)
		crossChain[badPos] = fmt.Sprintf("%s://%s.%s", topScheme, subs[rng.IntN(len(subs))], crossSite)
		streamsCross := ParseSniffedJSON(buildPayload(streamURL, frameOrigin, crossChain), pageURL, "Test", "UA")
		if len(streamsCross) != 1 {
			t.Fatalf("trial %d cross-site-anc: parsed %d streams, want 1", trial, len(streamsCross))
		}
		if !streamsCross[0].opaqueAncestor {
			t.Fatalf("trial %d cross-site ancestor %q (top=%q) did not set opaqueAncestor=true", trial, crossChain[badPos], topOrigin)
		}
		if _, f, op := streamsCross[0].CookieContext(); !op || f != "" {
			t.Fatalf("trial %d cross-site ancestor CookieContext = (frame=%q, opaque=%v), want (\"\", true)", trial, f, op)
		}

		// Property D: Flipping scheme (http <-> https) on ANY single ancestor is ALWAYS cross-site -> opaqueAncestor == true.
		schemeChain := append([]string(nil), sameSiteChain...)
		schemeChain[badPos] = fmt.Sprintf("%s://%s.%s", otherScheme, subs[rng.IntN(len(subs))], topSite)
		streamsScheme := ParseSniffedJSON(buildPayload(streamURL, frameOrigin, schemeChain), pageURL, "Test", "UA")
		if len(streamsScheme) != 1 {
			t.Fatalf("trial %d cross-scheme-anc: parsed %d streams, want 1", trial, len(streamsScheme))
		}
		if !streamsScheme[0].opaqueAncestor {
			t.Fatalf("trial %d cross-scheme ancestor %q (top=%q) did not set opaqueAncestor=true", trial, schemeChain[badPos], topOrigin)
		}
		if _, f, op := streamsScheme[0].CookieContext(); !op || f != "" {
			t.Fatalf("trial %d cross-scheme ancestor CookieContext = (frame=%q, opaque=%v), want (\"\", true)", trial, f, op)
		}

		// Property E: Unverified subframe (empty or opaque frameOrigin) ALWAYS reports opaque=true.
		rawUnverified := buildPayload(streamURL, opaqueTokens[rng.IntN(len(opaqueTokens))], sameSiteChain)
		streamsUnv := ParseSniffedJSON(rawUnverified, pageURL, "Test", "UA")
		if len(streamsUnv) != 1 {
			t.Fatalf("trial %d unverified-frame: parsed %d streams, want 1", trial, len(streamsUnv))
		}
		if _, f, op := streamsUnv[0].CookieContext(); !op || f != "" {
			t.Fatalf("trial %d unverified subframe CookieContext = (frame=%q, opaque=%v), want (\"\", true)", trial, f, op)
		}
	}

	// Property F: Ancestor chain deeper than 32 entries is conservatively treated as opaque.
	deepChain := make([]string, 33)
	for i := range deepChain {
		deepChain[i] = "https://sub.site-a.example"
	}
	deepStreams := ParseSniffedJSON(
		buildPayload("https://media.site-a.example/live.m3u8", "https://watch.site-a.example", deepChain),
		"https://watch.site-a.example/player",
		"Test", "UA",
	)
	if len(deepStreams) != 1 || !deepStreams[0].opaqueAncestor {
		t.Fatalf("deep (>32) ancestor chain did not fail closed to opaqueAncestor=true")
	}
	if _, f, op := deepStreams[0].CookieContext(); !op || f != "" {
		t.Fatalf("deep (>32) ancestor CookieContext = (frame=%q, opaque=%v), want (\"\", true)", f, op)
	}
}
