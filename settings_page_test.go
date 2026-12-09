package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/preview"
	"binggantv/internal/store"
	"binggantv/internal/subtitle"
)

// queuedTestDispatcher records UI callbacks dispatched by background workers
// (embedded-subtitle extraction, ASR model scans) so the test goroutine — the
// one that owns the Tester — runs them, mimicking MyGo's single UI thread.
// Running them inline on the worker raced the Settings view build under -race.
type queuedTestDispatcher struct {
	mu  sync.Mutex
	fns []func()
}

var queuedTestDispatchers sync.Map // *app -> *queuedTestDispatcher

func installQueuedTestDispatcher(a *app) *queuedTestDispatcher {
	d := &queuedTestDispatcher{}
	a.dispatchMu.Lock()
	a.dispatchFn = func(fn func()) {
		d.mu.Lock()
		d.fns = append(d.fns, fn)
		d.mu.Unlock()
	}
	a.dispatchMu.Unlock()
	queuedTestDispatchers.Store(a, d)
	return d
}

func drainQueuedTestDispatcher(a *app) {
	v, ok := queuedTestDispatchers.Load(a)
	if !ok {
		return
	}
	d := v.(*queuedTestDispatcher)
	for {
		d.mu.Lock()
		batch := d.fns
		d.fns = nil
		d.mu.Unlock()
		if len(batch) == 0 {
			return
		}
		for _, fn := range batch {
			fn()
		}
	}
}

// newSettingsNativeSubtitleTestApp builds an app with a live native surface
// that discovered embedded subtitle tracks while ffprobe metrics stayed
// nil/empty — the state a native-only engine reaches before (or without) a
// probe. The Settings window opens on the 字幕 selection with subtitles off.
func newSettingsNativeSubtitleTestApp(t *testing.T, metrics *player.StreamMetrics, trackID int) (*app, *fakeNativePlayerSurface) {
	t.Helper()
	a := newApp()
	installQueuedTestDispatcher(a)
	a.settingsCategoryID = "video"
	a.settings.subtitleSelection = "关闭"
	a.settings.enableSubTranslation = false
	a.player.sessionActive = true
	a.player.subtitleMode = 0
	a.player.channel = model.Channel{model.KeyName: "Station", model.KeyURL: "https://example.test/live"}
	surface := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeActive, a.player.nativeSurf = true, surface
	a.player.nativeSnap = player.BackendSnapshot{
		State:          "playing",
		SubtitleTracks: []player.BackendTrack{{ID: trackID, Name: "English"}},
	}
	a.player.metrics = metrics
	a.player.subTrackIdx = 0
	t.Cleanup(a.stopPlayerSubtitles)
	return a, surface
}

func settingsPageClick(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	if err := tt.Click(label); err != nil {
		t.Fatalf("%v, visible text %v", err, tt.Texts())
	}
}

// TestSettingsSubtitleAutoReenablesNativeTrackWithoutProbeMetrics pins the P2
// bug: switching 字幕选择 from 关闭 back to 自动 must reselect the embedded
// track that only the native engine discovered. With a nil metrics the old
// guard skipped the restart and left the engine permanently on the off track.
func TestSettingsSubtitleAutoReenablesNativeTrackWithoutProbeMetrics(t *testing.T) {
	a, surface := newSettingsNativeSubtitleTestApp(t, nil, 7)
	tt := newUITester(t, a.settingsWindowView, 1000, 1100)
	settingsPageClick(t, tt, "关闭") // open the select; the value is already 关闭
	settingsPageClick(t, tt, "自动")

	if a.settings.subtitleSelection != "自动" {
		t.Fatalf("subtitle selection = %q, want 自动", a.settings.subtitleSelection)
	}
	if a.player.subtitleMode != 1 {
		t.Fatalf("subtitle mode = %d, want 1", a.player.subtitleMode)
	}
	if got := surface.subtitleTrack; got != 7 {
		t.Fatalf("SelectSubtitleTrack = %d, want the engine's own track id 7", got)
	}
}

func TestSettingsResetRestartsEmbeddedSubtitles(t *testing.T) {
	for _, tc := range []struct {
		name, selection string
		mode            int
		embedded        bool
	}{
		{"settings off", "关闭", 0, false},
		{"embedded", "自动", 1, true},
		{"player menu off", "自动", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, surface := newSettingsNativeSubtitleTestApp(t, nil, 7)
			a.settings.subtitleSelection = tc.selection
			a.player.subtitleMode = tc.mode
			a.player.subFromEmbedded = tc.embedded
			surface.subtitleTrack = -1
			cancelled := false
			a.player.subEmbedCancel = func() { cancelled = true }

			a.performResetSettings()

			if !cancelled || a.player.subtitleMode != 1 || surface.subtitleTrack != 7 {
				t.Fatalf("after reset: cancelled=%t, mode=%d, track=%d; want true, 1, 7",
					cancelled, a.player.subtitleMode, surface.subtitleTrack)
			}
		})
	}
}

// TestSettingsSubtitleAutoClampsNativeOnlyTrackIndex checks the menu index is
// clamped against the engine's own track list when ffprobe metrics are nil;
// clamping only against metrics left an out-of-range index in place.
func TestSettingsSubtitleAutoClampsNativeOnlyTrackIndex(t *testing.T) {
	a, surface := newSettingsNativeSubtitleTestApp(t, nil, 7)
	a.player.subTrackIdx = 5
	tt := newUITester(t, a.settingsWindowView, 1000, 1100)
	settingsPageClick(t, tt, "关闭")
	settingsPageClick(t, tt, "自动")

	if got := a.player.subTrackIdx; got != 0 {
		t.Fatalf("subtitle track index = %d, want the clamped 0", got)
	}
	if got := surface.subtitleTrack; got != 7 {
		t.Fatalf("SelectSubtitleTrack = %d, want the clamped first track 7", got)
	}
}

// TestSettingsSubtitleAutoUsesNativeTracksWhenProbeListEmpty covers the probe
// having run but finding nothing while the engine reported a track.
func TestSettingsSubtitleAutoUsesNativeTracksWhenProbeListEmpty(t *testing.T) {
	metrics := &player.StreamMetrics{SubtitleTracks: []player.TrackItem{}}
	a, surface := newSettingsNativeSubtitleTestApp(t, metrics, 7)
	tt := newUITester(t, a.settingsWindowView, 1000, 1100)
	settingsPageClick(t, tt, "关闭")
	settingsPageClick(t, tt, "自动")

	if a.player.subtitleMode != 1 {
		t.Fatalf("subtitle mode = %d, want 1", a.player.subtitleMode)
	}
	if got := surface.subtitleTrack; got != 7 {
		t.Fatalf("SelectSubtitleTrack = %d, want the engine's own track id 7", got)
	}
}

// pinEmbeddedSubtitleExtraction pins extractor availability and replaces the
// FFmpeg entry point so a test never launches a real process. run receives the
// resolved subtitle-stream ordinal; returning nil without emitting cues models
// a clean EOF, returning an error models an extractor failure.
func pinEmbeddedSubtitleExtraction(t *testing.T, available bool, run func(ctx context.Context, trackIdx int) error) {
	t.Helper()
	previousFFmpeg := findEmbeddedSubtitleFFmpeg
	previousStream := streamEmbeddedSubtitlesFn
	findEmbeddedSubtitleFFmpeg = func(string) string {
		if available {
			return "ffmpeg-test-stub"
		}
		return ""
	}
	streamEmbeddedSubtitlesFn = func(ctx context.Context, ffmpegPath, mediaURL, userAgent string, headers map[string]string, proxyURL string, disableSystemProxy bool, trackIdx int, onCue func(subtitle.Cue)) error {
		if run == nil {
			return errors.New("unexpected embedded subtitle extraction")
		}
		return run(ctx, trackIdx)
	}
	t.Cleanup(func() {
		findEmbeddedSubtitleFFmpeg = previousFFmpeg
		streamEmbeddedSubtitlesFn = previousStream
	})
}

// TestSettingsSubtitleTranslationTogglesNativeOnlyTrack pins the second half
// of the P2 bug: with metrics nil, toggling 启用字幕翻译 on must hand rendering
// to the Go overlay (off track) and toggling it off must give the engine its
// own track back. The old metrics-only guard left both states unchanged.
func TestSettingsSubtitleTranslationTogglesNativeOnlyTrack(t *testing.T) {
	a, surface := newSettingsNativeSubtitleTestApp(t, nil, 7)
	a.settingsCategoryID = "ai"
	a.player.subtitleMode = 1
	// The fixture installs a dispatcher, so the toggle reaches the extractor
	// instead of stopping at the no-dispatcher early return; its callbacks are
	// drained on this goroutine by drainQueuedTestDispatcher.
	// Block the extractor until the pipeline is stopped so the assertion below
	// cannot race a failed extraction restoring the native track.
	pinEmbeddedSubtitleExtraction(t, true, func(ctx context.Context, trackIdx int) error {
		<-ctx.Done()
		return ctx.Err()
	})
	extractCalls := make(chan int, 4)
	previousStream := streamEmbeddedSubtitlesFn
	streamEmbeddedSubtitlesFn = func(ctx context.Context, ffmpegPath, mediaURL, userAgent string, headers map[string]string, proxyURL string, disableSystemProxy bool, trackIdx int, onCue func(subtitle.Cue)) error {
		select {
		case extractCalls <- trackIdx:
		default:
		}
		return previousStream(ctx, ffmpegPath, mediaURL, userAgent, headers, proxyURL, disableSystemProxy, trackIdx, onCue)
	}
	t.Cleanup(func() { streamEmbeddedSubtitlesFn = previousStream })
	tt := newUITester(t, a.settingsWindowView, 960, 900)

	settingsPageClick(t, tt, "启用字幕翻译")
	if !a.settings.enableSubTranslation {
		t.Fatal("enableSubTranslation stayed off after clicking 启用字幕翻译")
	}
	if got := surface.subtitleTrack; got != subtitleTrackOffID {
		t.Fatalf("SelectSubtitleTrack with translation on = %d, want %d", got, subtitleTrackOffID)
	}
	select {
	case <-extractCalls:
	case <-time.After(3 * time.Second):
		t.Fatal("toggling 启用字幕翻译 on never invoked the embedded-subtitle extractor")
	}

	settingsPageClick(t, tt, "启用字幕翻译")
	if a.settings.enableSubTranslation {
		t.Fatal("enableSubTranslation stayed on after clicking 启用字幕翻译 again")
	}
	if got := surface.subtitleTrack; got != 7 {
		t.Fatalf("SelectSubtitleTrack with translation off = %d, want track 7", got)
	}
	select {
	case trackIdx := <-extractCalls:
		t.Fatalf("disabling translation invoked the extractor (ordinal %d); the engine's own track owns the captions again", trackIdx)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestSettingsEmbeddedSubtitleTrackCountPrefersNativeSnapshot locks the source
// of truth used by the Settings handlers to the one nativeSubtitleTrackID
// resolves against: the engine snapshot on a native surface, the probe metrics
// everywhere else.
func TestSettingsEmbeddedSubtitleTrackCountPrefersNativeSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name    string
		native  bool
		snapIDs []int
		metrics *player.StreamMetrics
		want    int
	}{
		{name: "no sources", want: 0},
		{name: "probe list only", metrics: &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{}, {}}}, want: 2},
		{name: "native snapshot only", native: true, snapIDs: []int{7}, want: 1},
		{name: "native snapshot beats empty probe list", native: true, snapIDs: []int{7}, metrics: &player.StreamMetrics{SubtitleTracks: []player.TrackItem{}}, want: 1},
		{name: "native snapshot beats shorter probe list", native: true, snapIDs: []int{7, 8}, metrics: &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{}}}, want: 2},
		{name: "probe list when snapshot has no tracks", native: true, metrics: &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{}, {}, {}}}, want: 3},
		// A detached snapshot with a different length than the probe list: if
		// the count ever read the stale engine list, this would report 3.
		{name: "detached snapshot is ignored", snapIDs: []int{7, 8, 9}, metrics: &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{}}}, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			if tc.native {
				a.player.nativeActive, a.player.nativeSurf = true, newFakeNativePlayerSurface(backendKindAppleplayer)
			}
			for _, id := range tc.snapIDs {
				a.player.nativeSnap.SubtitleTracks = append(a.player.nativeSnap.SubtitleTracks, player.BackendTrack{ID: id})
			}
			a.player.metrics = tc.metrics
			if got := a.embeddedSubtitleTrackCount(); got != tc.want {
				t.Fatalf("embeddedSubtitleTrackCount = %d, want %d", got, tc.want)
			}
		})
	}
}

// settingsNativeSubtitleHandoff is a three-track engine snapshot: the menu
// ordinal 2 is French, so a shorter or reordered ffprobe list cannot share it
// blindly.
func settingsNativeSubtitleHandoff() []player.BackendTrack {
	return []player.BackendTrack{
		{ID: 7, Language: "eng", Name: "English"},
		{ID: 8, Language: "spa", Name: "Spanish"},
		{ID: 9, Language: "fre", Name: "French"},
	}
}

// settingsNativeHandoffTestApp builds a live native session whose engine found
// three subtitle tracks while ffprobe reported metrics (possibly shorter).
func settingsNativeHandoffTestApp(t *testing.T, metrics *player.StreamMetrics) (*app, *fakeNativePlayerSurface) {
	t.Helper()
	a, surface := newSettingsNativeSubtitleTestApp(t, metrics, 7)
	a.player.nativeSnap.SubtitleTracks = settingsNativeSubtitleHandoff()
	a.player.subTrackIdx = 2
	a.settings.subtitleSelection = "自动"
	a.settings.enableSubTranslation = true
	a.player.subtitleMode = 1
	return a, surface
}

func settingsFakeSubtitleTrack(surface *fakeNativePlayerSurface) int {
	surface.mu.Lock()
	defer surface.mu.Unlock()
	return surface.subtitleTrack
}

func settingsWaitFakeSubtitleTrack(t *testing.T, a *app, surface *fakeNativePlayerSurface, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		drainQueuedTestDispatcher(a)
		if got := settingsFakeSubtitleTrack(surface); got == want {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("SelectSubtitleTrack = %d, want %d", got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestSettingsEmbeddedSubtitleExtractIndexMapsMismatchedTrackLists pins the
// extractor's ordinal resolution: the menu ordinal indexes the engine's list,
// but FFmpeg needs an ordinal into the probed subtitle streams. A shorter or
// reordered probe list must be matched or clamped instead of forwarding an
// out-of-range ordinal (3 native tracks vs 1 probed track) or the wrong track.
func TestSettingsEmbeddedSubtitleExtractIndexMapsMismatchedTrackLists(t *testing.T) {
	native := settingsNativeSubtitleHandoff()
	probeOnly := func(tracks ...player.TrackItem) *player.StreamMetrics {
		return &player.StreamMetrics{SubtitleTracks: tracks}
	}
	for _, tc := range []struct {
		name     string
		native   []player.BackendTrack
		detached bool
		metrics  *player.StreamMetrics
		idx      int
		want     int
	}{
		{name: "shorter probe list with a conflicting track is unmatched", native: native, metrics: probeOnly(player.TrackItem{Language: "eng"}), idx: 2, want: -1},
		{name: "shorter probe list without metadata falls back positionally", native: native, metrics: probeOnly(player.TrackItem{}), idx: 2, want: 0},
		{name: "conflicting track at the menu ordinal is unmatched", native: native, metrics: probeOnly(player.TrackItem{Language: "eng"}, player.TrackItem{Language: "eng"}, player.TrackItem{Language: "eng"}), idx: 2, want: -1},
		{name: "language match survives a reordered probe list", native: native, metrics: probeOnly(player.TrackItem{Language: "fre"}, player.TrackItem{Language: "eng"}, player.TrackItem{Language: "spa"}), idx: 2, want: 0},
		{name: "attached native list matches by language", native: native, metrics: probeOnly(player.TrackItem{Language: "eng"}, player.TrackItem{Language: "fre"}, player.TrackItem{Language: "spa"}), idx: 2, want: 1},
		{name: "detached native list does not remap", native: native, detached: true, metrics: probeOnly(player.TrackItem{Language: "eng"}, player.TrackItem{Language: "fre"}, player.TrackItem{Language: "spa"}), idx: 2, want: 2},
		{name: "same order keeps the menu ordinal", native: native, metrics: probeOnly(player.TrackItem{Language: "eng"}, player.TrackItem{Language: "spa"}, player.TrackItem{Language: "fre"}), idx: 2, want: 2},
		{name: "title match resolves the ordinal", native: native, metrics: probeOnly(player.TrackItem{Title: "French"}, player.TrackItem{Title: "English"}), idx: 2, want: 0},
		{name: "no probe list uses the engine order", native: native, idx: 1, want: 1},
		{name: "out-of-range native ordinal clamps", native: native, idx: 9, want: 0},
		{name: "probe list only keeps the ordinal", metrics: probeOnly(player.TrackItem{}, player.TrackItem{}), idx: 1, want: 1},
		{name: "probe list only clamps out-of-range", metrics: probeOnly(player.TrackItem{}, player.TrackItem{}), idx: 5, want: 0},
		{name: "negative ordinal clamps", idx: -1, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			if tc.native != nil {
				a.player.nativeSnap.SubtitleTracks = tc.native
			}
			if tc.native != nil && !tc.detached {
				a.player.nativeActive, a.player.nativeSurf = true, newFakeNativePlayerSurface(backendKindAppleplayer)
			}
			a.player.metrics = tc.metrics
			if got := a.embeddedSubtitleExtractIndex(tc.idx); got != tc.want {
				t.Fatalf("embeddedSubtitleExtractIndex(%d) = %d, want %d", tc.idx, got, tc.want)
			}
		})
	}
}

// TestSettingsSubtitleTranslationKeepsNativeTrackWhenExtractorUnavailable pins
// the P2 bug: enabling translation without an extractor must not select the
// engine's off track, because the Go overlay can never replace the captions it
// just removed.
func TestSettingsSubtitleTranslationKeepsNativeTrackWhenExtractorUnavailable(t *testing.T) {
	pinEmbeddedSubtitleExtraction(t, false, func(context.Context, int) error {
		return errors.New("extractor must not run without FFmpeg")
	})
	a, surface := settingsNativeHandoffTestApp(t, &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{Language: "eng"}}})
	a.settingsCategoryID = "ai"
	a.settings.enableSubTranslation = false
	tt := newUITester(t, a.settingsWindowView, 960, 900)

	settingsPageClick(t, tt, "启用字幕翻译")
	if !a.settings.enableSubTranslation {
		t.Fatal("enableSubTranslation stayed off after clicking 启用字幕翻译")
	}
	if got := settingsFakeSubtitleTrack(surface); got != 9 {
		t.Fatalf("SelectSubtitleTrack = %d, want the user's native track 9", got)
	}
	if got := a.player.subTrackIdx; got != 2 {
		t.Fatalf("subTrackIdx = %d, want the preserved native selection 2", got)
	}
	if a.player.subFromEmbedded {
		t.Fatal("an extraction was claimed without FFmpeg")
	}
	if !strings.Contains(a.player.subStatus, "FFmpeg") {
		t.Fatalf("subStatus = %q, want the missing-FFmpeg notice", a.player.subStatus)
	}
}

// TestSettingsSubtitleTranslationKeepsNativeTrackWithoutExtractionTarget
// covers the other unextractable case: FFmpeg exists but there is no media
// address to read, so the native track must stay selected as well.
func TestSettingsSubtitleTranslationKeepsNativeTrackWithoutExtractionTarget(t *testing.T) {
	pinEmbeddedSubtitleExtraction(t, true, func(context.Context, int) error {
		return errors.New("extractor must not run without a target")
	})
	a, surface := settingsNativeHandoffTestApp(t, nil)

	a.extractEmbeddedSubtitlesAsync("", "", nil, "", a.player.subTrackIdx, a.player.loadReqID, a.player.subGen)

	if got := settingsFakeSubtitleTrack(surface); got != 9 {
		t.Fatalf("SelectSubtitleTrack = %d, want the user's native track 9", got)
	}
	if a.player.subFromEmbedded {
		t.Fatal("an extraction was claimed without a media target")
	}
}

// TestSettingsSubtitleExtractionRestoresNativeTrackOnFailure pins the recovery
// half of the P2 bug: once extraction has taken the native track down, an
// error or a clean EOF without cues must hand captions back to the engine, and
// the ordinal passed to FFmpeg must come from the probe list, not the
// out-of-range menu index.
func TestSettingsSubtitleExtractionRestoresNativeTrackOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		run    func(context.Context, int) error
		status string
	}{
		{name: "extractor error", run: func(context.Context, int) error { return errors.New("boom") }, status: "boom"},
		{name: "clean EOF without cues", run: func(context.Context, int) error { return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trackIdxCh := make(chan int, 1)
			pinEmbeddedSubtitleExtraction(t, true, func(ctx context.Context, trackIdx int) error {
				trackIdxCh <- trackIdx
				return tc.run(ctx, trackIdx)
			})
			// The probe lists the selected French track at its own ordinal 0;
			// a probed English-only list is unmatched and must never extract.
			a, surface := settingsNativeHandoffTestApp(t, &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{Language: "fre"}}})

			a.extractEmbeddedSubtitlesAsync("https://example.test/live", "", nil, "", a.player.subTrackIdx, a.player.loadReqID, a.player.subGen)

			select {
			case got := <-trackIdxCh:
				if got != 0 {
					t.Fatalf("extractor ordinal = %d, want the probed French ordinal 0", got)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("extractor never ran")
			}
			settingsWaitFakeSubtitleTrack(t, a, surface, 9)
			if tc.status != "" && !strings.Contains(a.player.subStatus, tc.status) {
				t.Fatalf("subStatus = %q, want it to mention %q", a.player.subStatus, tc.status)
			}
		})
	}
}

// TestSettingsSubtitleTranslationDisableRestoresOutOfRangeNativeTrack pins the
// second P2 bug: a stale subTrackIdx (2 from a longer track list, or -1 from a
// canceled selection) must not block the translation-off restart from clamping
// it and giving the engine its first track back.
func TestSettingsSubtitleTranslationDisableRestoresOutOfRangeNativeTrack(t *testing.T) {
	for _, tc := range []struct {
		name string
		idx  int
	}{
		{name: "index beyond the native list", idx: 2},
		{name: "negative index", idx: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinEmbeddedSubtitleExtraction(t, true, func(ctx context.Context, trackIdx int) error {
				<-ctx.Done()
				return ctx.Err()
			})
			a, surface := newSettingsNativeSubtitleTestApp(t, nil, 7)
			a.settingsCategoryID = "ai"
			a.settings.enableSubTranslation = true
			a.player.subtitleMode = 1
			a.player.subTrackIdx = tc.idx
			tt := newUITester(t, a.settingsWindowView, 960, 900)

			settingsPageClick(t, tt, "启用字幕翻译")
			if a.settings.enableSubTranslation {
				t.Fatal("enableSubTranslation stayed on after clicking 启用字幕翻译")
			}
			if got := a.player.subTrackIdx; got != 0 {
				t.Fatalf("subTrackIdx = %d, want it normalized to the first track 0", got)
			}
			if got := settingsFakeSubtitleTrack(surface); got != 7 {
				t.Fatalf("SelectSubtitleTrack = %d, want the engine's own track 7", got)
			}
		})
	}
}

// TestSettingsRestoreIgnoresDetachedNativeSubtitleSnapshot pins the backup
// restore guard: a warm-but-detached surface keeps the previous channel's
// track list, which must not start an extraction for the restored session.
func TestSettingsRestoreIgnoresDetachedNativeSubtitleSnapshot(t *testing.T) {
	extracted := make(chan int, 1)
	var extractCalls atomic.Int64
	pinEmbeddedSubtitleExtraction(t, true, func(ctx context.Context, trackIdx int) error {
		select {
		case extracted <- trackIdx:
		default:
		}
		return ctx.Err()
	})
	previousStream := streamEmbeddedSubtitlesFn
	streamEmbeddedSubtitlesFn = func(ctx context.Context, ffmpegPath, mediaURL, userAgent string, headers map[string]string, proxyURL string, disableSystemProxy bool, trackIdx int, onCue func(subtitle.Cue)) error {
		extractCalls.Add(1)
		return previousStream(ctx, ffmpegPath, mediaURL, userAgent, headers, proxyURL, disableSystemProxy, trackIdx, onCue)
	}
	t.Cleanup(func() { streamEmbeddedSubtitlesFn = previousStream })
	a := newTestAppWithStore(t)
	// A synchronous dispatcher lets extractEmbeddedSubtitlesAsync reach the
	// extractor, so a restore that wrongly started one can no longer pass by
	// stopping at the missing-dispatcher guard.
	a.dispatchFn = func(fn func()) { fn() }
	a.settings.subtitleSelection = "自动"
	a.player.sessionActive = true
	a.player.channel = model.Channel{model.KeyName: "Station", model.KeyURL: "https://example.test/live"}
	a.player.subtitleMode = 1
	a.player.subTrackIdx = 0
	a.player.nativeActive, a.player.nativeSurf = false, nil
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", SubtitleTracks: settingsNativeSubtitleHandoff()}
	a.player.metrics = nil

	a.applyRestoredBackupState(store.BackupRestoreMerge, store.BackupRestoreSummary{})

	select {
	case trackIdx := <-extracted:
		t.Fatalf("restore started an extraction (ordinal %d) from a detached native snapshot", trackIdx)
	case <-time.After(100 * time.Millisecond):
	}
	if got := extractCalls.Load(); got != 0 {
		t.Fatalf("backup restore invoked the embedded-subtitle extractor %d time(s) from a detached native snapshot", got)
	}
}

func TestSettingsMergeRestoreClearsOmittedBooleans(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.showTrayIcon = true
	a.settings.allowVolumeBoost, a.settings.minimizeToTray = true, true
	source := openMemoryStore(t)
	if err := source.SetSetting(kvKeyUIState, `{"showTrayIcon":true}`); err != nil {
		t.Fatal(err)
	}
	raw, err := source.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	summary, err := a.restoreBackup(a.store, raw, store.BackupRestoreMerge)
	if err != nil {
		t.Fatal(err)
	}

	a.applyRestoredBackupState(store.BackupRestoreMerge, summary)

	if a.settings.allowVolumeBoost || a.settings.minimizeToTray {
		t.Fatalf("merge restore kept stale settings: allowVolumeBoost=%t, minimizeToTray=%t",
			a.settings.allowVolumeBoost, a.settings.minimizeToTray)
	}
}

// snapshotFeedbackSurface models the macOS backend's feedback: every
// SelectSubtitleTrack call emits a fresh snapshot to the app, exactly like
// Appleplayer.selectSubtitleTrack, which always calls emitSnapshot().
type snapshotFeedbackSurface struct {
	*fakeNativePlayerSurface
	onSelect    func(trackID int)
	selectCalls int
}

func (s *snapshotFeedbackSurface) SelectSubtitleTrack(trackID int) {
	s.fakeNativePlayerSurface.SelectSubtitleTrack(trackID)
	s.selectCalls++
	if s.onSelect != nil {
		s.onSelect(trackID)
	}
}

// snapshotFeedbackApp installs a snapshot-emitting surface whose emitted
// snapshot always reports the last selected track, the way the real engine
// does.
func snapshotFeedbackApp(t *testing.T, tracks []player.BackendTrack, selected int) (*app, *snapshotFeedbackSurface, uint64) {
	t.Helper()
	pinEmbeddedSubtitleExtraction(t, false, func(context.Context, int) error {
		return errors.New("extractor must not run without FFmpeg")
	})
	a, fake := newSettingsNativeSubtitleTestApp(t, nil, tracks[0].ID)
	a.settings.enableSubTranslation = true
	a.player.subtitleMode = 1
	// A real native load records the stream it opened; autoSelectNativeEmbeddedSubtitle
	// only starts extraction while this target is known.
	a.player.activeProbeURL = "https://example.test/live"
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", SubtitleTracks: append([]player.BackendTrack(nil), tracks...)}
	for i := range a.player.nativeSnap.SubtitleTracks {
		a.player.nativeSnap.SubtitleTracks[i].Selected = a.player.nativeSnap.SubtitleTracks[i].ID == selected
	}
	surf := &snapshotFeedbackSurface{fakeNativePlayerSurface: fake}
	a.player.nativeSurf = surf
	reqID := a.player.loadReqID
	surf.onSelect = func(trackID int) {
		if surf.selectCalls > 10 {
			// Stop a runaway recursion so the assertion reports the loop
			// instead of the test crashing with a stack overflow.
			return
		}
		snap := a.player.nativeSnap
		snap.State = "playing"
		tracks := append([]player.BackendTrack(nil), snap.SubtitleTracks...)
		for i := range tracks {
			tracks[i].Selected = tracks[i].ID == trackID
		}
		snap.SubtitleTracks = tracks
		a.applyNativeSnapshot(surf, reqID, snap)
	}
	return a, surf, reqID
}

// TestSettingsNativeProbeKeepsFFprobeSubtitleOrder pins the P2 bug: the native
// snapshot's own subtitle list replaced the FFprobe list before the extraction
// ordinal was resolved, so a reordered engine list sent FFmpeg to the wrong
// subtitle stream (French reported as engine ordinal 2 instead of FFmpeg
// ordinal 1).
func TestSettingsNativeProbeKeepsFFprobeSubtitleOrder(t *testing.T) {
	a := newApp()
	t.Cleanup(a.stopPlayerSubtitles)
	a.settings.enableSubTranslation = true
	a.player.subtitleMode = 1
	a.player.sessionActive = true
	a.player.channel = model.Channel{model.KeyName: "Station", model.KeyURL: "https://example.test/live"}
	surface := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeActive, a.player.nativeSurf = true, surface
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", SubtitleTracks: []player.BackendTrack{
		{ID: 7, Language: "eng", Name: "English"},
		{ID: 9, Language: "jpn", Name: "Japanese"},
		{ID: 8, Language: "fre", Name: "French"},
	}}
	a.player.loadReqID = 5
	a.player.subTrackIdx = 2 // native menu ordinal: French

	a.applyNativeProbeMetrics(5, &player.StreamMetrics{SubtitleTracks: []player.TrackItem{
		{Title: "English", Language: "eng"},
		{Title: "French", Language: "fre"},
		{Title: "Japanese", Language: "jpn"},
	}})

	// The merge folds the engine order into metrics (the bug's precondition).
	m := a.player.metrics
	if m == nil || len(m.SubtitleTracks) != 3 || m.SubtitleTracks[1].Title != "Japanese" {
		t.Fatalf("metrics subtitle tracks = %+v, want the engine order [English Japanese French]", m)
	}
	if got := a.embeddedSubtitleExtractIndex(2); got != 1 {
		t.Fatalf("embeddedSubtitleExtractIndex(2) = %d, want the FFprobe ordinal 1 (French)", got)
	}
}

// TestSettingsEmbeddedSubtitleExtractIndexResolvesDuplicateLabels pins the P2
// bug: two identically labelled tracks always resolved to the first match, so
// selecting the second "English" extracted the first one.
func TestSettingsEmbeddedSubtitleExtractIndexResolvesDuplicateLabels(t *testing.T) {
	englishPair := func() []player.BackendTrack {
		return []player.BackendTrack{
			{Name: "English", Language: "en"},
			{Name: "English", Language: "en"},
		}
	}
	for _, tc := range []struct {
		name   string
		native []player.BackendTrack
		probed []player.TrackItem
	}{
		{
			name: "matching backend ids",
			native: []player.BackendTrack{
				{ID: 2, Name: "English", Language: "en"},
				{ID: 3, Name: "English", Language: "en"},
			},
			probed: []player.TrackItem{
				{Index: 2, Title: "English", Language: "en"},
				{Index: 3, Title: "English", Language: "en"},
			},
		},
		{
			name: "reordered unrelated backend ids",
			native: []player.BackendTrack{
				{ID: 9, Name: "English", Language: "en"},
				{ID: 10, Name: "English", Language: "en"},
			},
			probed: []player.TrackItem{
				{Index: 2, Title: "English", Language: "en"},
				{Index: 3, Title: "English", Language: "en"},
			},
		},
		{
			name:   "identical labels without ids",
			native: englishPair(),
			probed: []player.TrackItem{
				{Title: "English", Language: "en"},
				{Title: "English", Language: "en"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			a.player.nativeActive, a.player.nativeSurf = true, newFakeNativePlayerSurface(backendKindAppleplayer)
			a.player.nativeSnap.SubtitleTracks = tc.native
			a.player.metrics = &player.StreamMetrics{SubtitleTracks: tc.probed}
			if got := a.embeddedSubtitleExtractIndex(1); got != 1 {
				t.Fatalf("embeddedSubtitleExtractIndex(1) = %d, want the second labelled track at ordinal 1", got)
			}
			if got := a.embeddedSubtitleExtractIndex(0); got != 0 {
				t.Fatalf("embeddedSubtitleExtractIndex(0) = %d, want the first labelled track at ordinal 0", got)
			}
		})
	}
}

// TestSettingsSubtitleMissingFFmpegDoesNotLoopOnNativeSnapshot pins the P2
// feedback loop: without FFmpeg the fallback re-selected the native track, and
// on macOS that selection emits a snapshot which re-entered extraction, which
// re-selected the track again, forever.
//
// The fallback must still issue SelectSubtitleTrack exactly once even when the
// engine already reports the track as Selected: mpv opens with sid=auto (so the
// snapshot says Selected) but sub-visibility=no, and only our call turns the
// captions on. The selection memo — not the engine flag — suppresses the
// snapshot that call emits.
func TestSettingsSubtitleMissingFFmpegDoesNotLoopOnNativeSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name     string
		selected bool
	}{
		{name: "engine reports the track selected but hidden (mpv sid=auto)", selected: true},
		{name: "engine has no track selected", selected: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, surf, reqID := snapshotFeedbackApp(t, []player.BackendTrack{{ID: 7, Name: "English", Language: "eng"}}, func() int {
				if tc.selected {
					return 7
				}
				return subtitleTrackOffID
			}())

			a.extractEmbeddedSubtitlesAsync("https://example.test/live", "", nil, "", 0, reqID, a.player.subGen)

			if got := surf.selectCalls; got != 1 {
				t.Fatalf("SelectSubtitleTrack calls = %d, want exactly 1: the fallback must enable the engine track once and the snapshot it emits must not loop", got)
			}
			if a.player.subFromEmbedded {
				t.Fatal("extraction was claimed without FFmpeg")
			}
			if !strings.Contains(a.player.subStatus, "FFmpeg") {
				t.Fatalf("subStatus = %q, want the missing-FFmpeg notice", a.player.subStatus)
			}
		})
	}
}

// TestSettingsSubtitleMissingFFmpegRetriesAfterTrackSwitch proves the
// missing-FFmpeg memo is scoped to one attempt: the guard must reset when the
// user selects a different track (which bumps subGen in stopPlayerSubtitles).
func TestSettingsSubtitleMissingFFmpegRetriesAfterTrackSwitch(t *testing.T) {
	a, surf, reqID := snapshotFeedbackApp(t, []player.BackendTrack{
		{ID: 7, Name: "English", Language: "eng"},
		{ID: 8, Name: "Spanish", Language: "spa"},
	}, subtitleTrackOffID)

	a.extractEmbeddedSubtitlesAsync("https://example.test/live", "", nil, "", 0, reqID, a.player.subGen)
	if got := surf.selectCalls; got != 1 {
		t.Fatalf("first attempt SelectSubtitleTrack calls = %d, want 1", got)
	}

	// The user picks the second track: stopPlayerSubtitles bumps subGen.
	a.player.subGen++
	a.player.subTrackIdx = 1
	a.extractEmbeddedSubtitlesAsync("https://example.test/live", "", nil, "", 1, reqID, a.player.subGen)
	if got := surf.selectCalls; got != 2 {
		t.Fatalf("SelectSubtitleTrack calls after switching tracks = %d, want 2 (the memo must reset)", got)
	}
}

// TestSettingsEmbeddedSubtitleLateProbeCorrectsRunningExtraction pins the P2
// bug: native telemetry can start the extraction before FFprobe finishes, and
// the extractor then reads the menu ordinal. When the finished FFprobe list
// resolves the selected track to a different container ordinal, keeping the
// running extraction translates the wrong stream forever; it must be cancelled
// and restarted on the FFprobe ordinal.
func TestSettingsEmbeddedSubtitleLateProbeCorrectsRunningExtraction(t *testing.T) {
	ordinals := make(chan int, 8)
	pinEmbeddedSubtitleExtraction(t, true, func(ctx context.Context, trackIdx int) error {
		select {
		case ordinals <- trackIdx:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	})
	nextOrdinal := func() int {
		t.Helper()
		select {
		case got := <-ordinals:
			return got
		case <-time.After(3 * time.Second):
			t.Fatal("embedded subtitle extractor never started")
			return -1
		}
	}
	a := newApp()
	t.Cleanup(a.stopPlayerSubtitles)
	a.settings.enableSubTranslation = true
	a.player.subtitleMode = 1
	a.player.sessionActive = true
	a.player.channel = model.Channel{model.KeyName: "Station", model.KeyURL: "https://example.test/live"}
	a.dispatchFn = func(fn func()) { fn() }
	surface := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeActive, a.player.nativeSurf = true, surface
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", SubtitleTracks: []player.BackendTrack{
		{ID: 7, Language: "eng", Name: "English"},
		{ID: 9, Language: "jpn", Name: "Japanese"},
		{ID: 8, Language: "fre", Name: "French"},
	}}
	a.player.subTrackIdx = 2 // engine menu ordinal: French

	// Native telemetry arrives first: the extractor starts on the menu ordinal,
	// the only ordering evidence available before FFprobe reports.
	a.extractEmbeddedSubtitlesAsync("https://example.test/live", "", nil, "", 2, a.player.loadReqID, a.player.subGen)
	if got := nextOrdinal(); got != 2 {
		t.Fatalf("initial extractor ordinal = %d, want the engine menu ordinal 2", got)
	}

	// FFprobe reports the container order: French is subtitle ordinal 1.
	a.applyNativeProbeMetrics(a.player.loadReqID, &player.StreamMetrics{SubtitleTracks: []player.TrackItem{
		{Title: "English", Language: "eng"},
		{Title: "French", Language: "fre"},
		{Title: "Japanese", Language: "jpn"},
	}})

	if got := nextOrdinal(); got != 1 {
		t.Fatalf("corrected extractor ordinal = %d, want the FFprobe ordinal 1 (French)", got)
	}
	if got := a.playerExtra().subExtractIdx; got != 1 {
		t.Fatalf("running extraction ordinal = %d, want the corrected 1", got)
	}
	if !a.player.subFromEmbedded {
		t.Fatal("the corrected extraction is not claimed; the native track would render on top of it")
	}
}

// TestSettingsEmbeddedSubtitleExtractIndexPrefersTrackIDOverDuplicateLabel
// pins the P2 bug: KSPlayer appends "(hearing impaired)" to a decorated track,
// while FFprobe keeps the container title. Two streams then share the label
// "English" on the probed side, and the title occurrence match paired the
// second engine track with the first probed one. The exact backend stream id
// (KSPlayer reports the FFmpeg index) must win over label order.
func TestSettingsEmbeddedSubtitleExtractIndexPrefersTrackIDOverDuplicateLabel(t *testing.T) {
	a := newApp()
	a.player.nativeActive, a.player.nativeSurf = true, newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.SubtitleTracks = []player.BackendTrack{
		{ID: 3, Name: "English (hearing impaired)", Language: "eng"},
		{ID: 4, Name: "English", Language: "eng"},
	}
	a.player.metrics = &player.StreamMetrics{SubtitleTracks: []player.TrackItem{
		{Index: 3, Title: "English", Language: "eng"},
		{Index: 4, Title: "English", Language: "eng"},
	}}
	if got := a.embeddedSubtitleExtractIndex(1); got != 1 {
		t.Fatalf("embeddedSubtitleExtractIndex(1) = %d, want stream id 4 at ordinal 1 (not the first duplicate label)", got)
	}
	if got := a.embeddedSubtitleExtractIndex(0); got != 0 {
		t.Fatalf("embeddedSubtitleExtractIndex(0) = %d, want stream id 3 at ordinal 0", got)
	}
}

// TestSettingsSubtitleMissingFFmpegReselectsAfterEngineHandover pins the P2
// bug: the missing-FFmpeg memo only keyed on (load, subGen, menu index), so a
// KSPlayer → AVPlayer handover inside the same load returned early and left
// the replacement engine on its default (hidden) track. The memo must include
// the target backend id and engine instance.
func TestSettingsSubtitleMissingFFmpegReselectsAfterEngineHandover(t *testing.T) {
	a, surf, reqID := snapshotFeedbackApp(t, []player.BackendTrack{
		{ID: 9, Name: "English", Language: "eng"},
	}, subtitleTrackOffID)

	a.extractEmbeddedSubtitlesAsync("https://example.test/live", "", nil, "", 0, reqID, a.player.subGen)
	if surf.selectCalls != 1 || settingsFakeSubtitleTrack(surf.fakeNativePlayerSurface) != 9 {
		t.Fatalf("first engine: SelectSubtitleTrack calls = %d, track = %d; want 1 and 9", surf.selectCalls, settingsFakeSubtitleTrack(surf.fakeNativePlayerSurface))
	}

	// Handover within the same load and subtitle generation: AVPlayer reports
	// its own track id at the same menu index.
	a.player.nativeSnap = player.BackendSnapshot{
		State:          "playing",
		ActiveEngine:   "avplayer",
		SubtitleTracks: []player.BackendTrack{{ID: 21, Name: "English", Language: "eng"}},
	}
	a.extractEmbeddedSubtitlesAsync("https://example.test/live", "", nil, "", 0, reqID, a.player.subGen)
	if surf.selectCalls != 2 {
		t.Fatalf("SelectSubtitleTrack calls after the handover = %d, want 2: the replacement engine never got its track", surf.selectCalls)
	}
	if got := settingsFakeSubtitleTrack(surf.fakeNativePlayerSurface); got != 21 {
		t.Fatalf("SelectSubtitleTrack after the handover = %d, want the replacement engine's track 21", got)
	}

	// The snapshot the replacement selection emits must not re-enter the
	// fallback and loop.
	a.applyNativeSnapshot(surf, reqID, a.player.nativeSnap)
	if surf.selectCalls != 2 {
		t.Fatalf("SelectSubtitleTrack calls after an unchanged snapshot = %d, want the memo to suppress the loop", surf.selectCalls)
	}
}

// TestSettingsEmbeddedSubtitleZeroCueEOFDefersNativeRestore pins the P2 bug:
// FFprobe can start and end the extraction with zero cues before the native
// backend delivers its first track list. The restore then returned early while
// the subFromEmbedded claim stayed set, so the later snapshot could neither
// restart extraction nor give the engine its captions back. The claim must be
// released, the failure memoized (no extraction loop), and the native track
// restored once its backend id is known.
func TestSettingsEmbeddedSubtitleZeroCueEOFDefersNativeRestore(t *testing.T) {
	var extractCalls atomic.Int64
	pinEmbeddedSubtitleExtraction(t, true, func(context.Context, int) error {
		extractCalls.Add(1)
		return nil // clean EOF without cues, e.g. a bitmap-only track
	})
	a, surface := newSettingsNativeSubtitleTestApp(t, nil, 9)
	a.player.nativeSnap.SubtitleTracks = nil // the engine has not reported tracks yet
	a.settings.enableSubTranslation = true
	a.player.subtitleMode = 1
	a.player.activeProbeURL = "https://example.test/live"
	var mu sync.Mutex
	var queue []func()
	a.dispatchFn = func(fn func()) {
		mu.Lock()
		queue = append(queue, fn)
		mu.Unlock()
	}
	drain := func() {
		for {
			mu.Lock()
			if len(queue) == 0 {
				mu.Unlock()
				return
			}
			fn := queue[0]
			queue = queue[1:]
			mu.Unlock()
			fn()
		}
	}
	waitQueued := func() {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			mu.Lock()
			n := len(queue)
			mu.Unlock()
			if n > 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the zero-cue extraction never reported its EOF")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	a.extractEmbeddedSubtitlesAsync("https://example.test/live", "", nil, "", 0, a.player.loadReqID, a.player.subGen)
	waitQueued()
	drain()

	if a.player.subFromEmbedded {
		t.Fatal("zero-cue EOF left the extraction claim set; the later snapshot could never restore native captions")
	}
	if got := settingsFakeSubtitleTrack(surface); got != subtitleTrackOffID {
		t.Fatalf("native track = %d before the engine reported its track list, want off (%d)", got, subtitleTrackOffID)
	}

	reqID := a.player.loadReqID
	snap := player.BackendSnapshot{State: "playing", SubtitleTracks: []player.BackendTrack{{ID: 9, Name: "English"}}}
	a.applyNativeSnapshot(surface, reqID, snap)
	if got := settingsFakeSubtitleTrack(surface); got != 9 {
		t.Fatalf("native track = %d after the track list arrived, want the deferred restore of 9", got)
	}
	// A repeat snapshot (the kind SelectSubtitleTrack itself emits) must neither
	// restore again nor restart the failed extraction.
	a.applyNativeSnapshot(surface, reqID, snap)
	if got := settingsFakeSubtitleTrack(surface); got != 9 {
		t.Fatalf("native track = %d after a repeat snapshot, want 9", got)
	}
	if got := extractCalls.Load(); got != 1 {
		t.Fatalf("extractor runs = %d, want 1: the failed extraction must not restart in a loop", got)
	}
}

// TestSettingsEmbeddedSubtitleEOFRaceKeepsSingleRenderer reproduces the P2
// race: a cue batch is published to the UI thread while EOF's empty-cues
// fallback is queued behind it, but the UI thread runs the restore first. The
// restore must not hand captions back to the engine once any cue was extracted,
// or the native track and the overlay both draw.
func TestSettingsEmbeddedSubtitleEOFRaceKeepsSingleRenderer(t *testing.T) {
	// The probe pairs the selected French track with its own ordinal 0, so the
	// extraction starts and the race below is exercised.
	a, surface := settingsNativeHandoffTestApp(t, &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{Language: "fre"}}})

	// Defer UI callbacks; draining LIFO runs the EOF restore before the cue
	// batch that was published earlier, exactly the reported interleaving.
	var mu sync.Mutex
	var queue []func()
	a.dispatchFn = func(fn func()) {
		mu.Lock()
		queue = append(queue, fn)
		mu.Unlock()
	}
	previousFFmpeg := findEmbeddedSubtitleFFmpeg
	previousStream := streamEmbeddedSubtitlesFn
	findEmbeddedSubtitleFFmpeg = func(string) string { return "ffmpeg-test-stub" }
	streamEmbeddedSubtitlesFn = func(ctx context.Context, ffmpegPath, mediaURL, userAgent string, headers map[string]string, proxyURL string, disableSystemProxy bool, trackIdx int, onCue func(subtitle.Cue)) error {
		// One full batch publishes immediately from the extraction goroutine,
		// so its UI delivery is queued before EOF's fallback.
		for i := 0; i < embeddedCueBatchSize; i++ {
			onCue(subtitle.Cue{Start: time.Duration(i) * time.Second, End: time.Duration(i)*time.Second + time.Second, Text: "line"})
		}
		return nil
	}
	t.Cleanup(func() {
		findEmbeddedSubtitleFFmpeg = previousFFmpeg
		streamEmbeddedSubtitlesFn = previousStream
	})

	a.extractEmbeddedSubtitlesAsync("https://example.test/live", "", nil, "", a.player.subTrackIdx, a.player.loadReqID, a.player.subGen)

	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(queue)
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d UI callback(s) queued, want the cue batch and the EOF fallback", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	for {
		mu.Lock()
		if len(queue) == 0 {
			mu.Unlock()
			break
		}
		fn := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		mu.Unlock()
		fn()
	}

	if got := settingsFakeSubtitleTrack(surface); got != subtitleTrackOffID {
		t.Fatalf("native subtitle track = %d after EOF with extracted cues, want off (%d): both renderers drew captions", got, subtitleTrackOffID)
	}
	if len(a.player.subCues) == 0 {
		t.Fatal("overlay never activated even though a cue batch was extracted")
	}
}

// TestSettingsEmbeddedCueBatchHidesRestoredNativeTrack pins the UI-thread
// defense: a batch that still lands after a zero-cue restore turned the
// engine's own track back on must hide that track before drawing cues.
func TestSettingsEmbeddedCueBatchHidesRestoredNativeTrack(t *testing.T) {
	a, surface := settingsNativeHandoffTestApp(t, &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{Language: "eng"}}})
	a.player.nativeSnap.SubtitleTracks[2].Selected = true

	a.applyEmbeddedCueBatch(a.player.loadReqID, a.player.subGen, []subtitle.Cue{{Start: 0, End: time.Second, Text: "hello"}})

	if got := settingsFakeSubtitleTrack(surface); got != subtitleTrackOffID {
		t.Fatalf("SelectSubtitleTrack = %d after a late cue batch, want off (%d)", got, subtitleTrackOffID)
	}
	if len(a.player.subCues) != 1 {
		t.Fatalf("subCues = %d, want the published batch", len(a.player.subCues))
	}
}

// settingsOrderedNativeSubtitleTracks is the engine's own order of a load whose
// container order is [English, French, Japanese]: menu ordinal 2 is French.
func settingsOrderedNativeSubtitleTracks() []player.BackendTrack {
	return []player.BackendTrack{
		{ID: 7, Language: "eng", Name: "English"},
		{ID: 9, Language: "jpn", Name: "Japanese"},
		{ID: 8, Language: "fre", Name: "French"},
	}
}

// settingsOrderedProbedSubtitleTracks is the FFprobe container order of the
// same load: French is subtitle ordinal 1, Japanese is ordinal 2.
func settingsOrderedProbedSubtitleTracks() []player.TrackItem {
	return []player.TrackItem{
		{Title: "English", Language: "eng"},
		{Title: "French", Language: "fre"},
		{Title: "Japanese", Language: "jpn"},
	}
}

// TestSettingsEmbeddedSubtitleLateNativeSnapshotCorrectsExtraction pins the P2
// bug: FFprobe can finish before the engine reports its first subtitle list, so
// the extraction started on the menu ordinal and no FFprobe data existed yet to
// remap it. When the engine's own list arrived later, the extraction was already
// claimed and the native-snapshot path skipped the remap, leaving the extractor
// reading the wrong container stream forever. The snapshot must resolve the
// selected track again and restart the extraction on the FFprobe ordinal.
func TestSettingsEmbeddedSubtitleLateNativeSnapshotCorrectsExtraction(t *testing.T) {
	ordinals := make(chan int, 8)
	pinEmbeddedSubtitleExtraction(t, true, func(ctx context.Context, trackIdx int) error {
		select {
		case ordinals <- trackIdx:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	})
	nextOrdinal := func() int {
		t.Helper()
		select {
		case got := <-ordinals:
			return got
		case <-time.After(3 * time.Second):
			t.Fatal("embedded subtitle extractor never started")
			return -1
		}
	}
	a := newApp()
	t.Cleanup(a.stopPlayerSubtitles)
	a.settings.enableSubTranslation = true
	a.player.subtitleMode = 1
	a.player.sessionActive = true
	a.player.channel = model.Channel{model.KeyName: "Station", model.KeyURL: "https://example.test/live"}
	a.player.activeProbeURL = "https://example.test/live"
	a.dispatchFn = func(fn func()) { fn() }
	surface := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeActive, a.player.nativeSurf = true, surface
	a.player.nativeSnap = player.BackendSnapshot{State: "playing"} // the engine has not reported tracks yet
	a.player.subTrackIdx = 2

	// FFprobe arrives first: with no engine list to match against, the extractor
	// starts on the provisional menu ordinal 2.
	a.applyNativeProbeMetrics(a.player.loadReqID, &player.StreamMetrics{SubtitleTracks: settingsOrderedProbedSubtitleTracks()})
	if got := nextOrdinal(); got != 2 {
		t.Fatalf("initial extractor ordinal = %d, want the provisional menu ordinal 2", got)
	}

	// The engine finally reports its own order: menu ordinal 2 is French, which
	// FFprobe stores at ordinal 1.
	a.applyNativeSnapshot(surface, a.player.loadReqID, player.BackendSnapshot{
		State:          "playing",
		SubtitleTracks: settingsOrderedNativeSubtitleTracks(),
	})

	if got := nextOrdinal(); got != 1 {
		t.Fatalf("corrected extractor ordinal = %d, want the FFprobe ordinal 1 (French)", got)
	}
	if got := a.playerExtra().subExtractIdx; got != 1 {
		t.Fatalf("running extraction ordinal = %d, want the corrected 1", got)
	}
	if !a.player.subFromEmbedded {
		t.Fatal("the corrected extraction is not claimed; the engine's track would render on top of it")
	}
}

// subtitleExtractionQueue defers dispatcher callbacks so a test can wait for
// the extraction goroutine to hand one over and then run it on the test
// goroutine, which keeps every state assertion free of goroutine races.
type subtitleExtractionQueue struct {
	mu    sync.Mutex
	queue []func()
}

func installSubtitleExtractionQueue(a *app) *subtitleExtractionQueue {
	q := &subtitleExtractionQueue{}
	a.dispatchFn = q.dispatch
	return q
}

func (q *subtitleExtractionQueue) dispatch(fn func()) {
	q.mu.Lock()
	q.queue = append(q.queue, fn)
	q.mu.Unlock()
}

func (q *subtitleExtractionQueue) wait(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		q.mu.Lock()
		n := len(q.queue)
		q.mu.Unlock()
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the extraction never reported back to the UI thread")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (q *subtitleExtractionQueue) drain() {
	for {
		q.mu.Lock()
		if len(q.queue) == 0 {
			q.mu.Unlock()
			return
		}
		fn := q.queue[0]
		q.queue = q.queue[1:]
		q.mu.Unlock()
		fn()
	}
}

// pinFirstZeroCueExtraction pins the extractor so its first run ends with a
// clean EOF and no cues (a provisional run that read a track without text) and
// every later run blocks until the pipeline is stopped. It returns the ordered
// channel of FFmpeg subtitle ordinals the runs received.
func pinFirstZeroCueExtraction(t *testing.T) chan int {
	t.Helper()
	var calls atomic.Int64
	ordinals := make(chan int, 8)
	previousFFmpeg := findEmbeddedSubtitleFFmpeg
	previousStream := streamEmbeddedSubtitlesFn
	findEmbeddedSubtitleFFmpeg = func(string) string { return "ffmpeg-test-stub" }
	streamEmbeddedSubtitlesFn = func(ctx context.Context, ffmpegPath, mediaURL, userAgent string, headers map[string]string, proxyURL string, disableSystemProxy bool, trackIdx int, onCue func(subtitle.Cue)) error {
		select {
		case ordinals <- trackIdx:
		default:
		}
		if calls.Add(1) == 1 {
			return nil
		}
		<-ctx.Done()
		return ctx.Err()
	}
	t.Cleanup(func() {
		findEmbeddedSubtitleFFmpeg = previousFFmpeg
		streamEmbeddedSubtitlesFn = previousStream
	})
	return ordinals
}

func nextSubtitleExtractionOrdinal(t *testing.T, ordinals <-chan int) int {
	t.Helper()
	select {
	case got := <-ordinals:
		return got
	case <-time.After(3 * time.Second):
		t.Fatal("embedded subtitle extractor never started")
		return -1
	}
}

// TestSettingsEmbeddedSubtitleZeroCueFailureRetriesOnCorrectedOrdinal pins the
// P2 bug: a provisional extraction (started before FFprobe and the engine
// agreed on the container order) fails with zero cues on the menu ordinal, and
// that failure memo suppressed every later attempt — including the corrected
// ordinal a late track list resolves — so translation never started. The memo
// must be keyed on the FFprobe ordinal FFmpeg actually read, and the corrected
// ordinal must restart the extraction.
func TestSettingsEmbeddedSubtitleZeroCueFailureRetriesOnCorrectedOrdinal(t *testing.T) {
	newProvisionalApp := func(t *testing.T) (*app, *fakeNativePlayerSurface) {
		t.Helper()
		a := newApp()
		t.Cleanup(a.stopPlayerSubtitles)
		a.settings.enableSubTranslation = true
		a.player.subtitleMode = 1
		a.player.sessionActive = true
		a.player.channel = model.Channel{model.KeyName: "Station", model.KeyURL: "https://example.test/live"}
		a.player.activeProbeURL = "https://example.test/live"
		a.player.subTrackIdx = 2
		surface := newFakeNativePlayerSurface(backendKindAppleplayer)
		a.player.nativeActive, a.player.nativeSurf = true, surface
		return a, surface
	}
	assertFailedOn := func(t *testing.T, a *app, wantIdx int) {
		t.Helper()
		ex := a.playerExtra()
		if !ex.subEmbedFailureHit {
			t.Fatal("the zero-cue EOF was not memoized; a retry could loop")
		}
		if got := ex.subEmbedFailureKey.extractIdx; got != wantIdx {
			t.Fatalf("failed extraction ordinal = %d, want the provisional %d", got, wantIdx)
		}
		if a.player.subFromEmbedded {
			t.Fatal("the failed extraction still claims the overlay")
		}
	}

	t.Run("late native track list resolves the failed ordinal", func(t *testing.T) {
		ordinals := pinFirstZeroCueExtraction(t)
		a, surface := newProvisionalApp(t)
		a.player.nativeSnap = player.BackendSnapshot{State: "playing", SubtitleTracks: settingsOrderedNativeSubtitleTracks()}
		queue := installSubtitleExtractionQueue(a)

		// Only the engine list exists yet; the extractor starts on its menu
		// ordinal 2 and ends with a clean EOF.
		a.extractEmbeddedSubtitlesAsync("https://example.test/live", "", nil, "", 2, a.player.loadReqID, a.player.subGen)
		if got := nextSubtitleExtractionOrdinal(t, ordinals); got != 2 {
			t.Fatalf("provisional extractor ordinal = %d, want the menu ordinal 2", got)
		}
		queue.wait(t)
		queue.drain()
		assertFailedOn(t, a, 2)
		if got := settingsFakeSubtitleTrack(surface); got != 8 {
			t.Fatalf("native track = %d after the zero-cue restore, want the engine's French track 8", got)
		}

		// FFprobe finally reports the container order: French is ordinal 1. The
		// stale memo must not suppress the corrected extraction.
		a.applyNativeProbeMetrics(a.player.loadReqID, &player.StreamMetrics{SubtitleTracks: settingsOrderedProbedSubtitleTracks()})
		if got := nextSubtitleExtractionOrdinal(t, ordinals); got != 1 {
			t.Fatalf("corrected extractor ordinal = %d, want the FFprobe ordinal 1 (French)", got)
		}
		if got := a.playerExtra().subExtractIdx; got != 1 {
			t.Fatalf("running extraction ordinal = %d, want the corrected 1", got)
		}
		if !a.player.subFromEmbedded {
			t.Fatal("the corrected extraction is not claimed; translation never restarted")
		}
	})

	t.Run("late FFprobe list resolves the failed ordinal", func(t *testing.T) {
		ordinals := pinFirstZeroCueExtraction(t)
		a, surface := newProvisionalApp(t)
		a.player.nativeSnap = player.BackendSnapshot{State: "playing"} // the engine has not reported tracks yet
		queue := installSubtitleExtractionQueue(a)

		// FFprobe arrives first with no engine list to map against; the
		// provisional extraction reads the menu ordinal and fails with zero cues.
		a.applyNativeProbeMetrics(a.player.loadReqID, &player.StreamMetrics{SubtitleTracks: settingsOrderedProbedSubtitleTracks()})
		if got := nextSubtitleExtractionOrdinal(t, ordinals); got != 2 {
			t.Fatalf("provisional extractor ordinal = %d, want the menu ordinal 2", got)
		}
		queue.wait(t)
		queue.drain()
		assertFailedOn(t, a, 2)
		if got := settingsFakeSubtitleTrack(surface); got != subtitleTrackOffID {
			t.Fatalf("native track = %d before the engine reported any track, want off (%d)", got, subtitleTrackOffID)
		}

		// The engine finally reports its own order: menu ordinal 2 is French at
		// FFprobe ordinal 1. The snapshot must clear the stale memo and restart
		// the extraction on the corrected ordinal.
		a.applyNativeSnapshot(surface, a.player.loadReqID, player.BackendSnapshot{
			State:          "playing",
			SubtitleTracks: settingsOrderedNativeSubtitleTracks(),
		})
		if got := nextSubtitleExtractionOrdinal(t, ordinals); got != 1 {
			t.Fatalf("corrected extractor ordinal = %d, want the FFprobe ordinal 1 (French)", got)
		}
		if got := a.playerExtra().subExtractIdx; got != 1 {
			t.Fatalf("running extraction ordinal = %d, want the corrected 1", got)
		}
		if !a.player.subFromEmbedded {
			t.Fatal("the corrected extraction is not claimed; translation never restarted")
		}
	})
}

// TestSettingsEmbeddedSubtitleExtractIndexLibmpvIDDoesNotOverrideTitle pins the
// P2 bug: libmpv numbers its subtitle tracks from 1 while FFprobe reports
// container stream indices, so libmpv's id 2 can equal the FFprobe index of a
// different stream. The id guard only checked for a shared language, which let
// a colliding id win before the exact title match and extracted "Full" instead
// of "Forced". A conflicting non-empty title (after stripping engine
// decorations) must reject the id match.
func TestSettingsEmbeddedSubtitleExtractIndexLibmpvIDDoesNotOverrideTitle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		native []player.BackendTrack
		probed []player.TrackItem
	}{
		{
			name: "shared language cannot make the colliding id agree",
			native: []player.BackendTrack{
				{ID: 1, Name: "Full", Language: "eng"},
				{ID: 2, Name: "Forced", Language: "eng"},
			},
			probed: []player.TrackItem{
				{Index: 2, Title: "Full", Language: "eng"},
				{Index: 3, Title: "Forced", Language: "eng"},
			},
		},
		{
			name:   "no language at all still prefers the exact title",
			native: []player.BackendTrack{{ID: 2, Name: "Forced"}},
			probed: []player.TrackItem{
				{Index: 2, Title: "Full"},
				{Index: 3, Title: "Forced"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			a.player.nativeActive, a.player.nativeSurf = true, newFakeNativePlayerSurface(backendKindLibmpv)
			a.player.nativeSnap.SubtitleTracks = tc.native
			a.player.metrics = &player.StreamMetrics{SubtitleTracks: tc.probed}

			lastNative := len(tc.native) - 1
			want := len(tc.probed) - 1
			if got := a.embeddedSubtitleExtractIndex(lastNative); got != want {
				t.Fatalf("embeddedSubtitleExtractIndex(%d) = %d, want the exact title match at FFprobe ordinal %d", lastNative, got, want)
			}
		})
	}

	// The KSPlayer duplicate-label pairing must keep working: its decorated
	// "(hearing impaired)" suffix is compatible with the plain container title,
	// so the shared stream id still decides which duplicate is which.
	a := newApp()
	a.player.nativeActive, a.player.nativeSurf = true, newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.SubtitleTracks = []player.BackendTrack{
		{ID: 3, Name: "English (hearing impaired)", Language: "eng"},
		{ID: 4, Name: "English", Language: "eng"},
	}
	a.player.metrics = &player.StreamMetrics{SubtitleTracks: []player.TrackItem{
		{Index: 3, Title: "English", Language: "eng"},
		{Index: 4, Title: "English", Language: "eng"},
	}}
	if got := a.embeddedSubtitleExtractIndex(0); got != 0 {
		t.Fatalf("embeddedSubtitleExtractIndex(0) = %d, want the decorated track's stream id 3 at ordinal 0", got)
	}
	if got := a.embeddedSubtitleExtractIndex(1); got != 1 {
		t.Fatalf("embeddedSubtitleExtractIndex(1) = %d, want the plain track's stream id 4 at ordinal 1", got)
	}
}

// TestSettingsEmbeddedSubtitleExtractIndexDuplicateLibmpvLabelsUseOccurrence
// pins the P2 bug: libmpv numbers subtitle tracks from 1 while FFprobe reports
// container stream indexes, so selecting libmpv's second "English" track
// (id 2) matched FFprobe's stream index 2 (the first "English") before the
// duplicate occurrence match ran, extracting the wrong stream. Because the
// engine lists do not share an id space, the id must never decide; the k-th
// occurrence of the shared label is the only correct pairing.
func TestSettingsEmbeddedSubtitleExtractIndexDuplicateLibmpvLabelsUseOccurrence(t *testing.T) {
	a := newApp()
	a.player.nativeActive, a.player.nativeSurf = true, newFakeNativePlayerSurface(backendKindLibmpv)
	a.player.nativeSnap = player.BackendSnapshot{
		ActiveEngine: player.EngineMPV,
		SubtitleTracks: []player.BackendTrack{
			{ID: 1, Name: "English", Language: "eng"},
			{ID: 2, Name: "English", Language: "eng"},
		},
	}
	a.player.metrics = &player.StreamMetrics{SubtitleTracks: []player.TrackItem{
		{Index: 2, Title: "English", Language: "eng"},
		{Index: 3, Title: "English", Language: "eng"},
	}}

	if got := a.embeddedSubtitleExtractIndex(1); got != 1 {
		t.Fatalf("embeddedSubtitleExtractIndex(1) = %d, want the second probed occurrence at ordinal 1 (libmpv id 2 is not FFprobe stream index 2)", got)
	}
	if got := a.embeddedSubtitleExtractIndex(0); got != 0 {
		t.Fatalf("embeddedSubtitleExtractIndex(0) = %d, want the first probed occurrence at ordinal 0", got)
	}

	// The id-space check is independent of the engine token: a KSPlayer list
	// whose ids really are stream indexes must keep resolving duplicates by id.
	a = newApp()
	a.player.nativeActive, a.player.nativeSurf = true, newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap = player.BackendSnapshot{
		ActiveEngine: "ksplayer",
		SubtitleTracks: []player.BackendTrack{
			{ID: 3, Name: "English (hearing impaired)", Language: "eng"},
			{ID: 4, Name: "English", Language: "eng"},
		},
	}
	a.player.metrics = &player.StreamMetrics{SubtitleTracks: []player.TrackItem{
		{Index: 3, Title: "English", Language: "eng"},
		{Index: 4, Title: "English", Language: "eng"},
	}}
	if got := a.embeddedSubtitleExtractIndex(1); got != 1 {
		t.Fatalf("embeddedSubtitleExtractIndex(1) = %d, want KSPlayer stream id 4 at ordinal 1", got)
	}
	if got := a.embeddedSubtitleExtractIndex(0); got != 0 {
		t.Fatalf("embeddedSubtitleExtractIndex(0) = %d, want KSPlayer stream id 3 at ordinal 0", got)
	}
}

// TestSettingsEmbeddedSubtitleRemappedRetryZeroCueRestoresNativeTrackAgain
// pins the P2 bug: a provisional extraction fails with zero cues and restores
// the engine's French track 8 (recording that selection in the memo). FFprobe
// then remaps the ordinal, the retry turns captions off again, and that retry
// also ends without cues. The memo still held track 8, so the second restore
// was suppressed and the viewer was left with captions stuck off. Turning the
// captions off must reset the memo so the restore can select track 8 again,
// while an unchanged snapshot afterwards must neither re-select nor re-extract.
func TestSettingsEmbeddedSubtitleRemappedRetryZeroCueRestoresNativeTrackAgain(t *testing.T) {
	var extractCalls atomic.Int64
	ordinals := make(chan int, 8)
	previousFFmpeg := findEmbeddedSubtitleFFmpeg
	previousStream := streamEmbeddedSubtitlesFn
	findEmbeddedSubtitleFFmpeg = func(string) string { return "ffmpeg-test-stub" }
	streamEmbeddedSubtitlesFn = func(ctx context.Context, ffmpegPath, mediaURL, userAgent string, headers map[string]string, proxyURL string, disableSystemProxy bool, trackIdx int, onCue func(subtitle.Cue)) error {
		extractCalls.Add(1)
		select {
		case ordinals <- trackIdx:
		default:
		}
		// Every run ends with a clean EOF and zero cues.
		return nil
	}
	t.Cleanup(func() {
		findEmbeddedSubtitleFFmpeg = previousFFmpeg
		streamEmbeddedSubtitlesFn = previousStream
	})

	a := newApp()
	t.Cleanup(a.stopPlayerSubtitles)
	a.settings.enableSubTranslation = true
	a.player.subtitleMode = 1
	a.player.sessionActive = true
	a.player.channel = model.Channel{model.KeyName: "Station", model.KeyURL: "https://example.test/live"}
	a.player.activeProbeURL = "https://example.test/live"
	a.player.subTrackIdx = 2 // engine menu ordinal: French
	surface := &snapshotFeedbackSurface{fakeNativePlayerSurface: newFakeNativePlayerSurface(backendKindAppleplayer)}
	a.player.nativeActive, a.player.nativeSurf = true, surface
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", SubtitleTracks: settingsOrderedNativeSubtitleTracks()}
	queue := installSubtitleExtractionQueue(a)

	// Provisional run: the engine order is all the app knows yet, so the
	// extractor reads the menu ordinal and ends with zero cues; the restore
	// hands the engine its French track 8 back.
	a.extractEmbeddedSubtitlesAsync("https://example.test/live", "", nil, "", 2, a.player.loadReqID, a.player.subGen)
	if got := nextSubtitleExtractionOrdinal(t, ordinals); got != 2 {
		t.Fatalf("provisional extractor ordinal = %d, want the menu ordinal 2", got)
	}
	queue.wait(t)
	queue.drain()
	if got := settingsFakeSubtitleTrack(surface.fakeNativePlayerSurface); got != 8 {
		t.Fatalf("native track = %d after the provisional zero-cue restore, want the engine's French track 8", got)
	}

	// FFprobe reports the container order: French is ordinal 1, so the retry
	// starts on the corrected ordinal and turns the native captions off again.
	a.applyNativeProbeMetrics(a.player.loadReqID, &player.StreamMetrics{SubtitleTracks: settingsOrderedProbedSubtitleTracks()})
	if got := nextSubtitleExtractionOrdinal(t, ordinals); got != 1 {
		t.Fatalf("corrected extractor ordinal = %d, want the FFprobe ordinal 1 (French)", got)
	}
	if got := settingsFakeSubtitleTrack(surface.fakeNativePlayerSurface); got != subtitleTrackOffID {
		t.Fatalf("native track = %d while the corrected extraction runs, want off (%d)", got, subtitleTrackOffID)
	}
	queue.wait(t)
	queue.drain()

	// The remapped retry failed too. The earlier selection memo must not leave
	// the engine stuck on the off track: track 8 has to come back a second time.
	if got := settingsFakeSubtitleTrack(surface.fakeNativePlayerSurface); got != 8 {
		t.Fatalf("native track = %d after the remapped retry's zero-cue failure, want the engine's French track 8 again (captions must not stay off)", got)
	}
	// Two off switches (one per extraction start) plus one restore per failed
	// extraction: four SelectSubtitleTrack calls in all.
	if got := surface.selectCalls; got != 4 {
		t.Fatalf("SelectSubtitleTrack calls = %d, want 4 (two off switches and one restore per failed extraction)", got)
	}

	// An unchanged snapshot (the kind SelectSubtitleTrack emits) must neither
	// re-select the track nor restart the failed extraction.
	selects := surface.selectCalls
	a.applyNativeSnapshot(surface, a.player.loadReqID, a.player.nativeSnap)
	if got := surface.selectCalls; got != selects {
		t.Fatalf("SelectSubtitleTrack calls after an unchanged snapshot = %d, want the selection memo to suppress the loop (%d)", got, selects)
	}
	if got := extractCalls.Load(); got != 2 {
		t.Fatalf("extractor runs after an unchanged snapshot = %d, want 2: the failure memo must suppress the restart", got)
	}
	if got := settingsFakeSubtitleTrack(surface.fakeNativePlayerSurface); got != 8 {
		t.Fatalf("native track = %d after an unchanged snapshot, want 8", got)
	}
}

// selectCountingSurface counts SelectSubtitleTrack calls without emitting the
// snapshot the macOS engine sends, so a test can assert call counts without a
// re-entrant feedback path.
type selectCountingSurface struct {
	*fakeNativePlayerSurface
	mu    sync.Mutex
	calls int
}

func (s *selectCountingSurface) SelectSubtitleTrack(trackID int) {
	s.fakeNativePlayerSurface.SelectSubtitleTrack(trackID)
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
}

func (s *selectCountingSurface) selectCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// TestSettingsEmbeddedSubtitleUnmatchedNativeTrackKeepsNativeCaptions pins the
// P2 bug: when the selected native track is French and FFprobe lists only
// English, the positional fallback extracted English (ordinal 0) and left the
// engine's French captions off, so the viewer never got the selected language
// back. An unmatched selection must keep the native track, never invoke
// FFmpeg, and unchanged snapshots must not loop.
func TestSettingsEmbeddedSubtitleUnmatchedNativeTrackKeepsNativeCaptions(t *testing.T) {
	var extractCalls atomic.Int64
	pinEmbeddedSubtitleExtraction(t, true, func(context.Context, int) error {
		extractCalls.Add(1)
		return nil
	})
	a, fake := newSettingsNativeSubtitleTestApp(t, nil, 7)
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", SubtitleTracks: []player.BackendTrack{
		{ID: 7, Name: "English", Language: "eng"},
		{ID: 8, Name: "French", Language: "fre"},
	}}
	a.player.subTrackIdx = 1 // the user picked French
	a.settings.enableSubTranslation = true
	a.player.subtitleMode = 1
	a.player.activeProbeURL = "https://example.test/live"
	a.dispatchFn = func(fn func()) { fn() }
	surf := &selectCountingSurface{fakeNativePlayerSurface: fake}
	a.player.nativeSurf = surf
	reqID := a.player.loadReqID

	// FFprobe reports only English; the selected native track is French.
	a.applyNativeProbeMetrics(reqID, &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{Title: "English", Language: "eng"}}})

	if got := a.embeddedSubtitleExtractIndex(1); got != -1 {
		t.Fatalf("embeddedSubtitleExtractIndex(1) = %d, want -1: French has no probed stream", got)
	}
	if a.player.subFromEmbedded {
		t.Fatal("an extraction was claimed for a native track the probe list does not contain")
	}
	if got := extractCalls.Load(); got != 0 {
		t.Fatalf("extractor runs = %d, want 0: English must never replace the selected French captions", got)
	}
	if got := settingsFakeSubtitleTrack(fake); got != 8 {
		t.Fatalf("SelectSubtitleTrack = %d, want the selected French track 8 kept active", got)
	}
	selects := surf.selectCalls()

	// Unchanged follow-up snapshots must neither restart the extractor nor
	// re-issue the selection.
	snap := a.player.nativeSnap
	a.applyNativeSnapshot(surf, reqID, snap)
	a.applyNativeSnapshot(surf, reqID, snap)
	if got := surf.selectCalls(); got != selects {
		t.Fatalf("SelectSubtitleTrack calls after unchanged snapshots = %d, want %d (no loop)", got, selects)
	}
	if got := extractCalls.Load(); got != 0 {
		t.Fatalf("extractor runs after unchanged snapshots = %d, want 0", got)
	}
	if got := settingsFakeSubtitleTrack(fake); got != 8 {
		t.Fatalf("native track after unchanged snapshots = %d, want 8", got)
	}
}

// TestSettingsEmbeddedSubtitleLateProbeUnmatchedCancelsExtraction pins the
// late-arrival half of the P2 bug: the extraction started provisionally on the
// menu ordinal before FFprobe arrived, and FFprobe then listed only English for
// a selected French track. The wrong-language extraction must be cancelled,
// its already-published cues dropped, its queued cue batches rejected, its
// in-flight translation invalidated, and the engine's French captions restored
// instead of leaving English cues playing over them.
func TestSettingsEmbeddedSubtitleLateProbeUnmatchedCancelsExtraction(t *testing.T) {
	var extractCalls atomic.Int64
	ordinals := make(chan int, 4)
	cancelled := make(chan struct{}, 1)
	previousFFmpeg := findEmbeddedSubtitleFFmpeg
	previousStream := streamEmbeddedSubtitlesFn
	findEmbeddedSubtitleFFmpeg = func(string) string { return "ffmpeg-test-stub" }
	streamEmbeddedSubtitlesFn = func(ctx context.Context, ffmpegPath, mediaURL, userAgent string, headers map[string]string, proxyURL string, disableSystemProxy bool, trackIdx int, onCue func(subtitle.Cue)) error {
		extractCalls.Add(1)
		select {
		case ordinals <- trackIdx:
		default:
		}
		// Publish one full provisional batch before the late FFprobe can
		// cancel this run: the batcher flushes at its batch size, so these
		// cues are already queued for the UI thread when the cancellation
		// arrives.
		for i := 0; i < embeddedCueBatchSize; i++ {
			onCue(subtitle.Cue{
				Start: time.Duration(i) * time.Second,
				End:   time.Duration(i)*time.Second + time.Second/2,
				Text:  "provisional",
			})
		}
		<-ctx.Done()
		select {
		case cancelled <- struct{}{}:
		default:
		}
		return ctx.Err()
	}
	t.Cleanup(func() {
		findEmbeddedSubtitleFFmpeg = previousFFmpeg
		streamEmbeddedSubtitlesFn = previousStream
	})

	a, surface := newSettingsNativeSubtitleTestApp(t, nil, 7)
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", SubtitleTracks: []player.BackendTrack{
		{ID: 7, Name: "English", Language: "eng"},
		{ID: 8, Name: "French", Language: "fre"},
	}}
	a.player.subTrackIdx = 1 // the user picked French
	a.settings.enableSubTranslation = true
	a.player.subtitleMode = 1
	a.player.activeProbeURL = "https://example.test/live"
	queue := installSubtitleExtractionQueue(a)

	// No probe yet: the engine's menu ordinal is the only ordering evidence,
	// so the extractor starts provisionally on it.
	a.extractEmbeddedSubtitlesAsync("https://example.test/live", "", nil, "", 1, a.player.loadReqID, a.player.subGen)
	select {
	case got := <-ordinals:
		if got != 1 {
			t.Fatalf("provisional extractor ordinal = %d, want the menu ordinal 1", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("embedded subtitle extractor never started")
	}
	if !a.player.subFromEmbedded {
		t.Fatal("the provisional extraction is not claimed")
	}
	if got := settingsFakeSubtitleTrack(surface); got != subtitleTrackOffID {
		t.Fatalf("native track = %d while the provisional extraction runs, want off (%d)", got, subtitleTrackOffID)
	}

	// The provisional run already published a cue batch. Keep its queued
	// callback so the replay below can prove the cancelled run's generation
	// guard rejects it after the late probe.
	queue.wait(t)
	queue.mu.Lock()
	staleBatches := append([]func(){}, queue.queue...)
	queue.queue = nil
	queue.mu.Unlock()
	if len(staleBatches) == 0 {
		t.Fatal("the provisional extraction queued no cue batch")
	}
	for _, fn := range staleBatches {
		fn()
	}
	if got := len(a.player.subCues); got == 0 {
		t.Fatal("the provisional extraction published no cues before the late probe")
	}

	// The discarded cues already launched a translation and its failure
	// warning landed; another callback may still be in flight holding the
	// generation captured before the cancellation.
	transGenBefore := a.player.subTransGen
	a.playerExtra().subTransError = "字幕翻译失败：stale provisional cue"

	// FFprobe reports only English: no probed stream pairs with French, so the
	// running extraction is translating the wrong language.
	a.applyNativeProbeMetrics(a.player.loadReqID, &player.StreamMetrics{SubtitleTracks: []player.TrackItem{{Title: "English", Language: "eng"}}})

	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("the wrong-language extractor was never cancelled after the late probe")
	}
	if a.player.subFromEmbedded {
		t.Fatal("the wrong-language extraction still claims the overlay")
	}
	if got := settingsFakeSubtitleTrack(surface); got != 8 {
		t.Fatalf("SelectSubtitleTrack = %d, want the selected French track 8 restored", got)
	}
	if got := len(a.player.subCues); got != 0 {
		t.Fatalf("subCues = %d, want the wrong-language cues dropped", got)
	}
	if got := a.playerExtra().subExtractIdx; got != -1 {
		t.Fatalf("running extraction ordinal = %d, want -1 after the cancellation", got)
	}
	if got := a.playerExtra().subTransError; got != "" {
		t.Fatalf("subTransError = %q, want the discarded cues' warning cleared", got)
	}
	if a.player.subTransGen == transGenBefore {
		t.Fatal("subTransGen was not bumped: an in-flight translation failure from the discarded cues could still publish a stale warning")
	}
	// Replaying the queued batch must not resurrect the cancelled cues: the
	// generation bump invalidates every callback of the superseded run.
	for _, fn := range staleBatches {
		fn()
	}
	if got := len(a.player.subCues); got != 0 {
		t.Fatalf("subCues = %d after replaying the cancelled run's queued batch, want 0", got)
	}
	if got := extractCalls.Load(); got != 1 {
		t.Fatalf("extractor runs = %d, want only the provisional 1: no wrong-language retry", got)
	}

	// Follow-up snapshots must neither restart the extractor nor loop.
	snap := a.player.nativeSnap
	a.applyNativeSnapshot(surface, a.player.loadReqID, snap)
	a.applyNativeSnapshot(surface, a.player.loadReqID, snap)
	if got := extractCalls.Load(); got != 1 {
		t.Fatalf("extractor runs after unchanged snapshots = %d, want 1", got)
	}
	if got := settingsFakeSubtitleTrack(surface); got != 8 {
		t.Fatalf("native track after unchanged snapshots = %d, want 8", got)
	}
}

// TestSettingsEmbeddedSubtitleHearingImpairedWithoutSpace pins the P2 bug:
// KSPlayer appends "(hearing impaired)" without a leading space, so the
// decorated engine title did not compare equal to the container title.
// Selecting the engine's first stream then rejected its exact id and extracted
// the second, literally decorated stream instead.
//
// Only known engine-side decorations are stripped. A container parenthetical
// such as "(Commentary)", "(Full)" or "(Forced)" names a distinct track and
// must keep separating it from its siblings.
func TestSettingsEmbeddedSubtitleHearingImpairedWithoutSpace(t *testing.T) {
	for _, tc := range []struct {
		title string
		want  string
	}{
		{title: "English", want: "English"},
		{title: "English (hearing impaired)", want: "English"},
		{title: "English(hearing impaired)", want: "English"},
		{title: "English(hearing impaired)(SDH)", want: "English"},
		{title: "English (SDH)", want: "English"},
		{title: "English (CC)", want: "English"},
		{title: "English (closed captions)", want: "English"},
		{title: "English (Commentary)", want: "English (Commentary)"},
		{title: "English (Full)", want: "English (Full)"},
		{title: "English (Forced)", want: "English (Forced)"},
	} {
		if got := embeddedSubtitleBaseTitle(tc.title); got != tc.want {
			t.Fatalf("embeddedSubtitleBaseTitle(%q) = %q, want %q", tc.title, got, tc.want)
		}
	}

	a := newApp()
	a.player.nativeActive, a.player.nativeSurf = true, newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap.SubtitleTracks = []player.BackendTrack{
		{ID: 3, Name: "English(hearing impaired)", Language: "eng"},
		{ID: 4, Name: "English(hearing impaired)", Language: "eng"},
	}
	a.player.metrics = &player.StreamMetrics{SubtitleTracks: []player.TrackItem{
		{Index: 3, Title: "English", Language: "eng"},
		{Index: 4, Title: "English(hearing impaired)", Language: "eng"},
	}}
	if got := a.embeddedSubtitleExtractIndex(0); got != 0 {
		t.Fatalf("embeddedSubtitleExtractIndex(0) = %d, want stream id 3 at ordinal 0 (not the decorated duplicate)", got)
	}
	if got := a.embeddedSubtitleExtractIndex(1); got != 1 {
		t.Fatalf("embeddedSubtitleExtractIndex(1) = %d, want stream id 4 at ordinal 1", got)
	}
}

// TestSettingsEmbeddedSubtitleExtractIndexLanguageConflictBeatsMatchingTitle
// pins the P2 bug: libmpv names one track per language "Full", so a probed
// English "Full" title-matched the selected French "Full" even though both
// sides carried explicit, disagreeing language tags, and extraction played the
// English stream over the French captions. An explicit language disagreement
// must outrank a shared title everywhere the ordinal is resolved.
func TestSettingsEmbeddedSubtitleExtractIndexLanguageConflictBeatsMatchingTitle(t *testing.T) {
	a := newApp()
	a.player.nativeActive, a.player.nativeSurf = true, newFakeNativePlayerSurface(backendKindLibmpv)
	a.player.nativeSnap = player.BackendSnapshot{
		ActiveEngine: player.EngineMPV,
		SubtitleTracks: []player.BackendTrack{
			{ID: 1, Name: "Full", Language: "en"},
			{ID: 2, Name: "Full", Language: "fr"},
		},
	}
	a.player.metrics = &player.StreamMetrics{SubtitleTracks: []player.TrackItem{
		{Index: 3, Title: "Full", Language: "en"},
	}}

	if got := a.embeddedSubtitleExtractIndex(1); got != -1 {
		t.Fatalf("embeddedSubtitleExtractIndex(1) = %d, want -1: the same title in a different language is not the selected stream", got)
	}
	if got := a.embeddedSubtitleExtractIndex(0); got != 0 {
		t.Fatalf("embeddedSubtitleExtractIndex(0) = %d, want the probed English stream at ordinal 0", got)
	}

	// The extraction path must keep the engine's French captions instead of
	// translating the same-named English stream.
	var extractCalls atomic.Int64
	pinEmbeddedSubtitleExtraction(t, true, func(context.Context, int) error {
		extractCalls.Add(1)
		return nil
	})
	live, surface := newSettingsNativeSubtitleTestApp(t, nil, 7)
	live.player.nativeSnap = player.BackendSnapshot{State: "playing", SubtitleTracks: []player.BackendTrack{
		{ID: 1, Name: "Full", Language: "en"},
		{ID: 2, Name: "Full", Language: "fr"},
	}}
	live.player.subTrackIdx = 1 // the user picked the French "Full"
	live.settings.enableSubTranslation = true
	live.player.subtitleMode = 1
	live.player.activeProbeURL = "https://example.test/live"
	live.dispatchFn = func(fn func()) { fn() }

	// Only the English stream is in the probe list.
	live.applyNativeProbeMetrics(live.player.loadReqID, &player.StreamMetrics{SubtitleTracks: []player.TrackItem{
		{Index: 3, Title: "Full", Language: "en"},
	}})

	if got := extractCalls.Load(); got != 0 {
		t.Fatalf("extractor runs = %d, want 0: the same-named English stream must never replace the French captions", got)
	}
	if live.player.subFromEmbedded {
		t.Fatal("an extraction was claimed for a same-named stream in another language")
	}
	if got := settingsFakeSubtitleTrack(surface); got != 2 {
		t.Fatalf("SelectSubtitleTrack = %d, want the selected French track 2 kept active", got)
	}
}

// TestSettingsEmbeddedSubtitleExtractIndexIDResolvesDecoratedDuplicateWithoutLanguage
// pins the P2 bug: KSPlayer decorates its copy of the container title with
// "(hearing impaired)" and neither list carries a language tag. The decorated
// engine track's exact stream id (4) was rejected because only an exact title
// or language could make the id agree, so the title occurrence match extracted
// the literal "English(hearing impaired)" duplicate (stream 5) instead. A
// shared base title must let the exact id pick the undecorated stream.
func TestSettingsEmbeddedSubtitleExtractIndexIDResolvesDecoratedDuplicateWithoutLanguage(t *testing.T) {
	a := newApp()
	a.player.nativeActive, a.player.nativeSurf = true, newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap = player.BackendSnapshot{
		ActiveEngine: "ksplayer",
		SubtitleTracks: []player.BackendTrack{
			{ID: 4, Name: "English(hearing impaired)"},
		},
	}
	a.player.metrics = &player.StreamMetrics{SubtitleTracks: []player.TrackItem{
		{Index: 4, Title: "English"},
		{Index: 5, Title: "English(hearing impaired)"},
	}}

	if got := a.embeddedSubtitleExtractIndex(0); got != 0 {
		t.Fatalf("embeddedSubtitleExtractIndex(0) = %d, want stream id 4 at ordinal 0 (not the decorated duplicate at ordinal 1)", got)
	}
}

// TestSettingsEmbeddedSubtitleCancelInvalidatesPendingTranslation pins the P3
// bug: cancelling an extraction for an unmatched track dropped its cues but
// left subTransGen and subTransError untouched, so a translation failure the
// discarded cues already launched could still publish a stale
// "字幕翻译失败：..." warning over the native captions that took over.
func TestSettingsEmbeddedSubtitleCancelInvalidatesPendingTranslation(t *testing.T) {
	a, surface := newSettingsNativeSubtitleTestApp(t, nil, 7)
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", SubtitleTracks: []player.BackendTrack{
		{ID: 7, Name: "English", Language: "eng"},
		{ID: 8, Name: "French", Language: "fre"},
	}}
	a.player.subTrackIdx = 1
	a.settings.enableSubTranslation = true
	a.player.subtitleMode = 1

	// A provisional extraction is running; its discarded cues already
	// published a translation-failure warning, and a callback may still be in
	// flight holding the generation captured before the cancellation.
	a.player.subFromEmbedded = true
	a.replacePlayerSubtitleCues([]subtitle.Cue{{Start: 0, End: time.Second, Text: "bonjour"}})
	transGenBefore := a.player.subTransGen
	embedGenBefore := a.playerExtra().subEmbedGen
	a.playerExtra().subTransError = "字幕翻译失败：stale provisional cue"

	a.cancelEmbeddedSubtitleExtractionForUnmatchedTrack(a.player.loadReqID)

	if a.player.subFromEmbedded {
		t.Fatal("the cancelled extraction still claims the overlay")
	}
	if got := len(a.player.subCues); got != 0 {
		t.Fatalf("subCues = %d, want the cancelled cues dropped", got)
	}
	if got := a.playerExtra().subTransError; got != "" {
		t.Fatalf("subTransError = %q, want the discarded cues' warning cleared", got)
	}
	if a.player.subTransGen == transGenBefore {
		t.Fatal("subTransGen was not bumped: an in-flight translation failure from the discarded cues could still publish a stale warning")
	}
	if got := a.playerExtra().subEmbedGen; got == embedGenBefore {
		t.Fatal("subEmbedGen was not bumped: queued cue batches from the cancelled run would still land")
	}
	if got := settingsFakeSubtitleTrack(surface); got != 8 {
		t.Fatalf("SelectSubtitleTrack = %d, want the selected French track 8 restored", got)
	}
}

// TestSettingsEmbeddedSubtitleExtractIndexStreamIDZero pins the P2 bug: FFprobe
// and KSPlayer container stream indexes start at 0, but the id-first match
// required ID > 0. A decorated engine track at stream index 0 then fell through
// to the title occurrence match, which paired it with a later literal
// "English(hearing impaired)" duplicate instead of its own stream 0. An unset
// default 0 (an engine that never populated ids) must not be mistaken for a
// real stream index: a repeated 0 across two tracks, or a probed list without
// Index 0, keeps the ids untrusted.
func TestSettingsEmbeddedSubtitleExtractIndexStreamIDZero(t *testing.T) {
	for _, tc := range []struct {
		name   string
		native []player.BackendTrack
		probed []player.TrackItem
		idx    int
		want   int
	}{
		{
			name:   "stream index zero is a real identity",
			native: []player.BackendTrack{{ID: 0, Name: "English(hearing impaired)"}},
			probed: []player.TrackItem{
				{Index: 0, Title: "English"},
				{Index: 1, Title: "English(hearing impaired)"},
			},
			idx:  0,
			want: 0,
		},
		{
			name:   "unset default zero is not stream index zero",
			native: []player.BackendTrack{{Name: "French", Language: "fre"}},
			probed: []player.TrackItem{
				{Index: 2, Title: "English", Language: "eng"},
				{Index: 3, Title: "French", Language: "fre"},
			},
			idx:  0,
			want: 1,
		},
		{
			name: "repeated unset zero falls back to occurrence",
			native: []player.BackendTrack{
				{Name: "English", Language: "eng"},
				{Name: "English", Language: "eng"},
			},
			probed: []player.TrackItem{
				{Index: 0, Title: "English", Language: "eng"},
				{Index: 1, Title: "English", Language: "eng"},
			},
			idx:  1,
			want: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			a.player.nativeActive, a.player.nativeSurf = true, newFakeNativePlayerSurface(backendKindAppleplayer)
			a.player.nativeSnap = player.BackendSnapshot{ActiveEngine: "ksplayer", SubtitleTracks: tc.native}
			a.player.metrics = &player.StreamMetrics{SubtitleTracks: tc.probed}
			if got := a.embeddedSubtitleExtractIndex(tc.idx); got != tc.want {
				t.Fatalf("embeddedSubtitleExtractIndex(%d) = %d, want %d", tc.idx, got, tc.want)
			}
		})
	}
}

// TestSettingsEmbeddedSubtitleExtractIndexLanguageMatchRejectsConflictingTitle
// pins the P2 bug: the language-only fallback accepted a unique language match
// even when its title named another track. A selected "Forced" track tagged
// "eng" was paired with the container's only "eng" stream, whose title is
// "Full", so the extractor translated the full track and turned the engine's
// forced captions off.
func TestSettingsEmbeddedSubtitleExtractIndexLanguageMatchRejectsConflictingTitle(t *testing.T) {
	a := newApp()
	a.player.nativeActive, a.player.nativeSurf = true, newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap = player.BackendSnapshot{
		ActiveEngine:   "ksplayer",
		SubtitleTracks: []player.BackendTrack{{Name: "Forced", Language: "eng"}},
	}
	a.player.metrics = &player.StreamMetrics{SubtitleTracks: []player.TrackItem{
		{Index: 2, Title: "Full", Language: "eng"},
	}}
	if got := a.embeddedSubtitleExtractIndex(0); got != -1 {
		t.Fatalf("embeddedSubtitleExtractIndex(0) = %d, want -1: the only eng stream is titled Full, not the selected Forced", got)
	}

	// The extraction path must keep the engine's forced captions instead of
	// translating the same-language full track.
	var extractCalls atomic.Int64
	pinEmbeddedSubtitleExtraction(t, true, func(context.Context, int) error {
		extractCalls.Add(1)
		return nil
	})
	live, surface := newSettingsNativeSubtitleTestApp(t, nil, 7)
	live.player.nativeSnap = player.BackendSnapshot{State: "playing", SubtitleTracks: []player.BackendTrack{
		{ID: 7, Name: "Forced", Language: "eng"},
	}}
	live.player.subTrackIdx = 0
	live.settings.enableSubTranslation = true
	live.player.subtitleMode = 1
	live.player.activeProbeURL = "https://example.test/live"
	live.dispatchFn = func(fn func()) { fn() }

	live.applyNativeProbeMetrics(live.player.loadReqID, &player.StreamMetrics{SubtitleTracks: []player.TrackItem{
		{Index: 2, Title: "Full", Language: "eng"},
	}})

	if got := extractCalls.Load(); got != 0 {
		t.Fatalf("extractor runs = %d, want 0: the same-language Full stream must never replace the forced captions", got)
	}
	if live.player.subFromEmbedded {
		t.Fatal("an extraction was claimed for a same-language stream with a conflicting title")
	}
	if got := settingsFakeSubtitleTrack(surface); got != 7 {
		t.Fatalf("SelectSubtitleTrack = %d, want the selected Forced track 7 kept active", got)
	}
}

// TestSettingsEmbeddedSubtitleExtractIndexKeepsMeaningfulParentheticals pins
// the P2 bug: stripping every trailing parenthesized segment equated
// "English (Commentary)" and "English (Full)", so the conflict guard saw no
// disagreement and the positional fallback extracted the other track when the
// language tags were absent. Only known engine decorations may be stripped.
func TestSettingsEmbeddedSubtitleExtractIndexKeepsMeaningfulParentheticals(t *testing.T) {
	if !embeddedSubtitleTitlesConflict("English (Commentary)", "English (Full)") {
		t.Fatal(`embeddedSubtitleTitlesConflict("English (Commentary)", "English (Full)") = false, want true: the parentheticals name different tracks`)
	}
	if embeddedSubtitleTitlesConflict("English (hearing impaired)", "English") {
		t.Fatal(`embeddedSubtitleTitlesConflict("English (hearing impaired)", "English") = true, want false: the engine decoration names the same stream`)
	}

	a := newApp()
	a.player.nativeActive, a.player.nativeSurf = true, newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSnap = player.BackendSnapshot{
		ActiveEngine:   "ksplayer",
		SubtitleTracks: []player.BackendTrack{{Name: "English (Commentary)"}},
	}
	a.player.metrics = &player.StreamMetrics{SubtitleTracks: []player.TrackItem{
		{Index: 0, Title: "English (Full)"},
	}}
	if got := a.embeddedSubtitleExtractIndex(0); got != -1 {
		t.Fatalf("embeddedSubtitleExtractIndex(0) = %d, want -1: the only probed stream is the Full track, not the selected Commentary one", got)
	}
}

// TestSettingsEmbeddedSubtitleLateProbeRemapInvalidatesPendingTranslation pins
// the P3 bug: a late FFprobe remap dropped the provisional cues and restarted
// the extraction but left subTransGen and subTransError untouched, so a
// translation failure launched by the discarded cues could still publish a
// stale "字幕翻译失败：..." warning after the remapped run ended without cues and
// handed the engine its captions back.
func TestSettingsEmbeddedSubtitleLateProbeRemapInvalidatesPendingTranslation(t *testing.T) {
	var extractCalls atomic.Int64
	ordinals := make(chan int, 8)
	pinEmbeddedSubtitleExtraction(t, true, func(ctx context.Context, trackIdx int) error {
		call := extractCalls.Add(1)
		select {
		case ordinals <- trackIdx:
		default:
		}
		if call == 1 {
			// Provisional run: FFmpeg keeps reading until the remap cancels it.
			<-ctx.Done()
			return ctx.Err()
		}
		// Corrected run: a clean EOF with zero cues hands the engine's
		// captions back.
		return nil
	})

	a := newApp()
	t.Cleanup(a.stopPlayerSubtitles)
	a.settings.enableSubTranslation = true
	a.settings.validateTranslation = true
	a.player.subtitleMode = 1
	a.player.sessionActive = true
	a.player.channel = model.Channel{model.KeyName: "Station", model.KeyURL: "https://example.test/live"}
	a.player.activeProbeURL = "https://example.test/live"
	a.player.subTrackIdx = 2 // engine menu ordinal: French
	surface := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeActive, a.player.nativeSurf = true, surface
	a.player.nativeSnap = player.BackendSnapshot{State: "playing", SubtitleTracks: settingsOrderedNativeSubtitleTracks()}
	queue := installSubtitleExtractionQueue(a)

	// Native telemetry starts the extraction on the menu ordinal before
	// FFprobe arrives.
	a.extractEmbeddedSubtitlesAsync("https://example.test/live", "", nil, "", 2, a.player.loadReqID, a.player.subGen)
	if got := nextSubtitleExtractionOrdinal(t, ordinals); got != 2 {
		t.Fatalf("provisional extractor ordinal = %d, want the menu ordinal 2", got)
	}
	if got := settingsFakeSubtitleTrack(surface); got != subtitleTrackOffID {
		t.Fatalf("native track = %d while the provisional extraction runs, want off (%d)", got, subtitleTrackOffID)
	}

	// The discarded provisional cues already published a translation warning,
	// recorded a recent cue retry throttle, and a callback may still be in
	// flight holding the generation captured before the remap.
	staleGen := a.player.subTransGen
	a.player.lastCueAttempt = subtitle.Cue{Start: time.Second, End: 5 * time.Second, Text: "Bonjour"}
	a.player.lastCueTriedAt = time.Now()
	a.playerExtra().subTransError = "字幕翻译失败：stale provisional cue"
	publishStale := func() {
		// Models the failure callback's guard (renderPlayerSubtitleOverlay):
		// only a callback whose generation still matches may publish.
		if a.player.subTransGen != staleGen {
			return
		}
		a.playerExtra().subTransError = "字幕翻译失败：stale provisional cue"
	}

	// FFprobe reports the container order: French is ordinal 1. The remap drops
	// the provisional cues and restarts on the corrected ordinal.
	a.applyNativeProbeMetrics(a.player.loadReqID, &player.StreamMetrics{SubtitleTracks: settingsOrderedProbedSubtitleTracks()})
	if got := nextSubtitleExtractionOrdinal(t, ordinals); got != 1 {
		t.Fatalf("corrected extractor ordinal = %d, want the FFprobe ordinal 1 (French)", got)
	}
	if got := len(a.player.subCues); got != 0 {
		t.Fatalf("subCues = %d, want the provisional cues dropped by the remap", got)
	}
	if got := a.playerExtra().subTransError; got != "" {
		t.Fatalf("subTransError = %q, want the discarded cues' warning cleared by the remap", got)
	}
	if a.player.subTransGen == staleGen {
		t.Fatal("subTransGen was not bumped: an in-flight translation failure from the discarded cues could still publish a stale warning")
	}
	if a.player.lastCueAttempt != (subtitle.Cue{}) || !a.player.lastCueTriedAt.IsZero() {
		t.Fatalf("translation retry state not cleared on remap: attempt=%+v triedAt=%v", a.player.lastCueAttempt, a.player.lastCueTriedAt)
	}

	// The corrected run ends without cues and gives the engine its captions
	// back; the stale warning must not return with them, not even when its
	// callback replays.
	queue.wait(t)
	queue.drain()
	publishStale()
	if got := settingsFakeSubtitleTrack(surface); got != 8 {
		t.Fatalf("native track = %d after the corrected zero-cue run, want the engine's French track 8", got)
	}
	if got := a.playerExtra().subTransError; got != "" {
		t.Fatalf("subTransError = %q after the native restore, want no stale warning", got)
	}
	if a.player.subFromEmbedded {
		t.Fatal("the zero-cue corrected run still claims the overlay")
	}
}

func TestReadBackupFileRejectsUnixFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "backup.json")
	if err := os.WriteFile(regPath, []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatalf("write regular backup: %v", err)
	}
	if raw, err := readBackupFile(regPath); err != nil || string(raw) != `{"ok":true}` {
		t.Fatalf("readBackupFile(regular) = (%q, %v), want valid payload", string(raw), err)
	}

	if runtime.GOOS == "windows" {
		t.Skip("unix FIFO test")
	}
	fifoPath := filepath.Join(dir, "backup.fifo")
	if out, err := exec.Command("mkfifo", fifoPath).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo failed: %v (%s)", err, string(out))
	}
	done := make(chan error, 1)
	go func() {
		_, err := readBackupFile(fifoPath)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("readBackupFile(fifo) succeeded, want non-regular file error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("readBackupFile blocked on Unix FIFO with no writer")
	}
}

func TestDLNAGuardProxyPartialHLSAndDASHRejection(t *testing.T) {
	var rangeSeen atomic.Int32
	var noRangeSeen atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live.m3u8":
			if r.Header.Get("Range") != "" {
				rangeSeen.Add(1)
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				w.Header().Set("Content-Range", "bytes 0-31/64")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:4,\nseg.ts\n")
				return
			}
			noRangeSeen.Add(1)
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nhttps://media.example.test/seg.ts\n")
		case "/always206.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:4,\nhttp://169.254.169.254/secret.ts\n")
		case "/extless-hls":
			if r.Header.Get("Range") != "" {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:4,\nhttps://media.example.test/seg.ts\n")
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4,\nhttps://media.example.test/seg.ts\n")
		case "/stream.mpd":
			w.Header().Set("Content-Type", "application/dash+xml")
			_, _ = io.WriteString(w, `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011"></MPD>`)
		case "/extless-dash":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011"><BaseURL>http://169.254.169.254/</BaseURL></MPD>`)
		case "/movie.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", "bytes 0-15/100")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("\x00\x00\x00\x18ftypmp420123"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	upAddr := upstream.Listener.Addr().String()
	dialUpstream := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upAddr)
	}
	lookupPublic := func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	startProxy := func(rawURL string) *dlnaGuardProxy {
		t.Helper()
		p, err := startDLNAGuardProxyWithPolicy(t.Context(), rawURL, false, dialUpstream, lookupPublic)
		if err != nil {
			t.Fatalf("startDLNAGuardProxyWithPolicy(%q): %v", rawURL, err)
		}
		t.Cleanup(p.stop)
		return p
	}

	// 1. Partial 206 HLS retries once without Range and returns rewritten playlist.
	pHLS := startProxy("http://media.example.test/live.m3u8")
	req, _ := http.NewRequest(http.MethodGet, pHLS.localURL, nil)
	req.Header.Set("Range", "bytes=0-31")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET partial HLS: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("partial HLS retry status = %d, want 200", resp.StatusCode)
	}
	if strings.Contains(string(body), "media.example.test") || !strings.Contains(string(body), "http://127.0.0.1:") {
		t.Fatalf("retried HLS playlist was not rewritten: %q", string(body))
	}
	if rangeSeen.Load() == 0 || noRangeSeen.Load() == 0 {
		t.Fatalf("expected Range retry sequence, got range=%d noRange=%d", rangeSeen.Load(), noRangeSeen.Load())
	}

	// 2. Always-206 HLS fails closed with 502.
	pAlways206 := startProxy("http://media.example.test/always206.m3u8")
	req2, _ := http.NewRequest(http.MethodGet, pAlways206.localURL, nil)
	req2.Header.Set("Range", "bytes=0-31")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("GET always206 HLS: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadGateway || strings.Contains(string(body2), "#EXTM3U") {
		t.Fatalf("always-206 HLS = (status=%d, body=%q), want 502 without playlist leak", resp2.StatusCode, string(body2))
	}

	// 3. Extensionless 206 HLS retries without Range and rewrites.
	pExtlessHLS := startProxy("http://media.example.test/extless-hls")
	req3, _ := http.NewRequest(http.MethodGet, pExtlessHLS.localURL, nil)
	req3.Header.Set("Range", "bytes=0-63")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatalf("GET extless 206 HLS: %v", err)
	}
	body3, _ := io.ReadAll(resp3.Body)
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK || strings.Contains(string(body3), "media.example.test") {
		t.Fatalf("extless 206 HLS = (status=%d, body=%q), want 200 rewritten", resp3.StatusCode, string(body3))
	}

	// 4. DASH (.mpd suffix and extensionless 206 <MPD body) rejected with 502.
	for _, dashPath := range []string{"http://media.example.test/stream.mpd", "http://media.example.test/extless-dash"} {
		pDash := startProxy(dashPath)
		reqD, _ := http.NewRequest(http.MethodGet, pDash.localURL, nil)
		reqD.Header.Set("Range", "bytes=0-128")
		respD, err := http.DefaultClient.Do(reqD)
		if err != nil {
			t.Fatalf("GET %s: %v", dashPath, err)
		}
		bodyD, _ := io.ReadAll(respD.Body)
		_ = respD.Body.Close()
		if respD.StatusCode != http.StatusBadGateway || strings.Contains(string(bodyD), "<MPD") {
			t.Fatalf("DASH %s = (status=%d, body=%q), want 502", dashPath, respD.StatusCode, string(bodyD))
		}
	}

	// 5. Ordinary binary 206 media is preserved intact.
	pMP4 := startProxy("http://media.example.test/movie.mp4")
	reqMP4, _ := http.NewRequest(http.MethodGet, pMP4.localURL, nil)
	reqMP4.Header.Set("Range", "bytes=0-15")
	respMP4, err := http.DefaultClient.Do(reqMP4)
	if err != nil {
		t.Fatalf("GET binary 206 MP4: %v", err)
	}
	bodyMP4, _ := io.ReadAll(respMP4.Body)
	_ = respMP4.Body.Close()
	if respMP4.StatusCode != http.StatusPartialContent || respMP4.Header.Get("Content-Range") != "bytes 0-15/100" || string(bodyMP4) != "\x00\x00\x00\x18ftypmp420123" {
		t.Fatalf("binary 206 MP4 = (status=%d, cr=%q, body=%q)", respMP4.StatusCode, respMP4.Header.Get("Content-Range"), string(bodyMP4))
	}
}

func TestDLNANonHTTPTargetHostPolicy(t *testing.T) {
	blocked := []string{
		"rtsp://evil.example/live",
		"rtsps://rebind.test:554/live",
		"rtmp://nas.local/live",
		"rtmps://stream.example.com/app",
		"rtp://host.example:5000",
		"udp://localhost:5000",
		"rtsp://169.254.169.254:554/live",
		"rtmp://100.100.100.200/live",
		"rtsp://[fd00:ec2::254]:554/live",
		"udp://239.0.0.1:5000",
		"file:///etc/passwd",
	}
	for _, raw := range blocked {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if dlnaNonHTTPTargetAllowed(u) {
			t.Fatalf("dlnaNonHTTPTargetAllowed(%q) = true, want false", raw)
		}
		a := newApp()
		ch := model.Channel{model.KeyName: "Cast", model.KeyURL: raw, keyDLNAReceivedHistory: "1"}
		if _, ok := a.guardDLNAHistoryReplayChannel(ch); ok {
			t.Fatalf("guardDLNAHistoryReplayChannel(%q) = true, want false", raw)
		}
	}

	allowed := []string{
		"rtsp://192.168.1.50:554/live",
		"rtmp://93.184.216.34/live",
		"rtsp://127.0.0.1:8554/live",
	}
	for _, raw := range allowed {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if !dlnaNonHTTPTargetAllowed(u) {
			t.Fatalf("dlnaNonHTTPTargetAllowed(%q) = false, want true", raw)
		}
		a := newApp()
		ch := model.Channel{model.KeyName: "Cast", model.KeyURL: raw, keyDLNAReceivedHistory: "1"}
		if _, ok := a.guardDLNAHistoryReplayChannel(ch); !ok {
			t.Fatalf("guardDLNAHistoryReplayChannel(%q) = false, want true", raw)
		}
	}
}

func TestDLNAHistoryReplaySessionGuardAndFavoriteSanitization(t *testing.T) {
	a := newApp()
	a.disableVideoOpen = true
	t.Cleanup(a.closePlayerSession)

	// 1. Central route prep guards allowed DLNA replay with a session-owned proxy
	// while keeping the channel's raw URL unsullied, and blocks forbidden targets on switch.
	allowedCh := model.Channel{
		model.KeyName:          "Allowed Cast",
		model.KeyURL:           "http://93.184.216.34/live.m3u8",
		keyDLNAReceivedHistory: "1",
	}
	blockedCh := model.Channel{
		model.KeyName:          "Blocked Cast",
		model.KeyURL:           "http://169.254.169.254/latest",
		keyDLNAReceivedHistory: "1",
	}
	playlist := []model.Channel{allowedCh, blockedCh}
	a.openPlayerChannelBuiltin("", allowedCh, playlist, []string{"", ""}, 0, true, nil, false, playerStartPoint{})
	if a.player.loadErr != "" {
		t.Fatalf("allowed DLNA replay failed: %q", a.player.loadErr)
	}
	guard1 := a.playerExtra().dlnaReplayGuard
	if guard1 == nil || !guard1.live() {
		t.Fatal("main player did not own a live dlnaReplayGuard for DLNA replay")
	}
	if a.player.channel.URL() != allowedCh.URL() {
		t.Fatalf("main player overwrote channel URL to %q, want original %q", a.player.channel.URL(), allowedCh.URL())
	}

	// Switch to blocked DLNA entry via player playlist next: must fail closed and stop old guard.
	a.switchPlayerChannelInternal(1, false, false)
	if a.player.loadErr == "" {
		t.Fatal("switching to blocked DLNA history entry did not fail closed")
	}
	if guard1.live() {
		t.Fatal("previous session-owned dlnaReplayGuard stayed alive after channel switch")
	}

	// 2. Toggling favorite on an active live DLNA cast persists original cast URL, not 127.0.0.1 guard URL.
	aFav := newApp()
	aFav.favorites = nil
	aFav.rebuildFavoriteIndex()
	aFav.disableVideoOpen = true
	aFav.dlnaRecvRunning = true
	aFav.dlnaRecvGen = 7
	aFav.dlnaPositionMu.Lock()
	aFav.dlnaRecvActiveGen = aFav.dlnaRecvGen
	aFav.dlnaActiveMediaGen = 1
	aFav.dlnaPositionMu.Unlock()
	t.Cleanup(func() {
		aFav.stopDLNAGuardProxy()
		aFav.closePlayerSession()
	})
	originURL := "http://93.184.216.34/cast.mp4"
	proxiedURL, err := aFav.ensureDLNAGuardProxyURL(aFav.dlnaRecvGen, originURL)
	if err != nil {
		t.Fatalf("ensureDLNAGuardProxyURL: %v", err)
	}
	aFav.applyDLNAReceivedCast(aFav.dlnaRecvGen, dlna.ReceivedMedia{URL: originURL, Title: "Cast Movie", MediaGen: 1}, originURL, proxiedURL, "Cast Movie", true)
	if err := aFav.toggleFavoriteFromConfig(nil, aFav.player.channel); err != nil {
		t.Fatalf("toggleFavoriteFromConfig: %v", err)
	}
	if len(aFav.favorites) != 1 {
		t.Fatalf("favorites len = %d, want 1", len(aFav.favorites))
	}
	saved := aFav.favorites[0].Channel
	if saved.URL() != originURL || strings.Contains(saved.URL(), "127.0.0.1") {
		t.Fatalf("saved favorite URL = %q, want sanitized origin %q", saved.URL(), originURL)
	}
	if !dlnaChannelHasCastProvenance(saved) {
		t.Fatal("saved DLNA favorite lost cast provenance")
	}
	if !aFav.isChannelFavorited(nil, aFav.player.channel) {
		t.Fatal("isChannelFavorited did not match active guarded DLNA cast channel")
	}
}

func TestPreviewUserAgentValueGatesPlainAndExpressionSyntax(t *testing.T) {
	// Plain UA with parentheses must return literally without expression evaluation errors or mangling.
	plain := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36"
	got, err := previewUserAgentValue(plain)
	if err != nil {
		t.Fatalf("previewUserAgentValue(plain) unexpected error: %v", err)
	}
	if got != plain {
		t.Fatalf("previewUserAgentValue(plain) = %q, want %q", got, plain)
	}

	// Control runes must be rejected even without expression syntax.
	if _, err := previewUserAgentValue("BadUA\r\nX-Injected: 1"); err == nil {
		t.Fatal("previewUserAgentValue accepted CR/LF control runes")
	}

	// Valid random expression syntax must be evaluated.
	exprOut, err := previewUserAgentValue("Kankan/(A|B)-[0-9]{2}")
	if err != nil {
		t.Fatalf("previewUserAgentValue(expr) unexpected error: %v", err)
	}
	if !strings.HasPrefix(exprOut, "Kankan/A-") && !strings.HasPrefix(exprOut, "Kankan/B-") {
		t.Fatalf("previewUserAgentValue(expr) = %q, want Kankan/A-dd or Kankan/B-dd", exprOut)
	}

	// Malformed expression syntax must fail.
	if _, err := previewUserAgentValue("Kankan/(A|"); err == nil {
		t.Fatal("previewUserAgentValue accepted malformed expression")
	}
}

func TestDeleteUserProxyReloadsOnlyHydratedConfigs(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	proxy := model.UserProxy{ID: "px-del", Name: "Proxy", Type: "HTTP", Host: "127.0.0.1", Port: "8080"}
	if _, err := st.SaveUserProxy(proxy); err != nil {
		t.Fatalf("save proxy: %v", err)
	}
	hydratedCfg := &model.Config{
		ID:       "cfg-hydrated",
		Type:     model.ConfigTypeLocal,
		Title:    "Hydrated",
		ProxyID:  proxy.ID,
		Channels: []model.Channel{{model.KeyName: "H1", model.KeyURL: "http://example.com/h1.m3u8"}},
	}
	lazyCfg := &model.Config{
		ID:       "cfg-lazy",
		Type:     model.ConfigTypeLocal,
		Title:    "Lazy",
		ProxyID:  proxy.ID,
		Channels: []model.Channel{{model.KeyName: "L1", model.KeyURL: "http://example.com/l1.m3u8"}},
	}
	if err := st.SaveConfig(hydratedCfg); err != nil {
		t.Fatalf("save hydratedCfg: %v", err)
	}
	if err := st.SaveConfig(lazyCfg); err != nil {
		t.Fatalf("save lazyCfg: %v", err)
	}

	a := newAppWithStore(st)
	// Ensure cfg-hydrated is loaded and cfg-lazy remains unhydrated summary-only.
	if ok := a.ensureConfigChannelsLoaded(hydratedCfg.ID); !ok {
		t.Fatalf("ensureConfigChannelsLoaded(%s) returned false", hydratedCfg.ID)
	}
	lazyMem := a.findConfigByID(lazyCfg.ID)
	lazyMem.Channels = nil
	delete(a.channelsLoaded, lazyCfg.ID)

	a.deleteUserProxy(proxy.ID)

	if !a.channelsLoaded[hydratedCfg.ID] || len(a.findConfigByID(hydratedCfg.ID).Channels) != 1 {
		t.Fatalf("hydrated config lost loaded channels: loaded=%v len=%d", a.channelsLoaded[hydratedCfg.ID], len(a.findConfigByID(hydratedCfg.ID).Channels))
	}
	if a.findConfigByID(hydratedCfg.ID).ProxyID != "" {
		t.Fatalf("hydrated config ProxyID = %q, want empty", a.findConfigByID(hydratedCfg.ID).ProxyID)
	}
	if a.channelsLoaded[lazyCfg.ID] || len(a.findConfigByID(lazyCfg.ID).Channels) != 0 {
		t.Fatalf("lazy config was unnecessarily hydrated on proxy delete: loaded=%v len=%d", a.channelsLoaded[lazyCfg.ID], len(a.findConfigByID(lazyCfg.ID).Channels))
	}
	if a.findConfigByID(lazyCfg.ID).ProxyID != "" {
		t.Fatalf("lazy config ProxyID = %q, want empty", a.findConfigByID(lazyCfg.ID).ProxyID)
	}
}

func TestSettingsWebDAVCardRenders(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	tt := newSettingsWebDAVTester(t, a, 820, 560)
	for _, label := range []string{
		"WebDAV 云同步",
		"服务器地址",
		"用户名",
		"密码",
		"远程文件名",
		"云同步操作",
		"测试连接",
		"上传备份",
		"拉取并合并",
	} {
		if !tt.HasText(label) {
			t.Fatalf("WebDAV settings card is missing %q; texts: %v", label, tt.Texts())
		}
	}
}

func TestSettingsWebDAVTestConnectionClick(t *testing.T) {
	var methods []string
	const multistatus = `<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:"><d:response><d:href>/dav/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/></d:resourcetype></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, multistatus)
	}))
	defer ts.Close()

	a := newApp()
	a.settings.language = "简体中文"
	a.settings.webdavEndpointURL = ts.URL + "/dav/"
	a.httpClient = ts.Client()
	jobs := make(chan func(), 4)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})

	tt := newSettingsWebDAVTester(t, a, 820, 560)
	if err := tt.Click("测试连接"); err != nil {
		t.Fatalf("click 测试连接: %v, texts: %v", err, tt.Texts())
	}
	select {
	case fn := <-jobs:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the WebDAV test-connection completion")
	}
	if a.webdavTestBusy {
		t.Fatal("test-connection busy state was not cleared")
	}
	if len(methods) != 1 || methods[0] != "PROPFIND" {
		t.Fatalf("connection probe methods = %v, want [PROPFIND]", methods)
	}
	if len(a.pendingToasts) != 1 || a.pendingToasts[0].Title != "WebDAV 连接成功" {
		t.Fatalf("toasts = %+v, want the WebDAV success notice", a.pendingToasts)
	}
}

func TestSettingsWebDAVInvalidConfigToastIsLocalized(t *testing.T) {
	a := newApp()
	a.settings.language = "English"
	jobs := make(chan func(), 2)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})

	a.testWebDAVConnectionAsync()
	select {
	case fn := <-jobs:
		fn()
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the invalid-config completion")
	}
	if a.webdavTestBusy {
		t.Fatal("test-connection busy state was not cleared")
	}
	if len(a.pendingToasts) != 1 {
		t.Fatalf("toasts = %+v, want one localized failure notice", a.pendingToasts)
	}
	got := a.pendingToasts[0].Title
	if !strings.Contains(got, "WebDAV connection failed:") ||
		!strings.Contains(got, "Invalid WebDAV settings") {
		t.Fatalf("failure toast = %q, want the localized invalid-settings message", got)
	}
}

func TestSettingsWebDAVUploadAndPullMerge(t *testing.T) {
	var mu sync.Mutex
	var remote []byte
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			data, _ := io.ReadAll(r.Body)
			mu.Lock()
			remote = data
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			mu.Lock()
			data := append([]byte(nil), remote...)
			mu.Unlock()
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer ts.Close()

	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	a.settings.showTrayIcon = true
	a.settings.webdavEndpointURL = ts.URL + "/dav/"
	a.settings.webdavUsername = "alice"
	a.settings.webdavPassword = "webdav-roundtrip-secret"
	a.httpClient = ts.Client()
	jobs := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	runJob := func() {
		t.Helper()
		select {
		case fn := <-jobs:
			fn()
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the WebDAV sync completion")
		}
	}
	if err := a.saveAndActivateConfig(&model.Config{ID: "cloud-a", Title: "Cloud A", Type: model.ConfigTypeBlank}, true); err != nil {
		t.Fatal(err)
	}

	legacy := model.Channel{model.KeyName: "Legacy movie", model.KeyURL: "https://example.test/movie.mp4",
		model.KeyMediaMode: "vod", model.KeyVODPlot: strings.Repeat("界", 24<<10)}
	if _, err := st.ToggleFavorite(legacy); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordRecentlyPlayed("", legacy, 10); err != nil {
		t.Fatal(err)
	}
	if err := a.persistUIState(); err != nil {
		t.Fatal(err)
	}

	a.uploadWebDAVBackupAsync()
	runJob()
	if a.backupBusy {
		t.Fatal("upload busy state was not cleared")
	}
	if len(a.pendingToasts) != 1 || a.pendingToasts[0].Title != "已上传备份到 WebDAV 服务器" {
		t.Fatalf("toasts = %+v, want the upload success notice", a.pendingToasts)
	}
	mu.Lock()
	uploaded := append([]byte(nil), remote...)
	mu.Unlock()
	if !strings.Contains(string(uploaded), "cloud-a") {
		t.Fatalf("uploaded payload does not contain the exported config: %s", uploaded)
	}
	if !strings.Contains(string(uploaded), `"ui_state_v1"`) {
		t.Fatal("uploaded backup did not contain a UI settings record")
	}
	if strings.Contains(string(uploaded), "allowVolumeBoost") || strings.Contains(string(uploaded), "minimizeToTray") {
		t.Fatal("false preferences should be omitted from the backup")
	}

	// A config created after the upload must survive the merge pull.
	if err := a.saveAndActivateConfig(&model.Config{ID: "local-b", Title: "Local B", Type: model.ConfigTypeBlank}, true); err != nil {
		t.Fatal(err)
	}
	savedEndpoint := a.settings.webdavEndpointURL
	savedUser := a.settings.webdavUsername
	savedPass := a.settings.webdavPassword
	savedRemote := a.settings.webdavRemotePath
	a.settings.allowVolumeBoost, a.settings.minimizeToTray = true, true
	a.pullWebDAVMergeAsync()
	runJob()
	if a.backupBusy {
		t.Fatal("pull busy state was not cleared")
	}
	if a.settings.allowVolumeBoost || a.settings.minimizeToTray {
		t.Fatalf("WebDAV pull kept stale settings: allowVolumeBoost=%t, minimizeToTray=%t",
			a.settings.allowVolumeBoost, a.settings.minimizeToTray)
	}
	for _, id := range []string{"cloud-a", "local-b"} {
		if a.findConfigByID(id) == nil {
			t.Fatalf("config %q missing after merge pull; configs=%v", id, a.configs)
		}
	}
	if got, err := st.GetConfig("local-b"); err != nil || got == nil {
		t.Fatalf("merge pull removed the local-only config: %+v, err=%v", got, err)
	}
	// The pulled backup was exported without WebDAV fields; applying it must not erase the
	// device-local connection the user is currently using.
	if a.settings.webdavEndpointURL != savedEndpoint ||
		a.settings.webdavUsername != savedUser ||
		a.settings.webdavPassword != savedPass ||
		a.settings.webdavRemotePath != savedRemote {
		t.Fatalf("merge pull changed the device-local WebDAV settings: %+v", a.settings)
	}
}

func TestSettingsWebDAVLegacyConnectionSurvivesEPGDefaultsMigration(t *testing.T) {
	st := openMemoryStore(t)
	const raw = `{"epgDefaultURL":"https://epg.aptv.app/","epgBackupURL1":"https://epg.aptv.app/pp.xml.gz",
		"webdavEndpointURL":"https://dav.example.test/dav/","webdavUsername":"alice",
		"webdavPassword":"legacy-fixture","webdavRemotePath":"/nested/backup.json"}`
	if err := st.SetSetting(kvKeyUIState, raw); err != nil {
		t.Fatal(err)
	}
	a := newAppWithStore(st)
	want := webdavLocalSettings{
		EndpointURL: "https://dav.example.test/dav/",
		Username:    "alice",
		Password:    "legacy-fixture",
		RemotePath:  "nested/backup.json",
	}
	if got := readWebDAVLocalSettings(t, st); got != want || a.webdavLocalSnapshot() != want {
		t.Fatal("legacy WebDAV connection was not retained in memory and device-local settings")
	}
	persisted, ok, err := st.GetSetting(kvKeyUIState)
	if err != nil || !ok {
		t.Fatalf("read migrated UI state: present=%t err=%v", ok, err)
	}
	var prefs persistedSettingsDTO
	if err := json.Unmarshal([]byte(persisted), &prefs); err != nil {
		t.Fatal(err)
	}
	if prefs.EPGDefaultURL != defaultEPGPrimaryURL || prefs.EPGBackupURL1 != defaultEPGBackup1URL {
		t.Fatal("legacy EPG defaults were not rewritten")
	}
	if strings.Contains(persisted, "webdavPassword") {
		t.Fatal("rewritten UI state still contains legacy WebDAV credentials")
	}
}

func TestSettingsWebDAVSettingsStayDeviceLocal(t *testing.T) {
	const secret = "settings-webdav-secret"
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.webdavEndpointURL = "https://dav.example.test/dav/"
	a.settings.webdavUsername = "alice"
	a.settings.webdavPassword = secret
	// A leading slash is normalized at persistence time, not rejected.
	a.settings.webdavRemotePath = "/nested/backup.json"

	dtoJSON, err := json.Marshal(a.toPersistedSettings())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(dtoJSON), "webdav") || strings.Contains(string(dtoJSON), secret) {
		t.Fatalf("ui_state DTO still carries WebDAV fields: %s", dtoJSON)
	}

	a.flushWebDAVLocalPersist()
	local, ok, err := st.GetSetting(store.WebDAVLocalSettingKey)
	if err != nil || !ok {
		t.Fatalf("device-local WebDAV row missing: present=%t err=%v", ok, err)
	}
	if !strings.Contains(local, secret) || !strings.Contains(local, `"remotePath":"nested/backup.json"`) {
		t.Fatalf("device-local WebDAV row = %s", local)
	}
	if strings.Contains(local, "/nested/") {
		t.Fatalf("device-local remote path was not normalized: %s", local)
	}

	raw, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{secret, "webdavEndpointURL", "webdavPassword", store.WebDAVLocalSettingKey} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("backup export leaked %q: %s", leak, raw)
		}
	}

	// A second device has its own WebDAV connection. Importing this backup (replace mode
	// clears kv_settings) must neither erase nor overwrite it, and the reloaded app must
	// use the device-local value rather than anything from the backup.
	const otherDevice = `{"endpointURL":"https://other.example.test/dav/","username":"bob","Password":"device-pass","remotePath":"b.json"}`
	dst := openMemoryStore(t)
	if err := dst.SaveDeviceLocalSetting(store.WebDAVLocalSettingKey, otherDevice); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.ImportBackup(raw, store.BackupRestoreReplace); err != nil {
		t.Fatalf("ImportBackup rejected a backup without WebDAV fields: %v", err)
	}
	after, ok, err := dst.GetSetting(store.WebDAVLocalSettingKey)
	if err != nil || !ok || after != otherDevice {
		t.Fatalf("restore changed the device-local WebDAV connection: %q present=%t err=%v", after, ok, err)
	}
	reloaded := newAppWithStore(dst)
	if reloaded.settings.webdavEndpointURL != "https://other.example.test/dav/" ||
		reloaded.settings.webdavUsername != "bob" ||
		reloaded.settings.webdavPassword != "device-pass" {
		t.Fatalf("reloaded WebDAV settings = %+v", reloaded.settings)
	}
}

func readWebDAVLocalSettings(t *testing.T, st *store.Store) webdavLocalSettings {
	t.Helper()
	raw, ok, err := st.GetSetting(store.WebDAVLocalSettingKey)
	if err != nil || !ok {
		t.Fatalf("read WebDAV settings: present=%t, err=%v", ok, err)
	}
	var local webdavLocalSettings
	if err := json.Unmarshal([]byte(raw), &local); err != nil {
		t.Fatalf("decode WebDAV settings: %v", err)
	}
	return local
}

func focusWebDAVSettingsInput(t *testing.T, tt *ui.Tester, label string) {
	t.Helper()
	for attempts := 0; attempts < 96 && !tt.Focused(label); attempts++ {
		tt.Key(0, ui.KeyTab)
	}
	if !tt.Focused(label) {
		r, _ := tt.Find(label)
		t.Fatalf("WebDAV input %q did not receive focus, bounds=%+v", label, r)
	}
}

func TestSettingsWebDAVRemotePathKeepsTypedSlash(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	a.settings.webdavRemotePath = ""
	t.Cleanup(a.flushWebDAVLocalPersist)
	tt := newUITester(t, a.settingsWindowView, 1000, 1400)
	focusWebDAVSettingsInput(t, tt, "远程文件名")
	tt.Type("folder")
	tt.Type("/")
	tt.Frame()
	if got := a.settings.webdavRemotePath; got != "folder/" {
		t.Fatalf("live remote path = %q, want folder/", got)
	}
	if got := a.webdavLocalSnapshot().RemotePath; got != "folder" {
		t.Fatalf("snapshotted remote path = %q, want folder", got)
	}
	a.flushWebDAVLocalPersist()
	if got := readWebDAVLocalSettings(t, st).RemotePath; got != "folder" {
		t.Fatalf("stored remote path = %q, want folder", got)
	}
	tt.Type("sub")
	tt.Type("/")
	tt.Type("backup.json")
	const nested = "folder/sub/backup.json"
	if got := a.settings.webdavRemotePath; got != nested {
		t.Fatalf("live remote path = %q, want %q", got, nested)
	}
	a.flushWebDAVLocalPersist()
	if got := readWebDAVLocalSettings(t, st).RemotePath; got != nested {
		t.Fatalf("stored remote path = %q, want %q", got, nested)
	}
}

func TestSettingsWebDAVShutdownFlushesPendingEdit(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "settings.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	a := newApp()
	a.store = st
	a.settings.webdavUsername = "before-quit"
	a.scheduleWebDAVLocalPersist()
	a.webdavLocalMu.Lock()
	// Keep the edit pending through teardown, regardless of test machine speed.
	timer := a.webdavLocalTimer
	timer.Reset(time.Hour)
	a.webdavLocalMu.Unlock()
	t.Cleanup(func() { timer.Stop() })

	if err := runDesktopLifecycle(st, nil, func() {
		a.shutdown()
		a.webdavLocalMu.Lock()
		pending := a.webdavLocalTimer != nil
		a.webdavLocalMu.Unlock()
		if timer.Stop() || pending {
			t.Error("shutdown left the WebDAV debounce timer armed")
		}
		// The store is still open here, but shutdown has sealed its write tracker.
		a.settings.webdavUsername = "after-drain"
		a.flushWebDAVLocalPersist()
	}); err != nil {
		t.Fatal(err)
	}

	reopened, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if got := readWebDAVLocalSettings(t, reopened).Username; got != "before-quit" {
		t.Fatalf("WebDAV username after reopening = %q, want before-quit", got)
	}
}

func TestSettingsWebDAVDelayedWriteCannotOverwriteFlush(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.webdavUsername = "old-user"
	a.settings.webdavPassword = "old-secret"
	oldSnapshot := a.webdavLocalSnapshot()
	a.scheduleWebDAVLocalPersist()
	a.webdavLocalMu.Lock()
	oldGen := a.webdavLocalGen
	a.webdavLocalTimer.Stop()
	a.webdavLocalMu.Unlock()

	// Hold the callback with its captured snapshot until the newer flush commits.
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		close(started)
		<-release
		a.saveWebDAVLocalSettingsSnapshot(oldSnapshot, oldGen)
	}()
	<-started
	a.settings.webdavUsername = "new-user"
	a.settings.webdavPassword = "new-secret"
	a.flushWebDAVLocalPersist()
	close(release)
	<-done

	if got := readWebDAVLocalSettings(t, st); got.Username != "new-user" || got.Password != "new-secret" {
		t.Fatal("the delayed WebDAV write replaced the flushed credentials")
	}
}

func TestSettingsWebDAVEditsLeaveUIStateRevisionUnchanged(t *testing.T) {
	for _, mode := range []string{"synchronous", "debounced"} {
		t.Run(mode, func(t *testing.T) {
			st := openMemoryStore(t)
			a := newAppWithStore(st)
			a.settings.language = "简体中文"
			if mode == "debounced" {
				a.setWindowHooks(windowHooks{dispatch: func(fn func()) { fn() }})
			}
			if err := a.persistUIState(); err != nil {
				t.Fatal(err)
			}
			before := st.SettingsVersion()
			t.Cleanup(func() {
				a.flushWebDAVLocalPersist()
				_ = a.flushUIStatePersist(true)
			})
			tt := newUITester(t, a.settingsWindowView, 1000, 1400)
			for _, edit := range []struct{ label, value string }{
				{"服务器地址", "https://dav.example.test/"},
				{"用户名", "alice"},
				{"密码", "local-secret"},
			} {
				focusWebDAVSettingsInput(t, tt, edit.label)
				tt.Type(edit.value)
			}
			a.flushWebDAVLocalPersist()
			if err := a.flushUIStatePersist(false); err != nil {
				t.Fatal(err)
			}
			if got := readWebDAVLocalSettings(t, st); got.EndpointURL != "https://dav.example.test/" ||
				got.Username != "alice" || got.Password != "local-secret" {
				t.Fatal("WebDAV edits did not reach device-local storage")
			}
			if got := st.SettingsVersion(); got != before {
				t.Fatalf("UI state revision after WebDAV edits = %d, want %d", got, before)
			}
		})
	}
}

func TestSettingsWebDAVPullCancelsBeforeStoreWrite(t *testing.T) {
	src := openMemoryStore(t)
	if err := src.SaveConfig(&model.Config{ID: "remote-only", Title: "Remote", Type: model.ConfigTypeBlank}); err != nil {
		t.Fatal(err)
	}
	raw, err := src.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	dst := openMemoryStore(t)
	a := newAppWithStore(dst)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	accepted, _, importErr := a.runTrackedBackupImportBytes(ctx, dst, raw, store.BackupRestoreMerge)
	if !accepted {
		t.Fatal("import was not admitted to the tracked store-write window")
	}
	if !errors.Is(importErr, context.Canceled) {
		t.Fatalf("import error = %v, want context.Canceled", importErr)
	}
	if got, err := dst.GetConfig("remote-only"); err == nil && got != nil {
		t.Fatal("a cancelled WebDAV pull still wrote the remote config to the store")
	}
}

func TestSettingsOperationsContextLifecycle(t *testing.T) {
	a := newApp()
	first := a.settingsOperationsContext()
	if first.Err() != nil {
		t.Fatal("fresh settings context is already cancelled")
	}
	a.cancelSettingsOperations()
	if first.Err() == nil {
		t.Fatal("closing Settings did not cancel the in-flight operations context")
	}
	second := a.settingsOperationsContext()
	if second.Err() != nil {
		t.Fatal("reopening Settings reused a cancelled context")
	}
	if first == second {
		t.Fatal("reopened Settings reused the cancelled context instance")
	}
}

func TestSettingsWebDAVHTTPStatusErrorIsLocalized(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer ts.Close()
	err := store.TestWebDAVConnection(context.Background(), ts.Client(), store.WebDAVConfig{
		EndpointURL: ts.URL + "/dav/",
		RemotePath:  store.DefaultWebDAVRemotePath,
	})
	if err == nil {
		t.Fatal("expected an HTTP 503 error")
	}
	for _, tc := range []struct {
		lang string
		want string
	}{
		{"English", "HTTP 503"},
		{"简体中文", "HTTP 503"},
	} {
		got := webDAVErrorText(tc.lang, err)
		if !strings.Contains(got, tc.want) {
			t.Fatalf("%s WebDAV 503 text = %q, want it to mention %q", tc.lang, got, tc.want)
		}
		if strings.Contains(strings.ToLower(got), "invalid data") || strings.Contains(got, "备份文件") {
			t.Fatalf("%s WebDAV 503 text = %q, mistranslated as a backup data error", tc.lang, got)
		}
	}
	if got := localWebDAVExportErrorText("English"); strings.Contains(got, "disk full") || !strings.Contains(got, "local backup") {
		t.Fatalf("English local export text = %q", got)
	}
}

func TestWebDAVFieldsFitAndRemainEditableAtSettingsMinimum(t *testing.T) {
	for _, lang := range []string{"de", "ar"} {
		t.Run(lang, func(t *testing.T) {
			a := newApp()
			a.settings.language = lang
			tt := newUITester(t, func() {
				mountSettingsWebDAVPane(a)
			}, 700, 620)
			for _, field := range []struct {
				label string
				bound *string
				value string
			}{
				{"服务器地址", &a.settings.webdavEndpointURL, "https://example.test/dav/"},
				{"用户名", &a.settings.webdavUsername, "viewer"},
				{"密码", &a.settings.webdavPassword, "fixture-password"},
				{"远程文件名", &a.settings.webdavRemotePath, "sample.json"},
			} {
				label := i18n.T(lang, field.label)
				r, ok := tt.Find(label)
				if !ok || r.X < 0 || r.W <= 0 || r.X+r.W > 700 {
					t.Fatalf("%s is outside the Settings pane: %+v", label, r)
				}
				// The password visibility toggle is also a tab stop.
				for attempts := 0; attempts < 3 && !tt.Focused(label); attempts++ {
					tt.Key(0, ui.KeyTab)
				}
				if !tt.Focused(label) {
					t.Fatalf("input %q did not receive focus", label)
				}
				tt.Key(ui.Cmd, ui.KeyA)
				tt.Type(field.value)
				if *field.bound != field.value {
					t.Fatalf("%s could not be edited through the keyboard: value=%q", label, *field.bound)
				}
			}
		})
	}
}

func TestWebDAVActionsLocalizeInvalidProxy(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "ar"
	a.settings.useCustomProxy = true
	a.settings.customProxyAddr = "invalid proxy address"
	for i, action := range []func(){a.testWebDAVConnectionAsync, a.uploadWebDAVBackupAsync, a.pullWebDAVMergeAsync} {
		action()
		if len(a.pendingToasts) != i+1 {
			t.Fatalf("action %d did not publish exactly one error", i)
		}
		got := a.pendingToasts[i].Title
		if !strings.HasSuffix(got, i18n.T("ar", "代理配置无效")) || strings.Contains(got, "invalid proxy address") {
			t.Fatalf("action %d toast = %q", i, got)
		}
	}
}

func TestBackupPickerIgnoresCompletionAfterSettingsClose(t *testing.T) {
	a := newTestAppWithStore(t)
	path := filepath.Join(t.TempDir(), "fixture.json")
	if err := a.exportBackupToPath(path); err != nil {
		t.Fatal(err)
	}
	old := backupOpenDialog
	t.Cleanup(func() { backupOpenDialog = old })
	win := new(mygo.Window)
	jobs := make(chan func(), 4)
	a.setWindowHooks(windowHooks{
		settingsWin: func() *mygo.Window { return win },
		dispatch:    func(fn func()) { jobs <- fn },
	})
	backupOpenDialog = func(opts mygo.OpenDialogOptions) ([]string, error) {
		if opts.Parent == nil {
			return nil, errors.New("missing parent")
		}
		return []string{path}, nil
	}
	a.pickBackupForRestoreAsync(store.BackupRestoreReplace)
	takeUICompletion(t, jobs)()
	if !a.backupScopeOpen || a.backupBusy {
		t.Fatal("current Settings picker did not open the restore scope")
	}
	a.backupScopeOpen = false
	a.pickBackupForRestoreAsync(store.BackupRestoreReplace)
	complete := takeUICompletion(t, jobs)
	a.cancelSettingsOperations()
	win = nil
	complete()
	if a.backupBusy || a.backupScopeOpen || len(a.pendingToasts) != 0 {
		t.Fatal("stale Settings picker completion changed the UI")
	}
}

func TestBackupScopeClearsCompetingSettingsModals(t *testing.T) {
	for _, restore := range []bool{false, true} {
		a := newApp()
		a.settingsSubSheet = "translator"
		a.resetConfirmOpen = true
		a.backupReplaceConfirmOpen = true
		a.updateLogModalOpen = true
		a.faqModalOpen = true
		a.startShortcutRecording("player.toggle_mute")
		if restore {
			a.openBackupRestoreScope("selected.json", store.BackupRestoreReplace, store.BackupRestoreSummary{Configs: 1})
			if a.backupScopePendingPath != "selected.json" || !a.backupScopeSel.Configs {
				t.Fatal("restore scope lost the selected backup")
			}
		} else {
			a.openBackupExportScope()
		}
		if !a.backupScopeOpen || a.settingsConfirmationOpen() || a.settingsSubSheet != "" ||
			a.updateLogModalOpen || a.faqModalOpen || a.shortcutRecordingID != "" {
			t.Fatalf("backup scope stacked on competing Settings UI (restore=%t)", restore)
		}
	}
}

func TestSettingsWebDAVPendingFlushSkipsUnscheduledValues(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.webdavUsername = "saved-user"
	a.flushWebDAVLocalPersist()
	a.settings.webdavUsername = "unscheduled-user"
	a.flushPendingWebDAVLocalPersist()
	a.shutdown()
	if got := readWebDAVLocalSettings(t, st).Username; got != "saved-user" {
		t.Fatalf("flushing with no pending timer changed the stored username to %q", got)
	}
}

func TestBackupRestoreCancelsPreviewJobsWhenNetworkInputsChange(t *testing.T) {
	for name, sel := range map[string]store.BackupSelection{
		"configs":   {Configs: true},
		"proxies":   {UserProxies: true},
		"settings":  {Settings: true},
		"favorites": {Favorites: true},
	} {
		t.Run(name, func(t *testing.T) {
			a := &app{settings: defaultUISettings(), previewMgr: preview.NewManager("", "", 1, time.Second)}
			defer a.previewMgr.CancelAll()
			a.thumbBitmaps = map[string]*ui.Bitmap{"old": nil}
			started := make(chan struct{})
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				close(started)
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}
			a.previewMgr.RequestLatency(t.Context(), client, "old", "http://127.0.0.1/old", "", nil, nil)
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("pre-restore probe did not start")
			}

			a.applyRestoredBackupStateWithSelection(store.BackupRestoreMerge, sel, store.BackupRestoreSummary{})
			if sel.Favorites {
				if !a.previewMgr.LatencyPending("old") || len(a.thumbBitmaps) != 1 {
					t.Fatal("favorites-only restore disrupted existing previews")
				}
				a.previewMgr.CancelAll()
			} else if a.previewMgr.LatencyPending("old") || len(a.thumbBitmaps) != 0 || a.thumbBitmapGen == 0 {
				t.Fatal("pre-restore preview work or bitmap survived a change to its inputs")
			}
			waitPreviewRefreshTest(t, a)
		})
	}
}

// mountSettingsWebDAVPane mounts only the WebDAV card under a synthetic
// Settings window mount, so the card can be measured at any width without the
// rest of the Settings rail.
func mountSettingsWebDAVPane(a *app) {
	a.mountWindowUI(windowSettings, func(w *windowSignals) {
		st := newMountedSettingsState(a, w)
		ui.Current().Root().Direction(lobeLangDirection(a.settings.language))
		applyAPTVTheme(w, false)
		a.watchWindowUI(w, changeSettings|changeShortcuts|changeCatalog|changePlayerChrome, st.project)
		ui.DynamicOn(func() i18n.Lang {
			return i18n.ResolveLanguage(w.appearance.language.Get())
		}, func(i18n.Lang) {
			a.renderAPTVSettingsWebDAV(st)
		})
	})()
}

func newSettingsWebDAVTester(t *testing.T, a *app, width, height float32) *ui.Tester {
	t.Helper()
	return newUITester(t, func() { mountSettingsWebDAVPane(a) }, width, height)
}

// TestSettingsProxyEditConcurrentDeleteDoesNotResurrect reproduces CE#3:
// Opening Edit on a named proxy while an async DeleteUserProxyWithRevs commits
// between saveUserProxyForm's ListUserProxies check and its write transaction
// must never resurrect the deleted proxy in SQLite and must close the sheet cleanly.
func TestSettingsProxyEditConcurrentDeleteDoesNotResurrect(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	a.settingsCategoryID = "advanced"

	saved, err := st.SaveUserProxy(model.UserProxy{
		Name: "东京节点",
		Type: "SOCKS5",
		Host: "127.0.0.1",
		Port: "1080",
	})
	if err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	a.userProxies = []model.UserProxy{saved}

	tt := newUITester(t, a.settingsWindowView, 1080, 2400)
	tt.Frame()

	// Open the Edit sheet for the named proxy while the row is still visible.
	if err := tt.Click("编辑"); err != nil {
		t.Fatalf("Click 编辑: %v", err)
	}
	tt.Frame()
	if a.settingsSubSheet != "proxy" || a.proxyEditID != saved.ID {
		t.Fatalf("expected proxy edit sheet open for %q, got subSheet=%q editID=%q", saved.ID, a.settingsSubSheet, a.proxyEditID)
	}

	// Simulate the user modifying the port in the open Edit sheet while the async
	// deletion commits right between ListUserProxies() and the write transaction.
	a.proxyFormPort = "1081"
	a.testBeforeStoreWrite = func() {
		if _, delErr := st.DeleteUserProxyWithRevs(saved.ID); delErr != nil {
			t.Errorf("DeleteUserProxyWithRevs: %v", delErr)
		}
	}
	t.Cleanup(func() { a.testBeforeStoreWrite = nil })

	a.saveUserProxyForm()
	tt.Frame()

	rows, err := st.ListUserProxies()
	if err != nil {
		t.Fatalf("ListUserProxies: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("CE#3: stale proxy editor resurrected deleted proxy in SQLite: %+v", rows)
	}
	if len(a.userProxies) != 0 {
		t.Fatalf("CE#3: in-memory userProxies not refreshed after concurrent delete: %+v", a.userProxies)
	}
	if a.settingsSubSheet != "" || a.proxyEditID != "" {
		t.Fatalf("CE#3: proxy sheet did not close cleanly: subSheet=%q editID=%q", a.settingsSubSheet, a.proxyEditID)
	}
	if a.proxyFormErr != "" {
		t.Fatalf("expected clean close without form error, got %q", a.proxyFormErr)
	}
	for _, toast := range a.pendingToasts {
		if strings.Contains(toast.Title, "已保存命名代理") {
			t.Fatalf("CE#3: falsely reported saved notice %q for deleted proxy", toast.Title)
		}
	}
	for _, txt := range tt.Texts() {
		if strings.Contains(txt, "已保存命名代理") {
			t.Fatalf("CE#3: falsely rendered saved notice %q for deleted proxy", txt)
		}
	}
}

func BenchmarkSettingsNamedProxyBadgeUpdate(b *testing.B) {
	a := newApp()
	a.settings.language = "简体中文"
	a.settingsCategoryID = "advanced"
	proxies := make([]model.UserProxy, 40)
	for i := range proxies {
		proxies[i] = model.UserProxy{
			ID:   fmt.Sprintf("proxy-%02d", i),
			Name: fmt.Sprintf("Proxy Node %02d", i),
			Type: "SOCKS5",
			Host: "127.0.0.1",
			Port: strconv.Itoa(1080 + i),
			Seq:  int64(i),
		}
	}
	a.userProxies = proxies
	a.proxyTestResults = make(map[string]string, len(proxies))
	a.proxyTestErrors = make(map[string]bool, len(proxies))
	a.proxyTesting = make(map[string]bool, len(proxies))

	tt := newUITester(b, a.settingsWindowView, 1080, 2600)
	tt.Frame()

	targetID := proxies[len(proxies)/2].ID
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%2 == 0 {
			a.proxyTesting[targetID] = false
			a.proxyTestErrors[targetID] = false
			a.proxyTestResults[targetID] = "42 ms"
		} else {
			a.proxyTesting[targetID] = true
			a.proxyTestResults[targetID] = "测速中..."
		}
		a.publishUI(changeSettings)
		tt.Frame()
	}
}

func BenchmarkApplyDeletedProxy_20k(b *testing.B) {
	a := newApp()
	const n = 20000
	chs := make([]model.Channel, n)
	for i := range chs {
		chs[i] = model.Channel{
			model.KeyName:       fmt.Sprintf("Channel %05d", i),
			model.KeyURL:        fmt.Sprintf("https://example.test/ch/%05d.m3u8", i),
			model.KeyGroupTitle: fmt.Sprintf("Group %02d", i%30),
			model.KeyTvgID:      fmt.Sprintf("tvg-%05d", i),
			model.KeyTvgLogo:    fmt.Sprintf("https://img.example.test/%05d.png", i),
		}
	}
	cfg := &model.Config{
		ID:       "cfg-20k",
		Title:    "Big Playlist",
		Type:     model.ConfigTypeRemote,
		Channels: chs,
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	favs := make([]model.Favorite, 500)
	for i := range favs {
		favs[i] = model.Favorite{Key: fmt.Sprintf("fav-%03d", i), Channel: chs[i]}
	}
	a.favorites = favs

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		a.userProxies = []model.UserProxy{{ID: "proxy-unused", Name: "Unused", Type: "SOCKS5", Host: "127.0.0.1", Port: "1080"}}
		a.applyDeletedProxy("proxy-unused", nil, nil)
	}
}

func TestSettingsWindowVibrantRailAndSeam(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.settings.appearance = "跟随系统"
	a.settingsCategoryID = "language"

	tt := newUITester(t, a.settingsWindowView, 900, 620)
	tt.SetVibrancy(true)
	tt.Frame()

	// Empty space in the 214-DIP left rail (between nav list and bottom reset row).
	const railX, railY = 4, 520
	// Seam at x=214 vs detail pane left padding at x=220 (inside detail body).
	const seamX, detailX, seamY = 214, 220, 200

	img := tt.Image()
	if got := img.RGBAAt(railX, railY); got.A != 0 {
		t.Fatalf("vibrant 跟随系统: expected transparent rail pixel at (%d,%d), got %+v", railX, railY, got)
	}
	if seam, detail := img.RGBAAt(seamX, seamY), img.RGBAAt(detailX, seamY); seam != detail {
		t.Fatalf("vibrant 跟随系统: expected no opaque vertical divider at x=%d; seam=%+v detail=%+v", seamX, seam, detail)
	}

	// Measure vibrancy toggle binding cost before repeated language switches.
	measureVibrancyToggleBindings := func() int {
		before := tt.Stats().Bindings
		tt.SetVibrancy(false)
		tt.SetVibrancy(true)
		return tt.Stats().Bindings - before
	}
	baselineBindings := measureVibrancyToggleBindings()

	// Switching to forced light mode makes the rail opaque and reveals the 1-DIP hairline.
	a.settings.appearance = "浅色"
	a.publishUI(changeAppearance)
	tt.Frame()
	imgLight := tt.Image()
	if got := imgLight.RGBAAt(railX, railY); got.A != 255 {
		t.Fatalf("浅色: expected opaque rail pixel at (%d,%d), got %+v", railX, railY, got)
	}
	if seam, detail := imgLight.RGBAAt(seamX, seamY), imgLight.RGBAAt(detailX, seamY); seam.A != 255 || seam == detail {
		t.Fatalf("浅色: expected 1-DIP opaque hairline at x=%d distinct from detail bg; seam=%+v detail=%+v", seamX, seam, detail)
	}

	// Switching back to 跟随系统 restores translucency and removes the opaque seam.
	a.settings.appearance = "跟随系统"
	a.publishUI(changeAppearance)
	tt.Frame()
	imgBack := tt.Image()
	if got := imgBack.RGBAAt(railX, railY); got.A != 0 {
		t.Fatalf("restored 跟随系统: expected transparent rail pixel at (%d,%d), got %+v", railX, railY, got)
	}
	if seam, detail := imgBack.RGBAAt(seamX, seamY), imgBack.RGBAAt(detailX, seamY); seam != detail {
		t.Fatalf("restored 跟随系统: expected no opaque vertical divider at x=%d; seam=%+v detail=%+v", seamX, seam, detail)
	}

	// Switching language multiple times must not stack root style layers or break vibrancy.
	for _, lang := range []string{"English", "简体中文", "English", "简体中文", "English", "简体中文"} {
		a.settings.language = lang
		a.publishUI(changeAppearance)
		tt.Frame()
	}
	imgAfterLang := tt.Image()
	if got := imgAfterLang.RGBAAt(railX, railY); got.A != 0 {
		t.Fatalf("after language switches: expected transparent rail pixel at (%d,%d), got %+v", railX, railY, got)
	}
	if seam, detail := imgAfterLang.RGBAAt(seamX, seamY), imgAfterLang.RGBAAt(detailX, seamY); seam != detail {
		t.Fatalf("after language switches: expected no opaque vertical divider at x=%d; seam=%+v detail=%+v", seamX, seam, detail)
	}
	afterLangBindings := measureVibrancyToggleBindings()
	if afterLangBindings > baselineBindings {
		t.Fatalf("root style layers accumulated across language switches: bindings delta grew from %d to %d", baselineBindings, afterLangBindings)
	}
	// Structural check: c.Root().Style must live in mountSettings (once per window mount)
	// and never inside buildSettingsWindow (which rebuilds inside ui.DynamicOn on language flips).
	if got := countFuncCallPattern(t, "settings_page.go", "mountSettings", "Root", "Style"); got != 1 {
		t.Fatalf("mountSettings Root().Style call count = %d, want 1", got)
	}
	if got := countFuncCallPattern(t, "settings_page.go", "buildSettingsWindow", "Root", "Style"); got != 0 {
		t.Fatalf("buildSettingsWindow Root().Style call count = %d, want 0 (must not append root layers per language switch)", got)
	}
}

// countFuncCallPattern counts calls matching either `<ident>(...)` (when method == "")
// or `<recv>.<target>().<method>(...)` inside the named function declaration of file.
func countFuncCallPattern(t *testing.T, file, funcName, target, method string) int {
	t.Helper()
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, file, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	var fnBody *ast.BlockStmt
	for _, decl := range parsed.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == funcName {
			fnBody = fn.Body
			break
		}
	}
	if fnBody == nil {
		t.Fatalf("function %s not found in %s", funcName, file)
	}
	count := 0
	ast.Inspect(fnBody, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if method == "" {
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == target {
				count++
			}
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != method {
			return true
		}
		innerCall, ok := sel.X.(*ast.CallExpr)
		if !ok {
			return true
		}
		innerSel, ok := innerCall.Fun.(*ast.SelectorExpr)
		if ok && innerSel.Sel.Name == target {
			count++
		}
		return true
	})
	return count
}

func TestStandaloneModalThemeAndNoDuplicateThemeWatches(t *testing.T) {
	assertStandaloneModalThemes := func(t *testing.T, name string, view func(*app) func()) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			a := newApp()
			a.settings.language = "简体中文"
			a.settings.appearance = "浅色"
			tt := newUITester(t, view(a), 640, 480)
			tt.Frame()
			lightPx := tt.Image().RGBAAt(4, 4)
			if lightPx.A != 255 {
				t.Fatalf("%s light: expected opaque root background at (4,4), got %+v", name, lightPx)
			}

			a.settings.appearance = "深色"
			a.publishUI(changeAppearance)
			tt.Frame()
			darkPx := tt.Image().RGBAAt(4, 4)
			if darkPx.A != 255 {
				t.Fatalf("%s dark: expected opaque root background at (4,4), got %+v", name, darkPx)
			}
			lightLum := int(lightPx.R) + int(lightPx.G) + int(lightPx.B)
			darkLum := int(darkPx.R) + int(darkPx.G) + int(darkPx.B)
			if darkLum >= lightLum {
				t.Fatalf("%s: expected dark root background to be darker than light; light=%+v dark=%+v", name, lightPx, darkPx)
			}
		})
	}

	assertStandaloneModalThemes(t, "share_link_modal", func(a *app) func() { return a.renderShareLinkModal })
	assertStandaloneModalThemes(t, "standalone_add_config_modal", func(a *app) func() { return a.renderAddConfigModal })
	assertStandaloneModalThemes(t, "config_form_window", func(a *app) func() { return a.configFormWindowView })

	t.Run("standalone_roots_explicit_and_no_duplicate_applyAPTVTheme", func(t *testing.T) {
		if got := countFuncCallPattern(t, "split_window.go", "watchSplitWindowUI", "applyAPTVTheme", ""); got != 0 {
			t.Fatalf("watchSplitWindowUI applyAPTVTheme call count = %d, want 0 (leaks 2 watches per appearance change)", got)
		}
		if got := countFuncCallPattern(t, "split_window.go", "mountSplit", "applyAPTVTheme", ""); got != 1 {
			t.Fatalf("mountSplit applyAPTVTheme call count = %d, want 1", got)
		}
		if got := countFuncCallPattern(t, "config_modals.go", "initModalFormHost", "applyAPTVTheme", ""); got != 0 {
			t.Fatalf("initModalFormHost applyAPTVTheme call count = %d, want 0 (doubles watches on mainWin)", got)
		}
		if got := countFuncCallPattern(t, "config_modals.go", "standaloneModalWindow", "applyAPTVTheme", ""); got != 1 {
			t.Fatalf("standaloneModalWindow applyAPTVTheme call count = %d, want 1", got)
		}
		if got := countFuncCallPattern(t, "config_modals.go", "standaloneModalWindow", "Root", "Style"); got != 1 {
			t.Fatalf("standaloneModalWindow Root().Style call count = %d, want 1", got)
		}
		if got := countFuncCallPattern(t, "config_modals.go", "mountConfigForm", "applyAPTVTheme", ""); got != 1 {
			t.Fatalf("mountConfigForm applyAPTVTheme call count = %d, want 1", got)
		}
		if got := countFuncCallPattern(t, "config_modals.go", "mountConfigForm", "Root", "Style"); got != 1 {
			t.Fatalf("mountConfigForm Root().Style call count = %d, want 1", got)
		}
		if got := countFuncCallPattern(t, "share_link_ui.go", "renderShareLinkModal", "applyAPTVTheme", ""); got != 1 {
			t.Fatalf("renderShareLinkModal applyAPTVTheme call count = %d, want 1", got)
		}
		if got := countFuncCallPattern(t, "share_link_ui.go", "renderShareLinkModal", "Root", "Style"); got != 1 {
			t.Fatalf("renderShareLinkModal Root().Style call count = %d, want 1", got)
		}
	})

	t.Run("split_window_no_duplicate_theme_watches", func(t *testing.T) {
		a := newApp()
		a.settings.language = "简体中文"
		a.settings.appearance = "浅色"
		tt := newUITester(t, a.splitWindowView, 800, 500)
		tt.Frame()

		toggle := func(appearance string) int {
			before := tt.Stats().Bindings
			a.settings.appearance = appearance
			a.publishUI(changeAppearance)
			tt.Frame()
			return tt.Stats().Bindings - before
		}
		// Warm up one transition, then verify repeated appearance events stay O(1).
		_ = toggle("深色")
		first := toggle("浅色")
		for i := 0; i < 8; i++ {
			if i%2 == 0 {
				_ = toggle("深色")
			} else {
				_ = toggle("浅色")
			}
		}
		_ = toggle("深色")
		later := toggle("浅色")
		if later > first {
			t.Fatalf("split window leaked theme watches across appearance changes: first=%d later=%d", first, later)
		}
	})

	t.Run("main_window_modal_host_themes_without_leak", func(t *testing.T) {
		a := newApp()
		a.settings.language = "简体中文"
		a.settings.appearance = "浅色"
		tt := newUITester(t, a.view, 900, 620)
		tt.Frame()

		toggle := func(appearance string) int {
			before := tt.Stats().Bindings
			a.settings.appearance = appearance
			a.publishUI(changeAppearance)
			tt.Frame()
			return tt.Stats().Bindings - before
		}
		_ = toggle("深色")
		first := toggle("浅色")
		for i := 0; i < 6; i++ {
			if i%2 == 0 {
				_ = toggle("深色")
			} else {
				_ = toggle("浅色")
			}
		}
		// End on 深色 before sampling later so both first and later measure a real 深色 -> 浅色 flip.
		_ = toggle("深色")
		later := toggle("浅色")
		if later > first {
			t.Fatalf("main window leaked watches across appearance changes: first=%d later=%d", first, later)
		}
	})
}

func TestBackupRestoreRejectsMutatedFileAfterPreviewTOCTOU(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode store.BackupRestoreMode
		lang string
		want string
	}{
		{
			name: "merge_zh",
			mode: store.BackupRestoreMerge,
			lang: "简体中文",
			want: "备份文件在预览后已发生变化，请重新选择",
		},
		{
			name: "replace_en",
			mode: store.BackupRestoreReplace,
			lang: "English",
			want: "The backup file changed after preview; please select it again.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Build a valid preview backup and a distinct tampered backup.
			previewSrc := newTestAppWithStore(t)
			if err := previewSrc.saveAndActivateConfig(&model.Config{
				ID:    "preview-cfg",
				Title: "Previewed Config",
				Type:  model.ConfigTypeBlank,
			}, true); err != nil {
				t.Fatal(err)
			}
			backupPath := filepath.Join(t.TempDir(), "backup.json")
			if err := previewSrc.exportBackupToPath(backupPath); err != nil {
				t.Fatal(err)
			}
			previewBytes, err := os.ReadFile(backupPath)
			if err != nil {
				t.Fatal(err)
			}

			tamperedSrc := newTestAppWithStore(t)
			if err := tamperedSrc.saveAndActivateConfig(&model.Config{
				ID:    "tampered-cfg",
				Title: "Tampered Config",
				Type:  model.ConfigTypeBlank,
			}, true); err != nil {
				t.Fatal(err)
			}
			tamperedPath := filepath.Join(t.TempDir(), "tampered.json")
			if err := tamperedSrc.exportBackupToPath(tamperedPath); err != nil {
				t.Fatal(err)
			}
			tamperedBytes, err := os.ReadFile(tamperedPath)
			if err != nil {
				t.Fatal(err)
			}

			// Target app holds existing data in SQLite that must remain untouched if backupPath mutates after preview.
			a := newTestAppWithStore(t)
			a.settings.language = tc.lang
			if err := a.saveAndActivateConfig(&model.Config{
				ID:    "orig-cfg",
				Title: "Original Untouched Config",
				Type:  model.ConfigTypeBlank,
			}, true); err != nil {
				t.Fatal(err)
			}
			epochBefore := a.storeEpoch.Load()

			oldDialog := backupOpenDialog
			t.Cleanup(func() { backupOpenDialog = oldDialog })
			win := new(mygo.Window)
			jobs := make(chan func(), 8)
			a.setWindowHooks(windowHooks{
				settingsWin: func() *mygo.Window { return win },
				dispatch:    func(fn func()) { jobs <- fn },
			})
			backupOpenDialog = func(opts mygo.OpenDialogOptions) ([]string, error) {
				return []string{backupPath}, nil
			}

			// Step 1: Preview file in picker.
			a.pickBackupForRestoreAsync(tc.mode)
			takeUICompletion(t, jobs)()
			for len(jobs) > 0 {
				(<-jobs)()
			}
			if !a.backupScopeOpen || !a.backupScopeHasSHA256 || a.backupScopePendingSHA256 != sha256.Sum256(previewBytes) {
				t.Fatalf("picker did not record preview SHA-256 digest: open=%v has=%v", a.backupScopeOpen, a.backupScopeHasSHA256)
			}

			// Step 2: Mutate the file on disk AFTER preview and BEFORE confirm!
			if err := os.WriteFile(backupPath, tamperedBytes, 0o600); err != nil {
				t.Fatal(err)
			}

			// Step 3: Confirm restore through the Settings UI modal(s).
			tt := newUITester(t, a.settingsWindowView, 860, 680)
			tt.Frame()
			confirmScopeLabel := i18n.T(tc.lang, "继续")
			if err := tt.Click(confirmScopeLabel); err != nil {
				t.Fatalf("click %q: %v (texts=%q)", confirmScopeLabel, err, tt.Texts())
			}
			tt.Frame()
			if tc.mode == store.BackupRestoreReplace {
				replaceConfirm := i18n.T(tc.lang, "确认覆盖还原")
				if err := tt.Click(replaceConfirm); err != nil {
					t.Fatalf("click %q: %v (texts=%q)", replaceConfirm, err, tt.Texts())
				}
				tt.Frame()
			}
			// Pending digest must be cleared from app state once confirmation dispatches the worker.
			if a.backupScopeHasSHA256 || a.backupScopePendingSHA256 != ([32]byte{}) {
				t.Fatal("pending backup SHA-256 was not cleared after confirmation")
			}

			takeUICompletion(t, jobs)()
			for len(jobs) > 0 {
				(<-jobs)()
			}

			if a.backupBusy {
				t.Fatal("backupBusy remained true after TOCTOU rejection")
			}
			if a.storeEpoch.Load() != epochBefore {
				t.Fatalf("storeEpoch changed from %d to %d despite TOCTOU rejection", epochBefore, a.storeEpoch.Load())
			}
			rows, err := a.store.ListConfigSummaries()
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].ID != "orig-cfg" {
				t.Fatalf("SQLite was modified despite TOCTOU mismatch: rows=%+v", rows)
			}
			if len(a.pendingToasts) == 0 || !strings.Contains(a.pendingToasts[len(a.pendingToasts)-1].Title, tc.want) {
				t.Fatalf("expected localized TOCTOU error %q in pendingToasts=%+v", tc.want, a.pendingToasts)
			}
		})
	}
}

func TestBackupScopeEscapeClearsPendingPathAndSHA256(t *testing.T) {
	previewSrc := newTestAppWithStore(t)
	if err := previewSrc.saveAndActivateConfig(&model.Config{
		ID:    "preview-cfg",
		Title: "Preview Config",
		Type:  model.ConfigTypeBlank,
	}, true); err != nil {
		t.Fatal(err)
	}
	backupPath := filepath.Join(t.TempDir(), "escape-preview.json")
	if err := previewSrc.exportBackupToPath(backupPath); err != nil {
		t.Fatal(err)
	}
	previewBytes, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	wantDigest := sha256.Sum256(previewBytes)

	for _, mode := range []store.BackupRestoreMode{store.BackupRestoreMerge, store.BackupRestoreReplace} {
		t.Run(string(mode), func(t *testing.T) {
			a := newTestAppWithStore(t)
			a.settings.language = "简体中文"

			oldDialog := backupOpenDialog
			t.Cleanup(func() { backupOpenDialog = oldDialog })
			win := new(mygo.Window)
			jobs := make(chan func(), 8)
			a.setWindowHooks(windowHooks{
				settingsWin: func() *mygo.Window { return win },
				dispatch:    func(fn func()) { jobs <- fn },
			})
			backupOpenDialog = func(opts mygo.OpenDialogOptions) ([]string, error) {
				return []string{backupPath}, nil
			}

			a.pickBackupForRestoreAsync(mode)
			takeUICompletion(t, jobs)()
			for len(jobs) > 0 {
				(<-jobs)()
			}
			if !a.backupScopeOpen || a.backupScopePendingPath != backupPath || !a.backupScopeHasCounts ||
				!a.backupScopeHasSHA256 || a.backupScopePendingSHA256 != wantDigest {
				t.Fatalf("picker did not seed pending restore state: open=%v path=%q hasCounts=%v hasSHA256=%v",
					a.backupScopeOpen, a.backupScopePendingPath, a.backupScopeHasCounts, a.backupScopeHasSHA256)
			}

			tt := newUITester(t, a.settingsWindowView, 860, 680)
			tt.Frame()
			tt.Key(0, ui.KeyEscape)
			tt.Frame()

			if a.backupScopeOpen || a.backupScopeAction != "" {
				t.Fatalf("Escape left backup scope modal state active: open=%v action=%q", a.backupScopeOpen, a.backupScopeAction)
			}
			if a.backupScopePendingPath != "" || a.backupScopePendingMode != "" {
				t.Fatalf("Escape retained pending restore path/mode: path=%q mode=%q", a.backupScopePendingPath, a.backupScopePendingMode)
			}
			if a.backupScopeHasCounts || a.backupScopeCounts != (store.BackupRestoreSummary{}) {
				t.Fatalf("Escape retained pending backup counts: hasCounts=%v counts=%+v", a.backupScopeHasCounts, a.backupScopeCounts)
			}
			if a.backupScopeHasSHA256 || a.backupScopePendingSHA256 != ([32]byte{}) {
				t.Fatalf("Escape retained pending backup SHA-256 digest: hasSHA256=%v digest=%x", a.backupScopeHasSHA256, a.backupScopePendingSHA256)
			}
		})
	}
}

func TestDLNAReceiverRowStacksTitleAndDescriptionVertically(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.settingsCategoryID = "advanced"

	tt := newUITester(t, a.settingsWindowView, 820, 1600)
	tt.Frame()

	rowBtn, ok := tt.AccessByRole(ui.RoleButton, "本机投屏接收")
	if !ok {
		t.Fatal("missing DLNA receiver label button in Advanced settings")
	}
	// A two-line vertical label button (title 13.5px + gap 2px + subtitle 11.5px) must be
	// taller than a single horizontal line (~18-20px) and left-aligned with other toggle rows.
	if rowBtn.Bounds.H < 30 {
		t.Fatalf("DLNA receiver label button height = %.1f, want >= 30 (stacked title + description)", rowBtn.Bounds.H)
	}
	refBtn, ok := tt.AccessByRole(ui.RoleButton, "系统 HTTP 代理")
	if !ok {
		t.Fatal("missing reference toggle row 系统 HTTP 代理")
	}
	diffX := rowBtn.Bounds.X - refBtn.Bounds.X
	if diffX < -2 || diffX > 2 {
		t.Fatalf("DLNA receiver button X = %.1f, want aligned with reference toggle row X = %.1f", rowBtn.Bounds.X, refBtn.Bounds.X)
	}
}

func TestBackupScopeModalShowsAllEightExportRowsWithoutClipping(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	a.openBackupExportScope()

	// Windows 11 200% DPI work area height (656 DIPs) clamps Settings to 820x656.
	tt := newUITester(t, a.settingsWindowView, 820, 656)
	tt.Frame()

	firstRow, ok := tt.AccessByRole(ui.RoleButton, "配置源")
	if !ok {
		t.Fatal("missing first backup scope row 配置源")
	}
	lastRow, ok := tt.AccessByRole(ui.RoleButton, "网页书签")
	if !ok {
		t.Fatal("missing 8th backup scope row 网页书签")
	}
	cancelBtn, ok := tt.AccessByRole(ui.RoleButton, "取消")
	if !ok {
		t.Fatal("missing footer 取消 button")
	}
	if firstRow.Bounds.H < 14 || lastRow.Bounds.H < 14 {
		t.Fatalf("unexpected row heights: first=%.1f last=%.1f", firstRow.Bounds.H, lastRow.Bounds.H)
	}
	// The 8th row must sit completely above the modal action footer without being clipped in half.
	if lastRow.Bounds.Y+lastRow.Bounds.H > cancelBtn.Bounds.Y-4 {
		t.Fatalf("8th backup scope row bottom (%.1f) clips into footer (Y=%.1f)", lastRow.Bounds.Y+lastRow.Bounds.H, cancelBtn.Bounds.Y)
	}
	if lastRow.Bounds.Y+lastRow.Bounds.H > 656 {
		t.Fatalf("8th backup scope row overflows 656px viewport: bottom=%.1f", lastRow.Bounds.Y+lastRow.Bounds.H)
	}
}

func TestProp_BackupRestoreTOCTOUAndEscapeClear(t *testing.T) {
	rng := rand.New(rand.NewPCG(20260417, 8080))
	tmpDir := t.TempDir()

	src := newTestAppWithStore(t)
	src.settings.language = "简体中文"
	src.settings.customUserAgent = "BackupSourceUA/2.0"
	if err := src.persistUIState(); err != nil {
		t.Fatalf("src persistUIState: %v", err)
	}
	if _, err := src.store.SaveUserProxy(model.UserProxy{
		ID: "proxy-src", Name: "Source Proxy", Type: "HTTP", Host: "127.0.0.1", Port: "8080",
	}); err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	if _, err := src.store.ToggleFavorite(model.Channel{
		model.KeyName: "Src Fav", model.KeyURL: "http://127.0.0.1/src-fav.ts", model.KeyGroupTitle: "News",
	}); err != nil {
		t.Fatalf("ToggleFavorite: %v", err)
	}

	dst := newTestAppWithStore(t)
	dst.settings.language = "简体中文"
	dst.settings.customUserAgent = "BaselineUA/1.0"
	if err := dst.persistUIState(); err != nil {
		t.Fatalf("dst persistUIState: %v", err)
	}
	if err := dst.saveAndActivateConfig(&model.Config{
		ID: "cfg-baseline", Title: "Baseline Config", Type: model.ConfigTypeBlank,
		Channels: []model.Channel{{model.KeyName: "Base Ch", model.KeyURL: "http://127.0.0.1/base.ts"}},
	}, true); err != nil {
		t.Fatalf("dst saveAndActivateConfig: %v", err)
	}
	if _, err := dst.store.ToggleFavorite(model.Channel{
		model.KeyName: "Base Fav", model.KeyURL: "http://127.0.0.1/base-fav.ts", model.KeyGroupTitle: "Base",
	}); err != nil {
		t.Fatalf("dst ToggleFavorite: %v", err)
	}

	const trials = 50
	for trial := range trials {
		trialCfgID := fmt.Sprintf("cfg-trial-%02d", trial)
		if err := src.saveAndActivateConfig(&model.Config{
			ID: trialCfgID, Title: fmt.Sprintf("Trial %02d", trial), Type: model.ConfigTypeBlank,
			Channels: []model.Channel{{
				model.KeyName: fmt.Sprintf("Trial Ch %02d", trial),
				model.KeyURL:  fmt.Sprintf("http://127.0.0.1/trial-%02d.ts", trial),
			}},
		}, true); err != nil {
			t.Fatalf("trial %d saveAndActivateConfig: %v", trial, err)
		}

		sel := store.BackupSelection{
			Configs:            rng.IntN(2) == 1,
			Favorites:          rng.IntN(2) == 1,
			UserProxies:        rng.IntN(2) == 1,
			Settings:           rng.IntN(2) == 1,
			FusionCalibrations: rng.IntN(2) == 1,
			RecentlyPlayed:     rng.IntN(2) == 1,
			PlaybackProgress:   rng.IntN(2) == 1,
			BrowserBookmarks:   rng.IntN(2) == 1,
		}
		if !sel.Any() {
			sel.Configs = true
		}

		backupPath := filepath.Join(tmpDir, fmt.Sprintf("toctou-%02d.json", trial))
		if err := src.exportBackupToPathWithSelection(backupPath, sel); err != nil {
			t.Fatalf("trial %d exportBackupToPathWithSelection: %v", trial, err)
		}

		raw, err := readBackupFile(backupPath)
		if err != nil {
			t.Fatalf("trial %d readBackupFile: %v", trial, err)
		}
		expectedDigest := sha256.Sum256(raw)
		if _, err := store.InspectBackupSummary(raw); err != nil {
			t.Fatalf("trial %d InspectBackupSummary: %v", trial, err)
		}

		// Mutate a random byte in the previewed backup file before commit.
		mutated := append([]byte(nil), raw...)
		pos := rng.IntN(len(mutated))
		mutated[pos] ^= byte(1 + rng.IntN(255))
		if err := os.WriteFile(backupPath, mutated, 0o600); err != nil {
			t.Fatalf("trial %d WriteFile mutated: %v", trial, err)
		}

		mode := store.BackupRestoreMerge
		if rng.IntN(2) == 1 {
			mode = store.BackupRestoreReplace
		}
		beforeEpoch := dst.storeEpoch.Load()
		accepted, _, readErr, importErr := dst.runTrackedBackupImportWithSelection(dst.store, backupPath, mode, sel, expectedDigest)
		if !accepted {
			t.Fatalf("trial %d: expected tracked import to run", trial)
		}
		if readErr != nil {
			t.Fatalf("trial %d: readErr = %v, want nil (mutated file is still readable)", trial, readErr)
		}
		if !errors.Is(importErr, errBackupFileChangedAfterPreview) {
			t.Fatalf("trial %d (pos=%d mode=%s): err = %v, want errBackupFileChangedAfterPreview", trial, pos, mode, importErr)
		}
		if gotEpoch := dst.storeEpoch.Load(); gotEpoch != beforeEpoch {
			t.Fatalf("trial %d: storeEpoch advanced from %d to %d despite TOCTOU rejection", trial, beforeEpoch, gotEpoch)
		}
		if dst.storeRestorePending.Load() {
			t.Fatalf("trial %d: storeRestorePending stuck true after TOCTOU rejection", trial)
		}
		dst.uiPersistMu.Lock()
		suspended := dst.uiPersistSuspend
		dst.uiPersistMu.Unlock()
		if suspended != 0 {
			t.Fatalf("trial %d: uiPersistSuspend = %d after TOCTOU rejection, want 0", trial, suspended)
		}
	}

	// Verify baseline store data remained 100% untouched across all 50 TOCTOU attempts.
	cfgs, err := dst.store.ListConfigs()
	if err != nil {
		t.Fatalf("dst ListConfigs: %v", err)
	}
	if len(cfgs) != 1 || cfgs[0].ID != "cfg-baseline" {
		t.Fatalf("dst configs modified by TOCTOU attempts: got %d configs", len(cfgs))
	}
	favs, err := dst.store.ListFavorites()
	if err != nil {
		t.Fatalf("dst ListFavorites: %v", err)
	}
	if len(favs) != 1 || favs[0].Channel.Name() != "Base Fav" {
		t.Fatalf("dst favorites modified by TOCTOU attempts: got %+v", favs)
	}

	// Escape on the backup scope modal must clear pending path, mode, counts, and SHA-256 digest.
	t.Run("EscapeClearsPendingPathAndSHA256", func(t *testing.T) {
		validPath := filepath.Join(tmpDir, "escape-valid.json")
		if err := src.exportBackupToPathWithSelection(validPath, store.AllBackupSections()); err != nil {
			t.Fatalf("exportBackupToPathWithSelection: %v", err)
		}
		validRaw, err := os.ReadFile(validPath)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		wantDigest := sha256.Sum256(validRaw)
		for _, mode := range []store.BackupRestoreMode{store.BackupRestoreMerge, store.BackupRestoreReplace} {
			a := newTestAppWithStore(t)
			a.settings.language = "简体中文"
			oldDialog := backupOpenDialog
			t.Cleanup(func() { backupOpenDialog = oldDialog })
			win := new(mygo.Window)
			jobs := make(chan func(), 8)
			a.setWindowHooks(windowHooks{
				settingsWin: func() *mygo.Window { return win },
				dispatch:    func(fn func()) { jobs <- fn },
			})
			backupOpenDialog = func(mygo.OpenDialogOptions) ([]string, error) {
				return []string{validPath}, nil
			}
			a.pickBackupForRestoreAsync(mode)
			takeUICompletion(t, jobs)()
			for len(jobs) > 0 {
				(<-jobs)()
			}
			if !a.backupScopeOpen || a.backupScopePendingPath != validPath || !a.backupScopeHasSHA256 || a.backupScopePendingSHA256 != wantDigest {
				t.Fatalf("mode=%s: pending state not seeded before Escape", mode)
			}
			tt := newUITester(t, a.settingsWindowView, 860, 680)
			tt.Frame()
			tt.Key(0, ui.KeyEscape)
			tt.Frame()
			if a.backupScopeOpen || a.backupScopeAction != "" ||
				a.backupScopePendingPath != "" || a.backupScopePendingMode != "" ||
				a.backupScopeHasSHA256 || a.backupScopePendingSHA256 != ([32]byte{}) ||
				a.backupScopeHasCounts || a.backupScopeCounts != (store.BackupRestoreSummary{}) {
				t.Fatalf("mode=%s: Escape left pending restore state: open=%v path=%q hasSHA=%v",
					mode, a.backupScopeOpen, a.backupScopePendingPath, a.backupScopeHasSHA256)
			}
		}
	})
}

func TestSettingsProxyMutationsInvalidateSystemProxyCache(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"
	w := &windowSignals{alive: true}
	w.appearance.resolvedLang = ui.NewSignal(i18n.LangZhHans)
	st := newMountedSettingsState(a, w)

	seedCache := func() uint64 {
		ex := a.playerExtra()
		ex.sysProxyMu.Lock()
		if ex.sysProxyCache == nil {
			ex.sysProxyCache = make(map[string]nativeSysProxyCacheEntry)
		}
		ex.sysProxyCache["http://example.com"] = nativeSysProxyCacheEntry{useProxy: true, expiresAt: time.Now().Add(time.Minute), envVer: a.currentPlayerNetEnvVersion()}
		ex.sysProxyMu.Unlock()
		return ex.netEnvVersion.Load()
	}
	assertInvalidated := func(label string, prevVer uint64) {
		t.Helper()
		ex := a.playerExtra()
		if got := ex.netEnvVersion.Load(); got <= prevVer {
			t.Fatalf("%s: netEnvVersion did not increment (prev=%d got=%d)", label, prevVer, got)
		}
		ex.sysProxyMu.Lock()
		n := len(ex.sysProxyCache)
		ex.sysProxyMu.Unlock()
		if n != 0 {
			t.Fatalf("%s: sysProxyCache not cleared (len=%d)", label, n)
		}
	}

	// 1. System proxy toggle
	v := seedCache()
	a.settingsCommit(st, func() { a.settings.useSystemHTTPProxy = !a.settings.useSystemHTTPProxy })
	assertInvalidated("useSystemHTTPProxy toggle", v)

	// 2. Custom proxy enable + custom proxy URL draft + custom proxy type
	v = seedCache()
	a.settingsCommit(st, func() { a.settings.useCustomProxy = true })
	assertInvalidated("useCustomProxy toggle", v)

	v = seedCache()
	st.customProxyAddr.Set("127.0.0.1:7890")
	st.applyCustomProxyAddrDraft()
	assertInvalidated("applyCustomProxyAddrDraft", v)

	v = seedCache()
	nextProxyType := "HTTP"
	if a.settings.customProxyType == nextProxyType {
		nextProxyType = "SOCKS5"
	}
	a.settingsCommit(st, func() { a.settings.customProxyType = nextProxyType })
	assertInvalidated("customProxyType change", v)

	// 3. Named user proxy add, select, edit, delete
	v = seedCache()
	a.proxyFormName, a.proxyFormType, a.proxyFormHost, a.proxyFormPort = "HK", "HTTP", "127.0.0.1", "9090"
	a.saveUserProxyForm()
	assertInvalidated("saveUserProxyForm add", v)
	if len(a.userProxies) == 0 {
		t.Fatal("expected named proxy to be saved")
	}
	pid := a.userProxies[0].ID

	v = seedCache()
	a.settingsCommit(st, func() {
		a.settings.selectProxyID = pid
		a.settings.useCustomProxy = true
		a.applySelectProxySetting()
	})
	assertInvalidated("selectProxyID / applySelectProxySetting", v)

	v = seedCache()
	a.proxyEditID = pid
	a.proxyFormName, a.proxyFormType, a.proxyFormHost, a.proxyFormPort = "HK-2", "SOCKS5", "127.0.0.1", "9091"
	a.saveUserProxyForm()
	assertInvalidated("saveUserProxyForm edit", v)

	v = seedCache()
	a.applyDeletedProxy(pid, nil, nil)
	assertInvalidated("applyDeletedProxy", v)

	// 4. Play / preview timeout changes
	v = seedCache()
	a.settingsCommit(st, func() { a.settings.playTimeout = a.settings.playTimeout + 1 })
	assertInvalidated("playTimeout change", v)

	v = seedCache()
	a.settingsCommit(st, func() { a.settings.previewTimeout = a.settings.previewTimeout + 1 })
	assertInvalidated("previewTimeout change", v)

	// 5. Reset settings
	v = seedCache()
	a.performResetSettings()
	assertInvalidated("performResetSettings", v)

	// 6. Backup restore (Settings & UserProxies)
	v = seedCache()
	a.applyRestoredBackupStateWithSelection(store.BackupRestoreMerge, store.BackupSelection{Settings: true}, store.BackupRestoreSummary{Settings: 1})
	assertInvalidated("applyRestoredBackupStateWithSelection(Settings)", v)

	v = seedCache()
	a.applyRestoredBackupStateWithSelection(store.BackupRestoreMerge, store.BackupSelection{UserProxies: true}, store.BackupRestoreSummary{UserProxies: 1})
	assertInvalidated("applyRestoredBackupStateWithSelection(UserProxies)", v)
}

func TestApplyDeletedProxySkipsUnusedClonesAndStripsSubChannels(t *testing.T) {
	a := newApp()
	a.userProxies = []model.UserProxy{
		{ID: "proxy-del", Name: "Del", Type: "HTTP", Host: "127.0.0.1", Port: "8080"},
		{ID: "proxy-keep", Name: "Keep", Type: "HTTP", Host: "127.0.0.1", Port: "8081"},
	}

	chUntouched := model.Channel{model.KeyName: "Plain", model.KeyURL: "http://127.0.0.1/plain.ts"}
	chOther := model.Channel{model.KeyName: "Other", model.KeyURL: "http://127.0.0.1/other.ts", model.KeySourceProxyID: "proxy-keep"}
	chDirect := model.Channel{model.KeyName: "Direct", model.KeyURL: "http://127.0.0.1/direct.ts", model.KeySourceProxyID: "proxy-del"}
	chNested := model.Channel{model.KeyName: "Nested", model.KeyURL: "http://127.0.0.1/nested.ts"}
	chNested.SetSubChannels([]model.Channel{
		{model.KeyName: "SubDel", model.KeyURL: "http://127.0.0.1/s1.ts", model.KeySourceProxyID: "proxy-del"},
		{model.KeyName: "SubKeep", model.KeyURL: "http://127.0.0.1/s2.ts", model.KeySourceProxyID: "proxy-keep"},
	})
	chEscaped := model.Channel{
		model.KeyName:        "Escaped",
		model.KeyURL:         "http://127.0.0.1/esc.ts",
		model.KeySubChannels: `[{"name":"EscSub","url":"http://127.0.0.1/es.ts","source_proxy_id":"\u0070roxy-del"}]`,
	}
	cfg := &model.Config{
		ID:       "cfg-mem",
		Title:    "Mem",
		Type:     model.ConfigTypeBlank,
		Channels: []model.Channel{chUntouched, chOther, chDirect, chNested, chEscaped},
	}
	a.configs = []*model.Config{cfg}

	favDel := model.Favorite{Key: "f-del", Channel: model.Channel{model.KeyName: "FavDel", model.KeyURL: "http://127.0.0.1/fd.ts", model.KeySourceProxyID: "proxy-del"}}
	favKeep := model.Favorite{Key: "f-keep", Channel: model.Channel{model.KeyName: "FavKeep", model.KeyURL: "http://127.0.0.1/fk.ts", model.KeySourceProxyID: "proxy-keep"}}
	a.favorites = []model.Favorite{favDel, favKeep}
	prevFavsView := a.favorites[:len(a.favorites):len(a.favorites)]

	a.recentPlayed = []model.RecentlyPlay{
		{Key: "r-del", Channel: model.Channel{model.KeyName: "RecDel", model.KeyURL: "http://127.0.0.1/rd.ts", model.KeySourceProxyID: "proxy-del"}},
		{Key: "r-keep", Channel: model.Channel{model.KeyName: "RecKeep", model.KeyURL: "http://127.0.0.1/rk.ts", model.KeySourceProxyID: "proxy-keep"}},
	}

	a.applyDeletedProxy("proxy-del", nil, nil)

	// Untouched channels were not unnecessarily cloned (underlying map identity preserved).
	chUntouched["__sentinel__"] = "same"
	if cfg.Channels[0]["__sentinel__"] != "same" {
		t.Fatal("untouched channel was cloned unnecessarily")
	}
	delete(chUntouched, "__sentinel__")
	chOther["__sentinel__"] = "same"
	if cfg.Channels[1]["__sentinel__"] != "same" {
		t.Fatal("other-proxy channel was cloned unnecessarily")
	}
	delete(chOther, "__sentinel__")

	// Direct, nested sub-channel, and unicode-escaped sub-channel proxy IDs were stripped.
	if got := cfg.Channels[2][model.KeySourceProxyID]; got != "" {
		t.Fatalf("direct channel proxy ID not stripped: %q", got)
	}
	if chDirect[model.KeySourceProxyID] != "proxy-del" {
		t.Fatal("original direct channel map mutated in place instead of copy-on-write")
	}
	nestedSubs := cfg.Channels[3].SubChannels()
	if len(nestedSubs) != 2 || nestedSubs[0][model.KeySourceProxyID] != "" || nestedSubs[1][model.KeySourceProxyID] != "proxy-keep" {
		t.Fatalf("nested sub-channel proxy stripping mismatch: %+v", nestedSubs)
	}
	escSubs := cfg.Channels[4].SubChannels()
	if len(escSubs) != 1 || escSubs[0][model.KeySourceProxyID] != "" {
		t.Fatalf("unicode-escaped sub-channel proxy ID not stripped: %+v", escSubs)
	}
	if a.favorites[0].Channel[model.KeySourceProxyID] != "" || a.favorites[1].Channel[model.KeySourceProxyID] != "proxy-keep" {
		t.Fatalf("favorites proxy stripping mismatch: %+v", a.favorites)
	}
	if prevFavsView[0].Channel[model.KeySourceProxyID] != "proxy-del" {
		t.Fatal("applyDeletedProxy mutated pre-existing a.favorites slice backing array in place")
	}
	if a.recentPlayed[0].Channel[model.KeySourceProxyID] != "" || a.recentPlayed[1].Channel[model.KeySourceProxyID] != "proxy-keep" {
		t.Fatalf("recentPlayed proxy stripping mismatch: %+v", a.recentPlayed)
	}
}
