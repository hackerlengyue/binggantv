package player

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"binggantv/internal/model"
)

// AGY Wave-4 Lane L bug 1: \GLOBAL?? is a self-referential alias of the
// object-manager namespace root, so `\\?\GLOBAL\UNC\host\share` resolves
// exactly like `\\?\UNC\host\share`, and a GLOBALROOT component reaches the
// Mup/LanmanRedirector/WebDavRedirector devices without any UNC component.
// Every such spelling must be rejected like the direct one, or Windows hands
// the signed-in user's NTLM hash to whoever answers for the name.
func TestAGYWave4LaneLNTNamespaceRejectsNetworkRedirectors(t *testing.T) {
	blocked := []string{
		`\\?\GLOBAL\UNC\attacker.example\share\clip.mp4`,
		`\\.\GLOBAL\UNC\192.0.2.1\share\clip.mp4`,
		`\\?\global\unc\attacker.example\share\clip.mp4`,
		`\\.\gLoBaL\uNc\evil.test\share\clip.mp4`,
		`\\?\GLOBAL\GLOBAL\UNC\attacker.example\share\clip.mp4`,
		`\\?\GLOBAL\GLOBAL\GLOBAL\UNC\evil.test\share\clip.mp4`,
		`\\?\GLOBAL/UNC/attacker.example/share/clip.mp4`,
		`\\.\GLOBAL/UNC/192.0.2.1/share/clip.mp4`,
		`\\?\GLOBAL\\UNC\\attacker.example\\share\\clip.mp4`,
		`\\\\?\\GLOBAL\\\\UNC\\attacker.example\\share\\clip.mp4`,
		`\\?\GLOBAL\GLOBALROOT\Device\Mup\attacker.example\share\clip.mp4`,
		`\\?\GLOBALROOT\Device\Mup\attacker.example\share\clip.mp4`,
		`\\.\GLOBALROOT\Device\LanmanRedirector\attacker.example\share\clip.mp4`,
		`\\?\globalroot\Device\WebDavRedirector\attacker.example\share\clip.mp4`,
		`\\?\GLOBALROOT`,
	}
	for _, path := range blocked {
		if !RemoteShareLocalPath(path) {
			t.Errorf("RemoteShareLocalPath(%q) = false, want true", path)
		}
	}

	// Local extended paths, drive paths and single-label LAN shares stay usable.
	allowed := []string{
		`C:\Videos\clip.mp4`,
		`\\?\C:\Videos\clip.mp4`,
		`\\.\C:\Videos\clip.mp4`,
		`\\?\GLOBAL\C:\Videos\clip.mp4`,
		`\\?\Volume{12345678-1234-1234-1234-1234567890ab}\clip.mp4`,
		`\\?\UNC\nas\share\clip.mp4`,
		`\\.\UNC\nas\share\clip.mp4`,
		`\\?\GLOBAL\UNC\nas\share\clip.mp4`,
		`\\.\GLOBAL\UNC\media-server\share\clip.mp4`,
		`\\?\GLOBAL/UNC/nas01/share/clip.mp4`,
		`\\nas\share\clip.mp4`,
		`/tmp/clip.mp4`,
	}
	for _, path := range allowed {
		if RemoteShareLocalPath(path) {
			t.Errorf("RemoteShareLocalPath(%q) = true, want false", path)
		}
	}

	// The host extractor still reports the LAN server behind a GLOBAL alias.
	if got := uncHostOfLocalPath(`\\?\GLOBAL\UNC\nas\share\clip.mp4`); got != "nas" {
		t.Errorf("uncHostOfLocalPath(GLOBAL alias) = %q, want %q", got, "nas")
	}
}

func TestAGYWave4LaneLNTNamespaceExternalTargetRejected(t *testing.T) {
	rawPaths := []string{
		`\\?\GLOBAL\UNC\attacker.example\share\clip.mp4`,
		`\\.\GLOBALROOT\Device\Mup\attacker.example\share\clip.mp4`,
		`\\?\GLOBAL\GLOBALROOT\Device\WebDavRedirector\attacker.example\share\clip.mp4`,
	}
	for _, raw := range rawPaths {
		target, isLocal, err := prepareExternalTarget(raw, "windows")
		if err == nil {
			t.Errorf("windows %q: accepted as %q (local=%t)", raw, target, isLocal)
			continue
		}
		if target != "" || isLocal {
			t.Errorf("windows %q: rejection returned (%q, local=%t)", raw, target, isLocal)
		}
		// The address can carry credentials, so the reason must not echo it.
		for _, leak := range []string{"attacker", "evil", "192.0.2.1"} {
			if strings.Contains(err.Error(), leak) {
				t.Errorf("windows %q: error echoes the address: %v", raw, err)
			}
		}
	}
	// On POSIX these are literal file names, not Windows namespace spellings:
	// backslashes are ordinary path characters, so the launcher must keep them
	// local instead of rejecting a valid local file (Lane L3 finding 3).
	for _, goos := range []string{"darwin", "linux"} {
		for _, raw := range rawPaths {
			target, isLocal, err := prepareExternalTarget(raw, goos)
			if err != nil || !isLocal || target != raw {
				t.Errorf("%s %q: got (%q, local=%t, %v), want a verbatim local target", goos, raw, target, isLocal, err)
			}
		}
	}
}

// file:// URLs decode into the same namespace spelling (fileURIPath turns
// file:///?/GLOBAL/... into \\?\GLOBAL\...), so the share check must see them.
func TestAGYWave4LaneLNTNamespaceFileURLRejected(t *testing.T) {
	blocked := []string{
		"file:///?/GLOBAL/UNC/attacker.example/share/clip.mp4",
		"file:///?/GLOBAL/UNC/192.0.2.1/share/clip.mp4",
		"file:///?/GLOBALROOT/Device/Mup/attacker.example/share/clip.mp4",
		"file:///%3F/GLOBAL/UNC/attacker.example/share/clip.mp4",
	}
	for _, raw := range blocked {
		if p, err := resolveMediaInput(raw, true); err == nil {
			t.Errorf("resolveMediaInput(%q) = %q, want error", raw, p)
		}
		if target, isLocal, err := prepareExternalTarget(raw, "windows"); err == nil {
			t.Errorf("prepareExternalTarget(%q) = (%q, local=%t), want error", raw, target, isLocal)
		}
	}

	allowed := map[string]string{
		"file:///C:/Videos/clip.mp4":              `C:\Videos\clip.mp4`,
		"file:///?/GLOBAL/UNC/nas/share/clip.mp4": `\\?\GLOBAL\UNC\nas\share\clip.mp4`,
		"file://nas/share/movie.mp4":              `\\nas\share\movie.mp4`,
	}
	for raw, want := range allowed {
		got, err := resolveMediaInput(raw, true)
		if err != nil || got != want {
			t.Errorf("resolveMediaInput(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}
}

// AGY Wave-4 Lane L bug 2: a template-less "shift" catchup URL is built from
// the programme start and the live edge (utc/lutc) only, so a completed guide
// entry does not bound the origin window. It must stay non-finite, or the HLS
// output keeps every segment (-hls_list_size 0) without delete_segments.
func TestAGYWave4LaneLTemplateLessShiftStaysLive(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	start := now.Add(-3 * time.Hour)
	end := now.Add(-time.Hour) // completed past programme
	shift := model.Channel{
		model.KeyURL:     "https://tv.example/live/index.m3u8",
		model.KeyCatchup: "shift",
	}

	raw, ok := buildCatchupURLAt(shift, "", "", start, end, now, false)
	if !ok {
		t.Fatal("template-less shift catchup URL was not built")
	}
	wantUTC := "utc=" + strconv.FormatInt(start.Unix(), 10)
	wantLUTC := "lutc=" + strconv.FormatInt(now.Unix(), 10)
	if !strings.Contains(raw, wantUTC) || !strings.Contains(raw, wantLUTC) {
		t.Fatalf("shift URL %q lacks %q/%q", raw, wantUTC, wantLUTC)
	}
	// No end bound: the URL can only name a start and the live edge.
	if strings.Contains(raw, "utcend") || strings.Contains(raw, "playseek") {
		t.Fatalf("shift URL %q unexpectedly carries an end bound", raw)
	}

	if IsFiniteCatchup(shift, "", "", start, end, now, false) {
		t.Error("completed template-less shift programme classified as finite")
	}
	session := LookBackSession{IsShift: true, CatchupURL: raw, ProgramStart: start, ProgramEnd: end}
	if session.IsFinite(now) {
		t.Error("LookBackSession with IsShift classified as finite")
	}
	if IsFiniteCatchup(shift, "", "", start, time.Time{}, now, false) {
		t.Error("open-ended template-less shift programme classified as finite")
	}
	if IsFiniteCatchup(shift, "", "", start, now.Add(time.Hour), now, true) {
		t.Error("live-following template-less shift programme classified as finite")
	}

	// Boundary: a plain bounded archive with the same completed window is
	// still finite, and so is shift playback bounded by an explicit template.
	archive := model.Channel{model.KeyURL: "https://tv.example/vod/archive.m3u8"}
	if !IsFiniteCatchup(archive, "", "", start, end, now, false) {
		t.Error("completed non-shift archive classified as non-finite")
	}
	boundedShift := model.Channel{
		model.KeyURL:           "https://tv.example/live/index.m3u8",
		model.KeyCatchup:       "shift",
		model.KeyCatchupSource: "?utc={utc}&utcend={utcend}",
	}
	if !IsFiniteCatchup(boundedShift, "", "", start, end, now, false) {
		t.Error("shift playback with an explicit bounded template classified as non-finite")
	}
	plainSession := LookBackSession{CatchupURL: "https://tv.example/vod/archive.m3u8", ProgramStart: start, ProgramEnd: end}
	if !plainSession.IsFinite(now) {
		t.Error("completed non-shift LookBackSession classified as non-finite")
	}
}

// AGY Wave-4 Lane L bug 3: Connection nominates hop-by-hop fields (RFC 9110
// §7.6.1), duplicate spellings must not emit two lines, and empty/invalid
// values must be dropped without shadowing a later usable spelling.
func TestAGYWave4LaneLFFmpegHeaderBlockConnectionDedupAndEmptyValues(t *testing.T) {
	headers := map[string]string{
		// Sanitized key spelling: the surrounding whitespace is trimmed.
		" Connection ": "x-hop, X-DROP-TWO, close",
		"Accept":       "application/json",
		"accept":       "text/plain",
		"Host":         "internal.example",
		"Range":        "bytes=0-",
		"Referer":      "https://headers.example/ref",
		"referer":      "https://headers.example/ref2",
		"User-Agent":   "Kankan/1.0",
		"X-Control":    "value\x01",
		"X-Drop-Two":   "drop-secret",
		"X-Empty":      "   ",
		"X-Fallback":   " \t ",
		"x-fallback":   "good",
		"X-Hop":        "hop-secret",
		"x-hop":        "hop-secret-lower",
		"X-Inject":     "value\r\nX-Smuggled: 1",
		"X-Keep":       "kept",
	}
	const want = "Referer: https://portal.example/\r\n" +
		"Accept: application/json\r\n" +
		"X-Keep: kept\r\n" +
		"x-fallback: good\r\n"
	for i := 0; i < 32; i++ {
		var b strings.Builder
		writeFFmpegHeaderBlock(&b, "https://portal.example/", headers, true)
		got := b.String()
		if got != want {
			t.Fatalf("iteration %d: header block = %q, want %q", i, got, want)
		}
	}
	var b strings.Builder
	writeFFmpegHeaderBlock(&b, "https://portal.example/", headers, true)
	block := b.String()
	for _, leaked := range []string{"hop-secret", "drop-secret", "X-Empty", "X-Fallback:", "internal.example", "Kankan/1.0", "bytes=0-", "application/json\r\nAccept"} {
		if strings.Contains(block, leaked) {
			t.Errorf("header block leaked %q:\n%s", leaked, block)
		}
	}
}

func TestAGYWave4LaneLFFmpegHeaderBlockInvalidConnectionNominatesNothing(t *testing.T) {
	for _, conn := range []string{
		"X-Hop\r\nX-Smuggled: 1",
		"X-Hop\x00",
		"x hop",
		"",
	} {
		var b strings.Builder
		writeFFmpegHeaderBlock(&b, "", map[string]string{
			"Connection": conn,
			"X-Hop":      "must-stay",
		}, false)
		if got := b.String(); got != "X-Hop: must-stay\r\n" {
			t.Errorf("Connection %q: block = %q, want only X-Hop", conn, got)
		}
	}
}

func TestAGYWave4LaneLFFmpegHeaderBlockRefererAndRangeRules(t *testing.T) {
	var b strings.Builder
	writeFFmpegHeaderBlock(&b, "https://portal.example/", map[string]string{
		"Referer": "https://headers.example/ref",
		"referer": "https://headers.example/ref2",
	}, false)
	if got := b.String(); got != "Referer: https://portal.example/\r\n" {
		t.Errorf("referer dedupe block = %q", got)
	}

	for _, tc := range []struct {
		skipRange bool
		want      string
	}{
		{skipRange: true, want: ""},
		{skipRange: false, want: "Range: bytes=0-\r\n"},
	} {
		var rb strings.Builder
		writeFFmpegHeaderBlock(&rb, "", map[string]string{"Range": "bytes=0-"}, tc.skipRange)
		if got := rb.String(); got != tc.want {
			t.Errorf("skipRange=%t: block = %q, want %q", tc.skipRange, got, tc.want)
		}
	}

	// Whitespace-only values never reach FFmpeg as an empty header line.
	var eb strings.Builder
	writeFFmpegHeaderBlock(&eb, "", map[string]string{"X-Empty": " \t ", "X-Tab": "\t"}, false)
	if got := eb.String(); got != "" {
		t.Errorf("empty-value block = %q, want no lines", got)
	}
}

// AGY Wave-4 Lane L bug 4: when url.Parse rejects an HTTP(S) URL (for example
// a bad escape beside URL userinfo), the URL cannot be inspected for
// credentials, so the relay decision must fail closed instead of handing the
// malformed address straight to a native engine.
func TestAGYWave4LaneLNativeRelayFailsClosedOnMalformedHTTPURL(t *testing.T) {
	malformed := []string{
		"https://user:hunter2@tv.example/live%zz.m3u8",
		"http://user:hunter2@tv.example/live%zz.m3u8",
		"https://tv.example/live%zz.m3u8",
	}
	for _, raw := range malformed {
		if _, err := url.Parse(strings.TrimSpace(raw)); err == nil {
			t.Fatalf("fixture %q is no longer rejected by url.Parse", raw)
		}
	}
	for _, goos := range []string{"windows", "linux", "darwin"} {
		for _, raw := range malformed {
			if !needsNativeProxyRelayForOS(goos, raw, "", false, nil) {
				t.Errorf("%s %q: relay = false, want fail-closed true", goos, raw)
			}
		}
	}

	// A clean at-sign path carries no userinfo and stays direct off Windows.
	for _, goos := range []string{"linux", "darwin"} {
		if needsNativeProxyRelayForOS(goos, "https://tv.example/@user/live.m3u8", "", false, nil) {
			t.Errorf("%s: clean /@user/ path forced the relay", goos)
		}
		if !needsNativeProxyRelayForOS(goos, "https://user:hunter2@tv.example/live.m3u8", "", false, nil) {
			t.Errorf("%s: well-formed userinfo did not force the relay", goos)
		}
	}
}

// AGY Wave-4 Lane L2 bug 1a: `\\.\` (and every non-literal-`\\?\` spelling,
// including forward-slash and mixed forms) is fully normalized by Win32 before
// it reaches the device namespace. Validation must run on the normalized path:
// dot segments, trailing spaces/dots and separator style cannot hide GLOBAL,
// UNC or GLOBALROOT.
func TestAGYWave4LaneLDotDeviceNormalizationRejectsNormalizedShares(t *testing.T) {
	blocked := []string{
		`\\.\foo\..\UNC\evil.example\share\clip.mp4`,
		`\\.\.\GLOBAL\UNC\evil.example\share\clip.mp4`,
		`\\.\GLOBAL.\UNC\evil.example\share\clip.mp4`,
		`\\.\GLOBAL \UNC\evil.example\share\clip.mp4`,
		`\\.\UNC.\evil.example\share\clip.mp4`,
		`\\.\GLOBAL\..\GLOBALROOT\Device\Mup\evil.example\share\clip.mp4`,
		`\\.\GLOBALROOT.\Device\Mup\evil.example\share\clip.mp4`,
		`\\.\GLOBAL\foo\..\..\UNC\192.0.2.1\share\clip.mp4`,
		`\\evil.example\..\nas\share\clip.mp4`,
		`//?/GLOBAL/UNC/evil.example/share/clip.mp4`,
		`//./foo/../UNC/evil.example/share/clip.mp4`,
		`/\evil.example\share\clip.mp4`,
		`\/evil.example\share\clip.mp4`,
		`\/.\GLOBAL\UNC\evil.example\share\clip.mp4`,
		`/\.\UNC\evil.example\share\clip.mp4`,
		`\\?\GLOBAL\UNC\evil.example\share\clip.mp4`,
		`\\?\GLOBALROOT\Device\Mup\evil.example\share\clip.mp4`,
	}
	for _, path := range blocked {
		if !RemoteShareLocalPath(path) {
			t.Errorf("RemoteShareLocalPath(%q) = false, want true", path)
		}
	}

	// Win32-normalized local targets stay openable, including the spellings
	// the normalization itself produces.
	allowed := []string{
		`\\?\C:\Videos\clip.mp4`,
		`\\.\C:\Videos\clip.mp4`,
		`\\?\Volume{12345678-1234-1234-1234-1234567890ab}\clip.mp4`,
		`\\nas\share\clip.mp4`,
		`\\nas.\share\clip.mp4`,
		`\\nas\share\..\..\clip.mp4`,
		`\\?\UNC\nas\share\clip.mp4`,
		`\\.\UNC\nas\share\clip.mp4`,
		`\\.\..\C:\Videos\clip.mp4`,
		`//?/C:/Videos/clip.mp4`,
		`\Videos\clip.mp4`,
	}
	for _, path := range allowed {
		if RemoteShareLocalPath(path) {
			t.Errorf("RemoteShareLocalPath(%q) = true, want false", path)
		}
	}
}

// AGY Wave-4 Lane L2 bug 1b: the external launcher and the relay must classify
// every equivalent spelling identically. Mixed leading separators (`\/`, `/\`)
// are normalized by Windows to a UNC path, so on Windows resolveMediaInput
// must not skip the share guard just because isWindowsPath missed the
// spelling. On POSIX the same strings are ordinary file names (Lane L3
// finding 3): backslashes are literal path characters, so they stay local.
func TestAGYWave4LaneLMixedSeparatorGuardAgreesAcrossEntryPoints(t *testing.T) {
	blocked := []string{
		`\/evil.example\share\clip.mp4`,
		`/\evil.example\share\clip.mp4`,
		`\//evil.example/share/clip.mp4`,
		`\/192.0.2.1\share\clip.mp4`,
	}
	for _, raw := range blocked {
		if target, isLocal, err := prepareExternalTarget(raw, "windows"); err == nil {
			t.Errorf("windows prepareExternalTarget(%q) = (%q, local=%t), want rejection", raw, target, isLocal)
		}
		if target, err := resolveMediaInput(raw, true); err == nil {
			t.Errorf("windows resolveMediaInput(%q) = %q, want rejection", raw, target)
		}
	}
	for _, goos := range []string{"darwin", "linux"} {
		for _, raw := range blocked {
			if got, isLocal, err := prepareExternalTarget(raw, goos); err != nil || !isLocal || got != raw {
				t.Errorf("%s prepareExternalTarget(%q) = (%q, local=%t, %v), want verbatim local", goos, raw, got, isLocal, err)
			}
			if got, err := resolveMediaInput(raw, false); err != nil || got != raw {
				t.Errorf("%s resolveMediaInput(%q) = (%q, %v), want verbatim", goos, raw, got, err)
			}
		}
	}

	// Namespace spellings hidden in file URLs decode to the same guarded path.
	for _, raw := range []string{
		"file:///?/GLOBAL/UNC/evil.example/share/clip.mp4",
		"file:///%3F/GLOBAL/UNC/evil.example/share/clip.mp4",
		"file:///?/GLOBALROOT/Device/Mup/evil.example/share/clip.mp4",
	} {
		if target, err := resolveMediaInput(raw, true); err == nil {
			t.Errorf("resolveMediaInput(%q) = %q, want rejection", raw, target)
		}
		if target, isLocal, err := prepareExternalTarget(raw, "windows"); err == nil {
			t.Errorf("prepareExternalTarget(%q) = (%q, local=%t), want rejection", raw, target, isLocal)
		}
	}

	// A single leading separator roots the path on the current drive; it is
	// not a UNC share and must stay usable.
	allowed := []string{
		`\\?\C:\Videos\clip.mp4`,
		`\\.\C:\Videos\clip.mp4`,
		`\\?\Volume{12345678-1234-1234-1234-1234567890ab}\clip.mp4`,
		`\\nas\share\clip.mp4`,
		`\Videos\clip.mp4`,
	}
	for _, goos := range []string{"windows", "darwin", "linux"} {
		for _, raw := range allowed {
			if got, isLocal, err := prepareExternalTarget(raw, goos); err != nil || !isLocal || got != raw {
				t.Errorf("%s prepareExternalTarget(%q) = (%q, local=%t, %v), want verbatim local", goos, raw, got, isLocal, err)
			}
			if got, err := resolveMediaInput(raw, goos == "windows"); err != nil || got != raw {
				t.Errorf("%s resolveMediaInput(%q) = (%q, %v), want verbatim", goos, raw, got, err)
			}
		}
	}
}

// AGY Wave-4 Lane L2 bug 3: a shift endpoint spelled with an .mp4 extension
// can serve a live HLS playlist. The probed playlist must outrank the
// file-name heuristic, or FFmpeg keeps every segment without delete_segments.
func TestAGYWave4LaneLProbedLivePlaylistOverridesMP4FiniteHeuristic(t *testing.T) {
	const livePlaylist = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:7\n#EXTINF:4.0,\nseg7.ts\n#EXTINF:4.0,\nseg8.ts\n"
	const vodPlaylist = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXTINF:4.0,\nseg1.ts\n#EXT-X-ENDLIST\n"

	build := func(t *testing.T, body string) (StreamOptions, []string) {
		t.Helper()
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(origin.Close)
		opts := StreamOptions{
			URL:           origin.URL + "/live/ch1.mp4?utc=1700000000&lutc=1700003600",
			ForceTransmux: true,
			Timeout:       5 * time.Second,
		}
		probe := probeHTTPMedia(t.Context(), opts)
		if !probe.isPlaylist {
			t.Fatalf("probe did not recognize the HLS playlist: %+v", probe)
		}
		// Mirror startFFmpegHLSSessionWithProbe's option derivation.
		opts.IsFinite = opts.IsFinite || probe.finite || (probe.isRawTS && probe.knownLength)
		opts.probedLiveMP4 = probe.liveMP4
		opts.probedPlaylist = probe.isPlaylist
		return opts, BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", true)
	}

	liveOpts, liveArgs := build(t, livePlaylist)
	if liveOpts.IsFinite || liveOpts.finiteHLS() {
		t.Fatalf("live playlist at .mp4 URL classified finite: %+v", liveOpts)
	}
	if !strings.Contains(strings.Join(liveArgs, " "), "delete_segments") {
		t.Errorf("live playlist args lack delete_segments: %v", liveArgs)
	}
	if i := slices.Index(liveArgs, "-hls_list_size"); i < 0 || liveArgs[i+1] == "0" {
		t.Errorf("live playlist -hls_list_size = %v, want a rolling window", liveArgs)
	}
	if strings.Contains(strings.Join(liveArgs, " "), "hls_playlist_type event") {
		t.Errorf("live playlist args unexpectedly use an EVENT playlist: %v", liveArgs)
	}
	for _, flag := range []string{"-reconnect", "-reconnect_streamed", "-reconnect_on_network_error", "-reconnect_delay_max"} {
		if !slices.Contains(liveArgs, flag) {
			t.Errorf("live playlist args lack %s: %v", flag, liveArgs)
		}
	}

	vodOpts, vodArgs := build(t, vodPlaylist)
	if !vodOpts.IsFinite || !vodOpts.finiteHLS() {
		t.Fatalf("ENDLIST playlist at .mp4 URL did not stay finite: %+v", vodOpts)
	}
	vodJoined := strings.Join(vodArgs, " ")
	if !strings.Contains(vodJoined, "hls_playlist_type event") || strings.Contains(vodJoined, "delete_segments") {
		t.Errorf("finite playlist args = %v, want EVENT without delete_segments", vodArgs)
	}
	if i := slices.Index(vodArgs, "-hls_list_size"); i < 0 || vodArgs[i+1] != "0" {
		t.Errorf("finite playlist -hls_list_size = %v, want 0", vodArgs)
	}
	for _, flag := range []string{"-reconnect", "-reconnect_streamed"} {
		if slices.Contains(vodArgs, flag) {
			t.Errorf("finite playlist args unexpectedly carry %s: %v", flag, vodArgs)
		}
	}
}

// AGY Wave-4 Lane L2 bug 4: Connection-nominated fields are hop-by-hop. The
// dedicated referer argument and the Go relay's upstream headers must both
// honor the nomination, so a playlist cannot smuggle Referer or a custom field.
func TestAGYWave4LaneLConnectionNominatedRefererSuppressed(t *testing.T) {
	var b strings.Builder
	writeFFmpegHeaderBlock(&b, "https://portal.example/", map[string]string{
		"Connection": "Referer, X-Hop",
		"Referer":    "https://playlist.example/",
		"X-Hop":      "hop-secret",
		"X-Keep":     "kept",
	}, false)
	if got := b.String(); got != "X-Keep: kept\r\n" {
		t.Errorf("header block = %q, want only X-Keep", got)
	}

	var c strings.Builder
	writeFFmpegHeaderBlock(&c, "https://portal.example/", map[string]string{"X-Keep": "kept"}, false)
	if got, want := c.String(), "Referer: https://portal.example/\r\nX-Keep: kept\r\n"; got != want {
		t.Errorf("header block = %q, want %q", got, want)
	}
}

func TestAGYWave4LaneLRelayHeaderTemplateStripsConnectionNominated(t *testing.T) {
	tmpl := relayHeaderTemplate(map[string]string{
		"Connection": "Referer, X-Hop, User-Agent",
		"connection": "x-hop2",
		"Referer":    "https://playlist.example/",
		"X-Hop":      "hop-secret",
		"X-Hop2":     "hop2-secret",
		"X-Keep":     "keep",
		"User-Agent": "PlaylistUA/1.0",
	}, "Kankan/1.0")
	for _, name := range []string{"Referer", "X-Hop", "X-Hop2", "User-Agent"} {
		if got := tmpl.header.Get(name); got != "" {
			t.Errorf("relay template leaked nominated %s = %q", name, got)
		}
	}
	if got := tmpl.header.Get("X-Keep"); got != "keep" {
		t.Errorf("relay template X-Keep = %q, want keep", got)
	}

	// An invalid Connection value nominates nothing and is itself dropped by
	// header validation, so the custom field must survive.
	invalid := relayHeaderTemplate(map[string]string{
		"Connection": "X-Hop\r\nX-Smuggled: 1",
		"X-Hop":      "stays",
	}, "")
	if got := invalid.header.Get("X-Hop"); got != "stays" {
		t.Errorf("invalid Connection stripped X-Hop: %q", got)
	}
}

// AGY Wave-4 Lane L2 bug 5: the next catchup window is classified by the rule
// that builds its URL, not by the window playback just left.
func TestAGYWave4LaneLAdvanceToNextProgramRecomputesIsShift(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	prog := LookBackProgram{Title: "Next", Start: now.Add(-2 * time.Hour), End: now.Add(-time.Hour)}
	base := LookBackSession{
		ChannelKey:          "ch",
		ProgramTitle:        "Current",
		ProgramStart:        now.Add(-4 * time.Hour),
		ProgramEnd:          now.Add(-2 * time.Hour),
		CatchupURL:          "https://tv.example/live/index.m3u8",
		FollowsLiveTimeline: false,
		FollowingPrograms:   []LookBackProgram{prog},
	}
	shiftChannel := model.Channel{
		model.KeyURL:     "https://tv.example/live/index.m3u8",
		model.KeyCatchup: "shift",
	}
	archiveChannel := model.Channel{
		model.KeyURL:           "https://tv.example/live/index.m3u8",
		model.KeyCatchup:       "default",
		model.KeyCatchupSource: "https://tv.example/vod/archive.m3u8?utc={utc}&utcend={utcend}",
	}
	boundedShiftChannel := model.Channel{
		model.KeyURL:           "https://tv.example/live/index.m3u8",
		model.KeyCatchup:       "shift",
		model.KeyCatchupSource: "https://tv.example/vod/archive.m3u8?utc={utc}&utcend={utcend}",
	}

	newSession := func(isShift bool) LookBackSession {
		session := base
		session.IsShift = isShift
		return session
	}

	shiftSession := newSession(true)
	next, toLive, ok := shiftSession.AdvanceToNextProgram(archiveChannel, "", "", false, now)
	if !ok || toLive || next == nil {
		t.Fatalf("shift -> archive advance = (%v, toLive=%t, ok=%t), want a new session", next, toLive, ok)
	}
	if next.IsShift {
		t.Error("shift session advanced into an archive rule still reports IsShift")
	}

	plainSession := newSession(false)
	next, toLive, ok = plainSession.AdvanceToNextProgram(shiftChannel, "", "", false, now)
	if !ok || toLive || next == nil {
		t.Fatalf("plain -> shift advance = (%v, toLive=%t, ok=%t), want a new session", next, toLive, ok)
	}
	if !next.IsShift {
		t.Error("plain session advanced into a template-less shift rule reports IsShift=false")
	}

	boundedSession := newSession(false)
	next, _, ok = boundedSession.AdvanceToNextProgram(boundedShiftChannel, "", "", false, now)
	if !ok || next == nil {
		t.Fatal("plain -> bounded shift advance did not build a session")
	}
	if next.IsShift {
		t.Error("shift rule with a bounded template must not report IsShift")
	}

	// A shift session that advances into its own template-less rule stays
	// shift, so the derivation is not merely "always false".
	shiftToShift := newSession(true)
	next, _, ok = shiftToShift.AdvanceToNextProgram(shiftChannel, "", "", false, now)
	if !ok || next == nil {
		t.Fatal("shift -> shift advance did not build a session")
	}
	if !next.IsShift {
		t.Error("shift -> shift advance lost IsShift")
	}
}

// AGY Wave-4 Lane L3 finding 1: the launcher validated the input spelling but
// handed Windows a rewritten (literal `\\?\`) path. `//?/UNC/nas./share/x` is
// normalized to the server `nas` by the guard, but the rewritten
// `\\?\UNC\nas.\share\x` skips normalization and contacts `nas.` instead. The
// same decision must hold across the external launcher, the relay decoder and
// the built-in guard, and an accepted target must never be rejected when it is
// passed back in directly.
func TestAGYWave4LaneL3FinalRewrittenTargetValidated(t *testing.T) {
	const rewritten = `\\?\UNC\nas.\share\clip.mp4`
	if !RemoteShareLocalPath(rewritten) {
		t.Fatalf("RemoteShareLocalPath(%q) = false; the rewritten path is the hazardous one", rewritten)
	}
	const raw = `//?/UNC/nas./share/clip.mp4`
	if RemoteShareLocalPath(raw) {
		t.Fatalf("RemoteShareLocalPath(%q) = true; the normalized input spelling names the LAN server nas", raw)
	}
	if target, isLocal, err := prepareExternalTarget(raw, "windows"); err == nil {
		t.Errorf("prepareExternalTarget(%q) = (%q, local=%t), want rejection: the final path contacts nas.", raw, target, isLocal)
	}
	if got, err := resolveMediaInput(raw, true); err == nil {
		t.Errorf("resolveMediaInput(%q) = %q, want rejection", raw, got)
	}
	if LocalPlaybackTargetAllowed(raw, "windows") {
		t.Errorf("LocalPlaybackTargetAllowed(%q, windows) = true, want false", raw)
	}

	// A rewrite that stays on the same safe spelling is accepted everywhere,
	// and the handed-off target is itself accepted when validated directly.
	for _, consistent := range []string{
		`//?/UNC/nas/share/clip.mp4`,
		`//?/C:/Videos/clip.mp4`,
	} {
		target, isLocal, err := prepareExternalTarget(consistent, "windows")
		if err != nil || !isLocal {
			t.Fatalf("prepareExternalTarget(%q) = (%q, local=%t, %v), want a local target", consistent, target, isLocal, err)
		}
		if got, err := resolveMediaInput(target, true); err != nil || got != target {
			t.Errorf("handed-off target %q re-validated as (%q, %v); launcher and relay disagree", target, got, err)
		}
		if !LocalPlaybackTargetAllowed(target, "windows") {
			t.Errorf("handed-off target %q rejected by the built-in guard", target)
		}
	}
}

// AGY Wave-4 Lane L3 finding 2: literal `\\?\` paths skip Win32 normalization,
// so ".." may never pop the UNC server/share (the kernel cannot either), and
// the device namespace is an allowlist: only UNC shares, drive roots and
// volume GUIDs are local, while GLOBALROOT, GLOBAL??, Device, Pipe and every
// other object-manager name can reach the network redirectors.
func TestAGYWave4LaneL3DeviceNamespaceAllowlist(t *testing.T) {
	blocked := []string{
		`\\?\UNC\evil.com\share\..\..\nas\share\clip.mp4`,
		`\\?\GLOBAL??\UNC\evil.com\s`,
		`\\.\C:\..\UNC\evil.com\s`,
		`\\?\Device\Mup\evil.com\s`,
		`\\?\GLOBALROOT\Device\Mup\evil.com\s`,
		`\\.\GLOBAL??\UNC\evil.com\s`,
		`\\.\Device\LanmanRedirector\evil.com\s`,
		`\\?\Pipe\evil`,
		`//?/GLOBALROOT/Device/Mup/evil.com/s`,
	}
	for _, path := range blocked {
		if !RemoteShareLocalPath(path) {
			t.Errorf("RemoteShareLocalPath(%q) = false, want true", path)
		}
		if got, err := resolveMediaInput(path, true); err == nil {
			t.Errorf("resolveMediaInput(%q) = %q, want rejection", path, got)
		}
		if LocalPlaybackTargetAllowed(path, "windows") {
			t.Errorf("LocalPlaybackTargetAllowed(%q, windows) = true, want false", path)
		}
	}
	allowed := []string{
		`\\?\C:\v.mp4`,
		`\\.\C:\v.mp4`,
		`\\?\Volume{11111111-2222-3333-4444-555555555555}\v.mp4`,
		`\\.\Volume{11111111-2222-3333-4444-555555555555}\v.mp4`,
		`\\nas\share\v.mp4`,
		`\\?\UNC\nas\share\v.mp4`,
		`\\.\UNC\nas\share\v.mp4`,
		`\\?\GLOBAL\UNC\nas\share\v.mp4`,
	}
	for _, path := range allowed {
		if RemoteShareLocalPath(path) {
			t.Errorf("RemoteShareLocalPath(%q) = true, want false", path)
		}
		if got, err := resolveMediaInput(path, true); err != nil || got != path {
			t.Errorf("resolveMediaInput(%q) = (%q, %v), want the verbatim path", path, got, err)
		}
	}
	// A normalized device UNC keeps its locked server/share root: ".." cannot
	// walk off the LAN share and onto a dotted host.
	if RemoteShareLocalPath(`\\.\UNC\nas\share\..\..\evil.com\share\v.mp4`) {
		t.Error("normalized device UNC that stays on nas was rejected")
	}
}

// AGY Wave-4 Lane L3 finding 3: POSIX paths are not Windows paths. `/\name`
// and `//name` are ordinary absolute paths, and a file:// URL with an empty
// authority decodes to path text, not a share host. The same literal-percent
// repair must apply to every decoder.
func TestAGYWave4LaneL3PosixPathsAndFileURLAuthority(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		for raw, want := range map[string]string{
			`/\archive.example/clip.mp4`:      `/\archive.example/clip.mp4`,
			"file:////media.example/clip.mp4": "//media.example/clip.mp4",
			"file:///tmp/100%.mp4":            "/tmp/100%.mp4",
			"file://localhost/tmp/100%.mp4":   "/tmp/100%.mp4",
		} {
			target, isLocal, err := prepareExternalTarget(raw, goos)
			if err != nil || !isLocal || target != want {
				t.Errorf("%s prepareExternalTarget(%q) = (%q, local=%t, %v), want (%q, local=true)", goos, raw, target, isLocal, err, want)
			}
			if got, err := resolveMediaInput(raw, false); err != nil || got != want {
				t.Errorf("%s resolveMediaInput(%q) = (%q, %v), want %q", goos, raw, got, err, want)
			}
			if !LocalPlaybackTargetAllowed(raw, goos) {
				t.Errorf("%s LocalPlaybackTargetAllowed(%q) = false, want true", goos, raw)
			}
		}
	}
	// The authority is judged separately from path text on every host: a
	// routable share host in file:// is never a local file.
	for _, goos := range []string{"darwin", "linux", "windows"} {
		const remote = "file://evil.com/share/clip.mp4"
		if target, isLocal, err := prepareExternalTarget(remote, goos); err == nil {
			t.Errorf("%s prepareExternalTarget(%q) = (%q, local=%t), want rejection", goos, remote, target, isLocal)
		}
		if got, err := resolveMediaInput(remote, goos == "windows"); err == nil {
			t.Errorf("%s resolveMediaInput(%q) = %q, want rejection", goos, remote, got)
		}
		if LocalPlaybackTargetAllowed(remote, goos) {
			t.Errorf("%s LocalPlaybackTargetAllowed(%q) = true, want false", goos, remote)
		}
	}
	// On Windows the same spelling is path text that resolves to a share, so
	// the OS-specific reading still rejects it.
	if LocalPlaybackTargetAllowed("file:////media.example/clip.mp4", "windows") {
		t.Error("windows file-URL POSIX path escaped as a local file")
	}
}

// AGY Wave-4 Lane L3 finding 4: a shift endpoint spelled `.mp4` can serve an
// HLS master playlist. With HLSPreselect requested, StartSession must probe
// before taking the native-MP4 shortcut, detect the playlist and perform HLS
// preselection instead of publishing `stream.mp4`.
func TestAGYWave4LaneL3StartSessionPreselectsHLSAtMP4URL(t *testing.T) {
	const master = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=1280x720\nch1_720p.m3u8\n"
	const media = "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:4.0,\nseg1.ts\n"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/ch1.mp4":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, master)
		case "/live/ch1_720p.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, media)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartSession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/ch1.mp4?utc=1&lutc=2",
		HLSPreselect:       true,
		ForceTransmux:      false,
		DisableSystemProxy: true,
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()
	if !sess.entryIsPlaylist {
		t.Fatalf("entryIsPlaylist = false; the HLS master was not detected at an .mp4 URL")
	}
	if strings.Contains(sess.LocalURL, "stream.mp4") {
		t.Fatalf("LocalURL = %q, want the playlist entry, not a native .mp4", sess.LocalURL)
	}
	if !strings.Contains(sess.OriginalURL, "ch1_720p.m3u8") {
		t.Fatalf("OriginalURL = %q, want the preselected variant", sess.OriginalURL)
	}
}

// localTestHeaderValue looks a header up case-insensitively in a raw map.
func localTestHeaderValue(headers map[string]string, name string) (string, bool) {
	for k, v := range headers {
		if strings.EqualFold(strings.TrimSpace(k), name) {
			return v, true
		}
	}
	return "", false
}

// AGY Wave-4 Lane L3 finding 5a: Connection-nominated fields are hop-by-hop.
// The dedicated native UserAgent/Referer request fields live outside the header
// map, so the nomination must clear them there too.
func TestAGYWave4LaneL3ConnectionNominatedNativeFields(t *testing.T) {
	req := PlanNativeOpenRequest(NativeOpenConfig{
		UserAgent: "Kankan/1.0",
		Referer:   "https://portal.example/",
		Headers: map[string]string{
			"Connection": "Referer, User-Agent",
			"X-Keep":     "keep",
		},
	})
	if req.UserAgent != "" {
		t.Errorf("UserAgent = %q, want cleared by the Connection nomination", req.UserAgent)
	}
	if req.Referer != "" {
		t.Errorf("Referer = %q, want cleared by the Connection nomination", req.Referer)
	}
	if req.Headers["X-Keep"] != "keep" {
		t.Errorf("X-Keep = %q, want keep", req.Headers["X-Keep"])
	}

	control := PlanNativeOpenRequest(NativeOpenConfig{
		UserAgent: "Kankan/1.0",
		Referer:   "https://portal.example/",
	})
	if control.UserAgent != "Kankan/1.0" || control.Referer != "https://portal.example/" {
		t.Errorf("control request = (%q, %q), want the configured fields", control.UserAgent, control.Referer)
	}
}

// AGY Wave-4 Lane L3 finding 5b: source.ApplyHeaders stores a Host override in
// req.Host, outside req.Header, so a `Connection: Host` nomination must clear
// that field as well.
func TestAGYWave4LaneL3ConnectionNominatedHostCleared(t *testing.T) {
	headers := map[string]string{
		"Connection": "Host, X-Hop",
		"Host":       "internal.example",
		"X-Hop":      "hop-secret",
		"X-Keep":     "keep",
	}
	tmpl := relayHeaderTemplate(headers, "Kankan/1.0")
	if tmpl.host != "" {
		t.Errorf("relay template host = %q, want cleared", tmpl.host)
	}
	if got := tmpl.header.Get("X-Hop"); got != "" {
		t.Errorf("relay template X-Hop = %q, want stripped", got)
	}
	if got := tmpl.header.Get("X-Keep"); got != "keep" {
		t.Errorf("relay template X-Keep = %q, want keep", got)
	}

	req, err := http.NewRequest(http.MethodGet, "https://origin.example/live.m3u8", nil)
	if err != nil {
		t.Fatal(err)
	}
	applyRelayRequestHeaders(req, headers, "Kankan/1.0")
	if req.Host != "" {
		t.Errorf("request Host = %q, want cleared", req.Host)
	}
	if got := req.Header.Get("X-Hop"); got != "" {
		t.Errorf("request X-Hop = %q, want stripped", got)
	}
	if got := req.Header.Get("X-Keep"); got != "keep" {
		t.Errorf("request X-Keep = %q, want keep", got)
	}
}

// AGY Wave-4 Lane L3 finding 5c: an RTSP cross-origin redirect strips
// credential headers; the Connection nomination must be computed first, or a
// nominated cross-origin-safe field survives after Connection itself is gone.
func TestAGYWave4LaneL3ConnectionNominatedAcrossRTSPRedirect(t *testing.T) {
	opts := StreamOptions{
		URL: "https://origin.example/live",
		Headers: map[string]string{
			"Connection":    "Accept, Authorization",
			"Accept":        "application/x-mpegurl",
			"Authorization": "Bearer secret",
			"Cookie":        "session=1",
			"X-Keep":        "keep",
		},
	}
	scope := scopeRTSPRedirect(opts.URL, "https://other.example/live", opts)
	if scope.Refused {
		t.Fatal("cross-origin HTTPS redirect was refused")
	}
	if got, ok := localTestHeaderValue(scope.Headers, "Accept"); ok {
		t.Errorf("scoped headers kept nominated Accept = %q", got)
	}
	for _, name := range []string{"Connection", "Authorization", "Cookie", "X-Keep"} {
		if got, ok := localTestHeaderValue(scope.Headers, name); ok {
			t.Errorf("scoped headers kept origin-scoped %s = %q", name, got)
		}
	}
	if scope.Referer != "" {
		t.Errorf("scoped Referer = %q, want cleared", scope.Referer)
	}

	// Same-origin redirects keep the nomination policy for the origin hop: the
	// Connection field stays in the map and the relay template strips it.
	same := scopeRTSPRedirect(opts.URL, "https://origin.example/other", opts)
	if got, ok := localTestHeaderValue(same.Headers, "Connection"); !ok || got == "" {
		t.Error("same-origin scope lost the Connection header")
	}
	if same.Referer != opts.Referer {
		t.Errorf("same-origin Referer = %q, want preserved", same.Referer)
	}
}

// AGY Wave-4 Lane L3 finding 5d: the fusion audio options strip the primary's
// credential headers when the audio origin differs, but the Connection
// nomination must be captured first so a nominated field does not reappear on
// the audio hop (probe and relay alike).
func TestAGYWave4LaneL3ConnectionNominatedFusionAudioProbe(t *testing.T) {
	var mu sync.Mutex
	var seenAccept []string
	audio := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAccept = append(seenAccept, r.Header.Get("Accept"))
		mu.Unlock()
		w.Header().Set("Content-Type", "audio/aac")
		w.WriteHeader(http.StatusOK)
	}))
	defer audio.Close()

	opts := StreamOptions{
		URL:                "https://primary.example/live.m3u8",
		FusionAudioURL:     audio.URL + "/audio.aac",
		DisableSystemProxy: true,
		Timeout:            3 * time.Second,
		Headers: map[string]string{
			"Connection":    "Accept",
			"Accept":        "application/x-secret",
			"Authorization": "Bearer primary-secret",
			"X-Keep":        "keep",
		},
	}
	audioOpts := fusionAudioOptions(opts)
	if got, ok := localTestHeaderValue(audioOpts.Headers, "Accept"); ok {
		t.Errorf("fusion audio headers kept nominated Accept = %q", got)
	}
	if _, ok := localTestHeaderValue(audioOpts.Headers, "Authorization"); ok {
		t.Error("fusion audio headers kept the primary Authorization")
	}
	if _, ok := audioOpts.nominatedHeaders["accept"]; !ok {
		t.Error("fusion audio options lost the Connection nomination")
	}
	probe := probeHTTPMedia(t.Context(), audioOpts)
	_ = probe // Only the outgoing headers are under test.

	mu.Lock()
	accepts := append([]string(nil), seenAccept...)
	mu.Unlock()
	if len(accepts) == 0 {
		t.Fatal("fusion audio probe issued no request")
	}
	for _, got := range accepts {
		if got != "" {
			t.Errorf("fusion audio probe sent Accept = %q, want it stripped", got)
		}
	}
}

// AGY Wave-4 Lane L3 finding 5e: both FFmpeg and FFprobe pass the configured
// agent as a dedicated -user_agent argument. A `Connection: User-Agent`
// nomination must suppress that argument on both paths.
func TestAGYWave4LaneL3ConnectionNominatedUserAgentSuppressesArg(t *testing.T) {
	opts := StreamOptions{
		URL:       "https://tv.example/live/index.m3u8",
		UserAgent: "Kankan/2.0",
		Headers: map[string]string{
			"Connection": "User-Agent",
			"X-Keep":     "keep",
		},
	}
	args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)
	if slices.Contains(args, "-user_agent") {
		t.Errorf("FFmpeg args kept -user_agent despite the nomination: %v", args)
	}
	if joined := strings.Join(args, "\n"); !strings.Contains(joined, "X-Keep: keep") {
		t.Errorf("FFmpeg args lost X-Keep: %v", args)
	}

	control := opts
	control.Headers = nil
	if args := BuildFFmpegHLSArgs(control, control.URL, "seg_%05d.ts", "index.m3u8", false); !slices.Contains(args, "-user_agent") {
		t.Errorf("FFmpeg args lost the dedicated -user_agent without a nomination: %v", args)
	}

	probeArgs := appendHTTPInputHeaders(nil, opts, "", false)
	if slices.Contains(probeArgs, "-user_agent") {
		t.Errorf("FFprobe args kept -user_agent despite the nomination: %v", probeArgs)
	}
	if probeArgs := appendHTTPInputHeaders(nil, control, "", false); !slices.Contains(probeArgs, "-user_agent") {
		t.Errorf("FFprobe args lost the dedicated -user_agent without a nomination: %v", probeArgs)
	}
}
