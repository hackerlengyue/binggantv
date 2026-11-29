package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/epg"
	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/player"
)

// TestRound59CodexAuto2EnhancedFallbackWithoutSetting verifies APTV Ch. 7.1's
// documented "自动 2" failover (System→Enhanced) is never gated by the
// experimental enhancedSystemPlayer switch, while a session already running
// the Enhanced engine does not retry the identical FFmpeg relay.
func TestRound59CodexAuto2EnhancedFallbackWithoutSetting(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.defaultPlayer = "自动 1"
	a.settings.enhancedSystemPlayer = false
	a.player.channel = model.Channel{
		model.KeyName: "Round59 Auto1",
		model.KeyURL:  "http://example.test/round59/auto1.m3u8",
	}

	a.player.relaySess = &player.Session{RelayMode: "hls-proxy"}
	a.player.loadReqID = 59
	a.handlePlaybackFailure(59)
	if !a.player.triedEnhancedFallback {
		t.Fatal("自动 1 did not fall back to the Enhanced engine with enhancedSystemPlayer off")
	}
	if force, transcode, _ := a.playerEnginePlan(); !force || transcode {
		t.Fatalf("自动 1 enhanced fallback plan = force:%t transcode:%t, want force:true", force, transcode)
	}

	// Already on ffmpeg-hls: the Enhanced engine is what just failed, so there
	// is no distinct engine to retry.
	a.settings.defaultPlayer = "自动 1"
	a.resetPlaybackFallbackState()
	a.player.failoverHandled = false
	a.player.relaySess = &player.Session{RelayMode: "ffmpeg-hls"}
	a.handlePlaybackFailure(59)
	if a.player.triedEnhancedFallback {
		t.Fatal("自动 1 retried the Enhanced engine while already on ffmpeg-hls")
	}
}

func TestRound59CodexAuto1NoFrameTriesSystemBeforeCompat(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.defaultPlayer = "自动 2"
	a.settings.autoDeinterlace = false
	a.player.channel = model.Channel{
		model.KeyName: "Round59 Auto2",
		model.KeyURL:  "http://example.test/round59/auto2.m3u8",
	}
	a.player.loadReqID = 59
	a.player.relaySess = &player.Session{RelayMode: "ffmpeg-hls"}
	a.handleNoVideoFrameEscalation(59, "检测到无画面")
	if !a.player.triedSystemFallback || a.player.triedEnhancedFallback || a.player.triedCompatTranscode {
		t.Fatalf("自动 2 no-frame escalation = sys:%t enh:%t compat:%t; want the system engine first",
			a.player.triedSystemFallback, a.player.triedEnhancedFallback, a.player.triedCompatTranscode)
	}
	if force, transcode, _ := a.playerEnginePlan(); force || transcode {
		t.Fatalf("自动 2 system retry still planned FFmpeg: force:%t transcode:%t", force, transcode)
	}

	// The system engine also shows no picture: skip plain Enhanced (already
	// failed) and escalate directly to the H.264 compatibility transcode. The
	// restart bumped loadReqID, so drive the watchdog with the live request.
	nextReqID := a.player.loadReqID
	a.player.failoverHandled = false
	a.player.relaySess = &player.Session{RelayMode: "hls-proxy"}
	a.handleNoVideoFrameEscalation(nextReqID, "检测到无画面")
	if !a.player.triedCompatTranscode || !a.player.triedEnhancedFallback {
		t.Fatalf("post-system watchdog = enh:%t compat:%t; want compat transcode",
			a.player.triedEnhancedFallback, a.player.triedCompatTranscode)
	}

	// When the system retry would plan the identical FFmpeg relay, it is marked
	// tried and skipped, going straight to compat.
	b := newTestAppWithStore(t)
	b.disableVideoOpen = true
	b.dispatchFn = func(fn func()) { fn() }
	b.settings.defaultPlayer = "自动 2"
	b.player.channel = model.Channel{
		model.KeyName: "Round59 RTSP",
		model.KeyURL:  "rtsp://example.test/round59/live",
	}
	b.player.loadReqID = 59
	b.player.relaySess = &player.Session{RelayMode: "ffmpeg-hls"}
	b.handleNoVideoFrameEscalation(59, "检测到无画面")
	if !b.player.triedSystemFallback || !b.player.triedCompatTranscode {
		t.Fatalf("RTSP no-frame escalation = sys:%t compat:%t; want the deduplicated compat path",
			b.player.triedSystemFallback, b.player.triedCompatTranscode)
	}
}

// round59SplitApp builds a split runtime with one assigned channel, ready for
// a fabricated startup completion.
func round59SplitApp(t *testing.T, rawURL string) (*app, *splitSlot) {
	t.Helper()
	a := newTestAppWithStore(t)
	t.Cleanup(a.closeSplitRuntime)
	a.settings.language = "简体中文"
	ch := model.Channel{model.KeyName: "Round59 分屏", model.KeyURL: rawURL}
	ch.EnsureKey()
	s := a.splitState()
	slot := &s.slots[0]
	slot.channel = &ch
	slot.configID = ""
	slot.title = ch.Name()
	slot.streamURL = ch.URL()
	slot.startID = nextSplitStartID()
	slot.loading = true
	return a, slot
}

// round59InstallSplitPlayback replaces the relay/native startup with a counter.
func round59InstallSplitPlayback(t *testing.T, a *app) *int {
	t.Helper()
	calls := 0
	prev := splitSlotPlaybackFn
	splitSlotPlaybackFn = func(*app, int, model.Channel) { calls++ }
	t.Cleanup(func() { splitSlotPlaybackFn = prev })
	return &calls
}

// TestRound59CodexSplitAutoEngineFallback verifies the split window shares the
// main player's 自动 1 / 自动 2 semantics and retries once on the second engine
// before surfacing a startup error.
func TestRound59CodexSplitAutoEngineFallback(t *testing.T) {
	t.Run("auto2 enhanced to system", func(t *testing.T) {
		a, slot := round59SplitApp(t, "http://example.test/round59/split.m3u8")
		a.settings.defaultPlayer = "自动 2"
		calls := round59InstallSplitPlayback(t, a)
		if !a.splitEnginePlan(false) || a.splitEnginePlan(true) {
			t.Fatalf("自动 2 split plan = first:%t second:%t; want enhanced then system",
				a.splitEnginePlan(false), a.splitEnginePlan(true))
		}
		a.finishSplitStartup(slot.startID, a.splitState().windowGen, nil, errors.New("relay boom"))
		if !slot.triedAltEngine {
			t.Fatal("自动 2 slot did not retry its second engine")
		}
		if *calls != 1 || slot.errMsg != "" || !slot.loading {
			t.Fatalf("自动 2 fallback = calls:%d err:%q loading:%t; want one retry in flight",
				*calls, slot.errMsg, slot.loading)
		}
		if a.splitEnginePlan(slot.triedAltEngine) {
			t.Fatal("自动 2 second engine still planned the Enhanced relay")
		}

		// The system retry also failed: surface the terminal error, no loop.
		a.finishSplitStartup(slot.startID, a.splitState().windowGen, nil, errors.New("relay boom again"))
		if slot.errMsg == "" || slot.loading || *calls != 1 {
			t.Fatalf("自动 2 terminal = calls:%d err:%q loading:%t", *calls, slot.errMsg, slot.loading)
		}
	})

	t.Run("auto1 system to enhanced", func(t *testing.T) {
		a, slot := round59SplitApp(t, "http://example.test/round59/split.m3u8")
		a.settings.defaultPlayer = "自动 1"
		calls := round59InstallSplitPlayback(t, a)
		if a.splitEnginePlan(false) || !a.splitEnginePlan(true) {
			t.Fatalf("自动 1 split plan = first:%t second:%t; want system then enhanced",
				a.splitEnginePlan(false), a.splitEnginePlan(true))
		}
		a.finishSplitStartup(slot.startID, a.splitState().windowGen, nil, errors.New("start boom"))
		if !slot.triedAltEngine || *calls != 1 || slot.errMsg != "" {
			t.Fatalf("自动 1 fallback = alt:%t calls:%d err:%q; want one Enhanced retry",
				slot.triedAltEngine, *calls, slot.errMsg)
		}
		if !a.splitEnginePlan(slot.triedAltEngine) {
			t.Fatal("自动 1 second engine did not plan the Enhanced relay")
		}
	})

	t.Run("auto2 rtsp deduplicated", func(t *testing.T) {
		a, slot := round59SplitApp(t, "rtsp://example.test/round59/live")
		a.settings.defaultPlayer = "自动 2"
		calls := round59InstallSplitPlayback(t, a)
		a.finishSplitStartup(slot.startID, a.splitState().windowGen, nil, errors.New("rtsp boom"))
		if slot.triedAltEngine || *calls != 0 || slot.errMsg == "" {
			t.Fatalf("RTSP 自动 2 fallback = alt:%t calls:%d err:%q; want a terminal error",
				slot.triedAltEngine, *calls, slot.errMsg)
		}
	})

	t.Run("auto1 already ffmpeg-hls deduplicated", func(t *testing.T) {
		a, slot := round59SplitApp(t, "http://example.test/round59/split.m3u8")
		a.settings.defaultPlayer = "自动 1"
		calls := round59InstallSplitPlayback(t, a)
		failed := &player.Session{RelayMode: "ffmpeg-hls"}
		a.finishSplitStartup(slot.startID, a.splitState().windowGen, failed, errors.New("ffmpeg boom"))
		if slot.triedAltEngine || *calls != 0 || slot.errMsg == "" {
			t.Fatalf("ffmpeg-hls 自动 1 fallback = alt:%t calls:%d err:%q; want a terminal error",
				slot.triedAltEngine, *calls, slot.errMsg)
		}
	})

	t.Run("manual retry resets fallback state", func(t *testing.T) {
		a, slot := round59SplitApp(t, "http://example.test/round59/split.m3u8")
		a.settings.defaultPlayer = "自动 1"
		calls := round59InstallSplitPlayback(t, a)
		a.finishSplitStartup(slot.startID, a.splitState().windowGen, nil, errors.New("relay boom"))
		a.finishSplitStartup(slot.startID, a.splitState().windowGen, nil, errors.New("relay boom again"))
		if !slot.triedAltEngine || slot.errMsg == "" {
			t.Fatalf("setup: alt:%t err:%q; want a terminal failure", slot.triedAltEngine, slot.errMsg)
		}
		a.retrySplitSlotPlayback(0)
		if slot.triedAltEngine {
			t.Fatal("manual retry kept the one-shot automatic fallback state")
		}
		if *calls != 2 {
			t.Fatalf("manual retry starts = %d, want 2", *calls)
		}
	})
}

// round59DIYPTestApp builds an app whose default EPG source is a DIYP endpoint.
func round59DIYPTestApp(t *testing.T, url string) (*app, chan func()) {
	t.Helper()
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.enableEPG = true
	a.settings.useSystemHTTPProxy = false
	a.settings.useCustomProxy = false
	a.settings.epgDefaultURL = url
	a.disableVideoOpen = true
	work := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.player.channel = model.Channel{
		model.KeyName: "CCTV-1",
		model.KeyURL:  "http://example.test/live.m3u8",
	}
	return a, work
}

// round59StartOfDay returns local midnight for now.
func round59StartOfDay(now time.Time) time.Time {
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
}

// round59DayChipLabel mirrors the drawer's date-chip accessibility label.
func round59DayChipLabel(lang string, today, day time.Time) string {
	tr := func(s string) string { return i18n.T(lang, s) }
	weekday := formatAPTVEPGWeekday(day.Weekday(), tr)
	if day.Format("2006-01-02") == today.Format("2006-01-02") {
		weekday = tr("今日")
	}
	return day.Format("02") + " " + weekday
}

// TestRound59CodexPlayerDIYPDayStripFetchesPastDate verifies a DIYP channel
// always shows the seven-day calendar and that selecting a past day performs a
// real LookupForDate fetch through the same source resolution.
func TestRound59CodexPlayerDIYPDayStripFetchesPastDate(t *testing.T) {
	var mu sync.Mutex
	var requested []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date := r.URL.Query().Get("date")
		mu.Lock()
		requested = append(requested, date)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"channel_name":"CCTV-1","date":%q,"epg_data":[{"start":"08:00","end":"09:00","title":"DIYP-%s"}]}`, date, date)
	}))
	defer srv.Close()

	a, work := round59DIYPTestApp(t, srv.URL+"/diyp")
	a.loadPlayerEPGAsync()
	round23Await(t, work)()
	if !a.playerExtra().epgSourcesDIYPAvailable {
		t.Fatal("extensionless DIYP source was not classified as DIYP")
	}
	if a.player.epgResult == nil || len(a.player.epgResult.Programs) != 1 {
		t.Fatalf("initial guide = %+v", a.player.epgResult)
	}

	now := time.Now()
	today := round59StartOfDay(now)
	todayKey := today.Format("2006-01-02")
	view := ui.NewTester(func(c *ui.Context) { a.renderPlayerEPGDrawer(c) }, 760, 900)
	view.Frame()
	for i := 0; i < 7; i++ {
		day := today.AddDate(0, 0, -i)
		label := round59DayChipLabel(a.settings.language, today, day)
		if _, ok := view.Find(label); !ok {
			t.Fatalf("backfill chip %q missing; texts=%q", label, view.Texts())
		}
	}

	yesterday := today.AddDate(0, 0, -1)
	yKey := yesterday.Format("2006-01-02")
	if err := view.Click(round59DayChipLabel(a.settings.language, today, yesterday)); err != nil {
		t.Fatalf("click yesterday chip: %v (texts=%q)", err, view.Texts())
	}
	round23Await(t, work)()
	view.Frame()

	mu.Lock()
	gotDates := append([]string(nil), requested...)
	mu.Unlock()
	if !slicesContains(gotDates, yKey) {
		t.Fatalf("DIYP requests = %v; want a %s LookupForDate fetch", gotDates, yKey)
	}
	if a.player.epgResult == nil || len(a.player.epgResult.Programs) != 1 {
		t.Fatalf("yesterday guide = %+v", a.player.epgResult)
	}
	if got := a.player.epgResult.Programs[0].Start.Local().Format("2006-01-02"); got != yKey {
		t.Fatalf("yesterday programme day = %s, want %s", got, yKey)
	}
	if got := a.playerEPGSelectedDate().Format("2006-01-02"); got != yKey {
		t.Fatalf("selected date = %s, want %s", got, yKey)
	}
	if a.player.epgSelectedDay != yKey {
		t.Fatalf("selected day = %q, want %q", a.player.epgSelectedDay, yKey)
	}
	if _, ok := view.Find("DIYP-" + yKey); !ok {
		t.Fatalf("yesterday's programmes not rendered; texts=%q", view.Texts())
	}
	if _, ok := view.Find("DIYP-" + todayKey); ok {
		t.Fatalf("today's programmes still rendered after selecting yesterday; texts=%q", view.Texts())
	}
}

// TestRound59CodexPlayerDIYPDateStaleResultIgnored verifies the epgReqID guard
// keeps a slow earlier date lookup from overwriting the newer selection.
func TestRound59CodexPlayerDIYPDateStaleResultIgnored(t *testing.T) {
	now := time.Now()
	today := round59StartOfDay(now)
	yesterday := today.AddDate(0, 0, -1)
	older := today.AddDate(0, 0, -2)
	blockedKey := yesterday.Format("2006-01-02")

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date := r.URL.Query().Get("date")
		if date == blockedKey {
			started <- struct{}{}
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"channel_name":"CCTV-1","date":%q,"epg_data":[{"start":"08:00","end":"09:00","title":"DIYP-%s"}]}`, date, date)
	}))
	defer srv.Close()

	a, work := round59DIYPTestApp(t, srv.URL+"/diyp")
	a.loadPlayerEPGForDateAsync(yesterday, false)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked date request never reached the server")
	}
	a.loadPlayerEPGForDateAsync(older, false)
	close(release)
	// Both lookups dispatch: the stale one is rejected by epgReqID, the newer
	// one must win regardless of completion order.
	round23Await(t, work)()
	round23Await(t, work)()

	olderKey := older.Format("2006-01-02")
	if a.player.epgResult == nil || len(a.player.epgResult.Programs) != 1 {
		t.Fatalf("final guide = %+v", a.player.epgResult)
	}
	if got := a.player.epgResult.Programs[0].Start.Local().Format("2006-01-02"); got != olderKey {
		t.Fatalf("stale result won: programme day = %s, want %s", got, olderKey)
	}
	if got := a.playerEPGSelectedDate().Format("2006-01-02"); got != olderKey {
		t.Fatalf("selected date = %s, want %s", got, olderKey)
	}
}

// TestRound59CodexPlayerDIYPDateClickFiltersCoveredDay verifies a day already
// present in the loaded guide filters in place without a new request, while the
// drawer selection and backfill date stay in sync.
func TestRound59CodexPlayerDIYPDateClickFiltersCoveredDay(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.enableEPG = true
	a.epgMgr = epg.NewManager("", time.Hour)
	a.dispatchFn = func(fn func()) { fn() }
	a.player.channel = model.Channel{model.KeyName: "Round59 EPG"}

	now := time.Now()
	today := round59StartOfDay(now)
	yesterday := today.AddDate(0, 0, -1)
	todayKey := today.Format("2006-01-02")
	yKey := yesterday.Format("2006-01-02")
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{
		{Title: "昨日节目", Start: yesterday.Add(8 * time.Hour), Stop: yesterday.Add(9 * time.Hour)},
		{Title: "今日节目", Start: today.Add(9 * time.Hour), Stop: today.Add(10 * time.Hour)},
	}}
	a.player.epgSelectedDay = todayKey
	a.playerExtra().epgSourcesDIYPAvailable = true

	view := ui.NewTester(func(c *ui.Context) { a.renderPlayerEPGDrawer(c) }, 760, 900)
	view.Frame()
	reqBefore := a.player.epgReqID
	if err := view.Click(round59DayChipLabel(a.settings.language, today, yesterday)); err != nil {
		t.Fatalf("click covered yesterday chip: %v (texts=%q)", err, view.Texts())
	}
	view.Frame()
	if a.player.epgReqID != reqBefore {
		t.Fatalf("covered day started a lookup (reqID %d -> %d)", reqBefore, a.player.epgReqID)
	}
	if a.player.epgSelectedDay != yKey {
		t.Fatalf("selected day = %q, want %q", a.player.epgSelectedDay, yKey)
	}
	if got := a.playerEPGSelectedDate().Format("2006-01-02"); got != yKey {
		t.Fatalf("selected date = %s, want %s", got, yKey)
	}
	if _, ok := view.Find("昨日节目"); !ok {
		t.Fatalf("yesterday programme missing; texts=%q", view.Texts())
	}
	if _, ok := view.Find("今日节目"); ok {
		t.Fatalf("today programme still rendered as a row; texts=%q", view.Texts())
	}
}

// TestRound59CodexPlayerEPGSourceClassification pins the DIYP/XMLTV format
// inference used to decide whether the backfill calendar is shown.
func TestRound59CodexPlayerEPGSourceClassification(t *testing.T) {
	cases := []struct {
		spec epg.SourceSpec
		want bool
	}{
		{epg.SourceSpec{URL: "http://example.test/epg", Kind: "diyp"}, true},
		{epg.SourceSpec{URL: "http://example.test/epg"}, true},
		{epg.SourceSpec{URL: "http://example.test/guide.xml"}, false},
		{epg.SourceSpec{URL: "http://example.test/guide.xml.gz"}, false},
		{epg.SourceSpec{URL: "http://example.test/xmltv.php"}, false},
		{epg.SourceSpec{URL: "http://example.test/epg", Kind: "xmltv"}, false},
		{epg.SourceSpec{URL: "http://example.test/epg", Kind: "xtream"}, false},
	}
	for _, tc := range cases {
		if got := playerEPGSpecIsDIYP(tc.spec); got != tc.want {
			t.Fatalf("playerEPGSpecIsDIYP(%+v) = %t, want %t", tc.spec, got, tc.want)
		}
	}
}

// TestRound59CodexPlayerEPGClientClonePreservesRetry verifies the EPG fetch
// clones the pooled client with CloneClientWithProxy, keeping the retrying
// round tripper while pinning the captured proxy snapshot.
func TestRound59CodexPlayerEPGClientClonePreservesRetry(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			// Abort the first request at the transport layer: a hijacked and
			// closed connection is a transient error the retrying client must
			// retry, unlike an HTTP error status.
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			http.Error(w, "boom", http.StatusBadGateway)
			return
		}
		date := r.URL.Query().Get("date")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"channel_name":"CCTV-1","date":%q,"epg_data":[{"start":"08:00","end":"09:00","title":"retry-ok"}]}`, date)
	}))
	defer srv.Close()

	a, work := round59DIYPTestApp(t, srv.URL+"/diyp")
	a.syncManagedHTTPClient()
	a.loadPlayerEPGAsync()
	round23Await(t, work)()

	if got := attempts.Load(); got < 2 {
		t.Fatalf("EPG attempts = %d; the cloned client lost its retrying round tripper", got)
	}
	if a.player.epgResult == nil || len(a.player.epgResult.Programs) != 1 || a.player.epgResult.Programs[0].Title != "retry-ok" {
		t.Fatalf("retried guide = %+v", a.player.epgResult)
	}
}

// TestRound59CodexDLNACastNeedsRelayKeepsChannelUA verifies a channel-required
// User-Agent always forces the enhanced relay even when a custom cast UA is set,
// while the cast UA preference alone never turns a plain HTTP direct cast into
// "needs relay".
func TestRound59CodexDLNACastNeedsRelayKeepsChannelUA(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.castUserAgent = "CustomCastUA/9.9"
	a.settings.language = "简体中文"

	const rawURL = "http://example.test/round59/live.m3u8"
	if !a.dlnaCastNeedsRelay(rawURL, nil, "", "ChannelUA/1.0", "", true, false, "") {
		t.Fatal("channel UA requirement no longer forces the relay")
	}
	if a.dlnaCastNeedsRelay(rawURL, nil, "", "", "", true, false, "") {
		t.Fatal("a cast User-Agent preference alone turned a plain HTTP cast into needs-relay")
	}
	if a.dlnaCastNeedsRelay(rawURL, nil, "", defaultPlatformUserAgent(), "", true, false, "") {
		t.Fatal("the default platform UA was treated as a channel requirement")
	}
	if !a.dlnaCastNeedsRelay(rawURL, map[string]string{"X-Source": "1"}, "", "", "", true, false, "") {
		t.Fatal("custom request headers no longer force the relay")
	}

	relayUA, hasCustom := a.dlnaCastUserAgentOverride("ChannelUA/1.0")
	if !hasCustom {
		t.Fatal("custom cast user agent was not snapshotted")
	}
	if relayUA != a.resolveUA("CustomCastUA/9.9") {
		t.Fatalf("relay UA = %q, want the cast override", relayUA)
	}
	// Without a custom cast UA the channel's own UA flows through untouched.
	a.settings.castUserAgent = ""
	relayUA, hasCustom = a.dlnaCastUserAgentOverride("ChannelUA/1.0")
	if hasCustom || relayUA != "ChannelUA/1.0" {
		t.Fatalf("unset cast UA = relay UA %q custom:%t, want the channel UA", relayUA, hasCustom)
	}
	a.settings.castUserAgent = defaultCastUserAgent
	relayUA, hasCustom = a.dlnaCastUserAgentOverride("ChannelUA/1.0")
	if hasCustom || relayUA != "ChannelUA/1.0" {
		t.Fatalf("default cast UA = relay UA %q custom:%t, want the channel UA", relayUA, hasCustom)
	}
	if !dlnaCastRelayRequired(false, true, true) {
		t.Fatal("enhanced cast with a custom UA must keep the relay mandatory")
	}
	if dlnaCastRelayRequired(false, false, true) {
		t.Fatal("direct cast must not be forced onto the relay by a cast UA preference")
	}
}

// TestRound59CodexDLNACastUASettingsMutationRace proves the cast requirement
// decision no longer reads a.settings.castUserAgent: mutating it from another
// goroutine while the cast worker's snapshot is evaluated races with nothing.
func TestRound59CodexDLNACastUASettingsMutationRace(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.castUserAgent = "InitialCastUA/1.0"
	// UI-thread snapshot, exactly as the cast path does before its worker.
	relayUA, hasCustomCastUA := a.dlnaCastUserAgentOverride("ChannelUA/1.0")

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				a.settings.castUserAgent = fmt.Sprintf("MutatingCastUA/%d", i)
			} else {
				a.settings.castUserAgent = ""
			}
		}
	}()

	const rawURL = "http://example.test/round59/race.m3u8"
	for i := 0; i < 5000; i++ {
		if !a.dlnaCastNeedsRelay(rawURL, nil, "", "ChannelUA/1.0", "", true, false, "") {
			close(stop)
			wg.Wait()
			t.Fatalf("iteration %d: channel UA requirement lost during settings mutation", i)
		}
		if !dlnaCastRelayRequired(true, true, hasCustomCastUA) {
			close(stop)
			wg.Wait()
			t.Fatal("enforced relay requirement lost during settings mutation")
		}
	}
	close(stop)
	wg.Wait()
	if relayUA == "" {
		t.Fatal("cast UA snapshot unexpectedly empty")
	}
}

// slicesContains is a tiny local helper so this round's test file stays
// independent of the production import list.
func slicesContains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if strings.TrimSpace(s) == needle {
			return true
		}
	}
	return false
}
