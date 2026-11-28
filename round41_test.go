package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/preview"
	"kankan/internal/source"
)

func TestRound41FusionFormToM3UToPlayer(t *testing.T) {
	const video = "http://127.0.0.1/demo-a.m3u8"
	const audio = "http://127.0.0.1/demo-b.m3u8"
	cfg := &model.Config{ID: "demo-a", Title: "demo-a", Type: model.ConfigTypeLocal}
	work := make(chan func(), 1)
	out := filepath.Join(t.TempDir(), "demo-a.m3u")
	a := &app{
		configs: []*model.Config{cfg}, disableVideoOpen: true,
		dispatchFn:        func(fn func()) { work <- fn },
		testSaveM3UDialog: func(mygo.SaveDialogOptions) (string, error) { return out, nil },
	}
	a.openAddChannelModalTab(cfg.ID, 2)
	a.chFormName, a.chFormGroup = "demo-a", "demo-b"
	a.chFusionVideoURL, a.chFusionAudioURL = video, audio
	a.chFusionVideoDelay, a.chFusionAudioDelay = 200, 1700
	a.submitFusionChannel()
	if a.channelModalOpen || a.channelFormError != "" || len(cfg.Channels) != 1 {
		t.Fatalf("fusion form failed: %q, channels=%v", a.channelFormError, cfg.Channels)
	}

	primary := cfg.Channels[0]
	videoAlt, audioAlt := primary.Clone(), primary.Clone()
	videoAlt[model.KeyVideoDelay] = "-100"
	audioAlt[model.KeyAudioDelay] = "0"
	primary.SetSubChannels([]model.Channel{videoAlt, audioAlt, videoAlt.Clone(), primary.Clone()})

	a.exportConfigM3UAsync(cfg)
	round23Await(t, work)()
	imported, err := source.ImportLocalFile(out, "demo-b")
	if err != nil || len(imported.Channels) != 1 {
		t.Fatalf("reimported configuration = %+v, %v", imported, err)
	}
	checkRoutes := func(ch model.Channel, want [][2]string) {
		t.Helper()
		routes := append([]model.Channel{ch}, ch.SubChannels()...)
		if len(routes) != len(want) {
			t.Fatalf("found %d routes, want %d", len(routes), len(want))
		}
		for i, route := range routes {
			if route[model.KeyIsFusion] != "1" || route.URL() != video ||
				route[model.KeyFusionVideo] != video || route[model.KeyFusionAudio] != audio ||
				route[model.KeyVideoDelay] != want[i][0] || route[model.KeyAudioDelay] != want[i][1] {
				t.Errorf("route %d = %v, want fusion delays %q", i, route, want[i])
			}
		}
	}
	want := [][2]string{{"200", "1700"}, {"-100", "1700"}, {"200", "0"}}
	reimported := imported.Channels[0]
	checkRoutes(reimported, append(slices.Clone(want), want[1], want[0]))
	merged, err := source.BuildMergeResult([]*model.Config{imported})
	if err != nil || len(merged.Channels) != 1 {
		t.Fatalf("merged configuration = %+v, %v", merged, err)
	}
	checkRoutes(merged.Channels[0], want)

	a.openChannelInPlayerWithAutoplay(imported.ID, reimported, imported.Channels, nil, 0, false)
	if !a.player.sessionActive || a.player.audioOffsetM != 1500 {
		t.Fatalf("player session is active=%t with A/V offset %d ms, want active at 1500 ms", a.player.sessionActive, a.player.audioOffsetM)
	}
}

func TestRound41LatencyBadgeShowsStreamsThatRejectRange(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1.0,\ndemo-b.ts\n#EXT-X-ENDLIST\n")
	}))
	defer origin.Close()
	work := make(chan func(), 1)
	a := &app{
		previewMgr: preview.NewManager(t.TempDir(), "", 1, time.Second),
		dispatchFn: func(fn func()) { work <- fn },
	}
	a.settings.showDelay = true
	for _, path := range []string{"/demo-a.m3u8", "/demo-a", "/demo-a.php"} {
		t.Run(path, func(t *testing.T) {
			ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: origin.URL + path}
			key := a.channelProbeCacheKey(nil, ch)
			a.requestChannelPreviewAndLatency(nil, ch, false)
			round23Await(t, work)()
			entry, ok := a.previewMgr.GetLatency(key)
			if !ok || !entry.Reachable || entry.DelayMs < 1 {
				t.Fatalf("latency badge could not use entry %+v", entry)
			}
			view := ui.NewTester(func(c *ui.Context) { a.renderLatencyBadge(c, nil, ch, false) }, 120, 40)
			view.Frame()
			if want := fmt.Sprintf("%d ms", entry.DelayMs); !slices.Contains(view.Texts(), want) {
				t.Fatalf("latency badge missing %q from %v", want, view.Texts())
			}
		})
	}
}
