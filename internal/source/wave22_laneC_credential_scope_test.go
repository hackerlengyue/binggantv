package source

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"
)

func TestWave22SameOriginProxySanitizesLocalURLExtension(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = io.WriteString(w, r.RequestURI)
	}))
	t.Cleanup(upstream.Close)

	client := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	localURLPattern := regexp.MustCompile(`^http://127\.0\.0\.1:[0-9]+/p/[0-9a-f]{32}(\.[a-zA-Z0-9]{1,5})?$`)
	for _, tc := range []struct {
		upstreamPath string
		wantExt      string
	}{
		{"/live.%0d%0a", ""},
		{"/live.%00", ""},
		{"/live.a%20b", ""},
		{"/live.ts%0d%0a", ""},
		{"/live.%3f", ""},
		{"/live.%c3%a9", ""},
		{"/live.", ""},
		{"/live", ""},
		{"/live.m3u8", ".m3u8"},
		{"/live.ts", ".ts"},
		{"/live.mp4", ".mp4"},
		{"/live.mkv", ".mkv"},
		{"/live.Mp4", ".Mp4"},
		{"/live.abc12", ".abc12"},
		{"/live.toolong", ""},
	} {
		t.Run(tc.upstreamPath[1:], func(t *testing.T) {
			localURL, stop, err := StartSameOriginHTTPProxyWithOptions(t.Context(), upstream.URL+tc.upstreamPath, SameOriginProxyOptions{
				DisableSystemProxy: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(stop)

			matches := localURLPattern.FindStringSubmatch(localURL)
			if matches == nil {
				t.Fatalf("proxy URL %q does not match the expected loopback URL format", localURL)
			}
			if got := matches[1]; got != tc.wantExt {
				t.Errorf("proxy URL extension = %q, want %q", got, tc.wantExt)
			}
			resp, err := client.Get(localURL)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK || string(body) != tc.upstreamPath {
				t.Errorf("proxy response = %d, %q, want %d, %q", resp.StatusCode, body, http.StatusOK, tc.upstreamPath)
			}
		})
	}
}
