package main

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"binggantv/internal/dlna"
	"binggantv/internal/model"
	"binggantv/internal/player"
	"binggantv/internal/source"
	"binggantv/internal/store"
)

func localFileURLForTest(path string) string {
	slash := filepath.ToSlash(path)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return (&url.URL{Scheme: "file", Path: slash}).String()
}

// TestLocalM3UFavoritePlayableAfterStoreReopen verifies Bug 1:
// favoriting a channel from a local M3U retains its owning local configuration
// identity, survives store reopen (even while another remote config is selected
// and the local config's channels are not eagerly hydrated), and plays cleanly
// from Favorites for both file:// URLs and bare local paths.
func TestLocalM3UFavoritePlayableAfterStoreReopen(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "kankan.db")
	mediaDir := t.TempDir()
	fileTarget := filepath.Join(mediaDir, "clip-one.mp4")
	bareTarget := filepath.Join(mediaDir, "clip-two.mp4")
	fileURL := localFileURLForTest(fileTarget)

	st1, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open(1): %v", err)
	}
	a1 := newAppWithStore(st1)
	a1.disableVideoOpen = true
	a1.settings.language = "简体中文"

	localCfg := &model.Config{
		ID:       "cfg-local-m3u",
		Title:    "本地列表",
		Type:     model.ConfigTypeLocal,
		Selected: true,
		Channels: []model.Channel{
			{
				model.KeyName:       "本地影片一",
				model.KeyURL:        fileURL,
				model.KeyGroupTitle: "电影",
			},
			{
				model.KeyName:       "本地影片二",
				model.KeyURL:        bareTarget,
				model.KeyGroupTitle: "电影",
			},
		},
	}
	localCfg.NormalizeDefaults()
	remoteCfg := &model.Config{
		ID:        "cfg-remote-active",
		Title:     "远程订阅",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://remote.example.test/list.m3u",
		Selected:  false,
		Channels: []model.Channel{
			{model.KeyName: "远程台", model.KeyURL: "https://remote.example.test/live.m3u8"},
		},
	}
	remoteCfg.NormalizeDefaults()

	if err := st1.SaveConfig(localCfg); err != nil {
		t.Fatalf("SaveConfig(local): %v", err)
	}
	if err := st1.SaveConfig(remoteCfg); err != nil {
		t.Fatalf("SaveConfig(remote): %v", err)
	}
	if err := st1.SelectConfig(localCfg.ID); err != nil {
		t.Fatalf("SelectConfig(local): %v", err)
	}
	a1.reloadFromStore()

	// Favorite both local entries from the local config.
	liveLocal := a1.findConfigByID(localCfg.ID)
	if liveLocal == nil || len(liveLocal.Channels) != 2 {
		t.Fatalf("local config not loaded: %+v", liveLocal)
	}
	if err := a1.toggleFavoriteFromConfig(liveLocal, liveLocal.Channels[0]); err != nil {
		t.Fatalf("toggleFavoriteFromConfig(file://): %v", err)
	}
	if err := a1.toggleFavoriteFromConfig(liveLocal, liveLocal.Channels[1]); err != nil {
		t.Fatalf("toggleFavoriteFromConfig(bare): %v", err)
	}
	if len(a1.favorites) != 2 {
		t.Fatalf("favorites len = %d, want 2", len(a1.favorites))
	}
	for _, fav := range a1.favorites {
		if fav.Channel[model.KeySourceConfigID] != localCfg.ID {
			t.Fatalf("favorite %q missing source-config-id: %+v", fav.Channel.Name(), fav.Channel)
		}
		if fav.Channel[model.KeySourceEntryID] == "" {
			t.Fatalf("favorite %q missing source-entry-id: %+v", fav.Channel.Name(), fav.Channel)
		}
	}

	// Select the remote config so reopening the store does NOT eagerly hydrate
	// localCfg.Channels into memory.
	if err := st1.SelectConfig(remoteCfg.ID); err != nil {
		t.Fatalf("SelectConfig(remote): %v", err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("st1.Close: %v", err)
	}

	// Reopen store from disk in a fresh app instance.
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open(2): %v", err)
	}
	defer st2.Close()
	a2 := newAppWithStore(st2)
	a2.disableVideoOpen = true
	a2.settings.language = "简体中文"
	a2.reloadFromStore()

	if a2.channelsLoaded[localCfg.ID] {
		t.Fatal("expected non-selected local config channels to start unhydrated on reopen")
	}
	favProj := a2.favoritesChannelsProjection()
	if len(favProj.items) != 2 {
		t.Fatalf("reopened favorites projection len = %d, want 2", len(favProj.items))
	}

	// Open file:// favorite via Favorites list helper (the real Favorites page path).
	a2.openListedChannel("", true, favProj.items[0], favProj.items, 0)
	if a2.player.loadErr != "" {
		t.Fatalf("file:// favorite failed from Favorites: loadErr=%q", a2.player.loadErr)
	}
	if !a2.player.isLocalFile || a2.player.localPath != fileTarget {
		t.Fatalf("file:// favorite local state = isLocalFile:%v localPath:%q, want true/%q",
			a2.player.isLocalFile, a2.player.localPath, fileTarget)
	}
	if a2.player.configID != localCfg.ID {
		t.Fatalf("player.configID = %q, want %q", a2.player.configID, localCfg.ID)
	}

	// Open bare-path favorite directly with empty configID as well (defense in depth).
	a2.openChannelInPlayerFromConfig("", favProj.items[1], favProj.items, 1)
	if a2.player.loadErr != "" {
		t.Fatalf("bare-path favorite failed with empty configID: loadErr=%q", a2.player.loadErr)
	}
	if !a2.player.isLocalFile || a2.player.localPath != bareTarget {
		t.Fatalf("bare-path favorite local state = isLocalFile:%v localPath:%q, want true/%q",
			a2.player.isLocalFile, a2.player.localPath, bareTarget)
	}

	// Unfavoriting from Favorites removes the entry cleanly.
	if err := a2.toggleFavoriteFromConfig(nil, favProj.items[0]); err != nil {
		t.Fatalf("unfavorite from Favorites: %v", err)
	}
	if len(a2.favorites) != 1 {
		t.Fatalf("favorites len after unfavorite = %d, want 1", len(a2.favorites))
	}
}

// TestLocalFileFavoriteOriginGuardRejectsForgedAndStaleFavorites verifies that
// Bug 1's fix preserves every local-file origin security invariant:
// detached/forged favorites, remote-config favorites, favorites whose local
// config was deleted, and favorites whose local config no longer references the
// exact target file are all rejected with remoteLocalPlaybackError.
func TestLocalFileFavoriteOriginGuardRejectsForgedAndStaleFavorites(t *testing.T) {
	mediaDir := t.TempDir()
	allowedFile := localFileURLForTest(filepath.Join(mediaDir, "allowed.mp4"))
	secretFile := localFileURLForTest(filepath.Join(mediaDir, "secret.mp4"))

	setupApp := func(t *testing.T) (*app, *model.Config, *model.Config) {
		t.Helper()
		a := newTestAppWithStore(t)
		a.disableVideoOpen = true
		a.settings.language = "简体中文"

		localCfg := &model.Config{
			ID:       "cfg-local",
			Title:    "本地源",
			Type:     model.ConfigTypeLocal,
			Selected: true,
			Channels: []model.Channel{
				{model.KeyName: "Allowed", model.KeyURL: allowedFile},
			},
		}
		localCfg.NormalizeDefaults()

		remoteCfg := &model.Config{
			ID:        "cfg-remote",
			Title:     "远程源",
			Type:      model.ConfigTypeRemote,
			RemoteURL: "https://remote.example.test/list.m3u",
			Channels: []model.Channel{
				{model.KeyName: "RemoteLocalRef", model.KeyURL: secretFile},
			},
		}
		remoteCfg.NormalizeDefaults()

		if err := a.store.SaveConfig(localCfg); err != nil {
			t.Fatalf("SaveConfig(local): %v", err)
		}
		if err := a.store.SaveConfig(remoteCfg); err != nil {
			t.Fatalf("SaveConfig(remote): %v", err)
		}
		if err := a.store.SelectConfig(localCfg.ID); err != nil {
			t.Fatalf("SelectConfig(local): %v", err)
		}
		a.reloadFromStore()
		a.ensureConfigChannelsLoaded(localCfg.ID)
		a.ensureConfigChannelsLoaded(remoteCfg.ID)
		return a, a.findConfigByID(localCfg.ID), a.findConfigByID(remoteCfg.ID)
	}

	assertRefused := func(t *testing.T, a *app, favCh model.Channel) {
		t.Helper()
		a.openListedChannel("", true, favCh, []model.Channel{favCh}, 0)
		if a.player.loadErr != remoteLocalPlaybackError {
			t.Fatalf("loadErr = %q, want %q", a.player.loadErr, remoteLocalPlaybackError)
		}
		if a.player.isLocalFile || a.player.localPath != "" {
			t.Fatalf("refused favorite reached local playback state: isLocalFile=%v localPath=%q",
				a.player.isLocalFile, a.player.localPath)
		}
	}

	t.Run("detached_forged_favorite_without_config_id", func(t *testing.T) {
		a, _, _ := setupApp(t)
		forged := model.Channel{
			model.KeyName:       "Forged",
			model.KeyURL:        secretFile,
			model.KeyGroupTitle: "本地视频",
		}
		if _, err := a.store.ToggleFavorite(forged); err != nil {
			t.Fatalf("ToggleFavorite: %v", err)
		}
		a.reloadFromStore()
		assertRefused(t, a, a.favorites[0].Channel)
	})

	t.Run("remote_config_favorite_never_authorized", func(t *testing.T) {
		a, _, remoteCfg := setupApp(t)
		if err := a.toggleFavoriteFromConfig(remoteCfg, remoteCfg.Channels[0]); err != nil {
			t.Fatalf("toggleFavoriteFromConfig(remote): %v", err)
		}
		fav := a.favorites[0].Channel
		if fav[model.KeySourceConfigID] != "" {
			t.Fatalf("remote favorite should not carry source-config-id: %q", fav[model.KeySourceConfigID])
		}
		assertRefused(t, a, fav)

		// Even if an attacker forges source-config-id pointing at the remote config.
		tampered := fav.Clone()
		tampered[model.KeySourceConfigID] = remoteCfg.ID
		tampered[model.KeySourceEntryID] = remoteCfg.Channels[0].EntryID()
		assertRefused(t, a, tampered)
	})

	t.Run("forged_target_pointing_at_existing_local_config", func(t *testing.T) {
		a, localCfg, _ := setupApp(t)
		tampered := model.Channel{
			model.KeyName:           "Allowed",
			model.KeyURL:            secretFile,
			model.KeySourceConfigID: localCfg.ID,
			model.KeySourceEntryID:  localCfg.Channels[0].EntryID(),
		}
		tampered.RecomputeKey()
		assertRefused(t, a, tampered)
	})

	t.Run("owning_local_config_deleted", func(t *testing.T) {
		a, localCfg, _ := setupApp(t)
		if err := a.toggleFavoriteFromConfig(localCfg, localCfg.Channels[0]); err != nil {
			t.Fatalf("toggleFavoriteFromConfig: %v", err)
		}
		if err := a.store.DeleteConfig(localCfg.ID); err != nil {
			t.Fatalf("DeleteConfig: %v", err)
		}
		a.reloadFromStore()
		assertRefused(t, a, a.favorites[0].Channel)
	})

	t.Run("owning_local_config_entry_changed_or_removed", func(t *testing.T) {
		a, localCfg, _ := setupApp(t)
		if err := a.toggleFavoriteFromConfig(localCfg, localCfg.Channels[0]); err != nil {
			t.Fatalf("toggleFavoriteFromConfig: %v", err)
		}
		// Replace the channel in the local config with a different file target.
		updated := *localCfg
		updated.Channels = []model.Channel{
			{
				model.KeyName:    "Allowed",
				model.KeyURL:     localFileURLForTest(filepath.Join(mediaDir, "different.mp4")),
				model.KeyEntryID: localCfg.Channels[0].EntryID(),
			},
		}
		if err := a.store.SaveConfig(&updated); err != nil {
			t.Fatalf("SaveConfig(updated): %v", err)
		}
		a.reloadFromStore()
		assertRefused(t, a, a.favorites[0].Channel)
	})
}

// TestShareDialogSurfacesAuthCookieProxyAndUnsupportedSettings verifies Bug 2
// (sender side): the share dialog inspects actual link fidelity and clearly
// surfaces omitted credentials, confirmation-gated auth/cookie/proxy settings,
// and unsupported headers/policies before copying, in both zh and en locales.
func TestShareDialogSurfacesAuthCookieProxyAndUnsupportedSettings(t *testing.T) {
	a := newTestAppWithStore(t)
	a.userProxies = []model.UserProxy{{
		ID:       "p-socks",
		Name:     "Corp SOCKS",
		Type:     "SOCKS5",
		Host:     "127.0.0.1",
		Port:     "1080",
		Username: "puser",
		Password: "ppass-secret",
	}}
	ch := model.Channel{
		model.KeyName:          "Protected Stream",
		model.KeyURL:           "https://stream.example.test/live.m3u8",
		model.KeyHTTPHeader:    "Authorization: Bearer bearer-secret\nCookie: sid=cookie-secret\nAccept: */*\nHost: custom.example",
		model.KeySourceProxyID: "p-socks",
	}

	a.settings.language = "简体中文"
	a.openShareChannelDeepLink(ch)
	if !a.shareLinkOpen || !a.shareLinkSecretCapable || a.shareIncludeSecrets {
		t.Fatalf("share sheet unexpected state: open=%v secretCapable=%v includeSecrets=%v",
			a.shareLinkOpen, a.shareLinkSecretCapable, a.shareIncludeSecrets)
	}

	tt := newUITester(t, a.mountWindowUI(windowMain, a.mountShareLinkModal), 720, 620)
	allText := strings.Join(tt.Texts(), "\n")
	for _, want := range []string{"当前链接未包含", "Authorization", "Cookie", "代理凭据", "打开链接时需接收端手动确认", "专用代理", "以下设置无法通过深链自动应用", "Host"} {
		if !strings.Contains(allText, want) {
			t.Errorf("default share dialog missing notice token %q in:\n%s", want, allText)
		}
	}
	for _, secret := range []string{"bearer-secret", "cookie-secret", "ppass-secret"} {
		if strings.Contains(a.shareLinkURL, secret) {
			t.Errorf("default share link leaked secret %q: %q", secret, a.shareLinkURL)
		}
	}

	// Opt in to include credentials: dialog updates to show Authorization, Cookie,
	// and dedicated proxy as confirmation-gated on open, while still flagging Host.
	if err := tt.Click("包含账号密码与敏感请求头"); err != nil {
		t.Fatalf("Click secrets toggle: %v", err)
	}
	if !a.shareIncludeSecrets {
		t.Fatal("secrets toggle did not enable shareIncludeSecrets")
	}
	allText = strings.Join(tt.Texts(), "\n")
	if !strings.Contains(allText, "打开链接时需接收端手动确认后才会应用：Authorization, Cookie, 专用代理") {
		t.Errorf("opt-in share dialog did not list Authorization, Cookie, and proxy as confirmation-gated:\n%s", allText)
	}
	if !strings.Contains(allText, "以下设置无法通过深链自动应用：Host") {
		t.Errorf("opt-in share dialog did not keep Host unsupported warning:\n%s", allText)
	}
	if strings.Contains(a.shareLinkURL, "custom.example") {
		t.Errorf("opt-in play share link emitted hard-forbidden Host header: %q", a.shareLinkURL)
	}

	// English localization check.
	a.settings.language = "English"
	ttEn := newUITester(t, a.mountWindowUI(windowMain, a.mountShareLinkModal), 720, 620)
	enText := strings.Join(ttEn.Texts(), "\n")
	for _, want := range []string{"Requires recipient confirmation when opened:", "Authorization", "Cookie", "Dedicated proxy", "Cannot be applied automatically via share link:", "Host"} {
		if !strings.Contains(enText, want) {
			t.Errorf("English share dialog missing %q in:\n%s", want, enText)
		}
	}
}

// TestIncomingPlayDeepLinkRequiresConfirmationForAuthAndProxy verifies Bug 2
// (receiver side): opening a shared play link with Authorization, Cookie, or a
// dedicated proxy NEVER silently drops or silently applies them; cancelling
// launches no playback; confirming applies them cleanly; and choosing to ignore
// them opens playback without credentials or the link's proxy.
func TestIncomingPlayDeepLinkRequiresConfirmationForAuthAndProxy(t *testing.T) {
	ch := model.Channel{
		model.KeyName:        "VIP Feed",
		model.KeyURL:         "https://stream.example.test/vip.m3u8",
		model.KeyHTTPHeader:  "Authorization: Bearer test-bearer-token\nCookie: sid=test-session-cookie\nX-Custom: keep-me",
		model.KeySOCKS5Proxy: "socks5://puser:proxy-pass-secret@127.0.0.1:1080",
	}
	link, err := model.FormatChannelPlayDeepLink(ch, true)
	if err != nil {
		t.Fatalf("FormatChannelPlayDeepLink: %v", err)
	}

	newRecipient := func(t *testing.T) *app {
		t.Helper()
		a := newTestAppWithStore(t)
		a.disableVideoOpen = true
		a.settings.language = "简体中文"
		// Configure a distinct recipient default proxy so we can prove the link's
		// proxy is neither silently dropped nor silently applied before confirmation.
		a.settings.useCustomProxy = true
		a.settings.customProxyType = "HTTP"
		a.settings.customProxyAddr = "127.0.0.1:9999"
		return a
	}

	t.Run("cancel_never_plays_or_leaks_credentials", func(t *testing.T) {
		a := newRecipient(t)
		a.handleDeepLink(link)

		if !a.deepLinkPlayConfirmOpen || a.deepLinkPlayPending == nil {
			t.Fatal("incoming play link with auth/proxy did not open confirmation dialog")
		}
		if a.player.sessionActive || a.player.channel != nil {
			t.Fatalf("playback started before recipient confirmation: active=%v ch=%+v",
				a.player.sessionActive, a.player.channel)
		}

		tt := newUITester(t, a.mountWindowUI(windowMain, a.mountShareLinkModal), 720, 620)
		modalText := strings.NewReplacer("\u2066", "", "\u2067", "", "\u2068", "", "\u2069", "").Replace(strings.Join(tt.Texts(), "\n"))
		for _, want := range []string{"确认打开外部播放链接", "https://stream.example.test/vip.m3u8", "socks5://127.0.0.1:1080", "Authorization", "Cookie"} {
			if !strings.Contains(modalText, want) {
				t.Errorf("confirmation modal missing %q in:\n%s", want, modalText)
			}
		}
		for _, secret := range []string{"test-bearer-token", "test-session-cookie", "proxy-pass-secret"} {
			if strings.Contains(modalText, secret) {
				t.Errorf("confirmation modal exposed raw secret %q in:\n%s", secret, modalText)
			}
		}

		if err := tt.Click("取消"); err != nil {
			t.Fatalf("Click cancel: %v", err)
		}
		if a.deepLinkPlayConfirmOpen || a.deepLinkPlayPending != nil {
			t.Fatal("cancel did not clear pending play confirmation")
		}
		if a.player.sessionActive || a.player.channel != nil {
			t.Fatal("cancel launched playback")
		}
	})

	t.Run("confirm_applies_auth_cookie_and_proxy", func(t *testing.T) {
		a := newRecipient(t)
		a.handleDeepLink(link)
		if !a.deepLinkPlayConfirmOpen {
			t.Fatal("confirmation dialog not open")
		}
		tt := newUITester(t, a.mountWindowUI(windowMain, a.mountShareLinkModal), 720, 620)
		if err := tt.Click("应用并播放"); err != nil {
			t.Fatalf("Click apply: %v", err)
		}
		if a.deepLinkPlayConfirmOpen || a.deepLinkPlayPending != nil {
			t.Fatal("confirm did not clear pending confirmation state")
		}
		if !a.player.sessionActive || a.player.channel == nil {
			t.Fatal("confirm did not launch playback")
		}
		_, _, hdrs := a.resolveChannelHeaders(nil, a.player.channel)
		if hdrs["Authorization"] != "Bearer test-bearer-token" {
			t.Errorf("Authorization = %q, want Bearer test-bearer-token", hdrs["Authorization"])
		}
		if hdrs["Cookie"] != "sid=test-session-cookie" {
			t.Errorf("Cookie = %q, want sid=test-session-cookie", hdrs["Cookie"])
		}
		if hdrs["X-Custom"] != "keep-me" {
			t.Errorf("X-Custom = %q, want keep-me", hdrs["X-Custom"])
		}
		proxyURL, proxyErr := a.resolveProxyURLForChannel(nil, a.player.channel)
		if proxyErr != nil || proxyURL != "socks5://puser:proxy-pass-secret@127.0.0.1:1080" {
			t.Errorf("resolved proxy = %q (err=%v), want socks5://puser:proxy-pass-secret@127.0.0.1:1080", proxyURL, proxyErr)
		}
	})

	t.Run("play_without_proxy_and_auth_drops_sensitive_settings_explicitly", func(t *testing.T) {
		a := newRecipient(t)
		a.handleDeepLink(link)
		tt := newUITester(t, a.mountWindowUI(windowMain, a.mountShareLinkModal), 720, 620)
		if err := tt.Click("忽略代理与认证播放"); err != nil {
			t.Fatalf("Click strip: %v", err)
		}
		if !a.player.sessionActive || a.player.channel == nil {
			t.Fatal("play without proxy/auth did not launch playback")
		}
		_, _, hdrs := a.resolveChannelHeaders(nil, a.player.channel)
		if hdrs["Authorization"] != "" || hdrs["Cookie"] != "" {
			t.Errorf("stripped playback still had sensitive headers: %+v", hdrs)
		}
		if hdrs["X-Custom"] != "keep-me" {
			t.Errorf("X-Custom = %q, want keep-me", hdrs["X-Custom"])
		}
		proxyURL, proxyErr := a.resolveProxyURLForChannel(nil, a.player.channel)
		if proxyErr != nil || proxyURL != "http://127.0.0.1:9999" {
			t.Errorf("stripped playback proxy = %q (err=%v), want recipient default http://127.0.0.1:9999", proxyURL, proxyErr)
		}
	})

	t.Run("invalid_proxy_never_silently_plays_direct", func(t *testing.T) {
		a := newRecipient(t)
		a.handleDeepLink("binggantv://play?url=https%3A%2F%2Fstream.example.test%2Fvip.m3u8&proxy=ftp%3A%2F%2Fbad.example%3A21")
		if a.player.sessionActive || a.player.channel != nil || a.deepLinkPlayConfirmOpen {
			t.Fatalf("invalid proxy play link should refuse without playing: active=%v confirm=%v",
				a.player.sessionActive, a.deepLinkPlayConfirmOpen)
		}
		if !strings.Contains(lastNoticeTitle(a), "代理地址格式无效") {
			t.Fatalf("expected invalid proxy refusal notice, got %q", lastNoticeTitle(a))
		}
	})
}

// TestLegacyLocalFavoritePlayableAfterUpgrade verifies Codex #11 Finding 1:
// pre-upgrade favorite rows saved WITHOUT KeySourceConfigID / KeySourceEntryID
// remain playable from Favorites when an active local/blank configuration owns
// their exact local target (even when that local config is not eagerly hydrated),
// and are rejected once the owning local config is modified or deleted.
func TestLegacyLocalFavoritePlayableAfterUpgrade(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "kankan-upgrade.db")
	mediaDir := t.TempDir()
	fileTarget := filepath.Join(mediaDir, "legacy-one.mp4")
	bareTarget := filepath.Join(mediaDir, "legacy-two.mp4")
	fileURL := localFileURLForTest(fileTarget)

	st1, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open(1): %v", err)
	}
	localCfg := &model.Config{
		ID:       "cfg-legacy-local",
		Title:    "旧版本地源",
		Type:     model.ConfigTypeLocal,
		Selected: false,
		Channels: []model.Channel{
			{model.KeyName: "旧本地一", model.KeyURL: fileURL, model.KeyGroupTitle: "电影"},
			{model.KeyName: "旧本地二", model.KeyURL: bareTarget, model.KeyGroupTitle: "电影"},
		},
	}
	localCfg.NormalizeDefaults()
	remoteCfg := &model.Config{
		ID:        "cfg-remote-selected",
		Title:     "远程订阅",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://remote.example.test/list.m3u",
		Selected:  true,
		Channels: []model.Channel{
			{model.KeyName: "远程台", model.KeyURL: "https://remote.example.test/live.m3u8"},
		},
	}
	remoteCfg.NormalizeDefaults()
	if err := st1.SaveConfig(localCfg); err != nil {
		t.Fatalf("SaveConfig(local): %v", err)
	}
	if err := st1.SaveConfig(remoteCfg); err != nil {
		t.Fatalf("SaveConfig(remote): %v", err)
	}
	if err := st1.SelectConfig(remoteCfg.ID); err != nil {
		t.Fatalf("SelectConfig(remote): %v", err)
	}

	// Simulate pre-upgrade ToggleFavorite rows: NO KeySourceConfigID / KeySourceEntryID.
	for _, ch := range localCfg.Channels {
		legacy := source.SnapshotChannelWithSource(ch, localCfg)
		delete(legacy, model.KeySourceConfigID)
		delete(legacy, model.KeySourceEntryID)
		key := legacy.RecomputeKey()
		legacy[model.KeyEntryID] = key
		if _, err := st1.ToggleFavorite(legacy); err != nil {
			t.Fatalf("ToggleFavorite(legacy %q): %v", ch.Name(), err)
		}
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("st1.Close: %v", err)
	}

	// Reopen in upgraded app with remote config selected (local config starts unhydrated).
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open(2): %v", err)
	}
	defer st2.Close()
	a := newAppWithStore(st2)
	a.disableVideoOpen = true
	a.settings.language = "简体中文"
	a.reloadFromStore()

	if a.channelsLoaded[localCfg.ID] {
		t.Fatal("expected non-selected local config to start unhydrated")
	}
	favProj := a.favoritesChannelsProjection()
	if len(favProj.items) != 2 {
		t.Fatalf("favorites len = %d, want 2", len(favProj.items))
	}
	for _, fav := range favProj.items {
		if fav[model.KeySourceConfigID] != "" || fav[model.KeySourceEntryID] != "" {
			t.Fatalf("legacy fixture unexpectedly has source tags: %+v", fav)
		}
	}

	// 1. Both file:// and bare-path legacy favorites play via Favorites list.
	a.openListedChannel("", true, favProj.items[0], favProj.items, 0)
	if a.player.loadErr != "" || !a.player.isLocalFile || a.player.localPath != fileTarget || a.player.configID != localCfg.ID {
		t.Fatalf("legacy file:// favorite failed: loadErr=%q isLocal=%v localPath=%q cfgID=%q",
			a.player.loadErr, a.player.isLocalFile, a.player.localPath, a.player.configID)
	}
	// 2. Direct open with empty configID also verifies legacy ownership.
	a.openChannelInPlayerFromConfig("", favProj.items[1], favProj.items, 1)
	if a.player.loadErr != "" || !a.player.isLocalFile || a.player.localPath != bareTarget {
		t.Fatalf("legacy bare-path favorite failed: loadErr=%q isLocal=%v localPath=%q",
			a.player.loadErr, a.player.isLocalFile, a.player.localPath)
	}

	// 3. Modifying the local config to point to a different file revokes legacy favorite playback.
	modified := *a.findConfigByID(localCfg.ID)
	modified.Channels = []model.Channel{
		{model.KeyName: "旧本地一", model.KeyURL: localFileURLForTest(filepath.Join(mediaDir, "other.mp4")), model.KeyGroupTitle: "电影"},
		{model.KeyName: "旧本地二", model.KeyURL: bareTarget, model.KeyGroupTitle: "电影"},
	}
	if err := a.store.SaveConfig(&modified); err != nil {
		t.Fatalf("SaveConfig(modified): %v", err)
	}
	a.reloadFromStore()
	favProj = a.favoritesChannelsProjection()
	a.openListedChannel("", true, favProj.items[0], favProj.items, 0)
	if a.player.loadErr != remoteLocalPlaybackError || a.player.isLocalFile {
		t.Fatalf("modified legacy favorite should be refused: loadErr=%q isLocal=%v", a.player.loadErr, a.player.isLocalFile)
	}

	// 4. Deleting the owning local config revokes remaining legacy favorites too.
	if err := a.store.DeleteConfig(localCfg.ID); err != nil {
		t.Fatalf("DeleteConfig: %v", err)
	}
	a.reloadFromStore()
	favProj = a.favoritesChannelsProjection()
	a.openListedChannel("", true, favProj.items[1], favProj.items, 1)
	if a.player.loadErr != remoteLocalPlaybackError || a.player.isLocalFile {
		t.Fatalf("deleted-config legacy favorite should be refused: loadErr=%q isLocal=%v", a.player.loadErr, a.player.isLocalFile)
	}
}

// TestLocalOwnershipCheckPreservesExactPathSpellingAndSymlinkTraversal verifies
// Codex #11 Finding 2: local ownership verification never trims significant
// trailing filename spaces and never lexically collapses ".." across symlinks.
func TestLocalOwnershipCheckPreservesExactPathSpellingAndSymlinkTraversal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX trailing-space filenames and unprivileged symlinks")
	}
	root := t.TempDir()
	allowedDir := filepath.Join(root, "allowed")
	secretDir := filepath.Join(root, "secret")
	nestedDir := filepath.Join(secretDir, "nested")
	for _, d := range []string{allowedDir, nestedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", d, err)
		}
	}
	allowedPath := filepath.Join(allowedDir, "clip.mp4")
	trailingSpacePath := allowedPath + " "
	secretPath := filepath.Join(secretDir, "clip.mp4")
	for _, f := range []string{allowedPath, trailingSpacePath, secretPath} {
		if err := os.WriteFile(f, []byte("fixture"), 0o600); err != nil {
			t.Fatalf("WriteFile(%s): %v", f, err)
		}
	}
	// Symlink inside allowedDir pointing to secretDir/nested:
	// - filepath.Clean(allowedDir/link/../clip.mp4) == allowedDir/clip.mp4
	// - OS kernel opens secretDir/clip.mp4!
	symlinkPath := filepath.Join(allowedDir, "link")
	if err := os.Symlink(nestedDir, symlinkPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	traversalBare := symlinkPath + "/../clip.mp4"
	traversalFileURL := "file://" + filepath.ToSlash(symlinkPath) + "/../clip.mp4"

	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.settings.language = "简体中文"

	localCfg := &model.Config{
		ID:       "cfg-exact-path",
		Title:    "本地路径校验",
		Type:     model.ConfigTypeLocal,
		Selected: true,
		Channels: []model.Channel{
			{model.KeyName: "Clip", model.KeyURL: allowedPath},
		},
	}
	localCfg.NormalizeDefaults()
	if err := a.store.SaveConfig(localCfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if err := a.store.SelectConfig(localCfg.ID); err != nil {
		t.Fatalf("SelectConfig: %v", err)
	}
	a.reloadFromStore()
	liveCfg := a.findConfigByID(localCfg.ID)
	entryID := liveCfg.Channels[0].EntryID()

	// 1. Trailing-space filename mismatch (bare path, literal space file://, and %20 file://) must be rejected.
	for _, tc := range []struct {
		name   string
		target string
	}{
		{"bare_trailing_space", trailingSpacePath},
		{"file_url_literal_trailing_space", localFileURLForTest(allowedPath) + " "},
		{"file_url_encoded_trailing_space", localFileURLForTest(trailingSpacePath)},
		{"bare_symlink_dotdot_traversal", traversalBare},
		{"file_url_symlink_dotdot_traversal", traversalFileURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tampered := model.Channel{
				model.KeyName:           "Clip",
				model.KeyURL:            tc.target,
				model.KeySourceConfigID: localCfg.ID,
				model.KeySourceEntryID:  entryID,
			}
			tampered.RecomputeKey()
			a.openListedChannel("", true, tampered, []model.Channel{tampered}, 0)
			if a.player.loadErr != remoteLocalPlaybackError || a.player.isLocalFile || a.player.localPath != "" {
				t.Fatalf("tampered target %q unexpectedly allowed: loadErr=%q isLocal=%v localPath=%q",
					tc.target, a.player.loadErr, a.player.isLocalFile, a.player.localPath)
			}
		})
	}

	// 2. Quick Play local history must also reject symlink + ".." traversal.
	a.localVideoHistory = []localVideoRecord{{Path: allowedPath}}
	if a.isQuickPlayLocalVideoPath(traversalBare) {
		t.Fatalf("isQuickPlayLocalVideoPath(%q) = true, want false", traversalBare)
	}
	if !a.isQuickPlayLocalVideoPath(allowedPath) {
		t.Fatalf("isQuickPlayLocalVideoPath(%q) = false, want true", allowedPath)
	}

	// 3. Exact trailing-space filename IS allowed when the local config actually owns it.
	spaceCfg := &model.Config{
		ID:       "cfg-space-owned",
		Title:    "空格文件名",
		Type:     model.ConfigTypeLocal,
		Selected: false,
		Channels: []model.Channel{
			{model.KeyName: "SpaceClip", model.KeyURL: trailingSpacePath},
		},
	}
	spaceCfg.NormalizeDefaults()
	if err := a.store.SaveConfig(spaceCfg); err != nil {
		t.Fatalf("SaveConfig(space): %v", err)
	}
	a.reloadFromStore()
	a.ensureConfigChannelsLoaded(spaceCfg.ID)
	liveSpaceCfg := a.findConfigByID(spaceCfg.ID)
	if err := a.toggleFavoriteFromConfig(liveSpaceCfg, liveSpaceCfg.Channels[0]); err != nil {
		t.Fatalf("toggleFavoriteFromConfig(space): %v", err)
	}
	favProj := a.favoritesChannelsProjection()
	a.openListedChannel("", true, favProj.items[0], favProj.items, 0)
	if a.player.loadErr != "" || !a.player.isLocalFile || a.player.localPath != trailingSpacePath {
		t.Fatalf("owned trailing-space favorite failed: loadErr=%q isLocal=%v localPath=%q want=%q",
			a.player.loadErr, a.player.isLocalFile, a.player.localPath, trailingSpacePath)
	}
}

// TestDLNACastReverifiesLocalFavoriteOwnershipOnSourceChange verifies Codex #11
// Finding 3: an already-open local favorite cannot reuse cached player.isLocalFile
// to start a new DLNA cast after its owning local config is edited or deleted,
// while direct user-opened local files (trustedLocalFile) remain castable.
func TestDLNACastReverifiesLocalFavoriteOwnershipOnSourceChange(t *testing.T) {
	mediaDir := t.TempDir()
	allowedTarget := filepath.Join(mediaDir, "owned.mp4")
	otherTarget := filepath.Join(mediaDir, "changed.mp4")
	allowedURL := localFileURLForTest(allowedTarget)

	setupOpenFavorite := func(t *testing.T) (*app, *model.Config) {
		t.Helper()
		a := newTestAppWithStore(t)
		a.disableVideoOpen = true
		a.settings.language = "简体中文"
		a.player.dlnaEnhanced = true

		localCfg := &model.Config{
			ID:       "cfg-dlna-local",
			Title:    "本地投屏源",
			Type:     model.ConfigTypeLocal,
			Selected: true,
			Channels: []model.Channel{
				{model.KeyName: "本地片", model.KeyURL: allowedURL},
			},
		}
		localCfg.NormalizeDefaults()
		if err := a.store.SaveConfig(localCfg); err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}
		if err := a.store.SelectConfig(localCfg.ID); err != nil {
			t.Fatalf("SelectConfig: %v", err)
		}
		a.reloadFromStore()
		liveCfg := a.findConfigByID(localCfg.ID)
		if err := a.toggleFavoriteFromConfig(liveCfg, liveCfg.Channels[0]); err != nil {
			t.Fatalf("toggleFavoriteFromConfig: %v", err)
		}
		favProj := a.favoritesChannelsProjection()
		a.openListedChannel("", true, favProj.items[0], favProj.items, 0)
		if a.player.loadErr != "" || !a.player.isLocalFile {
			t.Fatalf("initial open favorite failed: loadErr=%q isLocal=%v", a.player.loadErr, a.player.isLocalFile)
		}
		a.dispatchFn = func(fn func()) { fn() }
		return a, liveCfg
	}

	t.Run("deleted_local_config_revokes_dlna_cast", func(t *testing.T) {
		a, localCfg := setupOpenFavorite(t)
		if err := a.store.DeleteConfig(localCfg.ID); err != nil {
			t.Fatalf("DeleteConfig: %v", err)
		}
		a.reloadFromStore()

		// Player still holds the already-open favorite with cached isLocalFile=true.
		if !a.player.isLocalFile {
			t.Fatal("precondition failed: expected cached player.isLocalFile=true before cast")
		}
		a.castToDLNADeviceAsync(dlna.Device{ID: "uuid:tv", FriendlyName: "Living Room TV"})
		if a.player.dlnaCastReqID != 0 {
			t.Fatalf("cast started despite deleted local config: dlnaCastReqID=%d", a.player.dlnaCastReqID)
		}
		if a.player.dlnaStatus.Error != a.trPlayer(remoteLocalPlaybackError) {
			t.Fatalf("dlnaStatus.Error = %q, want %q", a.player.dlnaStatus.Error, a.trPlayer(remoteLocalPlaybackError))
		}
		if a.player.isLocalFile || a.player.localPath != "" {
			t.Fatalf("refused cast kept cached local state: isLocal=%v localPath=%q", a.player.isLocalFile, a.player.localPath)
		}
	})

	t.Run("edited_local_config_revokes_dlna_cast", func(t *testing.T) {
		a, localCfg := setupOpenFavorite(t)
		updated := *localCfg
		updated.Channels = []model.Channel{
			{
				model.KeyName:    "本地片",
				model.KeyURL:     localFileURLForTest(otherTarget),
				model.KeyEntryID: localCfg.Channels[0].EntryID(),
			},
		}
		if err := a.store.SaveConfig(&updated); err != nil {
			t.Fatalf("SaveConfig(updated): %v", err)
		}
		a.reloadFromStore()

		a.castToDLNADeviceAsync(dlna.Device{ID: "uuid:tv", FriendlyName: "Living Room TV"})
		if a.player.dlnaCastReqID != 0 {
			t.Fatalf("cast started despite edited local config: dlnaCastReqID=%d", a.player.dlnaCastReqID)
		}
		if a.player.dlnaStatus.Error != a.trPlayer(remoteLocalPlaybackError) {
			t.Fatalf("dlnaStatus.Error = %q, want %q", a.player.dlnaStatus.Error, a.trPlayer(remoteLocalPlaybackError))
		}
	})

	t.Run("deleted_in_store_before_ui_callback_revokes_dlna_cast", func(t *testing.T) {
		a, localCfg := setupOpenFavorite(t)
		// Delete directly in SQLite WITHOUT calling reloadFromStore(), simulating
		// the window after async store deletion commits before its UI callback
		// removes localCfg from in-memory a.configs / a.channelsLoaded.
		if err := a.store.DeleteConfig(localCfg.ID); err != nil {
			t.Fatalf("DeleteConfig: %v", err)
		}
		if a.findConfigByID(localCfg.ID) == nil {
			t.Fatal("precondition failed: expected stale in-memory config before UI callback")
		}
		a.castToDLNADeviceAsync(dlna.Device{ID: "uuid:tv", FriendlyName: "Living Room TV"})
		if a.player.dlnaCastReqID != 0 {
			t.Fatalf("cast started using stale in-memory config after store delete: dlnaCastReqID=%d", a.player.dlnaCastReqID)
		}
		if a.player.dlnaStatus.Error != a.trPlayer(remoteLocalPlaybackError) {
			t.Fatalf("dlnaStatus.Error = %q, want %q", a.player.dlnaStatus.Error, a.trPlayer(remoteLocalPlaybackError))
		}
	})

	t.Run("edited_in_store_before_ui_callback_revokes_dlna_cast", func(t *testing.T) {
		a, localCfg := setupOpenFavorite(t)
		updated := *localCfg
		updated.Channels = []model.Channel{
			{
				model.KeyName:    "本地片",
				model.KeyURL:     localFileURLForTest(otherTarget),
				model.KeyEntryID: localCfg.Channels[0].EntryID(),
			},
		}
		// Commit edit in SQLite WITHOUT updating in-memory a.configs.
		if err := a.store.SaveConfig(&updated); err != nil {
			t.Fatalf("SaveConfig(updated): %v", err)
		}
		a.castToDLNADeviceAsync(dlna.Device{ID: "uuid:tv", FriendlyName: "Living Room TV"})
		if a.player.dlnaCastReqID != 0 {
			t.Fatalf("cast started using stale in-memory config after store edit: dlnaCastReqID=%d", a.player.dlnaCastReqID)
		}
		if a.player.dlnaStatus.Error != a.trPlayer(remoteLocalPlaybackError) {
			t.Fatalf("dlnaStatus.Error = %q, want %q", a.player.dlnaStatus.Error, a.trPlayer(remoteLocalPlaybackError))
		}
	})

	t.Run("direct_picker_local_file_reaches_dlna_controller_and_relay", func(t *testing.T) {
		a := newTestAppWithStore(t)
		a.disableVideoOpen = true
		a.settings.language = "简体中文"
		t.Cleanup(func() {
			if a.dlnaCtrl != nil {
				_ = a.dlnaCtrl.Stop(context.Background())
			}
		})
		drain := newFIFOTestDispatcher(t, a)
		fake := newFakeDLNACastRenderer(t)
		a.dlnaCtrl.SetPollInterval(20 * time.Millisecond)
		a.player.dlnaEnhanced = true

		directCh := model.Channel{
			model.KeyName:       "Direct Clip",
			model.KeyURL:        allowedURL,
			model.KeyGroupTitle: "本地视频",
		}
		a.openTrustedLocalVideo(directCh, []model.Channel{directCh}, 0)
		if a.player.loadErr != "" || !a.player.isLocalFile || !a.player.trustedLocalFile {
			t.Fatalf("direct open failed: loadErr=%q isLocal=%v trusted=%v",
				a.player.loadErr, a.player.isLocalFile, a.player.trustedLocalFile)
		}

		// Exercise the real ctrl.Cast -> dlna.ResolveCastURL -> relayFn -> renderer
		// pipeline end-to-end: ResolveCastURL must accept the local file:// URL,
		// invoke the relay with AllowLocalFile=true, and enter CastCasting.
		var relayedURL string
		var relayedAllowLocal bool
		a.testDLNARelayFunc = func(opts player.StreamOptions, _ bool) dlna.RelayFunc {
			relayedAllowLocal = opts.AllowLocalFile
			return func(_ context.Context, targetURL string, _ map[string]string) (string, func(), error) {
				relayedURL = targetURL
				return "http://192.168.1.50:18080/live.ts", func() {}, nil
			}
		}
		dev := fake.device("uuid:local-direct-tv")
		a.dispatchFn(func() { a.castToDLNADeviceAsync(dev) })
		drain()
		if a.player.dlnaCastReqID == 0 {
			t.Fatalf("trusted direct local file cast was refused: err=%q", a.player.dlnaStatus.Error)
		}
		waitUntilCondition(t, 3*time.Second, func() bool {
			var st dlna.CastStatus
			a.dispatchFn(func() { st = a.player.dlnaStatus })
			drain()
			if st.Error != "" {
				t.Fatalf("local DLNA cast failed: %s", st.Error)
			}
			return st.State == dlna.CastCasting
		}, "direct local DLNA cast to enter CastCasting")
		if !relayedAllowLocal || !strings.HasPrefix(relayedURL, "file://") {
			t.Fatalf("relay received allowLocal=%v targetURL=%q, want true and file://", relayedAllowLocal, relayedURL)
		}
		if decoded, ok := fileURLToLocalPath(relayedURL); !ok || decoded != allowedTarget {
			t.Fatalf("relayed URL decoded to %q (ok=%v), want %q", decoded, ok, allowedTarget)
		}

		// Also verify ResolveCastURL directly accepts localPathToCastFileURL for bare,
		// trailing-space, and literal-% local paths, and SetNext preload produces file://.
		for _, sample := range []string{allowedTarget, allowedTarget + " ", filepath.Join(mediaDir, "100%.mp4")} {
			castURL, err := localPathToCastFileURL(sample)
			if err != nil {
				t.Fatalf("localPathToCastFileURL(%q): %v", sample, err)
			}
			var gotTarget string
			lanURL, stop, _, err := dlna.ResolveCastURL(context.Background(), castURL, nil, true, func(_ context.Context, target string, _ map[string]string) (string, func(), error) {
				gotTarget = target
				return "http://192.168.1.50:18080/live.ts", func() {}, nil
			})
			if err != nil {
				t.Fatalf("ResolveCastURL(%q) failed: %v", castURL, err)
			}
			if stop != nil {
				stop()
			}
			if lanURL == "" || !strings.HasPrefix(gotTarget, "file://") {
				t.Fatalf("ResolveCastURL(%q) -> lanURL=%q gotTarget=%q", castURL, lanURL, gotTarget)
			}
			decoded, ok := fileURLToLocalPath(gotTarget)
			if !ok || decoded != sample {
				t.Fatalf("relayed file:// URL decoded to %q (ok=%v), want %q", decoded, ok, sample)
			}
		}

		preload, err := a.resolveDLNANextPreload(0)
		if err != nil {
			t.Fatalf("resolveDLNANextPreload: %v", err)
		}
		if !strings.HasPrefix(preload.rawURL, "file://") || !preload.relayOptions.AllowLocalFile {
			t.Fatalf("preload local target = %q (AllowLocalFile=%v), want file:// and true",
				preload.rawURL, preload.relayOptions.AllowLocalFile)
		}
	})
}

// TestLocalPathToCastFileURLPreservesRelativePathsAndFailsClosedOnGetwdError
// verifies Codex #11c Finding 1: relative POSIX paths (including trailing
// spaces and ".." segments) resolve against cwd without corrupting them to
// root-anchored "/media/..." paths, fail closed on cwd error, and work in both
// manual DLNA casting and next-item preload.
func TestLocalPathToCastFileURLPreservesRelativePathsAndFailsClosedOnGetwdError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX relative paths")
	}
	const fakeWD = "/tmp/workspace/session"
	for _, tc := range []struct {
		name     string
		relPath  string
		wantPath string
	}{
		{"simple_relative", "media/clip.mp4", fakeWD + "/media/clip.mp4"},
		{"relative_trailing_space", "media/clip.mp4 ", fakeWD + "/media/clip.mp4 "},
		{"relative_with_dotdot", "media/link/../clip.mp4", fakeWD + "/media/link/../clip.mp4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			castURL, err := localPathToCastFileURLWithWD(tc.relPath, "darwin", func() (string, error) {
				return fakeWD, nil
			})
			if err != nil {
				t.Fatalf("localPathToCastFileURLWithWD(%q): %v", tc.relPath, err)
			}
			if strings.HasPrefix(castURL, "file:///media/") {
				t.Fatalf("relative path corrupted to root-anchored file URL: %q", castURL)
			}
			decoded, ok := fileURLToLocalPath(castURL)
			if !ok || decoded != tc.wantPath {
				t.Fatalf("decoded %q -> %q (ok=%v), want %q", castURL, decoded, ok, tc.wantPath)
			}
		})
	}

	if _, err := localPathToCastFileURLWithWD("media/clip.mp4", "darwin", func() (string, error) {
		return "", errors.New("getwd failed")
	}); err == nil {
		t.Fatal("expected localPathToCastFileURLWithWD to fail closed when getwd fails")
	}

	// End-to-end manual cast + next-item preload with an approved relative POSIX path.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	relTarget := "media/sub/../clip.mp4 "
	wantResolved := cwd + "/" + relTarget

	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.settings.language = "简体中文"
	t.Cleanup(func() {
		if a.dlnaCtrl != nil {
			_ = a.dlnaCtrl.Stop(context.Background())
		}
	})
	fake := newFakeDLNACastRenderer(t)
	a.dlnaCtrl.SetPollInterval(20 * time.Millisecond)
	a.player.dlnaEnhanced = true

	localCfg := &model.Config{
		ID:       "cfg-rel-local",
		Title:    "相对路径本地源",
		Type:     model.ConfigTypeLocal,
		Selected: true,
		Channels: []model.Channel{
			{model.KeyName: "RelClip", model.KeyURL: relTarget},
		},
	}
	localCfg.NormalizeDefaults()
	if err := a.store.SaveConfig(localCfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if err := a.store.SelectConfig(localCfg.ID); err != nil {
		t.Fatalf("SelectConfig: %v", err)
	}
	a.reloadFromStore()
	liveCfg := a.findConfigByID(localCfg.ID)
	a.openChannelInPlayerFromConfig(liveCfg.ID, liveCfg.Channels[0], liveCfg.Channels, 0)
	if a.player.loadErr != "" || !a.player.isLocalFile {
		t.Fatalf("open relative local channel failed: loadErr=%q isLocal=%v", a.player.loadErr, a.player.isLocalFile)
	}
	drain := newFIFOTestDispatcher(t, a)

	// Next-item preload preserves cwd + relative path + trailing space + ".." segments.
	preload, err := a.resolveDLNANextPreload(0)
	if err != nil {
		t.Fatalf("resolveDLNANextPreload(relative): %v", err)
	}
	if decoded, ok := fileURLToLocalPath(preload.rawURL); !ok || decoded != wantResolved {
		t.Fatalf("preload relative decoded = %q (ok=%v), want %q", decoded, ok, wantResolved)
	}

	// Manual DLNA cast passes cwd-resolved file:// URL through ResolveCastURL into relay.
	var relayedURL string
	a.testDLNARelayFunc = func(opts player.StreamOptions, _ bool) dlna.RelayFunc {
		return func(_ context.Context, targetURL string, _ map[string]string) (string, func(), error) {
			relayedURL = targetURL
			return "http://192.168.1.50:18080/live.ts", func() {}, nil
		}
	}
	a.dispatchFn(func() { a.castToDLNADeviceAsync(fake.device("uuid:rel-tv")) })
	drain()
	waitUntilCondition(t, 3*time.Second, func() bool {
		var st dlna.CastStatus
		a.dispatchFn(func() { st = a.player.dlnaStatus })
		drain()
		if st.Error != "" {
			t.Fatalf("relative local DLNA cast failed: %s", st.Error)
		}
		return st.State == dlna.CastCasting
	}, "relative local DLNA cast to enter CastCasting")
	if decoded, ok := fileURLToLocalPath(relayedURL); !ok || decoded != wantResolved {
		t.Fatalf("manual cast relayed URL decoded = %q (ok=%v), want %q", decoded, ok, wantResolved)
	}
}

// TestAllowsLocalFileOriginFailsClosedOnStoreErrorsAndDeletedUnloadedRev0Config
// verifies Codex #11c Finding 2: when a store is attached, both a deleted
// unloaded Rev-0 local config in a.configs AND a SQLite lookup error fail closed.
func TestAllowsLocalFileOriginFailsClosedOnStoreErrorsAndDeletedUnloadedRev0Config(t *testing.T) {
	mediaPath := filepath.Join(t.TempDir(), "secret.mp4")
	mediaURL := localFileURLForTest(mediaPath)
	ch := model.Channel{model.KeyName: "StaleLocal", model.KeyURL: mediaURL}
	ch.EnsureKey()

	t.Run("deleted_unloaded_rev0_config_fails_closed", func(t *testing.T) {
		a := newTestAppWithStore(t)
		a.disableVideoOpen = true
		// Stale unloaded Rev-0 local config placeholder in a.configs (not present in SQLite).
		staleCfg := &model.Config{ID: "cfg-deleted-rev0", Title: "Deleted", Type: model.ConfigTypeLocal, Rev: 0}
		a.configs = []*model.Config{staleCfg}
		if a.allowsLocalFileOrigin(staleCfg.ID, staleCfg, ch, mediaURL, false, "", localFileLaunchBuiltIn, false) {
			t.Fatal("allowsLocalFileOrigin returned true for deleted unloaded Rev-0 config, want false")
		}
		a.openChannelInPlayerFromConfig(staleCfg.ID, ch, []model.Channel{ch}, 0)
		if a.player.loadErr != remoteLocalPlaybackError || a.player.isLocalFile {
			t.Fatalf("deleted unloaded Rev-0 config unexpectedly played: loadErr=%q isLocal=%v",
				a.player.loadErr, a.player.isLocalFile)
		}
	})

	t.Run("sqlite_read_error_fails_closed", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "closed.db")
		st, err := store.Open(dbPath)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		localCfg := &model.Config{
			ID:       "cfg-sql-err",
			Title:    "ClosedDB",
			Type:     model.ConfigTypeLocal,
			Selected: true,
			Channels: []model.Channel{ch},
		}
		localCfg.NormalizeDefaults()
		if err := st.SaveConfig(localCfg); err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}
		a := newAppWithStore(st)
		a.disableVideoOpen = true
		a.reloadFromStore()
		liveCfg := a.findConfigByID(localCfg.ID)
		// Also test with Rev:0 / Channels:nil to prove SQLite errors fail closed regardless of cache state.
		stalePlaceholder := &model.Config{ID: localCfg.ID, Title: localCfg.Title, Type: model.ConfigTypeLocal, Rev: 0}

		// Close SQLite so GetConfig returns a real database error (not ErrNoRows).
		if err := st.Close(); err != nil {
			t.Fatalf("st.Close: %v", err)
		}
		if a.allowsLocalFileOrigin(liveCfg.ID, liveCfg, ch, mediaURL, false, "", localFileLaunchBuiltIn, false) {
			t.Fatal("allowsLocalFileOrigin returned true on SQLite error (loaded cfg), want false")
		}
		if a.allowsLocalFileOrigin(stalePlaceholder.ID, stalePlaceholder, ch, mediaURL, false, "", localFileLaunchBuiltIn, false) {
			t.Fatal("allowsLocalFileOrigin returned true on SQLite error (Rev-0 unloaded cfg), want false")
		}
	})
}

// TestWindowsDriveRelativeUNCRootedAndPOSIXNewlinePaths verifies Codex #11d:
// 1. Windows drive-relative paths resolve against same-drive cwd or =X: env var and fail closed otherwise.
// 2. Windows rooted paths (\clip.mp4) preserve UNC share roots (\\server\share) and fail closed on invalid cwd.
// 3. Raw POSIX paths preserve trailing newline characters verbatim without collapsing onto sibling filenames.
func TestWindowsDriveRelativeUNCRootedAndPOSIXNewlinePaths(t *testing.T) {
	t.Run("windows_drive_relative", func(t *testing.T) {
		got, err := localPathToCastFileURLWithEnv(`C:clip.mp4`, "windows",
			func() (string, error) { return `C:\dir`, nil }, nil)
		if err != nil || got != "file:///C:/dir/clip.mp4" {
			t.Fatalf("same-drive C:clip.mp4 = (%q, %v), want (%q, nil)", got, err, "file:///C:/dir/clip.mp4")
		}

		// Preserves ".." and trailing space without lexical cleanup.
		gotSub, err := localPathToCastFileURLWithEnv(`c:sub\..\clip.mp4 `, "windows",
			func() (string, error) { return `C:\dir`, nil }, nil)
		if err != nil || gotSub != "file:///C:/dir/sub/../clip.mp4%20" {
			t.Fatalf("same-drive c:sub\\..\\clip.mp4  = (%q, %v), want (%q, nil)", gotSub, err, "file:///C:/dir/sub/../clip.mp4%20")
		}

		// Other drive with =D: environment variable resolves accurately.
		gotEnv, err := localPathToCastFileURLWithEnv(`D:clip.mp4`, "windows",
			func() (string, error) { return `C:\dir`, nil },
			func(k string) string {
				if k == "=D:" {
					return `D:\media`
				}
				return ""
			})
		if err != nil || gotEnv != "file:///D:/media/clip.mp4" {
			t.Fatalf("env-backed D:clip.mp4 = (%q, %v), want (%q, nil)", gotEnv, err, "file:///D:/media/clip.mp4")
		}

		// Other drive without known working directory MUST fail closed (never file:///D:clip.mp4).
		if bad, err := localPathToCastFileURLWithEnv(`D:clip.mp4`, "windows",
			func() (string, error) { return `C:\dir`, nil },
			func(string) string { return "" }); err == nil {
			t.Fatalf("other-drive D:clip.mp4 without dir unexpectedly succeeded: %q", bad)
		}
	})

	t.Run("windows_rooted_with_unc_cwd", func(t *testing.T) {
		got, err := localPathToCastFileURLWithEnv(`\clip.mp4`, "windows",
			func() (string, error) { return `\\server\share\dir`, nil }, nil)
		if err != nil || got != "file://server/share/clip.mp4" {
			t.Fatalf("UNC rooted \\clip.mp4 = (%q, %v), want (%q, nil)", got, err, "file://server/share/clip.mp4")
		}

		gotDrive, err := localPathToCastFileURLWithEnv(`\clip.mp4`, "windows",
			func() (string, error) { return `C:\dir`, nil }, nil)
		if err != nil || gotDrive != "file:///C:/clip.mp4" {
			t.Fatalf("drive rooted \\clip.mp4 = (%q, %v), want (%q, nil)", gotDrive, err, "file:///C:/clip.mp4")
		}

		// Non-drive, non-UNC cwd MUST fail closed rather than emitting file:///clip.mp4.
		if bad, err := localPathToCastFileURLWithEnv(`\clip.mp4`, "windows",
			func() (string, error) { return `relative\dir`, nil }, nil); err == nil {
			t.Fatalf("rooted \\clip.mp4 with invalid cwd unexpectedly succeeded: %q", bad)
		}

		// Mixed-separator UNC paths (\/ and /\) must be recognized as UNC, not rooted on cwd drive.
		for _, unc := range []string{`\/server/share/clip.mp4`, `/\server\share\clip.mp4`} {
			gotMix, err := localPathToCastFileURLWithEnv(unc, "windows",
				func() (string, error) { return `C:\dir`, nil }, nil)
			if err != nil || gotMix != "file://server/share/clip.mp4" {
				t.Fatalf("mixed-separator UNC %q = (%q, %v), want (%q, nil)", unc, gotMix, err, "file://server/share/clip.mp4")
			}
		}
	})

	t.Run("posix_trailing_newline_and_whitespace_only_relative_preserved", func(t *testing.T) {
		const rawWithNewline = "/media/clip.mp4\n"
		if got := normalizePlaybackRawURL(rawWithNewline); got != rawWithNewline {
			t.Fatalf("normalizePlaybackRawURL(%q) = %q, want verbatim %q", rawWithNewline, got, rawWithNewline)
		}
		if localPlaybackTargetMatches("/media/clip.mp4", rawWithNewline) {
			t.Fatal("localPlaybackTargetMatches falsely matched /media/clip.mp4 against /media/clip.mp4\\n")
		}
		if !localPlaybackTargetMatches(rawWithNewline, rawWithNewline) {
			t.Fatal("localPlaybackTargetMatches did not match identical /media/clip.mp4\\n")
		}

		// Whitespace-only POSIX relative filename ("\t\n") is preserved verbatim, not dropped to "".
		const wsRelative = "\t\n"
		if got := normalizePlaybackRawURL(wsRelative); got != wsRelative {
			t.Fatalf("normalizePlaybackRawURL(%q) = %q, want verbatim %q", wsRelative, got, wsRelative)
		}
		if !localPlaybackTargetMatches(wsRelative, wsRelative) {
			t.Fatal("localPlaybackTargetMatches did not match identical whitespace-only relative path")
		}
		castURL, err := localPathToCastFileURLWithWD(wsRelative, "darwin", func() (string, error) {
			return "/tmp/work", nil
		})
		if err != nil || castURL != "file:///tmp/work/%09%0A" {
			t.Fatalf("localPathToCastFileURLWithWD(%q) = (%q, %v), want (%q, nil)", wsRelative, castURL, err, "file:///tmp/work/%09%0A")
		}
	})
}

// TestTrailingSpaceLocalPathsConsistentAcrossBuiltInExternalAndSplit verifies
// Codex #11b Finding 3: built-in Fusion, split playback, and external launch
// all preserve significant trailing spaces through verification and handoff,
// accepting owned trailing-space files and rejecting mismatched ones.
func TestTrailingSpaceLocalPathsConsistentAcrossBuiltInExternalAndSplit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX trailing-space filenames")
	}
	dir := t.TempDir()
	plainVideo := filepath.Join(dir, "video.mp4")
	spaceVideo := plainVideo + " "
	plainAudio := filepath.Join(dir, "audio.m4a")
	spaceAudio := plainAudio + " "
	for _, p := range []string{plainVideo, spaceVideo, plainAudio, spaceAudio} {
		if err := os.WriteFile(p, []byte("fixture"), 0o600); err != nil {
			t.Fatalf("WriteFile(%s): %v", p, err)
		}
	}

	a := newTestAppWithStore(t)
	a.disableVideoOpen = true
	a.settings.language = "简体中文"

	ownedCfg := &model.Config{
		ID:       "cfg-space-consistency",
		Title:    "空格本地源",
		Type:     model.ConfigTypeLocal,
		Selected: true,
		Channels: []model.Channel{
			{
				model.KeyName:        "SpaceFusion",
				model.KeyURL:         spaceVideo,
				model.KeyIsFusion:    "1",
				model.KeyFusionVideo: spaceVideo,
				model.KeyFusionAudio: spaceAudio,
			},
			{
				model.KeyName:        "PlainFusion",
				model.KeyURL:         plainVideo,
				model.KeyIsFusion:    "1",
				model.KeyFusionVideo: plainVideo,
				model.KeyFusionAudio: plainAudio,
			},
			{
				model.KeyName: "SpaceSingle",
				model.KeyURL:  spaceVideo,
			},
			{
				model.KeyName: "PlainSingle",
				model.KeyURL:  plainVideo,
			},
		},
	}
	ownedCfg.NormalizeDefaults()
	if err := a.store.SaveConfig(ownedCfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if err := a.store.SelectConfig(ownedCfg.ID); err != nil {
		t.Fatalf("SelectConfig: %v", err)
	}
	a.reloadFromStore()
	liveCfg := a.findConfigByID(ownedCfg.ID)

	// 1. Built-in Fusion: owned trailing-space Fusion targets play with exact paths.
	spaceFusionCh := liveCfg.Channels[0]
	a.openChannelInPlayerFromConfig(liveCfg.ID, spaceFusionCh, liveCfg.Channels, 0)
	if a.player.loadErr != "" || !a.player.isLocalFile || a.player.localPath != spaceVideo {
		t.Fatalf("built-in owned space Fusion failed: loadErr=%q isLocal=%v localPath=%q want=%q",
			a.player.loadErr, a.player.isLocalFile, a.player.localPath, spaceVideo)
	}

	// Built-in Fusion: tampered trailing-space Fusion audio referencing plain-only entry is refused.
	tamperedFusion := liveCfg.Channels[1].Clone()
	tamperedFusion[model.KeyFusionAudio] = spaceAudio
	a.openChannelInPlayerFromConfig(liveCfg.ID, tamperedFusion, []model.Channel{tamperedFusion}, 0)
	if a.player.loadErr != remoteLocalPlaybackError || a.player.isLocalFile {
		t.Fatalf("built-in tampered space Fusion should be refused: loadErr=%q isLocal=%v",
			a.player.loadErr, a.player.isLocalFile)
	}

	// 2. Split playback: owned trailing-space Fusion targets succeed with exact paths,
	//    while tampered trailing-space Fusion targeting plain-only entry is refused!
	opts, err := a.splitSlotStreamOptions(liveCfg, spaceFusionCh, channelRawURL(spaceFusionCh))
	if err != nil {
		t.Fatalf("splitSlotStreamOptions(owned space Fusion): %v", err)
	}
	if !opts.AllowLocalFile || opts.URL != spaceVideo || opts.FusionAudioURL != spaceAudio {
		t.Fatalf("split owned space Fusion opts = (allow=%v url=%q audio=%q), want (true, %q, %q)",
			opts.AllowLocalFile, opts.URL, opts.FusionAudioURL, spaceVideo, spaceAudio)
	}
	if _, err := a.splitSlotStreamOptions(liveCfg, tamperedFusion, channelRawURL(tamperedFusion)); !errors.Is(err, errSplitLocalOrigin) {
		t.Fatalf("split tampered space Fusion error = %v, want errSplitLocalOrigin", err)
	}

	// 3. External launch (explicit and default IINA): owned trailing-space file passes
	//    exact path to launcher; tampered trailing-space file targeting plain-only entry is refused.
	var launchedTarget string
	a.testLaunchExternalPlayer = func(_ player.ExternalPlayerKind, target string) error {
		launchedTarget = target
		return nil
	}
	spaceSingleCh := liveCfg.Channels[2]
	a.launchChannelInExternal(liveCfg.ID, spaceSingleCh, player.ExternalVLC)
	if launchedTarget != spaceVideo {
		t.Fatalf("explicit external launch target = %q, want %q", launchedTarget, spaceVideo)
	}

	launchedTarget = ""
	a.settings.defaultPlayer = "IINA"
	a.dispatchFn = func(fn func()) { fn() }
	a.openChannelInPlayerFromConfig(liveCfg.ID, spaceSingleCh, liveCfg.Channels, 2)
	if launchedTarget != spaceVideo {
		t.Fatalf("default IINA launch target = %q, want %q", launchedTarget, spaceVideo)
	}

	launchedTarget = ""
	tamperedSingle := liveCfg.Channels[3].Clone()
	tamperedSingle[model.KeyURL] = spaceVideo
	tamperedSingle[model.KeySourceConfigID] = liveCfg.ID
	tamperedSingle[model.KeySourceEntryID] = liveCfg.Channels[3].EntryID()
	a.openChannelInPlayerFromConfig(liveCfg.ID, tamperedSingle, []model.Channel{tamperedSingle}, 0)
	if launchedTarget != "" {
		t.Fatalf("tampered trailing-space external launch unexpectedly launched %q", launchedTarget)
	}
}

// TestShareChannelRoundTripBareProxyAndEqualsHeaders verifies Codex #11 Findings
// 4 and 5 end-to-end through share dialog inspection, link generation, parsing,
// recipient confirmation, and confirmed playback application.
func TestShareChannelRoundTripBareProxyAndEqualsHeaders(t *testing.T) {
	cases := []struct {
		name      string
		ch        model.Channel
		wantProxy string
	}{
		{
			name: "bare_http_proxy_with_equals_auth_and_cookie",
			ch: model.Channel{
				model.KeyName:       "Bare HTTP + Equals Headers",
				model.KeyURL:        "https://stream.example.test/live.m3u8",
				model.KeyHTTPProxy:  "proxy.example:8080",
				model.KeyHTTPHeader: "Authorization=Bearer secret-token\nCookie=sid=123; theme=dark",
			},
			wantProxy: "http://proxy.example:8080",
		},
		{
			name: "bare_socks5_proxy_with_equals_auth_and_cookie",
			ch: model.Channel{
				model.KeyName:        "Bare SOCKS5 + Equals Headers",
				model.KeyURL:         "https://stream.example.test/live.m3u8",
				model.KeySOCKS5Proxy: "socks.example:1080",
				model.KeyHTTPHeader:  "Authorization=Bearer secret-token\nCookie=sid=123; theme=dark",
			},
			wantProxy: "socks5://socks.example:1080",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender := newTestAppWithStore(t)
			sender.settings.language = "简体中文"
			sender.openShareChannelDeepLink(tc.ch)

			if !sender.shareLinkOpen || sender.shareLinkErr != "" || !sender.shareLinkSecretCapable {
				t.Fatalf("share sheet unexpected state: open=%v err=%q secretCapable=%v",
					sender.shareLinkOpen, sender.shareLinkErr, sender.shareLinkSecretCapable)
			}
			if sender.shareLinkReport.InvalidProxyOmitted || !sender.shareLinkReport.ProxyConfirmation {
				t.Fatalf("bare proxy dropped or misclassified: %+v", sender.shareLinkReport)
			}

			// Opt in to include credentials via the real modal toggle.
			tt := newUITester(t, sender.mountWindowUI(windowMain, sender.mountShareLinkModal), 720, 620)
			if err := tt.Click("包含账号密码与敏感请求头"); err != nil {
				t.Fatalf("Click secrets toggle: %v", err)
			}
			if sender.shareLinkErr != "" || !sender.shareIncludeSecrets {
				t.Fatalf("opt-in failed: err=%q includeSecrets=%v", sender.shareLinkErr, sender.shareIncludeSecrets)
			}
			modalText := strings.Join(tt.Texts(), "\n")
			if !strings.Contains(modalText, "Authorization, Cookie, 专用代理") {
				t.Fatalf("opt-in modal did not report Authorization, Cookie, and proxy confirmation:\n%s", modalText)
			}
			shareURL := sender.shareLinkURL

			// Recipient opens the generated link and confirms applying proxy + headers.
			recipient := newTestAppWithStore(t)
			recipient.disableVideoOpen = true
			recipient.settings.language = "简体中文"
			recipient.handleDeepLink(shareURL)
			if !recipient.deepLinkPlayConfirmOpen || recipient.deepLinkPlayPending == nil {
				t.Fatalf("recipient confirmation dialog did not open for %q", shareURL)
			}
			recTT := newUITester(t, recipient.mountWindowUI(windowMain, recipient.mountShareLinkModal), 720, 620)
			if err := recTT.Click("应用并播放"); err != nil {
				t.Fatalf("Click apply: %v", err)
			}
			if !recipient.player.sessionActive || recipient.player.channel == nil {
				t.Fatal("confirmed play did not launch playback")
			}
			_, _, hdrs := recipient.resolveChannelHeaders(nil, recipient.player.channel)
			if hdrs["Authorization"] != "Bearer secret-token" {
				t.Errorf("Authorization = %q, want %q", hdrs["Authorization"], "Bearer secret-token")
			}
			if hdrs["Cookie"] != "sid=123; theme=dark" {
				t.Errorf("Cookie = %q, want %q", hdrs["Cookie"], "sid=123; theme=dark")
			}
			proxyURL, proxyErr := recipient.resolveProxyURLForChannel(nil, recipient.player.channel)
			if proxyErr != nil || proxyURL != tc.wantProxy {
				t.Errorf("resolved proxy = %q (err=%v), want %q", proxyURL, proxyErr, tc.wantProxy)
			}
		})
	}
}
