package model

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

func TestInvariantValidateBookmarkURL(t *testing.T) {
	t.Run("idempotent_and_strips_default_ports", func(t *testing.T) {
		cases := []struct {
			raw  string
			want string
		}{
			{"HTTP://Example.COM:80/Watch?v=1", "http://example.com/Watch?v=1"},
			{"HTTPS://Example.COM:443/live/stream", "https://example.com/live/stream"},
			{"https://example.com:8443/Path/Case", "https://example.com:8443/Path/Case"},
			{"http://[::1]:80/test", "http://[::1]/test"},
			{"https://[2001:DB8::1]:443/a", "https://[2001:db8::1]/a"},
			{"http://[fe80::1%25En0]:80/a", "http://[fe80::1%25En0]/a"},
		}
		for _, tc := range cases {
			norm1, err := ValidateBookmarkURL(tc.raw)
			if err != nil {
				t.Fatalf("ValidateBookmarkURL(%q) unexpected error: %v", tc.raw, err)
			}
			if norm1 != tc.want {
				t.Fatalf("ValidateBookmarkURL(%q) = %q, want %q", tc.raw, norm1, tc.want)
			}
			norm2, err := ValidateBookmarkURL(norm1)
			if err != nil {
				t.Fatalf("ValidateBookmarkURL idempotence failed for %q: %v", norm1, err)
			}
			if norm2 != norm1 {
				t.Fatalf("ValidateBookmarkURL not idempotent: %q -> %q", norm1, norm2)
			}
		}
	})

	t.Run("rejects_non_ascii_ipv6_zone_and_disallowed_schemes", func(t *testing.T) {
		bad := []string{
			"http://[fe80::1%25网卡]/live",
			"http://[fe80::1%25eth\u00e9]/live",
			"javascript:alert(1)",
			"data:text/html,hi",
			"file:///etc/passwd",
			`https://a.com\@b.com/`,
			"https://example.com:/empty-port",
			"https://example.com:70000/bad-port",
			"https://user:secret-pass@:bad/",
		}
		for _, raw := range bad {
			got, err := ValidateBookmarkURL(raw)
			if err == nil {
				t.Fatalf("ValidateBookmarkURL(%q) = %q, want error", raw, got)
			}
			if strings.Contains(err.Error(), "secret-pass") {
				t.Fatalf("ValidateBookmarkURL error leaked credential: %v", err)
			}
		}
	})
}

// MD1: Randomized deep-link zero-leak & round-trip across config types and channels.
func TestInvariantDeepLinkZeroLeakAndRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 1001))
	cfgTypes := []ConfigType{ConfigTypeRemote, ConfigTypeXtream, ConfigTypeStalker}

	for trial := range 100 {
		secretPass := fmt.Sprintf("Sup3rS3cretP@ss_%d_%x", trial, rng.Uint32())
		secretCookie := fmt.Sprintf("session=sec_ck_%d_%x", trial, rng.Uint32())
		secretAuth := fmt.Sprintf("Bearer sec_jwt_%d_%x", trial, rng.Uint32())
		secretProxyPass := fmt.Sprintf("proxy_sec_%d_%x", trial, rng.Uint32())
		ct := cfgTypes[rng.IntN(len(cfgTypes))]

		cfg := &Config{
			Title:           fmt.Sprintf("Sub %d", trial),
			Type:            ct,
			RemoteURL:       fmt.Sprintf("https://panel%d.example.com:8443/api", trial),
			Username:        fmt.Sprintf("user_%d", trial),
			Password:        secretPass,
			EPGURL:          fmt.Sprintf("https://epg%d.example.com/guide.xml", trial),
			RefreshInterval: 60 + rng.IntN(240),
			Headers: map[string]string{
				"User-Agent":    fmt.Sprintf("Kankan/%d.0", trial),
				"Cookie":        secretCookie,
				"Authorization": secretAuth,
				"X-Safe":        fmt.Sprintf("val-%d", trial),
			},
		}
		if ct == ConfigTypeStalker {
			cfg.Password = fmt.Sprintf("00:1a:79:%02x:%02x:%02x", rng.IntN(256), rng.IntN(256), rng.IntN(256))
			secretPass = cfg.Password
		}

		// includeSecrets=false must NEVER leak password/MAC, auth headers, or proxy credentials.
		proxyURL := fmt.Sprintf("http://puser:%s@proxy%d.example.com:8080", secretProxyPass, trial)
		safeLink, err := FormatConfigDeepLinkWithProxy(cfg, proxyURL, false)
		if err != nil {
			t.Fatalf("trial %d: FormatConfigDeepLinkWithProxy(false) failed: %v", trial, err)
		}
		leaks := []string{secretCookie, secretAuth, secretProxyPass}
		if ct != ConfigTypeRemote {
			leaks = append(leaks, secretPass)
		}
		for _, secret := range leaks {
			if strings.Contains(safeLink, secret) {
				t.Fatalf("trial %d (%s): includeSecrets=false leaked %q in %q", trial, ct, secret, safeLink)
			}
		}

		// includeSecrets=true round-trips core fields cleanly.
		fullLink, err := FormatConfigDeepLink(cfg, true)
		if err != nil {
			t.Fatalf("trial %d: FormatConfigDeepLink(true) failed: %v", trial, err)
		}
		dl, err := ParseDeepLink(fullLink)
		if err != nil {
			t.Fatalf("trial %d: ParseDeepLink round-trip failed: %v", trial, err)
		}
		if dl.Type != cfg.Type || dl.Title != cfg.Title || dl.URL != cfg.RemoteURL {
			t.Fatalf("trial %d: round-trip core mismatch: got %+v, want %+v", trial, dl, cfg)
		}
		if ct == ConfigTypeXtream && (dl.Username != cfg.Username || dl.Password != cfg.Password) {
			t.Fatalf("trial %d: Xtream creds lost on round-trip: got (%q,%q) want (%q,%q)", trial, dl.Username, dl.Password, cfg.Username, cfg.Password)
		}

		// Channel play deep link with includeSecrets=false must redact sensitive headers & proxy creds.
		ch := Channel{
			KeyName:          fmt.Sprintf("News HD %d", trial),
			KeyURL:           fmt.Sprintf("https://stream%d.example.com/live/news.m3u8", trial),
			KeyHTTPUserAgent: fmt.Sprintf("VLC/%d.0", trial),
			KeyHTTPHeader:    "Cookie: " + secretCookie + "\nAuthorization: " + secretAuth + "\nX-Public: ok",
			KeyHTTPProxy:     proxyURL,
		}
		playLink, err := FormatChannelPlayDeepLink(ch, false)
		if err != nil {
			t.Fatalf("trial %d: FormatChannelPlayDeepLink(false) failed: %v", trial, err)
		}
		for _, secret := range []string{secretCookie, secretAuth, secretProxyPass} {
			if strings.Contains(playLink, secret) {
				t.Fatalf("trial %d: play deep link includeSecrets=false leaked %q in %q", trial, secret, playLink)
			}
		}
	}
}

func FuzzParseDeepLink(f *testing.F) {
	f.Add("binggantv://add?type=remote&url=https%3A%2F%2Fexample.com%2Flist.m3u&title=Test")
	f.Add("kankan://play?url=https%3A%2F%2Fexample.com%2Flive.m3u8&name=News&ua=VLC")
	f.Add("kankan://add?type=xtream&url=http%3A%2F%2Fp.test%3A8080&username=u&password=p")
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 8192 {
			return
		}
		_, _ = ParseDeepLink(raw)
	})
}

func FuzzValidateBookmarkURL(f *testing.F) {
	f.Add("https://example.com:443/watch?v=1")
	f.Add("http://[fe80::1%25en0]:80/a")
	f.Add("javascript:alert(1)")
	f.Add("https://user:pass@example.com:/bad")
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 4096 {
			return
		}
		norm, err := ValidateBookmarkURL(raw)
		if err != nil {
			return
		}
		// Any accepted URL must be idempotent under a second validation pass.
		norm2, err2 := ValidateBookmarkURL(norm)
		if err2 != nil || norm2 != norm {
			t.Fatalf("ValidateBookmarkURL not idempotent: %q -> %q -> (%q, %v)", raw, norm, norm2, err2)
		}
	})
}

func TestInvariantPlaylistEntryIDsUniquenessAndStability(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))
	for trial := range 25 {
		n := 10 + rng.IntN(30)
		prev := make([]Channel, n)
		for i := range n {
			prev[i] = Channel{
				KeyName:     fmt.Sprintf("Ch-%d", rng.IntN(6)),
				KeyURL:      fmt.Sprintf("https://cdn.example.com/live/%d.m3u8", rng.IntN(5)),
				KeyStreamID: fmt.Sprintf("%d", rng.IntN(8)),
			}
			prev[i].EnsureKey()
		}
		AssignPlaylistEntryIDs(prev)

		seen := make(map[string]struct{}, len(prev))
		for i, ch := range prev {
			id := ch.EntryID()
			if id == "" {
				t.Fatalf("trial %d: channel %d has empty EntryID", trial, i)
			}
			if _, dup := seen[id]; dup {
				t.Fatalf("trial %d: duplicate EntryID %q", trial, id)
			}
			seen[id] = struct{}{}
		}

		seedCounts := make(map[string]int, len(prev))
		for _, ch := range prev {
			seedCounts[ch.EntryIdentitySeed()]++
		}
		uniquePrevIDs := make(map[string]string)
		for _, ch := range prev {
			seed := ch.EntryIdentitySeed()
			if seedCounts[seed] == 1 {
				uniquePrevIDs[seed] = ch.EntryID()
			}
		}

		next := make([]Channel, len(prev))
		perm := rng.Perm(len(prev))
		for i, p := range perm {
			cp := prev[p].Clone()
			delete(cp, KeyEntryID)
			next[i] = cp
		}
		ReconcileRefreshedEntryIDs(prev, next)

		nextSeen := make(map[string]struct{}, len(next))
		for i, ch := range next {
			id := ch.EntryID()
			if id == "" {
				t.Fatalf("trial %d: reconciled channel %d has empty EntryID", trial, i)
			}
			if _, dup := nextSeen[id]; dup {
				t.Fatalf("trial %d: reconciled duplicate EntryID %q", trial, id)
			}
			nextSeen[id] = struct{}{}
			seed := ch.EntryIdentitySeed()
			if wantID, ok := uniquePrevIDs[seed]; ok && id != wantID {
				t.Fatalf("trial %d: 1-to-1 entry %q changed ID %q -> %q across permutation refresh", trial, seed, wantID, id)
			}
		}
	}
}

// MD2a: Randomized Windows filename reserved-device fuzzer.
func TestInvariantIsWindowsFilenameReservedDevices(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 2002))
	randCase := func(s string) string {
		b := []byte(s)
		for i, c := range b {
			if c >= 'A' && c <= 'Z' && rng.IntN(2) == 0 {
				b[i] = c + ('a' - 'A')
			}
		}
		return string(b)
	}
	baseReserved := []string{
		"CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$",
		"COM0", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"COM¹", "COM²", "COM³",
		"LPT0", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9",
		"LPT¹", "LPT²", "LPT³",
	}
	exts := []string{"", ".txt", ".m3u8", ".json.bak", "   .txt", "  .log"}
	for trial := range 200 {
		stem := randCase(baseReserved[rng.IntN(len(baseReserved))])
		ext := exts[rng.IntN(len(exts))]
		name := stem + ext
		if IsWindowsFilename(name) {
			t.Fatalf("trial %d: IsWindowsFilename(%q) = true, want false", trial, name)
		}
	}

	// Illegal characters, control chars, trailing dots/spaces.
	illegalChars := []string{"<", ">", ":", `"`, "/", "\\", "|", "?", "*", "\x00", "\x01", "\x1f"}
	for trial := range 100 {
		bad := fmt.Sprintf("file_%d%s_end.m3u8", trial, illegalChars[rng.IntN(len(illegalChars))])
		if IsWindowsFilename(bad) {
			t.Fatalf("trial %d: IsWindowsFilename(%q) = true, want false", trial, bad)
		}
		if IsWindowsFilename(fmt.Sprintf("file_%d.", trial)) || IsWindowsFilename(fmt.Sprintf("file_%d ", trial)) {
			t.Fatalf("trial %d: trailing dot/space accepted", trial)
		}
	}

	// Valid filenames (including lookalikes like CON1, COM10, LPT10, NULLED).
	valid := []string{
		"playlist.m3u8", "CON1.txt", "COM10.txt", "LPT10.log", "NULLED.txt",
		"中文频道_01.m3u", "a.b.c", "AUXILIARY.dat",
	}
	for _, name := range valid {
		if !IsWindowsFilename(name) {
			t.Fatalf("IsWindowsFilename(%q) = false, want true", name)
		}
	}
}

// MD2b: 500-trial randomized Channel.Key() mutation oracle verifying our 2-way
// 65536-set channelKeyCache + pigeonhole fast path NEVER serves a stale key
// after any single or multi-field mutation (including non-key swap + key add).
func TestInvariantChannelKeyCacheSafetyOnMutation(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 5005))

	uncachedKey := func(ch Channel) string {
		return ch.keyForIdentities(ch.FusionIdentity(), ch.RequestHeaderIdentity())
	}

	for trial := range 500 {
		ch := Channel{
			KeyName: fmt.Sprintf("Channel-%d", rng.IntN(200)),
			KeyURL:  fmt.Sprintf("https://cdn%d.example.test/live/%d.m3u8", rng.IntN(5), trial),
		}
		if rng.IntN(2) == 0 {
			ch[KeyHTTPUserAgent] = fmt.Sprintf("Agent/%d", rng.IntN(10))
		}
		if rng.IntN(3) == 0 {
			ch[KeyHTTPReferrer] = fmt.Sprintf("https://ref%d.example.test/", rng.IntN(5))
		}
		if rng.IntN(4) == 0 {
			ch[KeyGroupTitle] = "News"
		}
		if rng.IntN(5) == 0 {
			ch[KeyHTTPHeader] = fmt.Sprintf("X-Tok: %d", rng.IntN(50))
		}
		if rng.IntN(6) == 0 {
			ch[KeyStalkerCmd] = fmt.Sprintf("ffmpeg http://p.test/%d", rng.IntN(20))
			ch[KeyStalkerPortal] = "http://p.test"
			ch[KeyStalkerMAC] = "00:1a:79:11:22:33"
		}
		if rng.IntN(6) == 0 {
			ch[KeyIsFusion] = "1"
			ch[KeyFusionVideo] = "http://v.test/1.m3u8"
			ch[KeyFusionAudio] = "http://a.test/1.m3u8"
		}

		// Populate KeyChannelKey and warm channelKeyCache.
		ch.EnsureKey()
		if got, want := ch.Key(), uncachedKey(ch); got != want {
			t.Fatalf("trial %d initial: Key()=%q != uncached=%q", trial, got, want)
		}

		// Perform 3 sequential random mutations WITHOUT updating KeyChannelKey;
		// after EVERY mutation, ch.Key() MUST match fresh uncachedKey(ch)!
		for step := range 3 {
			switch rng.IntN(14) {
			case 0:
				ch[KeyName] = fmt.Sprintf("Renamed-%d-%d", trial, step)
			case 1:
				ch[KeyName] = "   "
				ch[KeyTvgName] = fmt.Sprintf("TvgFallback-%d", step)
			case 2:
				ch[KeyURL] = fmt.Sprintf("https://mut%d.example.test/%d.ts", step, trial)
			case 3:
				ch[KeyURL] = ""
				ch[KeyStreamID] = fmt.Sprintf("sid-%d-%d", trial, step)
			case 4:
				ch[KeyHTTPUserAgent] = fmt.Sprintf("MutUA/%d", step)
			case 5:
				delete(ch, KeyHTTPUserAgent)
			case 6:
				ch[KeyHTTPReferrer] = fmt.Sprintf("https://mutref%d.example.test/", step)
			case 7:
				ch[KeyHTTPHeader] = fmt.Sprintf("X-Mut: %d-%d", trial, step)
			case 8:
				ch[KeyHTTPUserAgentLiteral] = "1"
			case 9:
				// Swap a non-key field for a key-affecting field keeping len(ch) identical!
				delete(ch, KeyGroupTitle)
				ch[KeyHTTPReferrer] = "https://swap.example.test/"
			case 10:
				ch[KeyStalkerCmd] = fmt.Sprintf("ffmpeg http://p.test/mut/%d", step)
				ch[KeyStalkerMAC] = fmt.Sprintf("00:1a:79:aa:bb:%02x", step)
			case 11:
				ch[KeyIsFusion] = "1"
				ch[KeyFusionVideo] = fmt.Sprintf("http://v.test/mut%d.m3u8", step)
				ch[KeyFusionAudio] = fmt.Sprintf("http://a.test/mut%d.m3u8", step)
			case 12:
				ch[KeyTvgLogo] = fmt.Sprintf("https://logo.test/%d.png", step) // non-key mutation
			case 13:
				delete(ch, KeyHTTPHeader)
			}

			got := ch.Key()
			want := uncachedKey(ch)
			if got != want {
				t.Fatalf("trial %d step %d: Key()=%q returned stale/wrong key, want %q (ch=%v)", trial, step, got, want, ch)
			}
		}
	}
}
