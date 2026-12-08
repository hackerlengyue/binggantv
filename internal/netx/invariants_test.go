package netx

import (
	"math"
	"math/rand/v2"
	"net"
	"strings"
	"testing"
	"time"
)

func TestInvariantHLSPrefixScannerChunkSplitInvariance(t *testing.T) {
	samples := []string{
		"#EXTM3U\n#EXT-X-VERSION:3\n",
		"\xef\xbb\xbf#EXTM3U\r\n#EXTINF:6,\r\nseg.ts\r\n",
		"   \t\r\n\u2000#EXTM3U \t\n",
		"#EXTM3U url-tvg=\"http://example.com/epg.xml\"\n",
		"<html><body>not hls</body></html>",
		"\xef\xbb\xbf\xef\xbb\xbf#EXTM3U\n",
		"#EXTM3U\r",
		"#EXTM3",
		"",
	}
	rng := rand.New(rand.NewPCG(7, 13))
	for _, sample := range samples {
		raw := []byte(sample)
		var whole HLSPrefixScanner
		want := whole.Feed(raw)

		// Single-byte feeding must match whole-buffer feeding.
		var byByte HLSPrefixScanner
		var gotByte HLSPrefixState
		for i := range raw {
			gotByte = byByte.Feed(raw[i : i+1])
		}
		if gotByte != want {
			t.Fatalf("sample %q: 1-byte feed = %v, whole = %v", sample, gotByte, want)
		}

		// 20 random chunk splits must all match whole-buffer feeding.
		for trial := range 20 {
			var s HLSPrefixScanner
			var got HLSPrefixState
			for off := 0; off < len(raw); {
				step := 1 + rng.IntN(max(1, len(raw)-off))
				if step > 5 {
					step = 1 + rng.IntN(5)
				}
				end := min(len(raw), off+step)
				got = s.Feed(raw[off:end])
				off = end
			}
			if got != want {
				t.Fatalf("sample %q trial %d: random split = %v, whole = %v", sample, trial, got, want)
			}
		}
	}
}

func TestInvariantUAExprControlAndDELRejection(t *testing.T) {
	for b := 0; b <= 0x1f; b++ {
		expr := "Mozilla/5.0 " + string(rune(b)) + "Test"
		if err := ValidateUAExpr(expr); err == nil {
			t.Fatalf("ValidateUAExpr accepted control byte 0x%02x", b)
		}
		if _, err := EvaluateUAExpr(expr, rand.New(rand.NewPCG(1, 2)), 256); err == nil {
			t.Fatalf("EvaluateUAExpr accepted control byte 0x%02x", b)
		}
	}
	// DEL (0x7f) must also be rejected.
	if err := ValidateUAExpr("Agent\x7fName"); err == nil {
		t.Fatal("ValidateUAExpr accepted DEL (0x7f)")
	}
	if _, err := EvaluateUAExpr("Agent\x7fName", rand.New(rand.NewPCG(1, 2)), 256); err == nil {
		t.Fatal("EvaluateUAExpr accepted DEL (0x7f)")
	}

	// Valid expressions must never emit control bytes or DEL and must respect maxLen.
	rng := rand.New(rand.NewPCG(100, 200))
	exprs := []string{
		"Kankan/[0-9]{1,2}.[0-9] (Linux|Darwin|Windows)",
		"Player/[A-Za-z0-9_-]{3,8}",
	}
	for _, expr := range exprs {
		if err := ValidateUAExpr(expr); err != nil {
			t.Fatalf("ValidateUAExpr(%q) failed: %v", expr, err)
		}
		for range 50 {
			out, err := EvaluateUAExpr(expr, rng, 64)
			if err != nil {
				t.Fatalf("EvaluateUAExpr(%q) failed: %v", expr, err)
			}
			if len(out) > 64 {
				t.Fatalf("EvaluateUAExpr(%q) len=%d > 64", expr, len(out))
			}
			for i := 0; i < len(out); i++ {
				if out[i] < 0x20 || out[i] == 0x7f {
					t.Fatalf("EvaluateUAExpr(%q) emitted unsafe byte 0x%02x in %q", expr, out[i], out)
				}
			}
		}
	}
}

func TestInvariantParseProxyConnectTargetFramingAndRedaction(t *testing.T) {
	// Invalid targets (controls, whitespace, userinfo, paths, zones, bad ports) must be rejected
	// without echoing secret fragments in the error text.
	bad := []string{
		"",
		"example.com:443\r\nX-Injected: 1",
		"user:secret-pass@example.com:443",
		"example.com/secret-path:443",
		"[fe80::1%eth0]:443",
		"fe80::1%eth0",
		"[192.0.2.1]:443",
		"example.com:0",
		"example.com:70000",
		"example.com:abc",
	}
	for _, raw := range bad {
		if got, err := parseProxyConnectTarget(raw); err == nil {
			t.Fatalf("parseProxyConnectTarget(%q) = %+v, want error", raw, got)
		} else if strings.Contains(err.Error(), "secret-pass") || strings.Contains(err.Error(), "secret-path") {
			t.Fatalf("parseProxyConnectTarget(%q) leaked input in error: %v", raw, err)
		}
	}

	// Valid targets must format cleanly via net.JoinHostPort with no control bytes.
	good := []struct {
		raw      string
		wantHost string
		wantPort string
	}{
		{"example.com:443", "example.com", "443"},
		{"example.com", "example.com", "443"},
		{"[::1]:8443", "::1", "8443"},
		{"::1", "::1", "443"},
		{"[::ffff:192.0.2.4]:443", "::ffff:192.0.2.4", "443"},
	}
	for _, tc := range good {
		got, err := parseProxyConnectTarget(tc.raw)
		if err != nil {
			t.Fatalf("parseProxyConnectTarget(%q) unexpected error: %v", tc.raw, err)
		}
		if got.host != tc.wantHost || got.port != tc.wantPort {
			t.Fatalf("parseProxyConnectTarget(%q) = (%q, %q), want (%q, %q)", tc.raw, got.host, got.port, tc.wantHost, tc.wantPort)
		}
		joined := net.JoinHostPort(got.host, got.port)
		if strings.ContainsAny(joined, "\r\n \t") {
			t.Fatalf("joined target %q contains framing bytes", joined)
		}
	}
}

func TestInvariantSpeedSamplerNonNegativeFiniteStability(t *testing.T) {
	s := NewSpeedSampler(2*time.Second, 32)
	rng := rand.New(rand.NewPCG(314, 159))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var total int64

	checkFiniteNonNeg := func(step int) {
		t.Helper()
		bps := s.BytesPerSecond()
		if math.IsNaN(bps) || math.IsInf(bps, 0) || bps < 0 {
			t.Fatalf("step %d: BytesPerSecond() = %v, want finite >= 0", step, bps)
		}
	}

	for step := range 200 {
		switch rng.IntN(5) {
		case 0: // burst
			now = now.Add(time.Duration(1+rng.IntN(20)) * time.Millisecond)
			total += int64(rng.IntN(1 << 20))
			s.RecordTotal(total, now)
		case 1: // stall (no new bytes)
			now = now.Add(time.Duration(500+rng.IntN(2500)) * time.Millisecond)
			s.RecordTotal(total, now)
		case 2: // counter reset / regression
			now = now.Add(100 * time.Millisecond)
			total = int64(rng.IntN(1024))
			s.RecordTotal(total, now)
		case 3: // direct delta (including edge zero/negative deltas)
			now = now.Add(50 * time.Millisecond)
			delta := int64(rng.IntN(65536)) - 1000
			elapsed := time.Duration(rng.IntN(200)) * time.Millisecond
			s.RecordDelta(delta, elapsed, now)
		case 4: // explicit reset
			s.Reset()
			total = 0
		}
		checkFiniteNonNeg(step)
	}
}
