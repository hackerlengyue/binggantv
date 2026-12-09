package player

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"binggantv/internal/source"
)

func TestParseMasterPlaylistContentSteering(t *testing.T) {
	raw := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		`#EXT-X-CONTENT-STEERING:SERVER-URI="steering.json",PATHWAY-ID="CDN-A"`,
		`#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080,PATHWAY-ID="CDN-A"`,
		"cdn-a/1080p.m3u8",
		`#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720,PATHWAY-ID="CDN-B"`,
		"cdn-b/720p.m3u8",
		"",
	}, "\n")

	mp, err := ParseMasterPlaylist(raw)
	if err != nil {
		t.Fatal(err)
	}
	if mp == nil {
		t.Fatal("expected parsed MasterPlaylist")
	}
	wantSteering := `#EXT-X-CONTENT-STEERING:SERVER-URI="steering.json",PATHWAY-ID="CDN-A"`
	if mp.ContentSteering != wantSteering {
		t.Fatalf("ContentSteering = %q, want %q", mp.ContentSteering, wantSteering)
	}
	if len(mp.Variants) != 2 {
		t.Fatalf("Variants = %d, want 2", len(mp.Variants))
	}
	if mp.Variants[0].PathwayID != "CDN-A" || mp.Variants[1].PathwayID != "CDN-B" {
		t.Fatalf("PathwayIDs = (%q, %q), want (CDN-A, CDN-B)", mp.Variants[0].PathwayID, mp.Variants[1].PathwayID)
	}
}

func TestResolveHLSPreselectPreservesContentSteering(t *testing.T) {
	steeredMaster := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		`#EXT-X-CONTENT-STEERING:SERVER-URI="steering.json",PATHWAY-ID="CDN-A"`,
		`#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080,PATHWAY-ID="CDN-A"`,
		"cdn-a/1080p.m3u8",
		`#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720,PATHWAY-ID="CDN-B"`,
		"cdn-b/720p.m3u8",
		"",
	}, "\n")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, steeredMaster)
	}))
	defer srv.Close()

	masterURL := srv.URL + "/dir/steered.m3u8"
	res, err := ResolveHLSPreselect(t.Context(), srv.Client(), masterURL, DPIHigh, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.IsMiniMaster || res.MiniMasterBody != "" {
		t.Fatalf("expected steered master not to be reduced to mini-master: %+v", res)
	}
	if res.URL != masterURL {
		t.Fatalf("res.URL = %q, want full master %q", res.URL, masterURL)
	}
	if res.VariantCount != 2 {
		t.Fatalf("res.VariantCount = %d, want 2", res.VariantCount)
	}
	if res.SkippedReason == "" {
		t.Fatalf("expected non-empty SkippedReason for steered master")
	}

	t.Run("rejects restricted SERVER-URI on public origin", func(t *testing.T) {
		badMaster := strings.Join([]string{
			"#EXTM3U",
			`#EXT-X-CONTENT-STEERING:SERVER-URI="http://127.0.0.1/steer.json",PATHWAY-ID="CDN-A"`,
			`#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080,PATHWAY-ID="CDN-A"`,
			"https://origin.example.test/cdn-a/1080p.m3u8",
			"",
		}, "\n")
		mp, err := ParseMasterPlaylist(badMaster)
		if err != nil || mp == nil {
			t.Fatalf("ParseMasterPlaylist = %v, %v", mp, err)
		}
		reqURL, _ := url.Parse("https://origin.example.test/dir/master.m3u8")
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Request:    &http.Request{URL: reqURL},
		}
		_, err = resolveHLSMaster(resp, reqURL.String(), mp, mp.Variants[0])
		if !errors.Is(err, source.ErrHLSDisallowedURI) {
			t.Fatalf("resolveHLSMaster err = %v, want %v", err, source.ErrHLSDisallowedURI)
		}
	})

	t.Run("accepts valid inline data: SERVER-URI on public origin and keeps all pathways", func(t *testing.T) {
		inlineJSON := `{"VERSION":1,"TTL":300,"PATHWAY-PRIORITY":["CDN-B","CDN-A"]}`
		dataURI := "data:application/vnd.apple.steering-list;base64," + base64.StdEncoding.EncodeToString([]byte(inlineJSON))
		dataMaster := strings.Join([]string{
			"#EXTM3U",
			"#EXT-X-VERSION:7",
			`#EXT-X-CONTENT-STEERING:SERVER-URI="` + dataURI + `",PATHWAY-ID="CDN-A"`,
			`#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080,PATHWAY-ID="CDN-A"`,
			"https://origin.example.test/cdn-a/1080p.m3u8",
			`#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720,PATHWAY-ID="CDN-B"`,
			"https://origin.example.test/cdn-b/720p.m3u8",
			"",
		}, "\n")
		mp, err := ParseMasterPlaylist(dataMaster)
		if err != nil || mp == nil {
			t.Fatalf("ParseMasterPlaylist = %v, %v", mp, err)
		}
		reqURL, _ := url.Parse("https://origin.example.test/dir/master.m3u8")
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Request:    &http.Request{URL: reqURL},
		}
		res, err := resolveHLSMaster(resp, reqURL.String(), mp, mp.Variants[0])
		if err != nil {
			t.Fatalf("resolveHLSMaster err = %v, want nil", err)
		}
		if res.URL != reqURL.String() || res.IsMiniMaster || res.VariantCount != 2 {
			t.Fatalf("unexpected resolution for inline data: steering: %+v", res)
		}
	})

	t.Run("rejects malformed data: and file:// SERVER-URI", func(t *testing.T) {
		for _, badURI := range []string{
			"data:text/html,<h1>nope</h1>",
			"data:application/json,not-valid-json",
			"data:application/json,",
			"file:///etc/passwd",
			"javascript:alert(1)",
		} {
			badMaster := strings.Join([]string{
				"#EXTM3U",
				`#EXT-X-CONTENT-STEERING:SERVER-URI="` + badURI + `",PATHWAY-ID="CDN-A"`,
				`#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080,PATHWAY-ID="CDN-A"`,
				"https://origin.example.test/cdn-a/1080p.m3u8",
				"",
			}, "\n")
			mp, err := ParseMasterPlaylist(badMaster)
			if err != nil || mp == nil {
				t.Fatalf("ParseMasterPlaylist(%q) = %v, %v", badURI, mp, err)
			}
			reqURL, _ := url.Parse("https://origin.example.test/dir/master.m3u8")
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Request:    &http.Request{URL: reqURL},
			}
			_, err = resolveHLSMaster(resp, reqURL.String(), mp, mp.Variants[0])
			if !errors.Is(err, source.ErrHLSDisallowedURI) {
				t.Fatalf("resolveHLSMaster(%q) err = %v, want %v", badURI, err, source.ErrHLSDisallowedURI)
			}
		}
	})
}

func TestRelayProxyPreservesContentSteeringAndOrdinaryPreselect(t *testing.T) {
	const steeringBody = `{"VERSION":1,"TTL":300,"PATHWAY-PRIORITY":["CDN-B","CDN-A"],"RELOAD-URI":"steering-v2.json?step=2","X-CUSTOM":{"keep":true}}`
	const steeringBodyV2 = `{"VERSION":1,"TTL":60,"PATHWAY-PRIORITY":["CDN-A","CDN-B"]}`
	const badFileReloadBody = `{"VERSION":1,"TTL":60,"PATHWAY-PRIORITY":["CDN-A"],"RELOAD-URI":"file:///etc/passwd"}`
	inlineJSON := `{"VERSION":1,"TTL":300,"PATHWAY-PRIORITY":["CDN-B","CDN-A"]}`
	inlineDataURI := "data:application/vnd.apple.steering-list;base64," + base64.StdEncoding.EncodeToString([]byte(inlineJSON))

	steeredMaster := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		`#EXT-X-CONTENT-STEERING:SERVER-URI="steering.json?origin_tok=keepme",PATHWAY-ID="CDN-A"`,
		`#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080,PATHWAY-ID="CDN-A"`,
		"cdn-a/1080p.m3u8",
		`#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720,PATHWAY-ID="CDN-B"`,
		"cdn-b/720p.m3u8",
		"",
	}, "\n")
	badReloadMaster := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		`#EXT-X-CONTENT-STEERING:SERVER-URI="bad-reload.json",PATHWAY-ID="CDN-A"`,
		`#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080,PATHWAY-ID="CDN-A"`,
		"cdn-a/1080p.m3u8",
		"",
	}, "\n")
	inlineDataMaster := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		`#EXT-X-CONTENT-STEERING:SERVER-URI="` + inlineDataURI + `",PATHWAY-ID="CDN-A"`,
		`#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080,PATHWAY-ID="CDN-A"`,
		"cdn-a/1080p.m3u8",
		`#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720,PATHWAY-ID="CDN-B"`,
		"cdn-b/720p.m3u8",
		"",
	}, "\n")
	badInlineDataMaster := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		`#EXT-X-CONTENT-STEERING:SERVER-URI="data:application/json;garbage,%7B%22VERSION%22%3A1%2C%22TTL%22%3A60%2C%22PATHWAY-PRIORITY%22%3A%5B%22CDN-A%22%5D%7D",PATHWAY-ID="CDN-A"`,
		`#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080,PATHWAY-ID="CDN-A"`,
		"cdn-a/1080p.m3u8",
		"",
	}, "\n")
	rateLimitedMaster := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		`#EXT-X-CONTENT-STEERING:SERVER-URI="steering-429.json",PATHWAY-ID="CDN-A"`,
		`#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080,PATHWAY-ID="CDN-A"`,
		"cdn-a/1080p.m3u8",
		"",
	}, "\n")
	ordinaryMaster := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:3",
		"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=854x480",
		"480p.m3u8",
		"#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080",
		"1080p.m3u8",
		"",
	}, "\n")
	mediaPlaylist := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n"

	var (
		mu             sync.Mutex
		steeringReqs   []*url.URL
		steeringV2Reqs []*url.URL
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dir/steered.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, steeredMaster)
		case "/dir/bad-reload.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, badReloadMaster)
		case "/dir/inline-data.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, inlineDataMaster)
		case "/dir/bad-inline-data.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, badInlineDataMaster)
		case "/dir/rate-limited.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, rateLimitedMaster)
		case "/dir/steering-429.json":
			w.Header().Set("Retry-After", "80")
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "slow down")
		case "/dir/steering.json":
			mu.Lock()
			uCopy := *r.URL
			steeringReqs = append(steeringReqs, &uCopy)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/vnd.apple.steering-list")
			_, _ = io.WriteString(w, steeringBody)
		case "/dir/steering-v2.json":
			mu.Lock()
			uCopy := *r.URL
			steeringV2Reqs = append(steeringV2Reqs, &uCopy)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, steeringBodyV2)
		case "/dir/bad-reload.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, badFileReloadBody)
		case "/dir/ordinary.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, ordinaryMaster)
		case "/dir/1080p.m3u8", "/dir/480p.m3u8", "/dir/cdn-a/1080p.m3u8", "/dir/cdn-b/720p.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, mediaPlaylist)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	extractSteeringLine := func(t *testing.T, body string) string {
		t.Helper()
		for line := range strings.SplitSeq(body, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#EXT-X-CONTENT-STEERING:") {
				return strings.TrimSpace(line)
			}
		}
		t.Fatalf("proxied master stripped EXT-X-CONTENT-STEERING:\n%s", body)
		return ""
	}

	t.Run("steered master forwards _HLS_pathway/_HLS_throughput and rewrites relative RELOAD-URI", func(t *testing.T) {
		sess, err := relay.StartSession(t.Context(), StreamOptions{
			URL:                srv.URL + "/dir/steered.m3u8",
			HLSPreselect:       true,
			PreferredDPI:       DPIHigh,
			DisableSystemProxy: true,
			Timeout:            5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()

		resp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		bodyBytes, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", sess.LocalURL, resp.StatusCode)
		}
		body := string(bodyBytes)

		steeringLine := extractSteeringLine(t, body)
		attrs := source.ParseHLSAttrList(steeringLine[len("#EXT-X-CONTENT-STEERING:"):])
		if attrs["PATHWAY-ID"] != "CDN-A" {
			t.Fatalf("steering PATHWAY-ID = %q, want CDN-A", attrs["PATHWAY-ID"])
		}
		proxiedServerURI := attrs["SERVER-URI"]
		if !strings.HasPrefix(proxiedServerURI, "/proxy/"+sess.ID+"/") {
			t.Fatalf("SERVER-URI = %q, want rewritten relay proxy path", proxiedServerURI)
		}
		if !strings.Contains(body, `PATHWAY-ID="CDN-A"`) || !strings.Contains(body, `PATHWAY-ID="CDN-B"`) {
			t.Fatalf("proxied master did not retain both pathways:\n%s", body)
		}

		// Step 1: Fetch proxied SERVER-URI with client steering query params.
		localParsed, err := url.Parse(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		steerURL, err := localParsed.Parse(proxiedServerURI)
		if err != nil {
			t.Fatal(err)
		}
		q := steerURL.Query()
		q.Set("_HLS_pathway", "CDN-A")
		q.Set("_HLS_throughput", "5000000")
		steerURL.RawQuery = q.Encode()

		sResp, err := http.Get(steerURL.String())
		if err != nil {
			t.Fatal(err)
		}
		sBody, err := io.ReadAll(sResp.Body)
		_ = sResp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if sResp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = (%d, %q), want 200", steerURL, sResp.StatusCode, sBody)
		}

		mu.Lock()
		if len(steeringReqs) == 0 {
			mu.Unlock()
			t.Fatalf("upstream /dir/steering.json was not called")
		}
		gotQ1 := steeringReqs[len(steeringReqs)-1].Query()
		mu.Unlock()
		if gotQ1.Get("origin_tok") != "keepme" || gotQ1.Get("_HLS_pathway") != "CDN-A" || gotQ1.Get("_HLS_throughput") != "5000000" {
			t.Fatalf("upstream steering query = %v, want origin_tok=keepme, _HLS_pathway=CDN-A, _HLS_throughput=5000000", gotQ1)
		}
		if gotQ1.Has("t") {
			t.Fatalf("relay proxy token leaked to upstream steering query: %v", gotQ1)
		}

		// Verify JSON preserves unknown fields and rewrites relative RELOAD-URI.
		var manifest map[string]any
		if err := json.Unmarshal(sBody, &manifest); err != nil {
			t.Fatalf("invalid steering JSON %q: %v", sBody, err)
		}
		custom, ok := manifest["X-CUSTOM"].(map[string]any)
		if !ok || custom["keep"] != true {
			t.Fatalf("unknown JSON field X-CUSTOM not preserved: %s", sBody)
		}
		reloadURI, _ := manifest["RELOAD-URI"].(string)
		if !strings.HasPrefix(reloadURI, "/proxy/"+sess.ID+"/") {
			t.Fatalf("RELOAD-URI = %q, want proxied relay URI", reloadURI)
		}

		// Step 2: Fetch rewritten RELOAD-URI with updated steering params -> must be 200 (not 403!).
		reloadURL, err := localParsed.Parse(reloadURI)
		if err != nil {
			t.Fatal(err)
		}
		q2 := reloadURL.Query()
		q2.Set("_HLS_pathway", "CDN-B")
		q2.Set("_HLS_throughput", "1200000")
		reloadURL.RawQuery = q2.Encode()

		rResp, err := http.Get(reloadURL.String())
		if err != nil {
			t.Fatal(err)
		}
		rBody, err := io.ReadAll(rResp.Body)
		_ = rResp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if rResp.StatusCode != http.StatusOK || string(rBody) != steeringBodyV2 {
			t.Fatalf("GET RELOAD-URI %s = (%d, %q), want (200, %q)", reloadURL, rResp.StatusCode, rBody, steeringBodyV2)
		}

		mu.Lock()
		if len(steeringV2Reqs) == 0 {
			mu.Unlock()
			t.Fatalf("upstream /dir/steering-v2.json was not called")
		}
		gotQ2 := steeringV2Reqs[len(steeringV2Reqs)-1].Query()
		mu.Unlock()
		if gotQ2.Get("step") != "2" || gotQ2.Get("_HLS_pathway") != "CDN-B" || gotQ2.Get("_HLS_throughput") != "1200000" {
			t.Fatalf("upstream reload query = %v, want step=2, _HLS_pathway=CDN-B, _HLS_throughput=1200000", gotQ2)
		}
		if gotQ2.Has("t") {
			t.Fatalf("relay proxy token leaked to upstream reload query: %v", gotQ2)
		}
	})

	t.Run("rejects file:// RELOAD-URI over HTTP proxy", func(t *testing.T) {
		sess, err := relay.StartSession(t.Context(), StreamOptions{
			URL:                srv.URL + "/dir/bad-reload.m3u8",
			HLSPreselect:       true,
			DisableSystemProxy: true,
			Timeout:            5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()

		resp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		bodyBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		steeringLine := extractSteeringLine(t, string(bodyBytes))
		proxiedServerURI := source.ParseHLSAttrList(steeringLine[len("#EXT-X-CONTENT-STEERING:"):])["SERVER-URI"]
		localParsed, _ := url.Parse(sess.LocalURL)
		steerURL, _ := localParsed.Parse(proxiedServerURI)

		sResp, err := http.Get(steerURL.String())
		if err != nil {
			t.Fatal(err)
		}
		_ = sResp.Body.Close()
		if sResp.StatusCode != http.StatusBadGateway {
			t.Fatalf("file:// RELOAD-URI status = %d, want 502", sResp.StatusCode)
		}
	})

	t.Run("rejects loopback RELOAD-URI on public-origin session", func(t *testing.T) {
		sess := &Session{
			ID:          "pub-steer-test",
			OriginalURL: "https://origin.example.test/dir/master.m3u8",
		}
		baseURL, _ := url.Parse("https://origin.example.test/dir/steering.json")
		for _, payload := range []string{
			`{"VERSION":1,"TTL":60,"PATHWAY-PRIORITY":["CDN-A"],"RELOAD-URI":"http://127.0.0.1/secret"}`,
			`{"VERSION":1,"TTL":60,"PATHWAY-PRIORITY":["CDN-A"],"RELOAD-URI":"file:///etc/passwd"}`,
		} {
			_, err := sess.rewriteSteeringManifestBounded([]byte(payload), baseURL)
			if !errors.Is(err, source.ErrHLSDisallowedURI) {
				t.Fatalf("rewriteSteeringManifestBounded(%s) err = %v, want %v", payload, err, source.ErrHLSDisallowedURI)
			}
		}
	})

	t.Run("inline data: SERVER-URI is preserved verbatim and keeps all pathways", func(t *testing.T) {
		sess, err := relay.StartSession(t.Context(), StreamOptions{
			URL:                srv.URL + "/dir/inline-data.m3u8",
			HLSPreselect:       true,
			PreferredDPI:       DPIHigh,
			DisableSystemProxy: true,
			Timeout:            5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()

		resp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		bodyBytes, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET inline data: steered master = %d, want 200; body=%s", resp.StatusCode, bodyBytes)
		}
		body := string(bodyBytes)
		steeringLine := extractSteeringLine(t, body)
		attrs := source.ParseHLSAttrList(steeringLine[len("#EXT-X-CONTENT-STEERING:"):])
		if attrs["SERVER-URI"] != inlineDataURI {
			t.Fatalf("SERVER-URI = %q, want verbatim %q", attrs["SERVER-URI"], inlineDataURI)
		}
		if !strings.Contains(body, `PATHWAY-ID="CDN-A"`) || !strings.Contains(body, `PATHWAY-ID="CDN-B"`) {
			t.Fatalf("proxied inline data: master did not retain both pathways:\n%s", body)
		}
	})

	t.Run("rejects malformed inline data: SERVER-URI parameters in preselection and relay", func(t *testing.T) {
		for _, badURI := range []string{
			`data:application/json;garbage,%7B%22VERSION%22%3A1%7D`,
			`data:application/json;garbage;base64,eyJWRVJTSU9OIjoxfQ==`,
			`data:application/json;base64;charset=utf-8,eyJWRVJTSU9OIjoxfQ==`,
			`data:application/json;base64;base64,eyJWRVJTSU9OIjoxfQ==`,
			`data:application/json;,%7B%22VERSION%22%3A1%7D`,
			`data:;garbage,%7B%22VERSION%22%3A1%7D`,
			`data:application/json;title=x%ZZ,%7B%22VERSION%22%3A1%7D`,
			`data:application/json; charset=utf-8,%7B%22VERSION%22%3A1%7D`,
			`data:application/json;charset=utf%2D16,%7B%22VERSION%22%3A1%7D`,
			`data:application/json,{"VERSION": 1}`,
			`data:application/json,%7B%22VERSION%22%3A1%7D `,
			`data:application/json;base64,eyJWRVJTSU9OIjoxfQ== `,
		} {
			if err := validateHLSContentSteeringDataURI(badURI); !errors.Is(err, source.ErrHLSDisallowedURI) {
				t.Fatalf("validateHLSContentSteeringDataURI(%q) = %v, want %v", badURI, err, source.ErrHLSDisallowedURI)
			}
		}
		for _, goodURI := range []string{
			`data:application/json;charset=utf-8;base64,eyJWRVJTSU9OIjoxfQ==`,
			`data:application/json;charset=utf%2D8,%7B%22VERSION%22%3A1%7D`,
			`data:application/json;charset=utf%2D8;base64,eyJWRVJTSU9OIjoxfQ==`,
			`data:application/j%73on,%7B%22VERSION%22%3A1%7D`,
			`data:application/json;title=hello%20world,%7B%22VERSION%22%3A1%7D`,
			`data:application/json;title=left%3Bright,%7B%22VERSION%22%3A1%7D`,
			`data:application/json;title=left%3Dright,%7B%22VERSION%22%3A1%7D`,
			`data:application/json;title=%22hello%20world%22,%7B%22VERSION%22%3A1%7D`,
			`data:;base64,eyJWRVJTSU9OIjoxfQ==`,
			`data:,%7B%22VERSION%22%3A1%7D`,
			`data:;charset=utf-8,%7B%22VERSION%22%3A1%7D`,
		} {
			if err := validateHLSContentSteeringDataURI(goodURI); err != nil {
				t.Fatalf("validateHLSContentSteeringDataURI(%q) = %v, want nil", goodURI, err)
			}
		}

		badMaster := strings.Join([]string{
			"#EXTM3U",
			`#EXT-X-CONTENT-STEERING:SERVER-URI="data:application/json;garbage,%7B%22VERSION%22%3A1%7D",PATHWAY-ID="CDN-A"`,
			`#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1920x1080,PATHWAY-ID="CDN-A"`,
			"https://origin.example.test/cdn-a/1080p.m3u8",
			"",
		}, "\n")
		mp, err := ParseMasterPlaylist(badMaster)
		if err != nil || mp == nil {
			t.Fatalf("ParseMasterPlaylist = %v, %v", mp, err)
		}
		reqURL, _ := url.Parse("https://origin.example.test/master.m3u8")
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Request:    &http.Request{URL: reqURL},
		}
		if _, err := resolveHLSMaster(resp, reqURL.String(), mp, mp.Variants[0]); !errors.Is(err, source.ErrHLSDisallowedURI) {
			t.Fatalf("resolveHLSMaster(garbage data URI) = %v, want %v", err, source.ErrHLSDisallowedURI)
		}

		sess, err := relay.StartSession(t.Context(), StreamOptions{
			URL:                srv.URL + "/dir/bad-inline-data.m3u8",
			HLSPreselect:       false,
			DisableSystemProxy: true,
			Timeout:            5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()
		resp, err = http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("GET malformed inline data: master status = %d, want 502", resp.StatusCode)
		}
	})

	t.Run("preserves Retry-After header on HTTP 429 steering response", func(t *testing.T) {
		sess, err := relay.StartSession(t.Context(), StreamOptions{
			URL:                srv.URL + "/dir/rate-limited.m3u8",
			HLSPreselect:       true,
			DisableSystemProxy: true,
			Timeout:            5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()

		resp, err := http.Get(sess.LocalURL)
		if err != nil {
			t.Fatal(err)
		}
		bodyBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		steeringLine := extractSteeringLine(t, string(bodyBytes))
		proxiedServerURI := source.ParseHLSAttrList(steeringLine[len("#EXT-X-CONTENT-STEERING:"):])["SERVER-URI"]
		localParsed, _ := url.Parse(sess.LocalURL)
		steerURL, _ := localParsed.Parse(proxiedServerURI)

		for _, method := range []string{http.MethodGet, http.MethodHead} {
			req, err := http.NewRequestWithContext(t.Context(), method, steerURL.String(), nil)
			if err != nil {
				t.Fatal(err)
			}
			sResp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = sResp.Body.Close()
			if sResp.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("%s 429 steering status = %d, want 429", method, sResp.StatusCode)
			}
			if got := sResp.Header.Get("Retry-After"); got != "80" {
				t.Fatalf("%s 429 steering Retry-After = %q, want %q", method, got, "80")
			}
		}
	})

	t.Run("ordinary non-steered master still honors quality preference", func(t *testing.T) {
		for _, tc := range []struct {
			pref    PreferredDPI
			wantURL string
		}{
			{DPIHigh, srv.URL + "/dir/1080p.m3u8"},
			{DPILow, srv.URL + "/dir/480p.m3u8"},
		} {
			sess, err := relay.StartSession(t.Context(), StreamOptions{
				URL:                srv.URL + "/dir/ordinary.m3u8",
				HLSPreselect:       true,
				PreferredDPI:       tc.pref,
				DisableSystemProxy: true,
				Timeout:            5 * time.Second,
			})
			if err != nil {
				t.Fatalf("pref=%s: %v", tc.pref, err)
			}
			gotURL := sess.OriginalURL
			sess.Stop()
			if gotURL != tc.wantURL {
				t.Fatalf("pref=%s: OriginalURL = %q, want %q", tc.pref, gotURL, tc.wantURL)
			}
		}
	})
}
