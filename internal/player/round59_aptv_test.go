package player

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestRound59LocalHLSPlaylistTypes covers APTV Ch. 5.8: every locally generated
// playlist carries both #EXT-X-APP APTV and #EXT-X-APTV-TYPE live|vod.
func TestRound59LocalHLSPlaylistTypes(t *testing.T) {
	live := "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg_00000.ts\n"
	vod := "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXTINF:2,\nseg_00000.ts\n#EXT-X-ENDLIST\n"

	liveOut := annotateLocalHLSPlaylist(live, false)
	for _, want := range []string{"#EXT-X-APP APTV", "#EXT-X-APTV-TYPE live"} {
		if !strings.Contains(liveOut, want) {
			t.Fatalf("live playlist missing %q:\n%s", want, liveOut)
		}
	}
	if strings.Contains(liveOut, "#EXT-X-APTV-TYPE vod") {
		t.Fatalf("live playlist mislabeled vod:\n%s", liveOut)
	}

	vodOut := annotateLocalHLSPlaylist(vod, true)
	for _, want := range []string{"#EXT-X-APP APTV", "#EXT-X-APTV-TYPE vod"} {
		if !strings.Contains(vodOut, want) {
			t.Fatalf("vod playlist missing %q:\n%s", want, vodOut)
		}
	}
	if strings.Contains(vodOut, "#EXT-X-APTV-TYPE live") {
		t.Fatalf("vod playlist mislabeled live:\n%s", vodOut)
	}

	// Idempotent: a second pass never duplicates markers.
	if again := annotateLocalHLSPlaylist(vodOut, true); again != vodOut {
		t.Fatalf("annotation is not idempotent:\nfirst:  %q\nsecond: %q", vodOut, again)
	}
	if got := strings.Count(vodOut, "#EXT-X-APP APTV"); got != 1 {
		t.Fatalf("APP marker count = %d, want 1", got)
	}
	if got := strings.Count(vodOut, "#EXT-X-APTV-TYPE"); got != 1 {
		t.Fatalf("type marker count = %d, want 1", got)
	}

	// A playlist that already carries APP but not TYPE only gains TYPE.
	appOnly := "#EXTM3U\n#EXT-X-APP APTV\n#EXTINF:2,\nseg.ts\n"
	appOut := annotateLocalHLSPlaylist(appOnly, false)
	if strings.Count(appOut, "#EXT-X-APP APTV") != 1 || !strings.Contains(appOut, "#EXT-X-APTV-TYPE live") {
		t.Fatalf("APP-only playlist not completed:\n%s", appOut)
	}

	// Playlists without an #EXTM3U header are untouched.
	if got := annotateLocalHLSPlaylist("<html>no playlist</html>", false); got != "<html>no playlist</html>" {
		t.Fatalf("non-playlist text changed: %q", got)
	}
	// CRLF playlists keep their line endings.
	crlfOut := annotateLocalHLSPlaylist("#EXTM3U\r\n#EXTINF:2,\r\nseg.ts\r\n", true)
	if !strings.Contains(crlfOut, "#EXTM3U\r\n#EXT-X-APP APTV\r\n#EXT-X-APTV-TYPE vod\r\n") {
		t.Fatalf("CRLF playlist markers not CRLF:\n%q", crlfOut)
	}
}

// TestRound59HandleLocalHLSEmitsPlaylistType drives the served local playlist
// path: finite sessions must carry the vod type, live sessions the live type.
func TestRound59HandleLocalHLSEmitsPlaylistType(t *testing.T) {
	for _, tc := range []struct {
		name    string
		session *Session
		body    string
		want    string
	}{
		{
			name:    "finite session is vod",
			session: &Session{isFinite: true},
			body:    "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXTINF:2,\nseg_00000.ts\n#EXT-X-ENDLIST\n",
			want:    "#EXT-X-APTV-TYPE vod",
		},
		{
			name:    "event playlist without session flag is vod",
			session: &Session{},
			body:    "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXTINF:2,\nseg_00000.ts\n",
			want:    "#EXT-X-APTV-TYPE vod",
		},
		{
			name:    "rolling live window is live",
			session: &Session{},
			body:    "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:7\n#EXTINF:2,\nseg_00007.ts\n",
			want:    "#EXT-X-APTV-TYPE live",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			tc.session.tempDir = dir
			relay := NewRelayServer(false)
			relay.sessions["aptv-type"] = tc.session
			rr := httptest.NewRecorder()
			relay.handleLocalHLS(rr, httptest.NewRequest(http.MethodGet, "/hls/aptv-type/index.m3u8", nil))
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rr.Code)
			}
			body := rr.Body.String()
			if !strings.Contains(body, "#EXT-X-APP APTV") || !strings.Contains(body, tc.want) {
				t.Fatalf("playlist missing %q / APP marker:\n%s", tc.want, body)
			}
			other := "#EXT-X-APTV-TYPE live"
			if tc.want == other {
				other = "#EXT-X-APTV-TYPE vod"
			}
			if strings.Contains(body, other) {
				t.Fatalf("playlist carries conflicting %q:\n%s", other, body)
			}
		})
	}
}

// TestRound59MiniMasterFrameRateNormalized covers APTV Ch. 5.7's FRAME-RATE=%.3f
// normalization in BuildMiniMaster.
func TestRound59MiniMasterFrameRateNormalized(t *testing.T) {
	for _, tc := range []struct {
		name string
		line string
		want string
	}{
		{"integer rate", "#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=1920x1080,FRAME-RATE=25", "FRAME-RATE=25.000"},
		{"decimal rate", "#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,FRAME-RATE=29.97", "FRAME-RATE=29.970"},
		{"already three decimals", "#EXT-X-STREAM-INF:BANDWIDTH=900000,FRAME-RATE=50.000", "FRAME-RATE=50.000"},
		{"quoted rate", `#EXT-X-STREAM-INF:BANDWIDTH=900000,FRAME-RATE="60"`, "FRAME-RATE=60.000"},
		{"lowercase attribute", "#EXT-X-STREAM-INF:BANDWIDTH=900000,frame-rate=23.976", "FRAME-RATE=23.976"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := miniMasterStreamInf(tc.line, nil)
			if !strings.Contains(got, tc.want) {
				t.Fatalf("miniMasterStreamInf = %q, want %q", got, tc.want)
			}
			if strings.Contains(got, "FRAME-RATE=25,") || strings.Contains(got, `FRAME-RATE="`) {
				t.Fatalf("unnormalized FRAME-RATE survived: %q", got)
			}
		})
	}

	// Malformed rates pass through untouched instead of being dropped.
	malformed := "#EXT-X-STREAM-INF:BANDWIDTH=900000,FRAME-RATE=abc"
	if got := miniMasterStreamInf(malformed, nil); !strings.Contains(got, "FRAME-RATE=abc") {
		t.Fatalf("malformed FRAME-RATE was rewritten: %q", got)
	}

	// Full BuildMiniMaster path.
	base, err := url.Parse("http://example.test/live/")
	if err != nil {
		t.Fatal(err)
	}
	raw := "#EXTM3U\n#EXT-X-VERSION:3\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=1920x1080,FRAME-RATE=50\nhd.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,FRAME-RATE=29.97\nsd.m3u8\n"
	mp, err := ParseMasterPlaylist(raw, base)
	if err != nil || mp == nil {
		t.Fatalf("ParseMasterPlaylist = %v, %v", mp, err)
	}
	chosen, ok := SelectVariant(mp, DPIMain)
	if !ok {
		t.Fatal("SelectVariant failed")
	}
	out := BuildMiniMaster(mp, chosen, base)
	if !strings.Contains(out, "FRAME-RATE=50.000") {
		t.Fatalf("BuildMiniMaster output missing normalized FRAME-RATE:\n%s", out)
	}
	if strings.Contains(out, "FRAME-RATE=50,") || strings.Contains(out, "FRAME-RATE=50\n") {
		t.Fatalf("BuildMiniMaster kept raw FRAME-RATE:\n%s", out)
	}
}

// TestRound59FusionDualRoleAndHeldRole covers APTV Ch. 7.4's symmetric dual-role
// model: failed hard seeks speed up the lagging video side (RoleVideo) and then
// briefly hold the leading side (heldRole) instead of only re-seeking audio.
func TestRound59FusionDualRoleAndHeldRole(t *testing.T) {
	t.Run("video lags: RoleVideo nudge then hold RoleAudio", func(t *testing.T) {
		video, audio, engine, clock := round55NewScheduledFusion()
		target := engine.TargetAudioPosition(video.curPos())
		audio.setSeekFail(true)
		audio.setPos(target + 1600*time.Millisecond)

		if drift, corrected := engine.Step(); !corrected || drift != 1600 {
			t.Fatalf("first escalation: drift=%g corrected=%t", drift, corrected)
		}
		if engine.seekEscalations != 1 || engine.correctingRole != "" {
			t.Fatalf("after first escalation: seeks=%d role=%q", engine.seekEscalations, engine.correctingRole)
		}

		// Each hard seek gets its settling window before the next escalation.
		clock.Advance(fusionHardSeekSettleWindow)
		if _, corrected := engine.Step(); !corrected {
			t.Fatal("second escalation not corrected")
		}
		if engine.seekEscalations != 2 {
			t.Fatalf("seekEscalations = %d, want 2", engine.seekEscalations)
		}
		if engine.correctingRole != RoleVideo {
			t.Fatalf("correctingRole = %q, want %q (symmetric video nudge)", engine.correctingRole, RoleVideo)
		}
		if got := video.curRate(); got != 1.05 {
			t.Fatalf("video nudge rate = %g, want 1.05", got)
		}
		if got := audio.curRate(); got != 1.0 {
			t.Fatalf("audio rate = %g, want base 1.0", got)
		}

		// A further failed escalation holds the leading audio side instead.
		clock.Advance(fusionHardSeekSettleWindow)
		if _, corrected := engine.Step(); !corrected {
			t.Fatal("third escalation not corrected")
		}
		if engine.heldRole != RoleAudio {
			t.Fatalf("heldRole = %q, want %q", engine.heldRole, RoleAudio)
		}
		if audio.pauses != 1 {
			t.Fatalf("audio pauses = %d, want 1", audio.pauses)
		}
		if video.pauses != 0 {
			t.Fatalf("video pauses = %d, want 0", video.pauses)
		}

		// Realigned audio resumes the held side; quiet tick afterwards.
		audio.setSeekFail(false)
		audio.setPos(target)
		clock.Advance(2 * time.Second)
		if drift, corrected := engine.Step(); corrected || drift != 0 {
			t.Fatalf("post-hold step: drift=%g corrected=%t, want 0/false", drift, corrected)
		}
		if engine.heldRole != "" {
			t.Fatalf("heldRole after resume = %q, want empty", engine.heldRole)
		}
		if audio.plays != 2 {
			t.Fatalf("audio plays = %d, want 2 (schedule + resume)", audio.plays)
		}
		if video.curRate() != 1.0 || audio.curRate() != 1.0 {
			t.Fatalf("rates after resume: video=%g audio=%g, want 1.0/1.0", video.curRate(), audio.curRate())
		}
	})

	t.Run("audio lags: hold RoleVideo", func(t *testing.T) {
		video, audio, engine, clock := round55NewScheduledFusion()
		target := engine.TargetAudioPosition(video.curPos())
		audio.setSeekFail(true)
		audio.setPos(target - 1600*time.Millisecond)

		if drift, corrected := engine.Step(); !corrected || drift != -1600 {
			t.Fatalf("first escalation: drift=%g corrected=%t", drift, corrected)
		}
		if engine.heldRole != "" {
			t.Fatalf("heldRole after first escalation = %q, want empty", engine.heldRole)
		}
		// The second escalation waits out the first seek's settling window.
		clock.Advance(fusionHardSeekSettleWindow)
		if _, corrected := engine.Step(); !corrected {
			t.Fatal("second escalation not corrected")
		}
		if engine.heldRole != RoleVideo {
			t.Fatalf("heldRole = %q, want %q (leading video held)", engine.heldRole, RoleVideo)
		}
		if video.pauses != 1 {
			t.Fatalf("video pauses = %d, want 1", video.pauses)
		}
		if audio.pauses != 0 {
			t.Fatalf("audio pauses = %d, want 0", audio.pauses)
		}

		// Realigned audio resumes video.
		audio.setSeekFail(false)
		audio.setPos(target)
		clock.Advance(2 * time.Second)
		if drift, corrected := engine.Step(); corrected || drift != 0 {
			t.Fatalf("post-hold step: drift=%g corrected=%t, want 0/false", drift, corrected)
		}
		if engine.heldRole != "" {
			t.Fatalf("heldRole after resume = %q, want empty", engine.heldRole)
		}
		if video.plays != 2 {
			t.Fatalf("video plays = %d, want 2 (schedule + resume)", video.plays)
		}
	})
}

// TestRound59ForceAVSyncArgs covers the ForceAVSync FFmpeg arguments
// (APTV Ch. 1.5 & 7.6): genpts stays on, audio is re-locked through
// aresample=async=1:first_pts=0, and transcoded video muxes at CFR.
func TestRound59ForceAVSyncArgs(t *testing.T) {
	dir := t.TempDir()
	build := func(opts StreamOptions) []string {
		return BuildFFmpegHLSArgs(opts, "http://example.test/live.ts",
			filepath.Join(dir, "seg%05d.ts"), filepath.Join(dir, "index.m3u8"), false)
	}
	argValue := func(args []string, flag string) (string, bool) {
		idx := slices.Index(args, flag)
		if idx < 0 || idx+1 >= len(args) {
			return "", false
		}
		return args[idx+1], true
	}

	base := StreamOptions{URL: "http://example.test/live.ts"}
	plain := build(base)
	if af, ok := argValue(plain, "-af"); ok && strings.Contains(af, "aresample") {
		t.Fatalf("plain args already resample: %v", plain)
	}
	if slices.Contains(plain, "-fps_mode") {
		t.Fatalf("plain args already force fps mode: %v", plain)
	}

	syncArgs := build(StreamOptions{URL: "http://example.test/live.ts", ForceAVSync: true})
	fflags, ok := argValue(syncArgs, "-fflags")
	if !ok || !strings.Contains(fflags, "+genpts") {
		t.Fatalf("ForceAVSync args missing +genpts fflags: %v", syncArgs)
	}
	af, ok := argValue(syncArgs, "-af")
	if !ok || !strings.Contains(af, "aresample=async=1:first_pts=0") {
		t.Fatalf("ForceAVSync audio filter = %q, args %v", af, syncArgs)
	}

	delayArgs := build(StreamOptions{URL: "http://example.test/live.ts", ForceAVSync: true, AudioDelayMs: 100})
	af, _ = argValue(delayArgs, "-af")
	if af != "adelay=100:all=1,aresample=async=1:first_pts=0" {
		t.Fatalf("combined audio filter = %q", af)
	}

	transcodeArgs := build(StreamOptions{URL: "http://example.test/live.ts", ForceAVSync: true, AutoDeinterlace: true})
	if mode, ok := argValue(transcodeArgs, "-fps_mode"); !ok || mode != "cfr" {
		t.Fatalf("transcoded ForceAVSync missing '-fps_mode cfr': %v", transcodeArgs)
	}

	// Stream copy cannot be forced to CFR, so no fps mode is emitted there.
	copyArgs := build(StreamOptions{URL: "http://example.test/live.ts", ForceAVSync: true})
	if slices.Contains(copyArgs, "-fps_mode") {
		t.Fatalf("stream-copy ForceAVSync emitted -fps_mode: %v", copyArgs)
	}

	// QualityEnhance keeps the exact unsharp chain and adds clean lanczos scaling.
	quality := build(StreamOptions{URL: "http://example.test/live.ts", QualityEnhance: true})
	if flags, ok := argValue(quality, "-sws_flags"); !ok || flags != "lanczos" {
		t.Fatalf("QualityEnhance missing '-sws_flags lanczos': %v", quality)
	}
	if vf, ok := argValue(quality, "-vf"); !ok || vf != "yadif=0:-1:0,unsharp=5:5:0.8:3:3:0.4" {
		t.Fatalf("QualityEnhance -vf = %q", vf)
	}

	// FrameInterp keeps the smooth double-rate yadif chain.
	interp := build(StreamOptions{URL: "http://example.test/live.ts", FrameInterp: true})
	if vf, ok := argValue(interp, "-vf"); !ok || vf != "yadif=1:-1:0" {
		t.Fatalf("FrameInterp -vf = %q", vf)
	}
	if slices.Contains(interp, "-sws_flags") {
		t.Fatalf("FrameInterp unexpectedly set sws flags: %v", interp)
	}
}
