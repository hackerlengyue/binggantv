package source

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func TestRound42LocalProxyPlaylistExtensions(t *testing.T) {
	base, err := url.Parse("http://127.0.0.1/demo-a/index.php")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		line, wantLine, path string
	}{
		{"#EXTINF:2,\ndemo-b.php?demo-a=1", "#EXTINF:2,\n/p/demo-a.ts", "demo-b.php?demo-a=1"},
		{"#EXTINF:2,\ndemo-b.asp", "#EXTINF:2,\n/p/demo-a.ts", "demo-b.asp"},
		{"#EXTINF:2,\ndemo-b.html", "#EXTINF:2,\n/p/demo-a.ts", "demo-b.html"},
		{"#EXTINF:2,\ndemo-b", "#EXTINF:2,\n/p/demo-a.ts", "demo-b"},
		{"demo-b.bin", "/p/demo-a.ts", "demo-b.bin"},
		{"demo-b.M4S", "/p/demo-a.m4s", "demo-b.M4S"},
		{"demo-b.webvtt", "/p/demo-a.webvtt", "demo-b.webvtt"},
		{"demo-b.m3u?demo-a=1", "/p/demo-a.m3u8", "demo-b.m3u?demo-a=1"},
		{"#EXT-X-STREAM-INF:BANDWIDTH=64000\n\nvariant.php", "#EXT-X-STREAM-INF:BANDWIDTH=64000\n\n/p/demo-a.m3u8", "variant.php"},
		{`#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=32000,URI="demo-b.jsp"`, `#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=32000,URI="/p/demo-a.m3u8"`, "demo-b.jsp"},
		{`#EXT-X-MEDIA:TYPE=AUDIO,URI="demo-b.cgi"`, `#EXT-X-MEDIA:TYPE=AUDIO,URI="/p/demo-a.m3u8"`, "demo-b.cgi"},
		{`#EXT-X-MAP:URI="demo-b.php"`, `#EXT-X-MAP:URI="/p/demo-a.mp4"`, "demo-b.php"},
		{`#EXT-X-MAP:URI="demo-b.mp4"`, `#EXT-X-MAP:URI="/p/demo-a.mp4"`, "demo-b.mp4"},
		{`#EXT-X-KEY:METHOD=AES-128,URI="demo-b.do"`, `#EXT-X-KEY:METHOD=AES-128,URI="/p/demo-a.ts"`, "demo-b.do"},
		{`#EXT-X-PART:DURATION=0.5,URI="demo-b.txt"`, `#EXT-X-PART:DURATION=0.5,URI="/p/demo-a.ts"`, "demo-b.txt"},
	} {
		t.Run(fmt.Sprintf("%s %s", strings.Split(tc.line, "\n")[0], tc.path), func(t *testing.T) {
			var targets []string
			playlist := "#EXTM3U\r\n" + strings.ReplaceAll(tc.line, "\n", "\r\n") + "\r\n"
			got := rewriteLocalProxyPlaylist(playlist, base, func(rawURL string) string {
				targets = append(targets, rawURL)
				return "demo-a"
			})
			want := "#EXTM3U\n" + tc.wantLine + "\n"
			if got != want || !slices.Equal(targets, []string{"http://127.0.0.1/demo-a/" + tc.path}) {
				t.Fatalf("rewritten HLS=%q, want %q; upstream targets=%q", got, want, targets)
			}
		})
	}
}
