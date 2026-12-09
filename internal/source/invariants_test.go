package source

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/model"
)

// Property-7C (Xtream): Boundary & randomized oracle for readCatalogPositiveIntField
// and readCatalogArchiveField verifying CE-7.2 fix (no IEEE-754 MaxInt64 rounding to
// 2^63 -> negative int64 overflow!).
func TestProp_XtreamReadCatalogPositiveIntFieldBoundary(t *testing.T) {
	boundaryCases := []struct {
		json string
		want int64
	}{
		{`0`, 0},
		{`-0`, 0},
		{`-0.0`, 0},
		{`-1`, 0},
		{`-9223372036854775808`, 0},
		{`1`, 1},
		{`1.0`, 1},
		{`1.5`, 0},
		{`42e0`, 42},
		{`1e15`, 1_000_000_000_000_000},
		{`9007199254740992`, 1 << 53},          // 2^53 exact
		{`9007199254740993`, (1 << 53) + 1},    // 2^53+1 via tok.Int()
		{`9223372036854774784.0`, (1 << 63) - 1024}, // largest float64 < 2^63
		{`9223372036854775807`, math.MaxInt64},      // exact MaxInt64 integer token
		{`9223372036854775807.0`, 0},                // rounds to 2^63 in float64 -> MUST reject, never overflow!
		{`9223372036854775808`, 0},                  // 2^63 -> CE-7.2: MUST return 0, NEVER negative MinInt64!
		{`9223372036854775808.0`, 0},
		{`9.223372036854775808e18`, 0},
		{`1e19`, 0},
		{`1e30`, 0},
		{`1e308`, 0},
		{`1e309`, 0}, // overflows float64 to +Inf
		{`"9223372036854775807"`, math.MaxInt64},
		{`"9223372036854775808"`, 0},
		{`"-1"`, 0},
		{`"0"`, 0},
		{`""`, 0},
		{`null`, 0},
		{`true`, 0},
		{`{}`, 0},
	}
	for _, tc := range boundaryCases {
		dec := jsontext.NewDecoder(strings.NewReader(tc.json))
		got, err := readCatalogPositiveIntField(dec)
		if err != nil {
			t.Fatalf("readCatalogPositiveIntField(%s) unexpected error: %v", tc.json, err)
		}
		if got < 0 {
			t.Fatalf("CE-7.2 VIOLATION: readCatalogPositiveIntField(%s) = %d (negative overflow!)", tc.json, got)
		}
		if got != tc.want {
			t.Fatalf("readCatalogPositiveIntField(%s) = %d, want %d", tc.json, got, tc.want)
		}
	}

	// Randomized oracle: compare against exact math/big.Int / float64 specification.
	rng := rand.New(rand.NewPCG(2026, 72))
	for trial := range 300 {
		var raw string
		switch trial % 5 {
		case 0: // uint64 spanning 0 .. MaxUint64 (includes [2^63, 2^64-1])
			v := rng.Uint64()
			raw = strconv.FormatUint(v, 10)
		case 1: // signed int64 including negatives
			v := int64(rng.Uint64())
			raw = strconv.FormatInt(v, 10)
		case 2: // float exponent forms near 2^63 boundary
			mant := 1 + rng.IntN(9999)
			exp := rng.IntN(25)
			raw = fmt.Sprintf("%de%d", mant, exp)
		case 3: // fractional floats
			raw = fmt.Sprintf("%d.%d", rng.IntN(100000), 1+rng.IntN(999))
		case 4: // quoted integers
			v := int64(rng.Uint64())
			raw = fmt.Sprintf("%q", strconv.FormatInt(v, 10))
		}
		dec := jsontext.NewDecoder(strings.NewReader(raw))
		got, err := readCatalogPositiveIntField(dec)
		if err != nil {
			t.Fatalf("trial %d (%s): unexpected error %v", trial, raw, err)
		}
		if got < 0 {
			t.Fatalf("trial %d (%s): negative result %d", trial, raw, got)
		}
		// Oracle verification for plain integer tokens.
		if !strings.ContainsAny(raw, `".eE`) {
			bi, ok := new(big.Int).SetString(raw, 10)
			if !ok {
				t.Fatalf("big.Int failed on %s", raw)
			}
			var want int64
			if bi.Sign() > 0 && bi.IsInt64() {
				want = bi.Int64()
			}
			if got != want {
				t.Fatalf("trial %d (%s): got %d, want %d", trial, raw, got, want)
			}
		}
	}

	// Archive field must never suffer int64(float64) overflow on >= 2^63.
	for _, tc := range []struct {
		json string
		want bool
	}{
		{`true`, true},
		{`false`, false},
		{`null`, false},
		{`0`, false},
		{`-1`, false},
		{`0.5`, false},
		{`1`, true},
		{`1.0`, true},
		{`9223372036854775808.0`, true},
		{`1e30`, true},
	} {
		dec := jsontext.NewDecoder(strings.NewReader(tc.json))
		got, err := readCatalogArchiveField(dec)
		if err != nil || got != tc.want {
			t.Fatalf("readCatalogArchiveField(%s) = (%v, %v), want (%v, nil)", tc.json, got, err, tc.want)
		}
	}
}

// S2: Full randomized IPv4/IPv6-transition/IMDS/IDNA SSRF matrix.
func TestInvariantRestrictedHostEncodingOracle(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 202))

	// Generate random restricted IPv4 addresses across all restricted ranges:
	// loopback (127/8), RFC1918 (10/8, 172.16/12, 192.168/16), link-local/IMDS (169.254/16),
	// CGNAT (100.64/10), unspecified (0/8), broadcast (255.255.255.255).
	genRestrictedIPv4 := func() [4]byte {
		switch rng.IntN(8) {
		case 0:
			return [4]byte{127, byte(rng.IntN(256)), byte(rng.IntN(256)), byte(1 + rng.IntN(254))}
		case 1:
			return [4]byte{10, byte(rng.IntN(256)), byte(rng.IntN(256)), byte(rng.IntN(256))}
		case 2:
			return [4]byte{172, byte(16 + rng.IntN(16)), byte(rng.IntN(256)), byte(rng.IntN(256))}
		case 3:
			return [4]byte{192, 168, byte(rng.IntN(256)), byte(rng.IntN(256))}
		case 4:
			return [4]byte{169, 254, 169, 254} // cloud IMDS
		case 5:
			return [4]byte{100, byte(64 + rng.IntN(64)), byte(rng.IntN(256)), byte(rng.IntN(256))}
		case 6:
			return [4]byte{0, byte(rng.IntN(256)), byte(rng.IntN(256)), byte(rng.IntN(256))}
		default:
			return [4]byte{255, 255, 255, 255}
		}
	}

	for trial := range 250 {
		ip4 := genRestrictedIPv4()
		dotted := fmt.Sprintf("%d.%d.%d.%d", ip4[0], ip4[1], ip4[2], ip4[3])
		u32 := uint32(ip4[0])<<24 | uint32(ip4[1])<<16 | uint32(ip4[2])<<8 | uint32(ip4[3])

		// Teredo inverts all 32 client IPv4 bits in the last 32 bits of 2001:0000::/32.
		inv := ^u32
		teredo := fmt.Sprintf("2001:0000:4136:e378:8000:63bf:%04x:%04x", inv>>16, inv&0xffff)

		variants := []struct {
			label string
			host  string
		}{
			{"v4-dotted", dotted},
			{"v4-decimal-int", strconv.FormatUint(uint64(u32), 10)},
			{"v4-hex", fmt.Sprintf("0x%08x", u32)},
			{"v4-mapped", "::ffff:" + dotted},
			{"v4-mapped-bracket", "[::ffff:" + dotted + "]"},
			{"siit", "::ffff:0:" + dotted},
			{"nat64-wk", "64:ff9b::" + dotted},
			{"nat64-local", "64:ff9b:1::" + dotted},
			{"6to4", fmt.Sprintf("2002:%02x%02x:%02x%02x::1", ip4[0], ip4[1], ip4[2], ip4[3])},
			{"teredo", teredo},
			{"isatap", "2001:db8::5efe:" + dotted},
		}
		for _, v := range variants {
			if !isRestrictedMediaTarget(v.host) {
				t.Fatalf("trial %d (%s = %q): isRestrictedMediaTarget = false, want true", trial, v.label, v.host)
			}
		}
	}

	// Fixed IPv6/IMDS/IDNA/localhost restricted cases.
	for _, host := range []string{
		"::1", "[::1]", "fe80::1%eth0", "fd00:ec2::254", "fc00::1", "ff02::1",
		"localhost", "localhost.", "LOCALHOST", "api.localhost", "sub.localhost.",
		"localhost.\u3002", "metadata.google.internal", "METADATA.GOOGLE.INTERNAL.",
	} {
		if !isRestrictedMediaTarget(host) {
			t.Errorf("restricted host %q: isRestrictedMediaTarget = false, want true", host)
		}
	}

	// Randomized public IPv4/IPv6/DNS hosts must NOT be restricted.
	publicV4Blocks := [][2]byte{{1, 1}, {8, 8}, {93, 184}, {151, 101}, {203, 0}}
	for trial := range 100 {
		blk := publicV4Blocks[rng.IntN(len(publicV4Blocks))]
		ip4 := fmt.Sprintf("%d.%d.%d.%d", blk[0], blk[1], 1+rng.IntN(250), 1+rng.IntN(250))
		if isRestrictedMediaTarget(ip4) {
			t.Fatalf("trial %d: public IPv4 %q wrongly restricted", trial, ip4)
		}
		ip6 := fmt.Sprintf("2606:4700:%x::%x", 1+rng.IntN(0xfffe), 1+rng.IntN(0xfffe))
		if isRestrictedMediaTarget(ip6) {
			t.Fatalf("trial %d: public IPv6 %q wrongly restricted", trial, ip6)
		}
		dns := fmt.Sprintf("cdn%d.node-%d.example.com", rng.IntN(100), rng.IntN(1000))
		if rng.IntN(2) == 0 {
			dns += "."
		}
		if isRestrictedMediaTarget(dns) {
			t.Fatalf("trial %d: public DNS %q wrongly restricted", trial, dns)
		}
	}
}

// S3: Randomized NO_PROXY FQDN/dot/case/CIDR generator.
func TestInvariantNoProxyFQDNDotAndCaseInvariance(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 303))
	randCase := func(s string) string {
		b := []byte(s)
		for i, c := range b {
			if c >= 'a' && c <= 'z' && rng.IntN(2) == 0 {
				b[i] = c - ('a' - 'A')
			}
		}
		return string(b)
	}
	for trial := range 200 {
		domain := fmt.Sprintf("svc%d.internal%d.test", rng.IntN(20), rng.IntN(20))
		ruleDomain := randCase(domain)
		hasLeadingDot := rng.IntN(2) == 0
		if hasLeadingDot {
			ruleDomain = "." + ruleDomain
		}
		if rng.IntN(2) == 0 {
			ruleDomain += "."
		}
		cidrOctet := 10 + rng.IntN(200)
		cidrRule := fmt.Sprintf("203.0.%d.0/24", cidrOctet)
		v6Rule := fmt.Sprintf("2001:db8:%x::/48", 1+rng.IntN(0xfff))
		noProxy := fmt.Sprintf("%s, %s, %s", ruleDomain, cidrRule, v6Rule)

		// Matching domain (subdomains always match; bare domain matches when rule has no leading dot).
		matchHost := randCase(domain)
		if hasLeadingDot || rng.IntN(2) == 0 {
			matchHost = fmt.Sprintf("sub%d.%s", rng.IntN(50), matchHost)
		}
		if rng.IntN(2) == 0 {
			matchHost += "."
		}
		req, err := http.NewRequest(http.MethodGet, "https://"+matchHost+"/live.m3u8", nil)
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := proxyFromEnvironment(req, func(string) string { return "http://proxy.example:8080" }, noProxy)
		if err != nil || proxy != nil {
			t.Fatalf("trial %d: host %q with NO_PROXY=%q got (%v, %v), want bypass", trial, matchHost, noProxy, proxy, err)
		}

		// Lookalike suffix (prefix-glued or evil suffix) must NOT bypass.
		nonMatch := "not" + domain
		if rng.IntN(2) == 0 {
			nonMatch = domain + ".evil.test"
		}
		reqNo, _ := http.NewRequest(http.MethodGet, "https://"+nonMatch+"/", nil)
		proxyNo, err := proxyFromEnvironment(reqNo, func(string) string { return "http://proxy.example:8080" }, noProxy)
		if err != nil || proxyNo == nil {
			t.Fatalf("trial %d: non-matching host %q with NO_PROXY=%q wrongly bypassed", trial, nonMatch, noProxy)
		}

		// IPv4 inside CIDR must bypass; IPv4 outside CIDR must use proxy.
		inCIDR := fmt.Sprintf("203.0.%d.%d", cidrOctet, 1+rng.IntN(254))
		reqIn, _ := http.NewRequest(http.MethodGet, "http://"+inCIDR+"/a", nil)
		if p, err := proxyFromEnvironment(reqIn, func(string) string { return "http://proxy.example:8080" }, noProxy); err != nil || p != nil {
			t.Fatalf("trial %d: IP %q in %s failed to bypass: (%v, %v)", trial, inCIDR, cidrRule, p, err)
		}
		outOctet := (cidrOctet + 1) % 255
		if outOctet == 0 {
			outOctet = 1
		}
		outCIDR := fmt.Sprintf("203.0.%d.10", outOctet)
		reqOut, _ := http.NewRequest(http.MethodGet, "http://"+outCIDR+"/a", nil)
		if p, err := proxyFromEnvironment(reqOut, func(string) string { return "http://proxy.example:8080" }, noProxy); err != nil || p == nil {
			t.Fatalf("trial %d: IP %q outside %s wrongly bypassed", trial, outCIDR, cidrRule)
		}

		// IPv6 inside /48 CIDR must bypass.
		v6Addr := strings.TrimSuffix(v6Rule, "/48") + "1234"
		if _, parseErr := netip.ParseAddr(v6Addr); parseErr == nil {
			reqV6, _ := http.NewRequest(http.MethodGet, "http://["+v6Addr+"]/a", nil)
			if p, err := proxyFromEnvironment(reqV6, func(string) string { return "http://proxy.example:8080" }, noProxy); err != nil || p != nil {
				t.Fatalf("trial %d: IPv6 %q in %s failed to bypass: (%v, %v)", trial, v6Addr, v6Rule, p, err)
			}
		}
	}
}

// S7: Randomized origin-scoped cred/error redaction + merged EPG auth identity +
// parseXtreamLiveChannelCreds differential oracle + SnapshotChannelKeyWithContext parity.
func TestInvariantOriginScopedCredentialAndErrorRedaction(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 707))

	// 1. Randomized StripCredentialHeaders & ScrubURLError non-leakage (100 trials).
	for trial := range 100 {
		secretPass := fmt.Sprintf("SecPass_%d_%x", trial, rng.Uint32())
		secretTok := fmt.Sprintf("SecTok_%d_%x", trial, rng.Uint32())
		secretCookie := fmt.Sprintf("sid=SecCookie_%d_%x", trial, rng.Uint32())
		headers := map[string]string{
			"Authorization": "Bearer " + secretTok,
			"Cookie":        secretCookie,
			"Referer":       "https://portal.example.com/p?token=" + secretTok,
			"X-Api-Key":     secretTok,
			"User-Agent":    fmt.Sprintf("Kankan/%d.0", trial),
			"Accept":        "*/*",
		}
		stripped := StripCredentialHeaders(headers)
		for k, v := range stripped {
			for _, sec := range []string{secretPass, secretTok, secretCookie} {
				if strings.Contains(v, sec) {
					t.Fatalf("trial %d: StripCredentialHeaders leaked %q in %q=%q", trial, sec, k, v)
				}
			}
		}
		if stripped["User-Agent"] != headers["User-Agent"] || stripped["Accept"] != "*/*" {
			t.Fatalf("trial %d: safe headers lost: %v", trial, stripped)
		}

		secretURL := fmt.Sprintf("https://alice:%s@panel%d.example.com/player_api.php?username=alice&password=%s&token=%s",
			secretPass, trial, secretPass, secretTok)
		rawErr := fmt.Errorf("wrap1: %w", fmt.Errorf("wrap2: %w", &url.Error{Op: "Get", URL: secretURL, Err: errors.New("eof")}))
		msg := ScrubURLError(rawErr).Error()
		for _, sec := range []string{secretPass, secretTok} {
			if strings.Contains(msg, sec) {
				t.Fatalf("trial %d: ScrubURLError leaked %q in %q", trial, sec, msg)
			}
		}
	}

	// 2. Merged EPG auth identity: credentials must stay scoped to same-origin guides only.
	sameOriginCfg := &model.Config{
		ID:        "src-same",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://provider.example.test/list.m3u",
		EPGURL:    "https://provider.example.test/epg.xml",
		Headers: map[string]string{
			"Authorization": "Bearer same-secret",
			"Cookie":        "sid=same-cookie",
			"User-Agent":    "Kankan/2.0",
		},
		Channels: []model.Channel{
			{model.KeyName: "Ch1", model.KeyURL: "https://provider.example.test/live/1.m3u8"},
		},
	}
	crossOriginCfg := &model.Config{
		ID:        "src-cross",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://provider.example.test/list.m3u",
		EPGURL:    "https://thirdparty-epg.example.net/guide.xml",
		Headers: map[string]string{
			"Authorization": "Bearer cross-secret",
			"Cookie":        "sid=cross-cookie",
			"User-Agent":    "Kankan/2.0",
		},
		Channels: []model.Channel{
			{model.KeyName: "Ch2", model.KeyURL: "https://provider.example.test/live/2.m3u8"},
		},
	}
	idSame := mergeMemberGuideIdentity(sameOriginCfg)
	idCross := mergeMemberGuideIdentity(crossOriginCfg)
	if idSame == idCross {
		t.Fatalf("expected distinct mergeMemberGuideIdentity for same-origin vs cross-origin guide")
	}
	// Cross-origin guide identity must be identical whether or not secret headers are set on provider.
	crossOriginNoCred := *crossOriginCfg
	crossOriginNoCred.Headers = map[string]string{"User-Agent": "Kankan/2.0"}
	if mergeMemberGuideIdentity(&crossOriginNoCred) != idCross {
		t.Fatalf("cross-origin guide identity unexpectedly depended on provider credential headers")
	}

	// 3. Differential oracle: parseXtreamLiveChannelCreds vs DetectURL over 500 tricky URLs.
	hosts := []string{"xt.example.test", "xt.example.test:8080", "xt.example.test:", "[::1]:8080", "user:pw@xt.example.test", "xt.example.test:bad"}
	prefixes := []string{"", "/panel", "/live", "/a/b", "/a/../b", "/a//b", "/a/./b"}
	users := []string{"alice", "live", "u%201", "u%2F2", "bob"}
	passes := []string{"pass1", "live", "p%3F2", "sec"}
	tails := []string{"123.ts", "456.m3u8", "get.php", "123.ts?token=abc", "get.php?username=a&password=b", "123.ts/", "123/extra", "123.ts#frag"}
	schemes := []string{"http://", "HTTP://", "https://", "HTTPS://", "rtmp://", "rtsp://"}
	for trial := range 500 {
		var raw string
		if trial%4 == 0 {
			raw = fmt.Sprintf("%s%s/streams/ch%d/index.m3u8?v=%d",
				schemes[rng.IntN(len(schemes))], hosts[rng.IntN(len(hosts))], trial, rng.IntN(100))
		} else {
			raw = fmt.Sprintf("%s%s%s/live/%s/%s/%s",
				schemes[rng.IntN(len(schemes))],
				hosts[rng.IntN(len(hosts))],
				prefixes[rng.IntN(len(prefixes))],
				users[rng.IntN(len(users))],
				passes[rng.IntN(len(passes))],
				tails[rng.IntN(len(tails))],
			)
		}
		if rng.IntN(5) == 0 {
			raw = "  " + raw + "\t"
		}
		gotU, gotP, gotOK := parseXtreamLiveChannelCreds(raw)
		det := DetectURL(raw)
		wantOK := det.Kind == URLKindXtreamChannel
		if gotOK != wantOK || (wantOK && (gotU != det.Username || gotP != det.Password)) {
			t.Fatalf("trial %d (%q): parseXtreamLiveChannelCreds=(%q,%q,%v) != DetectURL=(%q,%q,%v)",
				trial, raw, gotU, gotP, gotOK, det.Username, det.Password, wantOK)
		}
	}
}

func TestInvariantSnapshotChannelKeyMatchesRecomputeKey(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 1208))

	configTypes := []model.ConfigType{
		model.ConfigTypeRemote,
		model.ConfigTypeXtream,
		model.ConfigTypeStalker,
		model.ConfigTypeMerge,
	}
	headerSets := []map[string]string{
		nil,
		{"User-Agent": "CfgUA/1.0"},
		{"User-Agent": "", "Referer": "http://portal.example.com:8080/"},
		{"User-Agent": "CfgUA/2.0", "Referer": "", "Cookie": "sid=abc", "X-Custom": "1"},
		{"Authorization": "Bearer tok", "X-Token": "", "Accept": "*/*"},
	}
	rawHeaders := []string{
		"",
		"X-Ch: 1",
		"User-Agent: ChUA/1.0\nCookie: c=1",
		"User-Agent:\nReferer:",
		"X-Token=abc;flag",
	}

	for trial := range 200 {
		var cfg *model.Config
		if trial%10 != 0 {
			ct := configTypes[rng.IntN(len(configTypes))]
			cfg = &model.Config{
				ID:        fmt.Sprintf("cfg-%d", trial),
				Type:      ct,
				RemoteURL: "http://portal.example.com:8080",
				Username:  "user1",
				Password:  "00:1a:79:aa:bb:cc",
				Headers:   headerSets[rng.IntN(len(headerSets))],
			}
			if rng.IntN(4) == 0 {
				cfg.RemoteURL = ""
			}
		}

		ch := model.Channel{
			model.KeyName: fmt.Sprintf("Channel %d", rng.IntN(50)),
		}
		if rng.IntN(2) == 0 {
			ch[model.KeyURL] = "http://portal.example.com:8080/live/user1/pass/10.ts"
		} else {
			ch[model.KeyURL] = "https://thirdparty.example.net/live/10.m3u8"
		}
		if rng.IntN(3) == 0 {
			ch[model.KeyStalkerCmd] = "ffmpeg http://portal.example.com/ch/1"
			if rng.IntN(2) == 0 {
				ch[model.KeyStalkerPortal] = "http://portal.example.com:8080"
			}
			if rng.IntN(2) == 0 {
				ch[model.KeyStalkerMAC] = "00:1A:79:AA:BB:CC"
			}
		}
		if rng.IntN(4) == 0 {
			ch[model.KeyIsFusion] = "1"
			ch[model.KeyFusionVideo] = "http://portal.example.com:8080/v.m3u8"
			ch[model.KeyFusionAudio] = "http://portal.example.com:8080/a.m3u8"
		}
		if h := rawHeaders[rng.IntN(len(rawHeaders))]; h != "" {
			ch[model.KeyHTTPHeader] = h
		}
		if rng.IntN(3) == 0 {
			ch[model.KeyHTTPUserAgent] = "ChDirectUA"
		}
		if rng.IntN(4) == 0 {
			ch[model.KeyHTTPUserAgentLiteral] = "1"
		}
		if rng.IntN(3) == 0 {
			ch[model.KeyHTTPReferrer] = "https://ref.example.com/"
		}
		if rng.IntN(2) == 0 {
			ch[model.KeyChannelKey] = "stale-legacy-key"
		}
		if rng.IntN(2) == 0 {
			ch.SetSubChannels([]model.Channel{
				{model.KeyName: "Sub1", model.KeyURL: "http://sub.example.com/1.m3u8"},
			})
		}

		beforeClone := ch.Clone()
		sctx := NewMergeSourceContext(cfg)
		got := SnapshotChannelKeyWithSource(ch, cfg)
		gotCtx := SnapshotChannelKeyWithContext(ch, cfg, sctx)
		wantSnap := SnapshotChannelWithSource(ch, cfg)
		wantCtxSnap := SnapshotChannelWithContext(ch, cfg, sctx)
		want := wantSnap.RecomputeKey()
		if got != want || gotCtx != want {
			t.Fatalf("trial %d: SnapshotChannelKey=(%q, ctx=%q), want %q\nch=%v\ncfg=%+v", trial, got, gotCtx, want, ch, cfg)
		}
		if wantCtxSnap.RecomputeKey() != want {
			t.Fatalf("trial %d: SnapshotChannelWithContext key mismatch", trial)
		}
		// Must not mutate ch.
		if len(ch) != len(beforeClone) {
			t.Fatalf("trial %d: SnapshotChannelKeyWithSource mutated ch len %d -> %d", trial, len(beforeClone), len(ch))
		}
		for k, v := range beforeClone {
			if ch[k] != v {
				t.Fatalf("trial %d: SnapshotChannelKeyWithSource mutated ch[%q]: %q -> %q", trial, k, v, ch[k])
			}
		}
	}
}

// S4: Randomized HLS proxy rewriter differential oracle.
func TestInvariantHLSProxyRewriteSafety(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 404))
	origRe := regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_-])(URI|SERVER-URI)[ \t]*=`)

	// 1. 250-trial randomized differential oracle for hasHLSUnquotedURI and findHLSAttr.
	attrKeys := []string{"METHOD", "BANDWIDTH", "RESOLUTION", "URI", "uri", "SERVER-URI", "MYURI", "FOO-URI", "GROUP-ID", "CODECS", "NAME"}
	for trial := range 250 {
		numAttrs := 1 + rng.IntN(5)
		parts := make([]string, 0, numAttrs)
		for range numAttrs {
			k := attrKeys[rng.IntN(len(attrKeys))]
			var v string
			if rng.IntN(2) == 0 {
				v = fmt.Sprintf(`"val_%d,x=%d"`, rng.IntN(100), rng.IntN(10))
			} else {
				v = fmt.Sprintf("raw_%d", rng.IntN(100))
			}
			sep := "="
			if rng.IntN(4) == 0 {
				sep = " = "
			}
			parts = append(parts, k+sep+v)
		}
		s := strings.Join(parts, ",")
		if got, want := hasHLSUnquotedURI(s), origRe.MatchString(s); got != want {
			t.Fatalf("trial %d: hasHLSUnquotedURI(%q) = %v, want %v", trial, s, got, want)
		}
		parsed := ParseHLSAttrList(s)
		for k, want := range parsed {
			if got := findHLSAttr(s, k); got != want {
				t.Fatalf("trial %d: findHLSAttr(%q, %q) = %q, want %q", trial, s, k, got, want)
			}
		}
	}

	// 2. Randomized multi-tag HLS manifest rewrite & variable substitution oracle (100 trials).
	baseURL, _ := url.Parse("https://cdn.example.com/live/master/index.m3u8")
	for trial := range 100 {
		tokVal := fmt.Sprintf("t%d", rng.IntN(9999))
		var sb strings.Builder
		sb.WriteString("#EXTM3U\n")
		fmt.Fprintf(&sb, "#EXT-X-DEFINE:NAME=\"tok\",VALUE=\"%s\"\n", tokVal)
		fmt.Fprintf(&sb, "#EXT-X-KEY:METHOD=AES-128,URI=\"keys/k%d.key?t={$tok}\"\n", trial)
		fmt.Fprintf(&sb, "#EXT-X-MAP:URI=\"init_%d.mp4\"\n", trial)
		segs := 2 + rng.IntN(5)
		for s := range segs {
			fmt.Fprintf(&sb, "#EXTINF:4.0,\nseg_%d_%d.ts?t={$tok}\n", trial, s)
		}
		var seen []string
		rewritten, err := RewriteProxyHLSPlaylistWithVariablesBounded(sb.String(), baseURL, HLSVariables{}, MaxExpandedHLSPlaylistBytes, func(absURL, ext string, _ HLSVariables) string {
			seen = append(seen, absURL)
			return fmt.Sprintf("/proxy/%d%s", len(seen), ext)
		})
		if err != nil {
			t.Fatalf("trial %d: rewrite failed: %v", trial, err)
		}
		if len(seen) != segs+2 {
			t.Fatalf("trial %d: proxied %d URIs, want %d", trial, len(seen), segs+2)
		}
		for _, u := range seen {
			if !strings.HasPrefix(u, "https://cdn.example.com/live/master/") {
				t.Fatalf("trial %d: unresolved URI %q", trial, u)
			}
			if strings.Contains(u, "{$tok}") {
				t.Fatalf("trial %d: unexpanded variable in %q", trial, u)
			}
		}
		if strings.Contains(rewritten, "cdn.example.com") {
			t.Fatalf("trial %d: raw upstream host survived rewrite:\n%s", trial, rewritten)
		}
	}

	// 3. Disallowed schemes and forbidden control separators are rejected.
	badManifests := []string{
		"#EXTM3U\n#EXTINF:6,\nfile:///etc/passwd\n",
		"#EXTM3U\n#EXT-X-MAP:URI=unquoted.mp4\n",
		"#EXTM3U\n#EXTINF:6,\x00seg.ts\n",
		"#EXTM3U\n#EXTINF:6,\vseg.ts\n",
	}
	for _, m := range badManifests {
		_, err := RewriteProxyHLSPlaylistWithVariablesBounded(m, baseURL, HLSVariables{}, 0, func(absURL, ext string, _ HLSVariables) string {
			return "/hls/tok" + ext
		})
		if !errors.Is(err, ErrHLSDisallowedURI) {
			t.Errorf("manifest %q: err = %v, want ErrHLSDisallowedURI", m, err)
		}
	}
}

// S6: Randomized multi-epoch Stalker pagination / budget / incomplete FSM.
func TestInvariantStalkerBoundedPaginationMidExpiryRecovery(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 606))
	for trial := range 12 {
		ep1Total := 3 + rng.IntN(4) // 3..6 items in epoch 1
		ep2Total := 1 + rng.IntN(5) // 1..5 items in epoch 2 (may be shorter, equal, or longer!)
		expireOnPage := 2 + rng.IntN(max(1, ep1Total-1))

		var epoch atomic.Int32
		epoch.Store(1)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			action := q.Get("action")
			typ := q.Get("type")
			tok := q.Get("token")
			w.Header().Set("Content-Type", "application/json")

			switch {
			case typ == "stb" && action == "handshake":
				cur := epoch.Add(1)
				_, _ = fmt.Fprintf(w, `{"js":{"token":"tok-epoch-%d"}}`, cur)
			case typ == "stb" && action == "get_profile":
				_, _ = w.Write([]byte(`{"js":{"id":"1"}}`))
			case typ == "vod" && action == "get_categories":
				if tok == "tok-epoch-1" {
					_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"OldCat"}]}`))
				} else {
					_, _ = w.Write([]byte(`{"js":[{"id":"1","title":"NewCat"}]}`))
				}
			case typ == "vod" && action == "get_ordered_list":
				pNum, _ := strconv.Atoi(q.Get("p"))
				if tok == "tok-epoch-1" {
					if pNum >= expireOnPage {
						_, _ = w.Write([]byte(`{"js":"Authorization failed."}`))
						return
					}
					_, _ = fmt.Fprintf(w, `{"js":{"total_items":%d,"max_page_items":1,"data":[{"id":"1%02d","name":"Old %d","cmd":"/media/1%02d.mpg","category_id":"1"}]}}`,
						ep1Total, pNum, pNum, pNum)
					return
				}
				if pNum >= 1 && pNum <= ep2Total {
					_, _ = fmt.Fprintf(w, `{"js":{"total_items":%d,"max_page_items":1,"data":[{"id":"2%02d","name":"New %d","cmd":"/media/2%02d.mpg","category_id":"1"}]}}`,
						ep2Total, pNum, pNum, pNum)
				} else {
					_, _ = fmt.Fprintf(w, `{"js":{"total_items":%d,"max_page_items":1,"data":[]}}`, ep2Total)
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))

		client := &StalkerClient{
			PortalURL: srv.URL + "/portal.php",
			MAC:       "00:1A:79:11:22:33",
			Client:    srv.Client(),
		}
		client.SeedSession(srv.URL+"/portal.php", "tok-epoch-1")

		res, err := client.FetchVOD(context.Background())
		srv.Close()
		if err != nil {
			t.Fatalf("trial %d (ep1=%d ep2=%d expPage=%d): FetchVOD failed: %v", trial, ep1Total, ep2Total, expireOnPage, err)
		}
		if len(res.Items) != ep2Total {
			t.Fatalf("trial %d: got %d items, want %d (single-epoch Epoch 2)", trial, len(res.Items), ep2Total)
		}
		for i, ch := range res.Items {
			wantID := fmt.Sprintf("2%02d", i+1)
			if ch[model.KeyStreamID] != wantID {
				t.Fatalf("trial %d item %d: streamID=%q, want %q (cross-epoch stitch!)", trial, i, ch[model.KeyStreamID], wantID)
			}
			if ch.Group() != "NewCat" {
				t.Fatalf("trial %d item %d: group=%q, want NewCat", trial, i, ch.Group())
			}
		}
	}
}

// S5: Randomized Xtream numeric/float/exponent + season-0 + MediaID + portalLogoBaseURL.
func TestInvariant_XtreamNumericIDsFloatAndExponent(t *testing.T) {
	// 1. Live streams with float/exponent IDs.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "get_live_categories":
			_, _ = w.Write([]byte(`[{"category_id":7,"category_name":"Sports"},{"category_id":10000000000000000,"category_name":"BigCat"}]`))
		case "get_live_streams":
			_, _ = w.Write([]byte(`[{"num":1,"name":"Sports HD","stream_id":1000.0,"category_id":7e0},{"num":2,"name":"Big HD","stream_id":1e16,"category_id":1e16}]`))
		case "get_series_info":
			// Season "0" (Specials) MUST be preserved alongside Season "1".
			_, _ = w.Write([]byte(`{"seasons":[{"season_number":0,"name":"Specials"},{"season_number":1,"name":"S1"}],"episodes":{"0":[{"id":500.0,"episode_num":1,"title":"OVA","container_extension":"mp4"}],"1":[{"id":501,"episode_num":1,"title":"Ep1","container_extension":"mkv"}]}}`))
		default:
			_, _ = w.Write([]byte(`{"user_info":{"auth":1,"status":"Active"},"server_info":{"url":"` + r.Host + `"}}`))
		}
	}))
	defer srv.Close()

	client := &XtreamClient{
		ServerURL:    srv.URL,
		Username:     "u",
		Password:     "p",
		Client:       srv.Client(),
		OutputFormat: "m3u8",
	}
	res, err := client.FetchLive(context.Background())
	if err != nil {
		t.Fatalf("FetchLive failed: %v", err)
	}
	if len(res.Channels) != 2 {
		t.Fatalf("got %d channels, want 2", len(res.Channels))
	}
	if !strings.HasSuffix(res.Channels[0].URL(), "/1000.m3u8") || res.Channels[0].Group() != "Sports" {
		t.Fatalf("ch0 mismatch: url=%q group=%q", res.Channels[0].URL(), res.Channels[0].Group())
	}
	if !strings.HasSuffix(res.Channels[1].URL(), "/10000000000000000.m3u8") || res.Channels[1].Group() != "BigCat" {
		t.Fatalf("ch1 mismatch: url=%q group=%q", res.Channels[1].URL(), res.Channels[1].Group())
	}

	// 2. Season-0 preservation & deterministic MediaID stability.
	info, err := client.FetchSeriesInfo(context.Background(), "99")
	if err != nil {
		t.Fatalf("FetchSeriesInfo failed: %v", err)
	}
	if len(info.Seasons) != 2 || info.Seasons[0].SeasonNumber != 0 || info.Seasons[1].SeasonNumber != 1 {
		t.Fatalf("expected seasons [0, 1], got %+v", info.Seasons)
	}
	if len(info.Seasons[0].Episodes) != 1 || info.Seasons[0].Episodes[0].Channel[model.KeyStreamID] != "500" {
		t.Fatalf("season 0 episode mismatch: %+v", info.Seasons[0].Episodes)
	}
	mid1 := info.Seasons[0].Episodes[0].Channel[model.KeyMediaID]
	mid2 := xtreamMediaID("xtream-series", xtreamPanelMediaScope(srv.URL, "u"), "500")
	if mid1 == "" || mid1 != mid2 {
		t.Fatalf("MediaID instability: got %q, want %q", mid1, mid2)
	}

	// 3. portalLogoBaseURL resolution invariants (relative, root-relative, absolute, disallowed schemes).
	base, ok := portalLogoBaseURL("https://portal.example.test:8443/stalker_portal/c/")
	if !ok {
		t.Fatal("portalLogoBaseURL failed on valid HTTPS URL")
	}
	logoCases := []struct {
		raw  string
		want string
	}{
		{"logos/ch1.png", "https://portal.example.test:8443/stalker_portal/c/logos/ch1.png"},
		{"/img/ch2.png", "https://portal.example.test:8443/img/ch2.png"},
		{"https://cdn.example.net/ch3.png", "https://cdn.example.net/ch3.png"},
		{"file:///etc/passwd", ""},
		{"javascript:alert(1)", ""},
	}
	for _, tc := range logoCases {
		if got := resolvePortalLogoURLWithBase(base, ok, tc.raw); got != tc.want {
			t.Fatalf("resolvePortalLogoURLWithBase(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

// S8: HTTP partial Content-Range parser oracle & DoWithBodyIdle EOF/idle behavior.
func TestInvariantHTTPPartialContentRangeAndBodyIdleEOF(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 808))

	// 1. Randomized valid & invalid RFC 9110 Content-Range values.
	for trial := range 200 {
		start := uint64(rng.IntN(1_000_000))
		length := uint64(1 + rng.IntN(65536))
		end := start + length - 1
		total := end + 1 + uint64(rng.IntN(10000))
		hdr := fmt.Sprintf("bytes %d-%d/%d", start, end, total)
		gs, ge, gSpan, gTot, gHasTot, ok := parseContentRange([]string{hdr})
		if !ok || gs != start || ge != end || gSpan != int64(length) || !gHasTot || gTot != total {
			t.Fatalf("trial %d: parseContentRange(%q) = (%d,%d,%d,%d,%v,%v)", trial, hdr, gs, ge, gSpan, gTot, gHasTot, ok)
		}
		// Unknown total ("/*") must parse with hasTotal=false.
		hdrStar := fmt.Sprintf("bytes %d-%d/*", start, end)
		gs2, ge2, gSpan2, _, gHasTot2, ok2 := parseContentRange([]string{hdrStar})
		if !ok2 || gs2 != start || ge2 != end || gSpan2 != int64(length) || gHasTot2 {
			t.Fatalf("trial %d: parseContentRange(%q) failed", trial, hdrStar)
		}
	}
	// Invalid/ambiguous Content-Range headers must be rejected.
	for _, bad := range [][]string{
		nil,
		{""},
		{"bytes 0-10/20", "bytes 0-10/20"}, // repeated header
		{"bytes 10-5/20"},                  // inverted
		{"bytes 0-20/20"},                  // end >= total
		{"bytes */20"},                     // unsatisfied range
		{"items 0-10/20"},                  // non-bytes unit
		{"bytes -1-10/20"},
		{"bytes 0-18446744073709551615/*"}, // span overflows int64
	} {
		if _, _, _, _, _, ok := parseContentRange(bad); ok {
			t.Fatalf("parseContentRange(%v) unexpectedly succeeded", bad)
		}
	}

	// 2. DoWithBodyIdle: clean full read reaches EOF cleanly, and stalled body aborts promptly on idle timeout.
	payload := bytes.Repeat([]byte("chunk-data-0123456789"), 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stall" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("head"))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	reqOK, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/ok", nil)
	respOK, err := DoWithBodyIdle(srv.Client(), reqOK, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("DoWithBodyIdle(/ok) failed: %v", err)
	}
	gotBody, err := io.ReadAll(respOK.Body)
	_ = respOK.Body.Close()
	if err != nil || !bytes.Equal(gotBody, payload) {
		t.Fatalf("DoWithBodyIdle(/ok) read mismatch: err=%v len=%d want %d", err, len(gotBody), len(payload))
	}

	reqStall, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/stall", nil)
	start := time.Now()
	respStall, err := DoWithBodyIdle(srv.Client(), reqStall, 80*time.Millisecond)
	if err != nil {
		t.Fatalf("DoWithBodyIdle(/stall) header failed: %v", err)
	}
	_, readErr := io.ReadAll(respStall.Body)
	_ = respStall.Body.Close()
	if readErr == nil {
		t.Fatal("DoWithBodyIdle(/stall) expected idle timeout error, got nil")
	}
	if elapsed := time.Since(start); elapsed > 1*time.Second {
		t.Fatalf("DoWithBodyIdle(/stall) took too long: %v", elapsed)
	}
}
