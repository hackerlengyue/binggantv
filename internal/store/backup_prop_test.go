package store

import (
	"fmt"
	"math/rand/v2"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/model"
	"binggantv/internal/source"
)

func sumChannelTreePostNorm(ch model.Channel) (count, bytes int, err error) {
	if rawSubs := strings.TrimSpace(ch[model.KeySubChannels]); rawSubs != "" {
		var subs []model.Channel
		if err := json.Unmarshal([]byte(rawSubs), &subs); err != nil {
			return 0, 0, err
		}
		for _, sub := range subs {
			sc, sb, err := sumChannelTreePostNorm(sub)
			if err != nil {
				return 0, 0, err
			}
			count += sc
			bytes += sb
		}
	}
	return count + 1, bytes + channelSnapshotBytes(ch), nil
}

func TestPropBackupChannelBudgetParity(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xba0c0b0d, 0x7a8b9c))

	makeRandomChannel := func(id int, depth int) model.Channel {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("Ch %d", id),
			model.KeyURL:        fmt.Sprintf("https://media%d.example.test/live/%d.m3u8", id%7, id),
			model.KeyGroupTitle: fmt.Sprintf("Group-%d", rng.IntN(5)),
		}
		if rng.IntN(2) == 0 {
			ch[model.KeyTvgLogo] = fmt.Sprintf("https://img.example.test/logo/%d.png", id)
		}
		if rng.IntN(3) == 0 {
			ch[model.KeyVODPlot] = strings.Repeat("p", 1+rng.IntN(256))
		}
		if rng.IntN(3) == 0 {
			ch[model.KeyHTTPUserAgent] = fmt.Sprintf("Player/%d.0", 1+rng.IntN(5))
		}
		if depth < 2 && rng.IntN(4) == 0 {
			nSubs := 1 + rng.IntN(3)
			subs := make([]model.Channel, nSubs)
			for i := range nSubs {
				subs[i] = model.Channel{
					model.KeyName: fmt.Sprintf("Sub %d-%d", id, i),
					model.KeyURL:  fmt.Sprintf("https://backup%d.example.test/s/%d/%d.m3u8", i, id, i),
				}
				if depth == 0 && rng.IntN(3) == 0 {
					nested := []model.Channel{{
						model.KeyName: fmt.Sprintf("Nested %d-%d", id, i),
						model.KeyURL:  fmt.Sprintf("https://nested.example.test/%d/%d.ts", id, i),
					}}
					rawNested, _ := json.Marshal(nested)
					subs[i][model.KeySubChannels] = string(rawNested)
				}
			}
			rawSubs, _ := json.Marshal(subs)
			ch[model.KeySubChannels] = string(rawSubs)
		}
		return ch
	}

	// 1. 200 random batches: exact parity between import budget accounting
	// (validateBackupChannel + post-NormalizeDefaults delta), export budget
	// accounting (prepareExportChannel), and exact post-normalization sums.
	for trial := range 200 {
		numConfigs := 1 + rng.IntN(3)
		numFavs := rng.IntN(6)
		numRecents := rng.IntN(6)

		importBudget := &backupChannelBudget{}
		exportBudget := &backupChannelBudget{}
		exactCount := 0
		exactBytes := 0

		for ci := range numConfigs {
			nCh := 1 + rng.IntN(10)
			channels := make([]model.Channel, nCh)
			for j := range nCh {
				channels[j] = makeRandomChannel(trial*100+ci*20+j, 0)
			}
			cfg := &model.Config{
				ID:        fmt.Sprintf("cfg-%d-%d", trial, ci),
				Title:     fmt.Sprintf("Playlist %d", ci),
				Type:      model.ConfigTypeRemote,
				RemoteURL: "https://source.example.test/list.m3u",
				Channels:  channels,
			}
			if rng.IntN(2) == 0 {
				cfg.LastPlay = makeRandomChannel(trial*100+ci*20+99, 1)
			}

			// Simulate parseAndValidateBackup import charging:
			preNormTotal := 0
			for j := range cfg.Channels {
				if err := validateBackupChannel(cfg.Channels[j], false, importBudget, 0); err != nil {
					t.Fatalf("trial %d cfg %d ch %d validate failed: %v", trial, ci, j, err)
				}
				preNormTotal += channelSnapshotBytes(cfg.Channels[j])
			}
			if len(cfg.LastPlay) != 0 {
				if err := validateBackupChannel(cfg.LastPlay, false, importBudget, 0); err != nil {
					t.Fatalf("trial %d cfg %d lastPlay validate failed: %v", trial, ci, err)
				}
			}
			cfg.NormalizeDefaults()
			postNormTotal := 0
			for j := range cfg.Channels {
				postNormTotal += channelSnapshotBytes(cfg.Channels[j])
			}
			if err := importBudget.chargeBytes(postNormTotal - preNormTotal); err != nil {
				t.Fatalf("trial %d cfg %d delta charge failed: %v", trial, ci, err)
			}

			// Simulate export charging on the normalized config:
			for _, ch := range cfg.Channels {
				clone := ch.Clone()
				if err := exportBudget.prepareExportChannel(clone, exportChannelContext{}, 0); err != nil {
					t.Fatalf("trial %d cfg %d export prepare failed: %v", trial, ci, err)
				}
				c, b, err := sumChannelTreePostNorm(clone)
				if err != nil {
					t.Fatalf("trial %d sumChannelTreePostNorm: %v", trial, err)
				}
				exactCount += c
				exactBytes += b
			}
			if len(cfg.LastPlay) != 0 {
				clone := cfg.LastPlay.Clone()
				if err := exportBudget.prepareExportChannel(clone, exportChannelContext{}, 0); err != nil {
					t.Fatalf("trial %d cfg %d export lastPlay failed: %v", trial, ci, err)
				}
				c, b, err := sumChannelTreePostNorm(clone)
				if err != nil {
					t.Fatalf("trial %d sumChannelTreePostNorm(lastPlay): %v", trial, err)
				}
				exactCount += c
				exactBytes += b
			}
		}

		// Favorites + recently played records
		for fi := range numFavs {
			favCh := makeRandomChannel(trial*1000+fi, 1)
			impCopy := favCh.Clone()
			expCopy := favCh.Clone()
			if err := validateBackupChannel(impCopy, false, importBudget, 0); err != nil {
				t.Fatalf("trial %d fav %d validate failed: %v", trial, fi, err)
			}
			if err := exportBudget.prepareExportChannel(expCopy, exportChannelContext{}, 0); err != nil {
				t.Fatalf("trial %d fav %d export failed: %v", trial, fi, err)
			}
			c, b, err := sumChannelTreePostNorm(expCopy)
			if err != nil {
				t.Fatalf("trial %d fav sum: %v", trial, err)
			}
			exactCount += c
			exactBytes += b
		}
		for ri := range numRecents {
			recCh := makeRandomChannel(trial*2000+ri, 1)
			impCopy := recCh.Clone()
			expCopy := recCh.Clone()
			if err := validateBackupChannel(impCopy, false, importBudget, 0); err != nil {
				t.Fatalf("trial %d recent %d validate failed: %v", trial, ri, err)
			}
			if err := exportBudget.prepareExportChannel(expCopy, exportChannelContext{}, 0); err != nil {
				t.Fatalf("trial %d recent %d export failed: %v", trial, ri, err)
			}
			c, b, err := sumChannelTreePostNorm(expCopy)
			if err != nil {
				t.Fatalf("trial %d recent sum: %v", trial, err)
			}
			exactCount += c
			exactBytes += b
		}

		if importBudget.count != exportBudget.count || importBudget.count != exactCount {
			t.Fatalf("trial %d count drift: import=%d export=%d exact=%d",
				trial, importBudget.count, exportBudget.count, exactCount)
		}
		if importBudget.bytes != exportBudget.bytes || importBudget.bytes != exactBytes {
			t.Fatalf("trial %d byte drift: import=%d export=%d exact=%d",
				trial, importBudget.bytes, exportBudget.bytes, exactBytes)
		}
		if importBudget.count > maxBackupTotalChannels || importBudget.bytes > maxBackupChannelPayloadBytes {
			t.Fatalf("trial %d exceeded bounds: count=%d bytes=%d", trial, importBudget.count, importBudget.bytes)
		}
	}

	// 2. Strict budget ceiling enforcement on count and bytes.
	bCount := &backupChannelBudget{count: maxBackupTotalChannels}
	if err := bCount.charge(1); err == nil {
		t.Fatal("backupChannelBudget.charge allowed count > maxBackupTotalChannels")
	}
	bBytes := &backupChannelBudget{bytes: maxBackupChannelPayloadBytes}
	if err := bBytes.chargeBytes(1); err == nil {
		t.Fatal("backupChannelBudget.chargeBytes allowed bytes > maxBackupChannelPayloadBytes")
	}

	// 3. End-to-end ImportBackup -> ExportBackup round-trip on 10 random multi-section batches.
	st, err := Open(filepath.Join(t.TempDir(), "prop_budget.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for trial := range 10 {
		ch0 := makeRandomChannel(trial*10+1, 0)
		ch1 := makeRandomChannel(trial*10+2, 1)
		payload := BackupPayload{
			Version:                   currentBackupVersion,
			CheckpointIdentityVersion: checkpointIdentityVersion,
			ExportedAt:                time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
			Settings:                  map[string]string{},
			Configs: []*model.Config{{
				ID:        fmt.Sprintf("rt-cfg-%d", trial),
				Title:     "RoundTrip",
				Type:      model.ConfigTypeRemote,
				RemoteURL: "https://source.example.test/rt.m3u",
				Channels:  []model.Channel{ch0, ch1},
			}},
			Favorites: []model.Favorite{{
				Key:       fmt.Sprintf("fav-%d", trial),
				Channel:   ch0.Clone(),
				Seq:       trial + 1,
				CreatedAt: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
			}},
			RecentlyPlayed: []model.RecentlyPlay{{
				Key:      fmt.Sprintf("rec-%d", trial),
				ConfigID: fmt.Sprintf("rt-cfg-%d", trial),
				Channel:  ch1.Clone(),
				Seq:      int64(trial + 1),
				PlayedAt: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
			}},
			UserProxies: []model.UserProxy{},
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("trial %d marshal: %v", trial, err)
		}
		if _, err := st.ImportBackup(raw, BackupRestoreReplace); err != nil {
			t.Fatalf("trial %d ImportBackup: %v", trial, err)
		}
		exported, err := st.ExportBackup()
		if err != nil || len(exported) == 0 {
			t.Fatalf("trial %d ExportBackup: len=%d err=%v", trial, len(exported), err)
		}
	}
}

func TestPropIsValidHostHeaderValue(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x40574ea0, 0x9110))

	randDNSLabel := func(allowNumericOnly bool) string {
		const alnum = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
		const mid = alnum + "-_"
		n := 1 + rng.IntN(12)
		b := make([]byte, n)
		for i := range n {
			if i == 0 || i == n-1 {
				b[i] = alnum[rng.IntN(len(alnum))]
			} else {
				b[i] = mid[rng.IntN(len(mid))]
			}
		}
		if !allowNumericOnly {
			// Ensure at least one ASCII letter so TLD isn't all-numeric.
			b[0] = "abcdefghijklmnopqrstuvwxyz"[rng.IntN(26)]
		}
		return string(b)
	}

	// Valid DNS names + optional valid ports (1..65535, including leading zeros).
	for range 150 {
		nLabels := 1 + rng.IntN(4)
		labels := make([]string, nLabels)
		for i := range nLabels {
			labels[i] = randDNSLabel(i < nLabels-1)
		}
		host := strings.Join(labels, ".")
		if rng.IntN(4) == 0 {
			host += "."
		}
		if !source.IsValidHostHeaderValue(host) {
			t.Fatalf("IsValidHostHeaderValue(%q) = false, want true", host)
		}
		port := 1 + rng.IntN(65535)
		withPort := fmt.Sprintf("%s:%d", host, port)
		if !source.IsValidHostHeaderValue(withPort) {
			t.Fatalf("IsValidHostHeaderValue(%q) = false, want true", withPort)
		}
		withLeadingZero := fmt.Sprintf("%s:00%d", host, port)
		if !source.IsValidHostHeaderValue(withLeadingZero) {
			t.Fatalf("IsValidHostHeaderValue(%q) = false, want true", withLeadingZero)
		}
	}

	// Valid IPv4 + optional port.
	for range 100 {
		ip := fmt.Sprintf("%d.%d.%d.%d", rng.IntN(256), rng.IntN(256), rng.IntN(256), rng.IntN(256))
		if !source.IsValidHostHeaderValue(ip) {
			t.Fatalf("IsValidHostHeaderValue(%q) = false, want true", ip)
		}
		withPort := fmt.Sprintf("%s:%d", ip, 1+rng.IntN(65535))
		if !source.IsValidHostHeaderValue(withPort) {
			t.Fatalf("IsValidHostHeaderValue(%q) = false, want true", withPort)
		}
	}

	// Valid bracketed IPv6 + optional port.
	ipv6Samples := []string{
		"[::1]", "[::]", "[2001:db8::1]", "[fe80::1]",
		"[2001:0db8:85a3:0000:0000:8a2e:0370:7334]", "[::ffff:192.0.2.128]",
	}
	for _, v6 := range ipv6Samples {
		if !source.IsValidHostHeaderValue(v6) {
			t.Fatalf("IsValidHostHeaderValue(%q) = false, want true", v6)
		}
		for range 10 {
			withPort := fmt.Sprintf("%s:%d", v6, 1+rng.IntN(65535))
			if !source.IsValidHostHeaderValue(withPort) {
				t.Fatalf("IsValidHostHeaderValue(%q) = false, want true", withPort)
			}
		}
	}

	// Invalid Host header values: CR/LF, whitespace, path, query, fragment, userinfo, bad ports, bad IPs.
	invalidHosts := []string{
		"", " ", "\t", "\r", "\n",
		"example.com\r\nX-Injected: 1",
		"example.com\nEvil",
		"example.com\rEvil",
		" example.com", "example.com ", "exa mple.com", "example.com\t:80",
		"example.com\x00", "example.com\x7f", "exámple.com",
		"user@example.com", "user:pass@example.com",
		"example.com/path", "example.com?a=1", "example.com#frag",
		"http://example.com",
		"example.com:", "example.com:0", "example.com:000", "example.com:65536",
		"example.com:99999", "example.com:99999999999999999", "example.com:-1",
		"example.com:+80", "example.com:abc", "example.com:80:80", ":80",
		"[::1]:0", "[::1]:65536", "[::1]:", "[::1]extra",
		"::1", "2001:db8::1", "[fe80::1%eth0]", "[fe80::1%25eth0]", "[127.0.0.1]", "[]", "[not-ip]",
		"-bad.example.com", "bad-.example.com", "a..b.com", ".example.com",
		"2130706433", "127.1", "0177.0.0.1", "127.0.0.256",
	}
	for _, raw := range invalidHosts {
		if source.IsValidHostHeaderValue(raw) {
			t.Fatalf("IsValidHostHeaderValue(%q) = true, want false", raw)
		}
	}

	// Randomized injection / out-of-range port rejections.
	badTokens := []string{"\r", "\n", " ", "\t", "/", "?", "#", "@", "\x00", "\x1f", "\x7f"}
	for range 150 {
		base := fmt.Sprintf("h%d.example.test", rng.IntN(100))
		switch rng.IntN(4) {
		case 0: // inject forbidden char
			tok := badTokens[rng.IntN(len(badTokens))]
			pos := rng.IntN(len(base) + 1)
			raw := base[:pos] + tok + base[pos:]
			if source.IsValidHostHeaderValue(raw) {
				t.Fatalf("IsValidHostHeaderValue(%q) = true, want false", raw)
			}
		case 1: // port 0 or > 65535
			port := 65536 + rng.IntN(100000)
			if rng.IntN(3) == 0 {
				port = 0
			}
			raw := fmt.Sprintf("%s:%d", base, port)
			if source.IsValidHostHeaderValue(raw) {
				t.Fatalf("IsValidHostHeaderValue(%q) = true, want false", raw)
			}
		case 2: // userinfo prefix
			raw := fmt.Sprintf("u%d:p%d@%s", rng.IntN(10), rng.IntN(10), base)
			if source.IsValidHostHeaderValue(raw) {
				t.Fatalf("IsValidHostHeaderValue(%q) = true, want false", raw)
			}
		case 3: // overlong port string (>16 digits)
			raw := base + ":" + strings.Repeat("0", 16) + "80"
			if source.IsValidHostHeaderValue(raw) {
				t.Fatalf("IsValidHostHeaderValue(%q) = true, want false", raw)
			}
		}
	}
}

func TestPropWebDAVHrefMatchesTarget(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xda74ef00, 0x51a54))
	schemes := []string{"http", "https"}
	segments := []string{"dav", "backups", "kankan", "user-1", "2026", "sub_dir", "my folder"}

	for trial := range 200 {
		scheme := schemes[rng.IntN(2)]
		otherScheme := "https"
		defaultPort := "80"
		if scheme == "https" {
			otherScheme = "http"
			defaultPort = "443"
		}
		host := fmt.Sprintf("dav%d.example.test", rng.IntN(20))
		useCustomPort := rng.IntN(2) == 0
		port := ""
		if useCustomPort {
			port = fmt.Sprintf("%d", 8000+rng.IntN(1000))
		}
		nSeg := 1 + rng.IntN(3)
		parts := make([]string, nSeg)
		for i := range nSeg {
			parts[i] = segments[rng.IntN(len(segments))]
		}
		rawPath := "/" + strings.Join(parts, "/")
		rawQuery := ""
		if rng.IntN(3) == 0 {
			rawQuery = fmt.Sprintf("v=%d", 1+rng.IntN(5))
		}

		hostPort := host
		if port != "" {
			hostPort = host + ":" + port
		}
		target := &url.URL{
			Scheme:   scheme,
			Host:     hostPort,
			Path:     rawPath,
			RawQuery: rawQuery,
		}
		escapedPath := target.EscapedPath()
		qSuffix := ""
		if rawQuery != "" {
			qSuffix = "?" + rawQuery
		}

		// Positive matches: exact, trailing slash, root-relative, case-folded scheme/host, explicit default port.
		validHrefs := []string{
			target.String(),
			fmt.Sprintf("%s://%s%s/%s", strings.ToUpper(scheme), strings.ToUpper(hostPort), escapedPath, qSuffix),
			escapedPath + qSuffix,
			escapedPath + "/" + qSuffix,
		}
		if !useCustomPort {
			validHrefs = append(validHrefs, fmt.Sprintf("%s://%s:%s%s%s", scheme, host, defaultPort, escapedPath, qSuffix))
		}
		for _, href := range validHrefs {
			if !webDAVHrefMatchesTarget(href, target) {
				t.Fatalf("trial %d: webDAVHrefMatchesTarget(%q, %q) = false, want true", trial, href, target)
			}
		}

		// Negative matches: %2f/%2F traversal, mismatched scheme/host/effective-port/query, fragments, relative.
		badPort := "9999"
		if port == "9999" {
			badPort = "9998"
		}
		invalidHrefs := []string{
			"",
			"   ",
			// Encoded slash traversal (%2f / %2F)
			strings.Replace(escapedPath, "/", "%2f", 1) + qSuffix,
			escapedPath + "%2F..%2Fsecret" + qSuffix,
			fmt.Sprintf("%s://%s%s%%2fsub%s", scheme, hostPort, escapedPath, qSuffix),
			// Mismatched scheme
			fmt.Sprintf("%s://%s%s%s", otherScheme, hostPort, escapedPath, qSuffix),
			// Mismatched host
			fmt.Sprintf("%s://other-%s%s%s", scheme, hostPort, escapedPath, qSuffix),
			// Mismatched effective port
			fmt.Sprintf("%s://%s:%s%s%s", scheme, host, badPort, escapedPath, qSuffix),
			// Mismatched query
			fmt.Sprintf("%s://%s%s?different=1", scheme, hostPort, escapedPath),
			// Fragment present
			target.String() + "#section",
			escapedPath + qSuffix + "#frag",
			// Non-root relative path
			strings.TrimPrefix(escapedPath, "/") + qSuffix,
			// Opaque / scheme without host
			"mailto:user@example.test",
			"https:" + escapedPath,
			// Different path
			escapedPath + "/child" + qSuffix,
		}
		for _, href := range invalidHrefs {
			if webDAVHrefMatchesTarget(href, target) {
				t.Fatalf("trial %d: webDAVHrefMatchesTarget(%q, %q) = true, want false", trial, href, target)
			}
		}
	}

	// requireCollection == true enforcement in webDAVValidateMultistatusWith.
	target, _ := url.Parse("https://dav.example.test/backups/kankan/")
	for trial := range 60 {
		otherHref := fmt.Sprintf("/backups/other-%d/", trial)
		// 1. Target is non-collection (file) -> MUST reject when requireCollection == true.
		nonCollXML := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/backups/kankan</D:href>
    <D:propstat>
      <D:prop><D:resourcetype/></D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
		if err := webDAVValidateMultistatusWith(strings.NewReader(nonCollXML), target, true); err != ErrWebDAVNotWebDAV {
			t.Fatalf("trial %d: non-collection target returned err=%v, want ErrWebDAVNotWebDAV", trial, err)
		}

		// 2. Only a DIFFERENT href is a collection, target is absent -> MUST reject when requireCollection == true.
		otherCollXML := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>%s</D:href>
    <D:propstat>
      <D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`, otherHref)
		if err := webDAVValidateMultistatusWith(strings.NewReader(otherCollXML), target, true); err != ErrWebDAVNotWebDAV {
			t.Fatalf("trial %d: unmatched collection href returned err=%v, want ErrWebDAVNotWebDAV", trial, err)
		}

		// 3. Target href uses %2f traversal even with collection -> MUST reject when requireCollection == true.
		traversalCollXML := `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/backups%2fkankan/</D:href>
    <D:propstat>
      <D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`
		if err := webDAVValidateMultistatusWith(strings.NewReader(traversalCollXML), target, true); err != ErrWebDAVNotWebDAV {
			t.Fatalf("trial %d: %%2f href returned err=%v, want ErrWebDAVNotWebDAV", trial, err)
		}

		// 4. Target matches AND is a collection with 200 OK -> MUST succeed.
		okXML := `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>https://DAV.EXAMPLE.TEST:443/backups/kankan</D:href>
    <D:propstat>
      <D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`
		if err := webDAVValidateMultistatusWith(strings.NewReader(okXML), target, true); err != nil {
			t.Fatalf("trial %d: valid collection target failed: %v", trial, err)
		}
	}
}

func TestPropFormatChannelPlayDeepLinkNoSecretLeak(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x5ec9e700, 0xdee9110c))

	sensitiveQueryKeys := []string{
		"token", "access_token", "auth", "password", "pass", "pwd", "username",
		"api_key", "apikey", "secret", "sig", "signature", "session", "cookie", "key",
	}
	sensitiveHeaders := []string{
		"Authorization", "Cookie", "Proxy-Authorization", "X-Api-Key",
		"X-Auth-Token", "X-Session-Id", "X-Custom-Secret", "Host",
	}
	randSecret := func(prefix string) string {
		return fmt.Sprintf("SEC_%s_%08X", prefix, rng.Uint32())
	}

	for trial := range 300 {
		urlUser := randSecret("UUSR")
		urlPass := randSecret("UPWD")
		xtUser := randSecret("XUSR")
		xtPass := randSecret("XPWD")
		qSecret := randSecret("QTOK")
		refUser := randSecret("RUSR")
		refPass := randSecret("RPWD")
		refTok := randSecret("RTOK")
		hdrSecret1 := randSecret("HDR1")
		hdrSecret2 := randSecret("HDR2")
		pxUser := randSecret("PUSR")
		pxPass := randSecret("PPWD")

		secrets := []string{
			urlUser, urlPass, qSecret, refUser, refPass, refTok,
			hdrSecret1, hdrSecret2, pxUser, pxPass,
		}

		qKey := sensitiveQueryKeys[rng.IntN(len(sensitiveQueryKeys))]
		var streamURL string
		if trial%2 == 0 {
			secrets = append(secrets, xtUser, xtPass)
			streamURL = fmt.Sprintf("https://%s:%s@media%d.example.test/live/%s/%s/%d.m3u8?quality=hd&%s=%s",
				urlUser, urlPass, trial%10, xtUser, xtPass, 1000+trial, qKey, qSecret)
		} else {
			streamURL = fmt.Sprintf("https://%s:%s@cdn%d.example.test/stream/%d.m3u8?%s=%s&lang=en",
				urlUser, urlPass, trial%10, trial, qKey, qSecret)
		}

		h1 := sensitiveHeaders[rng.IntN(len(sensitiveHeaders))]
		h2 := sensitiveHeaders[rng.IntN(len(sensitiveHeaders))]
		sep := ": "
		if trial%3 == 0 {
			sep = "="
		}
		headerBlock := strings.Join([]string{
			"Accept-Language: zh-CN",
			fmt.Sprintf("%s%sBearer %s", h1, sep, hdrSecret1),
			fmt.Sprintf("%s%s%s", h2, sep, hdrSecret2),
		}, "\n")

		ch := model.Channel{
			model.KeyName:          fmt.Sprintf("Channel %d", trial),
			model.KeyURL:           streamURL,
			model.KeyHTTPReferrer:  fmt.Sprintf("https://%s:%s@ref.example.test/watch?%s=%s&page=1", refUser, refPass, qKey, refTok),
			model.KeyHTTPHeader:    headerBlock,
			model.KeyHTTPUserAgent: "KankanPlayer/1.0",
		}
		if trial%2 == 0 {
			ch[model.KeyHTTPProxy] = fmt.Sprintf("http://%s:%s@proxy.example.test:8080", pxUser, pxPass)
		} else {
			ch[model.KeySOCKS5Proxy] = fmt.Sprintf("socks5://%s:%s@socks.example.test:1080", pxUser, pxPass)
		}

		link, err := model.FormatChannelPlayDeepLink(ch, false)
		if err != nil {
			t.Fatalf("trial %d: FormatChannelPlayDeepLink(includeSecrets=false) failed: %v", trial, err)
		}

		unescaped, _ := url.QueryUnescape(link)
		for _, sec := range secrets {
			if strings.Contains(link, sec) || strings.Contains(unescaped, sec) {
				t.Fatalf("trial %d: FormatChannelPlayDeepLink(includeSecrets=false) LEAKED secret %q in %q", trial, sec, link)
			}
		}

		// Verify parsed deep link also holds zero leaked credentials and preserves safe fields.
		dl, err := model.ParseDeepLink(link)
		if err != nil {
			t.Fatalf("trial %d: ParseDeepLink failed: %v", trial, err)
		}
		combined := strings.Join([]string{dl.URL, dl.Referer, dl.Headers, dl.SensitiveHeaders, dl.Proxy, dl.UserAgent}, "\n")
		for _, sec := range secrets {
			if strings.Contains(combined, sec) {
				t.Fatalf("trial %d: parsed deep link LEAKED secret %q in %q", trial, sec, combined)
			}
		}
		if !strings.Contains(dl.Headers, "Accept-Language: zh-CN") {
			t.Fatalf("trial %d: safe header Accept-Language lost in %q", trial, dl.Headers)
		}
	}
}
