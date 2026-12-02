package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/store"
)

// switchToChannel mimics the route-reset sequence a channel switch performs.
func lane5SwitchToChannel(a *app, ch model.Channel) {
	a.player.channel = ch.Clone()
	a.player.activeRoute = 0
	a.player.isDLNAReceived = false
	a.resetPlayerRouteControls()
	a.restorePersistedChannelAudioTrack()
}

func TestPersistedChannelAudioTrackRoundTripAndSwitch(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"

	ch1 := model.Channel{model.KeyName: "One", model.KeyURL: "https://example.test/one.m3u8", model.KeyEntryID: "entry-one"}
	ch2 := model.Channel{model.KeyName: "Two", model.KeyURL: "https://example.test/two.m3u8", model.KeyEntryID: "entry-two"}
	a.player.configID = "cfg-audio"
	a.player.channel = ch1.Clone()
	a.player.activeRoute = 0
	surf := newFakeNativePlayerSurface("lane5-native")
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{
		{ID: 11, Selected: true}, {ID: 22}, {ID: 33},
	}}

	a.selectPlayerAudioTrack(2)
	if a.player.audioTrackIdx != 2 || !a.player.audioTrackExplicit || a.player.audioTrackRestored {
		t.Fatalf("selection = (%d, explicit=%t restored=%t), want (2, true, false)",
			a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.audioTrackRestored)
	}
	stable := channelPreferenceEntryKey("cfg-audio", ch1)
	if got := a.channelAudioTrackMap[stable]; got != 2 {
		t.Fatalf("persisted map[%q] = %d, want 2 (map %+v)", stable, got, a.channelAudioTrackMap)
	}
	if idx, ok := a.persistedChannelAudioTrack(ch1.Key()); !ok || idx != 2 {
		t.Fatalf("persisted lookup = (%d, %t), want (2, true)", idx, ok)
	}

	// Switching away resets the route controls, then restores only that
	// channel's saved ordinal.
	lane5SwitchToChannel(a, ch2)
	if a.player.audioTrackIdx != 0 || a.player.audioTrackExplicit || a.player.audioTrackRestored {
		t.Fatalf("switch to ch2 kept (%d, explicit=%t restored=%t)",
			a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.audioTrackRestored)
	}
	lane5SwitchToChannel(a, ch1)
	// A restored preference is a saved choice, not an in-session explicit one:
	// it must not pin the channel to the FFmpeg relay.
	if a.player.audioTrackIdx != 2 || a.player.audioTrackExplicit || !a.player.audioTrackRestored {
		t.Fatalf("switch back to ch1 = (%d, explicit=%t restored=%t), want (2, false, true)",
			a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.audioTrackRestored)
	}

	// A fresh app reads the same SQLite preference map and restores it on open.
	a2 := newAppWithStore(st)
	a2.player.configID = "cfg-audio"
	a2.player.channel = ch1.Clone()
	if idx, ok := a2.persistedChannelAudioTrack(ch1.Key()); !ok || idx != 2 {
		t.Fatalf("fresh app lookup = (%d, %t), want (2, true)", idx, ok)
	}
	a2.resetPlayerRouteControls()
	a2.restorePersistedChannelAudioTrack()
	if a2.player.audioTrackIdx != 2 || a2.player.audioTrackExplicit || !a2.player.audioTrackRestored {
		t.Fatalf("fresh app restore = (%d, explicit=%t restored=%t), want (2, false, true)",
			a2.player.audioTrackIdx, a2.player.audioTrackExplicit, a2.player.audioTrackRestored)
	}

	// A channel saved under its legacy name key migrates to the stable entry key
	// when the channel is renamed.
	legacy := model.Channel{model.KeyName: "Legacy", model.KeyURL: "https://example.test/legacy.m3u8"}
	renamed := model.Channel{model.KeyName: "Legacy Renamed", model.KeyURL: "https://example.test/legacy.m3u8", model.KeyEntryID: "entry-legacy"}
	a2.channelAudioTrackMap = map[string]int{legacy.Key(): 4}
	if _, ok := a2.channelAudioTrackMap[channelPreferenceEntryKey("cfg-audio", renamed)]; ok {
		t.Fatal("test setup already has the stable key")
	}
	a2.preserveRenamedChannelAudioTrack("cfg-audio", legacy, renamed)
	stableNew := channelPreferenceEntryKey("cfg-audio", renamed)
	if got := a2.channelAudioTrackMap[stableNew]; got != 4 {
		t.Fatalf("rename migration map[%q] = %d, want 4 (%+v)", stableNew, got, a2.channelAudioTrackMap)
	}

	a3 := newAppWithStore(st)
	if got := a3.channelAudioTrackMap[stableNew]; got != 4 {
		t.Fatalf("rename migration was not persisted: map[%q] = %d, want 4", stableNew, got)
	}
}

// TestRestoredAudioTrackKeepsNativePlaybackAndSwitchesLive pins Codex #1: a
// saved per-channel track must not force a reopened channel onto the FFmpeg
// relay; both native engines apply the ordinal live once tracks publish.
func TestRestoredAudioTrackKeepsNativePlaybackAndSwitchesLive(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "简体中文"
	a.enableAutoProbes = true // isLiveUI() reports the player window is live.
	ch := model.Channel{model.KeyName: "Saved", model.KeyURL: "https://example.test/saved.m3u8", model.KeyEntryID: "entry-saved"}
	a.player.configID = "cfg-saved"
	a.player.channel = ch.Clone()
	a.player.activeRoute = 0
	a.channelAudioTrackMap = map[string]int{channelPreferenceEntryKey("cfg-saved", ch): 2}

	a.resetPlayerRouteControls()
	a.restorePersistedChannelAudioTrack()
	if a.player.audioTrackIdx != 2 || a.player.audioTrackExplicit || !a.player.audioTrackRestored {
		t.Fatalf("restore = (%d, explicit=%t restored=%t), want (2, false, true)",
			a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.audioTrackRestored)
	}
	restoredOpts := player.StreamOptions{AudioTrackIndex: a.player.audioTrackIdx, ExplicitAudioTrack: a.player.audioTrackExplicit}
	if !a.nativePlaybackEligible(false, false, "", "", playbackEngineDecision{}, restoredOpts) {
		t.Fatal("a restored audio-track preference pinned the channel to the relay")
	}

	// An explicit in-session selection still needs the relay's FFmpeg mapping.
	a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.audioTrackRestored = 2, true, false
	explicitOpts := player.StreamOptions{AudioTrackIndex: 2, ExplicitAudioTrack: true}
	if a.nativePlaybackEligible(false, false, "", "", playbackEngineDecision{}, explicitOpts) {
		t.Fatal("an explicit selection must keep the relay fallback")
	}

	// The native engine applies the saved ordinal as soon as the track list is
	// published, without a reload.
	surf := newFakeNativePlayerSurface(backendKindLibmpv)
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.audioTrackRestored = 2, false, true
	a.player.nativeSnap = player.BackendSnapshot{}
	snap := player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{
		{ID: 11, Selected: true}, {ID: 22}, {ID: 33},
	}}
	a.syncNativeAudioTrack(surf, player.BackendSnapshot{}, snap)
	if got := audioTracksTestSnapshot(surf).audioTrack; got != 33 {
		t.Fatalf("restored ordinal was not applied live: engine got track %d, want 33", got)
	}

	// A stream with fewer tracks falls back in memory without losing the saved
	// preference, so a later stream can still restore it.
	surf2 := newFakeNativePlayerSurface(backendKindLibmpv)
	a.player.nativeSurf = surf2
	a.player.audioTrackIdx, a.player.audioTrackRestored = 2, true
	a.syncNativeAudioTrack(surf2, player.BackendSnapshot{}, player.BackendSnapshot{
		State: "playing", AudioTracks: []player.BackendTrack{{ID: 41, Selected: true}, {ID: 53}},
	})
	if a.player.audioTrackIdx != 0 || !a.player.audioTrackRestored {
		t.Fatalf("out-of-range restore = (%d, restored=%t), want in-memory fallback 0 with preference kept",
			a.player.audioTrackIdx, a.player.audioTrackRestored)
	}
}

// TestAudioSelectionDuringCatchupKeepsLivePreference pins Codex #2: picking a
// track while playing catch-up must not replace the live channel's saved track.
func TestAudioSelectionDuringCatchupKeepsLivePreference(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "简体中文"
	ch := model.Channel{model.KeyName: "Catchup", model.KeyURL: "https://example.test/catchup.m3u8", model.KeyEntryID: "entry-catchup"}
	a.player.configID = "cfg-catchup"
	a.player.channel = ch.Clone()
	a.player.activeRoute = 0
	a.player.lookback = &player.LookBackSession{CatchupURL: "https://example.test/catchup-window.m3u8", ProgramTitle: "Earlier"}
	surf := newFakeNativePlayerSurface(backendKindLibmpv)
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{
		{ID: 11, Selected: true}, {ID: 22},
	}}

	a.selectPlayerAudioTrack(1)
	if idx, ok := a.persistedChannelAudioTrack(ch.Key()); ok {
		t.Fatalf("catch-up selection overwrote the live preference with %d", idx)
	}
	if a.player.audioTrackIdx != 1 || !a.player.audioTrackExplicit {
		t.Fatalf("in-session catch-up selection = (%d, explicit=%t), want (1, true)",
			a.player.audioTrackIdx, a.player.audioTrackExplicit)
	}

	// A catch-up session never restores the live preference...
	a.channelAudioTrackMap = map[string]int{channelPreferenceEntryKey("cfg-catchup", ch): 2}
	a.resetPlayerRouteControls()
	a.restorePersistedChannelAudioTrack()
	if a.player.audioTrackIdx != 0 || a.player.audioTrackRestored {
		t.Fatalf("catch-up restored the live preference: (%d, restored=%t)",
			a.player.audioTrackIdx, a.player.audioTrackRestored)
	}

	// ...but returning to primary live playback does.
	a.player.lookback = nil
	a.resetPlayerRouteControls()
	a.restorePersistedChannelAudioTrack()
	if a.player.audioTrackIdx != 2 || a.player.audioTrackExplicit || !a.player.audioTrackRestored {
		t.Fatalf("return to live = (%d, explicit=%t restored=%t), want (2, false, true)",
			a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.audioTrackRestored)
	}
}

// lane5StoredAudioTrack decodes the persisted per-channel map straight from
// SQLite, so the assertion observes the committed row rather than memory.
func lane5StoredAudioTrack(t *testing.T, st *store.Store, key string) (int, bool) {
	t.Helper()
	raw, ok, err := st.GetSetting(kvKeyChannelAudioTrks)
	if err != nil {
		t.Fatalf("read %s: %v", kvKeyChannelAudioTrks, err)
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return 0, false
	}
	var m map[string]int
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("decode %s: %v", kvKeyChannelAudioTrks, err)
	}
	idx, found := m[key]
	return idx, found
}

// TestBackupRestoreGapBlocksStaleAudioTrackWriteAndRefresh pins Codex #3: the
// window between the SQLite commit and the UI-thread reload must reject (a) an
// audio-track preference write built from the pre-restore in-memory map and
// (b) refresh admission that would capture the new epoch with old configs.
func TestBackupRestoreGapBlocksStaleAudioTrackWriteAndRefresh(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "English"
	a.settings.useSystemHTTPProxy = false
	a.settings.useCustomProxy = false

	cfg := &model.Config{
		ID: "lane5-gap", Title: "Gap", Type: model.ConfigTypeRemote,
		RemoteURL: "http://127.0.0.1:1/lane5-gap.m3u",
		Channels:  []model.Channel{{model.KeyName: "One", model.KeyURL: "https://example.test/one.m3u8", model.KeyEntryID: "entry-one"}},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	live, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.setConfigs([]*model.Config{live})
	a.markConfigChannelsLoaded(live.ID)
	ch := live.Channels[0]
	stable := channelPreferenceEntryKey(cfg.ID, ch)
	a.player.configID = cfg.ID
	a.player.channel = ch.Clone()
	a.player.activeRoute = 0
	a.setPersistedChannelAudioTrack(ch.Key(), 2)
	backup, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "lane5-gap-backup.json")
	if err := os.WriteFile(path, backup, 0o600); err != nil {
		t.Fatal(err)
	}

	// The live UI snapshot moves on after the export; the backup still carries
	// track 2, which the restore commits back over this newer value.
	a.setPersistedChannelAudioTrack(ch.Key(), 5)

	surf := newFakeNativePlayerSurface("lane5-gap-native")
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{
		{ID: 11, Selected: true}, {ID: 22}, {ID: 33},
	}}

	jobs := make(chan func(), 16)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	t.Cleanup(func() {
		a.storeRestorePending.Store(false)
		a.shutdown()
	})
	a.backupBusy = true
	a.importBackupFromPathAsync(st, path, store.BackupRestoreMerge, "English")

	// The apply callback is queued only after the restore commits, and the test
	// deliberately holds it: this is exactly the reported gap.
	var apply func()
	select {
	case apply = <-jobs:
	case <-time.After(5 * time.Second):
		t.Fatal("restore never queued its UI-thread apply callback")
	}
	if !a.storeRestorePending.Load() {
		t.Fatal("restore gap is not tracked after the SQLite commit")
	}
	if got, ok := lane5StoredAudioTrack(t, st, stable); !ok || got != 2 {
		t.Fatalf("committed restore preference = (%d, %t), want (2, true)", got, ok)
	}

	// (a) An audio-track selection made before the UI reload must not copy the
	// pre-restore map over the restored row.
	a.selectPlayerAudioTrack(1)
	if got, ok := lane5StoredAudioTrack(t, st, stable); !ok || got != 2 {
		t.Fatalf("gap selection overwrote the restored preference: (%d, %t), want (2, true)", got, ok)
	}

	// (b) Refresh admission must wait for the UI reload instead of capturing the
	// new epoch while a.configs still holds the pre-restore copies.
	beforeBusy, beforeGen := a.busyMessage, a.refreshBusyGen
	target := a.findConfigByID(cfg.ID)
	if target == nil {
		t.Fatal("config is missing from the UI snapshot")
	}
	a.refreshConfigAsync(target)
	a.refreshConfigIDsWithContextAsync(context.Background(), []string{cfg.ID}, false)
	if a.busyMessage != beforeBusy || a.refreshBusyGen != beforeGen {
		t.Fatalf("gap refresh started: busy=%q gen=%d, want %q gen=%d",
			a.busyMessage, a.refreshBusyGen, beforeBusy, beforeGen)
	}

	// The held callback publishes the restored snapshot and closes the gap.
	apply()
	if a.storeRestorePending.Load() {
		t.Fatal("UI reload left the restore gap open")
	}
	if a.backupBusy {
		t.Fatal("restore completion left the backup busy flag set")
	}
	if idx, ok := a.persistedChannelAudioTrack(ch.Key()); !ok || idx != 2 {
		t.Fatalf("in-memory preference after the reload = (%d, %t), want (2, true)", idx, ok)
	}
	if got, ok := lane5StoredAudioTrack(t, st, stable); !ok || got != 2 {
		t.Fatalf("store preference after the reload = (%d, %t), want (2, true)", got, ok)
	}

	// After the reload, a selection persists normally again.
	a.player.channel = ch.Clone()
	a.player.activeRoute = 0
	a.player.lookback = nil
	a.selectPlayerAudioTrack(1)
	if got, ok := lane5StoredAudioTrack(t, st, stable); !ok || got != 1 {
		t.Fatalf("post-reload selection = (%d, %t), want (1, true)", got, ok)
	}
}

// lane5CollectJobs waits until callbacks stop arriving and at least one was
// queued, returning them without running them yet.
func lane5CollectJobs(t *testing.T, jobs <-chan func(), quiet time.Duration) []func() {
	t.Helper()
	var out []func()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case fn := <-jobs:
			out = append(out, fn)
		case <-time.After(quiet):
			if len(out) > 0 {
				return out
			}
		case <-deadline:
			if len(out) > 0 {
				return out
			}
			t.Fatal("no queued refresh callback")
		}
	}
}

func lane5RunJobs(jobs ...func()) {
	for _, fn := range jobs {
		fn()
	}
}

func TestBackupRestoreCancelsStaleRefreshAndProtectsNewRefreshBusyState(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		firstBatch, secondBatch bool
	}{
		{"single then batch", false, true},
		{"batch then single", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openMemoryStore(t)
			var mu sync.Mutex
			requests := 0
			started := make(chan int, 8)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests++
				n := requests
				mu.Unlock()
				started <- n
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,Refreshed\nhttps://example.test/refreshed.m3u8\n")
			}))
			a := newAppWithStore(st)
			t.Cleanup(func() {
				unblock()
				a.shutdown()
				srv.Close()
			})
			a.settings.language = "English"
			a.settings.useSystemHTTPProxy = false
			a.settings.useCustomProxy = false

			cfg := &model.Config{
				ID: "lane5-remote", Title: "Remote Lane5", Type: model.ConfigTypeRemote,
				RemoteURL: srv.URL + "/list.m3u",
				Channels:  []model.Channel{{model.KeyName: "Seed", model.KeyURL: "https://example.test/seed.m3u8"}},
			}
			if err := st.SaveConfig(cfg); err != nil {
				t.Fatal(err)
			}
			rel, err := st.GetConfig(cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			a.setConfigs([]*model.Config{rel})
			a.markConfigChannelsLoaded(rel.ID)
			backup, err := st.ExportBackup()
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "lane5-backup.json")
			if err := os.WriteFile(path, backup, 0o600); err != nil {
				t.Fatal(err)
			}

			jobs := make(chan func(), 32)
			a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})

			startRefresh := func(batch bool) {
				if batch {
					a.refreshConfigIDsWithContextAsync(context.Background(), []string{cfg.ID}, false)
					return
				}
				a.refreshConfigAsync(a.findConfigByID(cfg.ID))
			}

			startRefresh(tc.firstBatch)
			if a.busyMessage == "" {
				t.Fatal("first refresh did not set a busy message")
			}
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("first refresh never reached the network")
			}

			if err := a.importBackupFromPath(path, store.BackupRestoreReplace); err != nil {
				t.Fatalf("import backup: %v", err)
			}
			if a.busyMessage != "" {
				t.Fatalf("restore left the pre-restore refresh busy message = %q", a.busyMessage)
			}

			// The pre-restore worker queues its completion after the canceled
			// request returns. Hold it until the new refresh owns the latch.
			held := lane5CollectJobs(t, jobs, 300*time.Millisecond)

			target := a.findConfigByID(cfg.ID)
			if target == nil {
				t.Fatal("restored config is missing")
			}
			a.markConfigChannelsLoaded(target.ID)
			startRefresh(tc.secondBatch)
			if a.busyMessage == "" {
				t.Fatal("second refresh did not set a busy message")
			}
			wantMsg, wantGen := a.busyMessage, a.refreshBusyGen
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("second refresh never reached the network")
			}

			lane5RunJobs(held...)
			select {
			case fn := <-jobs:
				fn()
			case <-time.After(100 * time.Millisecond):
			}
			if a.busyMessage != wantMsg || a.refreshBusyGen != wantGen {
				t.Fatalf("stale refresh clobbered the new busy state: busy=%q gen=%d, want %q gen=%d",
					a.busyMessage, a.refreshBusyGen, wantMsg, wantGen)
			}

			unblock()
			deadline := time.After(5 * time.Second)
			for a.busyMessage != "" {
				select {
				case fn := <-jobs:
					fn()
				case <-deadline:
					t.Fatalf("new refresh never cleared its busy message %q", a.busyMessage)
				}
			}
		})
	}
}

// lane5SubtitleView renders the bilingual bubble over vertical black/white
// stripes, so a transparent background keeps the contrast, a blur flattens it,
// and a solid color paints it out. The stripes belong to the bubble's parent so
// they paint under it in the same tree order.
func lane5SubtitleView(a *app, swap bool) *ui.Tester {
	a.settings.subTranslationMode = "双语"
	a.settings.subBilingualSwap = swap
	a.settings.subBgColor = "#000000"
	a.settings.subBgOpacity = 1
	a.settings.subOrigBgColor = "#000000"
	a.settings.subOrigBgOpacity = 1
	return ui.NewTester(func(c *ui.Context) {
		ui.Box(c).Fill().Background(ui.RGB(255, 255, 255)).Draw(func(p *ui.Painter, r ui.Rect) {
			for x := float32(0); x < r.W; x += 2 {
				p.Fill(ui.Rect{X: r.X + x, Y: r.Y, W: 1, H: r.H}, ui.RGB(0, 0, 0), 0)
			}
		}).Children(func() {
			a.renderSubtitleBubbleWithFullscreen(c, "ORIGINAL", "TRANSLATED", false)
		})
	}, 420, 160)
}

func lane5LineBackground(t *testing.T, view *ui.Tester, text string) (lo, hi, mean int) {
	t.Helper()
	rect, ok := view.Find(text)
	if !ok {
		t.Fatalf("subtitle line %q is not rendered", text)
	}
	img := view.Image()
	x0, x1 := int(rect.X)-9, int(rect.X)-2
	y := int(rect.Y + rect.H/2)
	if x0 < 0 || x1 <= x0 || y < 0 || y >= img.Bounds().Dy() {
		t.Fatalf("line %q rect %+v leaves no background sample", text, rect)
	}
	lo, hi = 255, 0
	sum := 0
	for x := x0; x < x1; x++ {
		v := int(img.RGBAAt(x, y).R)
		lo, hi = min(lo, v), max(hi, v)
		sum += v
	}
	return lo, hi, sum / (x1 - x0)
}

func TestBilingualSubtitleOriginalTrackRespectsBgMode(t *testing.T) {
	for _, swap := range []bool{false, true} {
		t.Run(fmt.Sprintf("swap=%t", swap), func(t *testing.T) {
			a := &app{settings: defaultUISettings()}
			a.settings.language = "简体中文"
			modes := []string{"transparent", "blur", "color"}
			for _, mode := range modes {
				t.Run(mode, func(t *testing.T) {
					a.settings.subBgMode = mode
					view := lane5SubtitleView(a, swap)
					for _, line := range []string{"TRANSLATED", "ORIGINAL"} {
						lo, hi, mean := lane5LineBackground(t, view, line)
						switch mode {
						case "transparent":
							if hi-lo < 128 {
								t.Errorf("%s line %q: transparent background has contrast %d (lo=%d hi=%d mean=%d)",
									mode, line, hi-lo, lo, hi, mean)
							}
						case "blur":
							if hi-lo > 16 {
								t.Errorf("%s line %q: blur background keeps stripes, contrast %d (lo=%d hi=%d mean=%d)",
									mode, line, hi-lo, lo, hi, mean)
							}
							if mean < 64 || mean > 192 {
								t.Errorf("%s line %q: blur background mean %d is not blurred gray", mode, line, mean)
							}
						case "color":
							if hi-lo > 16 || mean > 16 {
								t.Errorf("%s line %q: color background is not opaque black (contrast=%d mean=%d)",
									mode, line, hi-lo, mean)
							}
						}
					}
				})
			}
		})
	}
}

func TestChannelFormsRejectInvalidHeadersProxiesAndGroups(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	cfg := &model.Config{ID: "lane5-forms", Title: "Forms", Type: model.ConfigTypeBlank, Channels: []model.Channel{
		{model.KeyName: "Legacy", model.KeyURL: "https://example.test/legacy.m3u8", model.KeyGroupTitle: "News,Live", model.KeyEntryID: "legacy-entry"},
	}}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatal(err)
	}
	a.channelModalCfgID = cfg.ID
	a.chFormHeaders, a.chFormHTTPProxy, a.chFormSOCKS5Proxy = "", "", ""
	a.chFormURL = "https://example.test/new.m3u8"
	a.chFormName = "New"
	a.chFormGroup = ""

	countChannels := func() int {
		cur := a.findConfigByID(cfg.ID)
		if cur == nil {
			t.Fatal("config disappeared")
		}
		return len(cur.Channels)
	}
	before := countChannels()

	a.channelFormError = ""
	a.chFormHeaders = "BrokenHeaderWithoutColon"
	a.submitSingleChannel()
	if a.channelFormError == "" || countChannels() != before {
		t.Fatalf("single form accepted an invalid custom header (error %q, channels %d)", a.channelFormError, countChannels())
	}
	a.chFormHeaders = ""

	a.channelFormError = ""
	a.chFormHTTPProxy = "http://127.0.0.1:8080/path"
	a.submitSingleChannel()
	if a.channelFormError == "" || countChannels() != before {
		t.Fatalf("single form accepted an invalid HTTP proxy (error %q)", a.channelFormError)
	}
	a.chFormHTTPProxy = ""

	a.channelFormError = ""
	a.chFormSOCKS5Proxy = "socks5://127.0.0.1:8080/path"
	a.submitSingleChannel()
	if a.channelFormError == "" || countChannels() != before {
		t.Fatalf("single form accepted an invalid SOCKS5 proxy (error %q)", a.channelFormError)
	}
	a.chFormSOCKS5Proxy = ""

	for _, group := range []string{"News,Live", "News\nLive"} {
		a.channelFormError = ""
		a.chFormGroup = group
		a.submitSingleChannel()
		if a.channelFormError == "" || countChannels() != before {
			t.Fatalf("single form accepted group %q (error %q)", group, a.channelFormError)
		}
	}

	a.chFormGroup = ""
	a.channelFormError = ""
	a.submitSingleChannel()
	if a.channelFormError != "" || countChannels() != before+1 {
		t.Fatalf("valid single channel was rejected: error %q channels %d want %d", a.channelFormError, countChannels(), before+1)
	}

	// Fusion form validates its group the same way.
	a.chFusionVideoURL = "https://example.test/video.m3u8"
	a.chFusionAudioURL = "https://example.test/audio.m3u8"
	a.channelFormError = ""
	a.chFormGroup = "Fusion,Bad"
	fusionBefore := countChannels()
	a.submitFusionChannel()
	if a.channelFormError == "" || countChannels() != fusionBefore {
		t.Fatalf("fusion form accepted an invalid group (error %q)", a.channelFormError)
	}
	a.chFormGroup = ""
	a.channelFormError = ""
	a.submitFusionChannel()
	if a.channelFormError != "" || countChannels() != fusionBefore+1 {
		t.Fatalf("valid fusion channel was rejected: error %q", a.channelFormError)
	}

	// Edit form: extras are validated on every save, while a changed group must
	// pass the category rules.
	cur := a.findConfigByID(cfg.ID)
	a.openEditChannelModal(cfg.ID, cur.Channels[0], false)
	a.editChName = "Legacy Renamed"
	a.editChError = ""
	a.editChHeaders = "BrokenHeaderWithoutColon"
	a.saveEditedChannel()
	if a.editChError == "" {
		t.Fatal("edit form accepted an invalid custom header")
	}
	a.editChHeaders = ""
	a.editChError = ""
	a.editChHTTPProxy = "http://127.0.0.1:8080/path"
	a.saveEditedChannel()
	if a.editChError == "" {
		t.Fatal("edit form accepted an invalid HTTP proxy")
	}
	a.editChHTTPProxy = ""
	a.editChError = ""
	a.editChGroup = "Changed,Bad"
	a.saveEditedChannel()
	if a.editChError == "" {
		t.Fatal("edit form accepted a changed invalid group")
	}
	// The stored channel already has the legacy group "News,Live": renaming it
	// without touching the group must still succeed.
	a.editChGroup = "News,Live"
	a.editChError = ""
	a.saveEditedChannel()
	if a.editChModalOpen || a.editChError != "" {
		t.Fatalf("renaming a channel with an unchanged legacy group failed: %q", a.editChError)
	}
	reloaded, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Channels[0]; got.Name() != "Legacy Renamed" || got.Group() != "News,Live" {
		t.Fatalf("renamed channel = %q group %q, want Legacy Renamed / News,Live", got.Name(), got.Group())
	}

	// The favorite path validates extras too, and keeps an unchanged legacy group.
	fav := model.Channel{model.KeyName: "Fav", model.KeyURL: "https://example.test/fav.m3u8", model.KeyGroupTitle: "News,Live"}
	if _, err := st.ToggleFavorite(fav); err != nil {
		t.Fatal(err)
	}
	if err := a.reloadFavoritesFromStore(); err != nil {
		t.Fatal(err)
	}
	a.openEditChannelModal("", a.favorites[0].Channel, true)
	a.editChName = "Fav Renamed"
	a.editChError = ""
	a.editChHeaders = "BrokenHeaderWithoutColon"
	a.saveEditedChannel()
	if a.editChError == "" {
		t.Fatal("favorite edit accepted an invalid custom header")
	}
	a.editChHeaders = ""
	a.editChError = ""
	a.saveEditedChannel()
	if a.editChModalOpen || a.editChError != "" {
		t.Fatalf("favorite rename with legacy group failed: %q", a.editChError)
	}
	if a.favorites[0].Channel.Name() != "Fav Renamed" || a.favorites[0].Channel.Group() != "News,Live" {
		t.Fatalf("favorite rename = %+v", a.favorites[0].Channel)
	}
}

func TestPlayerErrorAndRecoveryLocalizedStrings(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "English"

	if got, want := formatPlayerErrorSummary("直播流已中断 (EOF)", a.trPlayer), "The live stream was interrupted (EOF)"; got != want {
		t.Fatalf("formatPlayerErrorSummary(EOF) = %q, want %q", got, want)
	}
	if got, want := formatPlayerErrorSummary("", a.trPlayer), i18n.T("English", "抱歉，该频道无法播放"); got != want {
		t.Fatalf("formatPlayerErrorSummary(empty) = %q, want %q", got, want)
	}

	notice := dbRecoveredNotice("English", "/tmp/binggantv-corrupt-20260101.db")
	if !strings.Contains(notice, "binggantv-corrupt-20260101.db") || !strings.Contains(notice, "database was rebuilt") || strings.Contains(notice, "并重建") {
		t.Fatalf("dbRecoveredNotice = %q", notice)
	}
	// The Japanese sentence must say the database — not the quarantined backup
	// file — was rebuilt.
	jaNotice := dbRecoveredNotice("ja", "/tmp/binggantv-corrupt-20260101.db")
	if !strings.Contains(jaNotice, "binggantv-corrupt-20260101.db") ||
		!strings.Contains(jaNotice, "データベースを再構築") || strings.Contains(jaNotice, "%!") {
		t.Fatalf("dbRecoveredNotice(ja) = %q", jaNotice)
	}
	if got := strings.Count(jaNotice, "binggantv-corrupt-20260101.db"); got != 1 {
		t.Fatalf("dbRecoveredNotice(ja) repeated the file name %d times: %q", got, jaNotice)
	}

	if got, want := scanSummaryText("English", 5, 2, 9), "Success: 5  Failed: 2  Total: 9"; got != want {
		t.Fatalf("scanSummaryText(English) = %q, want %q", got, want)
	}
	for _, lang := range []string{"ja", "de", "es", "pt", "ru", "ar", "th", "tr", "vi"} {
		line := scanSummaryText(lang, 5, 2, 9)
		if strings.Contains(line, "Success:") || strings.Contains(line, "%!") {
			t.Errorf("scanSummaryText(%s) kept English or a format error: %q", lang, line)
		}
		for _, n := range []string{"5", "2", "9"} {
			if !strings.Contains(line, n) {
				t.Errorf("scanSummaryText(%s) = %q is missing %s", lang, line, n)
			}
		}
	}

	// A native failure with an empty engine error composes the localized
	// default detail, not a raw Chinese sentence.
	a2, surf, req := round70TestApp(t, player.BackendSnapshot{State: "playing"})
	a2.settings.language = "English"
	a2.player.playing = true
	a2.player.failoverHandled = true // keep the freshly composed hint for inspection
	a2.applyNativeSnapshot(surf, req, player.BackendSnapshot{State: "failed"})
	want := i18n.T("English", "播放出错：") + i18n.T("English", "原生播放器已停止输出")
	if a2.player.statusHint != want {
		t.Fatalf("native empty-error statusHint = %q, want %q", a2.player.statusHint, want)
	}
	if a2.player.loadErr == "" {
		t.Fatal("native failure did not retain its load error")
	}
}
