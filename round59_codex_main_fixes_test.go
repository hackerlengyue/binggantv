package main

// Round59 Codex main-window findings.
//
// P1: deleting or archiving the applied configuration lets the store reconcile
// a replacement that was lazily listed from ListConfigSummaries, so the
// replacement must be hydrated before the sidebar renders it as an empty
// playlist.
// P2: the foreground guide refresh must check the guide the player actually
// serves (exact, unredacted cache keys for the playing channel) and must not
// restart a lookup that is already in flight.

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/store"
)

func round59MainGuideXMLFor(now time.Time) string {
	start := now.Add(-30 * time.Minute).Format("20060102150405 -0700")
	stop := now.Add(30 * time.Minute).Format("20060102150405 -0700")
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<tv>
  <channel id="c1"><display-name>CCTV-1</display-name></channel>
  <programme start="%s" stop="%s" channel="c1"><title>Show</title></programme>
</tv>`, start, stop)
}

// round59MainGuideServer serves one XMLTV guide for every request path.
func round59MainGuideServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, round59MainGuideXMLFor(time.Now()))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// round59MainSaveConfig persists a local config with one channel per name, so
// a cold start can list it as a summary without its channel JSON.
func round59MainSaveConfig(t *testing.T, st *store.Store, id, title string, channelNames ...string) {
	t.Helper()
	cfg := &model.Config{ID: id, Title: title, Type: model.ConfigTypeLocal}
	for _, name := range channelNames {
		ch := model.Channel{
			model.KeyName: name,
			model.KeyURL:  "http://media.example/" + id + "/" + name + ".m3u8",
		}
		ch.EnsureKey()
		cfg.Channels = append(cfg.Channels, ch)
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("save config %s: %v", id, err)
	}
}

// round59MainEPGApp builds an app whose guide lookups use a private cache
// directory and a pinned direct transport: no system proxy state can change
// the cache key between the seed lookup and the freshness probe.
func round59MainEPGApp(t *testing.T) *app {
	t.Helper()
	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(func() { a.shutdown() })
	a.settings.enableEPG = true
	a.settings.refreshInterval = 30
	a.settings.useSystemHTTPProxy = false
	a.settings.epgDefaultURL = ""
	a.settings.epgBackupURL1 = ""
	a.settings.epgBackupURL2 = ""
	a.settings.epgBackupURL3 = ""
	a.epgMgr = epg.NewManager(t.TempDir(), 2*time.Hour)
	return a
}

// round59MainAddConfig registers an in-memory config with one channel and
// returns that channel, keyed like a parsed playlist entry.
func round59MainAddConfig(a *app, id, guideURL, channelName string) model.Channel {
	ch := model.Channel{
		model.KeyName: channelName,
		model.KeyURL:  "http://media.example/" + id + "/live.m3u8",
	}
	ch.EnsureKey()
	a.configs = append(a.configs, &model.Config{
		ID:           id,
		Title:        id,
		Type:         model.ConfigTypeLocal,
		EPGURL:       guideURL,
		Channels:     []model.Channel{ch},
		ChannelCount: 1,
	})
	return ch
}

// round59MainSeedGuide runs a real player-source lookup so the cache entry is
// written by the same code path playback uses.
func round59MainSeedGuide(t *testing.T, a *app, ch model.Channel) {
	t.Helper()
	specs := a.activeEPGSources()
	if len(specs) == 0 {
		t.Fatal("activeEPGSources returned no sources for a configured guide")
	}
	res := a.epgMgr.Lookup(t.Context(), nil, ch, specs, time.Now())
	if len(res.Attempts) == 0 || !res.Attempts[0].Success {
		t.Fatalf("seed guide lookup failed: %+v", res.Attempts)
	}
}

// TestRound59CodexMainDeleteActiveConfigHydratesReplacement covers P1: after the
// applied config is deleted, the replacement the store reconciles has to carry
// its channels immediately instead of staying a summary-only shell.
func TestRound59CodexMainDeleteActiveConfigHydratesReplacement(t *testing.T) {
	st := openMemoryStore(t)
	round59MainSaveConfig(t, st, "cfg-a", "A", "A1", "A2")
	round59MainSaveConfig(t, st, "cfg-b", "B", "B1", "B2")
	if err := st.SelectConfig("cfg-a"); err != nil {
		t.Fatalf("select cfg-a: %v", err)
	}

	a := newAppWithStore(st)
	t.Cleanup(func() { a.shutdown() })
	if a.activeConfigID != "cfg-a" {
		t.Fatalf("cold start active config = %q, want cfg-a", a.activeConfigID)
	}
	replacement := a.findConfigByID("cfg-b")
	if replacement == nil {
		t.Fatal("cfg-b missing after cold start")
	}
	if len(replacement.Channels) != 0 || replacement.ChannelCount != 2 {
		t.Fatalf("cold start should list cfg-b as a summary: channels=%d count=%d",
			len(replacement.Channels), replacement.ChannelCount)
	}

	if err := a.deleteConfig("cfg-a"); err != nil {
		t.Fatalf("delete active config: %v", err)
	}
	if a.activeConfigID != "cfg-b" {
		t.Fatalf("active config after delete = %q, want cfg-b", a.activeConfigID)
	}
	active := a.activeConfig()
	if active == nil {
		t.Fatal("no active config after deleting the applied one")
	}
	if len(active.Channels) == 0 {
		t.Fatal("replacement active config still has no channels after delete")
	}
	if len(active.Channels) != 2 {
		t.Fatalf("replacement active config hydrated %d channels, want 2", len(active.Channels))
	}
}

// TestRound59CodexMainArchiveActiveConfigHydratesReplacement covers P1 for the
// archive path: archiving the applied config also selects a lazy replacement.
func TestRound59CodexMainArchiveActiveConfigHydratesReplacement(t *testing.T) {
	st := openMemoryStore(t)
	round59MainSaveConfig(t, st, "cfg-a", "A", "A1", "A2")
	round59MainSaveConfig(t, st, "cfg-b", "B", "B1", "B2")
	if err := st.SelectConfig("cfg-a"); err != nil {
		t.Fatalf("select cfg-a: %v", err)
	}

	a := newAppWithStore(st)
	t.Cleanup(func() { a.shutdown() })
	if a.activeConfigID != "cfg-a" {
		t.Fatalf("cold start active config = %q, want cfg-a", a.activeConfigID)
	}
	replacement := a.findConfigByID("cfg-b")
	if replacement == nil {
		t.Fatal("cfg-b missing after cold start")
	}
	if len(replacement.Channels) != 0 || replacement.ChannelCount != 2 {
		t.Fatalf("cold start should list cfg-b as a summary: channels=%d count=%d",
			len(replacement.Channels), replacement.ChannelCount)
	}

	toArchive := a.findConfigByID("cfg-a")
	if toArchive == nil {
		t.Fatal("cfg-a missing after cold start")
	}
	if err := a.toggleArchiveConfig(toArchive); err != nil {
		t.Fatalf("archive active config: %v", err)
	}
	if a.activeConfigID != "cfg-b" {
		t.Fatalf("active config after archive = %q, want cfg-b", a.activeConfigID)
	}
	active := a.activeConfig()
	if active == nil {
		t.Fatal("no active config after archiving the applied one")
	}
	if len(active.Channels) == 0 {
		t.Fatal("replacement active config still has no channels after archive")
	}
	if len(active.Channels) != 2 {
		t.Fatalf("replacement active config hydrated %d channels, want 2", len(active.Channels))
	}
}

// TestRound59CodexMainForegroundChecksCredentialedGuideCache covers P2: the
// cache key is the exact guide URL, so a credentialed URL whose listing is
// redacted must still be recognized as fresh, and only an aged entry is stale.
func TestRound59CodexMainForegroundChecksCredentialedGuideCache(t *testing.T) {
	srv := round59MainGuideServer(t)
	a := round59MainEPGApp(t)

	parsed, err := url.Parse(srv.URL + "/guide.xml")
	if err != nil {
		t.Fatalf("parse guide URL: %v", err)
	}
	parsed.User = url.UserPassword("alice", "s3cret")
	rawGuide := parsed.String()
	if redacted := epg.RedactURL(rawGuide); redacted == rawGuide {
		t.Fatalf("test needs a URL RedactURL rewrites, got %q", rawGuide)
	}

	ch := round59MainAddConfig(a, "cfg-epg", rawGuide, "CCTV-1")
	a.activeConfigID = "cfg-epg"
	a.player.configID = "cfg-epg"
	a.player.channel = ch

	round59MainSeedGuide(t, a, ch)

	now := time.Now()
	if a.activeEPGStale(now) {
		t.Fatal("a freshly cached credentialed guide was reported stale (redacted URL compared against the raw URL)")
	}
	if !a.activeEPGStale(now.Add(45 * time.Minute)) {
		t.Fatal("a guide older than the refresh interval was not reported stale")
	}
}

// TestRound59CodexMainForegroundChecksPlayingChannelGuide covers P2: while a
// channel from another config is playing, the guide checked is that channel's
// guide, not the sidebar config's guide.
func TestRound59CodexMainForegroundChecksPlayingChannelGuide(t *testing.T) {
	srvA := round59MainGuideServer(t)
	srvB := round59MainGuideServer(t)

	t.Run("playing guide fresh while sidebar guide is not", func(t *testing.T) {
		a := round59MainEPGApp(t)
		round59MainAddConfig(a, "cfg-a", srvA.URL+"/a.xml", "CCTV-1")
		chB := round59MainAddConfig(a, "cfg-b", srvB.URL+"/b.xml", "CCTV-1")
		// The sidebar still applies cfg-a, but playback switched to cfg-b's channel.
		a.activeConfigID = "cfg-a"
		a.player.configID = "cfg-b"
		a.player.channel = chB

		round59MainSeedGuide(t, a, chB)

		if a.activeEPGStale(time.Now()) {
			t.Fatal("fresh playing-channel guide reported stale: the sidebar config's guide was checked instead")
		}
	})

	t.Run("sidebar guide fresh while playing guide is not", func(t *testing.T) {
		a := round59MainEPGApp(t)
		round59MainAddConfig(a, "cfg-a", srvA.URL+"/a.xml", "CCTV-1")
		chB := round59MainAddConfig(a, "cfg-b", srvB.URL+"/b.xml", "CCTV-1")
		a.activeConfigID = "cfg-a"

		// Cache only the sidebar config's guide through the idle fallback path.
		round59MainSeedGuide(t, a, model.Channel{model.KeyName: "CCTV-1"})

		// Now play cfg-b's channel; its guide was never fetched.
		a.player.configID = "cfg-b"
		a.player.channel = chB

		if !a.activeEPGStale(time.Now()) {
			t.Fatal("uncached playing-channel guide treated as fresh: the sidebar config's cached guide was checked instead")
		}
	})
}

// TestRound59CodexMainForegroundLeavesInFlightGuideLookup covers P2: a lookup
// already running is left alone, because restarting it cancels the request
// whose result is about to be published.
func TestRound59CodexMainForegroundLeavesInFlightGuideLookup(t *testing.T) {
	srv := round59MainGuideServer(t)
	a := round59MainEPGApp(t)
	ch := round59MainAddConfig(a, "cfg-epg", srv.URL+"/guide.xml", "CCTV-1")
	a.activeConfigID = "cfg-epg"
	a.player.configID = "cfg-epg"
	a.player.channel = ch
	a.dispatchFn = func(func()) {}

	a.player.epgLoading = true
	a.player.epgReqID = 41

	now := time.Now()
	if !a.activeEPGStale(now) {
		t.Fatal("uncached guide must be stale for this test")
	}
	if a.refreshActiveEPGOnForeground() {
		t.Fatal("started a second guide lookup while one was in flight")
	}
	report := a.handleAppForeground(now)
	if report.epgRefresh {
		t.Fatal("foreground pass restarted an in-flight guide lookup")
	}
	if a.player.epgReqID != 41 {
		t.Fatalf("in-flight lookup was cancelled: epgReqID = %d, want 41", a.player.epgReqID)
	}
	if !a.player.epgLoading {
		t.Fatal("in-flight flag was cleared by the foreground pass")
	}
}

// TestRound59CodexMainForegroundSkipsOptOutChannel documents the companion
// rule: a route that opts out of global headers never gets a guide lookup, so
// there is never a stale guide to report for it.
func TestRound59CodexMainForegroundSkipsOptOutChannel(t *testing.T) {
	srv := round59MainGuideServer(t)
	a := round59MainEPGApp(t)
	round59MainAddConfig(a, "cfg-epg", srv.URL+"/guide.xml", "CCTV-1")
	cfg := a.configs[len(a.configs)-1]
	cfg.Channels[0][model.KeySkipGlobalHeaders] = "1"
	ch := cfg.Channels[0]
	a.activeConfigID = "cfg-epg"
	a.player.configID = "cfg-epg"
	a.player.channel = ch

	if a.activeEPGStale(time.Now()) {
		t.Fatal("a route that opts out of global headers must not report a stale guide")
	}
	if specs := a.activeEPGSources(); specs != nil {
		t.Fatalf("opt-out route resolved %d guide sources, want none", len(specs))
	}
}
