package source

import (
	"slices"
	"testing"

	"kankan/internal/model"
)

func TestRound50MergeBuildAndRefreshCollectExplicitGuides(t *testing.T) {
	const origin = "http://127.0.0.1"
	const explicitA, explicitB, embedded = origin + "/demo-a.xml", origin + "/demo-b.xml", origin + "/demo.xml"
	a := &model.Config{
		ID: "demo-a", Type: model.ConfigTypeRemote, RemoteURL: origin + "/demo-a.m3u",
		EPGURL: " /demo-a.xml ", URLTvgs: []string{embedded, explicitA},
		Channels: []model.Channel{{model.KeyName: "demo-a", model.KeyURL: origin + "/demo-a.mp4", model.KeyTvgID: "demo-a"}},
	}
	b := &model.Config{
		ID: "demo-b", Type: model.ConfigTypeRemote, EPGURL: explicitB, URLTvgs: []string{embedded},
		Channels: []model.Channel{{model.KeyName: "demo-a", model.KeyURL: origin + "/demo-b.mp4", model.KeyTvgID: "demo-b"}},
	}
	c := &model.Config{ID: "demo-c", Archive: true, EPGURL: origin + "/demo-c.xml"}
	members := []*model.Config{a, b, c}
	res, err := BuildMergeResult(members)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{explicitA, embedded, explicitB}; !slices.Equal(res.URLTvgs, want) {
		t.Fatalf("guide order = %q, want %q", res.URLTvgs, want)
	}
	primary := res.Channels[0]
	alternates := primary.SubChannels()
	if primary[model.KeyMergeSourceID] != a.ID || primary.TvgID() != "demo-a" ||
		len(alternates) != 1 || alternates[0][model.KeyMergeSourceID] != b.ID || alternates[0].TvgID() != "demo-b" ||
		a.Channels[0][model.KeyMergeSourceID] != "" {
		t.Fatalf("merged primary=%+v, alternates=%+v, original=%+v", primary, alternates, a.Channels[0])
	}

	cfg, err := NewMergeConfig("demo-c", []string{b.ID, a.ID, c.ID}, members)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{explicitB, embedded, explicitA}; !slices.Equal(cfg.URLTvgs, want) {
		t.Fatalf("merged guides = %q, want %q", cfg.URLTvgs, want)
	}
	cfg.EPGURL = origin + "/demo-c.xml"
	a.EPGURL, a.URLTvgs = "", nil
	if err := RefreshConfig(t.Context(), nil, cfg, members); err != nil {
		t.Fatal(err)
	}
	if want := []string{explicitB, embedded}; !slices.Equal(cfg.URLTvgs, want) || cfg.EPGURL != origin+"/demo-c.xml" {
		t.Fatalf("refreshed inherited guides=%q, explicit guide=%q", cfg.URLTvgs, cfg.EPGURL)
	}
}
