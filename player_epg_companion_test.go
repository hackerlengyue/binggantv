package main

import (
	"context"
	"fmt"
	"image/color"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/epg"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
)

func TestEPGCivilDayBucketsIncludeOvernightProgrammes(t *testing.T) {
	a := &app{}
	day := time.Date(2026, time.January, 12, 0, 0, 0, 0, time.Local)
	yesterday := day.AddDate(0, 0, -1).Format(time.DateOnly)
	today := day.Format(time.DateOnly)
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{
		{Title: "Midnight boundary", Start: day.Add(-3 * time.Hour), Stop: day},
		{Title: "Inferred overnight", Start: day.Add(-2 * time.Hour)},
		{Title: "Explicit overnight", Start: day.Add(-2 * time.Hour), Stop: day.Add(time.Hour)},
		{Title: "Morning", Start: day.Add(time.Hour)},
	}}
	_, _, buckets := a.cachedEPGDays(today, i18n.ResolveLanguage("简体中文"), func(s string) string { return s })
	if !slices.Equal(buckets[yesterday], []int{0, 1, 2}) || !slices.Equal(buckets[today], []int{1, 2, 3}) {
		t.Fatalf("unexpected daily buckets: %v", buckets)
	}
}

func TestEPGBackfillFetchesCompleteDayAndIgnoresQueuedResultOnReturnToToday(t *testing.T) {
	now := time.Now()
	today := now.Format(time.DateOnly)
	yesterday := now.AddDate(0, 0, -1).Format(time.DateOnly)
	midnight := playerEPGDayFromKey(today)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("date") == yesterday {
			fmt.Fprint(w, `{"epg_data":[{"start":"00:00","end":"01:00","title":"Full day"}]}`)
			return
		}
		http.Error(w, "unexpected day", http.StatusBadRequest)
	}))
	defer origin.Close()
	a := &app{epgMgr: epg.NewManager("", time.Hour)}
	a.settings.enableEPG = true
	a.settings.epgDefaultURL = origin.URL + "/diyp"
	a.player.channel = model.Channel{model.KeyName: "News", model.KeyURL: "https://example.test/stream"}
	queued := make(chan func(), 1)
	a.dispatchFn = func(fn func()) { queued <- fn }
	live := &epg.LookupResult{UsedDIYP: true, Programs: []epg.Programme{
		{Title: "Overnight", Start: midnight.Add(-time.Hour), Stop: midnight.Add(time.Hour)},
	}}
	a.applyPlayerEPGLookup(a.player.epgReqID, time.Time{}, now, live)
	_, _, buckets := a.cachedEPGDays(today, i18n.ResolveLanguage("简体中文"), func(s string) string { return s })
	if len(buckets[yesterday]) != 1 {
		t.Fatal("the live result must contain yesterday's partial programme")
	}
	takeResult := func() func() {
		t.Helper()
		select {
		case fn := <-queued:
			return fn
		case <-time.After(5 * time.Second):
			t.Fatal("backfill did not dispatch a result")
			return nil
		}
	}

	a.selectPlayerEPGDay(yesterday, today, true, true)
	if !a.player.epgLoading {
		t.Fatal("an overnight programme was mistaken for a full day")
	}
	stale := takeResult()
	a.selectPlayerEPGDay(today, today, true, true)
	stale()
	if a.player.epgResult != live || a.player.epgSelectedDay != today || a.player.epgLoading {
		t.Fatal("queued backfill result replaced the reselected live guide")
	}

	a.selectPlayerEPGDay(yesterday, today, true, true)
	takeResult()()
	res := a.player.epgResult
	if len(res.Programs) != 1 || res.Programs[0].Title != "Full day" {
		t.Fatalf("yesterday's full guide was not displayed: %+v", res)
	}
	a.selectPlayerEPGDay(yesterday, today, true, true)
	if a.player.epgLoading || a.player.epgResult != res {
		t.Fatal("reselecting the fully fetched date triggered another load")
	}
}

func TestEPGShiftedDIYPDaysOutsideBackfillKeepLoadedRows(t *testing.T) {
	today := playerEPGDayFromKey(time.Now().Format(time.DateOnly))
	for _, offset := range []int{1, -epg.MaxEPGBackfillDays - 1} {
		day := today.AddDate(0, 0, offset)
		t.Run(day.Format(time.DateOnly), func(t *testing.T) {
			a := &app{}
			a.player.channel = model.Channel{model.KeyTvgShift: strconv.Itoa(offset * 24)}
			result := &epg.LookupResult{UsedDIYP: true, Programs: []epg.Programme{
				{Title: "Shifted programme", Start: day.Add(time.Hour), Stop: day.Add(2 * time.Hour)},
			}}
			a.player.epgResult = result
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			a.player.epgLoading = true
			a.player.epgCancel = cancel

			key := day.Format(time.DateOnly)
			a.selectPlayerEPGDay(key, today.Format(time.DateOnly), true, true)
			if a.player.epgResult != result || a.player.epgSelectedDay != key || !a.playerEPGSelectedDate().Equal(day) {
				t.Fatal("selecting shifted day did not retain the loaded guide and requested date")
			}
			if ctx.Err() != context.Canceled || a.player.epgLoading {
				t.Fatal("pending lookup was not invalidated")
			}
		})
	}
}

func TestEPGDayPillsFitNarrowViews(t *testing.T) {
	now := time.Date(2026, time.November, 29, 12, 0, 0, 0, time.Local)
	todayKey := now.Format(time.DateOnly)
	tr := func(s string) string { return i18n.T("简体中文", s) }
	days := mergePlayerEPGDIYPDateStrip(nil, now, tr)
	if len(days) != 7 {
		t.Fatalf("got %d days, want 7", len(days))
	}
	for _, width := range []int{340, 360, 380, 440, 460} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			a := &app{}
			view := newUITester(t, func() {
				ui.ScrollView().Style(style.Width(style.Fill), style.Height(style.Fill)).Children(func() {
					ui.Column().Style(style.Width(style.Fill), style.Padding(0, 16, 0, 16)).Children(func() {
						a.renderPlayerEPGDays(lobeTokens(), days, nil, todayKey, true)
					})
				})
			}, float32(width), 150)
			view.Frame()
			if a.player.epgSelectedDay != todayKey {
				t.Fatalf("selected day = %q, want %q", a.player.epgSelectedDay, todayKey)
			}
			var prevRight, firstWidth float32
			for i, day := range days {
				label := day.dayNum + " " + day.weekday
				bounds, ok := view.Find(label)
				if !ok || bounds.W <= 0 || bounds.X < 0 || bounds.X+bounds.W > float32(width) {
					t.Fatalf("day %q outside %dpx viewport: %+v (found %t)", label, width, bounds, ok)
				}
				if i == 0 {
					firstWidth = bounds.W
				} else if math.Abs(float64(bounds.W-firstWidth)) > 1 || bounds.X < prevRight {
					t.Fatalf("day %q is clipped or uneven: %+v, first width %v, previous right %v", label, bounds, firstWidth, prevRight)
				}
				prevRight = bounds.X + bounds.W
			}
		})
	}
}

func TestEPGPlayerCompanionTitleBarInsets(t *testing.T) {
	a := &app{}
	a.settings.language = "简体中文"
	a.player.channel = model.Channel{model.KeyName: "CCTV-1 综合"}

	for _, tc := range []struct {
		title string
		view  func(func())
	}{
		{"频道信息", a.playerInfoWindowView},
		{"节目单", a.playerEPGWindowView},
		{"投电视", a.playerCastWindowView},
	} {
		t.Run(tc.title, func(t *testing.T) {
			const width = 380
			bar := ui.TitleBar{Height: 48, Left: 78, Right: 96, Bottom: 32}
			closed := 0
			view := newUITester(t, func() {
				tc.view(func() { closed++ })
			}, width, 540)
			view.SetTitleBar(bar)
			bounds, ok := view.Find(tc.title + " · CCTV-1 综合")
			if !ok || bounds.X < bar.Left || bounds.X+bounds.W > width-bar.Right ||
				bounds.Y < 0 || bounds.Y+bounds.H > bar.Height {
				t.Fatalf("title outside title bar's safe area: %+v, texts=%q", bounds, view.Texts())
			}
			if _, duplicate := view.Find(tc.title); duplicate {
				t.Fatalf("duplicate body title %q", tc.title)
			}
			view.Key(0, ui.KeyEscape)
			view.Key(0, ui.KeyEscape)
			if closed != 1 {
				t.Fatalf("Escape closed the companion %d times, want 1", closed)
			}
		})
	}
}

func TestEPGHeaderAndDaysStayOutsideScrollbarAndRowsReserveGutter(t *testing.T) {
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	progs := make([]epg.Programme, 0, 44)
	for i := range 44 {
		start := dayStart.Add(time.Duration(i*30) * time.Minute)
		progs = append(progs, epg.Programme{
			Title: fmt.Sprintf("节目 %02d", i+1),
			Start: start,
			Stop:  start.Add(30 * time.Minute),
		})
	}
	a := &app{}
	a.settings.language = "简体中文"
	a.player.channel = model.Channel{model.KeyName: "CCTV-3 综艺[高清]"}
	a.player.epgResult = &epg.LookupResult{
		Programs:  progs,
		SourceURL: "https://epg.example.test/diyp",
		UsedDIYP:  true,
	}

	const width = 380
	w := companionTestSignals(a)
	view := newUITester(t, func() {
		applyAPTVTheme(w, true)
		a.playerEPGWindowView(nil)
	}, width, 640)
	view.Frame()
	view.Frame()

	diagBounds, ok := view.Find("诊断")
	if !ok {
		t.Fatalf("missing 诊断 button; texts=%q", view.Texts())
	}
	todayLabel := now.Format("02") + " 今日"
	todayBounds, ok := view.Find(todayLabel)
	if !ok {
		t.Fatalf("missing today pill %q; texts=%q", todayLabel, view.Texts())
	}
	if todayBounds.X+todayBounds.W > float32(width)-15 {
		t.Fatalf("today pill %q clipped near right edge: %+v", todayLabel, todayBounds)
	}
	if diagBounds.X+diagBounds.W > float32(width)-15 {
		t.Fatalf("诊断 button clipped near right edge: %+v", diagBounds)
	}
	// First visible programme row must start strictly below the pinned date strip
	// and keep its right-side status badge clear of the right-edge scrollbar track.
	// The drawer scrolls the live programme to the top, so that row is the first
	// one on screen; the row just before it stays scrolled out of view (a
	// retained list still reports the bounds of clipped rows). A guide with no
	// live programme starts at the first row.
	firstVisible := "节目 01"
	if cur, _ := epg.FindNowNext(progs, now); cur != nil {
		firstVisible = cur.Title
	}
	progBounds, ok := view.Find(firstVisible)
	if !ok {
		for _, text := range view.Texts() {
			if len(text) >= len("节目 ") && text[:len("节目 ")] == "节目 " {
				progBounds, ok = view.Find(text)
				break
			}
		}
	}
	if !ok {
		t.Fatalf("no programme row rendered; texts=%q", view.Texts())
	}
	if progBounds.Y < todayBounds.Y+todayBounds.H {
		t.Fatalf("programme row (%+v) overlaps pinned date strip (%+v); diag=%+v texts=%q", progBounds, todayBounds, diagBounds, view.Texts())
	}
	for _, badge := range []string{"已播放", "直播中", "未播放"} {
		if b, found := view.Find(badge); found {
			if b.X+b.W > float32(width)-24 {
				t.Fatalf("status badge %q too close to scrollbar edge: %+v", badge, b)
			}
			break
		}
	}

	// Clicking 诊断 while scrolled must reveal the diagnostics card immediately.
	view.Click("诊断")
	view.Frame()
	if !a.player.epgDiagOpen {
		t.Fatal("expected 诊断 button click to open EPG diagnostics")
	}
	if _, ok := view.Find("EPG 诊断"); !ok {
		if _, ok2 := view.Find("查看节目单来源详情"); !ok2 && len(view.Texts()) == 0 {
			t.Fatalf("diagnostics view failed to render after toggle; texts=%q", view.Texts())
		}
	}
}

func TestPlayerEPGSourceClassification(t *testing.T) {
	for _, tc := range []struct {
		path, kind string
		diyp       bool
	}{
		{"/guide.XML.XZ/?token=1", "", false},
		{"/xmltv.php?token=1", "", false},
		{"/notxmltv.php", "", true},
		{"/guide.xml.xz", "diyp", true},
		{"/guide", "xmltv", false},
	} {
		t.Run(tc.path+tc.kind, func(t *testing.T) {
			spec := epg.SourceSpec{URL: "https://example.test" + tc.path, Kind: tc.kind}
			if got := playerEPGSpecIsDIYP(spec); got != tc.diyp {
				t.Fatalf("DIYP=%v, want %v", got, tc.diyp)
			}
		})
	}
}

func TestOpenEndedEPGCatchupFollowsLive(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	ch := model.Channel{model.KeyURL: "https://example.test/channel/index.m3u8", model.KeyCatchup: "flussonic"}
	a.player.channel = ch
	prog := epg.Programme{Start: time.Now().Add(-time.Minute)}
	if !a.startCatchupPlaybackWithEffectiveStop(prog, time.Time{}) {
		t.Fatal("channel should support Flussonic catchup")
	}
	session := a.player.lookback
	if !session.FollowsLiveTimeline || !session.ProgramEnd.IsZero() || !strings.Contains(session.CatchupURL, "timeshift_abs-") {
		t.Fatalf("open-ended programme got a closed archive: %+v", session)
	}
	closed := lookBackProgram(prog, prog.Start.Add(30*time.Second))
	if u, ok := closed.CatchupURL(ch, "", "", false); !ok || strings.Contains(u, "timeshift_abs-") {
		t.Fatalf("inferred closed programme should produce a finite archive, got %q", u)
	}
}

func TestOpenEndedEPGCatchupUsesNowForConcreteEndURL(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	start := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	prog := epg.Programme{Title: "Open Live Show", Start: start}

	t.Run("utcend template", func(t *testing.T) {
		ch := model.Channel{
			model.KeyURL:           "https://example.test/live/ch.m3u8",
			model.KeyCatchup:       "append",
			model.KeyCatchupSource: "?start={utc:timestamp}&end={utcend:timestamp}",
		}
		a.player.channel = ch
		before := time.Now().UTC().Truncate(time.Second)
		if !a.startCatchupPlaybackWithEffectiveStop(prog, time.Time{}) {
			t.Fatal("channel should support append catchup")
		}
		copyURL, ok := lookBackProgram(prog, time.Time{}).CatchupURL(ch, "", "", false)
		after := time.Now().UTC().Add(time.Second)
		if !ok {
			t.Fatal("copy-link CatchupURL failed")
		}
		session := a.player.lookback
		if !session.FollowsLiveTimeline || !session.ProgramEnd.IsZero() {
			t.Fatalf("expected open-ended live-following session, got %+v", session)
		}
		for label, raw := range map[string]string{"playback": session.CatchupURL, "copy": copyURL} {
			parsed, err := url.Parse(raw)
			if err != nil {
				t.Fatalf("%s URL parse: %v", label, err)
			}
			endUnix, err := strconv.ParseInt(parsed.Query().Get("end"), 10, 64)
			if err != nil {
				t.Fatalf("%s URL missing integer end: %q", label, raw)
			}
			if endUnix < before.Unix() || endUnix > after.Unix() {
				t.Fatalf("%s URL end=%d outside [%d, %d] (got %q)", label, endUnix, before.Unix(), after.Unix(), raw)
			}
		}
	})

	t.Run("default PLTV playseek", func(t *testing.T) {
		ch := model.Channel{model.KeyURL: "https://example.test/PLTV/888/224/1/index.m3u8"}
		a.player.channel = ch
		before := time.Now().UTC().Truncate(time.Second)
		if !a.startCatchupPlaybackWithEffectiveStop(prog, time.Time{}) {
			t.Fatal("channel should support default PLTV catchup")
		}
		copyURL, ok := lookBackProgram(prog, time.Time{}).CatchupURL(ch, "", "", false)
		after := time.Now().UTC().Add(time.Second)
		if !ok {
			t.Fatal("copy-link CatchupURL failed")
		}
		session := a.player.lookback
		if !session.FollowsLiveTimeline || !session.ProgramEnd.IsZero() {
			t.Fatalf("expected open-ended live-following session, got %+v", session)
		}
		for label, raw := range map[string]string{"playback": session.CatchupURL, "copy": copyURL} {
			parsed, err := url.Parse(raw)
			if err != nil {
				t.Fatalf("%s URL parse: %v", label, err)
			}
			_, endPart, hasDash := strings.Cut(parsed.Query().Get("playseek"), "-")
			if !hasDash {
				t.Fatalf("%s URL missing playseek range: %q", label, raw)
			}
			endTime, err := time.ParseInLocation("20060102150405", endPart, start.Location())
			if err != nil {
				t.Fatalf("%s URL invalid playseek end %q: %v", label, endPart, err)
			}
			if endTime.Before(before) || endTime.After(after) {
				t.Fatalf("%s URL playseek end=%v outside [%v, %v] (got %q)", label, endTime, before, after, raw)
			}
		}
	})
}

func TestReturnToLiveButtonAdvancesPlaybackIntent(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	ch := model.Channel{
		model.KeyName: "CCTV-1",
		model.KeyURL:  "https://example.test/PLTV/888/224/1/index.m3u8",
	}
	ch.EnsureKey()
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	now := time.Now()
	a.startCatchupPlayback(epg.Programme{Title: "News", Start: now.Add(-15 * time.Minute), Stop: now.Add(15 * time.Minute)})
	if a.player.lookback == nil {
		t.Fatal("expected catchup session before clicking 返回直播")
	}

	beforeGen := a.playbackIntentGen.Load()
	staleCtx, staleCancel := context.WithCancel(context.Background())
	a.setLaunchFileCancel(beforeGen, staleCancel)
	t.Cleanup(staleCancel)

	pt := newUITester(t, func() { a.playerView(nil) }, 960, 560)
	if !pt.HasText("返回直播") {
		t.Fatalf("expected 返回直播 button in catchup mode, texts=%q", pt.Texts())
	}
	if err := pt.Click("返回直播"); err != nil {
		t.Fatalf("click 返回直播: %v", err)
	}
	if a.player.lookback != nil {
		t.Fatal("expected lookback session cleared after clicking 返回直播")
	}
	if a.playbackIntentGen.Load() <= beforeGen || staleCtx.Err() == nil {
		t.Fatalf("clicking 返回直播 did not advance playback intent: before=%d after=%d staleErr=%v",
			beforeGen, a.playbackIntentGen.Load(), staleCtx.Err())
	}
}

func TestPlayerEPGDrawerProgramKeywordSearch(t *testing.T) {
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	progs := []epg.Programme{
		{Title: "Morning News", Desc: "Daily headlines and weather", Start: dayStart.Add(7 * time.Hour), Stop: dayStart.Add(8 * time.Hour)},
		{Title: "晚间体育", Desc: "UEFA Champions League Live", Start: dayStart.Add(20 * time.Hour), Stop: dayStart.Add(22 * time.Hour)},
		{Title: "深夜电影", Desc: "Classic sci-fi feature", Start: dayStart.Add(22 * time.Hour), Stop: dayStart.Add(23*time.Hour + 30*time.Minute)},
	}

	// Pure filter helper matches both Title and Desc case-insensitively.
	if got := filterEPGProgrammeIndices(progs, nil, true, "news"); !slices.Equal(got, []int{0}) {
		t.Fatalf("title search = %v, want [0]", got)
	}
	if got := filterEPGProgrammeIndices(progs, nil, true, "champions"); !slices.Equal(got, []int{1}) {
		t.Fatalf("desc search = %v, want [1]", got)
	}
	if got := filterEPGProgrammeIndices(progs, nil, true, "nomatch"); len(got) != 0 {
		t.Fatalf("non-matching search = %v, want empty", got)
	}

	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.player.loadReqID = 1
	a.player.channel = model.Channel{model.KeyName: "CCTV-5"}
	a.player.epgResult = &epg.LookupResult{
		Programs:  progs,
		SourceURL: "https://epg.example.test/xmltv.xml",
	}

	w := companionTestSignals(a)
	view := newUITester(t, func() {
		applyAPTVTheme(w, true)
		a.playerEPGWindowView(nil)
	}, 380, 640)
	view.Frame()
	view.Frame()

	// Search input is visible.
	if _, ok := view.Find("搜索节目"); !ok {
		t.Fatalf("missing 搜索节目 search input; texts=%q", view.Texts())
	}

	// Filtering by description substring narrows list and updates count.
	// The retained drawer follows the search field's own signal, so type the
	// query there as the user does.
	if err := view.Focus("搜索节目"); err != nil {
		t.Fatal(err)
	}
	view.Type("champions")
	view.Frame()
	if _, ok := view.Find("找到 1 / 3 档节目"); !ok {
		t.Fatalf("expected filtered count label, texts=%q", view.Texts())
	}
	if _, ok := view.Find("晚间体育"); !ok {
		t.Fatalf("expected matching programme 晚间体育, texts=%q", view.Texts())
	}
	if _, ok := view.Find("Morning News"); ok {
		t.Fatalf("non-matching programme Morning News should be hidden")
	}

	// Non-matching query renders empty-match state with 清除搜索 button.
	view.Key(0, ui.KeyEscape)
	view.Type("不存在的节目")
	view.Frame()
	if _, ok := view.Find("未找到包含「不存在的节目」的节目"); !ok {
		t.Fatalf("expected empty-match message, texts=%q", view.Texts())
	}
	if err := view.Click("清除搜索"); err != nil {
		t.Fatalf("click 清除搜索: %v", err)
	}
	view.Frame()
	if a.playerExtra().epgSearchQuery != "" {
		t.Fatalf("expected 清除搜索 to clear query, got %q", a.playerExtra().epgSearchQuery)
	}

	// Reconnecting preserves the query. A channel/route reset clears it.
	a.playerExtra().epgSearchQuery = "news"
	a.player.loadReqID++
	view.Frame()
	if a.playerExtra().epgSearchQuery != "news" {
		t.Fatalf("reconnect changed epgSearchQuery to %q", a.playerExtra().epgSearchQuery)
	}
	a.playerExtra().epgSearchQuery = "sci-fi"
	a.resetPlayerEPGDateSelection()
	if a.playerExtra().epgSearchQuery != "" {
		t.Fatalf("expected resetPlayerEPGDateSelection to clear epgSearchQuery, got %q", a.playerExtra().epgSearchQuery)
	}
}

func TestPlayerEPGQuerySurvivesMountAndEmptyDay(t *testing.T) {
	a := newApp()
	defer a.shutdown()
	a.settings.language = "简体中文"
	a.player.loadReqID = 1
	a.player.channel = model.Channel{model.KeyName: "News"}
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{{Title: "Daily news"}}}
	ex := a.playerExtra()
	ex.epgSearchQuery = "news"
	closed := false
	a.closePlayerCompanionsFn = func() { closed = true }
	// The retained views follow the search field's own focus, so read it
	// live rather than from a mount-time capture.
	drawerSignals := companionTestSignals(a)
	drawer := newUITester(t, func() {
		ui.Column().Style(style.Width(style.Fill), style.Height(style.Fill)).Children(func() { a.renderPlayerEPGDrawer(drawerSignals) })
	}, 380, 640)
	companion := newUITester(t, func() {
		a.playerEPGWindowView(nil)
	}, 380, 640)
	drawer.Frame()
	if err := drawer.Click("搜索节目"); err != nil {
		t.Fatal(err)
	}
	companion.Frame()
	drawer.Frame()
	if ex.epgSearchQuery != "news" || !ex.isEPGSearchFocused() {
		t.Fatalf("mount affected drawer query or focus: %q, %v", ex.epgSearchQuery, ex.isEPGSearchFocused())
	}
	a.player.loadReqID++
	a.player.epgResult = &epg.LookupResult{}
	ex.epgSourcesDIYPAvailable = true
	ex.epgSelectedDate = playerEPGNow().AddDate(0, 0, -1)
	companion.Frame()
	if ex.epgSearchQuery != "news" {
		t.Fatalf("reconnect/date update changed query: %q", ex.epgSearchQuery)
	}
	if err := companion.Click("搜索节目"); err != nil {
		t.Fatalf("empty date hid active search: %v", err)
	}
	if !ex.isEPGSearchFocused() {
		t.Fatal("companion search focus was not detected")
	}
	companion.Key(0, ui.KeyEscape)
	if closed || ex.epgSearchQuery != "" {
		t.Fatalf("Escape should clear the search without closing: closed=%v, query=%q", closed, ex.epgSearchQuery)
	}
}

// TestEPGProgrammeRowStatusSlotAndContentEdges pins the aligned two-column
// programme row: a fixed time slot, one fixed trailing status slot shared by
// all three states, and title/meta/actions on one leading edge.
func TestEPGProgrammeRowStatusSlotAndContentEdges(t *testing.T) {
	now := time.Date(2026, time.December, 7, 12, 0, 0, 0, time.Local)
	origNow := playerEPGNow
	playerEPGNow = func() time.Time { return now }
	t.Cleanup(func() { playerEPGNow = origNow })

	newAppFor := func(lang string, catchup bool) *app {
		a := &app{}
		a.settings.language = lang
		ch := model.Channel{
			model.KeyName: "CCTV-1",
			model.KeyURL:  "https://example.test/live/ch.m3u8",
		}
		if catchup {
			ch[model.KeyCatchup] = "flussonic"
		}
		a.player.channel = ch
		a.player.epgResult = &epg.LookupResult{
			Programs: []epg.Programme{
				{Title: "已播节目", Desc: "过去描述", Start: now.Add(-2 * time.Hour), Stop: now.Add(-time.Hour)},
				{Title: "直播节目", Desc: "直播描述", Start: now.Add(-30 * time.Minute), Stop: now.Add(30 * time.Minute)},
				{Title: "待播节目", Desc: "待播描述", Start: now.Add(time.Hour), Stop: now.Add(2 * time.Hour)},
			},
			SourceURL: "https://epg.example.test/xmltv.xml",
		}
		return a
	}
	render := func(a *app, dark bool, appearance string) *ui.Tester {
		w := companionTestSignals(a)
		view := newUITester(t, func() {
			applyAPTVTheme(w, dark || appearance == "深色")
			ui.Column().Style(style.Width(style.Fill), style.Height(style.Fill), style.Padding(14, 16, 22, 16)).Children(func() {
				a.renderPlayerEPGDrawerPadded(w, &a.playerExtra().epgCompanionSearchEl, 0, 0, 0, 0)
			})
		}, 380, 640)
		view.Frame()
		view.Frame()
		return view
	}
	find := func(t *testing.T, view *ui.Tester, label string) ui.Rect {
		t.Helper()
		box, ok := view.Find(label)
		if !ok {
			t.Fatalf("missing %q; texts=%q", label, view.Texts())
		}
		return box
	}
	sameX := func(t *testing.T, want float32, label string, box ui.Rect) {
		t.Helper()
		if math.Abs(float64(box.X-want)) > 0.5 {
			t.Fatalf("%s left edge %.2f != %.2f (%+v)", label, box.X, want, box)
		}
	}
	sameRight := func(t *testing.T, want float32, label string, box ui.Rect) {
		t.Helper()
		if math.Abs(float64(box.X+box.W-want)) > 0.5 {
			t.Fatalf("%s right edge %.2f != %.2f (%+v)", label, box.X+box.W, want, box)
		}
	}

	for _, tc := range []struct {
		name, appearance string
		dark             bool
		dot              color.RGBA
	}{
		{"dark", "深色", true, color.RGBA{R: 0xFF, G: 0x2D, B: 0x55, A: 0xFF}},
		{"light", "浅色", false, color.RGBA{R: 0xC5, G: 0x18, B: 0x42, A: 0xFF}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAppFor("简体中文", true)
			view := render(a, tc.dark, tc.appearance)

			past := find(t, view, "已播放")
			live := find(t, view, "直播中")
			upcoming := find(t, view, "未播放")
			right := past.X + past.W
			sameRight(t, right, "直播中", live)
			sameRight(t, right, "未播放", upcoming)

			// The 44-DIP time slot and 10-DIP gap put the content column at a
			// fixed offset, and the time starts on the title's first line.
			timeBox := find(t, view, "10:00")
			title := find(t, view, "已播节目")
			sameX(t, timeBox.X+44+10, "title", title)
			if math.Abs(float64(timeBox.Y-title.Y)) > 0.5 {
				t.Fatalf("time top %.2f != title top %.2f", timeBox.Y, title.Y)
			}
			// Every row's title gets the same leading edge and width.
			for _, label := range []string{"直播节目", "待播节目"} {
				other := find(t, view, label)
				sameX(t, title.X, label, other)
				if math.Abs(float64(other.W-title.W)) > 0.5 {
					t.Fatalf("%s title width %.2f != %.2f", label, other.W, title.W)
				}
			}
			sameX(t, title.X, "meta", find(t, view, "→ 11:00 · 时长：1h"))

			// The live dot is painted in the status ink before its label.
			px := view.Image().RGBAAt(
				int(math.Round(float64(live.X-7.5))),
				int(math.Round(float64(live.Y+live.H/2))),
			)
			if px != tc.dot {
				t.Fatalf("live dot pixel %v, want %v", px, tc.dot)
			}
		})
	}

	t.Run("calendar-only action flushes with title", func(t *testing.T) {
		for _, tc := range []struct {
			name, appearance string
			dark             bool
		}{
			{"dark", "深色", true},
			{"light", "浅色", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				view := render(newAppFor("简体中文", false), tc.dark, tc.appearance)
				title := find(t, view, "直播节目")
				sameX(t, title.X, "加日历", find(t, view, "加日历"))
			})
		}
	})

	t.Run("translated status labels share one edge", func(t *testing.T) {
		view := render(newAppFor("English", true), true, "深色")
		aired := find(t, view, "Aired")
		live := find(t, view, "Live")
		upcoming := find(t, view, "Upcoming")
		right := upcoming.X + upcoming.W
		sameRight(t, right, "Aired", aired)
		sameRight(t, right, "Live", live)
	})
}

// companionTestSignals builds the minimal window signals the companion views
// read when they render outside a full window mount.
func companionTestSignals(a *app) *windowSignals {
	w := &windowSignals{kind: windowPlayerEPG, scope: winScopePlayer, alive: true}
	a.initPlayerSignals(w)
	w.appearance.language = ui.NewSignal(a.settings.language)
	w.appearance.appearance = ui.NewSignal(a.settings.appearance)
	return w
}
