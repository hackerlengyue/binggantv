package source

import (
	"strings"
	"testing"

	"kankan/internal/model"
)

func TestRound35LegacyXtreamSnapshotOwnership(t *testing.T) {
	legacy := model.Channel{model.KeyName: "demo-a", model.KeyStreamID: "101",
		model.KeyURL: "http://127.0.0.1:8081/live/demo-a/demo-b/101.ts"}

	for _, typ := range []model.ConfigType{
		model.ConfigTypeMerge, model.ConfigTypeRemote, model.ConfigTypeLocal, model.ConfigTypeBlank, model.ConfigTypeStalker,
	} {
		t.Run(string(typ), func(t *testing.T) {
			cfg := &model.Config{Type: typ, Headers: map[string]string{"X-Demo": "sample-header"}, ProxyID: "demo-b"}
			if !IsDetachedSourceSnapshot(cfg, legacy) {
				t.Fatal("legacy Xtream route stayed attached to a non-Xtream config")
			}
			snapshot := SnapshotChannelWithSource(legacy, cfg)
			if snapshot.URL() != legacy.URL() || snapshot[model.KeyStreamID] != "101" ||
				snapshot[model.KeyHTTPHeader] != "" || snapshot[model.KeySourceProxyID] != "" {
				t.Fatalf("unexpected detached snapshot: %v", snapshot)
			}
		})
	}

	cfg := &model.Config{Type: model.ConfigTypeXtream, RemoteURL: "http://localhost:8080",
		Username: " demo-a ", Password: " demo-b ", Headers: map[string]string{"X-Demo": "sample-header"}, ProxyID: "demo-b"}
	if IsDetachedSourceSnapshot(cfg, legacy) {
		t.Fatal("matching account detached when the media host and port differed")
	}
	snapshot := SnapshotChannelWithSource(legacy, cfg)
	if snapshot[model.KeyXtreamServer] != cfg.RemoteURL ||
		snapshot[model.KeyHTTPHeader] != "X-Demo: sample-header" || snapshot[model.KeySourceProxyID] != cfg.ProxyID {
		t.Fatalf("matching Xtream account lost its request context: %v", snapshot)
	}
	for _, path := range []string{"/live/demo-b/demo-b/101.ts", "/live/demo-a/demo-a/101.ts"} {
		ch := legacy.Clone()
		ch[model.KeyURL] = "http://localhost:8080" + path
		if !IsDetachedSourceSnapshot(cfg, ch) {
			t.Errorf("same-origin stream with mismatched credentials stayed attached: %s", path)
		}
	}
	stalker := model.Channel{model.KeyStreamID: "101", model.KeyStalkerCmd: "demo-a"}
	stalkerCfg := &model.Config{Type: model.ConfigTypeStalker, Headers: cfg.Headers}
	if IsDetachedSourceSnapshot(stalkerCfg, stalker) ||
		!strings.Contains(SnapshotChannelWithSource(stalker, stalkerCfg)[model.KeyHTTPHeader], "sample-header") {
		t.Fatal("Stalker stream ID was interpreted as a legacy Xtream identifier")
	}
}
