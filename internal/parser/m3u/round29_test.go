package m3u

import (
	"strings"
	"testing"

	"kankan/internal/model"
)

func TestRound29ExportM3UCountsMissingPrimaryAndAlternateURLs(t *testing.T) {
	plain := model.Channel{model.KeyName: "demo-a", model.KeyURL: "http://127.0.0.1/demo-a"}
	primary := model.Channel{model.KeyName: "demo-b", model.KeyGroupTitle: "sample-header"}
	primary.SetSubChannels([]model.Channel{
		{model.KeyName: "demo-b"},
		{model.KeyURL: "http://127.0.0.1/demo-b"},
		{model.KeyURL: "http://127.0.0.1/demo-b?route=2"},
	})
	res := &model.PlaylistResult{Channels: []model.Channel{plain, primary}}
	content, exported, skipped := ExportM3UWithStats(res)
	if exported != 3 || skipped != 2 || content != ExportM3U(res) {
		t.Fatalf("exported=%d skipped=%d, M3U=%s", exported, skipped, content)
	}
	parsed, err := ParseString(content)
	if err != nil || len(parsed.Channels) != 2 {
		t.Fatalf("unexpected M3U round trip: %+v, %v", parsed, err)
	}
	promoted := parsed.Channels[1]
	if promoted.Name() != "demo-b" || promoted.Group() != "sample-header" ||
		promoted.URL() != "http://127.0.0.1/demo-b" || promoted.SubChannelCount() != 1 ||
		!strings.Contains(content, "http://127.0.0.1/demo-b?route=2") {
		t.Fatalf("route promotion lost the channel or attached it to the wrong primary: %s", content)
	}
	if content, exported, skipped := ExportM3UWithStats(nil); content != "#EXTM3U\n" || exported != 0 || skipped != 0 {
		t.Errorf("nil playlist produced %q, %d exported, %d skipped", content, exported, skipped)
	}
}
