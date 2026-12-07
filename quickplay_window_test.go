package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"binggantv/internal/source"
)

func TestQuickPlayURLNeedsSniffM3U8Variants(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"http://iptv.example/channels.m3u8", true},
		{"https://iptv.example/CHANNELS.M3U8?token=abc&type=m3u", true},
		{"http://127.0.0.1:8080/live/stream.m3u8#frag", true},
		{"https://iptv.example/list.m3u", true},
		{"rtsp://iptv.example/live.m3u8", false},
		{"file:///tmp/channels.m3u8", false},
		{"https://cdn.example/movie.mp4", false},
		{"https://cdn.example/live.ts", false},
	}
	for _, tc := range cases {
		if got := quickPlayURLNeedsSniff(tc.raw); got != tc.want {
			t.Errorf("quickPlayURLNeedsSniff(%q) = %t, want %t", tc.raw, got, tc.want)
		}
	}
}

// TestQuickPlayM3U8SubscriptionDetectionAndHLSPlayback verifies end-to-end
// through submitQuickPlayNetwork that HTTP(S) .m3u8 URLs are sniffed: an IPTV
// channel list triggers the subscription import banner while valid HLS media
// and master manifests proceed directly to stream playback.
func TestQuickPlayM3U8SubscriptionDetectionAndHLSPlayback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/channels.m3u8", "/CHANNELS.M3U8":
			w.Header().Set("Content-Type", "audio/x-mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://stream.example/cctv1.ts\n#EXTINF:-1,CCTV-2\nhttp://stream.example/cctv2.ts\n")
		case "/live.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6,\nsegment0.ts\n")
		case "/master.M3U8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1280000,RESOLUTION=1280x720\n720p.m3u8\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name         string
		pathAndQuery string
		wantPlaylist bool
	}{
		{
			name:         "IPTV channel list at .m3u8 with query triggers subscription import",
			pathAndQuery: "/channels.m3u8?token=secret",
			wantPlaylist: true,
		},
		{
			name:         "IPTV channel list at uppercase .M3U8 triggers subscription import",
			pathAndQuery: "/CHANNELS.M3U8",
			wantPlaylist: true,
		},
		{
			name:         "HLS media manifest at .m3u8 starts direct playback",
			pathAndQuery: "/live.m3u8",
			wantPlaylist: false,
		},
		{
			name:         "HLS master manifest at uppercase .M3U8 with query starts direct playback",
			pathAndQuery: "/master.M3U8?hd=1",
			wantPlaylist: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAppWithStore(t)
			a.disableVideoOpen = true
			a.settings.useSystemHTTPProxy = false
			playerOpened := 0
			queued := make(chan func(), 16)
			a.setWindowHooks(windowHooks{
				dispatch:   func(fn func()) { queued <- fn },
				openPlayer: func() { playerOpened++ },
			})

			raw := srv.URL + tc.pathAndQuery
			a.quickPlayURL = raw
			a.submitQuickPlayNetwork()

			drainDispatchUntil(t, queued, 3*time.Second, func() bool {
				return !a.quickLinkProbeSnapshot().checking
			})

			if a.quickPlayError != "" {
				t.Fatalf("unexpected quickPlayError = %q", a.quickPlayError)
			}
			if tc.wantPlaylist {
				probe := a.quickLinkProbeSnapshot()
				if probe.kind != source.SniffOutcomePlaylist {
					t.Fatalf("probe.kind = %v, want SniffOutcomePlaylist (probe=%+v)", probe.kind, probe)
				}
				if got := a.quickPlayPlaylistBannerURL(); got != raw {
					t.Fatalf("quickPlayPlaylistBannerURL() = %q, want %q", got, raw)
				}
				if playerOpened != 0 || a.player.channel != nil {
					t.Fatalf("IPTV playlist unexpectedly started playback: opened=%d ch=%+v", playerOpened, a.player.channel)
				}
			} else {
				if got := a.quickPlayPlaylistBannerURL(); got != "" {
					t.Fatalf("HLS manifest unexpectedly offered subscription import banner: %q", got)
				}
				if playerOpened != 1 || a.player.channel == nil || a.player.channel.URL() != raw {
					t.Fatalf("HLS manifest did not start direct playback: opened=%d ch=%+v", playerOpened, a.player.channel)
				}
				if len(a.quickPlayHistory) != 1 || a.quickPlayHistory[0].URL != raw {
					t.Fatalf("HLS manifest not recorded in Quick Play history: %+v", a.quickPlayHistory)
				}
			}
		})
	}

	t.Run("hls_m3u8_origin_rejecting_range_with_403_still_plays", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Range") != "" {
				http.Error(w, "range forbidden", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n"))
		}))
		defer srv.Close()

		a := newApp()
		a.quickPlayURL = srv.URL + "/live.m3u8"
		a.submitQuickPlayNetwork() // No dispatcher: classifies synchronously!
		if a.quickPlayError != "" {
			t.Fatalf("unexpected quickPlayError = %q", a.quickPlayError)
		}
		if a.player.channel == nil || a.player.channel.URL() != srv.URL+"/live.m3u8" {
			t.Fatalf("expected direct HLS playback without Range 403 rejection, got ch=%+v", a.player.channel)
		}
	})

	t.Run("history_play_and_headless_classify_m3u8_playlist", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Saved-Token") != "secret-123" || r.Header.Get("Referer") != "https://ref.example.test/" {
				http.Error(w, "missing saved headers", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte("#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://media.example/cctv1.ts\n#EXTINF:-1,CCTV-2\nhttp://media.example/cctv2.ts\n"))
		}))
		defer srv.Close()

		a := newApp()
		a.quickPlayURL = "http://other.example/stale.ts"
		rec := quickPlayRecord{
			ID:      "qp-hist-1",
			Name:    "Saved List",
			URL:     srv.URL + "/channels.m3u8",
			Headers: "X-Saved-Token: secret-123\nReferer: https://ref.example.test/",
		}
		a.submitQuickPlayRecord(rec) // Synchronous classification without dispatcher!
		if a.quickPlayError != "" {
			t.Fatalf("unexpected quickPlayError = %q", a.quickPlayError)
		}
		if got := a.quickPlayPlaylistBannerURL(); got != rec.URL {
			t.Fatalf("quickPlayPlaylistBannerURL() = %q, want %q (view=%+v)", got, rec.URL, a.quickLinkProbeView())
		}
		if a.player.channel != nil {
			t.Fatalf("history .m3u8 playlist unexpectedly started playback: %+v", a.player.channel)
		}
	})
}

func TestQuickPlayScriptAndExtensionlessOriginRejectingRangeWith400And403(t *testing.T) {
	for _, tc := range []struct {
		name         string
		path         string
		rejectStatus int
	}{
		{name: "stream_php_403", path: "/stream.php?ch=1", rejectStatus: http.StatusForbidden},
		{name: "stream_php_400", path: "/stream.php?ch=2", rejectStatus: http.StatusBadRequest},
		{name: "extensionless_live_403", path: "/live", rejectStatus: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rangeHeaders []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rangeHeaders = append(rangeHeaders, r.Header.Get("Range"))
				if r.Header.Get("Range") != "" {
					http.Error(w, "range rejected", tc.rejectStatus)
					return
				}
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n")
			}))
			defer srv.Close()

			a := newApp()
			a.disableVideoOpen = true
			a.settings.useSystemHTTPProxy = false
			raw := srv.URL + tc.path
			a.quickPlayURL = raw
			a.submitQuickPlayNetwork()
			if a.quickPlayError != "" {
				t.Fatalf("unexpected quickPlayError = %q", a.quickPlayError)
			}
			if a.player.channel == nil || a.player.channel.URL() != raw {
				t.Fatalf("expected Quick Play to open %q after unranged retry, got ch=%+v", raw, a.player.channel)
			}
			if len(rangeHeaders) != 2 || rangeHeaders[0] == "" || rangeHeaders[1] != "" {
				t.Fatalf("observed Range headers = %q, want [synthetic, \"\"]", rangeHeaders)
			}
		})
	}

	t.Run("explicit_custom_range_header_is_preserved_on_403", func(t *testing.T) {
		var rangeHeaders []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rangeHeaders = append(rangeHeaders, r.Header.Get("Range"))
			if r.Header.Get("Range") != "" {
				http.Error(w, "range forbidden", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n")
		}))
		defer srv.Close()

		a := newApp()
		a.disableVideoOpen = true
		a.settings.useSystemHTTPProxy = false
		a.quickPlayURL = srv.URL + "/stream.php"
		a.quickPlayHeaders = "Range: bytes=0-1023"
		a.submitQuickPlayNetwork()
		if a.quickPlayError == "" {
			t.Fatal("expected explicit Range 403 to fail without stripping Range")
		}
		if a.player.channel != nil {
			t.Fatalf("explicit Range 403 unexpectedly started playback: %+v", a.player.channel)
		}
		if len(rangeHeaders) != 1 || rangeHeaders[0] != "bytes=0-1023" {
			t.Fatalf("explicit Range requests = %q, want [bytes=0-1023]", rangeHeaders)
		}
	})
}

// TestQuickPlayRetainedWindowProjectsQuickState mounts the retained Quick Play
// window and checks that canonical quick state projects into it: history rows,
// the shared link probe, appended history, and the playback tab switch.
func TestQuickPlayRetainedWindowProjectsQuickState(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.quickPlayURL = "http://quick.example/live.m3u8"
	a.quickPlayHistory = []quickPlayRecord{
		{ID: "qp-hist-1", Name: "综合频道", URL: "http://quick.example/1.m3u8"},
	}
	tt := newUITester(t, a.quickPlayWindowView, 640, 700)
	if !tt.HasText("综合频道") {
		t.Fatalf("history row missing, texts=%q", tt.Texts())
	}

	a.setQuickLinkProbe(modalLinkProbe{checking: true, url: a.quickPlayURL})
	a.publishUI(changeQuick)
	tt.Frame()
	if !tt.HasText("正在检测链接...") {
		t.Fatalf("probe checking state did not project, texts=%q", tt.Texts())
	}

	a.quickPlayHistory = append(a.quickPlayHistory, quickPlayRecord{ID: "qp-hist-2", Name: "体育频道", URL: "http://quick.example/2.m3u8"})
	a.publishUI(changeQuick)
	tt.Frame()
	if !tt.HasText("体育频道") {
		t.Fatalf("appended history row missing, texts=%q", tt.Texts())
	}

	if err := tt.Click("本地播放"); err != nil {
		t.Fatalf("click 本地播放: %v", err)
	}
	tt.Frame()
	if !tt.HasText("本地视频") {
		t.Fatalf("local tab did not build, texts=%q", tt.Texts())
	}
}
