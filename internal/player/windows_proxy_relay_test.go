package player

import (
	"runtime"
	"testing"
)

func TestWindowsNativeProxyRouting(t *testing.T) {
	for _, tc := range []struct {
		url            string
		windows, other bool
	}{
		{"http://provider.example/live.ts", true, false},
		{" HTTPS://provider.example/live.m3u8 ", true, false},
		{"https://127.0.0.1:9443/local-provider", true, false},
		{"http://localhost.example/proxy/a/stream.ts", true, false},
		{"http://127.0.0.1:8080/proxy/a/stream.ts?t=1", false, false},
		{"http://[::1]:8080/hls/a/index.m3u8", false, false},
		{"rtmps://provider.example/live", false, false},
		{"rtsps://camera.example/live", false, false},
		{"tls://camera.example/live", false, false},
		{"file:///sample.ts", false, false},
	} {
		for _, os := range []string{"windows", "linux", "darwin"} {
			want := tc.other
			// Both libmpv backends (Windows and Linux) rely on the loopback
			// relay for the app's proxy policy; macOS keeps direct playback.
			if os == "windows" || os == "linux" {
				want = tc.windows
			}
			if got := needsNativeProxyRelayForOS(os, tc.url, "", false, nil); got != want {
				t.Errorf("%s %q: got %v want %v", os, tc.url, got, want)
			}
			if os == runtime.GOOS && NeedsNativeProxyRelay(tc.url, "", false, nil) != want {
				t.Errorf("host routing for %q, want %v", tc.url, want)
			}
		}
	}
	for _, proxy := range []string{"", "http://localhost:12345", "socks5://localhost:1080"} {
		if !needsNativeProxyRelayForOS("windows", "https://origin.example", proxy, true, nil) {
			t.Errorf("missing relay for %q", proxy)
		}
		if needsNativeProxyRelayForOS("windows", "http://localhost:8888/proxy/test/stream.ts", proxy, true, nil) {
			t.Errorf("nested relay for %q", proxy)
		}
	}
}
