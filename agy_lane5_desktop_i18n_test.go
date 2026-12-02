package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/store"
)

// lane5eMasterBody is a simple master playlist with one variant; %s is the
// variant URI.
const lane5eMasterBody = "#EXTM3U\n#EXT-X-VERSION:3\n" +
	"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=1280x720,CODECS=\"avc1.4d401f,mp4a.40.2\"\n" +
	"%s\n"

// lane5eMediaPlaylist is a valid media playlist the relay accepts as the
// pinned variant input.
const lane5eMediaPlaylist = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n" +
	"#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:4,\nseg0.ts\n"

// lane5cStoredAudioTrack decodes the persisted per-channel audio-track map
// straight from SQLite, so the assertion observes the committed row rather than
// the in-memory map.
func lane5cStoredAudioTrack(t *testing.T, st *store.Store, key string) (int, bool) {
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

// lane5cWriteBackup exports st and writes it to a temp path.
func lane5cWriteBackup(t *testing.T, st *store.Store, name string) string {
	t.Helper()
	backup, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("export backup: %v", err)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, backup, 0o600); err != nil {
		t.Fatalf("write backup: %v", err)
	}
	return path
}

// lane5cProbeTracks returns a probe that advertises count audio tracks.
func lane5cProbeTracks(count int) func(context.Context) (*player.StreamMetrics, error) {
	return func(context.Context) (*player.StreamMetrics, error) {
		m := &player.StreamMetrics{}
		for i := 0; i < count; i++ {
			m.AudioTracks = append(m.AudioTracks, player.TrackItem{Index: i})
		}
		return m, nil
	}
}

// TestLane5CEngineHandoverKeepsRestoredAudioTrack pins Codex Lane 5 #1: a
// restored ordinal that the first engine cannot publish must survive in the
// desired slot, so the engine that takes the stream over still selects it.
func TestLane5CEngineHandoverKeepsRestoredAudioTrack(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "简体中文"
	ch := model.Channel{model.KeyName: "Handover", model.KeyURL: "https://example.test/handover.m3u8", model.KeyEntryID: "entry-handover"}
	a.player.configID = "cfg-handover"
	a.player.channel = ch.Clone()
	a.player.activeRoute = 0
	a.channelAudioTrackMap = map[string]int{channelPreferenceEntryKey("cfg-handover", ch): 2}

	a.resetPlayerRouteControls()
	a.restorePersistedChannelAudioTrack()
	if a.player.audioTrackIdx != 2 || a.player.audioTrackDesiredIdx != 2 ||
		a.player.audioTrackExplicit || !a.player.audioTrackRestored {
		t.Fatalf("restore = (active=%d desired=%d explicit=%t restored=%t), want (2, 2, false, true)",
			a.player.audioTrackIdx, a.player.audioTrackDesiredIdx, a.player.audioTrackExplicit, a.player.audioTrackRestored)
	}

	// The first engine only publishes one audio track and keeps its own
	// selection: playback falls back in memory but the saved target stays.
	first := newFakeNativePlayerSurface(backendKindLibmpv)
	a.player.nativeSurf, a.player.nativeActive = first, true
	oneTrack := player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{
		{ID: 41, Selected: true},
	}}
	a.syncNativeAudioTrack(first, player.BackendSnapshot{}, oneTrack)
	if a.player.audioTrackIdx != 0 || a.player.audioTrackDesiredIdx != 2 || !a.player.audioTrackRestored {
		t.Fatalf("1-track fallback = (active=%d desired=%d restored=%t), want (0, 2, true)",
			a.player.audioTrackIdx, a.player.audioTrackDesiredIdx, a.player.audioTrackRestored)
	}

	// A second engine takes the stream over and publishes three tracks: the
	// saved ordinal must be targeted again, not the fallback the old engine
	// happened to leave active.
	second := newFakeNativePlayerSurface(backendKindAppleplayer)
	a.player.nativeSurf = second
	threeTracks := player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{
		{ID: 11, Selected: true}, {ID: 22}, {ID: 33},
	}}
	a.syncNativeAudioTrack(second, oneTrack, threeTracks)
	if a.player.audioTrackIdx != 2 || a.player.audioTrackDesiredIdx != 2 {
		t.Fatalf("handover state = (active=%d desired=%d), want (2, 2)",
			a.player.audioTrackIdx, a.player.audioTrackDesiredIdx)
	}
	if got := audioTracksTestSnapshot(second).audioTrack; got != 33 {
		t.Fatalf("handed-over engine received track %d, want the saved ordinal's track 33", got)
	}
}

// TestLane5CRelayOpenValidatesRestoredAudioTrack pins Codex Lane 5 #2: a
// restored persisted ordinal must never reach FFmpeg's optional
// `-map 0:a:<idx>?` mapping unvalidated, because a missing ordinal silently
// mutes the relay. An explicit in-session choice still passes through.
func TestLane5CRelayOpenValidatesRestoredAudioTrack(t *testing.T) {
	t.Run("1-track stream with saved track 2 keeps default audio", func(t *testing.T) {
		opts := &player.StreamOptions{AudioTrackIndex: 2}
		probed := validateRestoredRelayAudioOptions(context.Background(), opts, true, lane5cProbeTracks(1))
		if !probed || opts.AudioTrackIndex != 0 {
			t.Fatalf("relay opts indexed %d (probed=%t), want default audio 0: an ordinal the stream lacks would open muted",
				opts.AudioTrackIndex, probed)
		}
	})

	t.Run("3-track stream applies the saved track once confirmed", func(t *testing.T) {
		opts := &player.StreamOptions{AudioTrackIndex: 1}
		probed := validateRestoredRelayAudioOptions(context.Background(), opts, true, lane5cProbeTracks(3))
		if !probed || opts.AudioTrackIndex != 1 {
			t.Fatalf("relay opts indexed %d (probed=%t), want 1", opts.AudioTrackIndex, probed)
		}
		if opts.ExplicitAudioTrack {
			t.Fatal("validation turned a restored preference into an explicit selection")
		}
	})

	t.Run("failed probe keeps default audio", func(t *testing.T) {
		opts := &player.StreamOptions{AudioTrackIndex: 2}
		probed := validateRestoredRelayAudioOptions(context.Background(), opts, true, func(context.Context) (*player.StreamMetrics, error) {
			return nil, errors.New("ffprobe unavailable")
		})
		if !probed || opts.AudioTrackIndex != 0 {
			t.Fatalf("failed probe left index %d (probed=%t), want default audio", opts.AudioTrackIndex, probed)
		}
	})

	t.Run("explicit in-session selection is untouched", func(t *testing.T) {
		opts := &player.StreamOptions{AudioTrackIndex: 2, ExplicitAudioTrack: true}
		called := false
		probed := validateRestoredRelayAudioOptions(context.Background(), opts, true, func(context.Context) (*player.StreamMetrics, error) {
			called = true
			return lane5cProbeTracks(1)(context.Background())
		})
		if probed || called || opts.AudioTrackIndex != 2 {
			t.Fatalf("explicit selection = (probed=%t called=%t index=%d), want it passed through without a probe",
				probed, called, opts.AudioTrackIndex)
		}
	})

	t.Run("non-restored ordinal is untouched", func(t *testing.T) {
		opts := &player.StreamOptions{AudioTrackIndex: 2}
		called := false
		probed := validateRestoredRelayAudioOptions(context.Background(), opts, false, func(context.Context) (*player.StreamMetrics, error) {
			called = true
			return lane5cProbeTracks(1)(context.Background())
		})
		if probed || called || opts.AudioTrackIndex != 2 {
			t.Fatalf("non-restored ordinal = (probed=%t called=%t index=%d), want untouched",
				probed, called, opts.AudioTrackIndex)
		}
	})

	t.Run("probe headers add Referer without mutating the relay headers", func(t *testing.T) {
		hdrs := map[string]string{"Authorization": "Bearer token"}
		probeHdrs := relayAudioProbeHeaders(hdrs, "https://example.test/list")
		if probeHdrs["Referer"] != "https://example.test/list" || probeHdrs["Authorization"] != "Bearer token" {
			t.Fatalf("probe headers = %+v", probeHdrs)
		}
		if _, mutated := hdrs["Referer"]; mutated {
			t.Fatalf("relay headers were mutated: %+v", hdrs)
		}
		if got := relayAudioProbeHeaders(map[string]string{"referer": "already"}, "https://example.test/list"); len(got) != 1 {
			t.Fatalf("existing referer was duplicated: %+v", got)
		}
	})

	t.Run("dropped ordinal updates the active track but keeps the target", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		a.player.audioTrackIdx, a.player.audioTrackRestored, a.player.audioTrackDesiredIdx = 2, true, 2
		a.player.audioTrackDesiredSet = true
		a.applyRelayAudioStartupResult(true, 2)
		if a.player.audioTrackIdx != 0 || a.player.audioTrackDesiredIdx != 2 || !a.player.audioTrackRestored {
			t.Fatalf("relay fallback = (active=%d desired=%d restored=%t), want (0, 2, true)",
				a.player.audioTrackIdx, a.player.audioTrackDesiredIdx, a.player.audioTrackRestored)
		}
		// A newer in-session selection is never overwritten by a stale startup.
		a.player.audioTrackIdx, a.player.audioTrackRestored, a.player.audioTrackDesiredIdx = 1, false, -1
		a.applyRelayAudioStartupResult(true, 2)
		if a.player.audioTrackIdx != 1 {
			t.Fatalf("stale relay fallback overwrote the active selection %d", a.player.audioTrackIdx)
		}
		a.player.audioTrackIdx, a.player.audioTrackRestored, a.player.audioTrackDesiredIdx = 2, true, 2
		a.player.audioTrackDesiredSet = true
		a.applyRelayAudioStartupResult(false, 2)
		if a.player.audioTrackIdx != 2 {
			t.Fatalf("confirmed relay track was reset to %d", a.player.audioTrackIdx)
		}
	})
}

// TestLane5CFailoverRouteResetClearsRestoredAudioTrack pins Codex Lane 5 #3:
// a failover that wraps to the primary route and then fails synchronously onto
// an alternate one must not carry the primary route's restored ordinal.
func TestLane5CFailoverRouteResetClearsRestoredAudioTrack(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "简体中文"
	a.disableVideoOpen = true // Routes validate synchronously without opening a stream.
	ch := model.Channel{model.KeyName: "Failover", model.KeyURL: "", model.KeyEntryID: "entry-failover"}
	ch.SetSubChannels([]model.Channel{
		{model.KeyName: "Alt 1", model.KeyURL: "https://example.test/alt-1.m3u8"},
		{model.KeyName: "Alt 2", model.KeyURL: "https://example.test/alt-2.m3u8"},
	})
	a.player.configID = "cfg-failover"
	a.player.channel = ch.Clone()
	a.player.activeRoute = 2
	a.channelAudioTrackMap = map[string]int{channelPreferenceEntryKey("cfg-failover", ch): 2}

	// Failover starts at the primary route (its empty URL fails setup), wraps to
	// alt 1 and stops there. Alt 1 must run with clean default audio, not the
	// primary route's restored track.
	a.loadPlayerPlaybackRoutes(false, false, playerStartPoint{}, 0)
	if a.player.activeRoute != 1 {
		t.Fatalf("failover stopped on route %d, want 1", a.player.activeRoute)
	}
	if a.player.audioTrackIdx != 0 || a.player.audioTrackExplicit || a.player.audioTrackRestored ||
		a.player.audioTrackDesiredIdx != -1 {
		t.Fatalf("alternate route inherited audio controls = (active=%d explicit=%t restored=%t desired=%d), want defaults",
			a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.audioTrackRestored, a.player.audioTrackDesiredIdx)
	}
}

// TestLane5CPreferenceWriteCannotOverwriteRestoredBackup pins Codex Lane 5 #4:
// a preference write admitted just before a restore commits must observe the
// restore gap once it owns the store reader lock and leave SQLite untouched.
func TestLane5CPreferenceWriteCannotOverwriteRestoredBackup(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "English"
	ch := model.Channel{model.KeyName: "Pref", model.KeyURL: "https://example.test/pref.m3u8", model.KeyEntryID: "entry-pref"}
	a.player.configID = "cfg-pref"
	a.player.channel = ch.Clone()
	a.player.activeRoute = 0
	stable := channelPreferenceEntryKey("cfg-pref", ch)
	a.setPersistedChannelAudioTrack(ch.Key(), 2)
	path := lane5cWriteBackup(t, st, "lane5c-pref-backup.json")

	// The live in-memory preference moves on after the export; the backup still
	// carries track 2 and is what the restore commits back.
	a.setPersistedChannelAudioTrack(ch.Key(), 5)

	restored := false
	a.testBeforePreferenceWrite = func() {
		a.testBeforePreferenceWrite = nil
		accepted, _, readErr, importErr := a.runTrackedBackupImport(st, path, store.BackupRestoreMerge)
		if !accepted || readErr != nil || importErr != nil {
			t.Fatalf("restore inside the preference admission window = (accepted=%t read=%v import=%v)", accepted, readErr, importErr)
		}
		restored = true
	}
	t.Cleanup(func() {
		a.storeRestorePending.Store(false)
		a.resumeUIStatePersist(true)
		a.shutdown()
	})

	a.setPersistedChannelAudioTrack(ch.Key(), 7)
	if !restored {
		t.Fatal("the preference write never reached the restore window")
	}
	if !a.storeRestorePending.Load() {
		t.Fatal("restore gap is not tracked after the SQLite commit")
	}
	// The writer acquired the reader lock after the commit; it must have seen
	// the gap and refused instead of copying the stale in-memory map (7) over
	// the restored row (2).
	if got, ok := lane5cStoredAudioTrack(t, st, stable); !ok || got != 2 {
		t.Fatalf("stale preference write overwrote the restored row: (%d, %t), want (2, true)", got, ok)
	}
}

// TestLane5CRefreshRefusesRestoreGapHydration pins Codex Lane 5 #5: a
// single-config refresh admitted just before a restore commits must not
// capture the restored epoch and hydrate the pre-restore configs.
func TestLane5CRefreshRefusesRestoreGapHydration(t *testing.T) {
	st := openMemoryStore(t)
	cfg := &model.Config{
		ID: "lane5c-refresh", Title: "Refresh Gap", Type: model.ConfigTypeRemote,
		RemoteURL: "http://127.0.0.1:1/lane5c-refresh.m3u",
		Channels:  []model.Channel{{model.KeyName: "Restored", model.KeyURL: "https://example.test/restored.m3u8"}},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	a := newAppWithStore(st)
	a.settings.language = "English"
	a.settings.useSystemHTTPProxy = false
	a.settings.useCustomProxy = false
	path := lane5cWriteBackup(t, st, "lane5c-refresh-backup.json")
	target := a.findConfigByID(cfg.ID)
	if target == nil {
		t.Fatal("config is missing from the UI snapshot")
	}
	// Force the async hydration path: the in-memory config is a summary.
	delete(a.channelsLoaded, target.ID)
	target.Channels = nil
	target.ChannelCount = 0

	jobs := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	restored := false
	a.testAfterRefreshAdmission = func() {
		a.testAfterRefreshAdmission = nil
		accepted, _, readErr, importErr := a.runTrackedBackupImport(st, path, store.BackupRestoreMerge)
		if !accepted || readErr != nil || importErr != nil {
			t.Fatalf("restore inside the refresh admission window = (accepted=%t read=%v import=%v)", accepted, readErr, importErr)
		}
		restored = true
	}
	t.Cleanup(func() {
		a.storeRestorePending.Store(false)
		a.resumeUIStatePersist(true)
		a.shutdown()
	})

	a.refreshConfigAsync(target)
	if !restored {
		t.Fatal("the refresh never reached the restore window")
	}
	if !a.storeRestorePending.Load() {
		t.Fatal("restore gap is not tracked after the SQLite commit")
	}
	if a.busyMessage != "" || a.refreshBusyCancel != nil {
		t.Fatalf("gap refresh left its busy latch set: busy=%q cancel=%v", a.busyMessage, a.refreshBusyCancel != nil)
	}
	select {
	case fn := <-jobs:
		fn()
		t.Fatal("a refresh loader callback ran during the restore gap")
	default:
	}
	if a.channelsLoaded[target.ID] {
		t.Fatal("pre-restore config was hydrated under the restored epoch")
	}
	if len(target.Channels) != 0 {
		t.Fatalf("pre-restore config gained %d channels during the gap", len(target.Channels))
	}

	// The same guards must hold for any other reader admitted in the gap.
	called := false
	if a.loadConfigChannelsAsync([]*model.Config{target}, configLoadForTarget, func(bool, error) { called = true }) {
		t.Fatal("config loader was admitted during the restore gap")
	}
	if called {
		t.Fatal("config loader callback ran during the restore gap")
	}
	if _, err := a.readConfigForEpoch(st, a.storeEpoch.Load(), target.ID); !errors.Is(err, store.ErrConfigConflict) {
		t.Fatalf("epoch read during the gap = %v, want ErrConfigConflict", err)
	}
	// The restored row itself is intact for the UI reload that follows.
	restoredCfg, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(restoredCfg.Channels) != 1 || restoredCfg.Channels[0].Name() != "Restored" {
		t.Fatalf("restored config = %+v", restoredCfg)
	}
}

// TestLane5DHLSVariantPreselectProbesRelayInput pins Codex 6.2 Lane 5 #1: the
// relay hands FFmpeg the preselected variant, not the master playlist, so a
// restored ordinal must be validated against that variant's own audio list.
// Counting the master's aggregate streams can confirm an ordinal the variant
// lacks, and `-map 0:a:<idx>?` then drops every audio stream.
func TestLane5DHLSVariantPreselectProbesRelayInput(t *testing.T) {
	t.Run("direct variant with fewer audio tracks falls back to default audio", func(t *testing.T) {
		master := "#EXTM3U\n#EXT-X-VERSION:3\n" +
			"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=1280x720,CODECS=\"avc1.4d401f,mp4a.40.2\"\n" +
			"variants/low/index.m3u8\n" +
			"#EXT-X-STREAM-INF:BANDWIDTH=1800000,RESOLUTION=1920x1080,CODECS=\"avc1.4d401f,mp4a.40.2\"\n" +
			"variants/high/index.m3u8\n"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/master.m3u8" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(master))
		}))
		defer srv.Close()
		masterURL := srv.URL + "/master.m3u8"
		variantURL := srv.URL + "/variants/low/index.m3u8"

		opts := &player.StreamOptions{URL: masterURL, HLSPreselect: true, AudioTrackIndex: 2}
		var probedURL string
		fellBack := validateRestoredRelayAudioTrack(t.Context(), opts, func(ctx context.Context) (*player.HLSResolution, error) {
			return player.ResolveHLSPreselect(ctx, srv.Client(), opts.URL, player.DPIMain, nil, "")
		}, func(ctx context.Context, target string) (*player.StreamMetrics, error) {
			probedURL = target
			if target == masterURL {
				// A master probe sees every variant's audio at once.
				return lane5cProbeTracks(3)(ctx)
			}
			// The chosen variant only carries one audio stream.
			return lane5cProbeTracks(1)(ctx)
		})
		if probedURL != variantURL {
			t.Fatalf("probe target = %q, want the preselected variant %q", probedURL, variantURL)
		}
		if !fellBack || opts.AudioTrackIndex != 0 {
			t.Fatalf("ordinal 2 against a 1-track variant = (fellBack=%t index=%d), want a default-audio fallback instead of a muted map",
				fellBack, opts.AudioTrackIndex)
		}
	})

	t.Run("mini master cannot be confirmed and opens default audio", func(t *testing.T) {
		opts := &player.StreamOptions{URL: "https://example.test/master.m3u8", HLSPreselect: true, AudioTrackIndex: 2}
		probeCalled := false
		fellBack := validateRestoredRelayAudioTrack(t.Context(), opts, func(context.Context) (*player.HLSResolution, error) {
			return &player.HLSResolution{
				URL:            opts.URL,
				IsMiniMaster:   true,
				MiniMasterBody: "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"main\"\n",
			}, nil
		}, func(context.Context, string) (*player.StreamMetrics, error) {
			probeCalled = true
			return lane5cProbeTracks(3)(context.Background())
		})
		if !fellBack || opts.AudioTrackIndex != 0 || probeCalled {
			t.Fatalf("mini-master = (fellBack=%t index=%d probed=%t), want an unconfirmable ordinal dropped to default audio",
				fellBack, opts.AudioTrackIndex, probeCalled)
		}
	})

	t.Run("resolution failure cannot be confirmed", func(t *testing.T) {
		opts := &player.StreamOptions{URL: "https://example.test/master.m3u8", HLSPreselect: true, AudioTrackIndex: 2}
		probeCalled := false
		fellBack := validateRestoredRelayAudioTrack(t.Context(), opts, func(context.Context) (*player.HLSResolution, error) {
			return nil, errors.New("preselection unavailable")
		}, func(context.Context, string) (*player.StreamMetrics, error) {
			probeCalled = true
			return lane5cProbeTracks(3)(context.Background())
		})
		if !fellBack || opts.AudioTrackIndex != 0 || probeCalled {
			t.Fatalf("resolution failure = (fellBack=%t index=%d probed=%t), want default audio",
				fellBack, opts.AudioTrackIndex, probeCalled)
		}
	})

	t.Run("non-master input probes the entry URL", func(t *testing.T) {
		opts := &player.StreamOptions{URL: "https://example.test/live/index.m3u8", HLSPreselect: true, AudioTrackIndex: 2}
		var probedURL string
		fellBack := validateRestoredRelayAudioTrack(t.Context(), opts, func(context.Context) (*player.HLSResolution, error) {
			return nil, nil // Not a master playlist: preselection is a no-op.
		}, func(ctx context.Context, target string) (*player.StreamMetrics, error) {
			probedURL = target
			return lane5cProbeTracks(3)(ctx)
		})
		if fellBack || opts.AudioTrackIndex != 2 || probedURL != opts.URL {
			t.Fatalf("non-master = (fellBack=%t index=%d probed=%q), want ordinal 2 confirmed against the entry URL",
				fellBack, opts.AudioTrackIndex, probedURL)
		}
	})

	t.Run("preselection disabled probes the entry URL", func(t *testing.T) {
		opts := &player.StreamOptions{URL: "https://example.test/master.m3u8", AudioTrackIndex: 2}
		resolveCalled := false
		var probedURL string
		fellBack := validateRestoredRelayAudioTrack(t.Context(), opts, func(context.Context) (*player.HLSResolution, error) {
			resolveCalled = true
			return nil, nil
		}, func(ctx context.Context, target string) (*player.StreamMetrics, error) {
			probedURL = target
			return lane5cProbeTracks(1)(ctx)
		})
		if resolveCalled || probedURL != opts.URL || !fellBack || opts.AudioTrackIndex != 0 {
			t.Fatalf("disabled preselection = (resolved=%t probed=%q fellBack=%t index=%d)",
				resolveCalled, probedURL, fellBack, opts.AudioTrackIndex)
		}
	})
}

// TestLane5DRelayHandoverRevalidatesDesiredOrdinal pins Codex 6.2 Lane 5 #2: a
// native engine that fell back to a shorter track list must not make the relay
// inherit that fallback; the saved target is revalidated and applied when the
// relay's stream publishes it.
func TestLane5DRelayHandoverRevalidatesDesiredOrdinal(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "简体中文"
	ch := model.Channel{model.KeyName: "Handover", model.KeyURL: "https://example.test/handover.m3u8", model.KeyEntryID: "entry-handover"}
	a.player.configID = "cfg-handover"
	a.player.channel = ch.Clone()
	a.player.activeRoute = 0
	a.channelAudioTrackMap = map[string]int{channelPreferenceEntryKey("cfg-handover", ch): 2}

	a.resetPlayerRouteControls()
	a.restorePersistedChannelAudioTrack()
	surf := newFakeNativePlayerSurface("lane5d-handover")
	a.player.nativeSurf, a.player.nativeActive = surf, true
	oneTrack := player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{{ID: 41, Selected: true}}}
	a.syncNativeAudioTrack(surf, player.BackendSnapshot{}, oneTrack)
	if a.player.audioTrackIdx != 0 || a.player.audioTrackDesiredIdx != 2 {
		t.Fatalf("native fallback = (active=%d desired=%d), want (0, 2)", a.player.audioTrackIdx, a.player.audioTrackDesiredIdx)
	}

	idx, explicit, restored := a.relayAudioTargetOrdinal()
	if idx != 2 || explicit || !restored {
		t.Fatalf("relay target = (idx=%d explicit=%t restored=%t), want the saved ordinal 2 revalidated as a restored preference",
			idx, explicit, restored)
	}

	opts := &player.StreamOptions{URL: "https://example.test/handover.m3u8", AudioTrackIndex: idx, ExplicitAudioTrack: explicit}
	fellBack := validateRestoredRelayAudioTrack(t.Context(), opts, func(context.Context) (*player.HLSResolution, error) {
		return nil, nil
	}, func(ctx context.Context, target string) (*player.StreamMetrics, error) {
		if target != opts.URL {
			t.Fatalf("handover probed %q, want %q", target, opts.URL)
		}
		return lane5cProbeTracks(3)(ctx)
	})
	if fellBack || opts.AudioTrackIndex != 2 {
		t.Fatalf("relay handover = (fellBack=%t index=%d), want the saved ordinal revalidated and applied",
			fellBack, opts.AudioTrackIndex)
	}
	a.applyRelayAudioStartupResult(fellBack, idx)
	if a.player.audioTrackIdx != 2 || a.player.audioTrackDesiredIdx != 2 {
		t.Fatalf("handover state = (active=%d desired=%d), want (2, 2)", a.player.audioTrackIdx, a.player.audioTrackDesiredIdx)
	}
}

// TestLane5DFusionVideoLegKeepsConfirmedTrack pins Codex 6.2 Lane 5 #3: the
// fusion video leg maps audio track 0 on purpose (the companion carries the
// audio), so only the companion's validation may report the saved target as
// fallen back. A companion-confirmed track must stay visible as itself.
func TestLane5DFusionVideoLegKeepsConfirmedTrack(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "简体中文"
	a.player.audioTrackIdx, a.player.audioTrackRestored, a.player.audioTrackDesiredIdx = 2, true, 2
	a.player.audioTrackDesiredSet = true

	// The video leg's intentional 0 is not a fallback signal.
	videoOpts := &player.StreamOptions{URL: "https://example.test/fusion-video.m3u8", AudioTrackIndex: 0}
	probeCalled := false
	fellBack := validateRelayVideoAudioLeg(t.Context(), videoOpts, 2, "https://example.test/fusion-audio.m3u8", nil,
		func(context.Context, string) (*player.StreamMetrics, error) {
			probeCalled = true
			return lane5cProbeTracks(1)(context.Background())
		})
	if fellBack || probeCalled {
		t.Fatalf("fusion video leg = (fellBack=%t probed=%t), want no fallback for its intentional track 0",
			fellBack, probeCalled)
	}

	// The companion leg confirms the saved ordinal; the UI must report 2.
	companionOpts := &player.StreamOptions{URL: "https://example.test/fusion-audio.m3u8", AudioTrackIndex: 2}
	if validateRestoredRelayAudioTrack(t.Context(), companionOpts, func(context.Context) (*player.HLSResolution, error) {
		return nil, nil
	}, func(ctx context.Context, target string) (*player.StreamMetrics, error) {
		return lane5cProbeTracks(3)(ctx)
	}) {
		t.Fatal("companion unexpectedly dropped the saved ordinal")
	}
	a.applyRelayAudioStartupResult(fellBack, 2)
	if a.player.audioTrackIdx != 2 {
		t.Fatalf("confirmed fusion companion reported track %d, want the saved ordinal 2", a.player.audioTrackIdx)
	}

	// A non-fusion leg that really dropped the ordinal still reports the fallback.
	if !validateRelayVideoAudioLeg(t.Context(), &player.StreamOptions{URL: "https://example.test/live.m3u8", AudioTrackIndex: 2}, 2, "", nil,
		func(context.Context, string) (*player.StreamMetrics, error) {
			return lane5cProbeTracks(1)(context.Background())
		}) {
		t.Fatal("a genuinely dropped non-fusion ordinal was not reported as a fallback")
	}
}

// TestLane5DExplicitSelectionSurvivesShorterSnapshot pins Codex 6.2 Lane 5 #4:
// an explicit in-session selection must keep its target when a transient
// snapshot publishes fewer tracks, so the full list can restore it later.
func TestLane5DExplicitSelectionSurvivesShorterSnapshot(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "简体中文"
	surf := newFakeNativePlayerSurface("lane5d-explicit")
	a.player.nativeSurf, a.player.nativeActive = surf, true
	full := player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{
		{ID: 11, Selected: true}, {ID: 22}, {ID: 33},
	}}
	a.player.nativeSnap = full
	a.selectPlayerAudioTrack(2)
	if a.player.audioTrackIdx != 2 || !a.player.audioTrackExplicit || a.player.audioTrackDesiredIdx != 2 {
		t.Fatalf("explicit selection = (active=%d explicit=%t desired=%d), want (2, true, 2)",
			a.player.audioTrackIdx, a.player.audioTrackExplicit, a.player.audioTrackDesiredIdx)
	}

	// A shorter transient snapshot falls back in memory but keeps the target.
	one := player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{{ID: 41, Selected: true}}}
	a.syncNativeAudioTrack(surf, full, one)
	if a.player.audioTrackIdx != 0 || a.player.audioTrackDesiredIdx != 2 || !a.player.audioTrackExplicit {
		t.Fatalf("shorter snapshot = (active=%d desired=%d explicit=%t), want the explicit ordinal kept as the target",
			a.player.audioTrackIdx, a.player.audioTrackDesiredIdx, a.player.audioTrackExplicit)
	}

	// The full list returns: the explicit ordinal is selected again.
	restored := player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{
		{ID: 51, Selected: true}, {ID: 62}, {ID: 73},
	}}
	a.syncNativeAudioTrack(surf, one, restored)
	if a.player.audioTrackIdx != 2 || a.player.audioTrackDesiredIdx != 2 {
		t.Fatalf("full snapshot = (active=%d desired=%d), want (2, 2)", a.player.audioTrackIdx, a.player.audioTrackDesiredIdx)
	}
	if got := audioTracksTestSnapshot(surf).audioTrack; got != 73 {
		t.Fatalf("engine received track %d, want the explicit ordinal's track 73", got)
	}

	// Route resets still clear the saved target.
	a.resetPlayerAudioTrackControls()
	if a.player.audioTrackDesiredIdx != -1 || a.player.audioTrackIdx != 0 {
		t.Fatalf("route reset = (active=%d desired=%d), want the target cleared",
			a.player.audioTrackIdx, a.player.audioTrackDesiredIdx)
	}
}

// TestLane5DNativeAudioChangesRestartLiveCaptions pins Codex 6.2 Lane 5 #5: a
// native fallback or recovery that changes the active ordinal must restart the
// live-captions ASR session, while steady-state snapshots must not.
func TestLane5DNativeAudioChangesRestartLiveCaptions(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.settings.language = "简体中文"
	surf := newFakeNativePlayerSurface("lane5d-captions")
	a.player.nativeSurf, a.player.nativeActive = surf, true
	a.player.subtitleMode = 2
	startASR := func() { a.player.subASRCancel = func() {} }
	asrStopped := func() bool { return a.player.subASRCancel == nil }

	// Steady state: the active ordinal does not change, so no restart.
	a.player.audioTrackIdx, a.player.audioTrackRestored, a.player.audioTrackDesiredIdx = 2, true, 2
	a.player.audioTrackDesiredSet = true
	full := player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{
		{ID: 11, Selected: true}, {ID: 22}, {ID: 33},
	}}
	startASR()
	a.syncNativeAudioTrack(surf, full, full)
	if asrStopped() {
		t.Fatal("a steady-state snapshot restarted live captions")
	}

	// Fallback to the engine's one-track list changes the active ordinal.
	startASR()
	one := player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{{ID: 41, Selected: true}}}
	a.syncNativeAudioTrack(surf, full, one)
	if a.player.audioTrackIdx != 0 || !asrStopped() {
		t.Fatalf("fallback = (active=%d asrStopped=%t), want the ASR session restarted on the new track",
			a.player.audioTrackIdx, asrStopped())
	}

	// Recovery re-targets the saved ordinal and restarts the session again.
	startASR()
	recovered := player.BackendSnapshot{State: "playing", AudioTracks: []player.BackendTrack{
		{ID: 51, Selected: true}, {ID: 62}, {ID: 73},
	}}
	a.syncNativeAudioTrack(surf, one, recovered)
	if a.player.audioTrackIdx != 2 || !asrStopped() {
		t.Fatalf("recovery = (active=%d asrStopped=%t), want the ASR session restarted on the recovered track",
			a.player.audioTrackIdx, asrStopped())
	}
}

// TestLane5DMergeRestoreKeepsModalState pins Codex 6.2 Lane 5 #6: merge restore
// must finish swapping the restored snapshot before modal reconciliation reads
// channels, so a valid detail modal and batch selection survive. A preference
// writer admitted before the restore must still abort afterwards, even though
// the restore gap flag is already cleared, because its epoch was replaced.
func TestLane5DMergeRestoreKeepsModalState(t *testing.T) {
	st := openMemoryStore(t)
	cfg := &model.Config{
		ID: "lane5d-merge", Title: "Merge", Type: model.ConfigTypeRemote,
		RemoteURL: "http://127.0.0.1:1/lane5d-merge.m3u",
		Channels: []model.Channel{
			{model.KeyName: "Keep One", model.KeyURL: "https://example.test/keep-one.m3u8", model.KeyEntryID: "entry-keep-one"},
			{model.KeyName: "Keep Two", model.KeyURL: "https://example.test/keep-two.m3u8", model.KeyEntryID: "entry-keep-two"},
		},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	stableKey := channelPreferenceEntryKey(cfg.ID, cfg.Channels[0])

	backup := openMemoryStore(t)
	backupCfg := &model.Config{
		ID: cfg.ID, Title: cfg.Title, Type: cfg.Type, RemoteURL: cfg.RemoteURL,
		Channels: []model.Channel{cfg.Channels[0].Clone(), cfg.Channels[1].Clone()},
	}
	if err := backup.SaveConfig(backupCfg); err != nil {
		t.Fatal(err)
	}
	prefs, err := json.Marshal(map[string]int{stableKey: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := backup.SetSetting(kvKeyChannelAudioTrks, string(prefs)); err != nil {
		t.Fatal(err)
	}
	path := lane5cWriteBackup(t, backup, "lane5d-merge.json")

	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	a.activeTab = "channels"
	a.activeConfigID = cfg.ID
	a.detailChModalOpen = true
	a.detailChCfgID = cfg.ID
	a.detailCh = cfg.Channels[0].Clone()
	a.batchSelectMode = true
	a.batchSelected = map[string]bool{cfg.Channels[1].EntryID(): true}

	// Hold a pre-restore preference write inside its admission window. It must
	// resume only after applyRestoredBackupState replaced the snapshot.
	reached := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseWriter := func() { releaseOnce.Do(func() { close(release) }) }
	writerDone := make(chan struct{})
	a.testBeforePreferenceWrite = func() {
		close(reached)
		<-release
	}
	go func() {
		defer close(writerDone)
		a.persistChannelPreferenceMap(kvKeyChannelAudioTrks, map[string]int{stableKey: 9})
	}()
	<-reached
	defer func() {
		releaseWriter()
		<-writerDone
		a.resumeUIStatePersist(true)
	}()

	accepted, summary, readErr, importErr := a.runTrackedBackupImport(st, path, store.BackupRestoreMerge)
	if !accepted || readErr != nil || importErr != nil {
		t.Fatalf("merge import = (accepted=%t read=%v import=%v)", accepted, readErr, importErr)
	}
	a.applyRestoredBackupState(store.BackupRestoreMerge, summary)
	if a.storeRestorePending.Load() {
		t.Fatal("restore gap flag survived applyRestoredBackupState")
	}

	// The restored store was hydrated for reconciliation: the modal and the
	// batch selection legitimately survive.
	if !a.detailChModalOpen || len(a.detailCh) == 0 {
		t.Fatal("merge restore closed a valid channel detail modal")
	}
	if !a.batchSelectMode || !a.batchSelected[cfg.Channels[1].EntryID()] {
		t.Fatal("merge restore cleared a valid batch selection")
	}
	loaded := a.findConfigByID(cfg.ID)
	if loaded == nil || !a.channelsLoaded[cfg.ID] || len(loaded.Channels) != 2 {
		t.Fatalf("restored config = %+v (loaded=%t), want its two channels hydrated during reconciliation",
			loaded, a.channelsLoaded[cfg.ID])
	}

	// The pre-restore writer wakes after the restore applied. Its captured
	// epoch no longer matches, so it must not overwrite the restored row.
	releaseWriter()
	<-writerDone
	if got, ok := lane5cStoredAudioTrack(t, st, stableKey); !ok || got != 2 {
		t.Fatalf("stale preference write overwrote the restored row: (%d, %t), want (2, true)", got, ok)
	}
	if a.channelAudioTrackMap[stableKey] != 2 {
		t.Fatalf("in-memory restored preference = %d, want 2", a.channelAudioTrackMap[stableKey])
	}
}

// lane5eCredentialHeaders is the master-playlist header set that must never
// follow a probe to a cross-origin variant.
func lane5eCredentialHeaders() map[string]string {
	return map[string]string{
		"Authorization": "Bearer secret",
		"Cookie":        "sid=test-cookie",
		"User-Agent":    "TestUA",
	}
}

// lane5eProbeHeaders mirrors the desktop probe wiring: the relay headers plus
// its Referer, scoped to the URL the probe will actually fetch.
func lane5eProbeHeaders(opts *player.StreamOptions, target string) map[string]string {
	return relayAudioProbeHeadersForTarget(relayAudioProbeHeaders(opts.Headers, opts.Referer), opts.URL, target)
}

// TestLane5EHLSAudioProbeScopesCredentialsAcrossOrigins pins Codex 6.2 Lane 5
// #1: when HLS preselection picks a variant on another origin, the probe must
// not carry the master playlist's origin-scoped headers (Authorization,
// Cookie, Proxy-Authorization, Referer) to that origin. Same-origin variants
// still receive them, exactly like the relay's own redirect scoping.
func TestLane5EHLSAudioProbeScopesCredentialsAcrossOrigins(t *testing.T) {
	t.Run("cross-origin variant drops master credentials", func(t *testing.T) {
		variantSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(lane5eMediaPlaylist))
		}))
		defer variantSrv.Close()
		masterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = fmt.Fprintf(w, lane5eMasterBody, variantSrv.URL+"/v.m3u8")
		}))
		defer masterSrv.Close()

		opts := &player.StreamOptions{
			URL:             masterSrv.URL + "/master.m3u8",
			HLSPreselect:    true,
			AudioTrackIndex: 2,
			Headers:         lane5eCredentialHeaders(),
			Referer:         "https://portal.example/",
		}
		variantURL := variantSrv.URL + "/v.m3u8"
		var probedTarget string
		var probedHdrs map[string]string
		fellBack := validateRestoredRelayAudioTrack(t.Context(), opts, func(ctx context.Context) (*player.HLSResolution, error) {
			return player.ResolveHLSPreselect(ctx, masterSrv.Client(), opts.URL, player.DPIMain, nil, "")
		}, func(ctx context.Context, target string) (*player.StreamMetrics, error) {
			probedTarget = target
			probedHdrs = lane5eProbeHeaders(opts, target)
			return lane5cProbeTracks(3)(ctx)
		})
		if fellBack || opts.AudioTrackIndex != 2 {
			t.Fatalf("validated ordinal = (fellBack=%t index=%d), want the confirmed track 2", fellBack, opts.AudioTrackIndex)
		}
		if probedTarget != variantURL {
			t.Fatalf("probe target = %q, want the cross-origin variant %q", probedTarget, variantURL)
		}
		if got := probedHdrs["User-Agent"]; got != "TestUA" {
			t.Fatalf("probe User-Agent = %q, want TestUA (safe cross-origin header)", got)
		}
		for _, name := range []string{"Authorization", "Cookie", "Referer"} {
			if _, ok := probedHdrs[name]; ok {
				t.Fatalf("probe leaked %s to the cross-origin variant: %+v", name, probedHdrs)
			}
		}
		// The confirmed variant is pinned, and the pinned open must stay scoped.
		if opts.URL != variantURL {
			t.Fatalf("confirmed variant was not pinned: URL=%q want %q", opts.URL, variantURL)
		}
		for _, name := range []string{"Authorization", "Cookie"} {
			if _, ok := opts.Headers[name]; ok {
				t.Fatalf("pinned cross-origin open kept %s: %+v", name, opts.Headers)
			}
		}
		if opts.Headers["User-Agent"] != "TestUA" {
			t.Fatalf("pinned open dropped the safe User-Agent: %+v", opts.Headers)
		}
		if opts.Referer != "" {
			t.Fatalf("pinned cross-origin open kept Referer %q", opts.Referer)
		}
	})

	t.Run("fusion companion leg drops master credentials", func(t *testing.T) {
		variantSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(lane5eMediaPlaylist))
		}))
		defer variantSrv.Close()
		masterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = fmt.Fprintf(w, lane5eMasterBody, variantSrv.URL+"/audio.m3u8")
		}))
		defer masterSrv.Close()

		// The companion is a separate stream with its own origin and headers.
		aOpts := &player.StreamOptions{
			URL:             masterSrv.URL + "/audio-master.m3u8",
			HLSPreselect:    true,
			AudioTrackIndex: 2,
			Headers:         lane5eCredentialHeaders(),
			Referer:         "https://portal.example/",
		}
		var probedHdrs map[string]string
		fellBack := validateRestoredRelayAudioTrack(t.Context(), aOpts, func(ctx context.Context) (*player.HLSResolution, error) {
			return player.ResolveHLSPreselect(ctx, masterSrv.Client(), aOpts.URL, player.DPIMain, nil, "")
		}, func(ctx context.Context, target string) (*player.StreamMetrics, error) {
			probedHdrs = lane5eProbeHeaders(aOpts, target)
			return lane5cProbeTracks(3)(ctx)
		})
		if fellBack || aOpts.AudioTrackIndex != 2 {
			t.Fatalf("companion ordinal = (fellBack=%t index=%d), want the confirmed track 2", fellBack, aOpts.AudioTrackIndex)
		}
		for _, name := range []string{"Authorization", "Cookie", "Referer"} {
			if _, ok := probedHdrs[name]; ok {
				t.Fatalf("companion probe leaked %s across origins: %+v", name, probedHdrs)
			}
		}
		if aOpts.URL != variantSrv.URL+"/audio.m3u8" {
			t.Fatalf("companion variant was not pinned: URL=%q", aOpts.URL)
		}
		if _, ok := aOpts.Headers["Authorization"]; ok {
			t.Fatalf("pinned companion open kept Authorization: %+v", aOpts.Headers)
		}
	})

	t.Run("same-origin variant keeps credentials", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			if r.URL.Path == "/master.m3u8" {
				_, _ = fmt.Fprintf(w, lane5eMasterBody, "v.m3u8")
				return
			}
			_, _ = w.Write([]byte(lane5eMediaPlaylist))
		}))
		defer srv.Close()

		opts := &player.StreamOptions{
			URL:             srv.URL + "/master.m3u8",
			HLSPreselect:    true,
			AudioTrackIndex: 2,
			Headers:         lane5eCredentialHeaders(),
			Referer:         "https://portal.example/",
		}
		var probedHdrs map[string]string
		fellBack := validateRestoredRelayAudioTrack(t.Context(), opts, func(ctx context.Context) (*player.HLSResolution, error) {
			return player.ResolveHLSPreselect(ctx, srv.Client(), opts.URL, player.DPIMain, nil, "")
		}, func(ctx context.Context, target string) (*player.StreamMetrics, error) {
			probedHdrs = lane5eProbeHeaders(opts, target)
			return lane5cProbeTracks(3)(ctx)
		})
		if fellBack || opts.AudioTrackIndex != 2 {
			t.Fatalf("same-origin ordinal = (fellBack=%t index=%d), want 2", fellBack, opts.AudioTrackIndex)
		}
		if probedHdrs["Authorization"] != "Bearer secret" || probedHdrs["Cookie"] != "sid=test-cookie" ||
			probedHdrs["Referer"] != "https://portal.example/" {
			t.Fatalf("same-origin probe lost credentials: %+v", probedHdrs)
		}
		if opts.URL != srv.URL+"/v.m3u8" {
			t.Fatalf("same-origin variant was not pinned: URL=%q", opts.URL)
		}
		if opts.Headers["Authorization"] != "Bearer secret" || opts.Headers["Cookie"] != "sid=test-cookie" ||
			opts.Referer != "https://portal.example/" {
			t.Fatalf("same-origin pinned open lost credentials: %s referer=%q", opts.Headers, opts.Referer)
		}
	})

	t.Run("cross-origin target URL drops userinfo", func(t *testing.T) {
		got := relayAudioScopedTargetURL(
			"https://user:pw@portal.example/master.m3u8",
			"https://user:pw@cdn.other.example/v.m3u8")
		if strings.Contains(got, "user:pw@") {
			t.Fatalf("cross-origin probe target kept URL userinfo: %q", got)
		}
		same := relayAudioScopedTargetURL(
			"https://user:pw@portal.example/master.m3u8",
			"https://user:pw@portal.example/v.m3u8")
		if same != "https://user:pw@portal.example/v.m3u8" {
			t.Fatalf("same-origin target userinfo was stripped: %q", same)
		}
	})
}

// TestLane5EHLSAudioValidationPinsConfirmedVariant pins Codex 6.2 Lane 5 #2:
// after ffprobe confirms the saved ordinal on a directly preselected variant,
// the relay must open that exact variant. Otherwise StartSession refetches the
// master and a changed playlist can select a variant that lacks the confirmed
// ordinal, muting playback through `-map 0:a:<idx>?`.
func TestLane5EHLSAudioValidationPinsConfirmedVariant(t *testing.T) {
	t.Run("primary leg opens the confirmed variant", func(t *testing.T) {
		var mu sync.Mutex
		currentVariant := "/a.m3u8"
		masterHits := 0
		variantSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(lane5eMediaPlaylist))
		}))
		defer variantSrv.Close()
		masterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			masterHits++
			variant := currentVariant
			mu.Unlock()
			if r.URL.Path != "/master.m3u8" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = fmt.Fprintf(w, lane5eMasterBody, variantSrv.URL+variant)
		}))
		defer masterSrv.Close()

		opts := &player.StreamOptions{
			URL:             masterSrv.URL + "/master.m3u8",
			HLSPreselect:    true,
			AudioTrackIndex: 2,
			Headers:         lane5eCredentialHeaders(),
			Referer:         "https://portal.example/",
		}
		masterURL := opts.URL
		resolve := func(ctx context.Context) (*player.HLSResolution, error) {
			return player.ResolveHLSPreselect(ctx, masterSrv.Client(), masterURL, player.DPIMain, nil, "")
		}
		variantA := variantSrv.URL + "/a.m3u8"
		fellBack := validateRestoredRelayAudioTrack(t.Context(), opts, resolve, func(ctx context.Context, target string) (*player.StreamMetrics, error) {
			if target != variantA {
				t.Fatalf("probe target = %q, want variant A %q", target, variantA)
			}
			return lane5cProbeTracks(3)(ctx)
		})
		if fellBack || opts.AudioTrackIndex != 2 {
			t.Fatalf("validated ordinal = (fellBack=%t index=%d), want 2", fellBack, opts.AudioTrackIndex)
		}
		if opts.URL != variantA {
			t.Fatalf("confirmed variant was not pinned: URL=%q want %q", opts.URL, variantA)
		}

		// The master now points at a 1-track variant, exactly the TOCTOU window.
		mu.Lock()
		currentVariant = "/b.m3u8"
		mu.Unlock()
		res, err := resolve(t.Context())
		if err != nil || res == nil || res.URL != variantSrv.URL+"/b.m3u8" {
			t.Fatalf("master re-resolution = (%+v, %v), want the changed variant B", res, err)
		}

		// StartSession must open the pinned variant A and never fetch the master.
		// The audio ordinal is zeroed only to keep this assertion on the
		// HTTP-proxy path; the pin itself already happened and is what the
		// registry under test protects.
		sessionOpts := *opts
		sessionOpts.AudioTrackIndex = 0
		sessionOpts.ExplicitAudioTrack = false
		relay := player.NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		mu.Lock()
		masterHits = 0
		mu.Unlock()
		sess, err := relay.StartSession(ctx, sessionOpts)
		if err != nil {
			t.Fatalf("StartSession on the pinned variant: %v", err)
		}
		defer sess.Stop()
		if sess.OriginalURL != variantA {
			t.Fatalf("StartSession opened %q, want the validated variant A %q", sess.OriginalURL, variantA)
		}
		mu.Lock()
		hits := masterHits
		mu.Unlock()
		if hits != 0 {
			t.Fatalf("StartSession fetched the master %d time(s) after the variant was pinned", hits)
		}
	})

	t.Run("fusion companion leg opens the confirmed variant", func(t *testing.T) {
		variantSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(lane5eMediaPlaylist))
		}))
		defer variantSrv.Close()
		masterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = fmt.Fprintf(w, lane5eMasterBody, variantSrv.URL+"/audio-a.m3u8")
		}))
		defer masterSrv.Close()

		aOpts := &player.StreamOptions{
			URL:             masterSrv.URL + "/audio-master.m3u8",
			HLSPreselect:    true,
			AudioTrackIndex: 2,
			Headers:         lane5eCredentialHeaders(),
		}
		fellBack := validateRestoredRelayAudioTrack(t.Context(), aOpts, func(ctx context.Context) (*player.HLSResolution, error) {
			return player.ResolveHLSPreselect(ctx, masterSrv.Client(), aOpts.URL, player.DPIMain, nil, "")
		}, func(ctx context.Context, target string) (*player.StreamMetrics, error) {
			return lane5cProbeTracks(3)(ctx)
		})
		if fellBack || aOpts.AudioTrackIndex != 2 {
			t.Fatalf("companion ordinal = (fellBack=%t index=%d), want 2", fellBack, aOpts.AudioTrackIndex)
		}
		if aOpts.URL != variantSrv.URL+"/audio-a.m3u8" {
			t.Fatalf("companion variant was not pinned: URL=%q", aOpts.URL)
		}
	})

	t.Run("unconfirmed ordinal keeps the master URL", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			if r.URL.Path == "/master.m3u8" {
				_, _ = fmt.Fprintf(w, lane5eMasterBody, "v.m3u8")
				return
			}
			_, _ = w.Write([]byte(lane5eMediaPlaylist))
		}))
		defer srv.Close()
		opts := &player.StreamOptions{URL: srv.URL + "/master.m3u8", HLSPreselect: true, AudioTrackIndex: 2}
		fellBack := validateRestoredRelayAudioTrack(t.Context(), opts, func(ctx context.Context) (*player.HLSResolution, error) {
			return player.ResolveHLSPreselect(ctx, srv.Client(), opts.URL, player.DPIMain, nil, "")
		}, func(ctx context.Context, target string) (*player.StreamMetrics, error) {
			return lane5cProbeTracks(1)(ctx)
		})
		if !fellBack || opts.AudioTrackIndex != 0 {
			t.Fatalf("unconfirmed ordinal = (fellBack=%t index=%d), want a default-audio fallback", fellBack, opts.AudioTrackIndex)
		}
		if opts.URL != srv.URL+"/master.m3u8" {
			t.Fatalf("unconfirmed ordinal pinned the variant anyway: URL=%q", opts.URL)
		}
	})

	t.Run("master with Set-Cookie falls back to default audio instead of unpinned ordinal", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			if r.URL.Path == "/master.m3u8" {
				http.SetCookie(w, &http.Cookie{Name: "token", Value: "abc"})
				_, _ = fmt.Fprintf(w, lane5eMasterBody, "v.m3u8")
				return
			}
			_, _ = w.Write([]byte(lane5eMediaPlaylist))
		}))
		defer srv.Close()
		opts := &player.StreamOptions{URL: srv.URL + "/master.m3u8", HLSPreselect: true, AudioTrackIndex: 2}
		probed := false
		fellBack := validateRestoredRelayAudioTrack(t.Context(), opts, func(ctx context.Context) (*player.HLSResolution, error) {
			return player.ResolveHLSPreselect(ctx, srv.Client(), opts.URL, player.DPIMain, nil, "")
		}, func(ctx context.Context, target string) (*player.StreamMetrics, error) {
			probed = true
			return lane5cProbeTracks(3)(ctx)
		})
		if !fellBack || opts.AudioTrackIndex != 0 {
			t.Fatalf("Set-Cookie master = (fellBack=%t index=%d), want safe fallback to default audio", fellBack, opts.AudioTrackIndex)
		}
		if opts.URL != srv.URL+"/master.m3u8" {
			t.Fatalf("Set-Cookie master pinned variant: URL=%q", opts.URL)
		}
		if probed {
			t.Fatal("Set-Cookie unpinnable master should fall back before probing")
		}
	})
}

// TestLane5ERelayFallbackUpdatesStaleActiveOrdinal pins Codex 6.2 Lane 5 #3:
// a native engine that fell back from saved track 2 to active 1 must not hide
// the relay's own fallback to default audio. The desired target stays 2 for a
// later handover, while the active ordinal follows the relay's real track 0.
func TestLane5ERelayFallbackUpdatesStaleActiveOrdinal(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	a.player.audioTrackIdx = 1
	a.player.audioTrackRestored = true
	a.player.audioTrackDesiredIdx = 2
	a.player.audioTrackDesiredSet = true

	a.applyRelayAudioStartupResult(true, 2)
	if a.player.audioTrackIdx != 0 {
		t.Fatalf("relay fallback left active track %d, want the relay's default audio 0", a.player.audioTrackIdx)
	}
	if a.player.audioTrackDesiredIdx != 2 || !a.player.audioTrackDesiredSet || !a.player.audioTrackRestored {
		t.Fatalf("relay fallback cleared the saved target = (desired=%d set=%t restored=%t), want (2, true, true)",
			a.player.audioTrackDesiredIdx, a.player.audioTrackDesiredSet, a.player.audioTrackRestored)
	}

	// A relay that did open the confirmed ordinal updates the stale active one.
	a.player.audioTrackIdx = 1
	a.applyRelayAudioStartupResult(false, 2)
	if a.player.audioTrackIdx != 2 || a.player.audioTrackDesiredIdx != 2 {
		t.Fatalf("confirmed relay track = (active=%d desired=%d), want (2, 2)",
			a.player.audioTrackIdx, a.player.audioTrackDesiredIdx)
	}

	// A startup superseded by a newer in-session selection is still ignored.
	a.player.audioTrackIdx = 1
	a.player.audioTrackRestored = false
	a.player.audioTrackDesiredIdx = -1
	a.applyRelayAudioStartupResult(true, 2)
	if a.player.audioTrackIdx != 1 {
		t.Fatalf("stale relay fallback overwrote the active selection %d", a.player.audioTrackIdx)
	}
}
