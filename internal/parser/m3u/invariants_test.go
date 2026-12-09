package m3u

import (
	"fmt"
	"math/rand/v2"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	"golang.org/x/text/encoding/unicode"

	"binggantv/internal/model"
)

// P_M3U1: Randomized 500-trial TXT vs M3U quoted-option differential oracle.
func TestCounterexample8_QuotedOptionValueTXTM3UParity(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 8001))
	names := []string{
		`News`,
		`News "HD"`,
		`CCTV-1 综合`,
		`Sports | Live`,
		`Channel (4K)`,
	}
	uaParts := []string{
		`"Device,https://example.test/b?x=1"`,
		`"Dev|ice,https://example.test/b?x=1&y=2"`,
		`"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)"`,
		`SimplePlayer/2.0`,
		`"Player,v2|alt=1"`,
	}
	refParts := []string{
		`https://example.test/ref`,
		`"https://example.test/ref,a?b=1"`,
		`https://portal.example.test/watch/1`,
	}
	extraOpts := []string{
		``,
		`&X-Token=abc123`,
		`&X-Custom="a,b|c?d=1"`,
		`&X-Mode=hd&X-Region=us`,
	}

	for trial := range 500 {
		name := names[rng.IntN(len(names))]
		baseURL := fmt.Sprintf("https://cdn%d.example.test/live/ch%d.m3u8", rng.IntN(5), trial)
		if rng.IntN(3) == 0 {
			baseURL += fmt.Sprintf("?id=%d&fmt=hls", trial)
		}
		ua := uaParts[rng.IntN(len(uaParts))]
		ref := refParts[rng.IntN(len(refParts))]
		extra := extraOpts[rng.IntN(len(extraOpts))]
		var optStr string
		if rng.IntN(2) == 0 {
			optStr = "User-Agent=" + ua + "&Referer=" + ref + extra
		} else {
			optStr = "Referer=" + ref + "&User-Agent=" + ua + extra
		}
		rawURL := baseURL + "|" + optStr
		txtLine := name + "," + rawURL

		txtRes, err := ParseString(txtLine + "\n")
		if err != nil {
			t.Fatalf("trial %d: ParseString(TXT %q) error: %v", trial, txtLine, err)
		}
		m3uDoc := "#EXTM3U\n#EXTINF:-1," + name + "\n" + rawURL + "\n"
		m3uRes, err := ParseString(m3uDoc)
		if err != nil {
			t.Fatalf("trial %d: ParseString(M3U) error: %v", trial, err)
		}
		if len(txtRes.Channels) != 1 || len(m3uRes.Channels) != 1 {
			t.Fatalf("trial %d: channel counts txt=%d m3u=%d for %q", trial, len(txtRes.Channels), len(m3uRes.Channels), txtLine)
		}
		got, want := txtRes.Channels[0], m3uRes.Channels[0]
		if got.Name() != want.Name() ||
			got.URL() != want.URL() ||
			got[model.KeyHTTPUserAgent] != want[model.KeyHTTPUserAgent] ||
			got[model.KeyHTTPReferrer] != want[model.KeyHTTPReferrer] ||
			got[model.KeyHTTPHeader] != want[model.KeyHTTPHeader] {
			t.Fatalf("trial %d TXT != M3U for %q:\n  TXT: name=%q url=%q ua=%q ref=%q hdr=%q\n  M3U: name=%q url=%q ua=%q ref=%q hdr=%q",
				trial, txtLine,
				got.Name(), got.URL(), got[model.KeyHTTPUserAgent], got[model.KeyHTTPReferrer], got[model.KeyHTTPHeader],
				want.Name(), want.URL(), want[model.KeyHTTPUserAgent], want[model.KeyHTTPReferrer], want[model.KeyHTTPHeader])
		}
	}
}

// P_M3U2: ParseCustomHeaders quoted & parenthesized semicolon round-trip property test.
func TestInvariant_ParseCustomHeadersQuotedAndParenthesizedSemicolons(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 2002))
	quotedVals := []string{
		`"a; b=c"`,
		`"hello; world; k=v"`,
		`"token;part=1"`,
	}
	parenVals := []string{
		`Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7; rv:128.0)`,
		`App/1.0 (Linux; Android 14; Pixel 8)`,
		`Player (a=1; b=2) Extra`,
	}
	for trial := range 200 {
		qv := quotedVals[rng.IntN(len(quotedVals))]
		pv := parenVals[rng.IntN(len(parenVals))]
		tok := fmt.Sprintf("tok_%d", rng.IntN(10000))

		// 1. Colon-delimited multi-line headers preserve quoted & parenthesized semicolons verbatim.
		rawLines := fmt.Sprintf("X-Quoted: %s\nUser-Agent: %s\nX-Token: %s\nCookie: a=1; b=%s", qv, pv, tok, tok)
		got := ParseCustomHeaders(rawLines)
		if got["X-Quoted"] != qv {
			t.Fatalf("trial %d: X-Quoted = %q, want %q", trial, got["X-Quoted"], qv)
		}
		if got["User-Agent"] != pv {
			t.Fatalf("trial %d: User-Agent = %q, want %q", trial, got["User-Agent"], pv)
		}
		if got["X-Token"] != tok {
			t.Fatalf("trial %d: X-Token = %q, want %q", trial, got["X-Token"], tok)
		}
		if got["Cookie"] != "a=1; b="+tok {
			t.Fatalf("trial %d: Cookie = %q, want %q", trial, got["Cookie"], "a=1; b="+tok)
		}

		// 2. Semicolon-delimited key=val form must not split inside quotes or parentheses.
		rawSemi := fmt.Sprintf("X-Quoted=%s; X-Paren=%s; X-Token=%s", qv, pv, tok)
		gotSemi := ParseCustomHeaders(rawSemi)
		if gotSemi["X-Quoted"] != qv {
			t.Fatalf("trial %d (semi): X-Quoted = %q, want %q (raw=%q)", trial, gotSemi["X-Quoted"], qv, rawSemi)
		}
		if gotSemi["X-Paren"] != pv {
			t.Fatalf("trial %d (semi): X-Paren = %q, want %q (raw=%q)", trial, gotSemi["X-Paren"], pv, rawSemi)
		}
		if gotSemi["X-Token"] != tok {
			t.Fatalf("trial %d (semi): X-Token = %q, want %q (raw=%q)", trial, gotSemi["X-Token"], tok, rawSemi)
		}
	}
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

	if maxTotalParsedBytes != 64<<20 {
		t.Fatalf("unexpected maxTotalParsedBytes = %d", maxTotalParsedBytes)
	}
}

// P_M3U3: Randomized ExportM3UWithStats url-tvg secret scrubbing, round-trip,
// and ExpandCatchupURL invariants.
func TestInvariant_ExportParseRoundTripAndSecretNonLeakage(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))

	for trial := range 25 {
		secretUser := fmt.Sprintf("alice_sec_%d", trial)
		secretPass := fmt.Sprintf("p4ss_%d_%x", trial, rng.Uint32())
		secretEPGTok := fmt.Sprintf("epg_tok_%d_%x", trial, rng.Uint32())

		var channels []model.Channel
		for i := 0; i < 6; i++ {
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

		res := &model.PlaylistResult{
			Channels: channels,
			URLTvgs: []string{
				fmt.Sprintf("https://%s:%s@epg.example.test/guide.xml?password=%s&token=%s", secretUser, secretPass, secretPass, secretEPGTok),
			},
		}
		wantExported := len(channels)
		for _, ch := range channels {
			wantExported += ch.SubChannelCount()
		}
		exported, expCount, skipCount := ExportM3UWithStats(res)
		if expCount != wantExported || skipCount != 0 {
			t.Fatalf("trial %d: ExportM3UWithStats counts = (%d, %d), want (%d, 0)", trial, expCount, skipCount, wantExported)
		}
		for _, secret := range []string{secretUser, secretPass, secretEPGTok} {
			if strings.Contains(exported, secret) {
				t.Fatalf("trial %d: ExportM3UWithStats leaked secret %q in:\n%s", trial, secret, exported)
			}
		}

		reparsed, err := ParseString(exported)
		if err != nil {
			t.Fatalf("trial %d: ParseString(exported) failed: %v", trial, err)
		}
		if len(reparsed.Channels) != len(channels) {
			t.Fatalf("trial %d: round-trip channel count %d != %d", trial, len(reparsed.Channels), len(channels))
		}
		for i, want := range channels {
			got := reparsed.Channels[i]
			if got.Name() != want.Name() || got.URL() != want.URL() || got.Group() != want.Group() ||
				got[model.KeyHTTPUserAgent] != want[model.KeyHTTPUserAgent] ||
				got[model.KeyHTTPHeader] != want[model.KeyHTTPHeader] ||
				got.SubChannelCount() != want.SubChannelCount() {
				t.Fatalf("trial %d ch %d round-trip mismatch:\n  got=%v\n  want=%v", trial, i, got, want)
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
	rng := rand.New(rand.NewPCG(1337, 7331))
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	for trial := range 100 {
		offMin := rng.IntN(60 * 24 * 30)
		durSec := 60 + rng.IntN(7200)
		t0 := base.Add(time.Duration(offMin) * time.Minute)
		t1 := t0.Add(time.Duration(durSec) * time.Second)
		t2 := t1.Add(time.Duration(durSec) * time.Second)

		tmpl := "https://catchup.example.test/play?start=${start}&end=${end}&dur=${duration}&b=${(b)yyyyMMddHHmmss}&e=${(e)yyyyMMddHHmmss}"
		u1 := ExpandCatchupURL(tmpl, t0, t1)
		u2 := ExpandCatchupURL(tmpl, t1, t2)
		p1, err := url.Parse(u1)
		if err != nil {
			t.Fatalf("trial %d: invalid URL %q: %v", trial, u1, err)
		}
		p2, err := url.Parse(u2)
		if err != nil {
			t.Fatalf("trial %d: invalid URL %q: %v", trial, u2, err)
		}
		if p1.Query().Get("start") >= p2.Query().Get("start") {
			t.Fatalf("trial %d: non-monotonic start %q vs %q", trial, p1.Query().Get("start"), p2.Query().Get("start"))
		}
		if p1.Query().Get("dur") != strconv.Itoa(durSec) {
			t.Fatalf("trial %d: dur = %q, want %d", trial, p1.Query().Get("dur"), durSec)
		}
		if strings.Contains(u1, "${") {
			t.Fatalf("trial %d: unexpanded placeholder in %q", trial, u1)
		}
	}

	// Differential oracle for fast-path IsSupportedStreamURL / IsValidHTTPURL vs reference url.Parse.
	refIsSupported := func(s string) bool {
		raw := strings.TrimSpace(s)
		if raw == "" || strings.ContainsAny(raw, " \t\r\n") || !hasStreamSchemePrefix(raw) {
			return false
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" || strings.HasSuffix(u.Host, ":") {
			return false
		}
		host := u.Hostname()
		if host == "" || strings.ContainsAny(host, " \t\r\n") {
			return false
		}
		if port := u.Port(); port != "" {
			n, err := strconv.Atoi(port)
			if err != nil || n <= 0 || n > 65535 {
				return false
			}
		}
		return true
	}
	refIsHTTP := func(s string) bool {
		raw := strings.TrimSpace(s)
		lower := strings.ToLower(raw)
		if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
			return false
		}
		return refIsSupported(raw)
	}
	schemes := []string{"http://", "HTTP://", "https://", "HTTPS://", "rtmp://", "rtsp://", "file://", "ftp://", ""}
	hosts := []string{"example.com", "cdn_1.test", "127.0.0.1", "[::1]", "[fe80::1%25en0]", "münchen.de", "user:pw@example.com", "bad host", "", ":"}
	ports := []string{"", ":", ":0", ":80", ":00080", ":65535", ":65536", ":abc", ":80:90"}
	paths := []string{"", "/", "/live/1.m3u8", "/a%20b", "/bad%ZZ", "/p?a=1#f", "/a\x00b", "/a b", "/中文"}
	for trial := range 2000 {
		cand := schemes[rng.IntN(len(schemes))] +
			hosts[rng.IntN(len(hosts))] +
			ports[rng.IntN(len(ports))] +
			paths[rng.IntN(len(paths))]
		if rng.IntN(6) == 0 {
			cand = " \t" + cand + "\n"
		}
		if got, want := IsSupportedStreamURL(cand), refIsSupported(cand); got != want {
			t.Fatalf("trial %d: IsSupportedStreamURL(%q) = %v, want %v", trial, cand, got, want)
		}
		if got, want := IsValidHTTPURL(cand), refIsHTTP(cand); got != want {
			t.Fatalf("trial %d: IsValidHTTPURL(%q) = %v, want %v", trial, cand, got, want)
		}
	}

	// Crash-freedom of ParseBytes and DecodeToUTF8 on seeded arbitrary byte streams.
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
		out := DecodeToUTF8(buf)
		if !utf8.ValidString(out) {
			t.Fatalf("DecodeToUTF8 returned invalid UTF-8 on random stream %d", i)
		}
		_, _ = ParseBytes(buf)
	}
}

// P_M3U4: Multi-charset DecodeToUTF8 round-trip property test.
func TestInvariant_DecodeToUTF8MultiCharsetRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		enc  encoding.Encoding
		text string
	}{
		{
			name: "utf8_bom",
			enc:  nil,
			text: "#EXTM3U\n#EXTINF:-1,中央一台 CCTV-1 高清\nhttps://example.test/1.m3u8\n",
		},
		{
			name: "utf16le_bom",
			enc:  unicode.UTF16(unicode.LittleEndian, unicode.UseBOM),
			text: "#EXTM3U\n#EXTINF:-1,中文频道 日本語 한국어\nhttps://example.test/1.m3u8\n",
		},
		{
			name: "utf16be_bom",
			enc:  unicode.UTF16(unicode.BigEndian, unicode.UseBOM),
			text: "#EXTM3U\n#EXTINF:-1,中文频道 日本語 한국어\nhttps://example.test/1.m3u8\n",
		},
		{
			name: "gb18030",
			enc:  simplifiedchinese.GB18030,
			text: "#EXTM3U\n" + strings.Repeat("#EXTINF:-1 group-title=\"央视高清\",中央电视台新闻频道综合高清直播\nhttps://example.test/cctv.m3u8\n", 8),
		},
		{
			name: "big5",
			enc:  traditionalchinese.Big5,
			text: "#EXTM3U\n" + strings.Repeat("#EXTINF:-1 group-title=\"台灣電視\",臺灣新聞頻道電視台綜合直播節目表\nhttps://example.test/tw.m3u8\n", 10),
		},
		{
			name: "shift_jis",
			enc:  japanese.ShiftJIS,
			text: "#EXTM3U\n" + strings.Repeat("#EXTINF:-1 group-title=\"日本のテレビ\",東京ニュース総合放送チャンネルライブ\nhttps://example.test/jp.m3u8\n", 10),
		},
		{
			name: "euc_kr",
			enc:  korean.EUCKR,
			text: "#EXTM3U\n" + strings.Repeat("#EXTINF:-1 group-title=\"한국 방송\",대한민국 서울 뉴스 종합 실시간 방송 채널\nhttps://example.test/kr.m3u8\n", 10),
		},
		{
			name: "windows_1252",
			enc:  charmap.Windows1252,
			text: "#EXTM3U\n" + strings.Repeat("#EXTINF:-1 group-title=\"Français\",Télévision Française Chaîne Générale Été Café Naïve Résumé\nhttps://example.test/fr.m3u8\n", 10),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var raw []byte
			if tc.enc == nil {
				raw = append([]byte{0xEF, 0xBB, 0xBF}, []byte(tc.text)...)
			} else {
				var err error
				raw, err = tc.enc.NewEncoder().Bytes([]byte(tc.text))
				if err != nil {
					t.Fatalf("encode %s failed: %v", tc.name, err)
				}
			}
			got := DecodeToUTF8(raw)
			if !utf8.ValidString(got) {
				t.Fatalf("%s: DecodeToUTF8 produced invalid UTF-8", tc.name)
			}
			if got != tc.text {
				t.Fatalf("%s round-trip mismatch:\ngot:  %q\nwant: %q", tc.name, got[:min(len(got), 120)], tc.text[:min(len(tc.text), 120)])
			}
		})
	}
}

func FuzzParseBytes(f *testing.F) {
	f.Add([]byte("#EXTM3U\n#EXTINF:-1 tvg-id=\"c1\",News\nhttps://example.test/live.m3u8\n"))
	f.Add([]byte("News,https://example.test/a|User-Agent=\"Dev,https://b?x=1\"&Referer=https://r\n"))
	f.Add([]byte("#EXTM3U url-tvg=\"https://epg.example.test/g.xml\"\n#EXTVLCOPT:http-user-agent=VLC\nhttp://1.2.3.4/a.ts\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64*1024 {
			return
		}
		out := DecodeToUTF8(data)
		if !utf8.ValidString(out) {
			t.Fatalf("DecodeToUTF8 returned invalid UTF-8")
		}
		res, err := ParseBytes(data)
		if err != nil || res == nil {
			return
		}
		for _, ch := range res.Channels {
			_ = ch.Key()
		}
	})
}
