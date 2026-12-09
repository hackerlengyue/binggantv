package main

import (
	"net/netip"
	"slices"
	"testing"

	"binggantv/internal/model"
)

func TestLogoIPParsingAndUnwrapEdgeCases(t *testing.T) {
	parseCases := []struct {
		host   string
		wantOK bool
		wantIP string
	}{
		{" 127.0.0.1 ", true, "127.0.0.1"},
		{"127.0.0.1.", true, "127.0.0.1"},
		{"[::1]", true, "::1"},
		{" [::1]. ", true, "::1"},
		{"::ffff:127.0.0.1", true, "127.0.0.1"},
		{"0177.0.0.1", true, "127.0.0.1"},
		{"0x7f000001", true, "127.0.0.1"},
		{"2130706433", true, "127.0.0.1"},
		{"127.1", true, "127.0.0.1"},
		{"example.com", false, ""},
		{"", false, ""},
		{"[bad-ip]", false, ""},
	}
	for _, tc := range parseCases {
		got := parseLogoIP(tc.host)
		if got.IsValid() != tc.wantOK {
			t.Fatalf("parseLogoIP(%q) valid=%v, want %v (got=%v)", tc.host, got.IsValid(), tc.wantOK, got)
		}
		if got.IsValid() && got.String() != tc.wantIP {
			t.Fatalf("parseLogoIP(%q) = %q, want %q", tc.host, got.String(), tc.wantIP)
		}
	}

	unwrapCases := []struct {
		addr string
		want []string
	}{
		{"64:ff9b::7f00:1", []string{"127.0.0.1"}},             // NAT64 well-known
		{"2002:7f00:0001::1", []string{"127.0.0.1"}},          // 6to4
		{"::ffff:0:10.0.0.5", []string{"10.0.0.5"}},           // SIIT IPv4-translated
		{"::10.0.0.5", []string{"10.0.0.5"}},                  // IPv4-compatible
		{"fe80::5efe:192.168.1.10", []string{"192.168.1.10"}}, // ISATAP
		{"2001:db8::1", nil},                                  // ordinary IPv6
	}
	for _, tc := range unwrapCases {
		addr := netip.MustParseAddr(tc.addr)
		unwrapped := unwrapLogoEmbeddedIPv4s(addr)
		var got []string
		for _, ip := range unwrapped {
			if ip.IsValid() {
				got = append(got, ip.String())
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("unwrapLogoEmbeddedIPv4s(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

func TestReorderListedChannelsAndFavoritesAndConfigs(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)

	// Reorder channels while preserving hidden (banned) categories in their original indices.
	cfg := &model.Config{
		ID:              "local-reorder",
		Title:           "Local Reorder",
		Type:            model.ConfigTypeLocal,
		BanCategoryList: []string{"Hidden"},
		Channels: []model.Channel{
			{model.KeyEntryID: "a", model.KeyName: "A", model.KeyGroupTitle: "Live", model.KeyURL: "http://example.test/a"},
			{model.KeyEntryID: "h", model.KeyName: "H", model.KeyGroupTitle: "Hidden", model.KeyURL: "http://example.test/h"},
			{model.KeyEntryID: "b", model.KeyName: "B", model.KeyGroupTitle: "Live", model.KeyURL: "http://example.test/b"},
			{model.KeyEntryID: "c", model.KeyName: "C", model.KeyGroupTitle: "Live", model.KeyURL: "http://example.test/c"},
		},
	}
	cfg.NormalizeDefaults()
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID

	listed := []model.Channel{cfg.Channels[0], cfg.Channels[2], cfg.Channels[3]}
	a.reorderListedChannels(cfg.ID, listed, []int{2}, 0)

	gotIDs := []string{
		cfg.Channels[0].EntryID(),
		cfg.Channels[1].EntryID(),
		cfg.Channels[2].EntryID(),
		cfg.Channels[3].EntryID(),
	}
	wantIDs := []string{"c", "a", "h", "b"}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("reordered channels = %v, want %v", gotIDs, wantIDs)
	}

	// Filtered favorites list must refuse reorder without mutating order.
	f1 := model.Favorite{Key: "k1", Channel: model.Channel{model.KeyEntryID: "k1", model.KeyName: "F1", model.KeyURL: "http://example.test/1"}}
	f2 := model.Favorite{Key: "k2", Channel: model.Channel{model.KeyEntryID: "k2", model.KeyName: "F2", model.KeyURL: "http://example.test/2"}}
	f3 := model.Favorite{Key: "k3", Channel: model.Channel{model.KeyEntryID: "k3", model.KeyName: "F3", model.KeyURL: "http://example.test/3"}}
	a.favorites = []model.Favorite{f1, f2, f3}
	if a.reorderListedFavorites([]model.Channel{f1.Channel, f3.Channel}, []int{1}, 0) {
		t.Fatal("filtered favorites reorder must be rejected")
	}
	// Full favorites list reorders cleanly.
	if !a.reorderListedFavorites([]model.Channel{f1.Channel, f2.Channel, f3.Channel}, []int{2}, 0) {
		t.Fatal("full favorites reorder should succeed")
	}
	gotFavs := []string{a.favorites[0].Key, a.favorites[1].Key, a.favorites[2].Key}
	if !slices.Equal(gotFavs, []string{"k3", "k1", "k2"}) {
		t.Fatalf("reordered favorites = %v, want [k3 k1 k2]", gotFavs)
	}

	// Reorder active configs while preserving archived configs relative to the anchor.
	c1 := &model.Config{ID: "cfg-1", Title: "C1", Type: model.ConfigTypeBlank}
	cArch := &model.Config{ID: "cfg-arch", Title: "Arch", Type: model.ConfigTypeBlank, Archive: true}
	c2 := &model.Config{ID: "cfg-2", Title: "C2", Type: model.ConfigTypeBlank}
	a.setConfigs([]*model.Config{c1, cArch, c2})
	a.reorderListedConfigs([]*model.Config{c1, c2}, []int{1}, 0)
	gotCfgs := []string{a.configs[0].ID, a.configs[1].ID, a.configs[2].ID}
	if !slices.Equal(gotCfgs, []string{"cfg-2", "cfg-1", "cfg-arch"}) {
		t.Fatalf("reordered configs = %v, want [cfg-2 cfg-1 cfg-arch]", gotCfgs)
	}
}

func TestChannelManageResolveProxyURLForConfigAndChannel(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)
	a.userProxies = []model.UserProxy{
		{ID: "p-cfg", Type: "HTTP", Host: "127.0.0.1", Port: "18080"},
		{ID: "p-src", Type: "SOCKS5", Host: "127.0.0.1", Port: "1080"},
	}
	cfg := &model.Config{ID: "cfg-p", Type: model.ConfigTypeRemote, ProxyID: "p-cfg"}
	chPlain := model.Channel{model.KeyURL: "http://example.test/1"}
	chOverride := model.Channel{model.KeyURL: "http://example.test/2", model.KeySourceProxyID: "p-src"}

	if channelHasOwnProxyOverride(cfg, chPlain) {
		t.Fatal("plain channel should not report own proxy override")
	}
	if !channelHasOwnProxyOverride(cfg, chOverride) {
		t.Fatal("channel with KeySourceProxyID should report own proxy override")
	}
	gotCfg, err := a.resolveProxyURLForConfig(cfg)
	if err != nil || gotCfg != "http://127.0.0.1:18080" {
		t.Fatalf("resolveProxyURLForConfig = (%q, %v), want http://127.0.0.1:18080", gotCfg, err)
	}
	gotCh, err := a.resolveProxyURLForChannel(cfg, chOverride)
	if err != nil || gotCh != "socks5://127.0.0.1:1080" {
		t.Fatalf("resolveProxyURLForChannel(override) = (%q, %v), want socks5://127.0.0.1:1080", gotCh, err)
	}
	if _, err := a.resolveProxyURLForChannel(cfg, model.Channel{model.KeySourceProxyID: "missing"}); err == nil {
		t.Fatal("expected error for missing channel proxy ID")
	}
}

func TestChannelManageDLNAGuardProxyOwnershipAndSanitize(t *testing.T) {
	a := newApp()
	t.Cleanup(a.shutdown)

	proxy := &dlnaGuardProxy{
		localURL:  "http://127.0.0.1:45678/p/tok1",
		originURL: "http://media.example.test/stream.m3u8",
	}
	a.playerExtra().dlnaReplayGuard = proxy
	t.Cleanup(func() { a.playerExtra().dlnaReplayGuard = nil })

	if !a.ownsDLNAGuardProxyURL(proxy.localURL) {
		t.Fatal("live proxy must be reported as owned")
	}
	proxy.stopped.Store(true)
	if a.ownsDLNAGuardProxyURL(proxy.localURL) {
		t.Fatal("stopped proxy must not be reported as live")
	}
	sanitized := a.sanitizeDLNARecentlyPlayedChannel(model.Channel{
		model.KeyName: "Cast",
		model.KeyURL:  proxy.localURL,
	})
	if sanitized.URL() != proxy.originURL {
		t.Fatalf("sanitized URL = %q, want %q", sanitized.URL(), proxy.originURL)
	}
}
