package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"

	"binggantv/internal/model"
)

// TestNativeHLSProbeStripsConnectionNominatedHeaders pins the app-side native
// HLS probe to the relay's request policy: a Connection header nominates
// hop-by-hop fields, so neither the map entry nor a dedicated Referer/UA
// override may reach the origin.
func TestNativeHLSProbeStripsConnectionNominatedHeaders(t *testing.T) {
	var mu sync.Mutex
	var seen []http.Header
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg1.ts\n")
	}))
	defer origin.Close()

	probe := nativeHLSProbe{
		client: origin.Client(),
		url:    origin.URL + "/live.m3u8",
		ua:     "Kankan/1.0",
		headers: map[string]string{
			"Connection": "X-Hop, Referer, User-Agent",
			"X-Hop":      "hop-secret",
			"Referer":    "https://playlist.example/",
			"X-Keep":     "keep",
		},
	}
	if !probe.isLive(t.Context()) {
		t.Fatal("media playlist without ENDLIST classified as not live")
	}
	mu.Lock()
	headers := append([]http.Header(nil), seen...)
	mu.Unlock()
	if len(headers) == 0 {
		t.Fatal("probe issued no request")
	}
	for _, h := range headers {
		if got := h.Get("X-Hop"); got != "" {
			t.Errorf("probe sent nominated X-Hop = %q", got)
		}
		if got := h.Get("Referer"); got != "" {
			t.Errorf("probe sent nominated Referer = %q", got)
		}
		if got := h.Get("X-Keep"); got != "keep" {
			t.Errorf("probe X-Keep = %q, want keep", got)
		}
	}
}

// TestPlayerWindowLocalShareHelperWindowsSpellings pins the built-in player's
// local-target guard for every spelling Windows would resolve to an SMB share
// or the NT object-manager namespace. goos is explicit so the Windows rules
// run on every host.
func TestPlayerWindowLocalShareHelperWindowsSpellings(t *testing.T) {
	blocked := []string{
		`\\evil.example\share\clip.mp4`,
		`\\192.0.2.1\share\clip.mp4`,
		`\\?\GLOBAL\UNC\evil.example\share\clip.mp4`,
		`\\.\GLOBAL\UNC\evil.example\share\clip.mp4`,
		`\\.\GLOBALROOT\Device\Mup\evil.example\share\clip.mp4`,
		`\\?\GLOBALROOT\Device\Mup\evil.example\share\clip.mp4`,
		`\\.\foo\..\UNC\evil.example\share\clip.mp4`,
		`\\.\GLOBAL.\UNC\evil.example\share\clip.mp4`,
		`\\.\GLOBAL \UNC\evil.example\share\clip.mp4`,
		`\\.\GLOBAL\..\GLOBALROOT\Device\Mup\evil.example\share\clip.mp4`,
		`//?/GLOBAL/UNC/evil.example/share/clip.mp4`,
		`\/evil.example\share\clip.mp4`,
		`/\evil.example\share\clip.mp4`,
		`file://evil.example/share/clip.mp4`,
		`file:///?/GLOBAL/UNC/evil.example/share/clip.mp4`,
		`file:///%3F/GLOBAL/UNC/evil.example/share/clip.mp4`,
		`file:///?/GLOBALROOT/Device/Mup/evil.example/share/clip.mp4`,
	}
	for _, target := range blocked {
		if builtInLocalPlaybackTargetAllowed(target, "windows") {
			t.Errorf("builtInLocalPlaybackTargetAllowed(%q, windows) = true, want false", target)
		}
	}

	allowed := []string{
		`\\?\C:\Videos\clip.mp4`,
		`\\.\C:\Videos\clip.mp4`,
		`\\?\Volume{12345678-1234-1234-1234-1234567890ab}\clip.mp4`,
		`\\nas\share\clip.mp4`,
		`\\?\GLOBAL\UNC\nas\share\clip.mp4`,
		`//?/C:/Videos/clip.mp4`,
		`file:///C:/Videos/clip.mp4`,
		`file://nas/share/clip.mp4`,
		`C:\Videos\clip.mp4`,
		`/tmp/clip.mp4`,
	}
	for _, target := range allowed {
		if !builtInLocalPlaybackTargetAllowed(target, "windows") {
			t.Errorf("builtInLocalPlaybackTargetAllowed(%q, windows) = false, want true", target)
		}
	}
}

// TestPlayerWindowLocalShareHelperKeepsHostPathsLocal pins the OS split. On
// POSIX a backslash-led string (and `/\name`) is an ordinary file name, not a
// Windows UNC spelling, so it stays local; a file:// URL with a routable
// authority host names a share and is rejected on every host.
func TestPlayerWindowLocalShareHelperKeepsHostPathsLocal(t *testing.T) {
	if !builtInLocalPlaybackTargetAllowed("file:///?/GLOBAL/UNC/evil.example/share/clip.mp4", "darwin") {
		t.Error("darwin literal /?/GLOBAL path rejected")
	}
	if builtInLocalPlaybackTargetAllowed("file://evil.example/share/clip.mp4", "darwin") {
		t.Error("darwin file URL share host was accepted")
	}
	if !builtInLocalPlaybackTargetAllowed(`\\evil.example\share\clip.mp4`, "darwin") {
		t.Error("darwin literal backslash path rejected")
	}
	if !builtInLocalPlaybackTargetAllowed(`/\archive.example/clip.mp4`, "darwin") {
		t.Error("darwin literal /\\archive path rejected")
	}
	if !builtInLocalPlaybackTargetAllowed("file:////media.example/clip.mp4", "darwin") {
		t.Error("darwin POSIX //media.example path rejected")
	}
	if !builtInLocalPlaybackTargetAllowed("file:///tmp/100%.mp4", "darwin") {
		t.Error("darwin legacy literal-percent path rejected")
	}
	if !builtInLocalPlaybackTargetAllowed("/tmp/clip.mp4", "darwin") {
		t.Error("darwin local path rejected")
	}
}

// localShareBlockedTargets returns the real-pipeline fixtures whose decision
// does not depend on the host OS: a file URL authority that names a routable
// share host. Windows-only namespace spellings are added when the test host is
// Windows, because on POSIX the same strings are literal file names.
func localShareBlockedTargets() []string {
	blocked := []string{
		"file://evil.example/share/clip.mp4",
		"file://192.0.2.1/share/clip.mp4",
	}
	if runtime.GOOS == "windows" {
		blocked = append(blocked,
			`\\evil.example\share\clip.mp4`,
			`\\192.0.2.1\share\clip.mp4`,
			`\\?\GLOBAL\UNC\evil.example\share\clip.mp4`,
			`\\.\GLOBAL\UNC\evil.example\share\clip.mp4`,
			`\\.\GLOBALROOT\Device\Mup\evil.example\share\clip.mp4`,
			`\\.\foo\..\UNC\evil.example\share\clip.mp4`,
			`\/evil.example\share\clip.mp4`,
			`/\evil.example\share\clip.mp4`,
		)
	}
	return blocked
}

// TestBuiltInLocalPlaybackRefusesRemoteShareBeforeBackend drives the real
// playback preparation the way a channel switch does: an authorized local
// channel whose target names a remote share must fail terminally before either
// the native engine or video.Open(localPath) can open it.
func TestBuiltInLocalPlaybackRefusesRemoteShareBeforeBackend(t *testing.T) {
	for _, target := range localShareBlockedTargets() {
		t.Run(target, func(t *testing.T) {
			a := &app{store: openMemoryStore(t)}
			a.settings.language = "简体中文"
			a.player.configID = "local"
			a.configs = []*model.Config{{ID: "local", Type: model.ConfigTypeLocal}}
			a.player.channel = model.Channel{model.KeyName: "Local", model.KeyURL: target}

			if reason := a.preparePlayerPlaybackAttempt(false, false, playerStartPoint{}, false); reason != "" {
				t.Fatalf("preparePlayerPlaybackAttempt = %q, want terminal handled locally", reason)
			}
			if a.player.loadErr != remoteLocalPlaybackError {
				t.Fatalf("loadErr = %q, want %q", a.player.loadErr, remoteLocalPlaybackError)
			}
			if a.player.isLocalFile || a.player.localPath != "" {
				t.Fatalf("blocked target reached local playback state: isLocalFile=%t localPath=%q", a.player.isLocalFile, a.player.localPath)
			}
			if a.player.loading {
				t.Fatal("blocked target left playback loading")
			}
			if a.player.relaySess != nil || a.player.loadCancel != nil {
				t.Fatal("blocked target started a playback pipeline")
			}
		})
	}
}

// TestBuiltInLocalPlaybackRefusesRemoteShareFusionTargets covers the fusion
// members, which FFmpeg opens directly as local inputs instead of the main
// playTarget.
func TestBuiltInLocalPlaybackRefusesRemoteShareFusionTargets(t *testing.T) {
	for _, key := range []string{model.KeyFusionVideo, model.KeyFusionAudio} {
		for _, target := range localShareBlockedTargets() {
			t.Run(key+"/"+target, func(t *testing.T) {
				a := &app{store: openMemoryStore(t)}
				a.settings.language = "简体中文"
				a.player.configID = "local"
				a.configs = []*model.Config{{ID: "local", Type: model.ConfigTypeLocal}}
				ch := model.Channel{
					model.KeyName:     "Fusion",
					model.KeyURL:      "https://tv.example/main.m3u8",
					model.KeyIsFusion: "1",
				}
				ch[key] = target
				a.player.channel = ch

				if reason := a.preparePlayerPlaybackAttempt(false, false, playerStartPoint{}, false); reason != "" {
					t.Fatalf("preparePlayerPlaybackAttempt = %q, want terminal handled locally", reason)
				}
				if a.player.loadErr != remoteLocalPlaybackError {
					t.Fatalf("loadErr = %q, want %q", a.player.loadErr, remoteLocalPlaybackError)
				}
				if a.player.isLocalFile || a.player.localPath != "" {
					t.Fatalf("blocked fusion target reached local playback state: isLocalFile=%t localPath=%q", a.player.isLocalFile, a.player.localPath)
				}
				if a.player.loading || a.player.relaySess != nil || a.player.loadCancel != nil {
					t.Fatal("blocked fusion target started a playback pipeline")
				}
			})
		}
	}
}

// AGY Wave-4 Lane L4 re-review finding 3: the built-in playback path used its
// own file-URL parser and dropped the shared decoder's returned path, so a
// legacy literal-percent URL such as `file:///tmp/100%.mp4` reached the
// backend as a URL (while the relay and launcher opened `/tmp/100%.mp4`).
// Classification, built-in playback and local fusion inputs must all agree.
func TestPlayerWindowLocalShareLegacyPercentFileURLResolvesConsistently(t *testing.T) {
	want := "/tmp/100%.mp4"
	if runtime.GOOS == "windows" {
		want = `\tmp\100%.mp4`
	}
	const raw = "file:///tmp/100%.mp4"

	if target, isLocal := classifyExternalTarget(raw); !isLocal || target != want {
		t.Fatalf("classifyExternalTarget(%q) = (%q, local=%t), want (%q, true)", raw, target, isLocal, want)
	}

	newLocalApp := func(ch model.Channel) *app {
		a := &app{store: openMemoryStore(t), disableVideoOpen: true}
		a.settings.language = "简体中文"
		cfg := &model.Config{ID: "local", Type: model.ConfigTypeLocal, Channels: []model.Channel{ch}}
		cfg.NormalizeDefaults()
		if err := a.store.SaveConfig(cfg); err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}
		a.player.configID = cfg.ID
		a.configs = []*model.Config{cfg}
		a.player.channel = ch
		return a
	}

	direct := newLocalApp(model.Channel{model.KeyName: "Local", model.KeyURL: raw})
	if reason := direct.preparePlayerPlaybackAttempt(false, false, playerStartPoint{}, false); reason != "" {
		t.Fatalf("preparePlayerPlaybackAttempt = %q, want terminal handled locally", reason)
	}
	if !direct.player.isLocalFile || direct.player.localPath != want {
		t.Fatalf("built-in localPath = %q (isLocalFile=%t), want %q", direct.player.localPath, direct.player.isLocalFile, want)
	}

	fusion := newLocalApp(model.Channel{
		model.KeyName:        "Fusion",
		model.KeyURL:         "https://tv.example/main.m3u8",
		model.KeyIsFusion:    "1",
		model.KeyFusionVideo: raw,
	})
	if reason := fusion.preparePlayerPlaybackAttempt(false, false, playerStartPoint{}, false); reason != "" {
		t.Fatalf("fusion preparePlayerPlaybackAttempt = %q, want terminal handled locally", reason)
	}
	if !fusion.player.isLocalFile || fusion.player.localPath != want {
		t.Fatalf("fusion localPath = %q (isLocalFile=%t), want %q", fusion.player.localPath, fusion.player.isLocalFile, want)
	}
}

// AGY Wave-4 Lane L4 re-review finding 5b: the native HLS probe re-applied the
// configured User-Agent on the cross-origin variant leg after
// StripCredentialHeaders removed the Connection header that nominated it.
// The nomination captured from the original headers must govern both legs.
func TestNativeHLSProbeCrossOriginVariantDropsNominatedUserAgent(t *testing.T) {
	const configuredUA = "Kankan-Secret/1.0"

	var mu sync.Mutex
	var seen []http.Header
	record := func(r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
	}

	variant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg1.ts\n")
	}))
	defer variant.Close()
	master := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\n"+variant.URL+"/var.m3u8\n")
	}))
	defer master.Close()

	probe := nativeHLSProbe{
		client:  master.Client(),
		url:     master.URL + "/live.m3u8",
		ua:      configuredUA,
		headers: map[string]string{"Connection": "User-Agent"},
	}
	if !probe.isLive(t.Context()) {
		t.Fatal("media playlist without ENDLIST classified as not live")
	}

	mu.Lock()
	headers := append([]http.Header(nil), seen...)
	mu.Unlock()
	if len(headers) < 2 {
		t.Fatalf("probe issued %d requests, want the master and its cross-origin variant", len(headers))
	}
	for _, h := range headers {
		if got := h.Get("User-Agent"); got == configuredUA {
			t.Errorf("probe restored nominated User-Agent %q", got)
		}
	}
}
