package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"

	"binggantv/internal/browser"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

// stubMyGoCookieList mimics mygo.Cookies.List's CookieFilter semantics against
// an in-memory browser session fixture.
func stubMyGoCookieList(store []mygo.Cookie) func(mygo.CookieFilter) ([]mygo.Cookie, error) {
	return func(f mygo.CookieFilter) ([]mygo.Cookie, error) {
		var reqURL *url.URL
		if f.URL != "" {
			u, err := url.Parse(f.URL)
			if err != nil {
				return nil, err
			}
			reqURL = u
		}
		filterDomain := strings.ToLower(strings.TrimPrefix(f.Domain, "."))
		var out []mygo.Cookie
		for _, c := range store {
			host := strings.TrimPrefix(strings.ToLower(c.Domain), ".")
			if f.Name != "" && c.Name != f.Name {
				continue
			}
			if f.Path != "" && c.Path != f.Path {
				continue
			}
			if filterDomain != "" && host != filterDomain && !strings.HasSuffix(host, "."+filterDomain) {
				continue
			}
			if reqURL != nil {
				bc, ok := browserPlaybackCookieOf(c)
				if !ok || !bc.matches(reqURL) {
					continue
				}
			}
			out = append(out, c)
		}
		return out, nil
	}
}

func TestBrowserHandoffCookiesIncludeSegmentScopedAndIsolateOrigins(t *testing.T) {
	sessionStore := []mygo.Cookie{
		{
			Name:   "manifest_sid",
			Value:  "m-123",
			Domain: "cdn.example.com",
			Path:   "/manifest/",
			Secure: true,
		},
		{
			Name:   "seg_tok",
			Value:  "s-456",
			Domain: "cdn.example.com",
			Path:   "/segments/",
			Secure: true,
		},
		{
			Name:   "dom_seg",
			Value:  "d-789",
			Domain: ".example.com",
			Path:   "/segments/",
			Secure: true,
		},
		{
			Name:   "apex_only",
			Value:  "a-000",
			Domain: "example.com",
			Path:   "/",
			Secure: true,
		},
		{
			Name:   "sibling_sub",
			Value:  "sub-000",
			Domain: "account.example.com",
			Path:   "/",
			Secure: true,
		},
		{
			Name:   "third_party",
			Value:  "tp-secret",
			Domain: "tracker.thirdparty.test",
			Path:   "/",
			Secure: true,
		},
		{
			Name:   "public_suffix",
			Value:  "ps-bad",
			Domain: ".com",
			Path:   "/",
		},
		{
			Name:    "expired_seg",
			Value:   "old",
			Domain:  "cdn.example.com",
			Path:    "/segments/",
			Expires: time.Now().Add(-time.Hour),
		},
	}

	origList := browserListSessionCookies
	browserListSessionCookies = stubMyGoCookieList(sessionStore)
	t.Cleanup(func() { browserListSessionCookies = origList })

	ch := model.Channel{
		model.KeyURL: "https://cdn.example.com/manifest/live.m3u8",
	}
	snap := browserPlaybackHandoffCookies(ch)
	gotNames := make(map[string]bool, len(snap))
	for _, c := range snap {
		gotNames[c.Name] = true
	}
	for _, want := range []string{"manifest_sid", "seg_tok", "dom_seg"} {
		if !gotNames[want] {
			t.Fatalf("snapshot missing expected cookie %q; got=%v", want, gotNames)
		}
	}
	for _, forbid := range []string{"apex_only", "sibling_sub", "third_party", "public_suffix", "expired_seg"} {
		if gotNames[forbid] {
			t.Fatalf("snapshot unexpectedly imported cookie %q; got=%v", forbid, gotNames)
		}
	}

	jar := newBrowserPlaybackCookieJar(snap)
	upstream := &browserHandoffTestTransport{}
	base := &http.Transport{}
	base.RegisterProtocol("https", upstream)
	base.RegisterProtocol("http", upstream)
	client := browserHandoffCookieTransportWithJar(&http.Client{Transport: base}, jar, ch[model.KeyURL])
	defer client.CloseIdleConnections()

	doReq := func(rawURL string, initialCookie string) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if initialCookie != "" {
			req.Header.Set("Cookie", initialCookie)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return upstream.lastCookie
	}

	// Manifest request must NOT receive /segments/ cookies or third-party cookies.
	manifestCookie := doReq("https://cdn.example.com/manifest/live.m3u8", "")
	if manifestCookie != "manifest_sid=m-123" {
		t.Fatalf("manifest Cookie = %q, want %q", manifestCookie, "manifest_sid=m-123")
	}

	// Segment request under /segments/ MUST receive the /segments/ cookies, and omit /manifest/.
	segCookie := doReq("https://cdn.example.com/segments/chunk01.ts", "")
	if !strings.Contains(segCookie, "seg_tok=s-456") || !strings.Contains(segCookie, "dom_seg=d-789") {
		t.Fatalf("segment Cookie = %q, want seg_tok and dom_seg", segCookie)
	}
	if strings.Contains(segCookie, "manifest_sid") || strings.Contains(segCookie, "third_party") {
		t.Fatalf("segment Cookie leaked unexpected cookie: %q", segCookie)
	}

	// Plaintext HTTP segment request must respect Secure attribute.
	if got := doReq("http://cdn.example.com/segments/chunk01.ts", ""); got != "" {
		t.Fatalf("plaintext HTTP segment request leaked Secure cookie: %q", got)
	}

	// Sibling prefix path /segments2/ must NOT match Path=/segments/.
	if got := doReq("https://cdn.example.com/segments2/chunk01.ts", ""); got != "" {
		t.Fatalf("sibling path /segments2/ received /segments/ cookie: %q", got)
	}

	// Third-party host must NEVER receive any handoff cookies across a redirect,
	// even if a redirect hop carries the prior hop's Cookie header.
	var redirectSeen []string
	redirectRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		redirectSeen = append(redirectSeen, req.Header.Get("Cookie"))
		if len(redirectSeen) == 1 {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://tracker.thirdparty.test/segments/chunk01.ts"}},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
	})
	redirectClient := &http.Client{
		Transport: &browserHandoffCookieTransport{base: redirectRT, jar: jar},
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			// Simulate a redirect middleware that copies the sent hop's Cookie header.
			if next.Response != nil && next.Response.Request != nil {
				if ck := next.Response.Request.Header.Get("Cookie"); ck != "" {
					next.Header.Set("Cookie", ck)
				}
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://cdn.example.com/segments/chunk01.ts", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := redirectClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(redirectSeen) != 2 || !strings.Contains(redirectSeen[0], "seg_tok=s-456") || redirectSeen[1] != "" {
		t.Fatalf("redirect to third-party host saw cookies %q, want [segment cookies, \"\"]", redirectSeen)
	}
}

func TestBrowserHandoffSegmentCookiesEndToEndHTTPServer(t *testing.T) {
	var manifestSawSegCookie bool
	var segmentSawSegCookie bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest/live.m3u8":
			if _, err := r.Cookie("seg_auth"); err == nil {
				manifestSawSegCookie = true
				http.Error(w, "segment cookie leaked to manifest", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:2.0,\n/segments/001.ts\n"))
		case "/segments/001.ts":
			c, err := r.Cookie("seg_auth")
			if err != nil || c.Value != "ok-token" {
				http.Error(w, "missing segment cookie", http.StatusUnauthorized)
				return
			}
			if _, err := r.Cookie("third_party"); err == nil {
				http.Error(w, "third-party cookie leaked", http.StatusBadRequest)
				return
			}
			segmentSawSegCookie = true
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("TSDATA"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	host := parsed.Hostname()

	origList := browserListSessionCookies
	browserListSessionCookies = stubMyGoCookieList([]mygo.Cookie{
		{Name: "seg_auth", Value: "ok-token", Domain: host, Path: "/segments/"},
		{Name: "third_party", Value: "secret", Domain: "evil.example", Path: "/"},
	})
	t.Cleanup(func() { browserListSessionCookies = origList })

	ch := model.Channel{model.KeyURL: srv.URL + "/manifest/live.m3u8"}
	jar := newBrowserPlaybackCookieJar(browserPlaybackHandoffCookies(ch))
	client := browserHandoffCookieTransportWithJar(srv.Client(), jar, ch[model.KeyURL])
	defer client.CloseIdleConnections()

	// Fetch manifest.
	resp, err := client.Get(srv.URL + "/manifest/live.m3u8")
	if err != nil {
		t.Fatalf("manifest GET failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manifest status = %d, want 200", resp.StatusCode)
	}
	if manifestSawSegCookie {
		t.Fatal("manifest unexpectedly received /segments/ cookie")
	}

	// Fetch segment referenced by manifest.
	resp, err = client.Get(srv.URL + "/segments/001.ts")
	if err != nil {
		t.Fatalf("segment GET failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("segment status = %d, want 200", resp.StatusCode)
	}
	if !segmentSawSegCookie {
		t.Fatal("segment request did not receive /segments/ cookie")
	}
}

func TestBrowserHandoffPreservesExplicitManifestCookieAcrossScopedSegmentJar(t *testing.T) {
	jar := newBrowserPlaybackCookieJar([]mygo.Cookie{
		{
			Name:   "sid",
			Value:  "segment-value",
			Domain: "cdn.example.com",
			Path:   "/segments/",
			Secure: true,
		},
	})

	upstream := &browserHandoffTestTransport{}
	client := &http.Client{Transport: &browserHandoffCookieTransport{base: upstream, jar: jar}}

	doReq := func(rawURL, explicitCookie string) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if explicitCookie != "" {
			req.Header.Set("Cookie", explicitCookie)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return upstream.lastCookie
	}

	// Manifest request does not match /segments/, so explicit sid=manifest-value
	// MUST be preserved instead of being stripped by the jar's segment-scoped sid.
	gotManifest := doReq("https://cdn.example.com/manifest/live.m3u8", "sid=manifest-value; static=keep")
	if gotManifest != "sid=manifest-value; static=keep" {
		t.Fatalf("manifest Cookie = %q, want %q", gotManifest, "sid=manifest-value; static=keep")
	}

	// Segment request matches /segments/, so the jar's sid=segment-value overrides
	// explicit sid without duplicating it, while keeping static=keep.
	gotSegment := doReq("https://cdn.example.com/segments/001.ts", "sid=manifest-value; static=keep")
	if gotSegment != "static=keep; sid=segment-value" {
		t.Fatalf("segment Cookie = %q, want %q", gotSegment, "static=keep; sid=segment-value")
	}

	// Redirecting from /segments/001.ts -> /manifest/live.m3u8 must strip the
	// handoff-injected sid=segment-value while preserving explicit sid=manifest-value.
	var hops []string
	hopRT := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hops = append(hops, req.Header.Get("Cookie"))
		if len(hops) == 1 {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://cdn.example.com/manifest/live.m3u8"}},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
	})
	hopClient := &http.Client{
		Transport: &browserHandoffCookieTransport{base: hopRT, jar: jar},
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			// Also test the worst case where the prior sent hop's injected Cookie
			// was carried forward onto next alongside the initial explicit Cookie.
			if next.Response != nil && next.Response.Request != nil {
				if sent := next.Response.Request.Header.Get("Cookie"); sent != "" {
					next.Header.Add("Cookie", sent)
				}
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://cdn.example.com/segments/001.ts", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Cookie", "sid=manifest-value")
	resp, err := hopClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(hops) != 2 || hops[0] != "sid=segment-value" || hops[1] != "sid=manifest-value" {
		t.Fatalf("redirect hops saw cookies %q, want [sid=segment-value, sid=manifest-value]", hops)
	}
}

func TestBrowserHandoffEnforcesSameSiteAndCookiePrefixes(t *testing.T) {
	t.Run("SameSite subresource isolation", func(t *testing.T) {
		sessionCookies := []mygo.Cookie{
			{Name: "strict_ck", Value: "s", Domain: "cdn.site-b.example", Path: "/", Secure: true, SameSite: mygo.CookieSameSiteStrict},
			{Name: "lax_ck", Value: "l", Domain: "cdn.site-b.example", Path: "/", Secure: true, SameSite: mygo.CookieSameSiteLax},
			{Name: "default_ck", Value: "d", Domain: "cdn.site-b.example", Path: "/", Secure: true},
			{Name: "none_secure", Value: "n", Domain: "cdn.site-b.example", Path: "/", Secure: true, SameSite: mygo.CookieSameSiteNone},
			{Name: "none_insecure", Value: "bad", Domain: "cdn.site-b.example", Path: "/", Secure: false, SameSite: mygo.CookieSameSiteNone},
		}

		// Sub-case A: Non-darwin cookie store (Windows/Linux) distinguishes unset
		// SameSite from explicit SameSite=None: SameSite=None; Secure goes cross-site,
		// while explicit SameSite=None without Secure is rejected at import.
		origDarwinMode := browserCookieStoreTreatsUnsetSameSiteAsNone
		t.Cleanup(func() { browserCookieStoreTreatsUnsetSameSiteAsNone = origDarwinMode })
		browserCookieStoreTreatsUnsetSameSiteAsNone = false

		// Cross-site page -> HLS subresource on cdn.site-b.example:
		// Strict, Lax, and unspecified (Lax-by-default) MUST be withheld;
		// only SameSite=None; Secure is sent.
		stream := browser.SniffedStream{
			URL:     "https://cdn.site-b.example/manifest/live.m3u8",
			Referer: "https://watch.site-a.example/live",
		}
		ch := model.Channel{
			model.KeyURL:          stream.URL,
			model.KeyHTTPReferrer: stream.Referer,
		}
		crossCtx := browserHandoffCookieContext(stream, "", ch)
		crossJar := newBrowserPlaybackCookieJarWithContext(sessionCookies, crossCtx)
		segURL, _ := url.Parse("https://cdn.site-b.example/segments/001.ts")
		gotCross := crossJar.Cookies(segURL)
		if len(gotCross) != 1 || gotCross[0].Name != "none_secure" {
			t.Fatalf("non-darwin cross-site subresource cookies = %+v, want only none_secure", gotCross)
		}

		// Same-site page -> HLS subresource on cdn.site-b.example (non-darwin):
		// Strict, Lax, Default, and None;Secure are sent; non-Secure SameSite=None is rejected.
		sameCtx := browserCookieContextFromURLs("https://watch.site-b.example/live")
		sameJar := newBrowserPlaybackCookieJarWithContext(sessionCookies, sameCtx)
		gotSame := make(map[string]bool)
		for _, c := range sameJar.Cookies(segURL) {
			gotSame[c.Name] = true
		}
		for _, want := range []string{"strict_ck", "lax_ck", "default_ck", "none_secure"} {
			if !gotSame[want] {
				t.Fatalf("non-darwin same-site subresource missing %q; got=%v", want, gotSame)
			}
		}
		if gotSame["none_insecure"] {
			t.Fatal("non-darwin mode failed to reject explicit SameSite=None without Secure")
		}

		// Schemeful cross-site (http://watch.site-b.example -> https://cdn.site-b.example)
		// and opaque/unverified frame MUST both withhold Strict/Lax/Default.
		for name, ctx := range map[string]browserCookieContext{
			"scheme-mismatch": browserCookieContextFromURLs("http://watch.site-b.example/live"),
			"opaque-frame":    {opaque: true},
		} {
			jar := newBrowserPlaybackCookieJarWithContext(sessionCookies, ctx)
			got := jar.Cookies(segURL)
			if len(got) != 1 || got[0].Name != "none_secure" {
				t.Fatalf("%s subresource cookies = %+v, want only none_secure", name, got)
			}
		}

		// Sub-case B: macOS/darwin cookie store exports nil Foundation
		// sameSitePolicy as "none" regardless of Secure. Fail closed to
		// SameSiteDefaultMode (Lax-by-default) for BOTH Secure and non-Secure
		// imported "none" cookies so omitted-SameSite Secure cookies are NEVER
		// promoted to cross-site while same-site HTTP & HTTPS playback work.
		browserCookieStoreTreatsUnsetSameSiteAsNone = true
		darwinCrossJar := newBrowserPlaybackCookieJarWithContext(sessionCookies, crossCtx)
		if got := darwinCrossJar.Cookies(segURL); len(got) != 0 {
			t.Fatalf("darwin cross-site HTTPS promoted imported 'none' Secure cookie: %+v", got)
		}
		darwinSameHTTPSJar := newBrowserPlaybackCookieJarWithContext(sessionCookies, sameCtx)
		gotDarwinHTTPS := make(map[string]bool)
		for _, c := range darwinSameHTTPSJar.Cookies(segURL) {
			gotDarwinHTTPS[c.Name] = true
		}
		for _, want := range []string{"strict_ck", "lax_ck", "default_ck", "none_secure", "none_insecure"} {
			if !gotDarwinHTTPS[want] {
				t.Fatalf("darwin same-site HTTPS missing %q; got=%v", want, gotDarwinHTTPS)
			}
		}
		httpSeg, _ := url.Parse("http://cdn.site-b.example/segments/001.ts")
		httpSameJar := newBrowserPlaybackCookieJarWithContext(sessionCookies, browserCookieContextFromURLs("http://watch.site-b.example/live"))
		gotHTTPSame := httpSameJar.Cookies(httpSeg)
		if len(gotHTTPSame) != 1 || gotHTTPSame[0].Name != "none_insecure" {
			t.Fatalf("darwin same-site HTTP cookies = %+v, want none_insecure", gotHTTPSame)
		}
		httpCrossJar := newBrowserPlaybackCookieJarWithContext(sessionCookies, browserCookieContextFromURLs("http://watch.site-a.example/live"))
		if gotHTTPCross := httpCrossJar.Cookies(httpSeg); len(gotHTTPCross) != 0 {
			t.Fatalf("darwin cross-site HTTP leaked cookie: %+v", gotHTTPCross)
		}
	})

	t.Run("RFC 6265bis __Host- and __Secure- prefixes at import and Set-Cookie", func(t *testing.T) {
		imported := []mygo.Cookie{
			// Invalid at import:
			{Name: "__Host-withdom", Value: "1", Domain: ".example.com", Path: "/", Secure: true},
			{Name: "__Host-subpath", Value: "1", Domain: "cdn.example.com", Path: "/segments/", Secure: true},
			{Name: "__Host-emptypath", Value: "1", Domain: "cdn.example.com", Path: "", Secure: true},
			{Name: "__Host-nosec", Value: "1", Domain: "cdn.example.com", Path: "/", Secure: false},
			{Name: "__Secure-nosec", Value: "1", Domain: "cdn.example.com", Path: "/", Secure: false},
			{Name: "__host-casebad", Value: "1", Domain: "cdn.example.com", Path: "/sub", Secure: true},
			{Name: "__secure-casebad", Value: "1", Domain: "cdn.example.com", Path: "/", Secure: false},
			// Valid at import:
			{Name: "__Host-ok", Value: "h", Domain: "cdn.example.com", Path: "/", Secure: true},
			{Name: "__Secure-ok", Value: "s", Domain: ".example.com", Path: "/segments/", Secure: true},
		}
		jar := newBrowserPlaybackCookieJarWithContext(imported, browserCookieContextFromURLs("https://cdn.example.com/"))
		httpsSeg, _ := url.Parse("https://cdn.example.com/segments/001.ts")
		got := make(map[string]string)
		for _, c := range jar.Cookies(httpsSeg) {
			got[c.Name] = c.Value
		}
		if len(got) != 2 || got["__Host-ok"] != "h" || got["__Secure-ok"] != "s" {
			t.Fatalf("imported prefix cookies = %v, want only __Host-ok and __Secure-ok", got)
		}

		// Set-Cookie from HTTPS origin:
		jar.SetCookies(httpsSeg, []*http.Cookie{
			// Invalid:
			{Name: "__Host-setdom", Value: "bad", Domain: "cdn.example.com", Path: "/", Secure: true},
			{Name: "__Host-setsub", Value: "bad", Path: "/segments/", Secure: true},
			{Name: "__Host-setdefault", Value: "bad", Secure: true},
			{Name: "__Host-setnosec", Value: "bad", Path: "/"},
			{Name: "__Secure-setnosec", Value: "bad", Path: "/"},
			{Name: "none_nosec", Value: "bad", Path: "/", SameSite: http.SameSiteNoneMode},
			// Valid:
			{Name: "__Host-setok", Value: "ok1", Path: "/", Secure: true},
			{Name: "__Secure-setok", Value: "ok2", Domain: "example.com", Path: "/segments/", Secure: true},
		})
		// Set-Cookie from plaintext HTTP origin into an HTTPS context must reject
		// __Host-, __Secure-, Secure cookies, delete/overwrite of Secure cookies,
		// and schemefully cross-site default/Lax cookies.
		httpSeg, _ := url.Parse("http://cdn.example.com/segments/001.ts")
		jar.SetCookies(httpSeg, []*http.Cookie{
			{Name: "__Host-http", Value: "bad", Path: "/", Secure: true},
			{Name: "__Secure-http", Value: "bad", Path: "/", Secure: true},
			{Name: "__Host-ok", Value: "evil", Path: "/", MaxAge: -1},
			{Name: "plain_http", Value: "ok3", Path: "/segments/"},
		})

		gotAfter := make(map[string]string)
		for _, c := range jar.Cookies(httpsSeg) {
			gotAfter[c.Name] = c.Value
		}
		wantAfter := map[string]string{
			"__Host-ok":      "h",
			"__Secure-ok":    "s",
			"__Host-setok":   "ok1",
			"__Secure-setok": "ok2",
		}
		if len(gotAfter) != len(wantAfter) {
			t.Fatalf("Set-Cookie jar contents = %v, want %v", gotAfter, wantAfter)
		}
		for k, v := range wantAfter {
			if gotAfter[k] != v {
				t.Fatalf("cookie %q = %q, want %q (all=%v)", k, gotAfter[k], v, gotAfter)
			}
		}

		// In a same-site HTTP context, plaintext HTTP still rejects __Host- and
		// __Secure- prefixes while accepting ordinary non-prefixed cookies.
		httpJar := newBrowserPlaybackCookieJarWithContext(nil, browserCookieContextFromURLs("http://cdn.example.com/"))
		httpJar.SetCookies(httpSeg, []*http.Cookie{
			{Name: "__Host-http", Value: "bad", Path: "/", Secure: true},
			{Name: "__Secure-http", Value: "bad", Path: "/", Secure: true},
			{Name: "plain_http", Value: "ok3", Path: "/segments/"},
		})
		gotHTTP := httpJar.Cookies(httpSeg)
		if len(gotHTTP) != 1 || gotHTTP[0].Name != "plain_http" || gotHTTP[0].Value != "ok3" {
			t.Fatalf("same-site HTTP Set-Cookie contents = %+v, want [plain_http=ok3]", gotHTTP)
		}
	})

	t.Run("RFC 6265bis §5.7 cross-site response cannot overwrite or delete existing SameSite=None cookie", func(t *testing.T) {
		jar := newBrowserPlaybackCookieJarWithContext(nil, browserCookieContextFromURLs("https://watch.site-a.example/live"))

		manifestURL, _ := url.Parse("https://cdn.site-b.example/manifest/live.m3u8")
		segURL, _ := url.Parse("https://cdn.site-b.example/segments/001.ts")
		jar.SetCookies(manifestURL, []*http.Cookie{
			{Name: "tok", Value: "valid", Path: "/", Secure: true, SameSite: http.SameSiteNoneMode},
		})

		// Cross-site Lax / Strict / Default overwrites and deletion attempts MUST be ignored.
		jar.SetCookies(manifestURL, []*http.Cookie{
			{Name: "tok", Value: "lax-overwrite", Path: "/", Secure: true, SameSite: http.SameSiteLaxMode},
			{Name: "tok", Value: "strict-overwrite", Path: "/", Secure: true, SameSite: http.SameSiteStrictMode},
			{Name: "tok", Value: "default-overwrite", Path: "/", Secure: true},
			{Name: "tok", Value: "", Path: "/", Secure: true, MaxAge: -1},
			{Name: "new_lax", Value: "bad", Path: "/", Secure: true, SameSite: http.SameSiteLaxMode},
		})
		got := jar.Cookies(segURL)
		if len(got) != 1 || got[0].Name != "tok" || got[0].Value != "valid" {
			t.Fatalf("cross-site Lax/Strict/Default Set-Cookie altered jar: got %+v, want [tok=valid]", got)
		}

		// Valid cross-site SameSite=None; Secure rotation and deletion ARE allowed.
		jar.SetCookies(manifestURL, []*http.Cookie{
			{Name: "tok", Value: "rotated", Path: "/", Secure: true, SameSite: http.SameSiteNoneMode},
		})
		got = jar.Cookies(segURL)
		if len(got) != 1 || got[0].Name != "tok" || got[0].Value != "rotated" {
			t.Fatalf("cross-site SameSite=None rotation failed: got %+v, want [tok=rotated]", got)
		}
		jar.SetCookies(manifestURL, []*http.Cookie{
			{Name: "tok", Value: "", Path: "/", Secure: true, SameSite: http.SameSiteNoneMode, MaxAge: -1},
		})
		if got = jar.Cookies(segURL); len(got) != 0 {
			t.Fatalf("cross-site SameSite=None deletion failed: got %+v, want []", got)
		}
	})

	t.Run("RFC 6265bis §5.7 insecure cookie cannot shadow overlapping Secure cookie", func(t *testing.T) {
		// Same-site HTTP context so SetCookies exercises the RFC 6265bis §5.7
		// Secure-overwrite rule (not cross-site SameSite filtering).
		jar := newBrowserPlaybackCookieJarWithContext([]mygo.Cookie{
			{Name: "auth", Value: "https-root", Domain: "example.com", Path: "/", Secure: true},
			{Name: "domauth", Value: "https-app", Domain: ".example.com", Path: "/app", Secure: true},
		}, browserCookieContextFromURLs("http://example.com/"))

		// 1. Narrower-path HTTP response trying to shadow broader-path Secure cookie -> REJECTED.
		httpNarrow, _ := url.Parse("http://example.com/app/sub")
		jar.SetCookies(httpNarrow, []*http.Cookie{
			{Name: "auth", Value: "http-shadow", Path: "/app/sub"},
		})
		// 2. Same-path and narrower-path HTTP response trying to shadow Secure /app -> REJECTED.
		httpApp, _ := url.Parse("http://example.com/app")
		jar.SetCookies(httpApp, []*http.Cookie{
			{Name: "domauth", Value: "http-same-shadow", Path: "/app"},
		})
		httpSub, _ := url.Parse("http://sub.example.com/app/sub")
		jar.SetCookies(httpSub, []*http.Cookie{
			{Name: "domauth", Value: "http-sub-shadow", Path: "/app/sub"},
		})
		// 3. Broader-path HTTP cookie at "/" when Secure cookie is at "/app" -> ALLOWED per RFC 6265bis §5.7!
		httpRoot, _ := url.Parse("http://example.com/")
		jar.SetCookies(httpRoot, []*http.Cookie{
			{Name: "domauth", Value: "http-root-ok", Path: "/"},
		})
		// 4. Non-overlapping path HTTP cookie is still allowed.
		httpOther, _ := url.Parse("http://example.com/other/file")
		jar.SetCookies(httpOther, []*http.Cookie{
			{Name: "domauth", Value: "http-other-ok", Path: "/other"},
		})

		// Plaintext HTTP /app/sub must NOT receive shadowed auth or /app domauth,
		// while the valid broader "/" domauth IS present on http://example.com/.
		gotRoot := jar.Cookies(httpRoot)
		if len(gotRoot) != 1 || gotRoot[0].Name != "domauth" || gotRoot[0].Value != "http-root-ok" {
			t.Fatalf("HTTP / cookies = %+v, want [domauth=http-root-ok]", gotRoot)
		}
		for _, ck := range jar.Cookies(httpNarrow) {
			if ck.Name == "auth" {
				t.Fatalf("HTTP /app/sub unexpectedly got shadowed auth: %+v", ck)
			}
			if ck.Name == "domauth" && ck.Value != "http-root-ok" {
				t.Fatalf("HTTP /app/sub got shadowed /app domauth: %+v", ck)
			}
		}
		if got := jar.Cookies(httpSub); len(got) != 0 {
			t.Fatalf("HTTP sub.example.com/app/sub unexpectedly got shadowed cookies: %+v", got)
		}
		// On HTTPS /app/sub (same-site HTTPS context), Secure /app domauth precedes broader "/" domauth!
		httpsJar := &browserPlaybackCookieJar{cookies: jar.cookies, siteCtx: browserCookieContextFromURLs("https://example.com/")}
		httpsRootSub, _ := url.Parse("https://example.com/app/sub")
		var domauthValues []string
		for _, ck := range httpsJar.Cookies(httpsRootSub) {
			if ck.Name == "auth" && ck.Value != "https-root" {
				t.Fatalf("HTTPS /app/sub got shadowed auth: %+v", ck)
			}
			if ck.Name == "domauth" {
				domauthValues = append(domauthValues, ck.Value)
			}
		}
		if len(domauthValues) == 0 || domauthValues[0] != "https-app" {
			t.Fatalf("HTTPS /app/sub domauth order = %v, want Secure https-app first", domauthValues)
		}
		// Non-overlapping /other path WAS stored.
		gotOther := jar.Cookies(httpOther)
		if len(gotOther) < 1 || gotOther[0].Name != "domauth" || gotOther[0].Value != "http-other-ok" {
			t.Fatalf("HTTP non-overlapping /other cookies = %+v, want domauth=http-other-ok first", gotOther)
		}
	})

	t.Run("A -> B -> A nested iframe is opaque cross-site for SameSite", func(t *testing.T) {
		origDarwinMode := browserCookieStoreTreatsUnsetSameSiteAsNone
		browserCookieStoreTreatsUnsetSameSiteAsNone = false
		t.Cleanup(func() { browserCookieStoreTreatsUnsetSameSiteAsNone = origDarwinMode })

		abaJSON := `[{"url":"https://cdn.site-a.example/manifest/live.m3u8","frame":"f2","frameOrigin":"https://watch.site-a.example","frameAncestors":["https://embed.site-b.example"]}]`
		streams := browser.ParseSniffedJSON(abaJSON, "https://watch.site-a.example/page", "", "")
		if len(streams) != 1 {
			t.Fatalf("parsed %d streams, want 1", len(streams))
		}
		ch := model.Channel{model.KeyURL: streams[0].URL}
		ctx := browserHandoffCookieContext(streams[0], "https://watch.site-a.example/page", ch)
		jar := newBrowserPlaybackCookieJarWithContext([]mygo.Cookie{
			{Name: "strict_a", Value: "s", Domain: "cdn.site-a.example", Path: "/", Secure: true, SameSite: mygo.CookieSameSiteStrict},
			{Name: "lax_a", Value: "l", Domain: "cdn.site-a.example", Path: "/", Secure: true, SameSite: mygo.CookieSameSiteLax},
			{Name: "none_a", Value: "n", Domain: "cdn.site-a.example", Path: "/", Secure: true, SameSite: mygo.CookieSameSiteNone},
		}, ctx)
		u, _ := url.Parse("https://cdn.site-a.example/segments/001.ts")
		got := jar.Cookies(u)
		if len(got) != 1 || got[0].Name != "none_a" {
			t.Fatalf("A -> B -> A iframe cookies = %+v, want only none_a", got)
		}
	})
}

func TestBrowserHandoffRelaySingleAuthoritativeJarAndExplicitRedirectCookie(t *testing.T) {
	var manifestCookie, segmentCookie string
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/entry":
			// Redirect response sets:
			// 1) a /segments/-scoped sid cookie (same name as explicit manifest cookie!),
			// 2) an invalid __Host- cookie with Domain attribute (must be rejected),
			// 3) a SameSite=Strict cookie (must be withheld on cross-site subrequests).
			w.Header().Add("Set-Cookie", "sid=segment-value; Path=/segments/; Secure; SameSite=None")
			w.Header().Add("Set-Cookie", "__Host-bad=evil; Domain=127.0.0.1; Path=/; Secure")
			w.Header().Add("Set-Cookie", "cross_strict=secret; Path=/; Secure; SameSite=Strict")
			http.Redirect(w, r, "/manifest/live.m3u8", http.StatusFound)
		case "/manifest/live.m3u8":
			manifestCookie = r.Header.Get("Cookie")
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\n/segments/001.ts\n#EXT-X-ENDLIST\n"))
		case "/segments/001.ts":
			segmentCookie = r.Header.Get("Cookie")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("SEGMENTDATA"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Exercise the actual Play handoff path (browserPlayStream) with an EMPTY
	// browser cookie snapshot on a cross-site page so we verify an empty snapshot
	// STILL registers the handoff jar and enforces SameSite/prefix/redirect rules
	// in the relay instead of falling back to the relay's ordinary raw jar.
	origList := browserListSessionCookies
	browserListSessionCookies = stubMyGoCookieList(nil)
	t.Cleanup(func() { browserListSessionCookies = origList })

	a := newTestAppWithStore(t)
	stream := browser.SniffedStream{
		URL:     srv.URL + "/entry",
		Referer: "https://watch.other-site.example/live",
	}
	ch := a.browserChannelFromStream(stream)
	a.browserPlayStream(stream)
	if a.browserHandoffCookieJarFor(ch) == nil {
		t.Fatal("browserPlayStream with empty cookie snapshot failed to register handoff jar")
	}
	handoffClient := a.browserHandoffCookieTransportForClient(srv.Client(), ch)
	defer handoffClient.CloseIdleConnections()

	relay := player.NewRelayServer(false)
	defer relay.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sess, err := relay.StartNativeProxySession(ctx, player.SessionRequest{
		URL:                srv.URL + "/entry",
		Headers:            map[string]string{"Cookie": "sid=manifest-value"},
		DisableSystemProxy: true,
		HTTPClient:         handoffClient,
	})
	if err != nil {
		t.Fatalf("StartNativeProxySession: %v", err)
	}

	// 1. Fetch manifest via relay (hits /entry -> 302 -> /manifest/live.m3u8).
	resp, err := http.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET relay manifest: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("relay manifest status = %d, want 200", resp.StatusCode)
	}
	if manifestCookie != "sid=manifest-value" {
		t.Fatalf("manifest Cookie = %q, want %q (must keep explicit manifest cookie and reject __Host-bad/cross_strict/segment sid)",
			manifestCookie, "sid=manifest-value")
	}

	// 2. Find rewritten segment URL in relayed playlist and fetch it through relay.
	var segProxyURL string
	for _, line := range strings.Split(string(bodyBytes), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			segProxyURL = line
			break
		}
	}
	if segProxyURL == "" {
		t.Fatalf("relayed playlist missing segment URL:\n%s", string(bodyBytes))
	}
	if strings.HasPrefix(segProxyURL, "/") {
		parsedLocal, _ := url.Parse(sess.LocalURL)
		segProxyURL = parsedLocal.Scheme + "://" + parsedLocal.Host + segProxyURL
	}
	segResp, err := http.Get(segProxyURL)
	if err != nil {
		t.Fatalf("GET relay segment: %v", err)
	}
	_ = segResp.Body.Close()
	if segResp.StatusCode != http.StatusOK {
		t.Fatalf("relay segment status = %d, want 200", segResp.StatusCode)
	}
	if segmentCookie != "sid=segment-value" {
		t.Fatalf("segment Cookie = %q, want %q (must send SameSite=None;Secure segment cookie and block __Host-bad/cross_strict)",
			segmentCookie, "sid=segment-value")
	}
}
