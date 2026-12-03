package m3u

import (
	"net/url"
	"strings"
	"testing"

	"binggantv/internal/model"
)

func TestSecM3URejectsControlsInSingleLineHeaderAttrs(t *testing.T) {
	for _, name := range singleLineHeaderAttrs {
		t.Run(name, func(t *testing.T) {
			for _, value := range []string{"before&#13;after", "before&#10;after", "before\x00after", "before\x01after", "before\nafter"} {
				attrs := make(map[string]string)
				parseChannelAttrsInto(attrs, name+`="`+value+`"`)
				if len(attrs) != 0 {
					t.Errorf("accepted %q: %v", value, attrs)
				}
			}
			valid := make(map[string]string)
			parseChannelAttrsInto(valid, name+`="valid fixture"`)
			if got := valid[name]; got != "valid fixture" {
				t.Fatalf("valid attribute = %q", got)
			}
		})
	}
	res, err := ParseString(`#EXTM3U http-referer="before&#13;&#10;after"
#EXTINF:-1 http-user-agent="before
after",Media
https://media.example.test/sample.ts
`)
	if err != nil {
		t.Fatal(err)
	}
	ch := res.Channels[0]
	if ch[model.KeyHTTPUserAgent] != "" || ch[model.KeyHTTPReferrer] != "" {
		t.Fatalf("retained an invalid global or continued header: %v", ch)
	}
}

func TestSecM3UValidatesEachCustomHeader(t *testing.T) {
	const valid = "\r\nX-Line=first\nX-Line=second\r\n"
	playlist := func(raw string) model.Channel {
		t.Helper()
		result, err := ParseString("#EXTM3U\n#EXTINF:-1 http-header=\"" + escapeAttr(raw) +
			"\",Media\nhttps://media.example.test/sample.ts\n")
		if err != nil {
			t.Fatal(err)
		}
		return result.Channels[0]
	}
	if got := playlist(valid)[model.KeyHTTPHeader]; got != valid {
		t.Fatalf("valid multiline attribute = %q, want %q", got, valid)
	}

	blocked := []string{"Host", "Content-Length", "Transfer-Encoding", "Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authorization", "TE", "Trailer", "Upgrade"}
	raw := "X-First=one;hOsT=ignored;X-Next=two\r\n" +
		"X-Value: bad\x00value\nBad Name: ignored\rX-Last: retained"
	query := "X-Valid=kept&Bad+Name=ignored&X-Invalid=before%00after&User-Agent=valid+agent"
	for _, name := range blocked {
		raw += "\n" + name + ": ignored"
		query += "&" + url.QueryEscape(name) + "=ignored"
	}
	opt, found := parsePlaylistHeaderOptions(query)
	if !found || opt.userAgent != "valid agent" || opt.headers != "X-Valid: kept" {
		t.Fatalf("parsed route options = %+v, found=%t", opt, found)
	}
	filtered := playlist(raw)[model.KeyHTTPHeader]
	got := ParseCustomHeaders(filtered)
	if len(got) != 3 || got["X-First"] != "one" || got["X-Next"] != "two" || got["X-Last"] != "retained" ||
		strings.Contains(filtered, "ignored") || strings.Contains(filtered, "\x00") {
		t.Fatalf("filtered custom headers = %q (%v)", filtered, got)
	}
}

func TestExportDropsCredentialBearingProxyAndCatchupAttributes(t *testing.T) {
	const catchupSecret = "https://portal.example.test/timeshift.php?username=alice&password=pw&start=${(b)yyyyMMddHHmmss}"
	res := &model.PlaylistResult{
		Channels: []model.Channel{{
			model.KeyName:          "Secret",
			model.KeyURL:           "https://example.test/live.m3u8",
			model.KeyHTTPProxy:     "http://alice:pw@proxy.example.test:8080",
			model.KeySOCKS5Proxy:   "socks5://alice:pw@127.0.0.1:1080",
			model.KeyCatchupSource: catchupSecret,
		}},
		Catchup:       "append",
		CatchupSource: catchupSecret,
	}
	data := ExportM3U(res)
	for _, secret := range []string{"alice:pw@", "username=alice", "password=pw"} {
		if strings.Contains(data, secret) {
			t.Fatalf("export leaked %q: %s", secret, data)
		}
	}
	if strings.Contains(data, "http-proxy=") || strings.Contains(data, "socks5-proxy=") ||
		strings.Contains(data, "catchup-source=") {
		t.Fatalf("export retained credential-bearing attributes: %s", data)
	}

	// Clean proxy and catch-up values must still round-trip.
	clean := &model.PlaylistResult{
		Channels: []model.Channel{{
			model.KeyName:          "Clean",
			model.KeyURL:           "https://example.test/live.m3u8",
			model.KeyHTTPProxy:     "127.0.0.1:7890",
			model.KeyCatchupSource: "?playseek=${(b)yyyyMMddHHmmss}",
		}},
	}
	out := ExportM3U(clean)
	for _, want := range []string{`http-proxy="127.0.0.1:7890"`, `catchup-source="?playseek=`} {
		if !strings.Contains(out, want) {
			t.Fatalf("export dropped clean attribute %q: %s", want, out)
		}
	}
}
