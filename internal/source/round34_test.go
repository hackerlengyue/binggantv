package source

import (
	"testing"

	"kankan/internal/model"
)

func TestRound34ProviderIdentityDetachesFromOtherConfigTypes(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		owner      model.ConfigType
	}{
		{model.KeyStalkerCmd, "demo-a", model.ConfigTypeStalker},
		{model.KeyStalkerPortal, "http://127.0.0.1/demo-a", model.ConfigTypeStalker},
		{model.KeyStalkerMAC, "demo-b", model.ConfigTypeStalker},
		{model.KeyXtreamServer, "http://127.0.0.1/demo-a", model.ConfigTypeXtream},
		{model.KeyXtreamUser, "demo-a", model.ConfigTypeXtream},
		{model.KeyXtreamPass, "demo-b", model.ConfigTypeXtream},
	} {
		t.Run(tc.key, func(t *testing.T) {
			ch := model.Channel{tc.key: tc.value}
			for _, typ := range []model.ConfigType{model.ConfigTypeMerge, model.ConfigTypeRemote, model.ConfigTypeXtream, model.ConfigTypeStalker} {
				cfg := &model.Config{Type: typ, RemoteURL: "http://127.0.0.1/demo-a", Username: "demo-a", Password: "demo-b"}
				if want := typ != tc.owner; IsDetachedSourceSnapshot(cfg, ch) != want {
					t.Errorf("config type %s, detached want %t", typ, want)
				}
			}
		})
	}
}

func TestRound34MergeSnapshotKeepsEachRoutesRequestContext(t *testing.T) {
	for _, direct := range []bool{false, true} {
		cfg := &model.Config{Type: model.ConfigTypeMerge, Headers: map[string]string{"X-Demo": "sample-header"}}
		if direct {
			cfg.SetDirectProxy(true)
		} else {
			cfg.ProxyID = "demo-a"
		}
		ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a"}
		ch.SetSubChannels([]model.Channel{
			{model.KeyStalkerCmd: "demo-a"},
			{model.KeyURL: "http://127.0.0.1/demo-b", model.KeyXtreamUser: "demo-b", model.KeyHTTPHeader: "X-Route: sample-header"},
		})
		snapshot := SnapshotChannelWithSource(ch, cfg)
		if proxyIsDirect := snapshot[model.KeySourceDirectProxy] == "1"; proxyIsDirect != direct ||
			snapshot[model.KeySourceProxyID] != cfg.ProxyID || snapshot[model.KeyHTTPHeader] != "X-Demo: sample-header" {
			t.Fatalf("direct=%t, primary snapshot=%v", direct, snapshot)
		}
		routes := snapshot.SubChannels()
		if len(routes) != 2 {
			t.Fatalf("direct=%t, got %d alternates", direct, len(routes))
		}
		for i, route := range routes {
			if route[model.KeySourceProxyID] != "" || route[model.KeySourceDirectProxy] != "" ||
				route[model.KeyHTTPHeader] != ch.SubChannels()[i][model.KeyHTTPHeader] {
				t.Errorf("direct=%t, alternate snapshot inherited Merge request settings: %v", direct, route)
			}
		}
	}
}
