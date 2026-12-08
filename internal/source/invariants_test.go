package source

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"binggantv/internal/model"
)

func TestInvariantRestrictedHostEncodingOracle(t *testing.T) {
	restricted := []struct {
		label string
		host  string
	}{
		{"loopback-v4", "127.0.0.1"},
		{"loopback-v6", "::1"},
		{"ipv4-mapped-loopback", "::ffff:127.0.0.1"},
		{"ipv4-mapped-private", "::ffff:10.0.0.1"},
		{"ipv4-mapped-metadata", "::ffff:169.254.169.254"},
		{"siit-loopback", "::ffff:0:127.0.0.1"},
		{"nat64-wellknown-loopback", "64:ff9b::127.0.0.1"},
		{"nat64-local-private", "64:ff9b:1::10.0.0.1"},
		{"6to4-loopback", "2002:7f00:0001::1"},
		{"6to4-metadata", "2002:a9fe:a9fe::1"},
		{"teredo-loopback", "2001:0000:0000:0000:0000:ffff:80ff:fffe"},
		{"isatap-loopback", "2001:db8::5efe:127.0.0.1"},
		{"isatap-private", "fe80::5efe:10.0.0.1"},
		{"zoned-link-local", "fe80::1%eth0"},
		{"localhost-fqdn-dot", "localhost."},
		{"localhost-upper", "LOCALHOST"},
		{"localhost-subdomain", "api.localhost"},
		{"idna-trailing-dot", "localhost.\u3002"},
	}
	for _, tc := range restricted {
		if !isRestrictedMediaTarget(tc.host) {
			t.Errorf("%s (%q): isRestrictedMediaTarget = false, want true", tc.label, tc.host)
		}
	}

	public := []string{
		"1.1.1.1",
		"8.8.8.8",
		"2606:4700:4700::1111",
		"cdn.example.com",
		"cdn.example.com.",
	}
	for _, host := range public {
		if isRestrictedMediaTarget(host) {
			t.Errorf("public host %q: isRestrictedMediaTarget = true, want false", host)
		}
	}
}

func TestInvariantNoProxyFQDNDotAndCaseInvariance(t *testing.T) {
	cases := []struct {
		noProxy string
		hosts   []string
		bypass  bool
	}{
		{
			noProxy: "Example.COM., .Internal.Local.",
			hosts: []string{
				"example.com",
				"EXAMPLE.COM",
				"example.com.",
				"sub.example.com",
				"SUB.EXAMPLE.COM.",
				"svc.internal.local",
				"SVC.INTERNAL.LOCAL.",
			},
			bypass: true,
		},
		{
			noProxy: "example.com",
			hosts: []string{
				"notexample.com",
				"example.com.evil.test",
			},
			bypass: false,
		},
	}
	for _, tc := range cases {
		for _, host := range tc.hosts {
			req, err := http.NewRequest(http.MethodGet, "https://"+host+"/", nil)
			if err != nil {
				t.Fatalf("NewRequest(%q) failed: %v", host, err)
			}
			proxy, err := proxyFromEnvironment(req, func(string) string { return "http://proxy.example:80" }, tc.noProxy)
			if err != nil || (proxy == nil) != tc.bypass {
				t.Errorf("proxyFromEnvironment(%q, NO_PROXY=%q) = (%v, %v), want bypass=%v", host, tc.noProxy, proxy, err, tc.bypass)
			}
		}
	}
}

func TestInvariantOriginScopedCredentialAndErrorRedaction(t *testing.T) {
	// 1. StripCredentialHeaders removes auth/cookie/token/referer headers while keeping safe ones.
	headers := map[string]string{
		"Authorization": "Bearer secret-auth-token",
		"Cookie":        "sid=secret-cookie-val",
		"Referer":       "https://portal.example.com/secret-ref",
		"X-Api-Key":     "secret-api-key",
		"User-Agent":    "Kankan/1.0",
		"Accept":        "*/*",
	}
	stripped := StripCredentialHeaders(headers)
	for k, v := range stripped {
		if strings.Contains(v, "secret-") {
			t.Fatalf("StripCredentialHeaders leaked credential header %q: %q", k, v)
		}
	}
	if stripped["User-Agent"] != "Kankan/1.0" || stripped["Accept"] != "*/*" {
		t.Fatalf("StripCredentialHeaders dropped safe headers: %v", stripped)
	}

	// 2. ScrubURLError never leaks userinfo or sensitive query parameters in wrapped error trees.
	secretURL := "https://alice:TopSecretPass@panel.example.com/player_api.php?username=alice&password=TopSecretPass&token=SecretTok123"
	rawErr := fmt.Errorf("fetch failed: %w", &url.Error{Op: "Get", URL: secretURL, Err: errors.New("connection reset")})
	scrubbed := ScrubURLError(rawErr)
	msg := scrubbed.Error()
	for _, secret := range []string{"TopSecretPass", "SecretTok123"} {
		if strings.Contains(msg, secret) {
			t.Fatalf("ScrubURLError leaked %q in %q", secret, msg)
		}
	}

	// 3. Cross-origin Xtream route loses portal credentials & Referer on SnapshotChannelWithSource.
	cfg := &model.Config{
		ID:        "xt1",
		Type:      model.ConfigTypeXtream,
		RemoteURL: "https://portal.example.com:8443",
		Username:  "alice",
		Password:  "TopSecretPass",
		Headers: map[string]string{
			"User-Agent":    "Kankan/1.0",
			"Referer":       "https://portal.example.com:8443/ref",
			"Authorization": "Bearer secret-jwt",
			"Cookie":        "sid=secret-cookie",
		},
	}
	crossOriginCh := model.Channel{
		model.KeyName: "External CDN",
		model.KeyURL:  "https://other-cdn.example.net/live/1.m3u8",
	}
	snap := SnapshotChannelWithSource(crossOriginCh, cfg)
	if snap[model.KeyHTTPReferrer] != "" {
		t.Fatalf("cross-origin snapshot kept Referer: %q", snap[model.KeyHTTPReferrer])
	}
	if strings.Contains(snap[model.KeyHTTPHeader], "secret-") {
		t.Fatalf("cross-origin snapshot leaked portal credentials in http-header: %q", snap[model.KeyHTTPHeader])
	}
	if snap[model.KeyHTTPUserAgent] != "Kankan/1.0" {
		t.Fatalf("cross-origin snapshot lost safe User-Agent: %q", snap[model.KeyHTTPUserAgent])
	}
}

func TestInvariantSnapshotChannelKeyMatchesRecomputeKey(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 1208))

	configTypes := []model.ConfigType{
		model.ConfigTypeRemote,
		model.ConfigTypeXtream,
		model.ConfigTypeStalker,
		model.ConfigTypeMerge,
	}
	headerSets := []map[string]string{
		nil,
		{"User-Agent": "CfgUA/1.0"},
		{"User-Agent": "", "Referer": "http://portal.example.com:8080/"},
		{"User-Agent": "CfgUA/2.0", "Referer": "", "Cookie": "sid=abc", "X-Custom": "1"},
		{"Authorization": "Bearer tok", "X-Token": "", "Accept": "*/*"},
	}
	rawHeaders := []string{
		"",
		"X-Ch: 1",
		"User-Agent: ChUA/1.0\nCookie: c=1",
		"User-Agent:\nReferer:",
		"X-Token=abc;flag",
	}

	for trial := range 200 {
		var cfg *model.Config
		if trial%10 != 0 {
			ct := configTypes[rng.IntN(len(configTypes))]
			cfg = &model.Config{
				ID:        fmt.Sprintf("cfg-%d", trial),
				Type:      ct,
				RemoteURL: "http://portal.example.com:8080",
				Username:  "user1",
				Password:  "00:1a:79:aa:bb:cc",
				Headers:   headerSets[rng.IntN(len(headerSets))],
			}
			if rng.IntN(4) == 0 {
				cfg.RemoteURL = ""
			}
		}

		ch := model.Channel{
			model.KeyName: fmt.Sprintf("Channel %d", rng.IntN(50)),
		}
		if rng.IntN(2) == 0 {
			ch[model.KeyURL] = "http://portal.example.com:8080/live/user1/pass/10.ts"
		} else {
			ch[model.KeyURL] = "https://thirdparty.example.net/live/10.m3u8"
		}
		if rng.IntN(3) == 0 {
			ch[model.KeyStalkerCmd] = "ffmpeg http://portal.example.com/ch/1"
			if rng.IntN(2) == 0 {
				ch[model.KeyStalkerPortal] = "http://portal.example.com:8080"
			}
			if rng.IntN(2) == 0 {
				ch[model.KeyStalkerMAC] = "00:1A:79:AA:BB:CC"
			}
		}
		if rng.IntN(4) == 0 {
			ch[model.KeyIsFusion] = "1"
			ch[model.KeyFusionVideo] = "http://portal.example.com:8080/v.m3u8"
			ch[model.KeyFusionAudio] = "http://portal.example.com:8080/a.m3u8"
		}
		if h := rawHeaders[rng.IntN(len(rawHeaders))]; h != "" {
			ch[model.KeyHTTPHeader] = h
		}
		if rng.IntN(3) == 0 {
			ch[model.KeyHTTPUserAgent] = "ChDirectUA"
		}
		if rng.IntN(4) == 0 {
			ch[model.KeyHTTPUserAgentLiteral] = "1"
		}
		if rng.IntN(3) == 0 {
			ch[model.KeyHTTPReferrer] = "https://ref.example.com/"
		}
		if rng.IntN(2) == 0 {
			ch[model.KeyChannelKey] = "stale-legacy-key"
		}
		if rng.IntN(2) == 0 {
			ch.SetSubChannels([]model.Channel{
				{model.KeyName: "Sub1", model.KeyURL: "http://sub.example.com/1.m3u8"},
			})
		}

		beforeClone := ch.Clone()
		got := SnapshotChannelKeyWithSource(ch, cfg)
		want := SnapshotChannelWithSource(ch, cfg).RecomputeKey()
		if got != want {
			t.Fatalf("trial %d: SnapshotChannelKeyWithSource = %q, want %q\nch=%v\ncfg=%+v", trial, got, want, ch, cfg)
		}
		// Must not mutate ch.
		if len(ch) != len(beforeClone) {
			t.Fatalf("trial %d: SnapshotChannelKeyWithSource mutated ch len %d -> %d", trial, len(beforeClone), len(ch))
		}
		for k, v := range beforeClone {
			if ch[k] != v {
				t.Fatalf("trial %d: SnapshotChannelKeyWithSource mutated ch[%q]: %q -> %q", trial, k, v, ch[k])
			}
		}
	}
}

func TestInvariantHLSProxyRewriteSafety(t *testing.T) {
	// 1. Differential oracle: hasHLSUnquotedURI must match the original regex on diverse inputs.
	origRe := regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_-])(URI|SERVER-URI)[ \t]*=`)
	attrInputs := []string{
		"",
		"BANDWIDTH=1280000,RESOLUTION=1280x720",
		"URI=http://evil.example/a.m3u8",
		"uri = http://evil.example/a.m3u8",
		"SERVER-URI\t=http://evil.example/a.m3u8",
		"MYURI=123",
		"FOO_URI=123",
		"FOO-URI=123",
		"X=1,URI=unquoted",
		"X=1,SERVER-URI=unquoted",
		"NOT-SERVER-URI=1",
		"METHOD=AES-128,IV=0x1234",
	}
	for _, s := range attrInputs {
		if got, want := hasHLSUnquotedURI(s), origRe.MatchString(s); got != want {
			t.Errorf("hasHLSUnquotedURI(%q) = %v, want %v", s, got, want)
		}
	}

	// 2. Differential oracle: findHLSAttr matches ParseHLSAttrList for all keys.
	attrLists := []string{
		`METHOD=AES-128,URI="https://k.example/1.key",KEYFORMAT="identity"`,
		`TYPE=AUDIO,GROUP-ID="aud",NAME="English",URI="audio.m3u8"`,
		`BANDWIDTH= 1280000, CODECS= "avc1.4d401f,mp4a.40.2", URI = "v.m3u8"`,
		`X="a\"b,c", Y=yes, URI="u1", uri="u2"`,
	}
	for _, s := range attrLists {
		parsed := ParseHLSAttrList(s)
		for k, want := range parsed {
			if got := findHLSAttr(s, k); got != want {
				t.Errorf("findHLSAttr(%q, %q) = %q, want %q", s, k, got, want)
			}
		}
		if got := findHLSAttr(s, "NONEXISTENT"); got != "" {
			t.Errorf("findHLSAttr(%q, NONEXISTENT) = %q, want empty", s, got)
		}
	}

	// 3. Disallowed schemes and forbidden control separators are rejected.
	baseURL, _ := url.Parse("https://cdn.example.com/live/index.m3u8")
	badManifests := []string{
		"#EXTM3U\n#EXTINF:6,\nfile:///etc/passwd\n",
		"#EXTM3U\n#EXT-X-MAP:URI=unquoted.mp4\n",
		"#EXTM3U\n#EXTINF:6,\x00seg.ts\n",
		"#EXTM3U\n#EXTINF:6,\vseg.ts\n",
	}
	for _, m := range badManifests {
		_, err := RewriteProxyHLSPlaylistWithVariablesBounded(m, baseURL, HLSVariables{}, 0, func(absURL, ext string, _ HLSVariables) string {
			return "/hls/tok" + ext
		})
		if !errors.Is(err, ErrHLSDisallowedURI) {
			t.Errorf("manifest %q: err = %v, want ErrHLSDisallowedURI", m, err)
		}
	}
}

func TestInvariantStalkerBoundedPaginationMidExpiryRecovery(t *testing.T) {
	// Epoch 1 has 3 items across 3 pages (ids 101, 102, 103), but its token expires on page 2.
	// Epoch 2 (after re-handshake) has a SHORTER catalog of 2 items (ids 201, 202).
	// Invariant: pagination MUST discard Epoch 1's partial page 1 and return a single-epoch
	// coherent catalog [201, 202] (never stitched [101, 202] or stale Epoch 1 categories).
	var epoch atomic.Int32
	epoch.Store(1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		action := q.Get("action")
		typ := q.Get("type")
		tok := q.Get("token")
		w.Header().Set("Content-Type", "application/json")

		switch {
		case typ == "stb" && action == "handshake":
			cur := epoch.Add(1)
			_, _ = fmt.Fprintf(w, `{"js":{"token":"tok-epoch-%d"}}`, cur)
		case typ == "stb" && action == "get_profile":
			_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
		case typ == "vod" && action == "get_categories":
			if tok == "tok-epoch-1" {
				_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"OldCat"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"NewCat"}]}`))
			}
		case typ == "vod" && action == "get_ordered_list":
			page := q.Get("p")
			if tok == "tok-epoch-1" {
				if page == "1" {
					_, _ = w.Write([]byte(`{"js":{"total_items":3,"max_page_items":1,"data":[{"id":"101","name":"Old Movie 1","cmd":"/media/101.mpg","category_id":"1"}]}}`))
					return
				}
				// Expire mid-pagination on page 2!
				_, _ = w.Write([]byte(`{"js":"Authorization failed."}`))
				return
			}
			// Recovered Epoch 2 has a shorter 2-item catalog.
			switch page {
			case "1":
				_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":1,"data":[{"id":"201","name":"New Movie 1","cmd":"/media/201.mpg","category_id":"1"}]}}`))
			case "2":
				_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":1,"data":[{"id":"202","name":"New Movie 2","cmd":"/media/202.mpg","category_id":"1"}]}}`))
			default:
				_, _ = w.Write([]byte(`{"js":{"total_items":2,"max_page_items":1,"data":[]}}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := &StalkerClient{
		PortalURL: srv.URL + "/portal.php",
		MAC:       "00:1A:79:11:22:33",
		Client:    srv.Client(),
	}
	client.SeedSession(srv.URL+"/portal.php", "tok-epoch-1")

	res, err := client.FetchVOD(context.Background())
	if err != nil {
		t.Fatalf("FetchVOD failed: %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("got %d items, want 2 (single-epoch Epoch 2 catalog): %+v", len(res.Items), res.Items)
	}
	if res.Items[0][model.KeyStreamID] != "201" || res.Items[1][model.KeyStreamID] != "202" {
		t.Fatalf("got stream IDs [%q, %q], want [201, 202] (no cross-epoch stitching)",
			res.Items[0][model.KeyStreamID], res.Items[1][model.KeyStreamID])
	}
	for i, ch := range res.Items {
		if ch.Group() != "NewCat" {
			t.Fatalf("item %d group = %q, want NewCat (reloaded for recovered epoch)", i, ch.Group())
		}
	}
}

func TestInvariant_XtreamNumericIDsFloatAndExponent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "get_live_categories":
			_, _ = w.Write([]byte(`[{"category_id":7,"category_name":"Sports"},{"category_id":10000000000000000,"category_name":"BigCat"}]`))
		case "get_live_streams":
			_, _ = w.Write([]byte(`[{"num":1,"name":"Sports HD","stream_id":1000.0,"category_id":7e0},{"num":2,"name":"Big HD","stream_id":1e16,"category_id":1e16}]`))
		default:
			_, _ = w.Write([]byte(`{"user_info":{"auth":1,"status":"Active"},"server_info":{"url":"` + r.Host + `"}}`))
		}
	}))
	defer srv.Close()

	client := &XtreamClient{
		ServerURL:    srv.URL,
		Username:     "u",
		Password:     "p",
		Client:       srv.Client(),
		OutputFormat: "m3u8",
	}
	res, err := client.FetchLive(context.Background())
	if err != nil {
		t.Fatalf("FetchLive failed: %v", err)
	}
	if len(res.Channels) != 2 {
		t.Fatalf("got %d channels, want 2", len(res.Channels))
	}
	ch := res.Channels[0]
	if !strings.HasSuffix(ch.URL(), "/1000.m3u8") {
		t.Fatalf("stream URL = %q, expected normalized /1000.m3u8", ch.URL())
	}
	if ch.Group() != "Sports" {
		t.Fatalf("group = %q, want Sports (category_id 7e0 must normalize to 7)", ch.Group())
	}
	ch2 := res.Channels[1]
	if !strings.HasSuffix(ch2.URL(), "/10000000000000000.m3u8") {
		t.Fatalf("stream URL 2 = %q, expected normalized /10000000000000000.m3u8", ch2.URL())
	}
	if ch2.Group() != "BigCat" {
		t.Fatalf("group 2 = %q, want BigCat (category_id 1e16 must normalize to 10000000000000000)", ch2.Group())
	}
}
