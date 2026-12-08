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

func TestInvariantDeepLinkZeroLeakAndRoundTrip(t *testing.T) {
	secretPass := "Sup3rS3cretP@ss!"
	secretCookie := "session=top-secret-cookie-val"
	secretAuth := "Bearer top-secret-jwt-token"
	secretProxyPass := "proxy-secret-99"

	cfg := &Config{
		Title:           "My Xtream",
		Type:            ConfigTypeXtream,
		RemoteURL:       "https://panel.example.com:8443",
		Username:        "alice",
		Password:        secretPass,
		EPGURL:          "https://epg.example.com/guide.xml",
		RefreshInterval: 120,
		Headers: map[string]string{
			"User-Agent":    "Kankan/1.0",
			"Cookie":        secretCookie,
			"Authorization": secretAuth,
		},
	}

	// includeSecrets=false must never leak password, auth headers, or proxy credentials.
	safeLink, err := FormatConfigDeepLinkWithProxy(cfg, "http://puser:"+secretProxyPass+"@proxy.example.com:8080", false)
	if err != nil {
		t.Fatalf("FormatConfigDeepLinkWithProxy(includeSecrets=false) failed: %v", err)
	}
	for _, secret := range []string{secretPass, secretCookie, secretAuth, secretProxyPass} {
		if strings.Contains(safeLink, secret) {
			t.Fatalf("includeSecrets=false leaked %q in %q", secret, safeLink)
		}
	}

	// includeSecrets=true round-trips core fields cleanly.
	fullLink, err := FormatConfigDeepLink(cfg, true)
	if err != nil {
		t.Fatalf("FormatConfigDeepLink(includeSecrets=true) failed: %v", err)
	}
	dl, err := ParseDeepLink(fullLink)
	if err != nil {
		t.Fatalf("ParseDeepLink round-trip failed: %v", err)
	}
	if dl.Type != ConfigTypeXtream || dl.Title != cfg.Title || dl.URL != cfg.RemoteURL ||
		dl.Username != cfg.Username || dl.Password != cfg.Password {
		t.Fatalf("round-trip mismatch: got %+v", dl)
	}

	// Channel play deep link with includeSecrets=false must redact sensitive headers & proxy creds.
	ch := Channel{
		KeyName:          "News HD",
		KeyURL:           "https://stream.example.com/live/news.m3u8",
		KeyHTTPUserAgent: "VLC/3.0",
		KeyHTTPHeader:    "Cookie: " + secretCookie + "\nAuthorization: " + secretAuth,
		KeyHTTPProxy:     "http://puser:" + secretProxyPass + "@proxy.example.com:8080",
	}
	playLink, err := FormatChannelPlayDeepLink(ch, false)
	if err != nil {
		t.Fatalf("FormatChannelPlayDeepLink(includeSecrets=false) failed: %v", err)
	}
	for _, secret := range []string{secretCookie, secretAuth, secretProxyPass} {
		if strings.Contains(playLink, secret) {
			t.Fatalf("play deep link includeSecrets=false leaked %q in %q", secret, playLink)
		}
	}
}

func TestInvariantPlaylistEntryIDsUniquenessAndStability(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))
	for trial := range 25 {
		n := 10 + rng.IntN(30)
		prev := make([]Channel, n)
		for i := range n {
			// Deliberately introduce duplicate names/URLs/streamIDs.
			prev[i] = Channel{
				KeyName:     fmt.Sprintf("Ch-%d", rng.IntN(6)),
				KeyURL:      fmt.Sprintf("https://cdn.example.com/live/%d.m3u8", rng.IntN(5)),
				KeyStreamID: fmt.Sprintf("%d", rng.IntN(8)),
			}
			prev[i].EnsureKey()
		}
		AssignPlaylistEntryIDs(prev)

		// Invariant 1: All assigned entry IDs are non-empty and strictly unique.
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

		// Track which seeds are 1-to-1 unique in prev.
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

		// Invariant 2: Reconciling a permuted refresh preserves IDs for 1-to-1 unique entries
		// and keeps global uniqueness (ambiguous duplicates get fresh non-aliasing IDs).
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

func TestInvariantIsWindowsFilenameReservedDevices(t *testing.T) {
	reserved := []string{
		"CON", "con", "Con.txt", "PRN", "prn.m3u8", "AUX", "aux.log",
		"NUL", "nul.json", "CONIN$", "CONOUT$",
		"COM0", "COM1", "com9.txt", "COM¹", "COM²", "COM³",
		"LPT0", "LPT1", "lpt9.dat", "LPT¹", "LPT²", "LPT³",
		"CON   .txt", "trailing.", "trailing ", "bad:name", "a/b", "a\\b",
		"ctrl\x01name", "",
	}
	for _, name := range reserved {
		if IsWindowsFilename(name) {
			t.Fatalf("IsWindowsFilename(%q) = true, want false", name)
		}
	}

	valid := []string{
		"playlist.m3u8", "CON1.txt", "COM10.txt", "LPT10.log", "NULLED.txt",
		"中文频道_01.m3u", "a.b.c",
	}
	for _, name := range valid {
		if !IsWindowsFilename(name) {
			t.Fatalf("IsWindowsFilename(%q) = false, want true", name)
		}
	}
}

func TestInvariantChannelKeyCacheSafetyOnMutation(t *testing.T) {
	ch := Channel{
		KeyName:          "CCTV-1",
		KeyURL:           "http://example.com/live/1.m3u8",
		KeyHTTPUserAgent: "AgentA",
	}
	ch.EnsureKey()
	k1 := ch.Key()

	// Mutating UA after EnsureKey must invalidate the cached key and produce a new key.
	ch[KeyHTTPUserAgent] = "AgentB"
	k2 := ch.Key()
	if k2 == k1 {
		t.Fatalf("Key() returned stale key %q after mutating User-Agent", k2)
	}
	ch.EnsureKey()
	if ch[KeyChannelKey] != k2 {
		t.Fatalf("EnsureKey() stored %q, want %q", ch[KeyChannelKey], k2)
	}

	// Mutating Referer or raw http-header must also invalidate immediately.
	ch[KeyHTTPReferrer] = "https://ref.example.com/"
	k3 := ch.Key()
	if k3 == k2 {
		t.Fatalf("Key() returned stale key %q after mutating Referer", k3)
	}
	ch[KeyHTTPHeader] = "X-Token: abc"
	k4 := ch.Key()
	if k4 == k3 {
		t.Fatalf("Key() returned stale key %q after mutating KeyHTTPHeader", k4)
	}
}
