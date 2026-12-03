package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/source"
)

func TestQuickPlayProbeHeadersHandoffAndDraft(t *testing.T) {
	headers := make(chan http.Header, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		w.Header().Set("Content-Type", "audio/x-mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXTINF:-1,Station\nhttps://example.test/station.m3u8\n")
	}))
	defer server.Close()

	a := newApp()
	a.settings.customHTTPHeaders = "X-Global: configured\nX-Override: global"
	a.settings.useSystemHTTPProxy = false
	a.quickPlayURL, a.quickPlayUA, a.quickPlayReferer = server.URL+"/list", "Quick/1", "https://example.test/"
	a.quickPlayHeaders = "X-Override: local"
	jobs := make(chan func(), 4)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	a.submitQuickPlayNetwork()
	drainDispatchUntil(t, jobs, 3*time.Second, func() bool { return !a.quickLinkProbeSnapshot().checking })
	if a.quickLinkProbeSnapshot().kind != source.SniffOutcomePlaylist {
		t.Fatalf("outcome=%v error=%q", a.quickLinkProbeSnapshot().kind, a.quickPlayError)
	}
	h := <-headers
	if h.Get("X-Global") != "configured" || h.Get("X-Override") != "local" ||
		h.Get("User-Agent") != "Quick/1" || h.Get("Referer") != a.quickPlayReferer {
		t.Fatalf("unexpected probe headers %v", h)
	}

	a.openAddConfigModal(1)
	a.formPasteText = "existing draft"
	a.importQuickPlayPlaylist(a.quickPlayURL)
	if a.addTabIndex != 1 || a.formPasteText != "existing draft" {
		t.Fatal("Quick Play replaced open import draft")
	}
	a.closeAddConfigModal()
	a.importQuickPlayPlaylist(a.quickPlayURL)
	if a.formURL != a.quickPlayURL || a.formUA != "Quick/1" || a.formReferer != a.quickPlayReferer ||
		!a.formFetchWithHeaders || !a.formAdvancedOpen {
		t.Fatal("subscription draft did not inherit the probe request")
	}
	handoff := combineStandardHeaders(a.formUA, a.formReferer, a.formHeaders)
	if handoff["X-Global"] != "" || handoff["X-Override"] != "local" {
		t.Fatalf("handoff headers=%v (want only explicit Quick Play headers, not global X-Global)", handoff)
	}
}

func TestQuickPlayHistoryQueryAndHeaderValidation(t *testing.T) {
	a := newApp()
	a.quickPlayURL, a.quickPlayHeaders = "https://example.test/live.m3u8", "User Agent: viewer"
	a.submitQuickPlayNetwork()
	if a.quickPlayError == "" || a.player.channel != nil || len(a.quickPlayHistory) != 0 {
		t.Fatal("an invalid header field name reached playback")
	}
	a.recordQuickPlayHistory(quickPlayRecord{Name: "One", URL: "https://example.test/live?token=a;b"})
	a.recordQuickPlayHistory(quickPlayRecord{Name: "Two", URL: "https://example.test/live?token=a;c"})
	if len(a.quickPlayHistory) != 2 {
		t.Fatal("literal semicolon query variants deduplicated")
	}
	a.recordQuickPlayHistory(quickPlayRecord{Name: "One again", URL: "https://EXAMPLE.test/live?token=a;b"})
	if len(a.quickPlayHistory) != 2 || a.quickPlayHistory[0].Name != "One again" {
		t.Fatalf("duplicate did not move to top: %v", a.quickPlayHistory)
	}
}

func TestQuickPlayNarrowSubscriptionHintAndNoMatches(t *testing.T) {
	a := newApp()
	a.settings.language = "English"
	a.quickPlayURL = "https://example.test/list.m3u"
	// An .m3u path alone no longer raises the banner: the probe's playlist
	// verdict does, because the same extension can be a playable HLS playlist.
	a.setQuickLinkProbe(modalLinkProbe{kind: source.SniffOutcomePlaylist, url: a.quickPlayURL})
	a.quickPlayHistory = []quickPlayRecord{{Name: "Existing", URL: "https://example.test/live"}}
	a.quickPlayHistQuery = "unmatched"
	tt := ui.NewTester(a.quickPlayWindowView, 480, 950)
	tr := a.locText
	hint := tr("该地址是订阅播放列表，请导入为配置后播放")
	rect, ok := tt.Find(hint)
	if !ok || rect.H <= 15 || rect.X < 0 || rect.X+rect.W > 480 {
		t.Fatalf("subscription hint did not wrap inside narrow window: %+v %t", rect, ok)
	}
	if !tt.HasText(tr("暂无匹配频道")) || tt.HasText(tr("暂无播放历史")) {
		t.Fatalf("incorrect search empty state: %v", tt.Texts())
	}
}
