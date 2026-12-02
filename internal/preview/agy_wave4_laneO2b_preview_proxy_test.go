package preview

import (
	"context"
	"encoding/json"
	"errors"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"binggantv/internal/source"
)

// AGY Wave-4 Lane O2B: the preview loopback proxy must apply the same field
// policy as the direct FFmpeg argv path. source.ApplyHeaders replays the
// configured map verbatim, so hop-by-hop fields a Connection header nominates
// leaked upstream, a direct grab's sanitized fallback retry passed the original
// malformed map and failed proxy startup, and User-Agent precedence/whitespace
// resolution diverged between the two paths.

// grabWithFetchShim runs a full grab through a shim that behaves like a player:
// it fetches the -i target (the loopback proxy on the proxied path), honours the
// -user_agent/-headers argv, and then writes the sample frame. The recorded
// argv lets a test prove which path the grab actually took.
func grabWithFetchShim(t *testing.T, req ThumbnailRequest) ([]string, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sample.jpg"), makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 12, G: 90, B: 180, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KANKAN_PREVIEW_TEST_DIR", dir)
	shim := fakePreviewFFmpeg(t, "fetch")
	mgr := NewManager(filepath.Join(dir, "thumbs"), shim, 1, 5*time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()
	_, _, err := mgr.grabFrameSync(context.Background(), shim, req)
	raw, readErr := os.ReadFile(filepath.Join(dir, "argv"))
	if readErr != nil {
		if err != nil {
			return nil, err
		}
		t.Fatalf("FFmpeg argv was not recorded: %v", readErr)
	}
	return strings.Split(string(raw), "\x00"), err
}

// grabWithFailRecords runs a grab through a shim that records every invocation
// and exits nonzero, returning all recorded argvs and the final grab error.
func grabWithFailRecords(t *testing.T, req ThumbnailRequest) ([][]string, error) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("KANKAN_PREVIEW_TEST_DIR", dir)
	shim := fakePreviewFFmpeg(t, "appendfail")
	mgr := NewManager(filepath.Join(dir, "thumbs"), shim, 1, 5*time.Second)
	t.Cleanup(mgr.CancelAll)
	mgr.WaitDiskIndexReady()
	_, _, err := mgr.grabFrameSync(context.Background(), shim, req)
	raw, readErr := os.ReadFile(filepath.Join(dir, "argv.json"))
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) {
			return nil, err
		}
		t.Fatalf("read recorded argv: %v", readErr)
	}
	var records [][]string
	if err := json.Unmarshal(raw, &records); err != nil {
		t.Fatalf("decode recorded argv: %v", err)
	}
	return records, err
}

// fetchPreviewProxyUpstream starts the production loopback proxy with opts and
// fetches its root target once, returning the headers the upstream origin saw.
func fetchPreviewProxyUpstream(t *testing.T, opts source.SameOriginProxyOptions) (http.Header, error) {
	t.Helper()
	upstream := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case upstream <- r.Header.Clone():
		default:
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n")
	}))
	defer srv.Close()

	opts.DisableSystemProxy = true
	localURL, stop, err := source.StartSameOriginHTTPProxyWithOptions(t.Context(), srv.URL+"/live.m3u8", opts)
	if err != nil {
		return nil, err
	}
	defer stop()

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(localURL)
	if err != nil {
		return nil, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	select {
	case headers := <-upstream:
		return headers, nil
	default:
		return nil, errors.New("preview proxy never reached the upstream origin")
	}
}

// TestAGYWave4LaneO2BProxyDropsConnectionNominatedFields drives the real grab
// path, including the real loopback proxy and a real upstream origin. A
// Connection header nominates X-Hop, User-Agent, and Referer as hop-by-hop for
// this hop (RFC 9110 §7.6.1): none of them may reach upstream, even though the
// dedicated Referer/UserAgent options and the header map spell them out.
func TestAGYWave4LaneO2BProxyDropsConnectionNominatedFields(t *testing.T) {
	upstream := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case upstream <- r.Header.Clone():
		default:
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n")
	}))
	defer srv.Close()

	argv, err := grabWithFetchShim(t, ThumbnailRequest{
		StreamURL: srv.URL + "/live.m3u8",
		Headers: map[string]string{
			"Connection": "X-Hop, User-Agent, Referer",
			"X-Hop":      "hop-secret",
			"Referer":    "https://secret.example/",
			"User-Agent": "CustomUA/1.0",
			"X-Keep":     "kept",
		},
		UserAgent:          "CustomUA/1.0",
		Referer:            "https://secret.example/",
		DisableSystemProxy: true,
	})
	if err != nil {
		t.Fatalf("proxied grab failed: %v", err)
	}
	// Prove the grab really travelled through the loopback preview proxy: FFmpeg
	// was pointed at its capability URL, never at the upstream origin directly.
	target, ok := previewArgValue(argv, "-i")
	proxyURL, parseErr := url.Parse(target)
	if !ok || parseErr != nil || proxyURL.Hostname() != "127.0.0.1" ||
		!strings.HasPrefix(proxyURL.Path, "/p/") || target == srv.URL+"/live.m3u8" {
		t.Fatalf("FFmpeg input = %q, want the loopback preview proxy capability URL", target)
	}

	var headers http.Header
	select {
	case headers = <-upstream:
	default:
		t.Fatal("the preview proxy never reached the upstream origin")
	}
	for _, name := range []string{"Connection", "X-Hop", "Referer"} {
		if values := headers.Values(name); len(values) != 0 {
			t.Errorf("upstream received nominated/lifecycle header %s: %q", name, values)
		}
	}
	// A Connection-nominated User-Agent must not reach the origin in any form:
	// not the configured agent, not source.DefaultUserAgent(), and not
	// net/http's automatic "Go-http-client/1.1" fallback. The header map is
	// inspected directly so even an empty-valued field fails.
	if values, hasUA := headers["User-Agent"]; hasUA {
		t.Errorf("upstream received a User-Agent header (%q); a Connection-nominated User-Agent must be suppressed entirely", values)
	}
	if got := headers.Get("X-Keep"); got != "kept" {
		t.Errorf("upstream X-Keep = %q, want \"kept\" (unnominated fields must survive)", got)
	}
}

// TestAGYWave4LaneO2BSuppressedUserAgentStaysAbsentAcrossRedirects proves the
// no-User-Agent sentinel survives proxy redirect hops. net/http snapshots the
// initial request's headers and copies them onto every redirect request, so a
// suppression that only covered the first hop would leak the agent (or Go's
// default) from the second one.
func TestAGYWave4LaneO2BSuppressedUserAgentStaysAbsentAcrossRedirects(t *testing.T) {
	initial := make(chan http.Header, 1)
	redirected := make(chan http.Header, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/live.m3u8", func(w http.ResponseWriter, r *http.Request) {
		select {
		case initial <- r.Header.Clone():
		default:
		}
		http.Redirect(w, r, "/final.m3u8", http.StatusFound)
	})
	mux.HandleFunc("/final.m3u8", func(w http.ResponseWriter, r *http.Request) {
		select {
		case redirected <- r.Header.Clone():
		default:
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	opts := previewProxyOptions(source.SameOriginProxyOptions{
		Headers: map[string]string{
			"Connection": "User-Agent",
			"User-Agent": "CustomUA/1.0",
			"X-Keep":     "kept",
		},
		UserAgent: "CustomUA/1.0",
	})
	opts.DisableSystemProxy = true
	localURL, stop, err := source.StartSameOriginHTTPProxyWithOptions(t.Context(), srv.URL+"/live.m3u8", opts)
	if err != nil {
		t.Fatalf("start preview proxy: %v", err)
	}
	defer stop()

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(localURL)
	if err != nil {
		t.Fatalf("proxied fetch failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	for name, hop := range map[string]chan http.Header{"initial hop": initial, "redirect hop": redirected} {
		select {
		case headers := <-hop:
			if values, hasUA := headers["User-Agent"]; hasUA {
				t.Errorf("%s received a User-Agent header (%q), want none", name, values)
			}
			if got := headers.Get("X-Keep"); got != "kept" {
				t.Errorf("%s X-Keep = %q, want \"kept\"", name, got)
			}
		default:
			t.Fatalf("%s never reached the upstream origin", name)
		}
	}
}

// TestAGYWave4LaneO2BProxyKeepsLastUsableDuplicateHeader pins credential
// precedence on the proxied path. source.ApplyHeaders applies the map in
// sorted key order, so the last usable spelling wins; the sanitizer must keep
// that same winner ("authorization" sorts after "Authorization") instead of
// routing the stale value upstream.
func TestAGYWave4LaneO2BProxyKeepsLastUsableDuplicateHeader(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    string
	}{
		{
			name:    "last usable duplicate wins",
			headers: map[string]string{"Authorization": "Bearer stale", "authorization": "Bearer current"},
			want:    "Bearer current",
		},
		{
			name:    "malformed later duplicate falls back to the last usable value",
			headers: map[string]string{"Authorization": "Bearer stale", "authorization": "bad\r\nval"},
			want:    "Bearer stale",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, err := fetchPreviewProxyUpstream(t, previewProxyOptions(source.SameOriginProxyOptions{
				Headers: tc.headers,
			}))
			if err != nil {
				t.Fatalf("proxied fetch failed: %v", err)
			}
			if got := upstream.Get("Authorization"); got != tc.want {
				t.Fatalf("upstream Authorization = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestAGYWave4LaneO2BProxyEmptyDuplicateClearsStaleCredential pins the other
// half of duplicate resolution. source.ApplyHeaders replays the map in sorted
// key order, so an empty value for a later spelling ("" or whitespace-only)
// overwrites the credential an earlier spelling supplied. The sanitizer must
// match that instead of dropping the duplicate and restoring "Bearer stale"
// on the proxied request.
func TestAGYWave4LaneO2BProxyEmptyDuplicateClearsStaleCredential(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
	}{
		{name: "empty duplicate", value: ""},
		{name: "whitespace-only duplicate", value: "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, err := fetchPreviewProxyUpstream(t, previewProxyOptions(source.SameOriginProxyOptions{
				Headers: map[string]string{"Authorization": "Bearer stale", "authorization": tc.value},
			}))
			if err != nil {
				t.Fatalf("proxied fetch failed: %v", err)
			}
			if values, hasAuth := upstream["Authorization"]; hasAuth {
				t.Fatalf("upstream received Authorization %q; the empty duplicate clears the stale credential instead of restoring it", values)
			}
		})
	}
}

// TestAGYWave4LaneO2BConnectionNominatedRefererStaysAbsentAcrossRedirects
// drives a real loopback proxy and a real two-hop origin. A Connection header
// that nominates Referer as hop-by-hop must keep it off every hop: net/http
// synthesizes a Referer from the previous URL on a same-origin redirect after
// the initial headers were sanitized, so suppression has to be re-applied in
// the redirect hook itself. The control run without the nomination proves a
// configured Referer is still delivered normally.
func TestAGYWave4LaneO2BConnectionNominatedRefererStaysAbsentAcrossRedirects(t *testing.T) {
	type hopHeaders struct {
		name    string
		headers http.Header
	}
	for _, tc := range []struct {
		name      string
		nominated bool
	}{
		{name: "Connection-nominated Referer is suppressed on every hop", nominated: true},
		{name: "unnominated Referer is delivered", nominated: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hops := make(chan hopHeaders, 2)
			mux := http.NewServeMux()
			mux.HandleFunc("/start", func(w http.ResponseWriter, r *http.Request) {
				hops <- hopHeaders{name: "initial hop", headers: r.Header.Clone()}
				http.Redirect(w, r, "/next", http.StatusFound)
			})
			mux.HandleFunc("/next", func(w http.ResponseWriter, r *http.Request) {
				hops <- hopHeaders{name: "redirect hop", headers: r.Header.Clone()}
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n")
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()

			headers := map[string]string{"Referer": "https://ref.example/"}
			if tc.nominated {
				headers["Connection"] = "Referer"
			}
			opts := previewProxyOptions(source.SameOriginProxyOptions{
				Headers: headers,
				Referer: "https://ref.example/",
			})
			opts.DisableSystemProxy = true
			localURL, stop, err := source.StartSameOriginHTTPProxyWithOptions(t.Context(), srv.URL+"/start?token=secret", opts)
			if err != nil {
				t.Fatalf("start preview proxy: %v", err)
			}
			defer stop()

			resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(localURL)
			if err != nil {
				t.Fatalf("proxied fetch failed: %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()

			for hop := 1; hop <= 2; hop++ {
				select {
				case seen := <-hops:
					values, hasReferer := seen.headers["Referer"]
					if tc.nominated {
						if hasReferer {
							t.Errorf("%s received Referer %q; a Connection-nominated Referer must never reach upstream", seen.name, values)
						}
					} else if got := seen.headers.Get("Referer"); got != "https://ref.example/" {
						t.Errorf("%s Referer = %q, want the configured value", seen.name, got)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("hop %d never reached the upstream origin", hop)
				}
			}
		})
	}
}

// TestAGYWave4LaneO2BDirectFallbackRetriesWithSanitizedProxyOptions covers the
// direct-to-proxy fallback: the direct attempt drops a malformed Accept and
// User-Agent instead of aborting, FFmpeg fails, and the proxy retry must start
// with the sanitized fields so FFmpeg actually runs a second time.
func TestAGYWave4LaneO2BDirectFallbackRetriesWithSanitizedProxyOptions(t *testing.T) {
	records, err := grabWithFailRecords(t, ThumbnailRequest{
		StreamURL: directLANThumbnailURL,
		Headers: map[string]string{
			"Accept":     "application/json\r\nX-Injected: 1",
			"User-Agent": "Bad\r\nInjected: 1",
		},
		DisableSystemProxy: true,
	})
	if err == nil {
		t.Fatal("expected the failing shim to report an error")
	}
	if strings.Contains(err.Error(), "启动同源预览代理失败") {
		t.Fatalf("fallback proxy retry failed at startup instead of running FFmpeg: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("FFmpeg ran %d times, want 2 (direct attempt then proxy retry); error %v", len(records), err)
	}

	direct := records[0]
	if target, _ := previewArgValue(direct, "-i"); target != directLANThumbnailURL {
		t.Fatalf("attempt #1 input = %q, want %q", target, directLANThumbnailURL)
	}
	if joined := strings.Join(direct, "\x00"); strings.Contains(joined, "Injected") || strings.Contains(joined, "application/json\r") {
		t.Fatalf("attempt #1 argv carried the malformed header: %q", direct)
	}

	retry := records[1]
	target, ok := previewArgValue(retry, "-i")
	if !ok {
		t.Fatal("attempt #2 carried no input target")
	}
	u, parseErr := url.Parse(target)
	if parseErr != nil || u.Hostname() != "127.0.0.1" || target == directLANThumbnailURL {
		t.Fatalf("attempt #2 input = %q, want the loopback preview proxy URL", target)
	}
	if joined := strings.Join(retry, "\x00"); strings.Contains(joined, "Injected") {
		t.Fatalf("attempt #2 argv carried the malformed header: %q", retry)
	}
}

// TestAGYWave4LaneO2BInitialProxyRejectsMalformedFields keeps fail-closed
// validation for requests initially routed through the proxy: a malformed field
// must stop the grab before any FFmpeg process starts.
func TestAGYWave4LaneO2BInitialProxyRejectsMalformedFields(t *testing.T) {
	for _, tc := range []struct {
		name      string
		headers   map[string]string
		userAgent string
	}{
		{"padded header name", map[string]string{" Authorization ": "Bearer token"}, ""},
		{"malformed cookie value", map[string]string{"Cookie": "a=b\r\nX-Injected: 1"}, ""},
		{"malformed dedicated user agent", map[string]string{"Authorization": "Bearer token"}, "Bad\r\nUser-Agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records, err := grabWithFailRecords(t, ThumbnailRequest{
				StreamURL:          directLANThumbnailURL,
				Headers:            tc.headers,
				UserAgent:          tc.userAgent,
				DisableSystemProxy: true,
			})
			if err == nil || !strings.Contains(err.Error(), "预览请求配置无效") {
				t.Fatalf("expected fail-closed validation before FFmpeg, got %v", err)
			}
			if len(records) != 0 {
				t.Fatalf("FFmpeg ran %d times before validation rejected the request: %v", len(records), records)
			}
		})
	}
}

// TestAGYWave4LaneO2BUserAgentParityDirectAndProxy feeds identical User-Agent
// inputs through the direct argv path and the real loopback proxy, asserting
// the delivered agent is byte-identical on both.
func TestAGYWave4LaneO2BUserAgentParityDirectAndProxy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		headers  map[string]string
		fallback string
		want     string
	}{
		{
			name:    "last usable spelling beats whitespace-only spelling",
			headers: map[string]string{"User-Agent": "FirstUA", "user-agent": "  "},
			want:    "FirstUA",
		},
		{
			name:     "header spelling beats dedicated field",
			headers:  map[string]string{"user-agent": "HeaderUA"},
			fallback: "DedicatedUA",
			want:     "HeaderUA",
		},
		{
			name:     "only HTTP OWS is trimmed",
			headers:  map[string]string{"User-Agent": " \tTrimmedUA\t "},
			fallback: " FallbackUA ",
			want:     "TrimmedUA",
		},
		{
			name:     "NBSP is value content, not HTTP whitespace",
			fallback: " NBSPUA ",
			want:     " NBSPUA ",
		},
		{
			name:     "unusable spelling falls back to the dedicated field",
			headers:  map[string]string{"User-Agent": "Bad\r\nInjected: 1"},
			fallback: "FallbackUA",
			want:     "FallbackUA",
		},
		{
			name: "nothing usable falls back to the default agent",
			want: source.DefaultUserAgent(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := captureGrabArgv(t, ThumbnailRequest{
				StreamURL:          directLANThumbnailURL,
				Headers:            tc.headers,
				UserAgent:          tc.fallback,
				DisableSystemProxy: true,
			})
			if err != nil {
				t.Fatalf("direct grab failed: %v", err)
			}
			directUA, ok := previewArgValue(args, "-user_agent")
			if !ok || directUA != tc.want {
				t.Fatalf("direct -user_agent = %q (present %t), want %q; argv %q", directUA, ok, tc.want, args)
			}

			upstream, err := fetchPreviewProxyUpstream(t, previewProxyOptions(source.SameOriginProxyOptions{
				UserAgent: tc.fallback,
				Headers:   tc.headers,
			}))
			if err != nil {
				t.Fatalf("proxied fetch failed: %v", err)
			}
			if got := upstream.Get("User-Agent"); got != directUA {
				t.Fatalf("proxied User-Agent = %q, direct -user_agent = %q; both paths must deliver the same agent", got, directUA)
			}
		})
	}
}

// Codex Re-Review #4 P3 regression: an explicitly empty Accept header (or a
// later empty duplicate like "accept:   ") must stay empty on the proxied
// request instead of being deleted and replaced with source.ApplyHeaders'
// default "*/*".
func TestAGYWave4LaneO2BProxyPreservesExplicitlyEmptyAccept(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
	}{
		{name: "explicit empty Accept", headers: map[string]string{"Accept": ""}},
		{name: "whitespace-only Accept", headers: map[string]string{"Accept": "   "}},
		{name: "empty later duplicate clears earlier Accept", headers: map[string]string{"Accept": "application/json", "accept": "   "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, err := fetchPreviewProxyUpstream(t, previewProxyOptions(source.SameOriginProxyOptions{
				Headers: tc.headers,
			}))
			if err != nil {
				t.Fatalf("proxied fetch failed: %v", err)
			}
			vals, hasAccept := upstream["Accept"]
			if !hasAccept || len(vals) != 1 || vals[0] != "" {
				t.Fatalf("upstream Accept = %q (present=%v), want explicit empty value [\"\"] (not */*)", vals, hasAccept)
			}
			// Direct FFmpeg path must match the proxied path by emitting an
			// explicit empty Accept line instead of dropping it (which lets
			// FFmpeg fall back to Accept: */*).
			var directBlock strings.Builder
			writePreviewHeaderBlock(&directBlock, tc.headers)
			gotBlock := directBlock.String()
			if !strings.EqualFold(gotBlock, "Accept: \r\n") {
				t.Fatalf("direct header block = %q, want explicit empty Accept line", gotBlock)
			}
		})
	}
}
