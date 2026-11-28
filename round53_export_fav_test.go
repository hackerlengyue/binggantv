package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"kankan/internal/model"
	"kankan/internal/source"
	"kankan/internal/store"
)

func TestRound53M3UExportPreservesSourcePlaybackUserAgent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "demo-b" {
			http.Error(w, "bad ua", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:2,\nseg.ts\n#EXT-X-ENDLIST\n")
	}))
	t.Cleanup(srv.Close)

	streamURL := srv.URL + "/demo-a.m3u8"
	subURL := srv.URL + "/demo-b.m3u8"
	ch := model.Channel{
		model.KeyName: "demo-a",
		model.KeyURL:  streamURL,
	}
	ch.SetSubChannels([]model.Channel{{
		model.KeyName: "demo-a",
		model.KeyURL:  subURL,
	}})
	cfg := &model.Config{
		ID:       "cfg-ua-export",
		Title:    "UA Source",
		Type:     model.ConfigTypeRemote,
		Headers:  map[string]string{"User-Agent": "demo-b"},
		Channels: []model.Channel{ch},
	}

	a := &app{configs: []*model.Config{cfg}, httpClient: srv.Client()}

	checkPlayable := func(label string, playCfg *model.Config, route model.Channel) {
		t.Helper()
		ua, ref, hdrs := a.resolveChannelHeaders(playCfg, route)
		if ref != "" {
			hdrs["Referer"] = ref
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, route.URL(), nil)
		if err != nil {
			t.Fatalf("%s: build request: %v", label, err)
		}
		source.ApplyHeaders(req, hdrs, ua)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("%s: GET: %v", label, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %d (sent UA=%q), want 200", label, resp.StatusCode, ua)
		}
	}

	// Control: original config succeeds with User-Agent: demo-b.
	checkPlayable("original", cfg, cfg.Channels[0])

	// 1. Full config export -> reimport -> playback succeeds for primary and alternate route.
	fullM3U, exported, skipped, err := a.buildExportM3U(t.Context(), cfg, cfg.Channels, nil, &model.PlaylistResult{
		Categories:    cfg.CategoryList,
		URLTvgs:       cfg.URLTvgs,
		Catchup:       cfg.Catchup,
		CatchupSource: cfg.CatchupSource,
	})
	if err != nil || exported != 2 || skipped != 0 {
		t.Fatalf("full export: exported=%d skipped=%d err=%v\n%s", exported, skipped, err, fullM3U)
	}
	reimportedFull, err := source.ImportLocalBytes("reimported-full", []byte(fullM3U))
	if err != nil || len(reimportedFull.Channels) != 1 || reimportedFull.Channels[0].SubChannelCount() != 1 {
		t.Fatalf("reimport full: err=%v channels=%+v", err, reimportedFull)
	}
	checkPlayable("reimported-full-primary", reimportedFull, reimportedFull.Channels[0])
	checkPlayable("reimported-full-alt", reimportedFull, reimportedFull.Channels[0].SubChannels()[0])

	// 2. Selected-channel export -> reimport -> playback succeeds.
	selM3U, exported, skipped, err := a.buildExportM3U(t.Context(), cfg, cfg.Channels[:1], nil, nil)
	if err != nil || exported != 2 || skipped != 0 {
		t.Fatalf("selected export: exported=%d skipped=%d err=%v\n%s", exported, skipped, err, selM3U)
	}
	reimportedSel, err := source.ImportLocalBytes("reimported-sel", []byte(selM3U))
	if err != nil || len(reimportedSel.Channels) != 1 {
		t.Fatalf("reimport selected: err=%v channels=%+v", err, reimportedSel)
	}
	checkPlayable("reimported-selected", reimportedSel, reimportedSel.Channels[0])

	// Original source channel must remain unmodified.
	if cfg.Channels[0][model.KeyHTTPUserAgent] != "" {
		t.Fatalf("export mutated original channel: %q", cfg.Channels[0][model.KeyHTTPUserAgent])
	}

	// 3. Explicit default-platform User-Agent must survive export even when global customUserAgent differs,
	// and source-level Referer + safe non-credential headers (Accept-Language) must round-trip while secret
	// and origin-scoped headers (Authorization, Cookie, X-API-Key) are never leaked into plain-text M3U.
	hdrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != defaultPlatformUserAgent() ||
			r.Header.Get("Referer") != "https://ref.demo.test/" ||
			r.Header.Get("Accept-Language") != "zh-CN" {
			http.Error(w, "bad headers", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:2,\nseg.ts\n#EXT-X-ENDLIST\n")
	}))
	t.Cleanup(hdrSrv.Close)

	hdrCh := model.Channel{model.KeyName: "demo-hdr", model.KeyURL: hdrSrv.URL + "/p.m3u8"}
	hdrCh.SetSubChannels([]model.Channel{{model.KeyName: "demo-hdr", model.KeyURL: hdrSrv.URL + "/a.m3u8"}})
	hdrCfg := &model.Config{
		ID:    "cfg-hdr-export",
		Title: "Header Source",
		Type:  model.ConfigTypeRemote,
		Headers: map[string]string{
			"User-Agent":      defaultPlatformUserAgent(),
			"Referer":         "https://ref.demo.test/",
			"Accept-Language": "zh-CN",
			"X-API-Key":       "secret-api-key-do-not-export",
			"Authorization":   "Bearer secret-do-not-export",
			"Cookie":          "sid=secret-do-not-export",
		},
		Channels: []model.Channel{hdrCh},
	}
	aGlobal := &app{
		configs:    []*model.Config{hdrCfg},
		httpClient: hdrSrv.Client(),
		settings:   uiSettings{customUserAgent: "GlobalOverrideUA/9.9"},
	}
	checkHdr := func(label string, playCfg *model.Config, route model.Channel) {
		t.Helper()
		ua, ref, hdrs := aGlobal.resolveChannelHeaders(playCfg, route)
		if ref != "" {
			hdrs["Referer"] = ref
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, route.URL(), nil)
		if err != nil {
			t.Fatal(err)
		}
		source.ApplyHeaders(req, hdrs, ua)
		resp, err := hdrSrv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %d (ua=%q ref=%q hdrs=%+v), want 200", label, resp.StatusCode, ua, ref, hdrs)
		}
	}
	checkHdr("hdr-original", hdrCfg, hdrCfg.Channels[0])
	expContent, expCount, expSkip, err := aGlobal.buildExportM3U(t.Context(), hdrCfg, hdrCfg.Channels, nil, nil)
	if err != nil || expCount != 2 || expSkip != 0 {
		t.Fatalf("hdr export: count=%d skip=%d err=%v\n%s", expCount, expSkip, err, expContent)
	}
	if bytesContainsAny(expContent, "secret-do-not-export", "Authorization", "Cookie") {
		t.Fatalf("export leaked secret credentials:\n%s", expContent)
	}
	reimportedHdr, err := source.ImportLocalBytes("reimported-hdr", []byte(expContent))
	if err != nil || len(reimportedHdr.Channels) != 1 || reimportedHdr.Channels[0].SubChannelCount() != 1 {
		t.Fatalf("reimport hdr: err=%v cfg=%+v", err, reimportedHdr)
	}
	checkHdr("hdr-reimported-primary", reimportedHdr, reimportedHdr.Channels[0])
	checkHdr("hdr-reimported-alt", reimportedHdr, reimportedHdr.Channels[0].SubChannels()[0])
}

func bytesContainsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) > 0 && containsFold(s, sub) {
			return true
		}
	}
	return false
}

func containsFold(s, sub string) bool {
	return len(sub) <= len(s) && func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			match := true
			for j := 0; j < len(sub); j++ {
				a, b := s[i+j], sub[j]
				if a >= 'A' && a <= 'Z' {
					a += 'a' - 'A'
				}
				if b >= 'A' && b <= 'Z' {
					b += 'a' - 'A'
				}
				if a != b {
					match = false
					break
				}
			}
			if match {
				return true
			}
		}
		return false
	}()
}

func TestRound53EqualsHeaderSyntaxFavoritesHistoryAndProgressIsolation(t *testing.T) {
	streamURL := "http://127.0.0.1:9999/shared-clip.mp4"
	m3uAlpha := fmt.Sprintf("#EXTM3U\n#EXTINF:-1 http-header=\"X-Route=alpha\",demo-a\n%s\n", streamURL)
	m3uBeta := fmt.Sprintf("#EXTM3U\n#EXTINF:-1 http-header=\"X-Route=beta\",demo-a\n%s\n", streamURL)

	cfgA, err := source.ImportLocalBytes("alpha", []byte(m3uAlpha))
	if err != nil || len(cfgA.Channels) != 1 {
		t.Fatalf("import alpha: %v", err)
	}
	cfgB, err := source.ImportLocalBytes("beta", []byte(m3uBeta))
	if err != nil || len(cfgB.Channels) != 1 {
		t.Fatalf("import beta: %v", err)
	}
	if cfgA.Channels[0].Key() == cfgB.Channels[0].Key() {
		t.Fatalf("channels with X-Route=alpha vs X-Route=beta collided on key %q", cfgA.Channels[0].Key())
	}

	st := openMemoryStore(t)
	a := &app{
		store:            st,
		configs:          []*model.Config{cfgA, cfgB},
		disableVideoOpen: true,
		settings:         uiSettings{recordPlaybackProgress: true},
	}

	// Favorites and Recently Played must keep both entries separate.
	if err := a.toggleFavoriteFromConfig(cfgA, cfgA.Channels[0]); err != nil {
		t.Fatal(err)
	}
	if a.isChannelFavorited(cfgB, cfgB.Channels[0]) {
		t.Fatal("favoriting X-Route=alpha must not mark X-Route=beta as favorited")
	}
	if err := a.toggleFavoriteFromConfig(cfgB, cfgB.Channels[0]); err != nil {
		t.Fatal(err)
	}
	if len(a.favorites) != 2 {
		t.Fatalf("favorites = %d, want 2", len(a.favorites))
	}
	a.recordRecentlyPlayed(cfgA.ID, cfgA.Channels[0])
	a.recordRecentlyPlayed(cfgB.ID, cfgB.Channels[0])
	if len(a.recentPlayed) != 2 {
		t.Fatalf("recentPlayed = %d, want 2", len(a.recentPlayed))
	}

	// Playback progress IDs for X-Route=alpha vs X-Route=beta must stay isolated.
	a.openChannelInPlayerFromConfig(cfgA.ID, cfgA.Channels[0], cfgA.Channels, 0)
	idA, kindA := a.currentPlaybackProgressID()
	if idA == "" || kindA != "network" {
		t.Fatalf("alpha progress ID = %q (%q)", idA, kindA)
	}
	if err := st.SavePlaybackProgress(model.PlaybackProgress{
		ID: idA, Kind: kindA, PositionSec: 17, DurationSec: 24,
	}); err != nil {
		t.Fatal(err)
	}

	a.openChannelInPlayerFromConfig(cfgB.ID, cfgB.Channels[0], cfgB.Channels, 0)
	idB, kindB := a.currentPlaybackProgressID()
	if idB == "" || idB == idA || kindB != "network" {
		t.Fatalf("beta progress ID = %q (same as alpha=%q)", idB, idA)
	}
	if a.player.resumeSec != 0 {
		t.Fatalf("beta inherited alpha checkpoint: resumeSec=%v, want 0", a.player.resumeSec)
	}

	// Reopening alpha restores its own 17s checkpoint.
	a.openChannelInPlayerFromConfig(cfgA.ID, cfgA.Channels[0], cfgA.Channels, 0)
	if a.player.resumeSec != 17 {
		t.Fatalf("alpha resumeSec = %v, want 17", a.player.resumeSec)
	}
}

func TestRound53HeaderSelectedStreamsKeepSeparateFavoritesAndHistory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Demo") {
		case "demo-b":
			fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\nb.ts\n")
		case "demo-c":
			fmt.Fprint(w, "#EXTM3U\n#EXTINF:2,\nc.ts\n")
		default:
			http.Error(w, "missing header", http.StatusForbidden)
		}
	}))
	t.Cleanup(srv.Close)

	streamURL := srv.URL + "/demo-a.m3u8"
	makeCfg := func(id, headerVal string) *model.Config {
		ch := model.Channel{
			model.KeyName: "demo-a",
			model.KeyURL:  streamURL,
		}
		ch.EnsureKey()
		return &model.Config{
			ID:       id,
			Title:    "Source " + headerVal,
			Type:     model.ConfigTypeRemote,
			Headers:  map[string]string{"X-Demo": headerVal},
			Channels: []model.Channel{ch},
		}
	}

	for _, backend := range []string{"sqlite", "memory"} {
		t.Run(backend, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "kankan.db")
			var st *store.Store
			if backend == "sqlite" {
				var err error
				st, err = store.Open(dbPath)
				if err != nil {
					t.Fatalf("store.Open: %v", err)
				}
				t.Cleanup(func() { _ = st.Close() })
			}
			cfgB := makeCfg("cfg-b", "demo-b")
			cfgC := makeCfg("cfg-c", "demo-c")
			a := &app{
				store:   st,
				configs: []*model.Config{cfgB, cfgC},
			}

			// Favorite stream 1 (X-Demo: demo-b).
			a.activeConfigID = cfgB.ID
			if err := a.toggleFavoriteFromConfig(cfgB, cfgB.Channels[0]); err != nil {
				t.Fatalf("favorite demo-b: %v", err)
			}
			if !a.isChannelFavorited(cfgB, cfgB.Channels[0]) {
				t.Fatal("demo-b should be marked favorited")
			}
			if a.isChannelFavorited(cfgC, cfgC.Channels[0]) {
				t.Fatal("favoriting demo-b must NOT mark demo-c as favorited")
			}

			// Favorite stream 2 (X-Demo: demo-c); both must remain saved!
			a.activeConfigID = cfgC.ID
			if err := a.toggleFavoriteFromConfig(cfgC, cfgC.Channels[0]); err != nil {
				t.Fatalf("favorite demo-c: %v", err)
			}
			if len(a.favorites) != 2 {
				t.Fatalf("favorites count = %d, want 2", len(a.favorites))
			}
			if !a.isChannelFavorited(cfgB, cfgB.Channels[0]) || !a.isChannelFavorited(cfgC, cfgC.Channels[0]) {
				t.Fatal("both demo-b and demo-c should be marked favorited")
			}

			// Verify each saved favorite resolves its own X-Demo header and reaches its own playlist.
			seenPlaylists := map[string]bool{}
			for _, fav := range a.favorites {
				ua, ref, hdrs := a.resolveChannelHeaders(nil, fav.Channel)
				if ref != "" {
					hdrs["Referer"] = ref
				}
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fav.Channel.URL(), nil)
				if err != nil {
					t.Fatal(err)
				}
				source.ApplyHeaders(req, hdrs, ua)
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("favorite %q status = %d", fav.Key, resp.StatusCode)
				}
				seenPlaylists[string(body)] = true
			}
			if len(seenPlaylists) != 2 {
				t.Fatalf("expected 2 distinct playlists from favorites, got %d: %+v", len(seenPlaylists), seenPlaylists)
			}

			// Play both streams -> Recently Played must retain 2 distinct rows!
			a.recordRecentlyPlayed(cfgB.ID, cfgB.Channels[0])
			a.recordRecentlyPlayed(cfgC.ID, cfgC.Channels[0])
			if len(a.recentPlayed) != 2 {
				t.Fatalf("recently played count = %d, want 2", len(a.recentPlayed))
			}
			headersSeen := map[string]bool{}
			for _, rp := range a.recentPlayed {
				_, _, hdrs := a.resolveChannelHeaders(nil, rp.Channel)
				headersSeen[hdrs["X-Demo"]] = true
			}
			if !headersSeen["demo-b"] || !headersSeen["demo-c"] {
				t.Fatalf("recently played headers = %+v, want both demo-b and demo-c", headersSeen)
			}

			// Unfavoriting demo-b must leave demo-c intact!
			if err := a.toggleFavoriteFromConfig(cfgB, cfgB.Channels[0]); err != nil {
				t.Fatalf("unfavorite demo-b: %v", err)
			}
			if len(a.favorites) != 1 || a.isChannelFavorited(cfgB, cfgB.Channels[0]) || !a.isChannelFavorited(cfgC, cfgC.Channels[0]) {
				t.Fatalf("after unfavoriting demo-b: count=%d favB=%t favC=%t",
					len(a.favorites), a.isChannelFavorited(cfgB, cfgB.Channels[0]), a.isChannelFavorited(cfgC, cfgC.Channels[0]))
			}

			// Reopen SQLite store to verify persisted Favorites & Recently Played stay distinct.
			if backend == "sqlite" {
				_ = st.Close()
				st2, err := store.Open(dbPath)
				if err != nil {
					t.Fatalf("reopen store: %v", err)
				}
				t.Cleanup(func() { _ = st2.Close() })
				favs, err := st2.ListFavorites()
				if err != nil || len(favs) != 1 {
					t.Fatalf("reloaded favorites = %d, err=%v", len(favs), err)
				}
				recs, err := st2.ListRecentlyPlayed(10)
				if err != nil || len(recs) != 2 {
					t.Fatalf("reloaded recently played = %d, err=%v", len(recs), err)
				}
			}
		})
	}
}
