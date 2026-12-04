package m3u

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"binggantv/internal/model"
)

func propM3URandSafeUA(rng *rand.Rand) string {
	// Include valid RFC 7230 VCHAR/SP characters plus template-like brackets, quotes,
	// ampersands, slashes, semicolons, and parens that exercise literal preservation & escaping.
	tokens := []string{
		"Mozilla/5.0", "(Linux; Android 14)", "[A-Z]", "[0-9]", "AppleWebKit/537.36",
		`App="KanKan"`, "Foo&Bar", "Ver;1.2", "Custom=1", "Player/2.0", "X,Y", "A+B",
	}
	n := 1 + rng.IntN(4)
	parts := make([]string, n)
	for i := range n {
		parts[i] = tokens[rng.IntN(len(tokens))]
	}
	return strings.Join(parts, " ")
}

func TestPropM3ULiteralUserAgentRoundTrip(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0x11112222, 0x33334444))

	// Part A: Channel -> ExportM3UWithStats -> ParseString round-trip invariant.
	t.Run("ExportAndParseRoundTrip", func(t *testing.T) {
		flagChoices := []string{"", "1", "0", "true", "2", " 1 "}

		makeChannel := func(idx int, allowSub bool) (ch model.Channel, expectLiteral bool, expectUA string) {
			uaKind := rng.IntN(5)
			var rawUA string
			switch uaKind {
			case 0:
				rawUA = ""
			case 1:
				rawUA = "   \t  "
			case 2, 3:
				rawUA = propM3URandSafeUA(rng)
			case 4:
				// Header-injection UA must be rejected during parse, stripping literal flag too.
				rawUA = "Evil\r\nX-Injected: 1"
			}
			flag := flagChoices[rng.IntN(len(flagChoices))]

			ch = model.Channel{
				model.KeyName:       fmt.Sprintf("Ch_%d_%d", idx, rng.IntN(10000)),
				model.KeyGroupTitle: "GroupA",
				model.KeyURL:        fmt.Sprintf("https://cdn.example.test/live/%d/%d.m3u8", idx, rng.IntN(100000)),
			}
			if rawUA != "" {
				ch[model.KeyHTTPUserAgent] = rawUA
			}
			if flag != "" {
				ch[model.KeyHTTPUserAgentLiteral] = flag
			}

			uaAccepted := strings.TrimSpace(rawUA) != "" && !hasUnsafeHeaderValue(rawUA) && !headerAttrLikelyInjects(rawUA)
			expectLiteral = flag == "1" && uaAccepted
			if uaAccepted {
				expectUA = rawUA
			}
			_ = allowSub
			return ch, expectLiteral, expectUA
		}

		for iter := range iterations {
			chCount := 1 + rng.IntN(4)
			channels := make([]model.Channel, chCount)
			type expectedRoute struct {
				literal bool
				ua      string
			}
			wantPrimary := make([]expectedRoute, chCount)
			wantSubs := make([][]expectedRoute, chCount)
			totalRoutes := 0

			for i := range chCount {
				ch, expLit, expUA := makeChannel(i, true)
				wantPrimary[i] = expectedRoute{literal: expLit, ua: expUA}
				totalRoutes++

				subCount := rng.IntN(3)
				if subCount > 0 {
					subs := make([]model.Channel, subCount)
					wantSubs[i] = make([]expectedRoute, subCount)
					for j := range subCount {
						sub, sLit, sUA := makeChannel(i*10+j+1, false)
						sub[model.KeyName] = ch[model.KeyName]
						sub[model.KeyGroupTitle] = ch[model.KeyGroupTitle]
						subs[j] = sub
						wantSubs[i][j] = expectedRoute{literal: sLit, ua: sUA}
						totalRoutes++
					}
					ch.SetSubChannels(subs)
				}
				channels[i] = ch
			}

			exported, nExported, nSkipped := ExportM3UWithStats(&model.PlaylistResult{Channels: channels})
			if nExported != totalRoutes || nSkipped != 0 {
				t.Fatalf("iter %d: ExportM3UWithStats exported=%d skipped=%d, want exported=%d skipped=0",
					iter, nExported, nSkipped, totalRoutes)
			}

			parsed, err := ParseString(exported)
			if err != nil {
				t.Fatalf("iter %d: ParseString(exported): %v\n%s", iter, err, exported)
			}
			if len(parsed.Channels) != chCount {
				t.Fatalf("iter %d: len(parsed.Channels)=%d, want %d\n%s", iter, len(parsed.Channels), chCount, exported)
			}

			for i, got := range parsed.Channels {
				want := wantPrimary[i]
				gotLit := got[model.KeyHTTPUserAgentLiteral]
				if want.literal {
					if gotLit != "1" {
						t.Fatalf("iter %d ch %d: lost literal flag (got %q, UA=%q, want UA=%q)",
							iter, i, gotLit, got[model.KeyHTTPUserAgent], want.ua)
					}
					if got[model.KeyHTTPUserAgent] != want.ua {
						t.Fatalf("iter %d ch %d: UA mismatch got=%q want=%q", iter, i, got[model.KeyHTTPUserAgent], want.ua)
					}
				} else if gotLit != "" {
					t.Fatalf("iter %d ch %d: unexpected literal flag %q (UA=%q)", iter, i, gotLit, got[model.KeyHTTPUserAgent])
				}

				gotSubs := got.SubChannels()
				if len(gotSubs) != len(wantSubs[i]) {
					t.Fatalf("iter %d ch %d: sub count = %d, want %d", iter, i, len(gotSubs), len(wantSubs[i]))
				}
				for j, sub := range gotSubs {
					sw := wantSubs[i][j]
					if sw.literal {
						if sub[model.KeyHTTPUserAgentLiteral] != "1" || sub[model.KeyHTTPUserAgent] != sw.ua {
							t.Fatalf("iter %d ch %d sub %d: got lit=%q ua=%q, want lit=1 ua=%q",
								iter, i, j, sub[model.KeyHTTPUserAgentLiteral], sub[model.KeyHTTPUserAgent], sw.ua)
						}
					} else if sub[model.KeyHTTPUserAgentLiteral] != "" {
						t.Fatalf("iter %d ch %d sub %d: unexpected literal flag %q", iter, i, j, sub[model.KeyHTTPUserAgentLiteral])
					}
				}
			}
		}
	})

	// Part B: Direct M3U parsing with fallback UAs (#EXTM3U global UA, #EXTVLCOPT, per-route |User-Agent=).
	t.Run("FallbackUAsNeverInheritLiteralFlag", func(t *testing.T) {
		for iter := range iterations {
			var b strings.Builder
			globalUA := ""
			if rng.IntN(2) == 0 {
				globalUA = propM3URandSafeUA(rng)
				fmt.Fprintf(&b, "#EXTM3U http-user-agent=\"%s\"\n", escapeAttr(globalUA))
			} else {
				b.WriteString("#EXTM3U\n")
			}

			vlcUA := ""
			if rng.IntN(2) == 0 {
				vlcUA = propM3URandSafeUA(rng)
				fmt.Fprintf(&b, "#EXTVLCOPT:http-user-agent=%s\n", vlcUA)
			}

			hasExplicitValidUA := false
			var extinfAttrs []string
			switch rng.IntN(4) {
			case 0: // absent explicit UA
			case 1: // whitespace-only explicit UA
				extinfAttrs = append(extinfAttrs, `http-user-agent="   "`)
			case 2: // injected/rejected explicit UA
				extinfAttrs = append(extinfAttrs, `http-user-agent="Bad&#13;&#10;Injected"`)
			case 3: // valid explicit non-empty UA
				hasExplicitValidUA = true
				extinfAttrs = append(extinfAttrs, fmt.Sprintf(`http-user-agent="%s"`, escapeAttr(propM3URandSafeUA(rng))))
			}

			flag := "1"
			switch rng.IntN(4) {
			case 0:
				flag = ""
			case 1:
				flag = "0"
			case 2:
				flag = "yes"
			}
			if flag != "" {
				extinfAttrs = append(extinfAttrs, fmt.Sprintf(`http-user-agent-literal="%s"`, flag))
			}

			b.WriteString("#EXTINF:-1")
			for _, attr := range extinfAttrs {
				b.WriteByte(' ')
				b.WriteString(attr)
			}
			b.WriteString(",ChannelOne\n")

			routeOverride := rng.IntN(3) == 0
			if routeOverride {
				fmt.Fprintf(&b, "https://cdn.example.test/live/%d.m3u8|User-Agent=RouteFallback [A-Z]\n", iter)
			} else {
				fmt.Fprintf(&b, "https://cdn.example.test/live/%d.m3u8\n", iter)
			}

			parsed, err := ParseString(b.String())
			if err != nil {
				t.Fatalf("iter %d: ParseString failed: %v\n%s", iter, err, b.String())
			}
			if len(parsed.Channels) != 1 {
				t.Fatalf("iter %d: got %d channels, want 1\n%s", iter, len(parsed.Channels), b.String())
			}
			ch := parsed.Channels[0]
			wantLit := flag == "1" && hasExplicitValidUA && !routeOverride
			gotLit := ch[model.KeyHTTPUserAgentLiteral]
			if wantLit && gotLit != "1" {
				t.Fatalf("iter %d: expected literal=1, got %q\ninput:\n%s", iter, gotLit, b.String())
			}
			if !wantLit && gotLit != "" {
				t.Fatalf("iter %d: expected literal stripped (empty), got %q (UA=%q)\ninput:\n%s",
					iter, gotLit, ch[model.KeyHTTPUserAgent], b.String())
			}
		}
	})
}

func TestPropParseM3UCrashFreedom(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0x98765432, 0x10fedcba))

	fragments := []string{
		"#EXTM3U", "#EXTINF:-1 ", "#EXTINF:0,", "#EXTGRP:", "#EXTVLCOPT:http-user-agent=",
		"#KODIPROP:inputstream.adaptive.stream_headers=",
		`http-user-agent="`, `http-user-agent-literal="1"`, `tvg-id="`, `group-title="`,
		`url-tvg="https://a.test/1.xml,https://b.test/2.xml"`, `x-kankan-route="1"`,
		"https://cdn.example.test/a.m3u8", "http://[::1]:8080/live.ts",
		"|User-Agent=Foo&Referer=Bar", "#https://backup.example.test/b.m3u8",
		",#genre#", "Channel,https://tvbox.example.test/ch.m3u8",
		"&quot;", "&amp;", "&#13;", "&#10;", "\"", ",", "\r\n", "\n", "\r", "\x00",
		"\xff\xfe", "\xef\xbb\xbf", "\t", " ", "=", "\\", "|", "#",
	}

	checkChannels := func(iter int, res *model.PlaylistResult) {
		if res == nil {
			return
		}
		verify := func(ch model.Channel) {
			if lit := ch[model.KeyHTTPUserAgentLiteral]; lit != "" {
				if lit != "1" || strings.TrimSpace(ch[model.KeyHTTPUserAgent]) == "" {
					t.Fatalf("iter %d: invariant violated on parsed channel: literal=%q ua=%q",
						iter, lit, ch[model.KeyHTTPUserAgent])
				}
			}
		}
		for _, ch := range res.Channels {
			verify(ch)
			for _, sub := range ch.SubChannels() {
				verify(sub)
			}
		}
	}

	for iter := range iterations {
		var raw []byte
		if iter%4 == 0 {
			// Pure random bytes (including invalid UTF-8 and control characters).
			n := rng.IntN(512)
			raw = make([]byte, n)
			for i := range raw {
				raw[i] = byte(rng.UintN(256))
			}
		} else {
			// Structured-but-malformed M3U soup.
			var b strings.Builder
			pieces := 1 + rng.IntN(40)
			for range pieces {
				if rng.IntN(6) == 0 {
					b.WriteByte(byte(rng.UintN(256)))
				} else {
					b.WriteString(fragments[rng.IntN(len(fragments))])
				}
			}
			raw = []byte(b.String())
		}

		resBytes, errBytes := ParseBytes(raw)
		if errBytes == nil {
			checkChannels(iter, resBytes)
			// Re-exporting and re-parsing parsed output must also never panic.
			exported, _, _ := ExportM3UWithStats(resBytes)
			resAgain, _ := ParseString(exported)
			checkChannels(iter, resAgain)
		}

		resStr, errStr := ParseString(string(raw))
		if errStr == nil {
			checkChannels(iter, resStr)
		}
	}
}
