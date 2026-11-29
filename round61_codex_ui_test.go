package main

// Round61 Codex UI findings.
//
// P0 #1b (caller side): manual and batch merge refresh must hydrate every
// required member before snapshotting, because a member that stays a metadata
// summary contributes zero channels and the saved merge would silently drop the
// failed member's playlist.
// P1 #5 (UI side): a preview capture queued before the thumbnail bitmap cache is
// cleared must not recreate its entry when the UI callback runs afterwards.
// P2 #8: Smart Add's system-proxy sniffer must pin one captured proxy snapshot
// to both its cache key and its HTTP request.
// P2 #13 (caller side): a guide the foreground pass judged stale must be fetched
// with forceRefresh instead of being served from the same cache.

import (
	"context"
	"fmt"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/model"
	"kankan/internal/source"
)

// round61Config is a remote member with one playable channel.
func round61Config(id, title, remoteURL, channelName string) *model.Config {
	return &model.Config{
		ID:        id,
		Title:     title,
		Type:      model.ConfigTypeRemote,
		RemoteURL: remoteURL,
		Channels: []model.Channel{{
			model.KeyName: channelName,
			model.KeyURL:  "http://media.example/" + id + "/live.m3u8",
		}},
	}
}

// round61PersistedChannelNames lists the channel names SQLite holds for cfg.
func round61PersistedChannelNames(t *testing.T, st interface {
	GetConfig(string) (*model.Config, error)
}, id string) map[string]bool {
	t.Helper()
	cfg, err := st.GetConfig(id)
	if err != nil {
		t.Fatalf("reload config %q: %v", id, err)
	}
	names := make(map[string]bool, len(cfg.Channels))
	for _, ch := range cfg.Channels {
		names[ch.Name()] = true
	}
	return names
}

// TestRound61CodexMergeRefreshAbortsOnMemberHydrationFailure is the P0 #1b
// regression: with member B hydrated and member A's row unreadable, the old code
// built and saved a merge containing only B's channels, deleting A's channels
// from the persisted merge. Both the manual and the batch refresh must abort and
// leave SQLite untouched.
func TestRound61CodexMergeRefreshAbortsOnMemberHydrationFailure(t *testing.T) {
	st, path := round60FileStore(t)
	memberA := round61Config("cfg-r61-member-a", "成员甲", "http://provider.example/a.m3u", "成员甲频道")
	memberB := round61Config("cfg-r61-member-b", "成员乙", "http://provider.example/b.m3u", "成员乙频道")
	// B is listed first on purpose: the partial build the bug produced would keep
	// B's channels and drop A's.
	merge := &model.Config{
		ID:             "cfg-r61-merge",
		Title:          "聚合配置",
		Type:           model.ConfigTypeMerge,
		MergeSourceIDs: []string{memberB.ID, memberA.ID},
		Channels: []model.Channel{
			{model.KeyName: "成员乙频道", model.KeyURL: "http://media.example/cfg-r61-member-b/live.m3u8"},
			{model.KeyName: "成员甲频道", model.KeyURL: "http://media.example/cfg-r61-member-a/live.m3u8"},
		},
	}
	round59SaveConfig(t, st, memberA, false)
	round59SaveConfig(t, st, memberB, false)
	round59SaveConfig(t, st, merge, false)

	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	mergeCfg := a.findConfigByID(merge.ID)
	if mergeCfg == nil || len(mergeCfg.Channels) != 0 || a.channelsLoaded[merge.ID] {
		t.Fatalf("expected a lazy merge summary, got %+v loaded=%v", mergeCfg, a.channelsLoaded[merge.ID])
	}

	// Only member A becomes unreadable; B would hydrate fine, which is exactly the
	// shape that used to produce a partial merge.
	raw := round60RawDB(t, path)
	if _, err := raw.Exec(`UPDATE configs SET channels_json = '{broken' WHERE id = ?`, memberA.ID); err != nil {
		t.Fatalf("corrupt member A channels_json: %v", err)
	}

	// Manual refresh: aborts with a clear notice before any snapshot or save.
	a.refreshConfigAsync(mergeCfg)
	if a.busyMessage != "" {
		t.Fatalf("aborted merge refresh left a busy state %q", a.busyMessage)
	}
	if !round60HasNoticeContaining(a, "读取配置失败") {
		t.Fatalf("manual merge abort did not surface the hydration failure: %+v", a.scopedNotices)
	}
	if !a.channelsLoaded[memberB.ID] {
		t.Fatal("member B should have been hydrated before member A failed")
	}
	if a.channelsLoaded[memberA.ID] {
		t.Fatal("failed member hydration must not mark member A as loaded")
	}
	names := round61PersistedChannelNames(t, st, merge.ID)
	if !names["成员甲频道"] || !names["成员乙频道"] {
		t.Fatalf("manual merge abort persisted a partial playlist: %v", names)
	}

	// Batch refresh: the merge is counted as failed and never rebuilt.
	a.scopedNotices = nil
	a.refreshConfigIDsWithContextAsync(context.Background(), []string{merge.ID}, false)
	if a.busyMessage != "" {
		t.Fatalf("aborted batch merge refresh left a busy state %q", a.busyMessage)
	}
	if !round60HasNoticeContaining(a, "个配置刷新失败") {
		t.Fatalf("batch merge abort was not counted as failed: %+v", a.scopedNotices)
	}
	names = round61PersistedChannelNames(t, st, merge.ID)
	if !names["成员甲频道"] || !names["成员乙频道"] {
		t.Fatalf("batch merge abort persisted a partial playlist: %v", names)
	}
}

// TestRound61CodexPreClearThumbnailCaptureStaysDropped is the P1 #5 UI
// regression: a capture queued before the bitmap cache was cleared must not put
// its stale ui.Bitmap back when its UI callback runs after the clear.
func TestRound61CodexPreClearThumbnailCaptureStaysDropped(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))

	t.Run("explicit clear invalidates queued capture", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		t.Cleanup(a.shutdown)
		a.thumbBitmaps["stale"] = nil
		a.pagesExtra().thumbLRU.touch("stale")

		bmGen := a.thumbBitmapGen
		a.clearThumbBitmaps()
		if len(a.thumbBitmaps) != 0 {
			t.Fatalf("clear left %d thumbnail bitmaps", len(a.thumbBitmaps))
		}
		if a.thumbBitmapGen == bmGen {
			t.Fatal("clear did not bump the thumbnail bitmap generation")
		}
		if lru := a.pagesExtra().thumbLRU; lru.index != nil || lru.order != nil {
			t.Fatal("clear did not reset the thumbnail LRU bookkeeping")
		}
		if a.applyThumbnailCapture(bmGen, "thumb-key", img) {
			t.Fatal("pre-clear capture was applied after the clear")
		}
		if _, ok := a.thumbBitmaps["thumb-key"]; ok {
			t.Fatal("pre-clear capture recreated the cleared bitmap entry")
		}

		// A capture queued after the clear still lands normally.
		if !a.applyThumbnailCapture(a.thumbBitmapGen, "thumb-key", img) {
			t.Fatal("post-clear capture was rejected")
		}
		if _, ok := a.thumbBitmaps["thumb-key"]; !ok {
			t.Fatal("post-clear capture did not populate the bitmap cache")
		}
	})

	t.Run("memory pressure invalidates queued capture", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		t.Cleanup(a.shutdown)
		a.thumbBitmaps["stale"] = nil

		bmGen := a.thumbBitmapGen
		a.handleMemoryPressure()
		if !a.previewPaused {
			t.Fatal("handleMemoryPressure did not pause previews")
		}
		if a.applyThumbnailCapture(bmGen, "thumb-key", img) {
			t.Fatal("pre-pressure capture was applied after the flush")
		}
		if _, ok := a.thumbBitmaps["thumb-key"]; ok {
			t.Fatal("pre-pressure capture recreated the cleared bitmap entry")
		}
	})
}

// round61ClearProxyEnv clears every proxy variable Go's system-proxy snapshot reads.
func round61ClearProxyEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy",
		"ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy",
	} {
		t.Setenv(name, "")
	}
}

// TestRound61CodexSmartAddSystemProxySnapshotPinsKeyAndRequest is the P2 #8
// regression: the system-proxy sniffer used to compute its cache key from one
// snapshot while its HTTP client resolved the live environment, so a proxy
// change between the two could store route B's result under route A's key. One
// snapshot must pin both.
func TestRound61CodexSmartAddSystemProxySnapshotPinsKeyAndRequest(t *testing.T) {
	round61ClearProxyEnv(t)

	var firstHits, secondHits atomic.Int32
	htmlProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstHits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><body>login required</body></html>")
	}))
	defer htmlProxy.Close()
	playlistProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits.Add(1)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,频道一\nhttp://media.example/1.m3u8\n")
	}))
	defer playlistProxy.Close()

	t.Setenv("HTTP_PROXY", htmlProxy.URL)
	t.Setenv("http_proxy", htmlProxy.URL)

	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(a.shutdown)
	a.settings.useSystemHTTPProxy = true
	a.settings.useCustomProxy = false

	const target = "http://smart-add-pinned.example/live"
	base := &http.Client{Transport: &http.Transport{}}

	keyBefore := a.playlistSnifferPolicyKey(nil, target)
	snifferBefore := a.playlistSnifferForRequest(nil, target, base)
	cache := a.playlistSnifferCache()
	cache.mu.Lock()
	entry, ok := cache.entries[keyBefore]
	cache.mu.Unlock()
	if !ok || entry.sniffer != snifferBefore {
		t.Fatal("system-proxy sniffer was not cached under the policy key built from its snapshot")
	}

	// Move the live proxy AFTER the key and the sniffer were built. The probe must
	// still use the snapshotted route (the first proxy).
	t.Setenv("HTTP_PROXY", playlistProxy.URL)
	t.Setenv("http_proxy", playlistProxy.URL)
	keyAfter := a.playlistSnifferPolicyKey(nil, target)
	if keyAfter == keyBefore {
		t.Fatal("a changed system proxy reused the previous policy key")
	}

	out := snifferBefore.Sniff(context.Background(), target, nil, "")
	if out.Kind != source.SniffOutcomeRejected {
		t.Fatalf("sniff outcome = %q, want rejected (the snapshotted proxy serves HTML)", out.Kind)
	}
	if firstHits.Load() == 0 {
		t.Fatal("probe did not route through the snapshotted proxy")
	}
	if secondHits.Load() != 0 {
		t.Fatal("probe followed the live HTTP_PROXY instead of the snapshotted proxy")
	}

	// A sniffer created after the change pins the new route and its own key.
	snifferAfter := a.playlistSnifferForRequest(nil, target, base)
	if snifferAfter == snifferBefore {
		t.Fatal("a changed system proxy reused the previous policy's sniffer")
	}
	out = snifferAfter.Sniff(context.Background(), target, nil, "")
	if out.Kind != source.SniffOutcomePlaylist {
		t.Fatalf("new snapshot outcome = %q, want playlist", out.Kind)
	}
	if secondHits.Load() == 0 {
		t.Fatal("new snapshot did not route through the new proxy")
	}
}

// TestRound61CodexSnifferEvictionClosesPinnedClients proves the cleanup attached
// to a policy entry runs when the bounded cache evicts it (and on clear), so a
// pinned system-proxy clone never leaks idle sockets.
func TestRound61CodexSnifferEvictionClosesPinnedClients(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(a.shutdown)

	var closed atomic.Int32
	cleanup := func() { closed.Add(1) }
	build := func() (*http.Client, func()) {
		return round60PolicyClient("<html></html>"), cleanup
	}
	for i := 0; i < maxPlaylistSniffersPerApp; i++ {
		a.playlistSnifferForPolicyKeyLazy(fmt.Sprintf("round61-policy-%d", i), build)
	}
	if got := closed.Load(); got != 0 {
		t.Fatalf("cleanup ran for %d live policies, want 0", got)
	}
	a.playlistSnifferForPolicyKeyLazy("round61-policy-extra", build)
	if got := closed.Load(); got != 1 {
		t.Fatalf("eviction ran %d cleanups, want 1", got)
	}

	a.clearPlaylistSniffers()
	if got, want := closed.Load(), int32(maxPlaylistSniffersPerApp+1); got != want {
		t.Fatalf("clear ran %d total cleanups, want %d", got, want)
	}
	if _, ok := playlistSnifferCaches.Load(a); ok {
		t.Fatal("clearPlaylistSniffers left the app's sniffer cache behind")
	}
}

// TestRound61CodexForegroundStaleGuideForcesRefetch is the P2 #13 caller-side
// regression: a guide that is still inside its cache TTL but older than the
// refresh interval must be refetched by the foreground pass, not replayed from
// the same cache entry that made it look stale.
func TestRound61CodexForegroundStaleGuideForcesRefetch(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, round59MainGuideXMLFor(time.Now()))
	}))
	defer srv.Close()

	a := round59MainEPGApp(t)
	ch := round59MainAddConfig(a, "cfg-r61-epg", srv.URL+"/guide.xml", "CCTV-1")
	a.activeConfigID = "cfg-r61-epg"
	a.player.configID = "cfg-r61-epg"
	a.player.channel = ch

	// Queue dispatched UI callbacks and run them on the test goroutine, so the
	// worker never mutates app state concurrently with the assertions.
	var queueMu sync.Mutex
	var pending []func()
	a.dispatchFn = func(fn func()) {
		queueMu.Lock()
		pending = append(pending, fn)
		queueMu.Unlock()
	}

	round59MainSeedGuide(t, a, ch)
	if got := hits.Load(); got != 1 {
		t.Fatalf("seed lookup made %d requests, want 1", got)
	}
	now := time.Now()
	if a.activeEPGStale(now) {
		t.Fatal("precondition: the seeded guide should be cached and fresh")
	}
	if !a.activeEPGStale(now.Add(31 * time.Minute)) {
		t.Fatal("precondition: the seeded guide should be stale after the 30-minute interval")
	}

	if !a.refreshActiveEPGOnForeground() {
		t.Fatal("foreground refresh did not start a guide lookup")
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		queueMu.Lock()
		queued := pending
		pending = nil
		queueMu.Unlock()
		for _, fn := range queued {
			fn()
		}
		if hits.Load() >= 2 && !a.player.epgLoading {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("foreground refresh never refetched the stale guide: requests=%d", hits.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRound61QuickPlaySniffUsesPerPlayProxyAndFailsClosed(t *testing.T) {
	var proxyHits atomic.Int32
	var gotAuth atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:-1,CCTV1\nhttp://stream.invalid/cctv1.m3u8\n")
	}))
	defer proxy.Close()

	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	var queueMu sync.Mutex
	var pending []func()
	a.dispatchFn = func(fn func()) {
		queueMu.Lock()
		pending = append(pending, fn)
		queueMu.Unlock()
	}

	const target = "http://unreachable.invalid/live/feed"
	a.quickPlayURL = target
	a.quickPlayHeaders = "Authorization: Bearer secret-token"
	a.quickPlayHTTPProxy = proxy.URL
	a.submitQuickPlayNetwork()

	deadline := time.Now().Add(5 * time.Second)
	for {
		queueMu.Lock()
		queued := pending
		pending = nil
		queueMu.Unlock()
		for _, fn := range queued {
			fn()
		}
		if p := a.quickLinkProbeSnapshot(); !p.checking && p.kind == source.SniffOutcomePlaylist {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Quick Play probe did not complete via per-play proxy: proxyHits=%d probe=%+v err=%q",
				proxyHits.Load(), a.quickLinkProbeSnapshot(), a.quickPlayError)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if proxyHits.Load() == 0 {
		t.Fatal("Quick Play probe bypassed the per-play HTTP proxy")
	}
	if auth, _ := gotAuth.Load().(string); auth != "Bearer secret-token" {
		t.Fatalf("proxy Authorization = %q, want Bearer secret-token", auth)
	}

	// Invalid per-play proxy must fail closed before starting any network probe.
	a.quickPlayHTTPProxy = "://bad-proxy"
	a.quickPlayError = ""
	a.submitQuickPlayNetwork()
	if a.quickPlayError == "" {
		t.Fatal("invalid Quick Play proxy did not fail closed")
	}
}

func TestRound61SnifferCacheValidatorRejectsDriftedNativeProxy(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:-1,CH\nhttp://example.invalid/live.m3u8\n")
	}))
	defer srv.Close()

	var valid atomic.Bool
	valid.Store(false)
	sniffer := source.NewPlaylistSniffer(srv.Client())
	sniffer.SetCacheValidator(func(string) bool { return valid.Load() })

	out1 := sniffer.Sniff(t.Context(), srv.URL+"/feed", nil, "")
	if out1.Kind != source.SniffOutcomePlaylist {
		t.Fatalf("first sniff = %+v, want playlist", out1)
	}
	// Drifted snapshot must not have cached the first outcome.
	valid.Store(true)
	_ = sniffer.Sniff(t.Context(), srv.URL+"/feed", nil, "")
	if hits.Load() != 2 {
		t.Fatalf("drifted sniff was wrongly cached: server hits=%d, want 2", hits.Load())
	}
	// Non-drifted snapshot caches normally.
	_ = sniffer.Sniff(t.Context(), srv.URL+"/feed", nil, "")
	if hits.Load() != 2 {
		t.Fatalf("valid sniff did not hit cache: server hits=%d, want 2", hits.Load())
	}
}
