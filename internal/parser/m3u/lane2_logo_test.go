package m3u

import (
	"fmt"
	"net/url"
	"testing"

	"binggantv/internal/model"
)

func parseLogoWithBase(t *testing.T, base *url.URL, logo string) string {
	t.Helper()
	playlist := fmt.Sprintf("#EXTM3U\n#EXTINF:-1 tvg-logo=\"%s\",Channel\nhttps://stream.example/live\n", logo)
	res, err := ParseBytesWithBase([]byte(playlist), base)
	if err != nil || len(res.Channels) != 1 {
		t.Fatalf("parse logo %q with base %v = %+v, %v", logo, base, res, err)
	}
	return res.Channels[0][model.KeyTvgLogo]
}

func TestSanitizePlaylistLogoRemoteBase(t *testing.T) {
	base, err := url.Parse("https://lists.example/iptv/list.m3u")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, logo, want string }{
		{"absolute http", "https://img.example/logo.png", "https://img.example/logo.png"},
		{"relative", "logos/news.png", "https://lists.example/iptv/logos/news.png"},
		{"root relative", "/root/logo.png", "https://lists.example/root/logo.png"},
		{"scheme relative", "//cdn.example/logo.png", "https://cdn.example/logo.png"},
		{"javascript", "javascript:alert(1)", ""},
		{"data", "data:image/png;base64,AAAA", ""},
		{"file", "file:///etc/passwd", ""},
		{"windows drive", `C:\logo.png`, ""},
		{"unc share", `\\nas\share\logo.png`, ""},
		{"control byte", "logo\x01.png", ""},
		{"space in URL", "https://img.example/a b.png", ""},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseLogoWithBase(t, base, tc.logo); got != tc.want {
				t.Errorf("logo %q = %q, want %q", tc.logo, got, tc.want)
			}
		})
	}
}

func TestSanitizePlaylistLogoWithoutBase(t *testing.T) {
	for _, tc := range []struct{ name, logo, want string }{
		{"absolute http", "https://img.example/logo.png", "https://img.example/logo.png"},
		{"bare posix", "/media/logos/news.png", "/media/logos/news.png"},
		{"file url", "file:///media/logos/news.png", "file:///media/logos/news.png"},
		{"windows drive forward slashes", "C:/media/logos/news.png", "C:/media/logos/news.png"},
		{"windows drive", `C:\logos\1.png`, `C:\logos\1.png`},
		{"unc share", `\\nas\share\logo.png`, ""},
		{"unc share with host", `\\evil.com\share\1.png`, ""},
		{"http backslash", `http://example.com\a.png`, ""},
		{"relative", "logos/news.png", ""},
		{"javascript", "javascript:alert(1)", ""},
		{"data", "data:image/png;base64,AAAA", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseLogoWithBase(t, nil, tc.logo); got != tc.want {
				t.Errorf("logo %q = %q, want %q", tc.logo, got, tc.want)
			}
		})
	}
}

func TestSanitizePlaylistLogoFileBase(t *testing.T) {
	base, err := url.Parse("file:///media/lists/playlist.m3u")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, logo, want string }{
		{"absolute http", "https://img.example/logo.png", "https://img.example/logo.png"},
		{"relative", "logos/news.png", "file:///media/lists/logos/news.png"},
		{"file url", "file:///media/logo.png", "file:///media/logo.png"},
		{"unc share", `\\nas\share\logo.png`, ""},
		{"javascript", "javascript:alert(1)", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseLogoWithBase(t, base, tc.logo); got != tc.want {
				t.Errorf("logo %q = %q, want %q", tc.logo, got, tc.want)
			}
		})
	}
}
