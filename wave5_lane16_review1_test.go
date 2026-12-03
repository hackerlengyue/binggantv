package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/model"
	"binggantv/internal/store"
)

// Review #1 regression tests for Wave-5 Lane W5-16.

func wave5Lane16ReviewInlineDispatch(a *app) {
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { fn() }})
}

func wave5Lane16ReviewLastToast(a *app) string {
	if len(a.pendingToasts) == 0 {
		return ""
	}
	return a.pendingToasts[len(a.pendingToasts)-1].Title
}

// TestWave5Lane16Review1GuardedCastStopTearsDownPlayer covers Review #1 P2-1:
// Stop, an empty transport URI, and disabling the receiver in Settings must all
// tear the player session down while the guard proxy still identifies the cast
// as the active route, then close the proxy.
func TestWave5Lane16Review1GuardedCastStopTearsDownPlayer(t *testing.T) {
	const gen = 11
	const rawURL = "http://192.168.1.50:8080/live.m3u8"
	const guardURL = "http://127.0.0.1:45678/p/tok1.m3u8"

	newGuardedCast := func(t *testing.T, inlineDispatch bool) (*app, *dlnaGuardProxy) {
		t.Helper()
		a := newApp()
		a.disableVideoOpen = true
		if inlineDispatch {
			wave5Lane16ReviewInlineDispatch(a)
		}
		a.dlnaRecvRunning = true
		a.dlnaRecvGen = gen
		a.dlnaRecvActiveGen = gen
		a.dlnaActiveMediaGen = 1
		a.dlnaLastReceivedURL = rawURL
		ch := model.Channel{model.KeyName: "Cast", model.KeyURL: guardURL}
		a.player.channel = ch
		a.player.playlist = []model.Channel{ch}
		a.player.activeRoute = 0
		a.player.sessionActive = true
		a.player.playing = true
		a.player.isDLNAReceived = true
		a.player.dlnaMediaGen = 1
		p := &dlnaGuardProxy{gen: gen, originURL: rawURL, localURL: guardURL}
		dlnaGuardProxies.Store(a, p)
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.shutdown()
			dlnaGuardLastProxy.Delete(a)
		})
		return a, p
	}

	assertTornDown := func(t *testing.T, a *app, p *dlnaGuardProxy) {
		t.Helper()
		if a.player.sessionActive || a.player.playing || a.player.channel != nil {
			t.Fatalf("player session survived cast teardown: active=%v playing=%v channel=%v",
				a.player.sessionActive, a.player.playing, a.player.channel)
		}
		if a.dlnaLastReceivedURL != "" || a.player.isDLNAReceived {
			t.Fatalf("DLNA cast identity survived teardown: url=%q received=%v",
				a.dlnaLastReceivedURL, a.player.isDLNAReceived)
		}
		if !p.stopped.Load() {
			t.Fatal("guard proxy was not stopped")
		}
		if _, ok := dlnaGuardProxies.Load(a); ok {
			t.Fatal("guard proxy entry survived cast teardown")
		}
	}

	t.Run("Stop command", func(t *testing.T) {
		a, p := newGuardedCast(t, true)
		a.dlnaReceiverOnReceive(gen)(dlna.ReceivedMedia{Action: "Stop", MediaGen: 2})
		assertTornDown(t, a, p)
	})

	t.Run("empty transport URI", func(t *testing.T) {
		a, p := newGuardedCast(t, true)
		a.dlnaReceiverOnReceive(gen)(dlna.ReceivedMedia{
			Action:   "SetAVTransportURI",
			MediaGen: 2,
			URL:      "",
		})
		assertTornDown(t, a, p)
	})

	t.Run("receiver disabled in settings", func(t *testing.T) {
		a, p := newGuardedCast(t, false)
		a.stopDLNAReceiverFromSettings()
		assertTornDown(t, a, p)
	})
}

// TestWave5Lane16Review1RecentlyPlayedReplayReappliesGuard covers Review #1 P2-2:
// a guarded cast recorded in Recently Played must replay through the destination
// guard again, and a restricted destination must never open.
func TestWave5Lane16Review1RecentlyPlayedReplayReappliesGuard(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.disableVideoOpen = true
	wave5Lane16ReviewInlineDispatch(a)
	t.Cleanup(func() {
		a.stopDLNAGuardProxy()
		a.shutdown()
		dlnaGuardLastProxy.Delete(a)
	})

	const rawURL = "http://192.168.1.50:8080/live.m3u8"
	const guardURL = "http://127.0.0.1:54321/p/tok2.m3u8"
	a.dlnaLastReceivedURL = rawURL
	dlnaGuardProxies.Store(a, &dlnaGuardProxy{originURL: rawURL, localURL: guardURL})

	castCh := model.Channel{
		model.KeyName:              "投屏内容",
		model.KeyURL:               guardURL,
		model.KeyGroupTitle:        dlnaReceivedGroupTitle,
		model.KeySourceDirectProxy: "1",
	}
	castCh.EnsureKey()
	a.recordRecentlyPlayed("", castCh)

	list, err := st.ListRecentlyPlayed(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Channel.URL() != rawURL {
		t.Fatalf("Recently Played = %+v, want raw cast URL %q", list, rawURL)
	}
	// P2-2: explicit provenance must be preserved on the stored entry.
	if list[0].Channel[keyDLNAReceivedHistory] != "1" {
		t.Fatalf("stored cast entry lost provenance marker: %+v", list[0].Channel)
	}

	blockedCh := model.Channel{
		model.KeyName:              "被阻止的投屏",
		model.KeyURL:               "http://169.254.169.254/latest/meta-data/",
		model.KeyGroupTitle:        dlnaReceivedGroupTitle,
		model.KeySourceDirectProxy: "1",
		keyDLNAReceivedHistory:     "1",
	}
	blockedCh.EnsureKey()
	a.recordRecentlyPlayed("", blockedCh)

	view := ui.NewTester(func(c *ui.Context) {
		a.renderRecentlyPlayedStrip(c, lobeTokens(c))
	}, 1000, 140)

	if err := view.Click("投屏内容"); err != nil {
		t.Fatalf("click guarded cast pill: %v", err)
	}
	if a.player.channel == nil {
		t.Fatal("guarded cast replay did not open the player")
	}
	opened := a.player.channel.URL()
	if opened == rawURL || !strings.HasPrefix(opened, "http://127.0.0.1:") || !strings.Contains(opened, "/p/") {
		t.Fatalf("replayed cast URL = %q, want a fresh loopback guard URL", opened)
	}
	v, ok := dlnaGuardProxies.Load(a)
	if !ok {
		t.Fatal("replay did not install a guard proxy")
	}
	if p, _ := v.(*dlnaGuardProxy); p == nil || p.originURL != rawURL {
		t.Fatalf("guard proxy origin = %+v, want %q", v, rawURL)
	}

	// The restricted entry must be refused instead of being handed to the player.
	a.player.channel = nil
	a.player.sessionActive = false
	a.pendingToasts = nil
	if err := view.Click("被阻止的投屏"); err != nil {
		t.Fatalf("click blocked cast pill: %v", err)
	}
	if a.player.channel != nil || a.player.sessionActive {
		t.Fatalf("blocked cast replay reached the player: channel=%v active=%v",
			a.player.channel, a.player.sessionActive)
	}
	if got := wave5Lane16ReviewLastToast(a); !strings.Contains(got, "播放失败") {
		t.Fatalf("blocked cast replay toast = %q, want a playback-failure notice", got)
	}
}

// TestWave5Lane16Review1LANUploadConfirmRefusesRestoreGap covers Review #1 P2-3:
// confirming a queued LAN upload during the backup restore gap is refused both at
// confirmation time and under the restore lock at commit time, and the refused
// item keeps its byte reservation.
func TestWave5Lane16Review1LANUploadConfirmRefusesRestoreGap(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	wave5Lane16ReviewInlineDispatch(a)
	t.Cleanup(func() {
		a.storeRestorePending.Store(false)
		a.stopLANUploadServer()
		a.shutdown()
		dlnaGuardLastProxy.Delete(a)
	})

	a.openLANUploadModal()
	if a.lanServer == nil || a.lanURL == "" {
		t.Fatalf("openLANUploadModal failed: err=%q url=%q", a.lanError, a.lanURL)
	}
	payload := []byte("#EXTM3U\n#EXTINF:-1,LAN Review Channel\nhttp://192.168.1.10/live.m3u8\n")
	const boundary = "Wave5Lane16ReviewBoundary"
	var body bytes.Buffer
	body.WriteString("--" + boundary + "\r\n")
	body.WriteString("Content-Disposition: form-data; name=\"token\"\r\n\r\n")
	body.WriteString(a.lanServer.Token() + "\r\n")
	body.WriteString("--" + boundary + "\r\n")
	body.WriteString("Content-Disposition: form-data; name=\"title\"\r\n\r\n")
	body.WriteString("LAN Review Upload\r\n")
	body.WriteString("--" + boundary + "\r\n")
	body.WriteString("Content-Disposition: form-data; name=\"file\"; filename=\"lan-review.m3u\"\r\n")
	body.WriteString("Content-Type: application/octet-stream\r\n\r\n")
	body.Write(payload)
	body.WriteString("\r\n--" + boundary + "--\r\n")
	req, err := http.NewRequest(http.MethodPost, a.lanServer.UploadURL(), &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	req.Header.Set("X-Upload-Token", a.lanServer.Token())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST upload: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload status = %d", resp.StatusCode)
	}
	if len(a.lanPendingQueue) != 1 {
		t.Fatalf("pending queue = %d, want 1", len(a.lanPendingQueue))
	}
	prepared := a.lanPendingQueue[0].prepared
	cfgID := prepared.Config.ID

	// Confirmation-time refusal: keep the queue item and its reservation.
	jobs := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	firstHookEntered := make(chan struct{})
	firstHookRelease := make(chan struct{})
	var firstHookOnce sync.Once
	a.testBeforeStoreWrite = func() {
		firstHookOnce.Do(func() { close(firstHookEntered) })
		<-firstHookRelease
	}
	a.storeRestorePending.Store(true)
	a.confirmPendingLANUpload()
	select {
	case <-firstHookEntered:
		// The defect admitted a commit during the gap; drain it and report the
		// write deterministically instead of racing the worker.
		close(firstHookRelease)
		var completion func()
		select {
		case completion = <-jobs:
		case <-time.After(5 * time.Second):
			t.Fatal("admitted restore-gap upload never completed")
		}
		a.storeRestorePending.Store(false)
		completion()
		if _, err := st.GetConfig(cfgID); err == nil {
			t.Fatal("refused confirmation wrote the config during the restore gap")
		}
	case <-time.After(250 * time.Millisecond):
		// Correct behavior: the confirmation is refused synchronously and no
		// worker is started.
		a.testBeforeStoreWrite = nil
	}
	if len(a.lanPendingQueue) != 1 || a.lanPendingQueue[0].prepared != prepared {
		t.Fatal("restore-pending confirmation dropped the queued upload")
	}
	if a.lanConfirmBusy {
		t.Fatal("refused confirmation left lanConfirmBusy set")
	}
	if _, ok := lanPendingReleases.Load(prepared); !ok {
		t.Fatal("refused confirmation released the upload's byte reservation")
	}
	if _, err := st.GetConfig(cfgID); err == nil {
		t.Fatal("refused confirmation wrote the config during the restore gap")
	}
	if got := wave5Lane16ReviewLastToast(a); got != a.locText("正在导入...") {
		t.Fatalf("refusal toast = %q, want the standard restore-pending notice", got)
	}

	// Commit-time refusal: a restore published after confirmation is caught
	// under the restore lock, and a failed import that clears the flag without
	// bumping the epoch must not turn the aborted save into a success.
	a.storeRestorePending.Store(false)
	hookEntered := make(chan struct{})
	hookRelease := make(chan struct{})
	a.testBeforeStoreWrite = func() {
		close(hookEntered)
		<-hookRelease
	}
	a.pendingToasts = nil
	a.confirmPendingLANUpload()
	select {
	case <-hookEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("LAN upload commit never reached the write hook")
	}
	a.storeRestorePending.Store(true)
	close(hookRelease)

	var completion func()
	select {
	case completion = <-jobs:
	case <-time.After(5 * time.Second):
		t.Fatal("LAN upload commit completion never arrived")
	}
	a.storeRestorePending.Store(false) // failed import clears the gap without an epoch bump
	completion()

	if len(a.lanPendingQueue) != 1 || a.lanPendingQueue[0].prepared != prepared {
		t.Fatal("commit-time refusal dropped the queued upload")
	}
	if _, err := st.GetConfig(cfgID); err == nil {
		t.Fatal("commit-time refusal wrote the config during the restore gap")
	}
	if got := wave5Lane16ReviewLastToast(a); got != a.locText("正在导入...") {
		t.Fatalf("commit-time refusal toast = %q, want the standard restore-pending notice", got)
	}

	// Once the gap closes the same queued item confirms normally.
	a.testBeforeStoreWrite = nil
	a.pendingToasts = nil
	a.confirmPendingLANUpload()
	select {
	case completion = <-jobs:
	case <-time.After(5 * time.Second):
		t.Fatal("LAN upload success completion never arrived")
	}
	completion()
	if len(a.lanPendingQueue) != 0 {
		t.Fatalf("successful confirmation left %d queued uploads", len(a.lanPendingQueue))
	}
	saved, err := st.GetConfig(cfgID)
	if err != nil || saved == nil || saved.ChannelCount != 1 {
		t.Fatalf("confirmed LAN upload = %+v, err=%v, want one saved channel", saved, err)
	}
}

// TestWave5Lane16Review1AsyncModalSavesReportRestoreRefusal covers Review #1 P2-4:
// Add Channel, favorite, channel edit, and Stalker edit workers carry an explicit
// refusal to the UI instead of inferring success after a failed import clears
// storeRestorePending without advancing the epoch. The draft form stays open.
func TestWave5Lane16Review1AsyncModalSavesReportRestoreRefusal(t *testing.T) {
	runRefusedWorker := func(t *testing.T, a *app, jobs <-chan func(), start func()) {
		t.Helper()
		hookEntered := make(chan struct{})
		hookRelease := make(chan struct{})
		a.testBeforeStoreWrite = func() {
			close(hookEntered)
			<-hookRelease
		}
		start()
		select {
		case <-hookEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("save worker never reached the write hook")
		}
		a.storeRestorePending.Store(true)
		close(hookRelease)
		var completion func()
		select {
		case completion = <-jobs:
		case <-time.After(5 * time.Second):
			t.Fatal("save completion never arrived")
		}
		a.storeRestorePending.Store(false) // failed import: flag clears, epoch unchanged
		completion()
	}

	t.Run("add channel", func(t *testing.T) {
		st := openMemoryStore(t)
		cfg := &model.Config{ID: "cfg-add", Title: "Add", Type: model.ConfigTypeBlank, Selected: true}
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		a := newAppWithStore(st)
		jobs := make(chan func(), 4)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
		t.Cleanup(func() {
			a.storeRestorePending.Store(false)
			a.closeAddChannelModal()
			a.shutdown()
		})
		a.openAddChannelModal(cfg.ID)
		ch := model.Channel{model.KeyName: "Refused Add", model.KeyURL: "https://example.test/refused-add.m3u8"}
		runRefusedWorker(t, a, jobs, func() {
			if !a.commitAddedChannelToConfigAsync(a.findConfigByID(cfg.ID), ch, nil) {
				t.Fatal("add channel worker did not start")
			}
		})
		if !a.channelModalOpen {
			t.Fatal("aborted Add Channel save closed the draft form")
		}
		if strings.TrimSpace(a.channelFormError) == "" {
			t.Fatal("aborted Add Channel save reported no error")
		}
		if got := wave5Lane16ReviewLastToast(a); got != a.locText("正在导入...") {
			t.Fatalf("add channel refusal toast = %q", got)
		}
		saved, err := st.GetConfig(cfg.ID)
		if err != nil || len(saved.Channels) != 0 {
			t.Fatalf("aborted Add Channel save persisted channels: %+v err=%v", saved.Channels, err)
		}
	})

	t.Run("favorite edit", func(t *testing.T) {
		st := openMemoryStore(t)
		a := newAppWithStore(st)
		jobs := make(chan func(), 4)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
		t.Cleanup(func() {
			a.storeRestorePending.Store(false)
			a.clearEditChannelModalGen()
			a.shutdown()
		})
		ch := model.Channel{model.KeyName: "Fav", model.KeyURL: "https://example.test/fav.m3u8"}
		ch.EnsureKey()
		fav := model.Favorite{Key: "fav-key", Channel: ch}
		a.editChModalOpen = true
		a.editChOrigKey = "fav-key"
		a.bumpEditChannelModalGen()
		gen := a.editChannelModalGen()
		runRefusedWorker(t, a, jobs, func() {
			a.saveFavoriteCheckedAsync("fav-key", fav, fav, gen)
		})
		if !a.editChModalOpen {
			t.Fatal("aborted favorite save closed the draft form")
		}
		if strings.TrimSpace(a.editChError) == "" {
			t.Fatal("aborted favorite save reported no error")
		}
		if got := wave5Lane16ReviewLastToast(a); got != a.locText("正在导入...") {
			t.Fatalf("favorite refusal toast = %q", got)
		}
		if list, err := st.ListFavorites(); err != nil || len(list) != 0 {
			t.Fatalf("aborted favorite save persisted a row: %+v err=%v", list, err)
		}
	})

	t.Run("channel edit", func(t *testing.T) {
		st := openMemoryStore(t)
		ch := model.Channel{
			model.KeyEntryID: "ent-edit",
			model.KeyName:    "Edit Me",
			model.KeyURL:     "https://example.test/edit.m3u8",
		}
		ch.EnsureKey()
		cfg := &model.Config{
			ID:       "cfg-edit",
			Title:    "Edit",
			Type:     model.ConfigTypeBlank,
			Selected: true,
			Channels: []model.Channel{ch},
		}
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		a := newAppWithStore(st)
		jobs := make(chan func(), 4)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
		t.Cleanup(func() {
			a.storeRestorePending.Store(false)
			a.clearEditChannelModalGen()
			a.shutdown()
		})
		a.editChModalOpen = true
		a.editChCfgID = cfg.ID
		a.editChEntryID = ch.EntryID()
		a.editChOrigName = ch.Name()
		a.bumpEditChannelModalGen()
		target := a.findConfigByID(cfg.ID)
		runRefusedWorker(t, a, jobs, func() {
			a.saveEditedChannelAsync(target, channelEditForm{name: "Edited", rawURL: ch.URL(), group: ""})
		})
		if !a.editChModalOpen {
			t.Fatal("aborted channel edit closed the draft form")
		}
		if strings.TrimSpace(a.editChError) == "" {
			t.Fatal("aborted channel edit reported no error")
		}
		if got := wave5Lane16ReviewLastToast(a); got != a.locText("正在导入...") {
			t.Fatalf("channel edit refusal toast = %q", got)
		}
		saved, err := st.GetConfig(cfg.ID)
		if err != nil || saved.Channels[0].Name() != "Edit Me" {
			t.Fatalf("aborted channel edit persisted a rename: %+v err=%v", saved, err)
		}
	})

	t.Run("stalker edit", func(t *testing.T) {
		st := openMemoryStore(t)
		cfg := &model.Config{ID: "cfg-stalker", Title: "Portal", Type: model.ConfigTypeStalker, Selected: true}
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		a := newAppWithStore(st)
		jobs := make(chan func(), 4)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
		t.Cleanup(func() {
			a.storeRestorePending.Store(false)
			a.shutdown()
		})
		a.editCfgModalOpen = true
		a.editCfgID = cfg.ID
		a.addModalGen = 0
		cur := a.findConfigByID(cfg.ID)
		runRefusedWorker(t, a, jobs, func() {
			a.saveEditedStalkerConnectionAsync(cur, &model.Config{Title: "Changed"}, false)
		})
		if !a.editCfgModalOpen {
			t.Fatal("aborted Stalker edit closed the draft form")
		}
		if strings.TrimSpace(a.editCfgError) == "" {
			t.Fatal("aborted Stalker edit reported no error")
		}
		if got := wave5Lane16ReviewLastToast(a); got != a.locText("正在导入...") {
			t.Fatalf("Stalker edit refusal toast = %q", got)
		}
		saved, err := st.GetConfig(cfg.ID)
		if err != nil || saved.Title != "Portal" {
			t.Fatalf("aborted Stalker edit persisted a title: %+v err=%v", saved, err)
		}
	})
}

// TestWave5Lane16Review1OrdinaryLoopbackRelayNotMistakenForCast covers Review #1
// P3-5: only an exact known guard URL or explicit cast provenance may rewrite a
// history entry to the cast origin; an ordinary local relay serving /p/<name>
// must be preserved.
func TestWave5Lane16Review1OrdinaryLoopbackRelayNotMistakenForCast(t *testing.T) {
	a := newApp()
	t.Cleanup(func() {
		dlnaGuardLastProxy.Delete(a)
		a.shutdown()
	})
	const rawURL = "http://192.168.1.50:8080/live.m3u8"
	const knownGuardURL = "http://127.0.0.1:54321/p/tok5.m3u8"
	a.dlnaLastReceivedURL = rawURL
	dlnaGuardLastProxy.Store(a, dlnaGuardProxyIdentity{localURL: knownGuardURL, originURL: rawURL})

	relayCh := model.Channel{
		model.KeyName: "Local Relay",
		model.KeyURL:  "http://127.0.0.1:8080/p/local.m3u8",
	}
	relayCh.EnsureKey()
	a.recordRecentlyPlayed("", relayCh)
	if len(a.recentPlayed) != 1 || a.recentPlayed[0].Channel.URL() != relayCh.URL() {
		t.Fatalf("ordinary loopback relay was rewritten: %+v", a.recentPlayed)
	}

	// An exact match against the receiver's known guard URL is still cast media.
	exactCh := model.Channel{model.KeyName: "Exact Guard", model.KeyURL: knownGuardURL}
	exactCh.EnsureKey()
	a.recordRecentlyPlayed("", exactCh)
	var found bool
	for _, rec := range a.recentPlayed {
		if rec.Channel.Name() == "Exact Guard" {
			found = true
			if rec.Channel.URL() != rawURL {
				t.Fatalf("exact guard URL mapped to %q, want cast origin %q", rec.Channel.URL(), rawURL)
			}
			if rec.Channel[keyDLNAReceivedHistory] != "1" {
				t.Fatal("exact guard URL lost cast provenance")
			}
		}
	}
	if !found {
		t.Fatal("exact guard entry missing from Recently Played")
	}
}

// TestWave5Lane16Review1MergedRecentPreservesAlternateRoutes covers Review #1
// P3-6: refreshing a merged Recently Played entry keeps its alternate routes.
func TestWave5Lane16Review1MergedRecentPreservesAlternateRoutes(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)

	freshPrimary := model.Channel{
		model.KeyEntryID: "ent-merged",
		model.KeyName:    "Merged Channel",
		model.KeyURL:     "https://fresh.example/primary.m3u8",
	}
	freshPrimary.EnsureKey()
	alt := model.Channel{
		model.KeyEntryID: "ent-alt",
		model.KeyName:    "Alternate Route",
		model.KeyURL:     "https://alt.example/route.m3u8",
	}
	alt.EnsureKey()
	member := &model.Config{
		ID:       "member-merge",
		Title:    "Member",
		Type:     model.ConfigTypeBlank,
		Selected: true,
		Channels: []model.Channel{freshPrimary},
	}
	mergeCfg := &model.Config{
		ID:             "merge-recent",
		Title:          "Merge",
		Type:           model.ConfigTypeMerge,
		MergeSourceIDs: []string{member.ID},
		Selected:       true,
	}
	a.setConfigs([]*model.Config{member, mergeCfg})

	stored := model.Channel{
		model.KeyEntryID:       "ent-merged",
		model.KeyName:          "Merged Channel",
		model.KeyURL:           "https://old.example/primary.m3u8",
		model.KeyMergeSourceID: member.ID,
	}
	stored.EnsureKey()
	stored.SetSubChannels([]model.Channel{alt})
	if got := len(stored.SubChannels()); got != 1 {
		t.Fatalf("fixture alternate routes = %d, want 1", got)
	}

	rec := model.RecentlyPlay{Key: stored.Key(), ConfigID: mergeCfg.ID, Channel: stored}
	resolved := a.resolveRecentChannel(rec)
	if resolved.URL() != freshPrimary.URL() {
		t.Fatalf("resolved primary URL = %q, want refreshed %q", resolved.URL(), freshPrimary.URL())
	}
	subs := resolved.SubChannels()
	if len(subs) != 1 || subs[0].URL() != alt.URL() {
		t.Fatalf("refreshed merged entry alternates = %+v, want the stored route %q", subs, alt.URL())
	}
}

// TestWave5Lane16Review1RestoreCheckpointAfterShutdownDrain covers Review #1
// P3-7: a restore that finishes after shutdown drained the cleanup registry must
// not leave an orphaned pending checkpoint snapshot.
func TestWave5Lane16Review1RestoreCheckpointAfterShutdownDrain(t *testing.T) {
	st := openMemoryStore(t)
	ch := model.Channel{
		model.KeyEntryID: "ent-checkpoint",
		model.KeyName:    "Checkpoint Channel",
		model.KeyURL:     "https://example.test/checkpoint.m3u8",
	}
	ch.EnsureKey()
	cfg := &model.Config{
		ID:       "cfg-checkpoint",
		Title:    "Checkpoint",
		Type:     model.ConfigTypeBlank,
		Selected: true,
		Channels: []model.Channel{ch},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := st.ExportBackup()
	if err != nil {
		t.Fatal(err)
	}
	backupPath := filepath.Join(t.TempDir(), "backup.json")
	if err := os.WriteFile(backupPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	a := newAppWithStore(st)
	a.shutdownStoreWriteTimeout = 10 * time.Millisecond
	jobs := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	a.ensureAppShutdownCleanup()
	t.Cleanup(func() {
		a.storeRestorePending.Store(false)
		pendingRestoreCheckpoints.Delete(a)
		appShutdownCleanupOnce.Delete(a)
		dlnaGuardLastProxy.Delete(a)
	})

	hookEntered := make(chan struct{})
	hookRelease := make(chan struct{})
	a.testBeforeStoreWrite = func() {
		close(hookEntered)
		<-hookRelease
	}
	a.backupBusy = true
	a.importBackupFromPathAsync(st, backupPath, store.BackupRestoreReplace, "English")
	select {
	case <-hookEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("backup restore never reached the write hook")
	}

	shutdownDone := make(chan struct{})
	go func() {
		a.shutdown()
		close(shutdownDone)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, registered := appShutdownCleanupOnce.Load(a); !registered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("shutdown never drained the cleanup registry")
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(hookRelease)

	// The restore publishes its apply callback only after snapshotting the
	// restored checkpoints; receiving it proves the snapshot stage ran.
	select {
	case <-jobs:
	case <-time.After(5 * time.Second):
		t.Fatal("restore never finished after shutdown")
	}
	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not finish")
	}
	if v, ok := pendingRestoreCheckpoints.Load(a); ok {
		t.Fatalf("restore registered checkpoint cleanup after shutdown drained the registry: %+v", v)
	}
}

// TestWave5Lane16Review1DLNAGuardSetupOffUIThread covers Review #1 P3-8: the DNS
// pre-check and guard-proxy setup run off the UI thread, and a completion whose
// receiver or media generation was superseded discards the proxy.
func TestWave5Lane16Review1DLNAGuardSetupOffUIThread(t *testing.T) {
	oldLookup := dlnaGuardResolveHost
	t.Cleanup(func() { dlnaGuardResolveHost = oldLookup })

	newAsyncCastApp := func(t *testing.T) (*app, chan func()) {
		t.Helper()
		a := newApp()
		a.disableVideoOpen = true
		jobs := make(chan func(), 16)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
		a.dlnaRecvRunning = true
		a.dlnaRecvGen = 21
		a.dlnaRecvActiveGen = 21
		t.Cleanup(func() {
			a.stopDLNAGuardProxy()
			a.shutdown()
			dlnaGuardLastProxy.Delete(a)
			dlnaCastGuardJobs.Range(func(k, _ any) bool {
				if key, ok := k.(dlnaCastGuardJobKey); ok && key.app == a {
					dlnaCastGuardJobs.Delete(k)
				}
				return true
			})
		})
		return a, jobs
	}

	t.Run("UI callback does not wait for DNS and the guard applies", func(t *testing.T) {
		var once sync.Once
		started := make(chan struct{})
		release := make(chan struct{})
		dlnaGuardResolveHost = func(ctx context.Context, _ string) ([]netip.Addr, error) {
			once.Do(func() { close(started) })
			select {
			case <-release:
				return []netip.Addr{netip.MustParseAddr("192.168.1.50")}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		a, jobs := newAsyncCastApp(t)
		const rawURL = "http://nas:5000/live.m3u8"
		recv := a.dlnaReceiverOnReceive(21)

		recv(dlna.ReceivedMedia{Action: "SetAVTransportURI", MediaGen: 31, Title: "Host Cast", URL: rawURL})
		var uiCallback func()
		select {
		case uiCallback = <-jobs:
		case <-time.After(5 * time.Second):
			t.Fatal("receiver UI callback never arrived")
		}
		begin := time.Now()
		uiCallback()
		if elapsed := time.Since(begin); elapsed > 150*time.Millisecond {
			t.Fatalf("receiver UI callback blocked %v on the DNS pre-check; want it off-thread", elapsed)
		}
		if a.player.channel != nil {
			t.Fatal("player opened before the asynchronous guard finished")
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("guard setup never started")
		}
		close(release)
		var completion func()
		select {
		case completion = <-jobs:
		case <-time.After(5 * time.Second):
			t.Fatal("guard completion never arrived")
		}
		completion()
		if a.player.channel == nil {
			t.Fatal("guard completion did not open the cast")
		}
		opened := a.player.channel.URL()
		if opened == rawURL || !strings.HasPrefix(opened, "http://127.0.0.1:") || !strings.Contains(opened, "/p/") {
			t.Fatalf("cast URL = %q, want the loopback guard URL", opened)
		}
		if a.dlnaLastReceivedURL != rawURL {
			t.Fatalf("dlnaLastReceivedURL = %q, want %q", a.dlnaLastReceivedURL, rawURL)
		}
	})

	t.Run("superseded media generation discards the proxy", func(t *testing.T) {
		var once sync.Once
		started := make(chan struct{})
		release := make(chan struct{})
		dlnaGuardResolveHost = func(ctx context.Context, _ string) ([]netip.Addr, error) {
			once.Do(func() { close(started) })
			select {
			case <-release:
				return []netip.Addr{netip.MustParseAddr("192.168.1.50")}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		a, jobs := newAsyncCastApp(t)
		const rawURL = "http://nas:5000/next.m3u8"
		recv := a.dlnaReceiverOnReceive(21)

		recv(dlna.ReceivedMedia{Action: "SetAVTransportURI", MediaGen: 41, Title: "Host Cast", URL: rawURL})
		var uiCallback func()
		select {
		case uiCallback = <-jobs:
		case <-time.After(5 * time.Second):
			t.Fatal("receiver UI callback never arrived")
		}
		uiCallback()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("guard setup never started")
		}
		// A Stop advances the media generation before the worker completes.
		recv(dlna.ReceivedMedia{Action: "Stop", MediaGen: 42})
		var stopCallback func()
		select {
		case stopCallback = <-jobs:
		case <-time.After(5 * time.Second):
			t.Fatal("Stop UI callback never arrived")
		}
		stopCallback()

		close(release)
		var completion func()
		select {
		case completion = <-jobs:
		case <-time.After(5 * time.Second):
			t.Fatal("guard completion never arrived")
		}
		completion()
		if a.player.channel != nil || a.player.sessionActive {
			t.Fatalf("superseded guard opened the player: channel=%v active=%v",
				a.player.channel, a.player.sessionActive)
		}
		if _, ok := dlnaGuardProxies.Load(a); ok {
			t.Fatal("superseded guard proxy was published")
		}
		if _, ok := dlnaGuardLastProxy.Load(a); ok {
			t.Fatal("superseded guard proxy was recorded as the last cast")
		}
	})
}

// TestWave5Lane16Review1BatchFavoriteDeleteReportsRefusal covers Review #1 P3-9:
// batch favorite deletion reports the store's restore refusal to the user in both
// the mutation helper and the Favorites page confirmation.
func TestWave5Lane16Review1BatchFavoriteDeleteReportsRefusal(t *testing.T) {
	st := openMemoryStore(t)
	ch := model.Channel{
		model.KeyEntryID: "ent-fav-refusal",
		model.KeyName:    "Fav Refusal",
		model.KeyURL:     "https://example.test/fav-refusal.m3u8",
	}
	ch.EnsureKey()
	if err := st.UpsertFavorite(model.Favorite{Key: "fav-refusal", Channel: ch}); err != nil {
		t.Fatal(err)
	}
	stored, err := st.ListFavorites()
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored favorites = %+v err=%v", stored, err)
	}
	favKey := stored[0].Key
	a := newAppWithStore(st)
	t.Cleanup(func() {
		a.storeRestorePending.Store(false)
		a.shutdown()
	})
	a.favorites = []model.Favorite{stored[0]}
	a.rebuildFavoriteIndex()

	a.storeRestorePending.Store(true)
	err = a.batchDeleteFavorites([]string{favKey})
	if !errors.Is(err, errStoreRestorePending) {
		t.Fatalf("batchDeleteFavorites error = %v, want errStoreRestorePending", err)
	}
	if got := wave5Lane16ReviewLastToast(a); got != a.locText("正在导入...") {
		t.Fatalf("batchDeleteFavorites toast = %q, want the standard refusal notice", got)
	}
	if len(a.favorites) != 1 {
		t.Fatalf("batchDeleteFavorites removed favorites during the gap: %+v", a.favorites)
	}
	if list, err := st.ListFavorites(); err != nil || len(list) != 1 {
		t.Fatalf("batchDeleteFavorites deleted store rows during the gap: %+v err=%v", list, err)
	}

	// The Favorites page confirmation must surface the same refusal.
	a.pendingToasts = nil
	extra := a.pagesExtra()
	extra.batchDeleteConfirmOpen = true
	extra.batchDeleteFav = true
	extra.batchDeleteIDs = []string{favKey}
	extra.batchDeleteCount = 1
	view := ui.NewTester(a.renderFavoritesPage, 1000, 700)
	if err := view.Click("确认删除"); err != nil {
		t.Fatalf("click batch favorite delete confirm: %v", err)
	}
	if got := wave5Lane16ReviewLastToast(a); got != a.locText("正在导入...") {
		t.Fatalf("favorites confirmation toast = %q, want the standard refusal notice", got)
	}
	if len(a.favorites) != 1 {
		t.Fatalf("favorites confirmation removed the favorite during the gap: %+v", a.favorites)
	}
	if list, err := st.ListFavorites(); err != nil || len(list) != 1 {
		t.Fatalf("favorites confirmation deleted store rows during the gap: %+v err=%v", list, err)
	}
}
