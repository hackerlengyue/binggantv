package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/epg"
	"binggantv/internal/model"
)

func TestPlayerSleepTimerSurvivesFailedEPGRefreshAndStopsOnSchedule(t *testing.T) {
	now := time.Date(2026, 12, 4, 19, 15, 0, 0, time.UTC)
	progStart := time.Date(2026, 12, 4, 19, 0, 0, 0, time.UTC)
	progStop := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)

	var serverDown atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serverDown.Load() {
			http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><tv>
			<channel id="cctv1"><display-name>CCTV-1</display-name></channel>
			<programme start="%s" stop="%s" channel="cctv1"><title>Evening News</title></programme>
		</tv>`,
			progStart.Format("20060102150405 -0700"),
			progStop.Format("20060102150405 -0700"),
		)
	}))
	defer srv.Close()

	a, system := newDesktopMediaPowerTestApp(t)
	openDesktopMediaPowerTestChannel(a, false)
	a.player.playing = true
	a.desktopMediaPower().hooks.now = func() time.Time { return now }

	mgr := epg.NewManager("", time.Hour)
	ch := model.Channel{model.KeyTvgID: "cctv1", model.KeyName: "CCTV-1"}
	spec := epg.SourceSpec{URL: srv.URL + "/guide.xml", ForceRefresh: true}

	// 1. Initial valid EPG lookup populates today's live guide and arms "After the current programme".
	initial := mgr.Lookup(t.Context(), srv.Client(), ch, []epg.SourceSpec{spec}, now)
	if initial.Failed || len(initial.Programs) != 1 {
		t.Fatalf("initial lookup failed: %+v", initial)
	}
	a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, now, &initial)
	if !a.setPlayerSleepTimerAtProgramEnd(now) {
		t.Fatal("failed to arm sleep timer from valid guide")
	}
	if got := a.playerExtra().sleepTimerDeadline; !got.Equal(progStop) {
		t.Fatalf("armed deadline = %v, want %v", got, progStop)
	}
	if system.resumeTimer == nil {
		t.Fatal("sleep timer callback was not scheduled")
	}

	// 2. The only EPG source goes down; refreshing today's guide fails before the deadline.
	serverDown.Store(true)
	now = progStart.Add(30 * time.Minute)
	failed := mgr.Lookup(t.Context(), srv.Client(), ch, []epg.SourceSpec{spec}, now)
	if !failed.Failed || len(failed.Programs) != 0 {
		t.Fatalf("expected failed lookup result, got %+v", failed)
	}
	a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, now, &failed)

	// The armed deadline and confirmed live guide must survive the failed refresh.
	if !a.playerSleepTimerActive() {
		t.Fatal("failed EPG refresh canceled the armed sleep timer")
	}
	if got := a.playerExtra().sleepTimerDeadline; !got.Equal(progStop) {
		t.Fatalf("deadline after failed refresh = %v, want %v", got, progStop)
	}
	if cur, _ := a.currentAndNextLiveEPGAt(now); cur == nil || cur.Title != "Evening News" {
		t.Fatalf("confirmed live guide was wiped by failed refresh: cur=%+v", cur)
	}
	// Diagnostics view still receives the failed refresh attempt details.
	if a.player.epgResult != &failed {
		t.Fatal("displayed epgResult was not updated with refresh diagnostics")
	}
	if !a.player.playing {
		t.Fatal("playback stopped before the scheduled deadline")
	}

	// 3. Advance the clock to the scheduled deadline and fire the timer: playback stops on schedule.
	now = progStop
	system.resumeTimer()
	if a.player.playing {
		t.Fatal("playback did not stop when the preserved sleep timer reached its deadline")
	}
	if a.playerSleepTimerActive() {
		t.Fatal("sleep timer stayed active after firing")
	}
}

func TestPlayerSleepTimerStillUpdatesAndClearsOnGenuineSuccessfulEPGRefresh(t *testing.T) {
	now := time.Date(2026, 12, 4, 19, 15, 0, 0, time.UTC)
	progStart := time.Date(2026, 12, 4, 19, 0, 0, 0, time.UTC)
	progStop := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)

	a, _ := newDesktopMediaPowerTestApp(t)
	openDesktopMediaPowerTestChannel(a, false)
	a.player.playing = true
	a.desktopMediaPower().hooks.now = func() time.Time { return now }

	// Arm from a valid live guide.
	a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, now, &epg.LookupResult{
		Programs: []epg.Programme{{Title: "Evening News", Start: progStart, Stop: progStop}},
	})
	if !a.setPlayerSleepTimerAtProgramEnd(now) {
		t.Fatal("could not arm sleep timer")
	}

	// A genuine successful refresh extending the current programme updates the deadline.
	extendedStop := progStop.Add(15 * time.Minute)
	a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, now, &epg.LookupResult{
		Programs: []epg.Programme{{Title: "Evening News", Start: progStart, Stop: extendedStop}},
	})
	if got := a.playerExtra().sleepTimerDeadline; !got.Equal(extendedStop) {
		t.Fatalf("deadline after valid extension = %v, want %v", got, extendedStop)
	}

	// A genuine successful empty schedule (Failed: false) clears the programme-end timer.
	a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, now, &epg.LookupResult{
		Failed: false,
	})
	if a.playerSleepTimerActive() {
		t.Fatal("confirmed empty EPG refresh did not clear the programme-end sleep timer")
	}

	// Re-arm and confirm a genuine programme replacement also clears the old timer.
	a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, now, &epg.LookupResult{
		Programs: []epg.Programme{{Title: "Evening News", Start: progStart, Stop: extendedStop}},
	})
	if !a.setPlayerSleepTimerAtProgramEnd(now) {
		t.Fatal("could not re-arm sleep timer")
	}
	a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, now, &epg.LookupResult{
		Programs: []epg.Programme{{Title: "Special Broadcast", Start: progStart, Stop: extendedStop}},
	})
	if a.playerSleepTimerActive() {
		t.Fatal("confirmed programme replacement did not clear the old sleep timer")
	}
}

func TestPlayerSleepTimerSurvivesMalformedXtreamAndDIYPListings(t *testing.T) {
	now := time.Date(2026, 12, 4, 19, 15, 0, 0, time.UTC)
	progStart := time.Date(2026, 12, 4, 19, 0, 0, 0, time.UTC)
	progStop := time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/xtream/player_api.php":
			_, _ = fmt.Fprint(w, `{"epg_listings":[{}]}`)
		case "/diyp":
			_, _ = fmt.Fprint(w, `{"epg_data":[{}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	a, _ := newDesktopMediaPowerTestApp(t)
	openDesktopMediaPowerTestChannel(a, false)
	a.player.playing = true
	a.desktopMediaPower().hooks.now = func() time.Time { return now }

	// Arm from a valid live guide.
	a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, now, &epg.LookupResult{
		Programs: []epg.Programme{{Title: "Evening News", Start: progStart, Stop: progStop}},
	})
	if !a.setPlayerSleepTimerAtProgramEnd(now) {
		t.Fatal("failed to arm sleep timer from valid guide")
	}

	mgr := epg.NewManager("", time.Hour)
	ch := model.Channel{model.KeyName: "CCTV-1", model.KeyStreamID: "42"}

	// Malformed Xtream rows must report Failed and preserve the armed sleep timer.
	xtreamRes := mgr.Lookup(t.Context(), srv.Client(), ch, []epg.SourceSpec{{
		URL: srv.URL + "/xtream", Kind: "xtream", Username: "u", Password: "p", StreamID: "42", ForceRefresh: true,
	}}, now)
	if !xtreamRes.Failed {
		t.Fatalf("expected malformed Xtream lookup to fail, got %+v", xtreamRes)
	}
	a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, now, &xtreamRes)
	if !a.playerSleepTimerActive() || !a.playerExtra().sleepTimerDeadline.Equal(progStop) {
		t.Fatalf("malformed Xtream response canceled or altered sleep timer: active=%v deadline=%v",
			a.playerSleepTimerActive(), a.playerExtra().sleepTimerDeadline)
	}

	// Malformed DIYP rows must also report Failed and preserve the armed sleep timer.
	diypRes := mgr.Lookup(t.Context(), srv.Client(), ch, []epg.SourceSpec{{
		URL: srv.URL + "/diyp", Kind: "diyp", ForceRefresh: true,
	}}, now)
	if !diypRes.Failed {
		t.Fatalf("expected malformed DIYP lookup to fail, got %+v", diypRes)
	}
	a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, now, &diypRes)
	if !a.playerSleepTimerActive() || !a.playerExtra().sleepTimerDeadline.Equal(progStop) {
		t.Fatalf("malformed DIYP response canceled or altered sleep timer: active=%v deadline=%v",
			a.playerSleepTimerActive(), a.playerExtra().sleepTimerDeadline)
	}
}

func TestPlayerEPGReturnFromHistoricalDIYPDateWhenTodayFailsDoesNotPolluteLiveGuide(t *testing.T) {
	now := time.Date(2026, 12, 4, 19, 15, 0, 0, time.Local)
	yesterday := time.Date(2026, 12, 3, 0, 0, 0, 0, time.Local)
	origNow := playerEPGNow
	playerEPGNow = func() time.Time { return now }
	t.Cleanup(func() { playerEPGNow = origNow })

	a, _ := newDesktopMediaPowerTestApp(t)
	openDesktopMediaPowerTestChannel(a, false)
	ex := a.playerExtra()

	// 1. No prior live guide exists. User loads a historical DIYP date (yesterday).
	historical := &epg.LookupResult{
		UsedDIYP: true,
		Programs: []epg.Programme{{
			Title: "Yesterday Documentary",
			Start: time.Date(2026, 12, 3, 19, 0, 0, 0, time.Local),
			Stop:  time.Date(2026, 12, 3, 20, 0, 0, 0, time.Local),
		}},
	}
	ex.epgSelectedDate = yesterday
	a.applyPlayerEPGLookup(a.player.epgReqID, yesterday, now, historical)
	if a.player.epgResult != historical {
		t.Fatal("historical DIYP guide was not stored in displayed epgResult")
	}
	if ex.liveEPGResult != nil {
		t.Fatalf("historical lookup unexpectedly populated liveEPGResult: %+v", ex.liveEPGResult)
	}
	if got := a.liveEPGLookup(); got != nil {
		t.Fatalf("liveEPGLookup while browsing historical date = %+v, want nil", got)
	}

	// 2. User returns from DIYP backfill to Today; loadPlayerEPGForDateAsync
	// clears epgSelectedDate before the Today lookup completes.
	a.loadPlayerEPGForDateAsync(now, false)
	if !ex.epgSelectedDate.IsZero() {
		t.Fatalf("returning to Today did not clear epgSelectedDate: %v", ex.epgSelectedDate)
	}
	// While Today is still loading, historical epgResult must not leak as the live guide.
	if got := a.liveEPGLookup(); got != nil {
		t.Fatalf("liveEPGLookup leaked historical guide while Today was loading: %+v", got)
	}

	// 3. Today's lookup fails with no prior live guide: historical result must NOT
	// be copied into liveEPGResult.
	failedToday := &epg.LookupResult{Failed: true}
	a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, now, failedToday)

	if ex.liveEPGResult != nil {
		t.Fatalf("failed Today lookup stored historical guide in liveEPGResult: %+v", ex.liveEPGResult)
	}
	if a.player.epgResult != failedToday {
		t.Fatal("displayed epgResult was not updated with Today failure diagnostics")
	}
	if got := a.liveEPGLookup(); got == historical {
		t.Fatal("liveEPGLookup returned historical guide after failed Today lookup")
	}
	if cur, _ := a.currentAndNextLiveEPGAt(now); cur != nil {
		t.Fatalf("currentAndNextLiveEPGAt returned programme %+v after failed Today lookup", cur)
	}
}
