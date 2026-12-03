package player

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
)

func TestOpenFlussonicEventsKeepRollingHLS(t *testing.T) {
	now := time.Unix(1700007200, 0)
	for _, tc := range []struct {
		path   string
		finite bool
	}{
		{"index-1700000000-now.m3u8", false},
		{"archive-1700000000-now.fmp4.m3u8", false},
		{"timeshift_abs-1700000000.m3u8", false},
		{"timeshift_rel-7200.ts", false},
		{"timeshift_rel/3600", false},
		{"timeshift_rel/invalid", true},
		{"timeshift_rel_video-3600.m3u8", false},
		{"timeshift_abs_video-1700000000.m3u8", false},
		{"timeshift_rel_mono-3600.m3u8", false},
		{"mono-timeshift_rel-3600.m3u8", false},
		{"mono-timeshift_abs-1700000000.m3u8", false},
		{"rewind-7200.m3u8", false},
		{"index-rewind-7200.m3u8", false},
		{"mono-rewind-7200.m3u8", false},
		{"tracks-v1a1-rewind-7200.m3u8", false},
		{"tracks-v1a1/rewind-7200.m3u8", false},
		{"rewind/3600/index.m3u8", false},
		{"rewind/3600/tracks-v1a1/mono.M3U8", false},
		{"rewind/3600/mpegts", false},
		{"rewind/2026/clip.mp4", true},
		{"ts/rewind/3600", false},
		{"ts/rewind/invalid", true},
		{"manifest-1700000000-now.mpd", false},
		{"archive-1700000000-now.mpd", false},
		{"archive-1700000000-now.MPD", false},
		{"timeshift_abs-1700000000.mpd", false},
		{"timeshift_rel-3600.mpd", false},
		{"rewind-7200.mpd", false},
		{"tracks-v1a1-rewind-7200-3600.m3u8", true},
		{"manifest-1700000000-3600.mpd", true},
		{"mono-timeshift_abs-invalid.m3u8", true},
		{"timeshift_rel_video-invalid.m3u8", true},
		{"archive-1700000000-3600.fmp4.m3u8", true},
		{"index-invalid-now.m3u8", true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			raw := "https://tv.example/channel/" + tc.path + "?token=x"
			session := LookBackSession{CatchupURL: raw, ProgramStart: now.Add(-2 * time.Hour), ProgramEnd: now.Add(-time.Hour)}
			if session.IsFinite(now) != tc.finite {
				t.Fatalf("session finite = %t, want %t", session.IsFinite(now), tc.finite)
			}
			args := BuildFFmpegHLSArgs(StreamOptions{URL: raw, IsFinite: true}, raw, "seg_%d.ts", "out.m3u8", true)
			flags := ffmpegArg(t, args, "-hls_flags")
			listSize := ffmpegArg(t, args, "-hls_list_size")
			if (listSize == "0") != tc.finite || strings.Contains(flags, "delete_segments") == tc.finite {
				t.Fatalf("HLS flags=%q list size=%q for finite=%t", flags, listSize, tc.finite)
			}
		})
	}
}

func TestProxiedExtensionlessLiveInputsReconnectAtEOF(t *testing.T) {
	const origin = "https://tv.example/live"
	const primaryProxy = "http://127.0.0.1:12345/proxy/primary/stream.m3u8?t=video"
	const audioProxy = "http://127.0.0.1:12345/proxy/companion/stream.m3u8?t=audio"
	for _, tc := range []struct {
		name     string
		playlist bool
	}{{"live streams", false}, {"probed manifests", true}} {
		t.Run(tc.name, func(t *testing.T) {
			opts := StreamOptions{
				URL: origin, FusionAudioURL: audioProxy,
				probedPlaylist: tc.playlist, fusionAudioProxied: true, fusionAudioPlaylist: tc.playlist,
			}
			args := BuildFFmpegHLSArgs(opts, primaryProxy, "seg_%d.ts", "out.m3u8", true)
			videoEnd := slices.Index(args, "-i")
			audioArgs := args[videoEnd+2:]
			audioEnd := slices.Index(audioArgs, "-i")
			for _, input := range []struct {
				name string
				args []string
			}{{"primary", args[:videoEnd]}, {"companion", audioArgs[:audioEnd]}} {
				if got := slices.Contains(input.args, "-reconnect_at_eof"); got == tc.playlist {
					t.Errorf("%s: EOF retry = %t, want %t", input.name, got, !tc.playlist)
				}
			}
		})
	}
}

func TestRollingDASHInputsReconnectOnlyOnErrors(t *testing.T) {
	const manifest = "https://tv.example/channel/archive-1700000000-now.MPD?token=x"
	const stream = "https://tv.example/channel/live.ts"
	for _, tc := range []struct {
		name, video, audio string
		videoEOF, audioEOF bool
	}{
		{name: "primary DASH", video: manifest, audio: stream, audioEOF: true},
		{name: "companion DASH", video: stream, audio: manifest, videoEOF: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := BuildFFmpegHLSArgs(StreamOptions{URL: tc.video, FusionAudioURL: tc.audio}, tc.video, "seg_%d.ts", "out.m3u8", false)
			videoEnd := slices.Index(args, "-i")
			audioArgs := args[videoEnd+2:]
			audioEnd := slices.Index(audioArgs, "-i")
			for _, input := range []struct {
				args []string
				eof  bool
			}{{args[:videoEnd], tc.videoEOF}, {audioArgs[:audioEnd], tc.audioEOF}} {
				if !slices.Contains(input.args, "-reconnect_on_network_error") || slices.Contains(input.args, "-reconnect_at_eof") != input.eof {
					t.Errorf("input flags = %q, want network retry and EOF retry=%t", input.args, input.eof)
				}
			}
		})
	}
}

func TestIsFiniteCatchupUsesResolvedRewindURL(t *testing.T) {
	now := time.Unix(1700007200, 0)
	start, end := now.Add(-2*time.Hour), now.Add(-time.Hour)
	ch := model.Channel{
		model.KeyURL: "https://tv.example/channel/index.m3u8", model.KeyCatchup: "default",
		model.KeyCatchupSource: "rewind-7200.m3u8",
	}
	raw, ok := buildCatchupURLAt(ch, "", "", start, end, now, false)
	if !ok || raw != "https://tv.example/channel/rewind-7200.m3u8" {
		t.Fatalf("resolved rewind URL = %q (%t)", raw, ok)
	}
	session := LookBackSession{CatchupURL: raw, ProgramStart: start, ProgramEnd: end}
	if got, want := IsFiniteCatchup(ch, "", "", start, end, now, false), session.IsFinite(now); got != want || want {
		t.Fatalf("IsFiniteCatchup = %t, session.IsFinite = %t, want both false", got, want)
	}
}

func TestCatchupAdvancesQueuedProgramBeforeLive(t *testing.T) {
	now := time.Unix(1700010800, 0)
	s := LookBackSession{
		ProgramStart: now.Add(-3 * time.Hour), ProgramEnd: now.Add(-2 * time.Hour), FollowsLiveTimeline: true,
		FollowingPrograms: []LookBackProgram{
			{Title: "Next", Start: now.Add(-2 * time.Hour), End: now.Add(-time.Hour)},
		},
	}
	ch := model.Channel{model.KeyURL: "https://tv.example/live/index.m3u8", model.KeyCatchup: "flussonic"}
	if s.ShouldTransitionToLive(now, true) {
		t.Fatal("native near-end handover would skip the queued programme")
	}
	next, live, ok := s.AdvanceToNextProgram(ch, "", "", false, now)
	if !ok || live || next == nil || next.ProgramTitle != "Next" || len(next.FollowingPrograms) != 0 {
		t.Fatalf("advance = (%+v, live=%t, ok=%t)", next, live, ok)
	}
	if _, live, ok := s.AdvanceToNextProgram(ch, "", "", false, now); !live || !ok {
		t.Fatalf("advance with exhausted live-following queue: live=%t, ok=%t", live, ok)
	}
}

func TestLookBackNearEndAction(t *testing.T) {
	now := time.Unix(1700010800, 0)
	started := LookBackProgram{Title: "Next", Start: now.Add(-time.Minute), End: now.Add(time.Hour)}
	future := LookBackProgram{Title: "Later", Start: now.Add(time.Minute), End: now.Add(time.Hour)}
	for _, tc := range []struct {
		name    string
		follows bool
		nearEnd bool
		end     time.Time
		queue   []LookBackProgram
		want    LookBackNearEndAction
	}{
		{name: "queue waits for playback boundary", follows: true, end: started.Start, queue: []LookBackProgram{started}, want: LookBackNearEndNone},
		{name: "started queue advances before live", follows: true, nearEnd: true, end: started.Start, queue: []LookBackProgram{started}, want: LookBackNearEndAdvance},
		{name: "future queue blocks early live", follows: true, nearEnd: true, end: now.Add(time.Second), queue: []LookBackProgram{future}, want: LookBackNearEndNone},
		{name: "ongoing next requires live following", nearEnd: true, end: started.Start, queue: []LookBackProgram{started}, want: LookBackNearEndNone},
		{name: "early live handover", follows: true, nearEnd: true, end: now.Add(time.Second), want: LookBackNearEndLive},
		{name: "open-ended live handover", follows: true, nearEnd: true, want: LookBackNearEndLive},
		{name: "scheduled end preserves live handover", follows: true, end: now, want: LookBackNearEndLive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := LookBackSession{ProgramStart: now.Add(-time.Hour), ProgramEnd: tc.end, FollowsLiveTimeline: tc.follows, FollowingPrograms: tc.queue}
			if got := session.NearEndAction(now, tc.nearEnd); got != tc.want {
				t.Fatalf("NearEndAction = %v, want %v", got, tc.want)
			}
			if got := session.ShouldTransitionToLive(now, tc.nearEnd); got != (tc.want == LookBackNearEndLive) {
				t.Fatalf("ShouldTransitionToLive = %t for action %v", got, tc.want)
			}
		})
	}
}

func TestCatchupProviderURLs(t *testing.T) {
	start := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	end := start.Add(time.Hour)
	for _, tc := range []struct {
		name, mode, base, template, want string
		open, rewrite                    bool
	}{
		{name: "transport archive", mode: "flussonic-ts", base: "https://tv.example/ch/mpegts?token=A%2fb", want: "https://tv.example/ch/archive-1704164645-3600.ts?token=A%2fb"},
		{name: "transport timeshift alias", mode: "fs", base: "https://tv.example/ch/mpegts?token=A%2fb", want: "https://tv.example/ch/timeshift_abs-1704164645.ts?token=A%2fb", open: true},
		{name: "generic transport archive", mode: "flussonic", base: "https://tv.example/ch/mpegts?sig=a%2fb+z&sig=second", want: "https://tv.example/ch/archive-1704164645-3600.ts?sig=a%2fb+z&sig=second"},
		{name: "generic transport timeshift", mode: "flussonic", base: "https://tv.example/ch/mpegts?token=A%2fb", want: "https://tv.example/ch/timeshift_abs-1704164645.ts?token=A%2fb", open: true},
		{name: "generic mono archive", mode: "flussonic", base: "https://tv.example/ch/mono.m3u8?sig=a%2fb+z&sig=second", want: "https://tv.example/ch/mono-1704164645-3600.m3u8?sig=a%2fb+z&sig=second"},
		{name: "generic mono timeshift", mode: "flussonic", base: "https://tv.example/ch/mono.m3u8?token=A%2fb", want: "https://tv.example/ch/timeshift_abs_mono-1704164645.m3u8?token=A%2fb", open: true},
		{name: "generic DASH archive", mode: "flussonic", base: "https://tv.example/a%2Fb/index.mpd?period=mono&sig=a%2fb+z&sig=second", want: "https://tv.example/a%2Fb/archive-1704164645-3600.mpd?period=mono&sig=a%2fb+z&sig=second"},
		{name: "generic DASH open archive", mode: "flussonic", base: "https://tv.example/ch/index.mpd?token=A%2fb", want: "https://tv.example/ch/archive-1704164645-now.mpd?token=A%2fb", open: true},
		{name: "generic HLS playlist archive", mode: "flussonic", base: "https://tv.example/ch/playlist.m3u8?sig=a%2fb+z&sig=second", want: "https://tv.example/ch/index-1704164645-3600.m3u8?sig=a%2fb+z&sig=second"},
		{name: "generic HLS playlist open archive", mode: "flussonic", base: "https://tv.example/ch/playlist.m3u8?token=A%2fb", want: "https://tv.example/ch/index-1704164645-now.m3u8?token=A%2fb", open: true},
		{name: "root-relative template", mode: "default", base: "https://tv.example/ch/index.m3u8?secret=1",
			template: "/archive/${(b)yyyyMMddHHmmss}.m3u8", want: "https://tv.example/archive/20240102030405.m3u8"},
		{name: "path-relative template", mode: "default", base: "https://tv.example/ch/index.m3u8",
			template: "../archive/index.m3u8", want: "https://tv.example/archive/index.m3u8"},
		{name: "shift replaces encoded and plain keys", mode: "shift", base: "https://tv.example/ch?utc=old&sig=A%2fb+z&lutc=x&%75tc=y&sig=b#ref",
			want: "https://tv.example/ch?sig=A%2fb+z&sig=b&utc=1704164645&lutc=1704168245#ref"},
		{name: "terminal PLTV", base: "https://tv.example/channel/%50LTV", rewrite: true,
			want: "https://tv.example/channel/TVOD?playseek=20240102030405-20240102040405"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := model.Channel{model.KeyURL: tc.base, model.KeyCatchup: tc.mode, model.KeyCatchupSource: tc.template}
			now := end
			if tc.open {
				now = start.Add(time.Minute)
			}
			if !SupportsCatchup(ch, "", "") {
				t.Fatal("channel should support catchup")
			}
			got, ok := buildCatchupURLAt(ch, "", "", start, end, now, tc.rewrite)
			if !ok || got != tc.want {
				t.Fatalf("catchup URL = %q (%t), want %q", got, ok, tc.want)
			}
		})
	}
}

func TestOriginCookieDomainAndHostOnlyIdentity(t *testing.T) {
	origin, err := url.Parse("https://media.example.test/watch")
	if err != nil {
		t.Fatal(err)
	}
	jar := newOriginScopedCookieJar()
	for _, tc := range []struct{ value, domain string }{
		{"host", ""}, {"parent", ".example.test"}, {"domain", "media.example.test"}, {"parent-updated", "example.test"},
	} {
		jar.SetCookies(origin, []*http.Cookie{{Name: "session", Value: tc.value, Domain: tc.domain}})
	}
	var values []string
	for _, cookie := range jar.Cookies(origin) {
		values = append(values, cookie.Value)
	}
	slices.Sort(values)
	if !slices.Equal(values, []string{"domain", "host", "parent-updated"}) {
		t.Fatalf("values after replacement = %v", values)
	}
	for _, domain := range []string{"example.test", "media.example.test"} {
		jar.SetCookies(origin, []*http.Cookie{{Name: "session", Domain: domain, MaxAge: -1}})
	}
	cookies := jar.Cookies(origin)
	if len(cookies) != 1 || cookies[0].Value != "host" {
		t.Fatalf("after expiring domain cookies, got %v, want host-only session", cookies)
	}
}

func TestHostOnlyCookieIdentityAcrossIDNSpellings(t *testing.T) {
	unicodeOrigin, err := url.Parse("https://bücher.example/watch")
	if err != nil {
		t.Fatal(err)
	}
	asciiOrigin, err := url.Parse("https://xn--bcher-kva.example/watch")
	if err != nil {
		t.Fatal(err)
	}
	for _, origins := range [][2]*url.URL{{unicodeOrigin, asciiOrigin}, {asciiOrigin, unicodeOrigin}} {
		t.Run(origins[0].Hostname(), func(t *testing.T) {
			jar := newOriginScopedCookieJar()
			jar.SetCookies(origins[0], []*http.Cookie{{Name: "session", Value: "initial"}})
			jar.SetCookies(origins[1], []*http.Cookie{{Name: "session", Value: "rotated"}})
			for _, origin := range origins {
				if got := jar.Cookies(origin); len(got) != 1 || got[0].Value != "rotated" {
					t.Fatalf("cookies for %s after rotation = %v, want one rotated session", origin.Hostname(), got)
				}
			}
			jar.SetCookies(origins[0], []*http.Cookie{{Name: "session", MaxAge: -1}})
			if got := jar.Cookies(origins[1]); len(got) != 0 {
				t.Fatalf("cookies after cross-spelling expiry = %v, want none", got)
			}
		})
	}
}

func TestExplicitCookieDomainAcrossIDNSpellings(t *testing.T) {
	unicodeOrigin, err := url.Parse("https://bücher.example/watch")
	if err != nil {
		t.Fatal(err)
	}
	asciiOrigin := *unicodeOrigin
	asciiOrigin.Host = "xn--bcher-kva.example"
	subdomain := asciiOrigin
	subdomain.Host = "media." + asciiOrigin.Host

	jar := newOriginScopedCookieJar()
	assertSession := func(origin *url.URL, want string) {
		t.Helper()
		got := jar.Cookies(origin)
		if len(got) != 1 || got[0].Value != want {
			t.Fatalf("cookies for %s = %v, want one %q session", origin.Hostname(), got, want)
		}
	}
	setCookie := func(origin *url.URL, raw string) {
		t.Helper()
		response := http.Response{Header: http.Header{"Set-Cookie": {raw}}}
		cookies := response.Cookies()
		if len(cookies) != 1 {
			t.Fatalf("parsed cookies for %q = %v, want one", raw, cookies)
		}
		jar.SetCookies(origin, cookies)
	}
	setCookie(unicodeOrigin, "session=initial; Domain=xn--bcher-kva.example")
	assertSession(&asciiOrigin, "initial")
	setCookie(&asciiOrigin, "session=rotated; dOmAiN=.bücher.example")
	assertSession(unicodeOrigin, "rotated")
	setCookie(unicodeOrigin, "session=rotated-again; Domain=xn--bcher-kva.example")
	assertSession(&asciiOrigin, "rotated-again")
	setCookie(&asciiOrigin, "session=cross-site; Domain=bücher.invalid")
	setCookie(&asciiOrigin, "session=malformed; Domain=bücher..example")
	assertSession(&asciiOrigin, "rotated-again")
	if got := jar.Cookies(&subdomain); len(got) != 0 {
		t.Fatalf("cookies leaked to a different origin: %v", got)
	}
	setCookie(unicodeOrigin, "session=; Domain=bücher.example; Max-Age=0")
	if got := jar.Cookies(&asciiOrigin); len(got) != 0 {
		t.Fatalf("cookies after expiry = %v, want none", got)
	}
}

func TestFusionReleasesHeldTrackOnlyDuringPlayback(t *testing.T) {
	for _, action := range []string{"playing rate change", "paused rate change", "paused sync step"} {
		t.Run(action, func(t *testing.T) {
			video := &fakePlayable{ready: true}
			audio := &fakePlayable{ready: true}
			engine := NewFusionSyncEngine(video, audio)
			engine.Step()
			engine.holdRoleLocked(1, RoleAudio, time.Now())
			if !engine.Holding() || audio.Playing() {
				t.Fatal("audio drift hold did not start")
			}
			playing := action == "playing rate change"
			if !playing {
				engine.SetTransportPlaying(false)
				video.Pause()
				audio.Pause()
			}
			if action == "paused sync step" {
				engine.Step()
			} else {
				engine.SetBaseRate(1.25)
			}
			if engine.Holding() || audio.Playing() != playing || video.Playing() != playing {
				t.Fatalf("holding=%t audio playing=%t video playing=%t", engine.Holding(), audio.Playing(), video.Playing())
			}
		})
	}
}

func TestFusionExplicitPauseClearsHoldingWithoutStep(t *testing.T) {
	video := &fakePlayable{ready: true}
	audio := &fakePlayable{ready: true}
	engine := NewFusionSyncEngine(video, audio)
	engine.Step()
	engine.holdRoleLocked(1, RoleVideo, time.Now())
	if !engine.Holding() || video.Playing() || !audio.Playing() {
		t.Fatal("video drift hold did not start")
	}
	engine.SetTransportPlaying(false)
	video.Pause()
	audio.Pause()
	if engine.Holding() {
		t.Fatal("explicit pause left drift hold active")
	}
	if video.Playing() || audio.Playing() {
		t.Fatalf("explicit pause should keep both tracks paused: video=%t audio=%t", video.Playing(), audio.Playing())
	}
}

func TestFusionExplicitPauseAfterCompanionEOFKeepsVideoPaused(t *testing.T) {
	for _, checkHoldingFirst := range []bool{true, false} {
		name := "rate change first"
		if checkHoldingFirst {
			name = "holding check first"
		}
		t.Run(name, func(t *testing.T) {
			video := &fusionEOFPlayable{fakePlayable: fakePlayable{ready: true}}
			audio := &fusionEOFPlayable{fakePlayable: fakePlayable{ready: true}}
			engine := NewFusionSyncEngine(video, audio)
			engine.Step()
			engine.holdRoleLocked(1, RoleVideo, time.Now())
			if !engine.Holding() || video.Playing() {
				t.Fatal("video drift hold did not start")
			}

			audio.ended = true
			engine.SetTransportPlaying(false)
			if checkHoldingFirst && engine.Holding() {
				t.Fatal("pausing after audio EOF left a drift hold active")
			}
			engine.SetBaseRate(1.25)
			engine.Step()
			if engine.Holding() || video.Playing() || video.rate != 1.25 {
				t.Fatalf("after pause and rate change: holding=%t playing=%t rate=%v", engine.Holding(), video.Playing(), video.rate)
			}
		})
	}
}

func TestFusionCompanionFailureReleasesHeldVideoAfterExplicitResume(t *testing.T) {
	video := &fusionEOFPlayable{fakePlayable: fakePlayable{ready: true}}
	audio := &fusionEOFPlayable{fakePlayable: fakePlayable{ready: true}}
	engine := NewFusionSyncEngine(video, audio)
	clock := &fusionStatusClock{now: time.Unix(1000, 0)}
	engine.nowFn = clock.Now
	engine.Step()
	engine.SetTransportPlaying(false)
	video.Pause()
	audio.Pause()
	engine.SetTransportPlaying(true)
	video.Play()
	audio.Play()
	clock.Advance(engine.initialGrace)
	video.pos, audio.pos = 10*time.Second, time.Second
	engine.Step()
	clock.Advance(fusionHardSeekSettleWindow)
	audio.pos = time.Second
	engine.Step()
	if !engine.Holding() || video.Playing() {
		t.Fatal("video drift hold did not start")
	}

	// A decoder failure stops the companion without setting EOF.
	audio.playing, audio.pos = false, time.Second
	pauses, seeks := video.pauses, audio.seeks
	for tick := range 4 {
		engine.Step()
		if engine.Holding() || !video.Playing() || audio.Playing() || audio.Ended() ||
			video.pauses != pauses || audio.seeks != seeks {
			t.Fatalf("tick %d after audio failure: holding=%t video playing=%t audio playing=%t audio ended=%t video pauses=%d (want %d) audio seeks=%d (want %d)",
				tick, engine.Holding(), video.Playing(), audio.Playing(), audio.Ended(), video.pauses, pauses, audio.seeks, seeks)
		}
		video.pos += fusionHardSeekSettleWindow
		clock.Advance(fusionHardSeekSettleWindow)
	}
}

func TestFusionTrackDropoutRestoresBaseRatesAndResetsCorrection(t *testing.T) {
	for _, role := range []FusionRole{RoleAudio, RoleVideo} {
		t.Run(string(role), func(t *testing.T) {
			video := &fakePlayable{ready: true}
			audio := &fakePlayable{ready: true}
			engine := NewFusionSyncEngine(video, audio)
			clock := &fusionStatusClock{now: time.Unix(1000, 0)}
			engine.nowFn = clock.Now
			const base = 1.25
			engine.SetBaseRate(base)
			engine.Step()
			clock.Advance(engine.initialGrace)
			video.pos, audio.pos = time.Second, 1500*time.Millisecond
			if _, corrected := engine.Step(); !corrected || audio.rate == base {
				t.Fatal("audio rate correction did not start")
			}
			engine.ineffectiveCorrectionCount = 2
			engine.seekEscalations = 1
			engine.videoCorrectionTried = true
			engine.hardSeekSettlesAt = clock.Now().Add(fusionHardSeekSettleWindow)
			if role == RoleAudio {
				audio.playing = false
			} else {
				video.playing = false
			}
			if _, corrected := engine.Step(); corrected ||
				audio.rate != base || video.rate != base || engine.correctingRole != "" ||
				engine.ineffectiveCorrectionCount != 0 || engine.seekEscalations != 0 ||
				engine.videoCorrectionTried || !engine.hardSeekSettlesAt.IsZero() {
				t.Fatalf("%s dropout left correction active: corrected=%t rates=%v/%v role=%q attempts=%d seeks=%d video tried=%t settling until=%v",
					role, corrected, video.rate, audio.rate, engine.correctingRole, engine.ineffectiveCorrectionCount,
					engine.seekEscalations, engine.videoCorrectionTried, engine.hardSeekSettlesAt)
			}
		})
	}
}

func TestFusionTransportPauseBeforeInitialSchedule(t *testing.T) {
	video := &fakePlayable{ready: true}
	audio := &fakePlayable{ready: true}
	engine := NewFusionSyncEngine(video, audio)
	engine.SetTransportPlaying(false)
	engine.Step()
	if video.Playing() || audio.Playing() {
		t.Fatal("initial sync started paused transport")
	}
	engine.SetTransportPlaying(true)
	engine.Step()
	if !video.Playing() || !audio.Playing() {
		t.Fatal("initial sync did not start after transport resumed")
	}
}

func TestFusionPauseResetsRateCorrection(t *testing.T) {
	video, audio := &fakePlayable{ready: true}, &fakePlayable{ready: true}
	engine := NewFusionSyncEngine(video, audio)
	clock := &fusionStatusClock{now: time.Unix(1000, 0)}
	engine.nowFn = clock.Now
	const base = 1.25
	engine.SetBaseRate(base)
	engine.Step()
	clock.Advance(engine.initialGrace)
	video.pos, audio.pos = time.Second, 1500*time.Millisecond
	if _, corrected := engine.Step(); !corrected || audio.rate == base {
		t.Fatal("audio rate correction did not start")
	}
	engine.ineffectiveCorrectionCount = 2
	engine.seekEscalations = 1
	engine.videoCorrectionTried = true
	engine.hardSeekSettlesAt = clock.Now().Add(fusionHardSeekSettleWindow)

	engine.SetTransportPlaying(false)
	video.Pause()
	audio.Pause()
	if video.rate != base || audio.rate != base || engine.correctingRole != "" ||
		!engine.correctionEndsAt.IsZero() || engine.ineffectiveCorrectionCount != 0 ||
		engine.seekEscalations != 0 || engine.videoCorrectionTried || !engine.hardSeekSettlesAt.IsZero() {
		t.Fatalf("pause left correction active: rates=%v/%v role=%q ends=%v attempts=%d seeks=%d video tried=%t settling until=%v",
			video.rate, audio.rate, engine.correctingRole, engine.correctionEndsAt, engine.ineffectiveCorrectionCount,
			engine.seekEscalations, engine.videoCorrectionTried, engine.hardSeekSettlesAt)
	}
	clock.Advance(2 * fusionCorrectionWindow)
	if _, corrected := engine.Step(); corrected || video.Playing() || audio.Playing() {
		t.Fatal("sync tick took action during pause")
	}
	engine.SetTransportPlaying(true)
	video.Play()
	audio.Play()
	if _, corrected := engine.Step(); !corrected || engine.correctingRole != RoleAudio ||
		!engine.correctionEndsAt.Equal(clock.Now().Add(fusionCorrectionWindow)) ||
		engine.ineffectiveCorrectionCount != 0 || engine.seekEscalations != 0 {
		t.Fatal("resume did not start a fresh correction window")
	}
}

func TestFusionRateChangeAfterCompanionEOFResumesHeldTrack(t *testing.T) {
	video := &fusionEOFPlayable{fakePlayable: fakePlayable{ready: true}}
	audio := &fusionEOFPlayable{fakePlayable: fakePlayable{ready: true}}
	engine := NewFusionSyncEngine(video, audio)
	engine.Step()
	engine.holdRoleLocked(1, RoleVideo, time.Now())
	if !engine.Holding() || video.Playing() {
		t.Fatal("video drift hold did not start")
	}
	// Companion audio reaches EOF before the next sync tick, and user changes rate.
	audio.ended = true
	engine.SetBaseRate(1.25)
	if engine.Holding() || !video.Playing() {
		t.Fatalf("rate change after audio EOF stranded held video: holding=%t video.playing=%t", engine.Holding(), video.Playing())
	}
	engine.Step()
	if engine.Holding() || !video.Playing() {
		t.Fatalf("subsequent step disturbed resumed video: holding=%t video.playing=%t", engine.Holding(), video.Playing())
	}
}
