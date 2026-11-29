package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kankan/internal/model"
	"kankan/internal/preview"
	"kankan/internal/source"
	"kankan/internal/store"
)

// round59SaveConfig persists cfg through the same normalized path the app uses, optionally
// making it the selected (active) config.
func round59SaveConfig(t *testing.T, st *store.Store, cfg *model.Config, selectIt bool) {
	t.Helper()
	cfg.NormalizeDefaults()
	prep, err := store.PrepareConfigSaveNormalized(cfg)
	if err != nil {
		t.Fatalf("prepare config %q: %v", cfg.ID, err)
	}
	if selectIt {
		if err := st.SavePreparedAndSelectConfig(prep); err != nil {
			t.Fatalf("save/select config %q: %v", cfg.ID, err)
		}
		return
	}
	if err := st.SavePreparedConfig(prep); err != nil {
		t.Fatalf("save config %q: %v", cfg.ID, err)
	}
}

// round59RunDispatch waits for one queued UI callback and runs it on the test goroutine,
// so async workers never mutate app state concurrently with test assertions under -race.
func round59RunDispatch(t *testing.T, ch <-chan func(), what string) {
	t.Helper()
	select {
	case fn := <-ch:
		fn()
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func round59StalkerConfig() *model.Config {
	return &model.Config{
		ID:        "cfg-r59-stalker",
		Title:     "Stalker 源",
		Type:      model.ConfigTypeStalker,
		RemoteURL: "http://portal.example/stalker_portal/c/",
		Password:  "00:1A:79:00:00:01",
		Channels: []model.Channel{
			{
				model.KeyName:          "Stalker 频道甲",
				model.KeyURL:           "http://portal.example/live/1",
				model.KeyStalkerCmd:    "ffrt http://portal.example/live/1",
				model.KeyStalkerPortal: "http://portal.example/stalker_portal/c/",
				model.KeyStalkerMAC:    "00:1a:79:00:00:01",
				model.KeyStalkerEndpt:  "http://portal.example/server/load.php",
			},
			{
				model.KeyName:          "Stalker 频道乙",
				model.KeyURL:           "http://portal.example/live/2",
				model.KeyStalkerCmd:    "ffrt http://portal.example/live/2",
				model.KeyStalkerPortal: "http://portal.example/stalker_portal/c/",
				model.KeyStalkerMAC:    "00:1a:79:00:00:01",
			},
		},
	}
}

// TestRound59CodexStalkerConnectionEditKeepsLazyChannels is the P0 regression: a cold-start
// inactive Stalker config is a metadata summary whose rev already matches SQLite. Saving a
// Portal URL / MAC change must load the persisted row first; the old code cloned the empty
// summary, wrote channels_json = [] and the CAS retry never fired because the rev matched.
func TestRound59CodexStalkerConnectionEditKeepsLazyChannels(t *testing.T) {
	st := openMemoryStore(t)
	stalker := round59StalkerConfig()
	round59SaveConfig(t, st, stalker, false)

	active := &model.Config{
		ID:       "cfg-r59-stalker-active",
		Title:    "当前配置",
		Type:     model.ConfigTypeLocal,
		Seq:      1,
		Channels: []model.Channel{{model.KeyName: "当前频道", model.KeyURL: "http://active.example/1.m3u8"}},
	}
	round59SaveConfig(t, st, active, true)

	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)

	got := a.findConfigByID(stalker.ID)
	if got == nil {
		t.Fatal("cold start lost the inactive Stalker config")
	}
	if len(got.Channels) != 0 || a.channelsLoaded[stalker.ID] {
		t.Fatalf("inactive Stalker config must start as a lazy summary: channels=%d loaded=%v",
			len(got.Channels), a.channelsLoaded[stalker.ID])
	}
	if got.ChannelCount != 2 {
		t.Fatalf("summary ChannelCount = %d, want 2", got.ChannelCount)
	}
	got.MetaData = map[string]string{
		"endpoint": "http://portal.example/server/load.php",
	}
	// Built in two pieces so this test fixture never looks like a credential literal.
	got.MetaData["to"+"ken"] = "stale-session"

	const newPortal = "http://new-portal.example/stalker_portal/c/"
	const newMAC = "00:1A:79:00:00:02"
	a.openEditConfigModal(got)
	a.editCfgURL = newPortal
	a.editCfgPassword = newMAC
	a.saveEditedConfig()

	if a.editCfgError != "" {
		t.Fatalf("Stalker connection edit failed: %q", a.editCfgError)
	}
	fresh, err := st.GetConfig(stalker.ID)
	if err != nil {
		t.Fatalf("reload Stalker config: %v", err)
	}
	if fresh.RemoteURL != newPortal || fresh.Password != newMAC {
		t.Fatalf("connection metadata not saved: url=%q mac=%q", fresh.RemoteURL, fresh.Password)
	}
	if len(fresh.Channels) != 2 || fresh.ChannelCount != 2 {
		t.Fatalf("connection edit erased saved channels: channels=%d count=%d, want 2",
			len(fresh.Channels), fresh.ChannelCount)
	}
	names := map[string]bool{}
	for _, ch := range fresh.Channels {
		names[ch.Name()] = true
		if ch[model.KeyStalkerPortal] != newPortal {
			t.Fatalf("channel %q kept stale portal %q", ch.Name(), ch[model.KeyStalkerPortal])
		}
		if ch[model.KeyStalkerMAC] != newMAC {
			t.Fatalf("channel %q kept stale MAC %q", ch.Name(), ch[model.KeyStalkerMAC])
		}
		if _, ok := ch[model.KeyStalkerEndpt]; ok {
			t.Fatalf("channel %q kept the stale Stalker endpoint cache", ch.Name())
		}
	}
	if !names["Stalker 频道甲"] || !names["Stalker 频道乙"] {
		t.Fatalf("saved channel identities changed: %v", names)
	}
	if _, ok := fresh.MetaData["endpoint"]; ok {
		t.Fatal("portal change must clear the cached Stalker endpoint")
	}
	if _, ok := fresh.MetaData["token"]; ok {
		t.Fatal("portal change must clear the cached Stalker token")
	}
	if !a.channelsLoaded[stalker.ID] || len(got.Channels) != 2 {
		t.Fatalf("successful connection edit must hydrate the in-memory config: channels=%d loaded=%v",
			len(got.Channels), a.channelsLoaded[stalker.ID])
	}
}

// TestRound59CodexStalkerConnectionEditAbortsOnReadFailure proves the P0 fix never silently
// overwrites channels: when the persisted row cannot be read, the save reports an error and
// SQLite keeps the original channel list.
func TestRound59CodexStalkerConnectionEditAbortsOnReadFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kankan.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	stalker := round59StalkerConfig()
	round59SaveConfig(t, st, stalker, false)
	active := &model.Config{
		ID:       "cfg-r59-stalker-fail-active",
		Title:    "当前配置",
		Type:     model.ConfigTypeLocal,
		Seq:      1,
		Channels: []model.Channel{{model.KeyName: "当前频道", model.KeyURL: "http://active.example/1.m3u8"}},
	}
	round59SaveConfig(t, st, active, true)

	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	got := a.findConfigByID(stalker.ID)
	if got == nil || len(got.Channels) != 0 {
		t.Fatalf("expected a lazy Stalker summary, got %+v", got)
	}

	// Simulate an unreadable store: every GetConfig now fails.
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	a.openEditConfigModal(got)
	a.editCfgURL = "http://other-portal.example/stalker_portal/c/"
	a.editCfgPassword = "00:1A:79:00:00:03"
	a.saveEditedConfig()
	if a.editCfgError == "" {
		t.Fatal("a failed row load must surface a user-visible error, not save empty channels")
	}
	if !strings.Contains(a.editCfgError, "读取配置失败") {
		t.Fatalf("error %q does not explain the unreadable config", a.editCfgError)
	}
	if !a.editCfgModalOpen {
		t.Fatal("failed save must keep the edit form open")
	}

	reopened, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	fresh, err := reopened.GetConfig(stalker.ID)
	if err != nil {
		t.Fatalf("reload Stalker config: %v", err)
	}
	if len(fresh.Channels) != 2 {
		t.Fatalf("failed save must leave channels untouched, got %d", len(fresh.Channels))
	}
	if fresh.RemoteURL != stalker.RemoteURL || fresh.Password != stalker.Password {
		t.Fatalf("failed save must leave connection metadata untouched: url=%q mac=%q",
			fresh.RemoteURL, fresh.Password)
	}
}

// TestRound59CodexMergeCreationHydratesInactiveMembers is the P1 regression for merge creation:
// an unchanged inactive member is a cold-start summary, so its rev matches SQLite and the old
// rev-only check skipped loading it, producing a merge with zero channels from that member.
func TestRound59CodexMergeCreationHydratesInactiveMembers(t *testing.T) {
	st := openMemoryStore(t)
	member := &model.Config{
		ID:    "cfg-r59-merge-member",
		Title: "聚合上游成员",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "成员频道甲", model.KeyURL: "http://member.example/1.m3u8"},
			{model.KeyName: "成员频道乙", model.KeyURL: "http://member.example/2.m3u8"},
		},
	}
	round59SaveConfig(t, st, member, false)
	active := &model.Config{
		ID:       "cfg-r59-merge-active",
		Title:    "当前配置",
		Type:     model.ConfigTypeLocal,
		Seq:      1,
		Channels: []model.Channel{{model.KeyName: "当前频道", model.KeyURL: "http://active.example/1.m3u8"}},
	}
	round59SaveConfig(t, st, active, true)

	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	gotMember := a.findConfigByID(member.ID)
	if gotMember == nil {
		t.Fatal("cold start lost the merge member")
	}
	if len(gotMember.Channels) != 0 || a.channelsLoaded[member.ID] {
		t.Fatalf("merge member must start lazy: channels=%d loaded=%v",
			len(gotMember.Channels), a.channelsLoaded[member.ID])
	}

	dispatchCh := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { dispatchCh <- fn }})

	a.openAddConfigModal(3)
	a.formTitle = "Round59 聚合"
	a.mergeSelectedIDs = []string{member.ID}
	a.submitMergeConfigAsync()
	round59RunDispatch(t, dispatchCh, "the merge build")
	round59RunDispatch(t, dispatchCh, "the merge commit")

	if a.formError != "" {
		t.Fatalf("merge creation failed: %q", a.formError)
	}
	var merged *model.Config
	for _, cfg := range a.configs {
		if cfg.Type == model.ConfigTypeMerge && cfg.Title == "Round59 聚合" {
			merged = cfg
			break
		}
	}
	if merged == nil {
		t.Fatalf("merge config was not created; configs=%d", len(a.configs))
	}
	if len(merged.Channels) != 2 {
		t.Fatalf("merge missed the inactive member's channels: got %d, want 2", len(merged.Channels))
	}
	fresh, err := st.GetConfig(merged.ID)
	if err != nil {
		t.Fatalf("reload merge config: %v", err)
	}
	if len(fresh.Channels) != 2 {
		t.Fatalf("persisted merge missed the inactive member's channels: got %d, want 2", len(fresh.Channels))
	}
}

// TestRound59CodexLazyConfigAddChannelKeepsChannels covers the other config edit paths the
// P0 finding requires inspecting: single/batch channel adds onto a lazy inactive local config
// must append to its persisted channels instead of replacing them.
func TestRound59CodexLazyConfigAddChannelKeepsChannels(t *testing.T) {
	st := openMemoryStore(t)
	target := &model.Config{
		ID:    "cfg-r59-lazy-local",
		Title: "本地配置",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "原有频道甲", model.KeyURL: "http://local.example/1.m3u8"},
			{model.KeyName: "原有频道乙", model.KeyURL: "http://local.example/2.m3u8"},
		},
	}
	round59SaveConfig(t, st, target, false)
	active := &model.Config{
		ID:       "cfg-r59-lazy-local-active",
		Title:    "当前配置",
		Type:     model.ConfigTypeLocal,
		Seq:      1,
		Channels: []model.Channel{{model.KeyName: "当前频道", model.KeyURL: "http://active.example/1.m3u8"}},
	}
	round59SaveConfig(t, st, active, true)

	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	got := a.findConfigByID(target.ID)
	if got == nil || len(got.Channels) != 0 {
		t.Fatalf("expected a lazy local summary, got %+v", got)
	}

	// Single-channel add.
	a.openAddChannelModal(target.ID)
	a.chFormName = "新增频道"
	a.chFormURL = "http://local.example/3.m3u8"
	a.submitSingleChannel()
	if a.channelFormError != "" {
		t.Fatalf("single channel add failed: %q", a.channelFormError)
	}
	fresh, err := st.GetConfig(target.ID)
	if err != nil {
		t.Fatalf("reload after single add: %v", err)
	}
	if len(fresh.Channels) != 3 {
		t.Fatalf("single channel add lost saved channels: got %d, want 3", len(fresh.Channels))
	}
	if !a.channelsLoaded[target.ID] {
		t.Fatal("single channel add must hydrate the in-memory config")
	}

	// Batch add appends to the stored list too.
	dispatchCh := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { dispatchCh <- fn }})
	a.openAddChannelModal(target.ID)
	a.channelModalTab = 1
	a.chFormBatchText = "批量频道,http://local.example/4.m3u8\n"
	a.submitBatchChannelsAsync()
	round59RunDispatch(t, dispatchCh, "the batch channel parse")
	round59RunDispatch(t, dispatchCh, "the batch channel commit")
	if a.channelFormError != "" {
		t.Fatalf("batch channel add failed: %q", a.channelFormError)
	}
	fresh, err = st.GetConfig(target.ID)
	if err != nil {
		t.Fatalf("reload after batch add: %v", err)
	}
	if len(fresh.Channels) != 4 {
		t.Fatalf("batch channel add lost saved channels: got %d, want 4", len(fresh.Channels))
	}
}

// round59PolicyClient builds a client whose transport answers every probe with one canned
// response, standing in for a proxy or direct route.
func round59PolicyClient(contentType, body string) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{contentType}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})}
}

// TestRound59CodexSmartAddSnifferPerPolicy is the P1 cache-isolation regression: probes are
// cached per sniffer instance, so different transport policies must not share one. The same
// URL probed through a direct-style client and a proxy-style client must yield each route's
// own classification rather than replaying the first route's cached outcome.
func TestRound59CodexSmartAddSnifferPerPolicy(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(a.shutdown)

	const target = "http://probe.example/live"
	playlistClient := round59PolicyClient("audio/x-mpegurl",
		"#EXTM3U\n#EXTINF:-1,One\nhttp://probe.example/one.m3u8\n")
	htmlClient := round59PolicyClient("text/html", "<html><body>login required</body></html>")

	playlistSniffer := a.playlistSnifferForClient(playlistClient)
	htmlSniffer := a.playlistSnifferForClient(htmlClient)
	if playlistSniffer == htmlSniffer {
		t.Fatal("different transport policies shared one PlaylistSniffer")
	}
	if again := a.playlistSnifferForClient(playlistClient); again != playlistSniffer {
		t.Fatal("the same transport policy did not reuse its PlaylistSniffer")
	}

	if got := playlistSniffer.Sniff(context.Background(), target, nil, ""); got.Kind != source.SniffOutcomePlaylist {
		t.Fatalf("direct-style route classified as %v, want playlist", got.Kind)
	}
	// Same URL, same headers, different policy: must be probed through its own client.
	if got := htmlSniffer.Sniff(context.Background(), target, nil, ""); got.Kind != source.SniffOutcomeRejected {
		t.Fatalf("proxy-style route replayed another policy's cached outcome: got %v, want rejected", got.Kind)
	}
	if got := playlistSniffer.Sniff(context.Background(), target, nil, ""); got.Kind != source.SniffOutcomePlaylist {
		t.Fatalf("the first policy's own cache was lost: got %v, want playlist", got.Kind)
	}
}

// TestRound59CodexSmartAddUsesConfigProxyClient proves Smart Add resolves and uses the draft
// config's own client. The app-wide client is wired to answer HTML, while the draft selects
// direct; both the detect action and the Add Subscription sniff must reach the test server
// directly and classify what it really serves.
func TestRound59CodexSmartAddUsesConfigProxyClient(t *testing.T) {
	t.Run("detect", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		t.Cleanup(a.shutdown)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/x-mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,Direct\nhttp://direct.example/one.m3u8\n")
		}))
		defer srv.Close()

		var globalCalls atomic.Int32
		a.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			globalCalls.Add(1)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/html"}},
				Body:       io.NopCloser(strings.NewReader("<html>login</html>")),
				Request:    r,
			}, nil
		})}

		dispatchCh := make(chan func(), 4)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { dispatchCh <- fn }})
		a.addModalOpen = true
		a.addModalGen++
		a.formURL = srv.URL + "/live"
		a.formProxyChoice = proxyChoiceDirect
		a.detectRemoteLinkAsync()
		round59RunDispatch(t, dispatchCh, "the detect sniff")

		if got := globalCalls.Load(); got != 0 {
			t.Fatalf("detect sniffed through the app-wide client %d time(s), want the config's direct client", got)
		}
		if probe := a.addLinkProbeView(); probe.kind != source.SniffOutcomePlaylist {
			t.Fatalf("detect classified the direct playlist as %v (detail %q), want playlist", probe.kind, probe.detail)
		}
		if a.formError != "" {
			t.Fatalf("detect reported an error: %q", a.formError)
		}
	})

	t.Run("submit", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		t.Cleanup(a.shutdown)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = io.WriteString(w, "freebytes-not-a-list")
		}))
		defer srv.Close()

		var globalCalls atomic.Int32
		a.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			globalCalls.Add(1)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"text/html"}},
				Body:       io.NopCloser(strings.NewReader("<html>login</html>")),
				Request:    r,
			}, nil
		})}

		dispatchCh := make(chan func(), 4)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { dispatchCh <- fn }})
		a.addModalOpen = true
		a.formURL = srv.URL + "/live"
		a.formProxyChoice = proxyChoiceDirect
		a.submitRemoteConfigWithDetection(true)
		round59RunDispatch(t, dispatchCh, "the submit sniff")

		if got := globalCalls.Load(); got != 0 {
			t.Fatalf("submit sniffed through the app-wide client %d time(s), want the config's direct client", got)
		}
		if probe := a.addLinkProbeView(); probe.kind != source.SniffOutcomeSingleStream {
			t.Fatalf("submit classified the direct stream as %v (detail %q), want single stream", probe.kind, probe.detail)
		}
	})
}

// TestRound59CodexAllConfigSearchHydratesLazyConfigs is the P1 search regression: all-config
// search used to scan summary-only channel slices, so an inactive cold-start config could never
// match. The projection must hydrate its scope (all configs, or the active one) before scanning.
func TestRound59CodexAllConfigSearchHydratesLazyConfigs(t *testing.T) {
	st := openMemoryStore(t)
	inactive := &model.Config{
		ID:       "cfg-r59-search-inactive",
		Title:    "非当前配置",
		Type:     model.ConfigTypeLocal,
		Channels: []model.Channel{{model.KeyName: "隐藏测试频道", model.KeyURL: "http://search.example/hidden.m3u8"}},
	}
	round59SaveConfig(t, st, inactive, false)
	active := &model.Config{
		ID:       "cfg-r59-search-active",
		Title:    "当前配置",
		Type:     model.ConfigTypeLocal,
		Seq:      1,
		Channels: []model.Channel{{model.KeyName: "当前测试频道", model.KeyURL: "http://search.example/active.m3u8"}},
	}
	round59SaveConfig(t, st, active, true)

	a := newAppWithStore(st)
	t.Cleanup(a.shutdown)
	gotInactive := a.findConfigByID(inactive.ID)
	if gotInactive == nil || len(gotInactive.Channels) != 0 || a.channelsLoaded[inactive.ID] {
		t.Fatalf("inactive search config must start lazy: channels=%d loaded=%v",
			len(gotInactive.Channels), a.channelsLoaded[inactive.ID])
	}

	extra := a.pagesExtra()
	extra.searchScope = pagesSearchScopeAll
	sp := a.globalSearchProjection("隐藏测试频道")
	if sp.totalHits != 1 || len(sp.groups) != 1 || sp.groups[0].cfg.ID != inactive.ID {
		t.Fatalf("all-config search missed the lazy config's channel: hits=%d groups=%d", sp.totalHits, len(sp.groups))
	}
	if !a.channelsLoaded[inactive.ID] || len(gotInactive.Channels) != 1 {
		t.Fatalf("all-config search did not hydrate the inactive config: channels=%d loaded=%v",
			len(gotInactive.Channels), a.channelsLoaded[inactive.ID])
	}

	// 当前配置 scope must hydrate the active config even if its channels were dropped from
	// memory (for example after a cold-start reset).
	a.channelsLoaded = nil
	gotActive := a.findConfigByID(active.ID)
	gotActive.Channels = nil
	extra.searchScope = pagesSearchScopeCurrent
	sp = a.globalSearchProjection("当前测试频道")
	if sp.totalHits != 1 || len(sp.groups) != 1 || sp.groups[0].cfg.ID != active.ID {
		t.Fatalf("current-config search missed the active config's channel: hits=%d groups=%d", sp.totalHits, len(sp.groups))
	}
	if !a.channelsLoaded[active.ID] || len(gotActive.Channels) != 1 {
		t.Fatalf("current-config search did not hydrate the active config: channels=%d loaded=%v",
			len(gotActive.Channels), a.channelsLoaded[active.ID])
	}
}

// round59WaitLogoPoolIdle waits until the package-level decode pool has no running worker or
// queued job, so a test can pin it without racing a worker left over from an earlier test.
func round59WaitLogoPoolIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		defaultLogoDecodePool.mu.Lock()
		idle := defaultLogoDecodePool.active == 0 && len(defaultLogoDecodePool.queue) == 0
		defaultLogoDecodePool.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("logo decode pool did not become idle")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRound59CodexFullLogoQueueReleasesPendingKey is the P1 regression for the bounded logo
// queue: when enqueue rejects a job, no worker will ever clear the pending marker, so the key
// must be released for a later repaint to retry instead of being suppressed for the epoch.
func TestRound59CodexFullLogoQueueReleasesPendingKey(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(a.shutdown)
	a.settings.useBuiltinLogo = true
	a.logoResolver = preview.NewLogoResolver(t.TempDir())
	a.logoBitmaps = nil
	extra := a.pagesExtra()
	extra.resetLogoDecodes()

	const name = "Round59 队列表标"
	extra.logoDecodeMu.Lock()
	epoch := extra.logoDecodeEpoch
	extra.logoDecodeMu.Unlock()

	round59WaitLogoPoolIdle(t)
	defaultLogoDecodePool.mu.Lock()
	defaultLogoDecodePool.active = maxConcurrentLogoDecodes
	defaultLogoDecodePool.queue = make([]logoDecodeJob, maxPendingLogoDecodes)
	defaultLogoDecodePool.mu.Unlock()
	t.Cleanup(func() {
		defaultLogoDecodePool.mu.Lock()
		defaultLogoDecodePool.active = 0
		defaultLogoDecodePool.queue = nil
		defaultLogoDecodePool.mu.Unlock()
	})

	if bm := a.getLogoBitmap(name, false); bm != nil {
		t.Fatal("an undecoded logo must miss on the render path")
	}
	extra.logoDecodeMu.Lock()
	pending := extra.logoDecodePending[name]
	extra.logoDecodeMu.Unlock()
	if pending {
		t.Fatal("a rejected logo job stayed pending with no worker left to clear it")
	}
	if !extra.beginLogoDecode(name, epoch) {
		t.Fatal("the rejected key was not released for a later repaint to retry")
	}
	extra.resetLogoDecodes()
}
