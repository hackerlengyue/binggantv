package preview

import (
	"strings"
	"testing"

	"binggantv/internal/source"
)

// AGY Wave-4 Lane O2: a direct (LAN/loopback) FFmpeg thumbnail grab ignored
// User-Agent supplied through ThumbnailRequest.Headers. The tiny preview proxy
// is only used when a credential header, a referer, or a public host needs it,
// so LAN grabs build FFmpeg's argv themselves; there the header-map value must
// win over ThumbnailRequest.UserAgent exactly like source.ApplyHeaders resolves
// it on the proxied path.

// directLANThumbnailURL is a private address, so thumbnailHTTPInputNeedsProxy
// is false for a request that carries only cross-origin-safe headers and the
// grab takes the direct FFmpeg path.
const directLANThumbnailURL = "http://192.168.1.10/live.m3u8"

func TestAGYWave4LaneO2DirectGrabHonorsHeaderUserAgent(t *testing.T) {
	args, err := captureGrabArgv(t, ThumbnailRequest{
		StreamURL: directLANThumbnailURL,
		Headers: map[string]string{
			"User-Agent": "CustomIPTV/1.0",
			"Accept":     "application/vnd.apple.mpegurl",
		},
		DisableSystemProxy: true,
	})
	if err != nil {
		t.Fatalf("direct LAN grab failed: %v", err)
	}
	ua, ok := previewArgValue(args, "-user_agent")
	if !ok || ua != "CustomIPTV/1.0" {
		t.Fatalf("-user_agent = %q (present %t), want \"CustomIPTV/1.0\"; argv %q", ua, ok, args)
	}
	headers, ok := previewArgValue(args, "-headers")
	if !ok || headers != "Accept: application/vnd.apple.mpegurl\r\n" {
		t.Fatalf("-headers = %q (present %t), want only the Accept line; argv %q", headers, ok, args)
	}
	if strings.Contains(strings.ToLower(strings.Join(args, "\x00")), "user-agent:") {
		t.Fatalf("argv carried a duplicate User-Agent header line: %q", args)
	}
}

func TestAGYWave4LaneO2HeaderUserAgentOverridesDedicatedField(t *testing.T) {
	args, err := captureGrabArgv(t, ThumbnailRequest{
		StreamURL:          directLANThumbnailURL,
		UserAgent:          "FallbackUA",
		Headers:            map[string]string{"user-agent": "OverrideUA"},
		DisableSystemProxy: true,
	})
	if err != nil {
		t.Fatalf("direct LAN grab failed: %v", err)
	}
	if ua, ok := previewArgValue(args, "-user_agent"); !ok || ua != "OverrideUA" {
		t.Fatalf("-user_agent = %q (present %t), want \"OverrideUA\"; argv %q", ua, ok, args)
	}
	if headers, ok := previewArgValue(args, "-headers"); ok {
		if strings.Contains(strings.ToLower(headers), "user-agent") {
			t.Fatalf("-headers duplicated User-Agent: %q", headers)
		}
	}

	// Duplicate spellings resolve deterministically: keys are scanned in
	// sorted order and the last usable one wins, matching the sorted Set calls
	// source.ApplyHeaders makes on the proxied path.
	if ua, ok := previewUserAgent(map[string]string{
		"User-Agent": "UpperUA",
		"user-agent": "LowerUA",
	}, ""); !ok || ua != "LowerUA" {
		t.Errorf("duplicate spellings resolved to %q (present %t), want \"LowerUA\"", ua, ok)
	}
	// HTTP whitespace is trimmed from whichever value wins.
	if ua, ok := previewUserAgent(map[string]string{"User-Agent": " \tCustomUA/2.0\t "}, ""); !ok || ua != "CustomUA/2.0" {
		t.Errorf("padded header User-Agent resolved to %q (present %t), want \"CustomUA/2.0\"", ua, ok)
	}
	if ua, ok := previewUserAgent(nil, "  FallbackUA  "); !ok || ua != "FallbackUA" {
		t.Errorf("padded dedicated UserAgent resolved to %q (present %t), want \"FallbackUA\"", ua, ok)
	}
}

func TestAGYWave4LaneO2InvalidHeaderUserAgentFallsBack(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
	}{
		{"crlf injection", "Bad\r\nInjected: 1"},
		{"lf injection", "Bad\nInjected: 1"},
		{"nul byte", "Bad\x00Agent"},
		{"empty", ""},
		{"whitespace only", " \t "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := captureGrabArgv(t, ThumbnailRequest{
				StreamURL:          directLANThumbnailURL,
				UserAgent:          "FallbackUA",
				Headers:            map[string]string{"User-Agent": tc.value},
				DisableSystemProxy: true,
			})
			if err != nil {
				t.Fatalf("direct LAN grab failed: %v", err)
			}
			if ua, ok := previewArgValue(args, "-user_agent"); !ok || ua != "FallbackUA" {
				t.Fatalf("-user_agent = %q (present %t), want \"FallbackUA\"; argv %q", ua, ok, args)
			}
			if joined := strings.Join(args, "\x00"); strings.Contains(joined, "Injected") {
				t.Fatalf("argv carried an injected header: %q", args)
			}
			if headers, ok := previewArgValue(args, "-headers"); ok {
				t.Fatalf("-headers unexpectedly carried the unusable User-Agent: %q", headers)
			}
		})
	}

	// With no usable dedicated field either, the default agent is used.
	args, err := captureGrabArgv(t, ThumbnailRequest{
		StreamURL:          directLANThumbnailURL,
		Headers:            map[string]string{"User-Agent": "Bad\r\nInjected: 1"},
		DisableSystemProxy: true,
	})
	if err != nil {
		t.Fatalf("direct LAN grab failed: %v", err)
	}
	if ua, ok := previewArgValue(args, "-user_agent"); !ok || ua != source.DefaultUserAgent() {
		t.Fatalf("-user_agent = %q (present %t), want the default agent; argv %q", ua, ok, args)
	}

	// An unusable spelling must not shadow a later usable one.
	if ua, ok := previewUserAgent(map[string]string{
		"User-Agent": "Bad\r\nInjected: 1",
		"user-agent": "GoodUA",
	}, "FallbackUA"); !ok || ua != "GoodUA" {
		t.Errorf("later usable spelling resolved to %q (present %t), want \"GoodUA\"", ua, ok)
	}

	// An unusable dedicated field also falls back instead of being forwarded.
	if ua, ok := previewUserAgent(nil, "Bad\nInjected: 1"); !ok || ua != source.DefaultUserAgent() {
		t.Errorf("unusable dedicated UserAgent resolved to %q (present %t), want the default agent", ua, ok)
	}
}

// TestAGYWave4LaneO2ConnectionNominationSuppressesHopByHop covers RFC 9110
// §7.6.1: a Connection header nominates further hop-by-hop fields for this hop.
// A nominated field must not reach -headers, and a nominated user-agent must
// not be reintroduced through the dedicated -user_agent argument either. The
// helpers are exercised directly because any non-empty Connection header makes
// thumbnailHTTPInputNeedsProxy true, so production traffic with one takes the
// proxy path and never builds this argv itself.
func TestAGYWave4LaneO2ConnectionNominationSuppressesHopByHop(t *testing.T) {
	headers := map[string]string{
		"Connection": "X-Hop, User-Agent",
		"X-Hop":      "hop-secret",
		"X-Keep":     "kept",
		"User-Agent": "CustomIPTV/1.0",
	}
	var b strings.Builder
	writePreviewHeaderBlock(&b, headers)
	if got := b.String(); got != "X-Keep: kept\r\n" {
		t.Fatalf("header block = %q, want only \"X-Keep: kept\\r\\n\"", got)
	}
	if ua, ok := previewUserAgent(headers, "FallbackUA"); ok || ua != "" {
		t.Fatalf("nominated user-agent resolved to %q (present %t), want it suppressed", ua, ok)
	}

	// The nomination itself is dropped as a framing header, but fields it does
	// not name stay.
	var c strings.Builder
	writePreviewHeaderBlock(&c, map[string]string{
		"Connection": "close",
		"X-Keep":     "kept",
	})
	if got := c.String(); got != "X-Keep: kept\r\n" {
		t.Fatalf("header block = %q, want only \"X-Keep: kept\\r\\n\"", got)
	}
	if ua, ok := previewUserAgent(map[string]string{"Connection": "close"}, "FallbackUA"); !ok || ua != "FallbackUA" {
		t.Fatalf("-user_agent = %q (present %t), want \"FallbackUA\" when user-agent is not nominated", ua, ok)
	}

	// An invalid Connection value nominates nothing, so a field it appears to
	// name still reaches the block.
	var d strings.Builder
	writePreviewHeaderBlock(&d, map[string]string{
		"Connection": "X-Hop\r\nX-Smuggled: 1",
		"X-Hop":      "stays",
	})
	if got := d.String(); got != "X-Hop: stays\r\n" {
		t.Fatalf("invalid nomination block = %q, want only \"X-Hop: stays\\r\\n\"", got)
	}
	if ua, ok := previewUserAgent(map[string]string{
		"Connection": "User-Agent\x00",
	}, "FallbackUA"); !ok || ua != "FallbackUA" {
		t.Fatalf("invalid nomination resolved to %q (present %t), want \"FallbackUA\"", ua, ok)
	}
}

// TestAGYWave4LaneO2HeaderBlockSortedDedupAndSanitized pins the block writer:
// sorted keys, case-insensitive dedupe where an unusable value does not shadow
// a later usable spelling, trimmed names, and dropped hop-by-hop, framing,
// user-agent, empty and control-byte fields.
func TestAGYWave4LaneO2HeaderBlockSortedDedupAndSanitized(t *testing.T) {
	headers := map[string]string{
		" Connection ": "x-hop, close",
		"Accept":       "application/json",
		"accept":       "text/plain",
		"Host":         "internal.example",
		"User-Agent":   "CustomIPTV/1.0",
		"X-Control":    "value\x01",
		"X-Empty":      "   ",
		"X-Fallback":   " \t ",
		"x-fallback":   "good",
		"X-Hop":        "hop-secret",
		"x-hop":        "hop-secret-lower",
		"X-Inject":     "value\r\nX-Smuggled: 1",
		"X-Keep":       "kept",
		"X-Nul":        "value\x00",
	}
	const want = "X-Keep: kept\r\n" +
		"accept: text/plain\r\n" +
		"x-fallback: good\r\n"
	for i := 0; i < 32; i++ {
		var b strings.Builder
		writePreviewHeaderBlock(&b, headers)
		if got := b.String(); got != want {
			t.Fatalf("iteration %d: header block = %q, want %q", i, got, want)
		}
	}
	var b strings.Builder
	writePreviewHeaderBlock(&b, headers)
	block := b.String()
	for _, leaked := range []string{
		"hop-secret", "CustomIPTV/1.0", "internal.example", "X-Empty", "X-Fallback:",
		"X-Smuggled", "X-Nul", "value\x01", "close",
	} {
		if strings.Contains(block, leaked) {
			t.Errorf("header block leaked %q:\n%s", leaked, block)
		}
	}
}
