package m3u

import (
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
)

func TestCounterexample8_QuotedOptionValueTXTM3UParity(t *testing.T) {
	cases := []struct {
		name string
		line string
	}{
		{
			name: "counterexample8_quoted_ua_with_comma_url_query_and_referer",
			line: `News,https://example.test/a|User-Agent="Device,https://example.test/b?x=1"&Referer=https://example.test/ref`,
		},
		{
			name: "quoted_second_option_with_comma_url_query",
			line: `News,https://example.test/a|Referer=https://example.test/ref&User-Agent="Device,https://example.test/b?x=1"&X-Token=abc`,
		},
		{
			name: "quoted_option_with_pipe_comma_url_query",
			line: `News,https://example.test/a|User-Agent="Dev|ice,https://example.test/b?x=1"&Referer=https://example.test/ref`,
		},
		{
			name: "quoted_channel_name_and_quoted_option_value",
			line: `News "HD",https://example.test/a|User-Agent="Device,https://example.test/b?x=1"&Referer=https://example.test/ref`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			txtRes, err := ParseString(tc.line + "\n")
			if err != nil {
				t.Fatalf("ParseString(TXT) error: %v", err)
			}
			name, rawURL := splitTestComma(tc.line)
			m3uDoc := "#EXTM3U\n#EXTINF:-1," + name + "\n" + rawURL + "\n"
			m3uRes, err := ParseString(m3uDoc)
			if err != nil {
				t.Fatalf("ParseString(M3U) error: %v", err)
			}
			if len(txtRes.Channels) != 1 || len(m3uRes.Channels) != 1 {
				t.Fatalf("channel counts: txt=%d m3u=%d", len(txtRes.Channels), len(m3uRes.Channels))
			}
			got, want := txtRes.Channels[0], m3uRes.Channels[0]
			if got.Name() != want.Name() ||
				got.URL() != want.URL() ||
				got[model.KeyHTTPUserAgent] != want[model.KeyHTTPUserAgent] ||
				got[model.KeyHTTPReferrer] != want[model.KeyHTTPReferrer] ||
				got[model.KeyHTTPHeader] != want[model.KeyHTTPHeader] {
				t.Fatalf("TXT != M3U:\n  TXT: name=%q url=%q ua=%q ref=%q hdr=%q\n  M3U: name=%q url=%q ua=%q ref=%q hdr=%q",
					got.Name(), got.URL(), got[model.KeyHTTPUserAgent], got[model.KeyHTTPReferrer], got[model.KeyHTTPHeader],
					want.Name(), want.URL(), want[model.KeyHTTPUserAgent], want[model.KeyHTTPReferrer], want[model.KeyHTTPHeader])
			}
		})
	}
}

func splitTestComma(s string) (string, string) {
	for i := 0; i < len(s); i++ {
		if s[i] == ',' {
			return s[:i], s[i+1:]
		}
	}
	return "", s
}

func TestInvariant_RouteOriginBudgetEquivalence(t *testing.T) {
	origins := []string{
		"",
		"https://origin.example.test",
		"https://other.example.test:8443",
		"http://cdn.example.test",
	}
	chanHeaders := []string{
		"",
		"X-App: kankan",
		"Origin: https://existing.example.test",
	}
	routeHeaders := []string{
		"",
		"X-Route: 1",
		"Origin: https://route-existing.example.test",
	}

	for _, chHdr := range chanHeaders {
		for _, rtHdr := range routeHeaders {
			for _, entry := range origins {
				for _, pending := range origins {
					for _, routeOrig := range origins {
						for _, global := range origins {
							baseRoute := streamRoute{
								url: "https://stream.example.test/live.m3u8",
								options: playlistRequestOptions{
									headers: rtHdr,
									origin:  routeOrig,
								},
							}
							gotDelta := routeOriginHeaderBytes(chHdr, baseRoute, entry, pending, global)

							// Determine the winning origin source when no explicit Origin header exists.
							var winner string
							if !playlistHeadersContain(chHdr, "Origin") && !playlistHeadersContain(rtHdr, "Origin") {
								for _, cand := range []string{entry, pending, routeOrig, global} {
									if norm, ok := normalizePlaylistOrigin(cand); ok {
										winner = norm
										break
									}
								}
							}
							explicitRoute := baseRoute
							explicitRoute.options.origin = ""
							if winner != "" {
								if explicitRoute.options.headers != "" {
									explicitRoute.options.headers += "\n"
								}
								explicitRoute.options.headers += "Origin: " + winner
							}
							wantDelta := explicitRoute.materializedBytes() - baseRoute.materializedBytes()
							if gotDelta != wantDelta {
								t.Fatalf("budget mismatch for chHdr=%q rtHdr=%q origins=(%q,%q,%q,%q): routeOriginHeaderBytes=%d, explicitDelta=%d",
									chHdr, rtHdr, entry, pending, routeOrig, global, gotDelta, wantDelta)
							}
						}
					}
				}
			}
		}
	}

	// Verify 64 MiB materialized budget constant is enforced consistently.
	if maxTotalParsedBytes != 64<<20 {
		t.Fatalf("unexpected maxTotalParsedBytes = %d", maxTotalParsedBytes)
	}
}

func TestInvariant_ExportParseRoundTripAndSecretNonLeakage(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))
	const secretUser = "alice_secret_user"
	const secretPass = "p4ssw0rd_do_not_leak"

	var channels []model.Channel
	for i := 0; i < 20; i++ {
		ua := fmt.Sprintf("Player/%d.0", i+1)
		if i%3 == 0 {
			ua = fmt.Sprintf("RANDOM(Agent-%d)", i)
		}
		ch := model.Channel{
			model.KeyName:          fmt.Sprintf("Channel %d", i),
			model.KeyURL:           fmt.Sprintf("https://cdn%d.example.test/live/%d.m3u8", i%4, i),
			model.KeyGroupTitle:    fmt.Sprintf("Group %d", i%3),
			model.KeyTvgID:         fmt.Sprintf("tvg-%d", i),
			model.KeyTvgLogo:       fmt.Sprintf("https://%s:%s@logo.example.test/%d.png", secretUser, secretPass, i),
			model.KeyHTTPUserAgent: ua,
			model.KeyHTTPReferrer:  fmt.Sprintf("https://%s:%s@ref.example.test/page/%d", secretUser, secretPass, i),
			model.KeyHTTPHeader:    fmt.Sprintf("X-Idx=%d;X-Rand=%d", i, rng.IntN(10000)),
			model.KeyCatchup:       "default",
			model.KeyCatchupSource: fmt.Sprintf("https://%s:%s@catchup.example.test/%d?s=${start}", secretUser, secretPass, i),
		}
		if i%2 == 0 {
			alt := model.Channel{
				model.KeyName:          ch.Name(),
				model.KeyURL:           fmt.Sprintf("https://backup%d.example.test/alt/%d.m3u8", i%4, i),
				model.KeyHTTPUserAgent: fmt.Sprintf("BackupUA/%d", i),
				model.KeyHTTPHeader:    fmt.Sprintf("X-Alt=%d", i),
			}
			ch.SetSubChannels([]model.Channel{alt})
		}
		channels = append(channels, ch)
	}

	exported := ExportM3U(&model.PlaylistResult{Channels: channels})
	if strings.Contains(exported, secretUser) || strings.Contains(exported, secretPass) {
		t.Fatalf("exported M3U leaked credentials from logo/referer/catchup")
	}

	reparsed, err := ParseString(exported)
	if err != nil {
		t.Fatalf("ParseString(exported) failed: %v", err)
	}
	if len(reparsed.Channels) != len(channels) {
		t.Fatalf("round-trip channel count: got %d want %d", len(reparsed.Channels), len(channels))
	}
	for i, want := range channels {
		got := reparsed.Channels[i]
		if got.Name() != want.Name() || got.URL() != want.URL() || got.Group() != want.Group() {
			t.Fatalf("channel %d mismatch: got (%q,%q,%q) want (%q,%q,%q)",
				i, got.Name(), got.URL(), got.Group(), want.Name(), want.URL(), want.Group())
		}
		if got[model.KeyHTTPUserAgent] != want[model.KeyHTTPUserAgent] {
			t.Fatalf("channel %d UA mismatch (literal RANDOM must round-trip): got %q want %q",
				i, got[model.KeyHTTPUserAgent], want[model.KeyHTTPUserAgent])
		}
		if got[model.KeyHTTPHeader] != want[model.KeyHTTPHeader] {
			t.Fatalf("channel %d headers mismatch: got %q want %q",
				i, got[model.KeyHTTPHeader], want[model.KeyHTTPHeader])
		}
		if got.SubChannelCount() != want.SubChannelCount() {
			t.Fatalf("channel %d subchannel count: got %d want %d", i, got.SubChannelCount(), want.SubChannelCount())
		}
		if want.SubChannelCount() > 0 {
			gotAlt, wantAlt := got.SubChannels()[0], want.SubChannels()[0]
			if gotAlt.URL() != wantAlt.URL() || gotAlt[model.KeyHTTPUserAgent] != wantAlt[model.KeyHTTPUserAgent] {
				t.Fatalf("channel %d alt mismatch: got (%q,%q) want (%q,%q)",
					i, gotAlt.URL(), gotAlt[model.KeyHTTPUserAgent], wantAlt.URL(), wantAlt[model.KeyHTTPUserAgent])
			}
		}
	}
}

func TestInvariant_EntityDecodedControlScrubbing(t *testing.T) {
	doc := "#EXTM3U\n" +
		"#EXTINF:-1 tvg-id=\"id&#10;evil\" tvg-name=\"Name&#13;&#10;Injected\" group-title=\"Grp&#0;Null\",News\n" +
		"https://example.test/live.m3u8\n"
	res, err := ParseString(doc)
	if err != nil {
		t.Fatalf("ParseString failed: %v", err)
	}
	if len(res.Channels) != 1 {
		t.Fatalf("expected 1 channel, got %d", len(res.Channels))
	}
	ch := res.Channels[0]
	for _, field := range []string{ch.TvgID(), ch[model.KeyTvgName], ch.Group(), ch.Name()} {
		if strings.ContainsAny(field, "\r\n\x00") {
			t.Fatalf("control character survived entity decoding in %q", field)
		}
	}
}

func TestInvariant_ExpandCatchupURLAndCrashFreedom(t *testing.T) {
	t0 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(30 * time.Minute)
	t2 := t1.Add(30 * time.Minute)

	tmpl := "https://catchup.example.test/play?start=${start}&end=${end}&dur=${duration}"
	u1 := ExpandCatchupURL(tmpl, t0, t1)
	u2 := ExpandCatchupURL(tmpl, t1, t2)
	p1, err := url.Parse(u1)
	if err != nil {
		t.Fatalf("ExpandCatchupURL produced invalid URL %q: %v", u1, err)
	}
	p2, err := url.Parse(u2)
	if err != nil {
		t.Fatalf("ExpandCatchupURL produced invalid URL %q: %v", u2, err)
	}
	if p1.Query().Get("start") >= p2.Query().Get("start") {
		t.Fatalf("expected monotonic start timestamps: %q vs %q", p1.Query().Get("start"), p2.Query().Get("start"))
	}
	if p1.Query().Get("dur") != "1800" || p2.Query().Get("dur") != "1800" {
		t.Fatalf("expected 1800s duration, got %q and %q", p1.Query().Get("dur"), p2.Query().Get("dur"))
	}

	// Crash-freedom of ParseBytes and DecodeToUTF8 on seeded arbitrary byte streams.
	rng := rand.New(rand.NewPCG(1337, 7331))
	alphabet := []byte("#EXTM3U\nEXTINF:-1,https://example.test/a|User-Agent=\"x,y?z=1\"&Referer=b\r\n\x00\xff\xfe\xef\xbb\xbf")
	for i := 0; i < 400; i++ {
		n := rng.IntN(512)
		buf := make([]byte, n)
		for j := range buf {
			if rng.IntN(3) == 0 {
				buf[j] = byte(rng.IntN(256))
			} else {
				buf[j] = alphabet[rng.IntN(len(alphabet))]
			}
		}
		_ = DecodeToUTF8(buf)
		_, _ = ParseBytes(buf)
	}
}
