package main

import (
	"strings"
	"testing"
	"time"

	"binggantv/internal/browser"
	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/store"
)

func TestBrowserStreamChannelMetadata(t *testing.T) {
	tr := func(s string) string { return s }
	s := browser.SniffedStream{URL: "https://v.bilivideo.com/video.m4s", Referer: "https://www.bilibili.com/video/BV1", UserAgent: "agent", AudioURL: "https://v.bilivideo.com/audio.m4s", MediaMode: "vod", DurationSec: 90.25, MediaID: "bilibili:BV1:2"}
	ch := browserChannelForStream(s, tr)
	if !ch.IsMediaVOD() || ch.IsMediaLive() || ch.MediaDuration() != 90250*time.Millisecond || ch[model.KeyFusionVideo] != s.URL || ch[model.KeyFusionAudio] != s.AudioURL || ch[model.KeyIsFusion] != "1" || ch[model.KeyHTTPReferrer] != "https://www.bilibili.com/" || ch[model.KeyHTTPUserAgent] != s.UserAgent || ch.MediaID() != s.MediaID {
		t.Fatalf("channel %+v", ch)
	}
	key := ch.Key()
	s.DurationSec = 0
	if ch = browserChannelForStream(s, tr); ch.Key() != key || ch.MediaDuration() != 0 || !ch.IsMediaVOD() {
		t.Fatalf("VOD without duration %+v", ch)
	}
	s.MediaMode, s.AudioURL, s.DurationSec = "live", "http://127.0.0.1/audio.m4s", 500
	if ch = browserChannelForStream(s, tr); !ch.IsMediaLive() || ch.IsMediaVOD() || ch.MediaDuration() != 0 || ch[model.KeyMediaDurationSec] != "" || ch[model.KeyFusionAudio] != "" || ch[model.KeyIsFusion] != "" {
		t.Fatalf("live channel %+v", ch)
	}
	s.MediaMode = ""
	if ch = browserChannelForStream(s, tr); ch.IsMediaLive() || ch.IsMediaVOD() || ch.MediaDuration() != 0 {
		t.Fatalf("unknown channel %+v", ch)
	}
}

func TestBrowserReloadRetiresExpiredStreamsBeforeApplyingFreshBatch(t *testing.T) {
	const pageURL = "https://example.org/watch"
	tab := &browserTab{id: "active", url: pageURL}
	st := &browserWindowState{tabs: []*browserTab{tab}, activeTabID: tab.id}
	a := &app{}
	apply := func(doc, signature string) {
		t.Helper()
		payload := `[{"__kankanPage":{"href":"` + pageURL + `","document":"` + doc +
			`"}},{"url":"https://cdn.example/film.m3u8?signature=` + signature + `","top":true}]`
		res := browserDrainResult{
			request: browserDrainRequest{tab: tab, pageURL: pageURL},
			drain:   browser.ParseSnifferDrain(payload),
		}
		if added, applied := a.applyBrowserDrainResult(st, res); added != 1 || !applied {
			t.Fatalf("added=%d, applied=%v", added, applied)
		}
	}
	apply("old-doc", "stale")
	apply("old-doc", "also-stale")
	if got := tab.collector.Count(); got != 2 {
		t.Fatalf("same-document poll retired captures, count=%d", got)
	}
	apply("new-doc", "fresh")
	if rows := tab.collector.List(); len(rows) != 1 || rows[0].URL != "https://cdn.example/film.m3u8?signature=fresh" {
		t.Fatalf("reload retained stale captures: %+v", rows)
	}
}

func TestBrowserChannelExportOmitsShareTokens(t *testing.T) {
	const page = "https://page.example/share/path-token?auth=query-token#fragment-token"
	for _, tc := range []struct{ policy, want string }{
		{"", "https://page.example/"},
		{"no-referrer", ""},
	} {
		streams := browser.ParseSniffedJSON(`[{"url":"https://cdn.example/film.mp4","audioURL":"https://cdn.example/audio.m4s","refPolicy":"`+tc.policy+`"}]`, page, "Film", "")
		if len(streams) != 1 {
			t.Fatalf("streams %+v", streams)
		}
		ch := browserChannelForStream(streams[0], func(s string) string { return s })
		got, hasReferrer := ch[model.KeyHTTPReferrer]
		if got != tc.want || hasReferrer != (tc.want != "") || ch[model.KeyFusionAudio] != streams[0].AudioURL {
			t.Fatalf("channel metadata for %q: %+v", tc.policy, ch)
		}
		export := m3u.ExportM3U(&model.PlaylistResult{Channels: []model.Channel{ch}})
		if strings.Contains(export, "-token") || tc.want == "" && strings.Contains(export, "http-referrer") {
			t.Fatalf("export leaked referrer for %q: %s", tc.policy, export)
		}
	}
}

func TestBrowserBookmarkWritesAndRefreshDispatch(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	updates := make(chan func(), 4)
	a.dispatchFn = func(fn func()) { updates <- fn }
	st := &browserWindowState{bookmarksLoaded: true}
	tab := &browserTab{url: "https://example.org/", title: "Saved page"}
	applyUpdate := func() {
		t.Helper()
		select {
		case fn := <-updates:
			fn()
		case <-time.After(2 * time.Second):
			t.Fatal("bookmark operation did not dispatch")
		}
	}
	started, release := make(chan struct{}), make(chan struct{})
	a.runBrowserBookmarkMutation(st, "", "done", func(*store.Store) error {
		close(started)
		select {
		case <-release:
		case <-time.After(2 * time.Second):
			t.Error("bookmark work blocked its caller")
		}
		return nil
	})
	<-started
	close(release)
	if msg, _ := st.status(); msg != "" {
		t.Fatalf("worker updated UI before dispatch: %q", msg)
	}
	applyUpdate()
	applyUpdate()
	a.browserToggleBookmark(st, tab)
	applyUpdate()
	applyUpdate()
	bm, found := a.browserBookmarkFor(st, tab.url)
	if !found || bm.Title != tab.title {
		t.Fatalf("saved bookmark = %+v, found=%v", bm, found)
	}
	a.browserToggleBookmark(st, tab)
	applyUpdate()
	applyUpdate()
	if a.browserIsBookmarked(st, tab.url) {
		t.Fatal("toggle did not delete saved bookmark")
	}
	a.browserToggleBookmark(st, tab)
	applyUpdate()
	applyUpdate()
	bm, found = a.browserBookmarkFor(st, tab.url)
	if !found {
		t.Fatal("bookmark was not recreated")
	}
	a.browserRemoveBookmark(st, bm)
	applyUpdate()
	applyUpdate()
	if a.browserIsBookmarked(st, tab.url) {
		t.Fatal("drawer action did not delete saved bookmark")
	}
}
