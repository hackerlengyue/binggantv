package source

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSecMediaRedirectDestinationPolicy(t *testing.T) {
	for _, tc := range []struct {
		name        string
		initialHost string
		targetHost  string
		deny        bool
	}{
		{"loopback", "media.example.test", "127.0.0.1", true},
		{"localhost", "media.example.test", "node.localhost.", true},
		{"RFC1918", "media.example.test", "192.168.0.1", true},
		{"link local", "media.example.test", "169.254.0.10", true},
		{"metadata", "media.example.test", "169.254.169.254", true},
		{"CGNAT", "media.example.test", "100.64.0.1", true},
		{"ULA", "media.example.test", "[fd00::1]", true},
		{"multicast", "media.example.test", "224.0.0.1", true},
		{"unspecified", "media.example.test", "0.0.0.0", true},
		{"public CDN", "media.example.test", "cdn.example.test", false},
		{"loopback media", "127.0.0.1", "[::1]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := secProxyRequest(t, "http://"+tc.initialHost+"/master.m3u8")
			target := secProxyRequest(t, "http://"+tc.targetHost+"/media.ts")
			target.Header.Set("Authorization", "fixture")
			target.Header.Set("Accept", "*/*")
			client := sameOriginClientWithJar(&http.Client{}, nil, initial.URL)
			err := client.CheckRedirect(target, []*http.Request{initial})
			if tc.deny {
				if !errors.Is(err, errRestrictedMediaRedirect) {
					t.Fatalf("redirect policy returned %v", err)
				}
			} else if err != nil || target.Header.Get("Authorization") != "" || target.Header.Get("Accept") != "*/*" {
				t.Fatalf("allowed redirect returned %v with headers %v", err, target.Header)
			}
		})
	}
}

func TestSecProxyLoopbackHostSpellings(t *testing.T) {
	for _, host := range []string{"localhost.", "stream.localhost", "127.1", "2130706433", "0x7f000001", "[::ffff:127.0.0.1]", "[::1]"} {
		t.Run(host, func(t *testing.T) {
			if !isLoopbackHost(host) {
				t.Fatalf("%q should be treated as loopback", host)
			}
		})
	}
	for _, host := range []string{"localhost.example.test", "192.168.1.2", "129.0.0.1"} {
		if isLoopbackHost(host) {
			t.Fatalf("%q was treated as loopback", host)
		}
	}
}

func TestSecMediaProxyGatewayErrorsAreGeneric(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sample.ts" {
			w.Header().Set("Location", "%")
			w.WriteHeader(http.StatusFound)
		} else {
			_, _ = io.WriteString(w, "fixture")
		}
	}))
	t.Cleanup(upstream.Close)
	for _, tc := range []struct {
		path string
		code int
		body string
	}{
		{"/sample.ts?token=redaction-fixture", http.StatusBadGateway, "upstream media request failed\n"},
		{"/healthy.ts", http.StatusOK, "fixture"},
	} {
		local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), upstream.URL+tc.path, SameOriginProxyOptions{DisableSystemProxy: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stop)
		response, err := upstream.Client().Do(secProxyRequest(t, local))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != tc.code || string(body) != tc.body {
			t.Fatalf("proxy response = %d %q, %v, want %d %q", response.StatusCode, body, err, tc.code, tc.body)
		}
	}
}

func TestSameOriginProxyStreamsPlaylistRedirectToMedia(t *testing.T) {
	packet := make([]byte, 188)
	packet[0] = 0x47
	stream := bytes.Repeat(packet, (8<<20)/len(packet)+1)
	mp4 := make([]byte, (8<<20)+1)
	copy(mp4, "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	for _, tc := range []struct {
		name, contentType, wantType string
		body                        []byte
	}{
		{"typed TS", "video/mp2t", "video/mp2t", stream},
		{"untyped TS", "application/octet-stream", "video/mp2t", stream},
		{"mislabeled TS", "application/vnd.apple.mpegurl", "video/mp2t", stream},
		{"mislabeled MP4", "application/vnd.apple.mpegurl", "", mp4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/entry.m3u8" {
					http.Redirect(w, r, "/live", http.StatusFound)
					return
				}
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = w.Write(tc.body)
			}))
			defer upstream.Close()
			local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), upstream.URL+"/entry.m3u8", SameOriginProxyOptions{DisableSystemProxy: true})
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			resp, err := upstream.Client().Do(secProxyRequest(t, local))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(body, tc.body) {
				t.Fatalf("media response = HTTP %d, %d bytes, %v, want HTTP 200 and %d original bytes", resp.StatusCode, len(body), err, len(tc.body))
			}
			if got := resp.Header.Get("Content-Type"); tc.wantType != "" && got != tc.wantType {
				t.Fatalf("media Content-Type = %q, want %q", got, tc.wantType)
			}
		})
	}
}

func TestSameOriginProxyAbortsTruncatedChunkedMedia(t *testing.T) {
	payload := strings.Repeat("segment", 100)
	for _, tc := range []struct {
		name      string
		truncated bool
	}{{"complete", false}, {"truncated", true}} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "video/mp2t")
				_, _ = io.WriteString(w, payload)
				w.(http.Flusher).Flush()
				if tc.truncated {
					panic(http.ErrAbortHandler)
				}
			}))
			defer upstream.Close()
			local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), upstream.URL+"/live.ts", SameOriginProxyOptions{DisableSystemProxy: true})
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			resp, err := upstream.Client().Do(secProxyRequest(t, local))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK || resp.ContentLength != -1 || string(body) != payload ||
				(tc.truncated && !errors.Is(err, io.ErrUnexpectedEOF)) || (!tc.truncated && err != nil) {
				t.Fatalf("response = HTTP %d, length %d, %d bytes, %v", resp.StatusCode, resp.ContentLength, len(body), err)
			}
		})
	}
}

func TestSecApplyHeadersValidatesAndCanonicalizes(t *testing.T) {
	req := secProxyRequest(t, "https://media.example.test/stream")
	headers := map[string]string{
		"x-fixture":      "canonical",
		"Bad Name":       "invalid",
		"X-Bad-Value":    "invalid\x00",
		"X-Bad-Edge":     "invalid\r\n",
		"User-Agent":     "FixtureClient/1.0",
		"Content-Length": "42",
	}
	for _, name := range []string{"Transfer-Encoding", "Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authorization", "TE", "Trailer", "Upgrade"} {
		headers[name] = "ignored"
	}
	ApplyHeaders(req, headers, "invalid\r")
	if len(req.Header) != 3 || req.Header["X-Fixture"][0] != "canonical" ||
		req.Header.Get("User-Agent") != "FixtureClient/1.0" || req.Header.Get("Accept") != "*/*" {
		t.Fatalf("unexpected forwarded headers: %v", req.Header)
	}
}

func TestSecSystemProxySnapshotMixedCaseEndpoints(t *testing.T) {
	clearTestProxyEnv(t)
	t.Setenv("Http_Proxy", "http://http-proxy.example.test:8080")
	t.Setenv("Https_Proxy", "http://https-proxy.example.test:8080")
	t.Setenv("No_Proxy", "direct.example.test")
	snapshot := CaptureSystemProxySnapshot()
	t.Setenv("Https_Proxy", "http://updated-proxy.example.test:8080")
	for _, tc := range []struct {
		target string
		want   string
	}{
		{"http://media.example.test/", "http-proxy.example.test:8080"},
		{"https://media.example.test/", "https-proxy.example.test:8080"},
		{"https://direct.example.test/", ""},
		{"http://localhost./", ""},
	} {
		proxy, err := snapshot.ProxyFunc()(secProxyRequest(t, tc.target))
		got := ""
		if proxy != nil {
			got = proxy.Host
		}
		if err != nil || got != tc.want {
			t.Errorf("proxy for %s = %q, %v, want %q", tc.target, got, err, tc.want)
		}
	}
	if proxy := EffectiveSystemProxyForURL("https://media.example.test/"); !strings.Contains(proxy, "updated-proxy.example.test") {
		t.Fatalf("live policy did not see updated environment: %q", proxy)
	}
}

func secProxyRequest(t *testing.T, raw string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// TestSecPublicPlaylistCannotRegisterInternalTargets is RedTeam-06 P1 #1: a playlist served
// by a public origin must not be able to point the loopback proxy at loopback, RFC1918,
// cloud metadata or an IPv6 transition address embedding one. The rewrite fails as a whole,
// so no token for the internal URI is ever handed to a player.
func TestSecPublicPlaylistCannotRegisterInternalTargets(t *testing.T) {
	base := secProxyRequest(t, "http://media.example.test/live/master.m3u8").URL
	for _, uri := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:8080/secret",
		"http://192.168.0.1/segment.ts",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://[64:ff9b::a9fe:a9fe]/latest/meta-data/",
		"http://[2002:a9fe:a9fe::]/latest/meta-data/",
	} {
		t.Run(uri, func(t *testing.T) {
			text := "#EXTM3U\n#EXTINF:10,\nsegment-0.ts\n#EXTINF:10,\n" + uri + "\n"
			var allowed HLSProxyTargets
			allowed.RegisterRoot(base.String(), HLSVariables{})
			out, err := rewriteSameOriginProxyPlaylist(text, base, HLSVariables{}, &allowed, false)
			if !errors.Is(err, ErrHLSDisallowedURI) || out != "" {
				t.Fatalf("rewrite with %s = %q, %v; want ErrHLSDisallowedURI", uri, out, err)
			}
			if len(allowed.targets) != 1 {
				t.Fatalf("the rejected manifest published %d targets", len(allowed.targets)-1)
			}
		})
	}

	// The legitimate sibling segment of a public manifest is still rewritten and proxied.
	text := "#EXTM3U\n#EXTINF:10,\nsegment-1.ts\n"
	var allowed HLSProxyTargets
	out, err := rewriteSameOriginProxyPlaylist(text, base, HLSVariables{}, &allowed, false)
	if err != nil || !strings.Contains(out, "/p/") || len(allowed.targets) != 1 {
		t.Fatalf("public manifest rewrite = %q, %v; want a rewritten segment", out, err)
	}
}

// TestSecInternalPlaylistKeepsLocalSegments pins the exception the rule is scoped to: a
// stream the user configured on a local origin may still reference its own local segments.
func TestSecInternalPlaylistKeepsLocalSegments(t *testing.T) {
	text := "#EXTM3U\n#EXTINF:10,\nhttp://127.0.0.1:8090/segment-1.ts\n"
	base := secProxyRequest(t, "http://127.0.0.1:8090/index.m3u8").URL
	var allowed HLSProxyTargets
	out, err := rewriteSameOriginProxyPlaylist(text, base, HLSVariables{}, &allowed, true)
	if err != nil || !strings.Contains(out, "/p/") || len(allowed.targets) != 1 {
		t.Fatalf("local manifest rewrite = %q, %v; want its own local segment proxied", out, err)
	}
}

func TestSecPublicPlaylistGzipDecodedSizeLimit(t *testing.T) {
	const manifest = "#EXTM3U\n#EXTINF:10,\nsegment.ts\n"
	for _, tc := range []struct {
		name   string
		path   string
		size   int
		status int
	}{
		{"known playlist at limit", "/index.m3u8", 8 << 20, http.StatusOK},
		{"known playlist over limit", "/index.m3u8", (8 << 20) + 1, http.StatusBadGateway},
		{"sniffed playlist over limit", "/media", (8 << 20) + 1, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire bytes.Buffer
			gz := gzip.NewWriter(&wire)
			if _, err := io.WriteString(gz, manifest+strings.Repeat(" ", tc.size-len(manifest))); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Encoding", "gzip")
				_, _ = w.Write(wire.Bytes())
			}))
			defer upstream.Close()
			local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), "http://203.0.113.10"+tc.path, SameOriginProxyOptions{
				ProxyURL: upstream.URL,
				Headers:  map[string]string{"Accept-Encoding": "gzip"},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			resp, err := upstream.Client().Get(local)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			want := "/p/"
			if tc.status == http.StatusBadGateway {
				want = "upstream HLS playlist exceeds size limit"
			}
			if err != nil || resp.StatusCode != tc.status || !bytes.Contains(body, []byte(want)) {
				t.Fatalf("proxy response = %d %q, %v; want %d containing %q", resp.StatusCode, body[:min(len(body), 128)], err, tc.status, want)
			}
		})
	}
}

// TestSecRestrictedMediaHostHardening is RedTeam-06 P1 #2: metadata hostnames and IPv6
// transition addresses that embed an internal IPv4 must be treated as restricted.
func TestSecRestrictedMediaHostHardening(t *testing.T) {
	for _, host := range []string{
		"metadata.google.internal",
		"metadata.goog",
		"METADATA.GOOGLE.INTERNAL.",
		"metadata.azure.internal",
		"instance-data",
		"[64:ff9b::a9fe:a9fe]",
		"[64:ff9b::7f00:1]",
		"[64:ff9b:1::a00:1]",
		"[2002:a9fe:a9fe::]",
		"[2002:7f00:1::]",
		"[::ffff:127.0.0.1]",
		"[fd00::1]",
		"100.64.0.1",
		"169.254.169.254",
	} {
		if !isRestrictedMediaTarget(host) {
			t.Errorf("isRestrictedMediaTarget(%q) = false, want restricted", host)
		}
	}
	for _, host := range []string{
		"media.example.test",
		"cdn.example.test",
		"203.0.113.10",
		"[2606:4700:4700::1111]",
		"[64:ff9b::808:808]", // NAT64 of 8.8.8.8 stays public
		"[2002:808:808::]",   // 6to4 of 8.8.8.8 stays public
	} {
		if isRestrictedMediaTarget(host) {
			t.Errorf("isRestrictedMediaTarget(%q) = true, want public", host)
		}
	}
}

func TestRestrictedMediaHostIPv4Translated(t *testing.T) {
	for _, host := range []string{
		"::ffff:0:127.0.0.1",
		"::ffff:0:169.254.169.254",
		"::ffff:0:10.0.0.1",
		"[::FFFF:0:a00:1%test-if]",
	} {
		if !IsRestrictedMediaHost(host) {
			t.Errorf("IsRestrictedMediaHost(%q) = false, want restricted", host)
		}
	}
	if host := "::ffff:0:8.8.8.8"; IsRestrictedMediaHost(host) {
		t.Errorf("IsRestrictedMediaHost(%q) = true, want public", host)
	}
}

// TestSecRestrictedDialGuardRejectsInternalResolution is RedTeam-06 P1 #2: a public origin
// whose hostname resolves to loopback (DNS rebinding) is refused before connecting, and so
// is a literal internal address.
func TestSecRestrictedDialGuardRejectsInternalResolution(t *testing.T) {
	client := withRestrictedDialGuard(&http.Client{Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("dial must not happen")
		},
	}})
	for _, target := range []string{"http://127.0.0.1:9/", "http://169.254.169.254/", "http://metadata.google.internal/"} {
		resp, err := client.Do(secProxyRequest(t, target))
		if resp != nil {
			resp.Body.Close()
		}
		if !errors.Is(err, errRestrictedMediaDial) {
			t.Errorf("GET %s = %v, want errRestrictedMediaDial", target, err)
		}
	}

	dnsErr := &net.DNSError{IsNotFound: true}
	dialErr := errors.New("fixture dial error")
	for _, tc := range []struct {
		name     string
		answers  []netip.Addr
		dnsErr   error
		want     error
		wantDial []string
	}{
		{"restricted answer", []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil, errRestrictedMediaDial, nil},
		{"mixed answers", []netip.Addr{netip.MustParseAddr("203.0.113.10"), netip.MustParseAddr("10.0.0.1")}, nil, errRestrictedMediaDial, nil},
		{"empty answers", nil, nil, errRestrictedMediaDial, nil},
		{"lookup failed", nil, dnsErr, dnsErr, nil},
		{"eligible answers", []netip.Addr{netip.MustParseAddr("203.0.113.10"), netip.MustParseAddr("2606:4700:4700::1111")}, nil, dialErr, []string{"203.0.113.10:80", "[2606:4700:4700::1111]:80"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dialed []string
			guarded := dialRestrictedMediaGuard(func(_ context.Context, _, addr string) (net.Conn, error) {
				dialed = append(dialed, addr)
				return nil, dialErr
			}, func(_ context.Context, network, host string) ([]netip.Addr, error) {
				if network != "ip" || host != "media.example.test." {
					t.Errorf("lookup = %s %s, want ip media.example.test.", network, host)
				}
				return tc.answers, tc.dnsErr
			})
			_, err := guarded(t.Context(), "tcp", "media.example.test.:80")
			if !errors.Is(err, tc.want) || !slices.Equal(dialed, tc.wantDial) {
				t.Fatalf("dial = %v, error %v; want %v, error %v", dialed, err, tc.wantDial, tc.want)
			}
		})
	}
}

func TestSecRestrictedDialGuardUsesOneProxyDecision(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Hostname() != "media.example.test" {
			t.Errorf("forwarded host = %q", r.URL.Hostname())
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	proxyURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	client := withRestrictedDialGuard(&http.Client{Transport: &http.Transport{
		Proxy: func(*http.Request) (*url.URL, error) {
			calls++
			if calls == 1 {
				return proxyURL, nil
			}
			return nil, errors.New("proxy route changed")
		},
	}})
	defer client.CloseIdleConnections()
	resp, err := client.Do(secProxyRequest(t, "http://media.example.test/"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || calls != 1 {
		t.Fatalf("status = %d, proxy decisions = %d; want 204 and one decision", resp.StatusCode, calls)
	}
}

func TestSecRestrictedDialGuardKeepsCustomRoundTripper(t *testing.T) {
	client := &http.Client{Transport: secProxyRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("fixture")
	})}
	if got := withRestrictedDialGuard(client); got != client {
		t.Fatal("a custom round tripper must be left untouched: it has no dialer to guard")
	}
	if got := withRestrictedDialGuard(nil); got != nil {
		t.Fatal("nil client must stay nil")
	}
}

type secProxyRoundTripFunc func(*http.Request) (*http.Response, error)

func (f secProxyRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestSameOriginClientDropsHostOnSchemeRelativeRedirect(t *testing.T) {
	client := SameOriginClient(&http.Client{})
	if client.CheckRedirect == nil {
		t.Fatal("SameOriginClient returned no redirect policy")
	}
	origin := httptest.NewRequest(http.MethodGet, "https://origin.example.test/start", nil)
	redirect := httptest.NewRequest(http.MethodGet, "https://other.example.test/next", nil)
	redirect.Host = "virtual.example.test"
	redirect.Header.Set("Host", "virtual.example.test")
	if err := client.CheckRedirect(redirect, []*http.Request{origin}); err != nil {
		t.Fatalf("CheckRedirect: %v", err)
	}
	if redirect.Host != "" {
		t.Fatalf("cross-origin redirect kept Host override %q", redirect.Host)
	}
	if value := redirect.Header.Get("Host"); value != "" {
		t.Fatalf("cross-origin redirect kept Host header %q", value)
	}

	// A same-origin hop must keep the caller's virtual host.
	same := httptest.NewRequest(http.MethodGet, "https://origin.example.test/next", nil)
	same.Host = "virtual.example.test"
	same.Header.Set("Host", "virtual.example.test")
	if err := client.CheckRedirect(same, []*http.Request{origin}); err != nil {
		t.Fatalf("CheckRedirect same origin: %v", err)
	}
	if same.Host != "virtual.example.test" {
		t.Fatalf("same-origin redirect lost Host override %q", same.Host)
	}
}

// TestSameOriginClientRestoresHostOnAbsoluteSameOriginRedirect is the P2-3
// regression: net/http only carries req.Host across relative Location values,
// so an absolute same-origin hop would otherwise send the URL host instead of
// the caller's virtual-host override.
func TestSameOriginClientRestoresHostOnAbsoluteSameOriginRedirect(t *testing.T) {
	client := SameOriginClient(&http.Client{})
	origin := httptest.NewRequest(http.MethodGet, "https://origin.example.test/start", nil)
	origin.Host = "virtual.example.test"

	redirect := httptest.NewRequest(http.MethodGet, "https://origin.example.test/next", nil)
	redirect.Host = ""
	if err := client.CheckRedirect(redirect, []*http.Request{origin}); err != nil {
		t.Fatalf("CheckRedirect: %v", err)
	}
	if redirect.Host != "virtual.example.test" {
		t.Fatalf("same-origin absolute redirect lost Host override: %q", redirect.Host)
	}

	cross := httptest.NewRequest(http.MethodGet, "https://other.example.test/next", nil)
	cross.Host = "virtual.example.test"
	if err := client.CheckRedirect(cross, []*http.Request{origin}); err != nil {
		t.Fatalf("CheckRedirect cross origin: %v", err)
	}
	if cross.Host != "" {
		t.Fatalf("cross-origin redirect kept Host override %q", cross.Host)
	}
}

// TestSameOriginProxyRejectsDASHandSDPManifests pins Wave-7 HB-2: this proxy
// can only rewrite HLS, so a DASH manifest or SDP session description must
// fail closed instead of handing the player unproxied media URLs. A manifest
// may hide its root behind a comment, a DOCTYPE, or a namespace prefix, and a
// read boundary may split the preamble from the root; all of those must still
// be detected. Ordinary binary segments, including a 206 slice, still pass
// through untouched, and HEAD mirrors the GET rejection.
func TestSameOriginProxyRejectsDASHandSDPManifests(t *testing.T) {
	const mpd = `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011"><Period/></MPD>`
	const sdp = "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\ns=stream\r\n"
	segment := make([]byte, 512)
	for _, off := range []int{0, 188, 376} {
		segment[off] = 0x47
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.mpd":
			w.Header().Set("Content-Type", "application/dash+xml")
			_, _ = io.WriteString(w, mpd)
		case "/extensionless-dash":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, mpd)
		case "/commented-dash":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, `<!-- leading comment --><MPD xmlns="urn:mpeg:dash:schema:mpd:2011"><Period/></MPD>`)
		case "/doctype-dash":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, `<!DOCTYPE MPD [<!ENTITY x "y">]><MPD><Period/></MPD>`)
		case "/prefixed-dash":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, `<dash:MPD xmlns:dash="urn:mpeg:dash:schema:mpd:2011"><dash:Period/></dash:MPD>`)
		case "/chunked-dash":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, "                ")
			_, _ = io.WriteString(w, "<")
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			time.Sleep(20 * time.Millisecond)
			_, _ = io.WriteString(w, `MPD xmlns="urn:mpeg:dash:schema:mpd:2011"><Period/></MPD>`)
		case "/typed-dash":
			w.Header().Set("Content-Type", "application/dash+xml")
			_, _ = io.WriteString(w, mpd)
		case "/typed-sdp":
			w.Header().Set("Content-Type", "application/sdp")
			_, _ = io.WriteString(w, sdp)
		case "/session.sdp":
			w.Header().Set("Content-Type", "application/sdp")
			_, _ = io.WriteString(w, sdp)
		case "/extensionless-sdp":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, sdp)
		case "/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:1,\nsegment.ts\n")
		case "/segment.ts":
			w.Header().Set("Content-Type", "video/mp2t")
			http.ServeContent(w, r, "segment.ts", time.Time{}, bytes.NewReader(segment))
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	do := func(t *testing.T, method, path, rangeHeader string) (*http.Response, []byte) {
		t.Helper()
		local, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), upstream.URL+path, SameOriginProxyOptions{DisableSystemProxy: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stop)
		req := secProxyRequest(t, local)
		req.Method = method
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}
		resp, err := upstream.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, body
	}
	get := func(t *testing.T, path, rangeHeader string) (*http.Response, []byte) {
		t.Helper()
		return do(t, http.MethodGet, path, rangeHeader)
	}
	head := func(t *testing.T, path string) (*http.Response, []byte) {
		t.Helper()
		return do(t, http.MethodHead, path, "")
	}

	for _, tc := range []struct{ name, path, message string }{
		{"dash extension", "/manifest.mpd", "not supported"},
		{"extensionless dash", "/extensionless-dash", "not supported"},
		{"commented dash", "/commented-dash", "not supported"},
		{"doctype dash", "/doctype-dash", "not supported"},
		{"prefixed dash", "/prefixed-dash", "not supported"},
		{"chunked preamble dash", "/chunked-dash", "not supported"},
		{"sdp extension", "/session.sdp", "not supported"},
		{"extensionless sdp", "/extensionless-sdp", "not supported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := get(t, tc.path, "")
			if resp.StatusCode != http.StatusBadGateway || !bytes.Contains(body, []byte(tc.message)) {
				t.Fatalf("%s = HTTP %d %q; want 502 %q", tc.name, resp.StatusCode, body, tc.message)
			}
		})
	}

	// HEAD probes mirror the GET rejection instead of answering 200 with
	// headers that promise a body the GET path would never forward.
	for _, tc := range []struct{ name, path string }{
		{"head dash extension", "/manifest.mpd"},
		{"head sdp extension", "/session.sdp"},
		{"head typed dash", "/typed-dash"},
		{"head typed sdp", "/typed-sdp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, _ := head(t, tc.path)
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("%s = HTTP %d; want 502", tc.name, resp.StatusCode)
			}
		})
	}

	if resp, _ := head(t, "/segment.ts"); resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD of a binary segment = HTTP %d; want 200", resp.StatusCode)
	}
	resp, body := get(t, "/index.m3u8", "")
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("/p/")) || bytes.Contains(body, []byte("segment.ts\n")) {
		t.Fatalf("HLS rewrite regressed: HTTP %d %q", resp.StatusCode, body)
	}
	resp, body = get(t, "/segment.ts", "bytes=0-187")
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, segment[:188]) || resp.Header.Get("Content-Range") == "" {
		t.Fatalf("binary 206 regressed: HTTP %d, %d bytes", resp.StatusCode, len(body))
	}
}
