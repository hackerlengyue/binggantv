package source

import (
	"net/url"
	"strings"
	"testing"
)

func TestRound57DisguisedHLSSegmentExtensions(t *testing.T) {
	base := &url.URL{Scheme: "https", Host: "example.test", Path: "/live/index.m3u8"}
	for _, tc := range []struct {
		name, playlist string
		want           []string
	}{
		{
			name: "fragmented MP4",
			playlist: "#EXTM3U\n #EXT-X-MAP:URI=\"init.gif?token=demo\"\n" +
				"#EXTINF:2,\nseg_00000.avif\n#EXT-X-PART:DURATION=0.5,URI=\"part.webp\"\n",
			want: []string{`#EXT-X-MAP:URI="/proxy/seg.mp4"`, "\n/proxy/seg.m4s\n", `URI="/proxy/seg.m4s"`},
		},
		{
			name:     "MPEG transport stream",
			playlist: "#EXTM3U\n#EXTINF:2,\nseg_00000.avif\n",
			want:     []string{"\n/proxy/seg.ts\n"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RewriteProxyHLSPlaylistWithVariablesBounded(tc.playlist, base, HLSVariables{}, 0,
				func(absURL, ext string, _ HLSVariables) string {
					if !strings.HasPrefix(absURL, "https://example.test/live/") {
						t.Errorf("resolved URL = %q", absURL)
					}
					return "/proxy/seg" + ext
				})
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("rewritten playlist lacks %q:\n%s", want, got)
				}
			}
		})
	}
}
