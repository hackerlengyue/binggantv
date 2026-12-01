package m3u

import (
	"net/url"
	"testing"

	"binggantv/internal/model"
)

func TestFilePlaylistReferences(t *testing.T) {
	base := &url.URL{Scheme: "file", Path: "/C:/Playlists/lists/base.m3u"}
	for _, tc := range []struct{ input, name, group, want string }{
		{"\ufeff#EXTM3U\r\n#EXTINF:-1,Show\r\n" + `..\Media\Show #1.mp4` + "\r\n", "Show", model.DefaultUncategorizedGroup, "file:///C:/Playlists/Media/Show%20%231.mp4"},
		{"\ufeffGroup,#genre#\r\nNews," + `\\nas\share\Local, evening.mp4` + "\r\n", "News", "Group", "file://nas/share/Local,%20evening.mp4"},
		{"\ufeffGroup,#genre#\r\n" + "News, Local,relative clip.ts\r\n", "News, Local", "Group", "file:///C:/Playlists/lists/relative%20clip.ts"},
		{`file:///D:/100%25%20news.mp4`, model.DefaultUntitledChannel, model.DefaultUncategorizedGroup, "file:///D:/100%25%20news.mp4"},
		{"\ufeffGroup,#genre#\r\nLive,https://tv.example/channel\r\n", "Live", "Group", "https://tv.example/channel"},
	} {
		res, err := ParseBytesWithBase([]byte(tc.input), base)
		if err != nil || len(res.Channels) != 1 {
			t.Fatalf("parse %q = %+v, %v", tc.input, res, err)
		}
		ch := res.Channels[0]
		if ch.Name() != tc.name || ch.Group() != tc.group || ch.URL() != tc.want {
			t.Errorf("parse %q = %+v", tc.input, ch)
		}
	}
	for _, base := range []*url.URL{nil, {Scheme: "https", Host: "subscription.example", Path: "/list"}} {
		for _, input := range []string{`C:\Media\clip.mp4`, `\\server\share\clip.mp4`, "file:///C:/Media/clip.mp4"} {
			if _, err := ParseBytesWithBase([]byte("#EXTM3U\r\n#EXTINF:-1,Local\r\n"+input), base); err == nil {
				t.Errorf("non-file playlist %v accepted local stream %q", base, input)
			}
		}
	}
}
