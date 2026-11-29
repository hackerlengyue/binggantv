package main

// Round60 Codex re-audit findings in the player and foreground-guide paths.
//
// P1 #7: StartSession can probe a non-forced input and escalate to FFmpeg by
// itself. When that attempt fails, the "自动 2" fallback must not present the
// Enhanced engine (the identical FFmpeg relay) as a distinct retry; the main
// player and the split window both judge the recorded failed engine instead of
// just the live session.
// P2 #9: a guide that actually answered through DIYP keeps its seven-day
// backfill calendar even when the endpoint looks like XMLTV.
// P2 #13: the foreground staleness probe is scoped to the playing channel and
// the civil day on screen, and a foreground refresh preserves a backfilled past
// day instead of resetting the drawer to today.

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/epg"
	"kankan/internal/i18n"
	"kankan/internal/model"
	"kankan/internal/player"
)

// round60PlayerProbeApp builds a 自动 2 player whose startup failed after
// StartSession probe-escalated to FFmpeg. lastRelayMode carries exactly the
// evidence the startup path records from player.FailedRelayMode.
func round60PlayerProbeApp(t *testing.T) *app {
	t.Helper()
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.defaultPlayer = "自动 1"
	a.settings.enhancedSystemPlayer = true
	a.settings.autoPlayNext = false
	a.settings.autoDeinterlace = false
	a.player.channel = model.Channel{
		model.KeyName: "Round60 Probe",
		model.KeyURL:  "http://example.test/round60/probe",
	}
	a.player.loadReqID = 60
	a.playerExtra().lastRelayMode = player.FailedRelayMode(&player.RelayStartError{
		Mode: "ffmpeg-hls",
		Err:  errors.New("probe escalated ffmpeg start failure"),
	})
	return a
}

// TestRound60CodexMainAuto2ProbeEscalatedFFmpegSkipsEnhanced verifies a failed
// startup that already ran FFmpeg through StartSession's probe escalation is
// not retried as "自动 2"'s alternate Enhanced engine.
func TestRound60CodexMainAuto2ProbeEscalatedFFmpegSkipsEnhanced(t *testing.T) {
	t.Run("escalates to compat transcode instead of the FFmpeg engine", func(t *testing.T) {
		a := round60PlayerProbeApp(t)
		if mode := a.playerExtra().lastRelayMode; mode != "ffmpeg-hls" {
			t.Fatalf("startup evidence = %q, want ffmpeg-hls", mode)
		}
		before := a.player.loadReqID
		a.handlePlaybackFailure(before)
		if !a.player.triedCompatTranscode {
			t.Fatal("自动 2 did not escalate to the H.264 compatibility transcode")
		}
		force, transcode, _ := a.playerEnginePlan()
		if !force || !transcode {
			t.Fatalf("engine plan = force:%t transcode:%t; want the compatibility transcode, not a plain Enhanced relaunch",
				force, transcode)
		}
		if a.player.loadReqID == before {
			t.Fatal("compat escalation did not restart playback")
		}
	})

	t.Run("without compat left surfaces the failure instead of Enhanced", func(t *testing.T) {
		a := round60PlayerProbeApp(t)
		a.player.triedCompatTranscode = true
		a.player.compatTranscodeExhausted = true
		before := a.player.loadReqID
		a.handlePlaybackFailure(before)
		if a.player.triedEnhancedFallback {
			t.Fatal("自动 2 retried the Enhanced engine although the failed startup already ran FFmpeg")
		}
		if a.player.loadReqID == before {
			t.Fatal("exhausted fallbacks did not terminate the failed playback")
		}
	})

	t.Run("a distinct system attempt still retries Enhanced", func(t *testing.T) {
		a := newTestAppWithStore(t)
		a.disableVideoOpen = true
		a.dispatchFn = func(fn func()) { fn() }
		a.settings.defaultPlayer = "自动 1"
		a.settings.autoPlayNext = false
		a.player.channel = model.Channel{
			model.KeyName: "Round60 Proxy",
			model.KeyURL:  "http://example.test/round60/proxy.m3u8",
		}
		a.player.loadReqID = 60
		// The system engine failed before any FFmpeg escalation.
		a.playerExtra().lastRelayMode = "hls-proxy"
		a.handlePlaybackFailure(60)
		if !a.player.triedEnhancedFallback || a.player.triedCompatTranscode {
			t.Fatalf("自动 2 fallback = enh:%t compat:%t; want the Enhanced retry for a distinct proxy failure",
				a.player.triedEnhancedFallback, a.player.triedCompatTranscode)
		}
	})
}

// round60SplitSlotApp builds a split runtime with one assigned channel, ready
// for a fabricated startup completion.
func round60SplitSlotApp(t *testing.T, rawURL string) (*app, *splitSlot) {
	t.Helper()
	a := newTestAppWithStore(t)
	t.Cleanup(a.closeSplitRuntime)
	a.settings.language = "简体中文"
	ch := model.Channel{model.KeyName: "Round60 分屏", model.KeyURL: rawURL}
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

// round60InstallSplitPlayback replaces the relay/native startup with a counter.
func round60InstallSplitPlayback(t *testing.T, a *app) *int {
	t.Helper()
	calls := 0
	prev := splitSlotPlaybackFn
	splitSlotPlaybackFn = func(*app, int, model.Channel) { calls++ }
	t.Cleanup(func() { splitSlotPlaybackFn = prev })
	return &calls
}

// TestRound60CodexSplitAuto2ProbeEscalatedFFmpegSkipsEnhanced verifies the split
// tile shares the main player's rule: an HTTP input whose failed startup
// already escalated to FFmpeg must not retry the Enhanced engine in 自动 2.
func TestRound60CodexSplitAuto2ProbeEscalatedFFmpegSkipsEnhanced(t *testing.T) {
	a, slot := round60SplitSlotApp(t, "http://example.test/round60/probe")
	a.settings.defaultPlayer = "自动 1"
	calls := round60InstallSplitPlayback(t, a)
	if streamSchemeRequiresFFmpeg(slot.streamURL) {
		t.Fatal("test needs an http(s) URL whose scheme does not itself force FFmpeg")
	}

	startErr := &player.RelayStartError{
		Mode: "ffmpeg-hls",
		Err:  errors.New("probe escalated ffmpeg start failure"),
	}
	a.finishSplitStartup(slot.startID, a.splitState().windowGen, nil, startErr)

	if slot.triedAltEngine || *calls != 0 {
		t.Fatalf("split 自动 2 retried the Enhanced engine after a probe-escalated FFmpeg failure: alt=%t starts=%d",
			slot.triedAltEngine, *calls)
	}
	if slot.errMsg == "" || slot.loading {
		t.Fatalf("split failure not surfaced: err=%q loading=%t", slot.errMsg, slot.loading)
	}
	if slot.lastRelayMode != "ffmpeg-hls" {
		t.Fatalf("slot engine evidence = %q, want ffmpeg-hls", slot.lastRelayMode)
	}
}

// TestRound60CodexSplitAuto1SkipsSystemWhenNeedsFFmpegTransmux verifies the
// "自动 1" system retry is skipped whenever the stream itself forces the
// transmuxer, even when its scheme alone does not prove it.
func TestRound60CodexSplitAuto1SkipsSystemWhenNeedsFFmpegTransmux(t *testing.T) {
	a, slot := round60SplitSlotApp(t, "http://example.test/round60/live.ts")
	a.settings.defaultPlayer = "自动 2"
	a.settings.autoDeinterlace = false
	calls := round60InstallSplitPlayback(t, a)

	if streamSchemeRequiresFFmpeg(slot.streamURL) {
		t.Fatal("test needs a scheme that does not by itself force FFmpeg")
	}
	opts, err := a.splitSlotStreamOptions(a.findConfigByID(slot.configID), *slot.channel, slot.streamURL)
	if err != nil {
		t.Fatalf("splitSlotStreamOptions: %v", err)
	}
	opts.ForceTransmux = false
	opts.TranscodeVideo = false
	if !player.NeedsFFmpegTransmux(opts) {
		t.Fatal("test needs a stream whose system retry would rerun FFmpeg")
	}

	a.finishSplitStartup(slot.startID, a.splitState().windowGen, nil, errors.New("enhanced relay boom"))

	if slot.triedAltEngine || *calls != 0 {
		t.Fatalf("split 自动 1 retried the System engine although it would repeat FFmpeg: alt=%t starts=%d",
			slot.triedAltEngine, *calls)
	}
	if slot.errMsg == "" || slot.loading {
		t.Fatalf("split failure not surfaced: err=%q loading=%t", slot.errMsg, slot.loading)
	}
}

// round60DIYPServer serves a DIYP JSON schedule for every request path, so an
// XML-looking URL can exercise the XMLTV-to-DIYP fallback.
func round60DIYPServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		channel := r.URL.Query().Get("ch")
		date := r.URL.Query().Get("date")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"channel_name":%q,"date":%q,"epg_data":[{"start":"08:00","end":"09:00","title":"DIYP-%s-%s"}]}`,
			channel, date, channel, date)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// round60DIYPDrawerApp builds a player app whose default guide is guideURL.
func round60DIYPDrawerApp(t *testing.T, guideURL string) (*app, chan func()) {
	t.Helper()
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.enableEPG = true
	a.settings.useSystemHTTPProxy = false
	a.settings.useCustomProxy = false
	a.settings.epgDefaultURL = guideURL
	a.disableVideoOpen = true
	work := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.player.channel = model.Channel{
		model.KeyName: "CCTV-1",
		model.KeyURL:  "http://example.test/live.m3u8",
	}
	return a, work
}

// round60DayChipLabel mirrors the drawer's date-chip accessibility label.
func round60DayChipLabel(lang string, today, day time.Time) string {
	tr := func(s string) string { return i18n.T(lang, s) }
	weekday := formatAPTVEPGWeekday(day.Weekday(), tr)
	if day.Format("2006-01-02") == today.Format("2006-01-02") {
		weekday = tr("今日")
	}
	return day.Format("02") + " " + weekday
}

// TestRound60CodexPlayerDIYPDrawerXMLURLBackfillStrip verifies a guide that
// actually returned a DIYP schedule shows the seven-day backfill calendar even
// though its URL ends in .xml and classifies as XMLTV.
func TestRound60CodexPlayerDIYPDrawerXMLURLBackfillStrip(t *testing.T) {
	srv := round60DIYPServer(t)
	a, work := round60DIYPDrawerApp(t, srv.URL+"/guide.xml")

	a.loadPlayerEPGAsync()
	round23Await(t, work)()

	if a.player.epgResult == nil || !a.player.epgResult.UsedDIYP {
		t.Fatalf("XML-looking URL falling back to DIYP did not report UsedDIYP: %+v", a.player.epgResult)
	}
	if a.playerExtra().epgSourcesDIYPAvailable {
		t.Fatal("an .xml guide URL must classify as XMLTV for this test")
	}
	if !a.playerHasDIYPSource() {
		t.Fatal("a DIYP win on an XML-looking URL did not enable the backfill calendar")
	}

	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	view := ui.NewTester(func(c *ui.Context) { a.renderPlayerEPGDrawer(c) }, 760, 900)
	view.Frame()
	for i := 0; i < 7; i++ {
		day := today.AddDate(0, 0, -i)
		label := round60DayChipLabel(a.settings.language, today, day)
		if _, ok := view.Find(label); !ok {
			t.Fatalf("backfill chip %q missing; texts=%q", label, view.Texts())
		}
	}
}

// round60EPGApp builds an app whose guide lookups use a private cache
// directory and a pinned direct transport, so the cache keys probed by the
// foreground check are byte-identical to the ones the seed lookup wrote.
func round60EPGApp(t *testing.T, guideURL string) *app {
	t.Helper()
	a := newTestAppWithStore(t)
	a.settings.enableEPG = true
	a.settings.refreshInterval = 30
	a.settings.useSystemHTTPProxy = false
	a.settings.useCustomProxy = false
	a.settings.epgDefaultURL = guideURL
	a.settings.epgBackupURL1 = ""
	a.settings.epgBackupURL2 = ""
	a.settings.epgBackupURL3 = ""
	a.epgMgr = epg.NewManager(t.TempDir(), 2*time.Hour)
	return a
}

// TestRound60CodexMainForegroundDIYPIsChannelScoped verifies another channel's
// fresh DIYP schedule never makes the playing channel's guide look fresh.
func TestRound60CodexMainForegroundDIYPIsChannelScoped(t *testing.T) {
	srv := round60DIYPServer(t)
	a := round60EPGApp(t, srv.URL+"/diyp")
	chA := model.Channel{model.KeyName: "CCTV-1", model.KeyURL: "http://media.example/a.m3u8"}
	chA.EnsureKey()
	chB := model.Channel{model.KeyName: "CCTV-2", model.KeyURL: "http://media.example/b.m3u8"}
	chB.EnsureKey()
	a.player.channel = chA

	specs := a.activeEPGSources()
	if len(specs) == 0 {
		t.Fatal("activeEPGSources returned no sources for a configured DIYP endpoint")
	}
	if !playerEPGSourcesIncludeDIYP(specs) {
		t.Fatal("extensionless guide URL was not classified as DIYP")
	}
	if res := a.epgMgr.Lookup(t.Context(), nil, chA, specs, time.Now()); !res.UsedDIYP {
		t.Fatalf("seed lookup did not report a DIYP win: %+v", res.Attempts)
	}

	now := time.Now()
	if a.activeEPGStale(now) {
		t.Fatal("a fresh DIYP schedule for the playing channel was reported stale")
	}

	// Channel B never fetched a guide; channel A's cached schedule must not
	// answer for it (DIYP is one schedule per channel).
	a.player.channel = chB
	if !a.activeEPGStale(now) {
		t.Fatal("channel A's cached DIYP schedule made channel B's guide look fresh")
	}
}

// TestRound60CodexMainForegroundPreservesSelectedDate verifies a foreground
// refresh keeps a backfilled past day instead of resetting the drawer to today.
func TestRound60CodexMainForegroundPreservesSelectedDate(t *testing.T) {
	requested := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date := r.URL.Query().Get("date")
		select {
		case requested <- date:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"channel_name":%q,"date":%q,"epg_data":[{"start":"08:00","end":"09:00","title":"show"}]}`,
			r.URL.Query().Get("ch"), date)
	}))
	defer srv.Close()

	a := round60EPGApp(t, srv.URL+"/diyp")
	a.dispatchFn = func(func()) {}
	a.player.channel = model.Channel{
		model.KeyName: "CCTV-1",
		model.KeyURL:  "http://media.example/live.m3u8",
	}

	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	yesterday := today.AddDate(0, 0, -1)
	a.setPlayerEPGSelectedDate(yesterday)
	a.player.epgLoading = false

	if !a.refreshActiveEPGOnForeground() {
		t.Fatal("foreground refresh did not start a guide lookup")
	}
	if got := a.playerEPGSelectedDate(); !got.Equal(yesterday) {
		t.Fatalf("foreground refresh reset the selected date to %s, want %s",
			got.Format(time.DateOnly), yesterday.Format(time.DateOnly))
	}
	select {
	case date := <-requested:
		if date != yesterday.Format(time.DateOnly) {
			t.Fatalf("foreground refresh requested %q, want the selected backfill day %q",
				date, yesterday.Format(time.DateOnly))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("foreground refresh never queried the guide")
	}
}
