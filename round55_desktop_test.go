package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/epg"
	"kankan/internal/model"
)

func TestRound55ClosingMiniModeRestoresPreviousPinSetting(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.player.pinned = false

	wm := &windowManager{app: a}
	// Simulate an open window handle (pointer identity check in handlePlayerWindowClosed).
	fakeWin := &mygo.Window{}
	wm.playerWin = fakeWin

	// Enter Mini mode (without calling native OS methods on the zero-value window):
	// togglePlayerMiniMode saves playerMiniPrevPinned=false and sets miniMode=true, pinned=true.
	wm.playerWin = nil
	wm.togglePlayerMiniMode()
	if !a.player.miniMode || !a.player.pinned {
		t.Fatalf("expected mini mode to enable pin temporarily: mini=%t pinned=%t", a.player.miniMode, a.player.pinned)
	}
	wm.playerWin = fakeWin
	wm.handlePlayerWindowClosed(fakeWin)

	if a.player.miniMode {
		t.Fatal("expected miniMode=false after closing player window")
	}
	if a.player.pinned {
		t.Fatal("expected closing player window in mini mode to restore previous unpinned state (pinned=false)")
	}

	// Conversely, if player was ALREADY pinned before entering Mini mode, closing should keep pinned=true.
	a.player.pinned = true
	wm.playerWin = nil
	wm.togglePlayerMiniMode()
	wm.playerWin = fakeWin
	wm.handlePlayerWindowClosed(fakeWin)
	if !a.player.pinned {
		t.Fatal("expected closing player window in mini mode to preserve prior pinned=true state")
	}
}

func TestRound55LocalFileTrailingSpacePreservedAcrossFileURL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "video.mp4 ")
	if err := os.WriteFile(path, []byte("demo"), 0o600); err != nil {
		t.Fatal(err)
	}
	fileURL := filePathToURL(path)
	gotPath, ok := fileURLToLocalPath(fileURL)
	if !ok || gotPath != path {
		t.Fatalf("fileURLToLocalPath(%q) = (%q, %t), want (%q, true)", fileURL, gotPath, ok, path)
	}
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	ch := model.Channel{
		model.KeyName: "Trailing Space Video",
		model.KeyURL:  fileURL,
	}
	a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
	if !a.player.isLocalFile || a.player.localPath != path {
		t.Fatalf("expected player localPath %q preserved, got isLocal=%t localPath=%q", path, a.player.isLocalFile, a.player.localPath)
	}
}

func TestRound55WindowsBackslashExtendedAndLocalhostUNCFileURLs(t *testing.T) {
	cases := []struct {
		raw  string
		goos string
		want string
	}{
		{raw: `file:///\\nas\share\demo.mp4`, goos: "windows", want: `\\nas\share\demo.mp4`},
		{raw: `file:///\\?\C:\Videos\clip.mp4`, goos: "windows", want: `C:\Videos\clip.mp4`},
		{raw: `file:///\\?\UNC\nas\share\clip.mp4`, goos: "windows", want: `\\nas\share\clip.mp4`},
		{raw: `file:///?/D:/Movies/a%20b.mp4`, goos: "windows", want: `D:\Movies\a b.mp4`},
		{raw: `file://localhost/C$/demo.mp4`, goos: "windows", want: `\\localhost\C$\demo.mp4`},
		{raw: `file://localhost/C:/demo.mp4`, goos: "windows", want: `C:\demo.mp4`},
		{raw: `file://localhost/tmp/demo.mp4`, goos: "darwin", want: `/tmp/demo.mp4`},
	}
	for _, tc := range cases {
		got, ok := fileURLToLocalPathForOS(tc.raw, tc.goos)
		if !ok || got != tc.want {
			t.Fatalf("fileURLToLocalPathForOS(%q, %q) = (%q, %t), want (%q, true)", tc.raw, tc.goos, got, ok, tc.want)
		}
	}
}

func TestRound55MergeExportStripsMaterializedCredentialHeaders(t *testing.T) {
	a := newTestAppWithStore(t)
	mergeCfg := &model.Config{
		ID:    "cfg-merge-cred",
		Title: "Merged Export",
		Type:  model.ConfigTypeMerge,
		Channels: []model.Channel{
			{
				model.KeyName:       "VIP-1",
				model.KeyURL:        "https://cdn.example.com/live/1.m3u8",
				model.KeyHTTPHeader: "Authorization: Bearer super-secret\nCookie: sid=topsecret\nX-API-Key: api-secret-99\nAccept-Language: zh-CN",
			},
		},
	}
	content, exported, skipped, err := a.buildExportM3U(t.Context(), mergeCfg, mergeCfg.Channels, nil, nil)
	if err != nil || exported != 1 || skipped != 0 {
		t.Fatalf("buildExportM3U failed: exported=%d skipped=%d err=%v", exported, skipped, err)
	}
	if strings.Contains(content, "super-secret") || strings.Contains(content, "topsecret") ||
		strings.Contains(content, "api-secret-99") || strings.Contains(content, "X-API-Key") ||
		strings.Contains(content, "Authorization") || strings.Contains(content, "Cookie") {
		t.Fatalf("exported Merge M3U leaked credential headers:\n%s", content)
	}
	if !strings.Contains(content, "Accept-Language: zh-CN") {
		t.Fatalf("exported Merge M3U should preserve safe Accept-Language header:\n%s", content)
	}
}

func TestRound55FavoriteToggleInvalidatesOtherWindows(t *testing.T) {
	a := newTestAppWithStore(t)
	invalidations := 0
	a.setWindowHooks(windowHooks{
		invalidateAll: func() { invalidations++ },
	})
	ch := model.Channel{model.KeyName: "FavTest", model.KeyURL: "https://example.com/fav.m3u8"}
	if err := a.toggleFavoriteFromConfig(nil, ch); err != nil {
		t.Fatal(err)
	}
	if invalidations == 0 {
		t.Fatal("expected toggleFavoriteFromConfig to invalidate other windows")
	}
}

func TestRound55DLNADirectHTTPClientBypassesConfiguredProxy(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.useSystemHTTPProxy = true
	a.settings.useCustomProxy = true
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = "127.0.0.1:8888"

	c := a.dlnaDirectHTTPClient()
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("expected *http.Transport on DLNA direct client, got %T", c.Transport)
	}
	if tr.Proxy != nil {
		t.Fatal("expected DLNA direct HTTP client to set Transport.Proxy == nil so LAN discovery/SOAP never proxies")
	}
}

func TestRound55OpenEndedCatchupProgressIDStableAcrossReopen(t *testing.T) {
	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.settings.language = "简体中文"
	a.settings.recordPlaybackProgress = true
	t.Cleanup(a.closePlayerSession)

	ch := model.Channel{
		model.KeyName:          "News Live",
		model.KeyURL:           "http://tv.example/live/news.m3u8",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?start=${(b)timestamp}&end=${(e)timestamp}",
	}
	ch.EnsureKey()
	a.player.channel = ch

	now := time.Now()
	start := now.Add(-20 * time.Minute).Truncate(time.Second)
	openProg := epg.Programme{
		ChannelID: "news",
		Title:     "Evening News",
		Start:     start,
		// Stop is intentionally zero (open-ended live programme).
	}
	a.player.epgResult = &epg.LookupResult{Programs: []epg.Programme{openProg}}
	// Pin the drawer's selected day to openProg's local date so even a run
	// straddling local midnight keeps openProg visible after EPG refresh.
	a.player.epgSelectedDay = start.Local().Format("2006-01-02")
	a.player.drawerOpen = true
	a.player.drawerTab = 1 // EPG tab

	pt := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 960, 620)
	pt.Frame()
	if err := pt.Click("回看"); err != nil {
		t.Fatalf("first click 回看: %v", err)
	}
	pt.Frame()
	if a.player.lookback == nil {
		t.Fatal("expected lookback session to start")
	}
	firstID := a.player.lookback.ProgressID
	if firstID == "" || !a.player.lookback.FollowsLiveTimeline || !a.player.lookback.ProgramEnd.IsZero() {
		t.Fatalf("unexpected initial lookback state: %+v", a.player.lookback)
	}
	if err := a.store.SavePlaybackProgress(model.PlaybackProgress{
		ID:          firstID,
		Kind:        "catchup",
		PositionSec: 125,
		DurationSec: 1800,
	}); err != nil {
		t.Fatalf("save replay progress: %v", err)
	}

	// Simulate an EPG refresh adding the next programme so the drawer infers
	// a non-zero effective stop for the previously open-ended programme.
	inferredStop := start.Add(time.Hour)
	a.player.epgResult = &epg.LookupResult{
		Programs: []epg.Programme{
			openProg,
			{
				ChannelID: "news",
				Title:     "Late Show",
				Start:     inferredStop,
				Stop:      inferredStop.Add(time.Hour),
			},
		},
	}
	a.player.lookback = nil
	pt.Frame()
	if err := pt.Click("回看"); err != nil {
		t.Fatalf("second click 回看 after EPG refresh: %v", err)
	}
	pt.Frame()
	if a.player.lookback == nil {
		t.Fatal("expected second lookback session to start")
	}
	if !a.player.lookback.ProgramEnd.Equal(inferredStop) {
		t.Fatalf("expected refreshed drawer to pass inferred stop %v, got %v", inferredStop, a.player.lookback.ProgramEnd)
	}
	if a.player.lookback.ProgressID != firstID {
		t.Fatalf("open-ended replay progressID drifted after EPG refresh:\nfirst:  %s\nsecond: %s", firstID, a.player.lookback.ProgressID)
	}
	if a.player.resumeSec != 125 {
		t.Fatalf("expected saved 125s replay resume position after EPG refresh, got %v", a.player.resumeSec)
	}

	// Two distinct XMLTV entries sharing the same start and title but differing
	// in explicit stop time or description must not share a ProgressID.
	a.startCatchupPlayback(epg.Programme{
		ChannelID: "news",
		Title:     "Special",
		Desc:      "Part 1",
		Start:     start,
		Stop:      start.Add(30 * time.Minute),
	})
	idPart1 := a.player.lookback.ProgressID
	a.startCatchupPlayback(epg.Programme{
		ChannelID: "news",
		Title:     "Special",
		Desc:      "Part 2",
		Start:     start,
		Stop:      start.Add(60 * time.Minute),
	})
	idPart2 := a.player.lookback.ProgressID
	if idPart1 == idPart2 {
		t.Fatalf("distinct same-start/same-title entries collided on ProgressID: %s", idPart1)
	}
}
