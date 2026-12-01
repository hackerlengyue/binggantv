package m3u

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
)

func TestWave14C1ExportRejectsURLControls(t *testing.T) {
	const good = "https://example.test/live"
	valid := model.Channel{model.KeyName: "Primary", model.KeyURL: good}
	valid.SetSubChannels([]model.Channel{
		{model.KeyURL: good + "\r#EXTVLCOPT:http-user-agent=injected"},
		{model.KeyURL: good + "/backup"},
	})
	playlist := &model.PlaylistResult{Channels: []model.Channel{
		valid,
		{model.KeyURL: good + "\n#EXTINF:-1,Injected"},
		{model.KeyURL: good + "\x00hidden"},
		{model.KeyURL: "\r" + good},
		{model.KeyURL: good + "\n"},
		{model.KeyIsFusion: "1", model.KeyFusionVideo: good + "\n", model.KeyFusionAudio: good + "/audio"},
	}}
	data, exported, skipped := ExportM3UWithStats(playlist)
	if exported != 2 || skipped != 6 || strings.Count(data, "#EXTINF:") != 2 ||
		strings.ContainsAny(data, "\r\x00") || strings.Contains(data, "#EXTVLCOPT:") ||
		!strings.Contains(data, "\n"+good+"\n") || !strings.Contains(data, "\n"+good+"/backup\n") {
		t.Fatalf("exported %d, skipped %d, output %q", exported, skipped, data)
	}
	if ExportM3U(playlist) != data {
		t.Fatal("ExportM3U returned different content from ExportM3UWithStats")
	}
}

func TestWave14C2BlocksRequestHeaders(t *testing.T) {
	for _, name := range []string{"eXpEcT", "Proxy-AUTHENTICATE"} {
		if !IsBlockedRequestHeader(name) {
			t.Errorf("%s was not blocked", name)
		}
	}
	options, _ := parsePlaylistHeaderOptions("Expect=100-continue&proxy-authenticate=Basic&X-Allowed=yes")
	if options.headers != "X-Allowed: yes" {
		t.Errorf("forwarded headers = %q", options.headers)
	}
}

func TestWave14C2CapsUniqueEPGURLsAcrossAliases(t *testing.T) {
	urls := make([]string, 75)
	for i := range urls {
		urls[i] = fmt.Sprintf("https://epg.example.test/%d.xml", i)
	}
	for _, split := range []int{3, 64, len(urls)} {
		header := fmt.Sprintf(`#EXTM3U url-tvg=",%s,%s" x-tvg-url="%s,%s"`, urls[0],
			strings.Join(urls[:split], ","), urls[0], strings.Join(urls[split:], ","))
		result, err := ParseString(header + "\n#EXTINF:-1,Stream\nhttps://example.test/live\n")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(result.URLTvgs, urls[:64]) {
			t.Errorf("split %d produced %d EPG URLs, want the first 64 unique entries", split, len(result.URLTvgs))
		}
	}
}

func TestWave14C2RejectsProxyControls(t *testing.T) {
	const good = "127.0.0.1:8080"
	const stream = "\nhttps://example.test/live\n"
	parse := func(input string) model.Channel {
		t.Helper()
		result, err := ParseString(input)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Channels) != 1 {
			t.Fatalf("expected one channel, got %d", len(result.Channels))
		}
		return result.Channels[0]
	}
	for _, key := range []string{model.KeyHTTPProxy, model.KeySOCKS5Proxy} {
		for _, bad := range []string{good + "\t", "bad\x00proxy", "bad\x01proxy", "bad\x7fproxy", "bad&#10;proxy", "bad&#13;proxy"} {
			attr := key + `="` + bad + `"`
			if got := parse("#EXTM3U " + attr + "\n#EXTINF:-1,Global" + stream)[key]; got != "" {
				t.Errorf("global %s retained %q", key, got)
			}
			if got := parse("#EXTM3U\n#EXTINF:-1 " + attr + ",Channel" + stream)[key]; got != "" {
				t.Errorf("channel %s retained %q", key, got)
			}
		}
		if got := parse("#EXTM3U\n#EXTINF:-1 " + key + `="bad` + "\nproxy\",Continued" + stream)[key]; got != "" {
			t.Errorf("continued %s retained %q", key, got)
		}
		if got := parse("#EXTM3U " + key + `="` + good + `"` + "\n#EXTINF:-1,Global" + stream)[key]; got != good {
			t.Errorf("valid global %s = %q, want %q", key, got, good)
		}
	}
	for _, prefix := range []string{"#EXTVLCOPT:", "#KODIPROP:"} {
		for _, bad := range []string{good + "\t", "bad\tproxy", "bad\x7fproxy"} {
			if got := parse("#EXTM3U\n#EXTINF:-1,Media\n" + prefix + "http-proxy=" + bad + stream)[model.KeyHTTPProxy]; got != "" {
				t.Errorf("%s retained proxy %q", prefix, got)
			}
		}
		if got := parse("#EXTM3U\n#EXTINF:-1,Media\n" + prefix + "http-proxy=" + good + stream)[model.KeyHTTPProxy]; got != good {
			t.Errorf("valid %s proxy = %q, want %q", prefix, got, good)
		}
	}
	opts, _ := parsePlaylistHeaderOptions("http-proxy=bad%09proxy&socks5-proxy=bad%09proxy&X-Allowed=yes")
	if opts.proxy != "" || opts.headers != "X-Allowed: yes" {
		t.Errorf("decoded proxy options = %+v", opts)
	}
}

func TestWave14C3EscapesCatchupTokenControls(t *testing.T) {
	controls := make([]byte, 0, 33)
	for b := byte(0); b < 0x20; b++ {
		controls = append(controls, b)
	}
	controls = append(controls, 0x7f)
	const prefix = "https://example.test/live"
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, separator := range []string{"/", "?start="} {
		template := prefix + separator + "${start:'before" + string(controls) + "after'}"
		result := ExpandCatchupURL(template, now, now.Add(time.Hour))
		if strings.ContainsAny(result, string(controls)) {
			t.Errorf("raw control in expanded URL %q", result)
			continue
		}
		decoded, err := url.PathUnescape(strings.TrimPrefix(result, prefix+separator))
		if want := "before" + string(controls) + "after"; err != nil || decoded != want {
			t.Errorf("decoded token = %q, want %q, error %v", decoded, want, err)
		}
	}
}
