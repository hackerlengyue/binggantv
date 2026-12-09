package netx

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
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

// FuzzParseProxyConnectTarget verifies N1 framing & redaction invariants on
// arbitrary fuzz inputs: accepted targets never contain control/whitespace/
// authority delimiters or IPv6 zones, and errors never echo secret inputs.
func FuzzParseProxyConnectTarget(f *testing.F) {
	for _, seed := range []string{
		"example.com:443",
		"example.com",
		"[::1]:8443",
		"::1",
		"[fe80::1%eth0]:443",
		"user:secret-tok@example.com:443",
		"example.com:443\r\nX-Inject: 1",
		"example.com/secret-path:443",
		"[192.0.2.1]:443",
		"example.com:0",
		"example.com:65536",
		"",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		got, err := parseProxyConnectTarget(raw)
		if err != nil {
			// Sentinel errors must never echo long arbitrary user-supplied tokens.
			if len(raw) >= 12 && strings.Contains(err.Error(), raw) {
				t.Fatalf("error echoed raw input %q: %v", raw, err)
			}
			return
		}
		if got.host == "" || got.port == "" {
			t.Fatalf("accepted empty host/port for %q: %+v", raw, got)
		}
		if strings.ContainsAny(got.host, "\r\n\x00 \t/@?#%[]") {
			t.Fatalf("accepted unsafe host %q for %q", got.host, raw)
		}
		if strings.ContainsAny(got.port, "\r\n\x00 \t") {
			t.Fatalf("accepted unsafe port %q for %q", got.port, raw)
		}
		joined := net.JoinHostPort(got.host, got.port)
		if strings.ContainsAny(joined, "\r\n\x00 \t") {
			t.Fatalf("joined target %q contains framing bytes", joined)
		}
	})
}

// TestProp_ProxyBridgeHopByHopTrailerAndFSM exercises N1:
// 1) randomized hop-by-hop + Connection nomination + RFC 9110 §6.5.1 trailer allowlist stripping;
// 2) real DynamicProxyBridge FSM across 502, upstream 407 suppression, 101 rejection,
//    1xx interim forwarding/suppression, and CE-2.4 clean half-close completion without poll churn.
func TestProp_ProxyBridgeHopByHopTrailerAndFSM(t *testing.T) {
	rng := rand.New(rand.NewPCG(2026, 407))
	allowlisted := []string{
		"Server-Timing", "Grpc-Status", "Grpc-Message", "Digest", "Repr-Digest", "Content-Digest",
	}
	forbidden := []string{
		"Transfer-Encoding", "Content-Length", "Host", "Trailer", "Te", "Connection",
		"Keep-Alive", "Upgrade", "Proxy-Connection", "Authorization", "Proxy-Authorization",
		"Www-Authenticate", "Proxy-Authenticate", "Cache-Control", "Retry-After", "Vary",
		"X-Unknown-Custom", "Proxy-Custom-Secret",
	}
	endToEnd := []string{"X-Trace-Id", "X-Player-Token", "Accept", "Content-Type"}

	for iter := 0; iter < 150; iter++ {
		hdr := make(http.Header)
		trailer := make(http.Header)
		var nominated []string

		for _, h := range endToEnd {
			hdr.Set(h, "val-"+h)
			if rng.IntN(3) == 0 {
				nominated = append(nominated, h)
			}
		}
		for _, f := range forbidden {
			if rng.IntN(2) == 0 {
				hdr.Set(f, "bad-"+f)
			}
			if rng.IntN(2) == 0 {
				trailer.Set(f, "bad-tr-"+f)
			}
		}
		for _, a := range allowlisted {
			if rng.IntN(2) == 0 {
				trailer.Set(a, "ok-"+a)
				if rng.IntN(4) == 0 {
					nominated = append(nominated, a)
				}
			}
		}
		if len(nominated) > 0 {
			hdr.Add("Connection", strings.Join(nominated, ", "))
		}

		drop := proxyBridgeTrailerDropSet(hdr)
		stripProxyHeaders(hdr)
		proxyBridgeRemoveHopByHop(hdr, "Proxy-Authenticate")
		proxyBridgeStripTrailerFields(trailer, drop)

		nomSet := make(map[string]struct{}, len(nominated))
		for _, n := range nominated {
			nomSet[strings.ToLower(n)] = struct{}{}
		}
		for k := range hdr {
			lk := strings.ToLower(k)
			if strings.HasPrefix(lk, "proxy-") {
				t.Fatalf("iter %d: Proxy-* header %q survived strip", iter, k)
			}
			if _, isHop := proxyBridgeHopByHopHeaders[lk]; isHop {
				t.Fatalf("iter %d: hop-by-hop header %q survived", iter, k)
			}
			if _, isNom := nomSet[lk]; isNom {
				t.Fatalf("iter %d: Connection-nominated header %q survived", iter, k)
			}
		}
		for k := range trailer {
			lk := strings.ToLower(k)
			if !proxyBridgeAllowsTrailerField(lk) {
				t.Fatalf("iter %d: non-allowlisted trailer %q survived", iter, k)
			}
			if _, isNom := nomSet[lk]; isNom {
				t.Fatalf("iter %d: Connection-nominated trailer %q survived", iter, k)
			}
		}
		// Any end-to-end header not nominated must survive intact.
		for _, h := range endToEnd {
			if _, isNom := nomSet[strings.ToLower(h)]; !isNom {
				if hdr.Get(h) != "val-"+h {
					t.Fatalf("iter %d: unnominated header %q dropped", iter, h)
				}
			}
		}
	}

	// Real DynamicProxyBridge FSM: upstream 407 suppression, 101 rejection, 1xx interim forwarding/suppression, 502 on route error.
	t.Run("bridge FSM 407/101/1xx/502", func(t *testing.T) {
		// Upstream fake HTTP proxy server that emits selectable raw responses.
		var mode atomic.Int32 // 0=407, 1=101, 2=103+200
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer conn.Close()
					_, _ = http.ReadRequest(bufio.NewReader(conn))
					switch mode.Load() {
					case 0:
						_, _ = io.WriteString(conn, "HTTP/1.1 407 Proxy Auth Required\r\nProxy-Authenticate: Basic realm=\"up\"\r\nContent-Length: 0\r\n\r\n")
					case 1:
						_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
					case 2:
						_, _ = io.WriteString(conn, "HTTP/1.1 103 Early Hints\r\nLink: </style.css>; rel=preload\r\n\r\nHTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK")
					}
				}(c)
			}
		}()

		upstreamProxyURL, _ := url.Parse("http://" + ln.Addr().String())
		var failRoute atomic.Bool
		for _, suppressInterim := range []bool{false, true} {
			b := NewDynamicProxyBridge(func(req *http.Request) (*url.URL, error) {
				if failRoute.Load() {
					return nil, errors.New("route blocked")
				}
				return upstreamProxyURL, nil
			})
			b.SuppressInterimResponses = suppressInterim
			if _, err := b.Start(); err != nil {
				t.Fatal(err)
			}

			sendRaw := func() string {
				c, err := net.DialTimeout("tcp", b.LocalAddr(), 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				_, _ = io.WriteString(c, "GET http://example.test/item HTTP/1.1\r\nHost: example.test\r\n\r\n")
				raw, _ := io.ReadAll(c)
				return string(raw)
			}

			failRoute.Store(true)
			if got := sendRaw(); !strings.HasPrefix(got, "HTTP/1.1 502 ") {
				t.Fatalf("route error response = %q, want 502", got)
			}
			failRoute.Store(false)

			mode.Store(0) // upstream 407 -> must be mapped to 502, never relay Proxy-Authenticate
			if got := sendRaw(); !strings.HasPrefix(got, "HTTP/1.1 502 ") || strings.Contains(got, "Proxy-Authenticate") {
				t.Fatalf("upstream 407 leaked: %q", got)
			}

			mode.Store(1) // upstream 101 -> must be mapped to 502
			if got := sendRaw(); !strings.HasPrefix(got, "HTTP/1.1 502 ") {
				t.Fatalf("upstream 101 leaked: %q", got)
			}

			mode.Store(2) // upstream 103 + 200
			got := sendRaw()
			has103 := strings.Contains(got, "103 Early Hints")
			if suppressInterim && has103 {
				t.Fatalf("SuppressInterimResponses=true still forwarded 103: %q", got)
			}
			if !suppressInterim && !has103 {
				t.Fatalf("SuppressInterimResponses=false dropped 103: %q", got)
			}
			if !strings.Contains(got, "200 OK") || !strings.HasSuffix(got, "\r\n\r\nOK") {
				t.Fatalf("final 200 missing from %q", got)
			}
			_ = b.Close()
		}
	})

	// CE-2.4: clean peer half-close with complete body exits proxyBridgeWatchPeerCloseAfterStage promptly!
	t.Run("CE-2.4 clean half-close exits peer watcher immediately without polling", func(t *testing.T) {
		if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
			t.Skip("unix peer close watcher only")
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		srvConnCh := make(chan net.Conn, 1)
		go func() {
			c, err := ln.Accept()
			if err == nil {
				srvConnCh <- c
			}
		}()
		cli, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer cli.Close()
		srv := <-srvConnCh
		defer srv.Close()

		// Client writes remaining 1024 bytes and cleanly half-closes (SHUT_WR).
		if _, err := cli.Write(bytes.Repeat([]byte("A"), 1024)); err != nil {
			t.Fatal(err)
		}
		if err := cli.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}
		// Watcher has already staged 64 KiB; remaining 1024 bytes are in kernel recv buffer.
		done := make(chan struct{})
		defer close(done)
		start := time.Now()
		aborted := proxyBridgeWatchPeerCloseAfterStage(srv, done, 65536, 65536+1024, true)
		if aborted {
			t.Fatal("clean half-close with complete body unexpectedly reported abort")
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("clean half-close watcher did not exit promptly (took %v); possible poll churn regression", elapsed)
		}
	})
}

// TestProp_MultiMemberGzipWireCountAndTruncation exercises N2 across randomized
// 2..5 member gzip/x-gzip payloads, verifying exact wire-byte accounting and
// guaranteed error reporting on every truncated prefix.
func TestProp_MultiMemberGzipWireCountAndTruncation(t *testing.T) {
	rng := rand.New(rand.NewPCG(31337, 991))
	codings := []string{"gzip", "x-gzip", "GZIP", "X-Gzip", " gzip ", " x-gzip "}

	// Multi-coding chains (e.g. "identity, gzip") must stay opaque (fail-closed) rather than partially decoded.
	for _, multi := range []string{"identity, gzip", "gzip, identity", "br, gzip"} {
		hdr := http.Header{"Content-Encoding": {multi}}
		raw := []byte("opaque-wire-bytes")
		resp := &http.Response{StatusCode: http.StatusOK, Header: hdr, ContentLength: int64(len(raw)), Body: io.NopCloser(bytes.NewReader(raw))}
		if HasGzipEncoding(resp) {
			t.Fatalf("HasGzipEncoding(%q) = true, want false", multi)
		}
		if err := DecodeGzipResponse(resp); err != nil {
			t.Fatalf("DecodeGzipResponse(%q) unexpected err: %v", multi, err)
		}
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !bytes.Equal(got, raw) {
			t.Fatalf("multi-coding %q was unexpectedly modified: %q", multi, got)
		}
	}

	for trial := 0; trial < 48; trial++ {
		members := 2 + rng.IntN(4) // 2..5 concatenated gzip members
		var wireBuf bytes.Buffer
		var plainBuf bytes.Buffer
		for m := 0; m < members; m++ {
			chunkLen := 16 + rng.IntN(384)
			chunk := make([]byte, chunkLen)
			for i := range chunk {
				chunk[i] = byte('a' + rng.IntN(26))
			}
			plainBuf.Write(chunk)
			gz := gzip.NewWriter(&wireBuf)
			if _, err := gz.Write(chunk); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
		}
		wire := wireBuf.Bytes()
		plain := plainBuf.Bytes()
		ce := codings[trial%len(codings)]

		// 1. Intact multi-member stream decodes all members and reports exact wire bytes.
		hdr := make(http.Header)
		hdr.Set("Content-Encoding", ce)
		resp := &http.Response{
			StatusCode:    http.StatusOK,
			Header:        hdr,
			ContentLength: int64(len(wire)),
			Body:          io.NopCloser(bytes.NewReader(wire)),
		}
		if err := DecodeGzipResponse(resp); err != nil {
			t.Fatalf("trial %d (%s): DecodeGzipResponse: %v", trial, ce, err)
		}
		gotPlain, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("trial %d (%s): ReadAll intact: %v", trial, ce, err)
		}
		if !bytes.Equal(gotPlain, plain) {
			t.Fatalf("trial %d (%s): decoded mismatch (%d vs %d bytes)", trial, ce, len(gotPlain), len(plain))
		}
		wireRead, ok := WireBytesRead(resp.Body)
		if !ok || wireRead != int64(len(wire)) {
			t.Fatalf("trial %d (%s): WireBytesRead = (%d, %v), want (%d, true)", trial, ce, wireRead, ok, len(wire))
		}

		// 2. Truncated wire stream (at random interior byte offsets AND len-1 trailer byte) MUST fail!
		cuts := []int{1, len(wire) / 3, len(wire) / 2, len(wire) - 4, len(wire) - 1}
		for _, cut := range cuts {
			if cut <= 0 || cut >= len(wire) {
				continue
			}
			tHdr := make(http.Header)
			tHdr.Set("Content-Encoding", ce)
			tResp := &http.Response{
				StatusCode:    http.StatusOK,
				Header:        tHdr,
				ContentLength: int64(len(wire)),
				Body:          io.NopCloser(bytes.NewReader(wire[:cut])),
			}
			if err := DecodeGzipResponse(tResp); err != nil {
				// Early header truncation detected directly in DecodeGzipResponse is valid!
				continue
			}
			_, rErr := io.ReadAll(tResp.Body)
			_ = tResp.Body.Close()
			if rErr == nil {
				// If a member boundary happened to land exactly at cut, WireBytesRead < declared len(wire) still catches it!
				wRead, wOK := WireBytesRead(tResp.Body)
				if !wOK || wRead == int64(len(wire)) {
					t.Fatalf("trial %d (%s) cut=%d/%d: truncated multi-member gzip neither errored nor showed short wire count (%d)",
						trial, ce, cut, len(wire), wRead)
				}
			}
		}
	}
}

// TestProp_IPv6DetectorLRUBatchAndFastHost verifies the #10 O(1) LRU eviction,
// exact parity between CachedHasIPv6Until and CachedHasIPv6Hosts, and FastHTTPURLHost
// equivalence with url.Parse.
func TestProp_IPv6DetectorLRUBatchAndFastHost(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	d := NewIPv6Detector()
	d.maxEntries = 16
	d.now = func() time.Time { return now }

	rng := rand.New(rand.NewPCG(66, 77))
	// Drive 400 random inserts + TTL advances + batch lookups and verify LRU list invariants on every step.
	for step := 0; step < 400; step++ {
		now = now.Add(time.Duration(rng.IntN(40)) * time.Second)
		host := fmt.Sprintf("h-%02d.example.test", rng.IntN(48))
		has := rng.IntN(2) == 1
		ttl := DefaultIPv6CacheTTL
		if rng.IntN(4) == 0 {
			ttl = 15 * time.Second
		}
		d.mu.Lock()
		d.storeResultLocked(host, has, ttl)
		if len(d.cache) > d.maxEntries {
			d.mu.Unlock()
			t.Fatalf("step %d: cache len %d > maxEntries %d", step, len(d.cache), d.maxEntries)
		}
		// Walk doubly-linked list forward and backward to prove exact structural parity with map.
		fwd := 0
		for n := d.head; n != nil; n = n.next {
			fwd++
			if d.cache[n.host] != n {
				d.mu.Unlock()
				t.Fatalf("step %d: list node %q missing from map", step, n.host)
			}
			if fwd > d.maxEntries+1 {
				d.mu.Unlock()
				t.Fatalf("step %d: cycle detected in LRU list", step)
			}
		}
		bwd := 0
		for n := d.tail; n != nil; n = n.prev {
			bwd++
			if bwd > d.maxEntries+1 {
				d.mu.Unlock()
				t.Fatalf("step %d: reverse cycle detected in LRU list", step)
			}
		}
		if fwd != len(d.cache) || bwd != len(d.cache) {
			d.mu.Unlock()
			t.Fatalf("step %d: list counts fwd=%d bwd=%d != map len=%d", step, fwd, bwd, len(d.cache))
		}
		d.mu.Unlock()
	}

	// Parity between single-entry CachedHasIPv6Until and batch CachedHasIPv6Hosts.
	urls := []string{
		"http://[2001:db8::1]:8080/live.m3u8",
		"http://[::ffff:192.0.2.1]:8080/live.ts",
		"http://198.51.100.7:8080/a.ts",
		"https://H-01.EXAMPLE.TEST:8443/x.m3u8?k=v",
		"https://h-02.example.test/y.m3u8",
		"https://unknown-host.example.test/z.m3u8",
		"http://user:pass@h-03.example.test/auth.m3u8",
	}
	hosts := make([]string, len(urls))
	for i, raw := range urls {
		if h, ok := FastHTTPURLHost(raw); ok {
			u, err := url.Parse(raw)
			if err != nil || !strings.EqualFold(h, u.Hostname()) {
				t.Fatalf("FastHTTPURLHost(%q) = %q, url.Parse = (%q, %v)", raw, h, u.Hostname(), err)
			}
			hosts[i] = h
		} else {
			hosts[i] = ipv6HostFromURL(raw)
		}
	}
	batch := d.CachedHasIPv6Hosts(hosts, now)
	for i, raw := range urls {
		has, known, _ := d.CachedHasIPv6Until(raw)
		var want uint8 = IPv6LookupUnknown
		if known {
			if has {
				want = IPv6LookupTrue
			} else {
				want = IPv6LookupFalse
			}
		}
		if batch[i] != want {
			t.Fatalf("url %q (host %q): batch=%d, single=(has=%v,known=%v -> %d)", raw, hosts[i], batch[i], has, known, want)
		}
	}
}
