package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// r58cxSecret is a signed-URL credential that must never reach a UI-facing Detail.
const r58cxSecret = "secret123&sig=xyz"

// r58cxAssertNoURLDisclosure fails when a sniffer Detail echoes any part of the
// request, redirect, or signed URL it was probing.
func r58cxAssertNoURLDisclosure(t *testing.T, detail string, needles ...string) {
	t.Helper()
	if strings.TrimSpace(detail) == "" {
		t.Fatal("sniffer Detail is empty")
	}
	for _, needle := range needles {
		if needle != "" && strings.Contains(detail, needle) {
			t.Fatalf("sniffer Detail %q discloses %q", detail, needle)
		}
	}
}

// Codex P0-4: a failed sniffer request must not echo the signed request URL (query
// token/signature, userinfo, path) into SniffOutcome.Detail.
func TestRound58CodexSnifferTransportErrorNeverLeaksSignedURL(t *testing.T) {
	signedURL := "https://signed.example.test/live/stream.m3u8?token=" + r58cxSecret + "&sig=xyz"
	client := &http.Client{Transport: sniffRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: "Get", URL: req.URL.String(), Err: errors.New("connection reset by peer")}
	})}

	out := NewPlaylistSniffer(client).Sniff(context.Background(), signedURL, nil, "")
	if out.Kind != SniffOutcomeRejected || out.Cacheable {
		t.Fatalf("transport failure outcome = %+v, want a non-cacheable rejection", out)
	}
	r58cxAssertNoURLDisclosure(t, out.Detail, r58cxSecret, "token=", "sig=xyz", "signed.example.test", "/live/stream.m3u8")
}

// Codex P0-4: a failed redirect must not disclose the redirect target (the final
// *url.Error URL) or the original signed subscription URL.
func TestRound58CodexSnifferRedirectFailureNeverLeaksTarget(t *testing.T) {
	redirectTarget := "http://127.0.0.1:1/private/target.m3u8?token=" + r58cxSecret + "&sig=xyz"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget, http.StatusFound)
	}))
	defer origin.Close()

	requestURL := origin.URL + "/subscription.m3u?token=" + r58cxSecret + "&sig=xyz"
	out := NewPlaylistSniffer(origin.Client()).Sniff(context.Background(), requestURL, nil, "")
	if out.Kind != SniffOutcomeRejected || out.Cacheable {
		t.Fatalf("redirect failure outcome = %+v, want a non-cacheable rejection", out)
	}
	r58cxAssertNoURLDisclosure(t, out.Detail, r58cxSecret, "token=", "sig=xyz", "127.0.0.1:1", "private/target")
}

// Codex P1-14: the sniffer cache key must include the effective request headers, so an
// M3U subscription served to one User-Agent is never replayed to another User-Agent that
// the same URL serves an HLS manifest to.
func TestRound58CodexSnifferCacheScopedByUserAgent(t *testing.T) {
	const target = "https://iptv.example/subscription.m3u"
	const playlistBody = "#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://iptv.example/1.m3u8\n"
	const streamBody = "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg.ts\n"

	var hits atomic.Int32
	client := &http.Client{Transport: sniffRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits.Add(1)
		body := playlistBody
		switch req.Header.Get("User-Agent") {
		case "SecondUA/1.0", "FourthUA/2.0":
			body = streamBody
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/vnd.apple.mpegurl"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}
	sniffer := NewPlaylistSniffer(client)
	ctx := context.Background()

	first := sniffer.Sniff(ctx, target, nil, "FirstUA/1.0")
	if first.Kind != SniffOutcomePlaylist || !first.Cacheable {
		t.Fatalf("FirstUA outcome = %+v, want a cacheable playlist", first)
	}
	second := sniffer.Sniff(ctx, target, nil, "SecondUA/1.0")
	if second.Kind != SniffOutcomeSingleStream {
		t.Fatalf("SecondUA outcome = %+v, want single_stream (FirstUA's playlist was replayed)", second)
	}
	if third := sniffer.Sniff(ctx, target, nil, "FirstUA/1.0"); third.Kind != SniffOutcomePlaylist {
		t.Fatalf("cached FirstUA outcome = %+v, want playlist", third)
	}
	if hits.Load() != 2 {
		t.Fatalf("sniffer hits after two UAs = %d, want 2", hits.Load())
	}

	// The same scoping applies when the User-Agent arrives as a configured header.
	third := sniffer.Sniff(ctx, target, map[string]string{"User-Agent": "ThirdUA/2.0"}, "")
	if third.Kind != SniffOutcomePlaylist {
		t.Fatalf("header ThirdUA outcome = %+v, want playlist", third)
	}
	fourth := sniffer.Sniff(ctx, target, map[string]string{"User-Agent": "FourthUA/2.0"}, "")
	if fourth.Kind != SniffOutcomeSingleStream {
		t.Fatalf("header FourthUA outcome = %+v, want single_stream", fourth)
	}
	if replay := sniffer.Sniff(ctx, target, map[string]string{"User-Agent": "ThirdUA/2.0"}, ""); replay.Kind != SniffOutcomePlaylist {
		t.Fatalf("cached header ThirdUA outcome = %+v, want playlist", replay)
	}
	if hits.Load() != 4 {
		t.Fatalf("sniffer hits after four distinct UA scopes = %d, want 4", hits.Load())
	}
}

// Codex P1-8: every distinct target a batch protects costs its full size, including
// targets already in the registry. A manifest mixing retained and new targets whose
// protected set exceeds the registry byte budget must fail as a whole.
func TestRound58CodexHLSBatchChargesReusedTargetsAgainstByteBudget(t *testing.T) {
	var targets HLSProxyTargets
	rootURL := "https://cdn.example.test/root.m3u8"
	root := targets.RegisterRoot(rootURL, HLSVariables{})

	const entrySize = 6000
	const retained = 2500
	makeURL := func(i int) string {
		prefix := fmt.Sprintf("https://cdn.example.test/vod/%05d/", i)
		suffix := ".ts"
		if pad := entrySize - len(prefix) - len(suffix); pad > 0 {
			return prefix + strings.Repeat("a", pad) + suffix
		}
		return prefix + suffix
	}
	urls := make([]string, retained)
	for i := range retained {
		urls[i] = makeURL(i)
	}

	var registered int
	tokens := make([]string, retained)
	for i, raw := range urls {
		registered += len(raw)
		tokens[i] = targets.Register(raw, HLSVariables{})
	}
	if want := retained * entrySize; registered != want {
		t.Fatalf("fixture URL bytes = %d, want %d", registered, want)
	}
	if registered+len(rootURL) > maxHLSProxyRegistryBytes {
		t.Fatalf("fixture itself exceeds the registry: %d > %d", registered+len(rootURL), maxHLSProxyRegistryBytes)
	}

	batch := targets.NewBatch()
	for i, raw := range urls {
		if _, err := batch.Register(raw, HLSVariables{}); err != nil {
			t.Fatalf("staging retained target %d failed: %v", i, err)
		}
	}
	var rejected error
	for i := 0; i < 600; i++ {
		if _, err := batch.Register(makeURL(retained+i), HLSVariables{}); err != nil {
			rejected = err
			break
		}
	}
	if !errors.Is(rejected, ErrHLSProxyBudgetExceeded) {
		t.Fatalf("mixed retained+new batch error = %v, want ErrHLSProxyBudgetExceeded", rejected)
	}
	batch.Abort()

	// Aborting must leave the registry exactly as it was: every retained target resolvable
	// and the registry still inside both caps.
	for i, raw := range urls {
		if got, _, ok := targets.Lookup(tokens[i]); !ok || got != raw {
			t.Fatalf("retained target %d = %q, %t after abort, want %q", i, got, ok, raw)
		}
	}
	if got, _, ok := targets.Lookup(root); !ok || got != rootURL {
		t.Fatalf("pinned root = %q, %t after abort, want %q", got, ok, rootURL)
	}
	targets.mu.Lock()
	entries, tokenCount, bytes := len(targets.targets), len(targets.tokens), targets.totalBytes
	targets.mu.Unlock()
	if entries != retained+1 || tokenCount != retained+1 {
		t.Fatalf("registry entries = %d targets / %d tokens, want %d", entries, tokenCount, retained+1)
	}
	if bytes > maxHLSProxyRegistryBytes {
		t.Fatalf("registry bytes = %d, exceeds cap %d", bytes, maxHLSProxyRegistryBytes)
	}
}

// Codex P1-8: Commit re-verifies the protected set (pinned root + staged targets) under
// the registry lock, so a batch sized before the root was pinned cannot publish over the
// entry cap.
func TestRound58CodexHLSBatchCommitRechecksPinnedBudget(t *testing.T) {
	var targets HLSProxyTargets
	batch := targets.NewBatch()
	firstToken := ""
	for i := 0; i < maxHLSProxyTargets; i++ {
		token, err := batch.Register(fmt.Sprintf("https://cdn.example.test/seg-%05d.ts", i), HLSVariables{})
		if err != nil {
			t.Fatalf("staging segment %d: %v", i, err)
		}
		if i == 0 {
			firstToken = token
		}
	}

	// Pinning the root after NewBatch reduces the entries available to the batch to
	// maxHLSProxyTargets-1; Commit must refuse to publish anything.
	targets.RegisterRoot("https://cdn.example.test/root.m3u8", HLSVariables{})
	if err := batch.Commit(); !errors.Is(err, ErrHLSProxyBudgetExceeded) {
		t.Fatalf("commit over the pinned entry budget = %v, want ErrHLSProxyBudgetExceeded", err)
	}
	batch.Abort()

	targets.mu.Lock()
	entries := len(targets.targets)
	targets.mu.Unlock()
	if entries != 1 {
		t.Fatalf("failed commit published %d targets, want only the pinned root", entries-1)
	}
	if _, _, ok := targets.Lookup(firstToken); ok {
		t.Fatal("failed commit published a staged segment")
	}
}

// Codex P1-15: an explicit empty User-Agent is not sent on the wire at all,
// while an omitted User-Agent falls back to the configured UA. A server can
// answer those two requests differently, so they must never share a sniffer
// cache entry.
func TestRound58CodexSnifferCacheDistinguishesEmptyUserAgent(t *testing.T) {
	const target = "https://iptv.example/empty-ua.m3u"
	const playlistBody = "#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://iptv.example/1.m3u8\n"
	const htmlBody = "<!doctype html><html><body>blocked</body></html>"

	emptyUA := map[string]string{"User-Agent": ""}
	emptyKey, emptyCached := sniffCacheKey(target, emptyUA, "FallbackUA/1.0")
	fallbackKey, fallbackCached := sniffCacheKey(target, nil, "FallbackUA/1.0")
	if !emptyCached || !fallbackCached {
		t.Fatalf("cache keys not cacheable: empty %t / fallback %t", emptyCached, fallbackCached)
	}
	if emptyKey == fallbackKey {
		t.Fatalf("explicit empty and fallback User-Agent share cache key %q", emptyKey)
	}

	var hits atomic.Int32
	var sawSuppressed, sawFallback atomic.Bool
	client := &http.Client{Transport: sniffRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits.Add(1)
		body := playlistBody
		contentType := "application/vnd.apple.mpegurl"
		if ua := req.Header.Get("User-Agent"); ua == "" {
			// net/http omits a present but empty User-Agent from the wire; the
			// server rejects that anonymous request with an HTML page.
			sawSuppressed.Store(true)
			body, contentType = htmlBody, "text/html"
		} else if ua == "FallbackUA/1.0" {
			sawFallback.Store(true)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {contentType}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})}
	sniffer := NewPlaylistSniffer(client)
	ctx := context.Background()

	anonymous := sniffer.Sniff(ctx, target, emptyUA, "FallbackUA/1.0")
	if anonymous.Kind != SniffOutcomeRejected {
		t.Fatalf("explicit empty User-Agent outcome = %+v, want the HTML rejection", anonymous)
	}
	fallback := sniffer.Sniff(ctx, target, nil, "FallbackUA/1.0")
	if fallback.Kind != SniffOutcomePlaylist {
		t.Fatalf("fallback User-Agent outcome = %+v, want playlist (the empty-UA rejection was replayed)", fallback)
	}
	if hits.Load() != 2 {
		t.Fatalf("sniffer hits after two distinct UA scopes = %d, want 2", hits.Load())
	}
	if !sawSuppressed.Load() || !sawFallback.Load() {
		t.Fatalf("wire requests: suppressed UA seen %t, fallback UA seen %t", sawSuppressed.Load(), sawFallback.Load())
	}

	// Replays resolve to their own cache entries, and a different fallback UA
	// cannot change the wire request of an explicit empty User-Agent.
	if replay := sniffer.Sniff(ctx, target, emptyUA, "FallbackUA/2.0"); replay.Kind != SniffOutcomeRejected {
		t.Fatalf("cached empty-UA outcome = %+v, want the HTML rejection", replay)
	}
	if replay := sniffer.Sniff(ctx, target, nil, "FallbackUA/1.0"); replay.Kind != SniffOutcomePlaylist {
		t.Fatalf("cached fallback-UA outcome = %+v, want playlist", replay)
	}
	if hits.Load() != 2 {
		t.Fatalf("sniffer hits after cache replays = %d, want 2", hits.Load())
	}
}

// Codex P2: a header map carrying both "User-Agent" and "user-agent" with
// different values used to resolve differently for the cache-key digest and
// for the outgoing request, because each path iterated the Go map in its own
// random order. ApplyHeaders now applies raw keys in sorted order, so both
// paths deterministically agree on one winner ("user-agent" sorts last).
func TestRound58CodexSnifferCaseDuplicateHeadersDeterministic(t *testing.T) {
	const target = "https://iptv.example/dup-ua.m3u"
	const fallbackUA = "FallbackUA/1.0"
	const winnerUA = "LowerUA/2.0"
	dupHeaders := map[string]string{"User-Agent": "UpperUA/1.0", "user-agent": winnerUA}

	winnerKey, winnerCached := sniffCacheKey(target, map[string]string{"user-agent": winnerUA}, fallbackUA)
	loserKey, loserCached := sniffCacheKey(target, map[string]string{"User-Agent": "UpperUA/1.0"}, fallbackUA)
	if !winnerCached || !loserCached {
		t.Fatalf("cache keys not cacheable: winner %t / loser %t", winnerCached, loserCached)
	}
	if winnerKey == loserKey {
		t.Fatal("distinct User-Agent values share one cache key")
	}

	const playlistBody = "#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://iptv.example/1.m3u8\n"
	for i := 0; i < 50; i++ {
		key, cached := sniffCacheKey(target, dupHeaders, fallbackUA)
		if !cached {
			t.Fatalf("iteration %d: duplicate-header map is not cacheable", i)
		}
		if key != winnerKey {
			t.Fatalf("iteration %d: cache key = %q, want the wire winner's %q (map order leaked into the key)", i, key, winnerKey)
		}

		wireUA := ""
		client := &http.Client{Transport: sniffRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			wireUA = req.Header.Get("User-Agent")
			body := playlistBody
			if wireUA != winnerUA {
				body = "<!doctype html><html><body>unexpected UA</body></html>"
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/vnd.apple.mpegurl"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		})}
		out := NewPlaylistSniffer(client).Sniff(context.Background(), target, dupHeaders, fallbackUA)
		if wireUA != winnerUA {
			t.Fatalf("iteration %d: wire User-Agent = %q, want %q", i, wireUA, winnerUA)
		}
		if out.Kind != SniffOutcomePlaylist {
			t.Fatalf("iteration %d: outcome = %+v, want playlist", i, out)
		}
	}

	// The duplicate map must share the resolved winner's cache entry: a replay
	// with only the winning header may not hit the network.
	var hits atomic.Int32
	client := &http.Client{Transport: sniffRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/vnd.apple.mpegurl"}},
			Body:       io.NopCloser(strings.NewReader(playlistBody)),
			Request:    req,
		}, nil
	})}
	sniffer := NewPlaylistSniffer(client)
	ctx := context.Background()
	if got := sniffer.Sniff(ctx, target, dupHeaders, fallbackUA); got.Kind != SniffOutcomePlaylist {
		t.Fatalf("duplicate-header sniff = %+v, want playlist", got)
	}
	if got := sniffer.Sniff(ctx, target, map[string]string{"user-agent": winnerUA}, fallbackUA); got.Kind != SniffOutcomePlaylist {
		t.Fatalf("resolved-winner sniff = %+v, want the cached playlist", got)
	}
	if hits.Load() != 1 {
		t.Fatalf("network hits = %d, want 1 (duplicate map did not share the winner's cache entry)", hits.Load())
	}
}
