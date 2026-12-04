package source

import (
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"

	"binggantv/internal/model"
)

func propSrcRandAlphaNum(rng *rand.Rand, n int) string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	var b strings.Builder
	b.Grow(n)
	for range n {
		b.WriteByte(chars[rng.IntN(len(chars))])
	}
	return b.String()
}

func propSrcRandomizeCase(rng *rand.Rand, s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' && rng.IntN(2) == 0 {
			c -= 'a' - 'A'
		} else if c >= 'A' && c <= 'Z' && rng.IntN(2) == 0 {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

func TestPropOriginScopedCredentialAndRefererNonLeakage(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0x20261204, 0x77665544))

	credHeaderNames := []string{
		"Authorization", "Proxy-Authorization", "Cookie", "Referer",
		"X-API-Key", "X-Auth-Token", "X-Portal-Secret",
	}

	makePortalURL := func(scheme, host, port string) string {
		if port == "" {
			return fmt.Sprintf("%s://%s/portal/c/", scheme, host)
		}
		return fmt.Sprintf("%s://%s:%s/portal/c/", scheme, host, port)
	}

	for iter := range iterations {
		portalScheme := "https"
		defPort := "443"
		altScheme := "http"
		if rng.IntN(2) == 0 {
			portalScheme = "http"
			defPort = "80"
			altScheme = "https"
		}
		portalHost := fmt.Sprintf("portal-%d.example.test", rng.IntN(50))
		portalPort := ""
		if rng.IntN(2) == 0 {
			portalPort = fmt.Sprintf("%d", 8000+rng.IntN(1000))
		}
		portalURL := makePortalURL(portalScheme, portalHost, portalPort)
		portalOrigin := CanonicalOrigin(portalURL)
		if portalOrigin == "" {
			t.Fatalf("iter %d: empty CanonicalOrigin(%q)", iter, portalURL)
		}

		// Build portal headers with multiple credentials + Referer + safe headers.
		secretAuth := "Bearer secret_" + propSrcRandAlphaNum(rng, 12)
		secretCookie := "sid=" + propSrcRandAlphaNum(rng, 12)
		secretRef := portalURL + "player?tok=" + propSrcRandAlphaNum(rng, 8)
		secretCustom := "key_" + propSrcRandAlphaNum(rng, 10)
		safeUA := "KanKanProp/" + propSrcRandAlphaNum(rng, 5)
		safeAccept := "video/mp2t, */*"

		rawHeaders := map[string]string{
			propSrcRandomizeCase(rng, "Authorization"): secretAuth,
			propSrcRandomizeCase(rng, "Cookie"):        secretCookie,
			propSrcRandomizeCase(rng, "Referer"):       secretRef,
			propSrcRandomizeCase(rng, "User-Agent"):    safeUA,
			propSrcRandomizeCase(rng, "Accept"):        safeAccept,
		}
		extraCred := credHeaderNames[rng.IntN(len(credHeaderNames))]
		if !strings.EqualFold(extraCred, "Authorization") && !strings.EqualFold(extraCred, "Cookie") && !strings.EqualFold(extraCred, "Referer") {
			rawHeaders[propSrcRandomizeCase(rng, extraCred)] = secretCustom
		}

		// 1. safeOnlyMergeSourceHeaders must strip every credential header and Referer while keeping safe headers.
		tmpCfg := &model.Config{Type: model.ConfigTypeStalker, RemoteURL: portalURL, Headers: rawHeaders}
		prep := newMergeSourceHeaders(tmpCfg)
		safe := safeOnlyMergeSourceHeaders(prep)
		if safe == nil {
			t.Fatalf("iter %d: safeOnlyMergeSourceHeaders unexpectedly nil when safe headers exist", iter)
		}
		if safe.referer != "" || safe.clearReferer {
			t.Fatalf("iter %d: safeOnlyMergeSourceHeaders retained referer=%q clear=%v", iter, safe.referer, safe.clearReferer)
		}
		if safe.userAgent != safeUA {
			t.Fatalf("iter %d: safeOnlyMergeSourceHeaders dropped User-Agent: got %q want %q", iter, safe.userAgent, safeUA)
		}
		for k := range safe.headers {
			if IsCredentialHeader(k) {
				t.Fatalf("iter %d: safeOnlyMergeSourceHeaders leaked credential header %q", iter, k)
			}
		}
		for k := range ParseCustomHeaders(safe.formatted) {
			if IsCredentialHeader(k) {
				t.Fatalf("iter %d: safeOnlyMergeSourceHeaders formatted leaked credential header %q", iter, k)
			}
		}

		// Construct a same-origin URL (using case/default-port variation) and a cross-origin URL.
		samePortPart := ""
		if portalPort != "" {
			samePortPart = ":" + portalPort
		} else if rng.IntN(2) == 0 {
			samePortPart = ":" + defPort
		}
		sameURL := fmt.Sprintf("%s://%s%s/live/%d.m3u8",
			propSrcRandomizeCase(rng, portalScheme), propSrcRandomizeCase(rng, portalHost), samePortPart, iter)

		var crossURL string
		switch rng.IntN(4) {
		case 0: // different host
			crossURL = fmt.Sprintf("%s://cdn-%d.other.test%s/live/%d.m3u8", portalScheme, rng.IntN(50), samePortPart, iter)
		case 1: // different scheme
			crossURL = fmt.Sprintf("%s://%s%s/live/%d.m3u8", altScheme, portalHost, samePortPart, iter)
		case 2: // different port
			crossURL = fmt.Sprintf("%s://%s:%d/live/%d.m3u8", portalScheme, portalHost, 9500+rng.IntN(400), iter)
		default: // non-HTTP scheme
			crossURL = fmt.Sprintf("rtsp://%s/live/%d", portalHost, iter)
		}

		// 2. allRouteTargetsMatchOrigin checks across primary, fusion-video, fusion-audio.
		if allRouteTargetsMatchOrigin(model.Channel{}, portalOrigin) {
			t.Fatalf("iter %d: empty channel matched origin %q", iter, portalOrigin)
		}
		if allRouteTargetsMatchOrigin(model.Channel{model.KeyURL: sameURL}, "") {
			t.Fatalf("iter %d: empty portalOrigin matched channel", iter)
		}

		// Build a channel with at least one cross-origin target in primary / fusion-video / fusion-audio.
		crossCh := model.Channel{model.KeyName: "CrossRoute"}
		switch rng.IntN(5) {
		case 0: // cross-origin primary only
			crossCh[model.KeyURL] = crossURL
		case 1: // same-origin primary + cross-origin fusion video
			crossCh[model.KeyURL] = sameURL
			crossCh[model.KeyFusionVideo] = crossURL
		case 2: // same-origin primary + cross-origin fusion audio
			crossCh[model.KeyURL] = sameURL
			crossCh[model.KeyFusionAudio] = crossURL
		case 3: // split fusion: same video + cross audio
			crossCh[model.KeyFusionVideo] = sameURL
			crossCh[model.KeyFusionAudio] = crossURL
		default: // split fusion: cross video + same audio
			crossCh[model.KeyFusionVideo] = crossURL
			crossCh[model.KeyFusionAudio] = sameURL
		}
		if allRouteTargetsMatchOrigin(crossCh, portalOrigin) {
			t.Fatalf("iter %d: cross-origin channel %+v falsely matched origin %q", iter, crossCh, portalOrigin)
		}

		sameCh := model.Channel{model.KeyName: "SameRoute"}
		switch rng.IntN(3) {
		case 0:
			sameCh[model.KeyURL] = sameURL
		case 1:
			sameCh[model.KeyFusionVideo] = sameURL
			sameCh[model.KeyFusionAudio] = sameURL
		default:
			sameCh[model.KeyURL] = sameURL
			sameCh[model.KeyFusionVideo] = sameURL
			sameCh[model.KeyFusionAudio] = sameURL
		}
		if !allRouteTargetsMatchOrigin(sameCh, portalOrigin) {
			t.Fatalf("iter %d: same-origin channel %+v failed to match origin %q", iter, sameCh, portalOrigin)
		}

		// 3. materializeSourceContextWithHeaders for both Xtream and Stalker (direct route):
		// cross-origin routes MUST NEVER receive portal Referer/Authorization/Cookie/other credentials.
		for _, cfgType := range []model.ConfigType{model.ConfigTypeXtream, model.ConfigTypeStalker} {
			src := &model.Config{
				ID:        "src",
				Type:      cfgType,
				RemoteURL: portalURL,
				Headers:   rawHeaders,
			}
			// Test empty/malformed portal URL fail-closed on 10% of iterations.
			if iter%10 == 0 {
				src.RemoteURL = ""
			}
			srcPrep := newMergeSourceHeaders(src)

			// For Xtream, also test a channel that already carried portal credentials before materialization.
			inCross := crossCh.Clone()
			if cfgType == model.ConfigTypeXtream && rng.IntN(2) == 0 {
				inCross[model.KeyHTTPReferrer] = secretRef
				inCross[model.KeyHTTPHeader] = "Authorization: " + secretAuth + "\nCookie: " + secretCookie + "\nAccept: " + safeAccept
			}

			outCross := materializeSourceContextWithHeaders(inCross, src, srcPrep)
			if outCross[model.KeyHTTPReferrer] != "" {
				t.Fatalf("iter %d (%s): cross-origin route leaked Referer %q", iter, cfgType, outCross[model.KeyHTTPReferrer])
			}
			hdrs := ParseCustomHeaders(outCross[model.KeyHTTPHeader])
			for k, v := range hdrs {
				if IsCredentialHeader(k) {
					t.Fatalf("iter %d (%s): cross-origin route leaked credential header %q=%q", iter, cfgType, k, v)
				}
			}
			for _, secret := range []string{secretAuth, secretCookie, secretRef, secretCustom} {
				if strings.Contains(outCross[model.KeyHTTPHeader], secret) || strings.Contains(outCross[model.KeyHTTPReferrer], secret) {
					t.Fatalf("iter %d (%s): cross-origin route leaked secret %q", iter, cfgType, secret)
				}
			}
			// Safe User-Agent must still be inherited!
			if outCross[model.KeyHTTPUserAgent] != safeUA {
				t.Fatalf("iter %d (%s): cross-origin route dropped safe User-Agent: got %q want %q",
					iter, cfgType, outCross[model.KeyHTTPUserAgent], safeUA)
			}

			// Non-vacuousness: same-origin route with valid portalURL DOES inherit portal Referer & credentials.
			if src.RemoteURL != "" {
				outSame := materializeSourceContextWithHeaders(sameCh.Clone(), src, srcPrep)
				if outSame[model.KeyHTTPReferrer] != secretRef {
					t.Fatalf("iter %d (%s): same-origin route did not inherit Referer: got %q want %q",
						iter, cfgType, outSame[model.KeyHTTPReferrer], secretRef)
				}
				sameHdrs := ParseCustomHeaders(outSame[model.KeyHTTPHeader])
				foundAuth := false
				for k, v := range sameHdrs {
					if strings.EqualFold(k, "Authorization") && v == secretAuth {
						foundAuth = true
					}
				}
				if !foundAuth {
					t.Fatalf("iter %d (%s): same-origin route did not inherit Authorization: %+v", iter, cfgType, sameHdrs)
				}
			}
		}
	}
}

func TestPropPortalLogoBaseURL(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0xabcdef12, 0x34567890))

	escapedPaths := []string{
		"/c/",
		"/v2/catalog//",
		"/my%20portal/dir%2Fsub/",
		"/xtream/a%2Bb//icons/",
		"/player_api.php",
		"/",
		"",
	}

	for iter := range iterations {
		user := "u" + propSrcRandAlphaNum(rng, 6)
		pass := "p" + propSrcRandAlphaNum(rng, 8)
		qSecret := "qsec" + propSrcRandAlphaNum(rng, 8)
		fSecret := "fsec" + propSrcRandAlphaNum(rng, 8)
		escapedPath := escapedPaths[rng.IntN(len(escapedPaths))]

		var raw string
		expectBracketedIPv6 := false
		switch rng.IntN(5) {
		case 0: // Full HTTP(S) with userinfo, escaped path, query, fragment.
			scheme := "http"
			if rng.IntN(2) == 0 {
				scheme = "https"
			}
			raw = fmt.Sprintf("%s://%s:%s@portal%d.example.test:8080%s?username=%s&password=%s#%s",
				scheme, user, pass, iter, escapedPath, user, qSecret, fSecret)
		case 1: // Scheme-less host/path with query & fragment.
			raw = fmt.Sprintf("portal%d.example.test%s?key=%s#%s", iter, escapedPath, qSecret, fSecret)
		case 2: // Bare IPv6 address (must be bracketed).
			expectBracketedIPv6 = true
			ipv6 := fmt.Sprintf("2001:db8:%x::%x", rng.IntN(0xffff), 1+rng.IntN(0xfffe))
			if rng.IntN(2) == 0 {
				raw = fmt.Sprintf("http://%s%s?tok=%s#%s", ipv6, escapedPath, qSecret, fSecret)
			} else {
				raw = fmt.Sprintf("%s%s?tok=%s#%s", ipv6, escapedPath, qSecret, fSecret)
			}
		case 3: // Bracketed IPv6 with port and userinfo.
			expectBracketedIPv6 = true
			ipv6 := fmt.Sprintf("2001:db8:%x::%x", rng.IntN(0xffff), 1+rng.IntN(0xfffe))
			raw = fmt.Sprintf("https://%s:%s@[%s]:8443%s?tok=%s#%s", user, pass, ipv6, escapedPath, qSecret, fSecret)
		default: // IPv4 with bare "?" ForceQuery and fragment.
			raw = fmt.Sprintf("http://%s@192.0.2.%d%s?#%s", user, 1+rng.IntN(250), escapedPath, fSecret)
		}

		u, ok := portalLogoBaseURL(raw)
		if !ok || u == nil {
			t.Fatalf("iter %d: portalLogoBaseURL(%q) failed", iter, raw)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			t.Fatalf("iter %d: unexpected scheme %q for %q", iter, u.Scheme, raw)
		}
		if u.User != nil {
			t.Fatalf("iter %d: userinfo leaked: %v in %q", iter, u.User, u.String())
		}
		if u.RawQuery != "" || u.ForceQuery {
			t.Fatalf("iter %d: query leaked: raw=%q force=%v in %q", iter, u.RawQuery, u.ForceQuery, u.String())
		}
		if u.Fragment != "" || u.RawFragment != "" {
			t.Fatalf("iter %d: fragment leaked: frag=%q raw=%q in %q", iter, u.Fragment, u.RawFragment, u.String())
		}
		rendered := u.String()
		for _, leaked := range []string{pass, qSecret, fSecret} {
			if strings.Contains(rendered, leaked) {
				t.Fatalf("iter %d: secret %q leaked into %q", iter, leaked, rendered)
			}
		}
		if expectBracketedIPv6 && !strings.HasPrefix(u.Host, "[") {
			t.Fatalf("iter %d: bare IPv6 not bracketed: Host=%q from %q", iter, u.Host, raw)
		}
		if u.EscapedPath() != escapedPath {
			t.Fatalf("iter %d: escaped path altered: got %q want %q (from %q)", iter, u.EscapedPath(), escapedPath, raw)
		}
		// Idempotence.
		u2, ok2 := portalLogoBaseURL(rendered)
		if !ok2 || u2.String() != rendered {
			t.Fatalf("iter %d: not idempotent: %q -> %q (ok=%v)", iter, rendered, u2, ok2)
		}

		// Also verify ResolveReference on a relative logo never leaks userinfo/query/fragment.
		rel, _ := url.Parse("icons/logo.png")
		resolved := u.ResolveReference(rel)
		if resolved.User != nil || resolved.RawQuery != "" || resolved.Fragment != "" {
			t.Fatalf("iter %d: resolved relative logo carried secret components: %q", iter, resolved.String())
		}
	}

	// Invalid portal addresses must be rejected.
	for _, invalid := range []string{"", "   ", "ftp://portal.test/c", "javascript:alert(1)", "http://portal.test:99999/c", "http://portal.test:/c", "://missing"} {
		if u, ok := portalLogoBaseURL(invalid); ok || u != nil {
			t.Fatalf("invalid portal URL %q unexpectedly accepted as %q", invalid, u)
		}
	}
}

func TestPropParseXtreamSeasonNumber(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0x0f0e0d0c, 0x0b0a0908))

	// Explicit season 0 check (number & string).
	for _, rawJSON := range []string{`0`, `"0"`, `" 0 "`, `"00"`} {
		n, ok := parseXtreamSeasonNumber(ojson.Parse(rawJSON))
		if !ok || n != 0 {
			t.Fatalf("parseXtreamSeasonNumber(%s) = (%d, %v), want (0, true)", rawJSON, n, ok)
		}
	}

	for iter := range iterations {
		// 1. All non-negative ints (including 0) as JSON number and JSON string must be accepted.
		val := rng.IntN(1_000_000)
		if iter == 0 {
			val = 0
		}
		numRes := ojson.Parse(fmt.Sprintf("%d", val))
		if got, ok := parseXtreamSeasonNumber(numRes); !ok || got != val {
			t.Fatalf("iter %d: number %d got (%d, %v)", iter, val, got, ok)
		}
		strRes := ojson.Parse(fmt.Sprintf(`" %d "`, val))
		if got, ok := parseXtreamSeasonNumber(strRes); !ok || got != val {
			t.Fatalf("iter %d: string %q got (%d, %v)", iter, fmt.Sprintf(" %d ", val), got, ok)
		}

		// 2. Negative ints as JSON number and JSON string must be rejected.
		neg := -(1 + rng.IntN(1_000_000))
		if got, ok := parseXtreamSeasonNumber(ojson.Parse(fmt.Sprintf("%d", neg))); ok || got != 0 {
			t.Fatalf("iter %d: negative number %d unexpectedly accepted as (%d, %v)", iter, neg, got, ok)
		}
		if got, ok := parseXtreamSeasonNumber(ojson.Parse(fmt.Sprintf(`"%d"`, neg))); ok || got != 0 {
			t.Fatalf("iter %d: negative string %d unexpectedly accepted as (%d, %v)", iter, neg, got, ok)
		}

		// 3. Non-integer / non-numeric JSON values must be rejected.
		var badJSON string
		switch rng.IntN(8) {
		case 0:
			badJSON = fmt.Sprintf("%d.%d", rng.IntN(100), 1+rng.IntN(99))
		case 1:
			badJSON = fmt.Sprintf(`"%d.%d"`, rng.IntN(100), 1+rng.IntN(99))
		case 2:
			badJSON = fmt.Sprintf(`"Season %d"`, rng.IntN(100))
		case 3:
			badJSON = `""`
		case 4:
			badJSON = `"   "`
		case 5:
			badJSON = `null`
		case 6:
			badJSON = `true`
		default:
			badJSON = fmt.Sprintf(`"%da"`, rng.IntN(100))
		}
		if got, ok := parseXtreamSeasonNumber(ojson.Parse(badJSON)); ok || got != 0 {
			t.Fatalf("iter %d: non-numeric %s unexpectedly accepted as (%d, %v)", iter, badJSON, got, ok)
		}
	}
}

func TestPropMergedEPGAuthIdentityIsolation(t *testing.T) {
	const iterations = 500
	rng := rand.New(rand.NewPCG(0x55aa55aa, 0xaa55aa55))

	headerNames := []string{
		"Authorization", "Cookie", "X-API-Key", "X-Custom-Token",
		"User-Agent", "Accept-Language", "Host", "X-Tenant-ID",
	}

	// Part A: canonicalEPGHeadersFingerprint permutation & casing invariance + distinctness.
	t.Run("HeadersFingerprintPermutationAndDistinctness", func(t *testing.T) {
		for iter := range iterations {
			kCount := 1 + rng.IntN(len(headerNames))
			perm := rng.Perm(len(headerNames))[:kCount]

			h1 := make(map[string]string, kCount)
			h2 := make(map[string]string, kCount)
			for _, idx := range perm {
				name := headerNames[idx]
				val := "val-" + propSrcRandAlphaNum(rng, 8)
				if name == "Host" {
					val = fmt.Sprintf("epg%d.example.test", rng.IntN(100))
				}
				h1[propSrcRandomizeCase(rng, name)] = val
				// Second map uses different casing and optional surrounding whitespace.
				h2[" "+propSrcRandomizeCase(rng, name)+" "] = " " + val + " "
			}

			fp1 := canonicalEPGHeadersFingerprint(h1)
			fp2 := canonicalEPGHeadersFingerprint(h2)
			if fp1 == "" || fp1 != fp2 {
				t.Fatalf("iter %d: casing/order permutation changed fingerprint:\nh1=%v -> %q\nh2=%v -> %q",
					iter, h1, fp1, h2, fp2)
			}

			// Mutating one valid header's value MUST produce a distinct fingerprint.
			hMut := make(map[string]string, len(h1))
			for k, v := range h1 {
				hMut[k] = v
			}
			firstKey := propSrcRandomizeCase(rng, headerNames[perm[0]])
			// Delete matching key case-insensitively and insert mutated value.
			for k := range hMut {
				if strings.EqualFold(k, firstKey) {
					delete(hMut, k)
				}
			}
			mutVal := "different-" + propSrcRandAlphaNum(rng, 10)
			if strings.EqualFold(firstKey, "Host") {
				mutVal = "other-host.example.test"
			}
			hMut[firstKey] = mutVal
			fpMut := canonicalEPGHeadersFingerprint(hMut)
			if fpMut == fp1 {
				t.Fatalf("iter %d: mutated header %q produced colliding fingerprint", iter, firstKey)
			}

			// Adding blocked/invalid headers must NOT alter the fingerprint.
			hWithNoise := make(map[string]string, len(h1)+3)
			for k, v := range h1 {
				hWithNoise[k] = v
			}
			hWithNoise["Content-Length"] = "12345"
			hWithNoise["Connection"] = "keep-alive"
			hWithNoise["Bad\r\nHeader"] = "ignored"
			if fpNoise := canonicalEPGHeadersFingerprint(hWithNoise); fpNoise != fp1 {
				t.Fatalf("iter %d: blocked/invalid headers perturbed fingerprint", iter)
			}
		}
	})

	// Part B: mergeMemberGuideIdentity isolation across auth headers, proxy, credentials, and casing permutations.
	t.Run("MemberGuideIdentityIsolation", func(t *testing.T) {
		for iter := range iterations {
			origin := fmt.Sprintf("https://epg-%d.example.test", rng.IntN(40))
			epgURL := origin + "/xmltv.xml"
			tvgURL := origin + "/extra-guide.xml"

			tokA := "Bearer " + propSrcRandAlphaNum(rng, 12)
			tokB := "Bearer " + propSrcRandAlphaNum(rng, 12)
			for tokB == tokA {
				tokB = "Bearer " + propSrcRandAlphaNum(rng, 12)
			}
			cookieA := "sess=" + propSrcRandAlphaNum(rng, 10)

			baseCfg := func(auth, cookie, proxyID string, direct bool) *model.Config {
				cfg := &model.Config{
					ID:        "cfg",
					Type:      model.ConfigTypeRemote,
					RemoteURL: origin + "/playlist.m3u",
					EPGURL:    epgURL,
					URLTvgs:   []string{tvgURL},
					ProxyID:   proxyID,
					Headers: map[string]string{
						"Authorization": auth,
						"Cookie":        cookie,
						"User-Agent":    "KanKan/1.0",
					},
				}
				if direct {
					cfg.SetDirectProxy(true)
				}
				return cfg
			}

			idA := mergeMemberGuideIdentity(baseCfg(tokA, cookieA, "", false))
			if idA == "" {
				t.Fatalf("iter %d: expected non-empty guide identity", iter)
			}

			// 1. Header casing/order permutation -> identical identity.
			cfgPerm := baseCfg(tokA, cookieA, "", false)
			cfgPerm.Headers = map[string]string{
				propSrcRandomizeCase(rng, "User-Agent"):    "KanKan/1.0",
				propSrcRandomizeCase(rng, "Cookie"):        cookieA,
				propSrcRandomizeCase(rng, "Authorization"): tokA,
			}
			if idPerm := mergeMemberGuideIdentity(cfgPerm); idPerm != idA {
				t.Fatalf("iter %d: header casing/order changed mergeMemberGuideIdentity", iter)
			}

			// 2. Differing same-origin auth header -> distinct identity.
			idDiffAuth := mergeMemberGuideIdentity(baseCfg(tokB, cookieA, "", false))
			if idDiffAuth == idA {
				t.Fatalf("iter %d: differing Authorization collapsed into same guide identity", iter)
			}

			// 3. Differing proxy policy (default vs proxyID vs direct) -> all mutually distinct.
			idProxy1 := mergeMemberGuideIdentity(baseCfg(tokA, cookieA, "proxy-a", false))
			idProxy2 := mergeMemberGuideIdentity(baseCfg(tokA, cookieA, "proxy-b", false))
			idDirect := mergeMemberGuideIdentity(baseCfg(tokA, cookieA, "", true))
			if idProxy1 == idA || idProxy2 == idA || idDirect == idA || idProxy1 == idProxy2 || idProxy1 == idDirect || idProxy2 == idDirect {
				t.Fatalf("iter %d: differing proxy policies collided in mergeMemberGuideIdentity", iter)
			}

			// 4. Differing embedded URL credentials on same guide path -> distinct identity.
			cfgCredA := &model.Config{
				Type:   model.ConfigTypeRemote,
				EPGURL: fmt.Sprintf("https://userA:%s@epg.example.test/xmltv.xml", propSrcRandAlphaNum(rng, 8)),
			}
			cfgCredB := &model.Config{
				Type:   model.ConfigTypeRemote,
				EPGURL: fmt.Sprintf("https://userB:%s@epg.example.test/xmltv.xml", propSrcRandAlphaNum(rng, 8)),
			}
			if mergeMemberGuideIdentity(cfgCredA) == mergeMemberGuideIdentity(cfgCredB) {
				t.Fatalf("iter %d: differing URL credentials collapsed into same guide identity", iter)
			}

			// 5. Stalker without explicit User-Agent vs Remote without explicit User-Agent -> distinct identity.
			stalkerNoUA := &model.Config{
				Type:   model.ConfigTypeStalker,
				EPGURL: epgURL,
			}
			remoteNoUA := &model.Config{
				Type:   model.ConfigTypeRemote,
				EPGURL: epgURL,
			}
			if mergeMemberGuideIdentity(stalkerNoUA) == mergeMemberGuideIdentity(remoteNoUA) {
				t.Fatalf("iter %d: Stalker (no global UA) collided with Remote on same EPGURL", iter)
			}
		}
	})
}
