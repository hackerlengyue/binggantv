package main

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/preview"
)

func BenchmarkHomeChannelsProjection_FilterReachableHD_20k(b *testing.B) {
	const (
		totalChannels  = 20_000
		cachedChannels = 5_000
	)
	a := newApp()
	b.Cleanup(a.shutdown)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.appCtx = ctx
	a.previewMgr = preview.NewManager("", "", 1, 2*time.Second)
	a.enableAutoProbes = true
	a.previewPaused = false
	a.settings.useCustomProxy = true
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = "127.0.0.1:18080"

	channels := make([]model.Channel, totalChannels)
	for i := range channels {
		id := fmt.Sprintf("ch-%05d", i)
		channels[i] = model.Channel{
			model.KeyEntryID:       id,
			model.KeyName:          fmt.Sprintf("Channel %05d", i),
			model.KeyGroupTitle:    fmt.Sprintf("Group %02d", i%20),
			model.KeyURL:           fmt.Sprintf("http://edge-%03d.example.test/live/%s.m3u8", i%200, id),
			model.KeyHTTPUserAgent: "BenchUA/1.0",
		}
	}
	cfg := &model.Config{
		ID:       "bench-filter-hd-20k",
		Title:    "Bench 20k",
		Type:     model.ConfigTypeRemote,
		Channels: channels,
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID

	now := time.Now()
	var bumpKey string
	cached := 0
	for i := 0; i < totalChannels && cached < cachedChannels; i += totalChannels / cachedChannels {
		key := a.channelProbeCacheKey(cfg, channels[i])
		bumpKey = key
		a.previewMgr.SetLatency(key, preview.LatencyEntry{
			Reachable: true,
			DelayMs:   10 + (i*17)%450,
			ProbedAt:  now,
		})
		a.previewMgr.SetResolution(key, 1920, 1080)
		cached++
	}

	extra := a.pagesExtra()
	extra.homeFilterMask = homeFilterReachable | homeFilterHD
	extra.homeSortMode = homeSortLatency

	// Warm probe key memoization so benchmark measures steady-state projection rebuilds.
	warm := a.homeChannelsProjection(cfg)
	wantItems := len(warm.items)
	if wantItems == 0 {
		b.Fatal("warm projection items = 0, want > 0")
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		a.previewMgr.SetLatency(bumpKey, preview.LatencyEntry{
			Reachable: true,
			DelayMs:   10 + (i % 200),
			ProbedAt:  now,
		})
		proj := a.homeChannelsProjection(cfg)
		if len(proj.items) != wantItems {
			b.Fatalf("projection items = %d, want %d", len(proj.items), wantItems)
		}
	}
}

func BenchmarkHomeChannelsProjection_IPv6_20k(b *testing.B) {
	const (
		totalChannels = 20_000
		ipv6Literals  = 2_000
		ipv4Literals  = 6_000
		distinctHosts = 2_000
	)
	a := newApp()
	b.Cleanup(a.shutdown)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.appCtx = ctx
	a.dispatchFn = func(func()) {}
	a.previewMgr = preview.NewManager("", "", 1, 2*time.Second)
	a.enableAutoProbes = true
	a.previewPaused = false

	extra := a.pagesExtra()
	extra.ipv6Checker = netx.NewIPv6Detector()
	extra.homeFilterMask = homeFilterIPv6

	channels := make([]model.Channel, totalChannels)
	for i := range channels {
		id := fmt.Sprintf("v6-%05d", i)
		var rawURL string
		switch {
		case i < ipv6Literals:
			rawURL = fmt.Sprintf("http://[2001:db8::%x]/live/%s.m3u8", i+1, id)
		case i < ipv6Literals+ipv4Literals:
			rawURL = fmt.Sprintf("http://198.51.100.%d/live/%s.m3u8", (i%254)+1, id)
		default:
			rawURL = fmt.Sprintf("http://v6host-%04d.example.test/live/%s.m3u8", i%distinctHosts, id)
		}
		channels[i] = model.Channel{
			model.KeyEntryID:    id,
			model.KeyName:       fmt.Sprintf("IPv6 Channel %05d", i),
			model.KeyGroupTitle: fmt.Sprintf("Group %02d", i%20),
			model.KeyURL:        rawURL,
		}
	}
	cfg := &model.Config{
		ID:       "bench-ipv6-20k",
		Title:    "Bench IPv6 20k",
		Type:     model.ConfigTypeRemote,
		Channels: channels,
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID

	warm := a.homeChannelsProjection(cfg)
	if len(warm.items) != ipv6Literals {
		b.Fatalf("warm IPv6 projection items = %d, want %d", len(warm.items), ipv6Literals)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		extra.ipv6Mu.Lock()
		extra.ipv6ProbedRev++
		extra.ipv6Mu.Unlock()
		proj := a.homeChannelsProjection(cfg)
		if len(proj.items) != ipv6Literals {
			b.Fatalf("IPv6 projection items = %d, want %d", len(proj.items), ipv6Literals)
		}
	}
}

type countingIPv6Checker struct {
	mu      sync.Mutex
	started []string
	release chan struct{}
}

func (c *countingIPv6Checker) HasIPv6(_ context.Context, rawURL string) bool {
	c.mu.Lock()
	c.started = append(c.started, rawURL)
	c.mu.Unlock()
	if c.release != nil {
		<-c.release
	}
	return false
}

func (c *countingIPv6Checker) CachedHasIPv6Until(_ string) (bool, bool, time.Time) {
	return false, false, time.Time{}
}

func TestHomeChannelsProjectionIPv6ProbeBudgetCap(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)
	a.dispatchFn = func(func()) {}
	a.enableAutoProbes = true
	a.previewPaused = false

	release := make(chan struct{})
	det := &countingIPv6Checker{release: release}
	t.Cleanup(func() { close(release) })

	extra := a.pagesExtra()
	extra.ipv6Checker = det
	extra.homeFilterMask = homeFilterIPv6

	channels := make([]model.Channel, 0, 52)
	channels = append(channels, model.Channel{
		model.KeyEntryID: "v6-lit",
		model.KeyName:    "IPv6 Literal",
		model.KeyURL:     "http://[2001:db8::1]/live.m3u8",
	})
	channels = append(channels, model.Channel{
		model.KeyEntryID: "v4-lit",
		model.KeyName:    "IPv4 Literal",
		model.KeyURL:     "http://198.51.100.2/live.m3u8",
	})
	for i := range 50 {
		channels = append(channels, model.Channel{
			model.KeyEntryID: fmt.Sprintf("host-%02d", i),
			model.KeyName:    fmt.Sprintf("Host %02d", i),
			model.KeyURL:     fmt.Sprintf("http://uncached-%02d.example.test/live.m3u8", i),
		})
	}
	cfg := &model.Config{ID: "cfg-v6-cap", Title: "IPv6 Cap", Type: model.ConfigTypeRemote, Channels: channels}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID

	proj := a.homeChannelsProjection(cfg)
	if len(proj.items) != 1 || proj.items[0].EntryID() != "v6-lit" {
		t.Fatalf("matched items = %d, want only v6-lit", len(proj.items))
	}
	if extra.homeProjUntil.IsZero() {
		t.Fatal("expected retry deadline to be scheduled when uncached IPv6 hosts exceed probe budget")
	}

	extra.ipv6Mu.Lock()
	inFlight := len(extra.ipv6InFlight)
	extra.ipv6Mu.Unlock()
	if inFlight > 8 {
		t.Fatalf("in-flight IPv6 probes = %d, want <= 8", inFlight)
	}
	if inFlight == 0 {
		t.Fatal("expected at least 1 IPv6 probe to be started")
	}

	// Verify real *netx.IPv6Detector batch path also caps in-flight probes at <= 8.
	a2 := newApp()
	t.Cleanup(a2.shutdown)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a2.appCtx = ctx
	a2.dispatchFn = func(func()) {}
	a2.enableAutoProbes = true
	a2.previewPaused = false
	extra2 := a2.pagesExtra()
	extra2.ipv6Checker = netx.NewIPv6Detector()
	extra2.homeFilterMask = homeFilterIPv6
	a2.setConfigs([]*model.Config{cfg})
	a2.activeConfigID = cfg.ID

	proj2 := a2.homeChannelsProjection(cfg)
	if len(proj2.items) != 1 || proj2.items[0].EntryID() != "v6-lit" {
		t.Fatalf("batch matched items = %d, want only v6-lit", len(proj2.items))
	}
	if extra2.homeProjUntil.IsZero() {
		t.Fatal("batch path: expected retry deadline to be scheduled when uncached hosts exceed budget")
	}
	if !extra2.homeIPv6SliceOK || len(extra2.homeIPv6Slice) != len(cfg.Channels) {
		t.Fatalf("expected flat IPv6 host cache to populate (ok=%v len=%d)", extra2.homeIPv6SliceOK, len(extra2.homeIPv6Slice))
	}
}

func TestHomeChannelsProjectionLatencySortOrder(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)
	a.previewMgr = preview.NewManager("", "", 1, 2*time.Second)

	channels := []model.Channel{
		{model.KeyEntryID: "c-unreach", model.KeyName: "Unreach", model.KeyURL: "http://example.test/u"},
		{model.KeyEntryID: "c-unknown-1", model.KeyName: "Unknown 1", model.KeyURL: "http://example.test/n1"},
		{model.KeyEntryID: "c-slow", model.KeyName: "Slow", model.KeyURL: "http://example.test/s"},
		{model.KeyEntryID: "c-fast", model.KeyName: "Fast", model.KeyURL: "http://example.test/f"},
		{model.KeyEntryID: "c-unknown-2", model.KeyName: "Unknown 2", model.KeyURL: "http://example.test/n2"},
	}
	cfg := &model.Config{ID: "cfg-lat-sort", Title: "Latency Sort", Type: model.ConfigTypeRemote, Channels: channels}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID

	now := time.Now()
	a.previewMgr.SetLatency(a.channelProbeCacheKey(cfg, channels[0]), preview.LatencyEntry{Reachable: false, ProbedAt: now})
	a.previewMgr.SetLatency(a.channelProbeCacheKey(cfg, channels[2]), preview.LatencyEntry{Reachable: true, DelayMs: 240, ProbedAt: now})
	a.previewMgr.SetLatency(a.channelProbeCacheKey(cfg, channels[3]), preview.LatencyEntry{Reachable: true, DelayMs: 42, ProbedAt: now})

	extra := a.pagesExtra()
	extra.homeSortMode = homeSortLatency
	proj := a.homeChannelsProjection(cfg)

	want := []string{"c-fast", "c-slow", "c-unknown-1", "c-unknown-2", "c-unreach"}
	if len(proj.items) != len(want) {
		t.Fatalf("len(items) = %d, want %d", len(proj.items), len(want))
	}
	for i, id := range want {
		if got := proj.items[i].EntryID(); got != id {
			t.Fatalf("items[%d] = %q, want %q", i, got, id)
		}
	}
}

func TestHomeChannelsProjectionHoistedProxyResolution(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)
	a.previewMgr = preview.NewManager("", "", 1, 2*time.Second)
	a.enableAutoProbes = true
	a.previewPaused = false

	// Config binds a missing proxy ID -> fails closed for inherited channels,
	// while a channel with its own valid HTTP proxy override still probes.
	chInherited := model.Channel{
		model.KeyEntryID: "ch-inherited",
		model.KeyName:    "Inherited",
		model.KeyURL:     "http://127.0.0.1:1/inherited.m3u8",
	}
	chOverride := model.Channel{
		model.KeyEntryID:   "ch-override",
		model.KeyName:      "Override",
		model.KeyURL:       "http://127.0.0.1:1/override.m3u8",
		model.KeyHTTPProxy: "127.0.0.1:18080",
	}
	cfg := &model.Config{
		ID:       "cfg-bad-proxy",
		Title:    "Bad Proxy",
		Type:     model.ConfigTypeRemote,
		ProxyID:  "deleted-proxy-id",
		Channels: []model.Channel{chInherited, chOverride},
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID

	extra := a.pagesExtra()
	extra.homeFilterMask = homeFilterReachable
	_ = a.homeChannelsProjection(cfg)

	if extra.homeProjUntil.IsZero() {
		t.Fatal("expected override channel to pass proxy check and arm retry deadline")
	}

	// When no channel overrides the missing config proxy, no probe is admitted and no retry deadline is armed.
	cfgOnlyBad := &model.Config{
		ID:       "cfg-all-bad-proxy",
		Title:    "All Bad Proxy",
		Type:     model.ConfigTypeRemote,
		ProxyID:  "deleted-proxy-id",
		Channels: []model.Channel{chInherited},
	}
	cfgOnlyBad.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfgOnlyBad})
	a.activeConfigID = cfgOnlyBad.ID
	_ = a.homeChannelsProjection(cfgOnlyBad)
	if !extra.homeProjUntil.IsZero() {
		t.Fatal("expected all channels to fail closed on missing config proxy without arming retry deadline")
	}
}

func TestPagesOpenListedChannelBatchFavoriteLocalConfigIDs(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)

	localCfg := &model.Config{
		ID:    "local-cfg-1",
		Title: "Local",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyEntryID: "loc-1", model.KeyName: "Local Ch", model.KeyURL: "file:///tmp/local-channel-1.ts"},
		},
	}
	localCfg.NormalizeDefaults()
	remoteCfg := &model.Config{
		ID:    "remote-cfg-1",
		Title: "Remote",
		Type:  model.ConfigTypeRemote,
		Channels: []model.Channel{
			{model.KeyEntryID: "rem-1", model.KeyName: "Remote Ch", model.KeyURL: "file:///tmp/remote-channel-1.ts"},
		},
	}
	remoteCfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{localCfg, remoteCfg})

	favLocal := localCfg.Channels[0].Clone()
	favLocal[model.KeySourceConfigID] = localCfg.ID
	favRemote := remoteCfg.Channels[0].Clone()
	favRemote[model.KeySourceConfigID] = remoteCfg.ID
	items := []model.Channel{favLocal, favRemote}

	a.openListedChannel("", true, favLocal, items, 0)
	if len(a.player.playlistConfigIDs) != 2 {
		t.Fatalf("playlistConfigIDs len = %d, want 2", len(a.player.playlistConfigIDs))
	}
	if a.player.playlistConfigIDs[0] != localCfg.ID || a.player.playlistConfigIDs[1] != "" {
		t.Fatalf("playlistConfigIDs = %v, want [%q, %q]", a.player.playlistConfigIDs, localCfg.ID, "")
	}
}
