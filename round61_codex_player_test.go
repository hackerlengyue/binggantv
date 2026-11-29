package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/epg"
	"kankan/internal/model"
)

// TestRound61CodexPlayerEnginePlanDisableProbeEscalation pins the shared
// playback engine plan: only the "自动 1" System-fallback retry may pin
// DisableProbeEscalation, because that retry exists to run the System engine
// and must not let the relay probe escalate an extensionless HTTP stream back
// into the FFmpeg engine that already failed.
func TestRound61CodexPlayerEnginePlanDisableProbeEscalation(t *testing.T) {
	cases := []struct {
		name          string
		defaultPlayer string
		triedEnhanced bool
		triedSystem   bool
		triedCompat   bool
		secondOpen    bool
		wantForce     bool
		wantTranscode bool
		wantSecond    bool
		wantDisable   bool
	}{
		{
			name:          "auto2 first attempt stays on enhanced without probe pin",
			defaultPlayer: "自动 2", secondOpen: true,
			wantForce: true, wantSecond: true,
		},
		{
			name:          "auto2 system fallback retry pins the probe",
			defaultPlayer: "自动 2", triedSystem: true, secondOpen: true,
			wantSecond: true, wantDisable: true,
		},
		{
			name:          "auto2 system fallback retry without second open",
			defaultPlayer: "自动 2", triedSystem: true,
			wantDisable: true,
		},
		{
			name:          "auto1 first attempt stays on system without probe pin",
			defaultPlayer: "自动 1", secondOpen: true,
			wantSecond: true,
		},
		{
			name:          "auto1 enhanced fallback forces ffmpeg without probe pin",
			defaultPlayer: "自动 1", triedEnhanced: true, secondOpen: true,
			wantForce: true, wantSecond: true,
		},
		{
			name:          "enhanced player pinned to ffmpeg",
			defaultPlayer: "增强播放器", secondOpen: true,
			wantForce: true, wantSecond: true,
		},
		{
			name:          "system player pinned to the proxy path",
			defaultPlayer: "系统播放器", secondOpen: true,
			wantSecond: true,
		},
		{
			name:          "compat transcode keeps ffmpeg and second open off",
			defaultPlayer: "自动 2", triedEnhanced: true, triedCompat: true, secondOpen: true,
			wantForce: true, wantTranscode: true,
		},
		{
			name:          "compat after the system retry is not a system fallback",
			defaultPlayer: "自动 2", triedEnhanced: true, triedSystem: true, triedCompat: true, secondOpen: true,
			wantForce: true, wantTranscode: true,
		},
	}

	a := newTestAppWithStore(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decision := planPlaybackEngine(tc.defaultPlayer, tc.triedEnhanced, tc.triedSystem, tc.triedCompat, tc.secondOpen)
			if decision.ForceTransmux != tc.wantForce ||
				decision.TranscodeVideo != tc.wantTranscode ||
				decision.SecondOpen != tc.wantSecond ||
				decision.DisableProbeEscalation != tc.wantDisable {
				t.Fatalf("planPlaybackEngine(%q, enh=%t, sys=%t, compat=%t, second=%t) = %+v; want force=%t transcode=%t second=%t disableProbe=%t",
					tc.defaultPlayer, tc.triedEnhanced, tc.triedSystem, tc.triedCompat, tc.secondOpen, decision,
					tc.wantForce, tc.wantTranscode, tc.wantSecond, tc.wantDisable)
			}

			// The tuple wrapper must keep matching the full plan exactly.
			force, transcode, second := playbackEnginePlan(tc.defaultPlayer, tc.triedEnhanced, tc.triedSystem, tc.triedCompat, tc.secondOpen)
			if force != decision.ForceTransmux || transcode != decision.TranscodeVideo || second != decision.SecondOpen {
				t.Fatalf("playbackEnginePlan tuple = (%t, %t, %t), full plan = %+v", force, transcode, second, decision)
			}

			// The main player reads the same rule from its own fallback flags.
			a.settings.defaultPlayer = tc.defaultPlayer
			a.settings.secondOpen = tc.secondOpen
			a.player.triedEnhancedFallback = tc.triedEnhanced
			a.player.triedSystemFallback = tc.triedSystem
			a.player.triedCompatTranscode = tc.triedCompat
			got := a.playerEngineDecision()
			if got != decision {
				t.Fatalf("playerEngineDecision() = %+v, want %+v", got, decision)
			}
			if got.DisableProbeEscalation != tc.wantDisable {
				t.Fatalf("playerEngineDecision().DisableProbeEscalation = %t, want %t", got.DisableProbeEscalation, tc.wantDisable)
			}
			force, transcode, second = a.playerEnginePlan()
			if force != tc.wantForce || transcode != tc.wantTranscode || second != tc.wantSecond {
				t.Fatalf("playerEnginePlan() = (%t, %t, %t); want (%t, %t, %t)",
					force, transcode, second, tc.wantForce, tc.wantTranscode, tc.wantSecond)
			}
		})
	}
}

// TestRound61CodexSplitEnginePlanDisableProbeEscalation pins the split window
// to the same rule: only its "自动 1" alt-engine (System) retry disables the
// relay probe escalation.
func TestRound61CodexSplitEnginePlanDisableProbeEscalation(t *testing.T) {
	cases := []struct {
		name          string
		defaultPlayer string
		triedAlt      bool
		wantForce     bool
		wantDisable   bool
	}{
		{name: "auto2 first engine forces the enhanced relay", defaultPlayer: "自动 2", wantForce: true},
		{name: "auto2 system retry pins the probe", defaultPlayer: "自动 2", triedAlt: true, wantDisable: true},
		{name: "auto1 first engine stays on the system proxy", defaultPlayer: "自动 1"},
		{name: "auto1 enhanced retry forces ffmpeg without a probe pin", defaultPlayer: "自动 1", triedAlt: true, wantForce: true},
		{name: "enhanced player stays pinned", defaultPlayer: "增强播放器", triedAlt: true, wantForce: true},
		{name: "system player never pins the probe", defaultPlayer: "系统播放器", triedAlt: true},
	}

	a := newTestAppWithStore(t)
	a.settings.secondOpen = false
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a.settings.defaultPlayer = tc.defaultPlayer
			decision := a.splitEngineDecision(tc.triedAlt)
			if decision.ForceTransmux != tc.wantForce || decision.DisableProbeEscalation != tc.wantDisable {
				t.Fatalf("splitEngineDecision(%q, alt=%t) = %+v; want force=%t disableProbe=%t",
					tc.defaultPlayer, tc.triedAlt, decision, tc.wantForce, tc.wantDisable)
			}
			if got := a.splitEnginePlan(tc.triedAlt); got != tc.wantForce {
				t.Fatalf("splitEnginePlan(%q, alt=%t) = %t, want %t", tc.defaultPlayer, tc.triedAlt, got, tc.wantForce)
			}
		})
	}
}

// round61SplitApp builds a split runtime with one assigned extensionless HTTP
// channel, ready for a fabricated startup failure.
func round61SplitApp(t *testing.T, rawURL string) (*app, *splitSlot) {
	t.Helper()
	a := newTestAppWithStore(t)
	t.Cleanup(a.closeSplitRuntime)
	a.settings.language = "简体中文"
	ch := model.Channel{model.KeyName: "Round61 分屏", model.KeyURL: rawURL}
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

// TestRound61CodexSplitSystemFallbackRetryPinsProbe drives the real split
// failure path for an extensionless HTTP stream: 自动 1 falls back to the
// System engine once, and the retry's plan must disable the probe escalation
// that would otherwise re-enter FFmpeg.
func TestRound61CodexSplitSystemFallbackRetryPinsProbe(t *testing.T) {
	a, slot := round61SplitApp(t, "http://example.test/round61/live")
	a.settings.defaultPlayer = "自动 2"
	a.settings.secondOpen = true

	calls := 0
	prev := splitSlotPlaybackFn
	splitSlotPlaybackFn = func(*app, int, model.Channel) { calls++ }
	t.Cleanup(func() { splitSlotPlaybackFn = prev })

	a.finishSplitStartup(slot.startID, a.splitState().windowGen, nil, errors.New("relay boom"))
	if !slot.triedAltEngine {
		t.Fatal("自动 1 split slot did not retry the System engine")
	}
	if calls != 1 || slot.errMsg != "" || !slot.loading {
		t.Fatalf("自动 1 split fallback = calls:%d err:%q loading:%t; want one retry in flight",
			calls, slot.errMsg, slot.loading)
	}

	decision := a.splitEngineDecision(slot.triedAltEngine)
	if decision.ForceTransmux {
		t.Fatal("自动 1 System retry still forced the FFmpeg relay")
	}
	if !decision.DisableProbeEscalation {
		t.Fatal("自动 1 System retry did not pin the probe against FFmpeg escalation")
	}
	if decision.SecondOpen != a.settings.secondOpen {
		t.Fatalf("自动 1 System retry SecondOpen = %t, want %t", decision.SecondOpen, a.settings.secondOpen)
	}
}

// round61DIYPScheduleServer serves a DIYP schedule for todayKey and an empty
// epg_data for every other day, mirroring a past backfill day with no
// programmes.
func round61DIYPScheduleServer(t *testing.T, todayKey string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		date := r.URL.Query().Get("date")
		ch := r.URL.Query().Get("ch")
		w.Header().Set("Content-Type", "application/json")
		if date == todayKey {
			fmt.Fprintf(w, `{"channel_name":%q,"date":%q,"epg_data":[{"start":"08:00","end":"09:00","title":"今日节目"}]}`, ch, date)
			return
		}
		fmt.Fprintf(w, `{"channel_name":%q,"date":%q,"epg_data":[]}`, ch, date)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// round61DIYPDrawerApp builds a hermetic player app whose default guide is an
// XML-looking URL that actually serves DIYP JSON, with a private cache.
func round61DIYPDrawerApp(t *testing.T, guideURL string) (*app, chan func()) {
	t.Helper()
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settings.enableEPG = true
	a.settings.useSystemHTTPProxy = false
	a.settings.useCustomProxy = false
	a.settings.epgDefaultURL = guideURL
	a.settings.epgBackupURL1 = ""
	a.settings.epgBackupURL2 = ""
	a.settings.epgBackupURL3 = ""
	a.epgMgr = epg.NewManager(t.TempDir(), 2*time.Hour)
	a.disableVideoOpen = true
	work := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { work <- fn }
	a.player.channel = model.Channel{
		model.KeyName: "CCTV-1",
		model.KeyURL:  "http://example.test/live.m3u8",
	}
	return a, work
}

// TestRound61CodexPlayerStickyDIYPBackfillStrip reproduces the empty backfill
// day: the .xml guide initially wins through DIYP, so the seven-day strip is
// visible; clicking a past date returns zero programmes (UsedDIYP=false), and
// the strip must stay visible so the user can click back to Today. A channel
// change clears the sticky evidence.
func TestRound61CodexPlayerStickyDIYPBackfillStrip(t *testing.T) {
	now := time.Now()
	loc := now.Location()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	todayKey := today.Format("2006-01-02")
	past := today.AddDate(0, 0, -1)
	pastKey := past.Format("2006-01-02")

	srv := round61DIYPScheduleServer(t, todayKey)
	a, work := round61DIYPDrawerApp(t, srv.URL+"/guide.xml")

	// The live lookup falls back to DIYP on the XML-looking URL and proves the
	// URL itself does not classify as DIYP.
	a.loadPlayerEPGAsync()
	round23Await(t, work)()
	if a.player.epgResult == nil || !a.player.epgResult.UsedDIYP {
		t.Fatalf("initial XML-looking guide did not win through DIYP: %+v", a.player.epgResult)
	}
	if a.playerExtra().epgSourcesDIYPAvailable {
		t.Fatal("an .xml guide URL must classify as XMLTV for this test")
	}
	if !a.playerExtra().epgRouteUsedDIYP {
		t.Fatal("a DIYP win did not record the route's sticky DIYP evidence")
	}
	if !a.playerHasDIYPSource() {
		t.Fatal("a DIYP win on an XML-looking URL did not enable the backfill strip")
	}

	// Clicking a past date asks DIYP for that day; the server has no
	// programmes, so the published result carries UsedDIYP=false.
	a.player.epgSelectedDay = pastKey
	a.loadPlayerEPGForDateAsync(past, false)
	round23Await(t, work)()

	if a.player.epgResult == nil {
		t.Fatal("empty backfill lookup left no result")
	}
	if a.player.epgResult.UsedDIYP {
		t.Fatalf("empty backfill lookup unexpectedly reported a DIYP win: %+v", a.player.epgResult)
	}
	if len(a.player.epgResult.Programs) != 0 {
		t.Fatalf("empty backfill lookup returned %d programmes, want 0", len(a.player.epgResult.Programs))
	}
	if got := a.playerEPGSelectedDate(); !got.Equal(past) {
		t.Fatalf("selected backfill date = %v, want %v", got, past)
	}
	if !a.playerExtra().epgRouteUsedDIYP {
		t.Fatal("an empty backfill day cleared the route's sticky DIYP evidence")
	}
	if !a.playerHasDIYPSource() {
		t.Fatal("an empty backfill day hid the seven-day strip and stranded the user off Today")
	}

	// The drawer still renders all seven chips, including Today's way back.
	view := ui.NewTester(func(c *ui.Context) { a.renderPlayerEPGDrawer(c) }, 760, 900)
	view.Frame()
	for i := 0; i < 7; i++ {
		day := today.AddDate(0, 0, -i)
		label := round60DayChipLabel(a.settings.language, today, day)
		if _, ok := view.Find(label); !ok {
			t.Fatalf("backfill chip %q missing after an empty DIYP day; texts=%q", label, view.Texts())
		}
	}
	todayLabel := round60DayChipLabel(a.settings.language, today, today)
	if _, ok := view.Find(todayLabel); !ok {
		t.Fatalf("Today chip %q missing after an empty DIYP day; texts=%q", todayLabel, view.Texts())
	}

	// Switching channel/route clears the sticky evidence with the rest of the
	// per-route EPG state.
	other := model.Channel{model.KeyName: "CCTV-2", model.KeyURL: "http://example.test/live2.m3u8"}
	other.EnsureKey()
	ch := a.player.channel
	a.player.playlist = []model.Channel{ch, other}
	a.player.playlistIdx = 0
	a.player.playlistConfigIDs = []string{"", ""}
	a.switchPlayerChannelInternal(1, false, false)

	if a.playerExtra().epgRouteUsedDIYP {
		t.Fatal("channel switch kept the previous channel's sticky DIYP evidence")
	}
	if a.player.epgResult != nil {
		t.Fatalf("channel switch kept the previous channel's guide: %+v", a.player.epgResult)
	}
	if a.playerHasDIYPSource() {
		t.Fatal("channel switch kept offering the previous channel's DIYP backfill strip")
	}
}
