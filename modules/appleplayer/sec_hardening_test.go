package appleplayer

// SecFix-11 regression suite: the P0/P1/P2 hardening of the macOS playback
// path. Each test drives the real player through its public Go surface and
// checks the property the fix promises, so a regression fails here rather
// than in an advisory.
//
//	ApplePlayer.swift  — header values rejected on CR/LF/NUL (P0-1, P1-1)
//	KSOptions.swift    — header names validated, hop-by-hop refused,
//	                     protocol_whitelist pinned (P0-1, P1-1, P2-1)
//	SubtitleDecode.swift / Model.swift — length-bounded subtitle headers and
//	                     capped AudioFrame buffers (P2-2, P2-4)
//
// Everything here needs the built dylib, so it skips off macOS; the requests
// themselves go to an in-process httptest server, so it needs no network.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// writeMP4Fixture renders a tiny A/V MP4 with ffmpeg and returns its path,
// skipping the test when ffmpeg is unavailable or lacks the encoder.
func writeMP4Fixture(t *testing.T) string {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required to generate the MP4 fixture")
	}
	tmpPath := t.TempDir() + "/clip.mp4"
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", "4", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-movflags", "+faststart", tmpPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("generate MP4 fixture: %v (%s)", err, out)
	}
	return tmpPath
}

// headerRecorder is an httptest handler that records what the player actually
// put on the wire and then serves a 404, so the test needs no media fixture.
type headerRecorder struct {
	mu      sync.Mutex
	headers []http.Header
	started atomic.Int64
}

func (r *headerRecorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	headers := req.Header.Clone()
	headers.Set("Host", req.Host)
	r.headers = append(r.headers, headers)
	r.mu.Unlock()
	r.started.Add(1)
	http.Error(w, "no media here", http.StatusNotFound)
}

func (r *headerRecorder) snapshot() []http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]http.Header(nil), r.headers...)
}

// waitForRequest blocks until the player has made at least one request, so a
// header assertion does not race the engine's open.
func (r *headerRecorder) waitForRequest(t *testing.T) {
	t.Helper()
	waitFor(t, 10*time.Second, "the player's first HTTP request", func() bool {
		return r.started.Load() > 0
	})
}

// assertNoSmuggledHeaders fails when any recorded request carries a field the
// caller tried to inject through a CRLF in a value, or a framing header whose
// value proves the caller set it.
//
// The checks are value-based, not presence-based: FFmpeg's HTTP client sends
// `Connection: close` and AVFoundation sends `Connection: keep-alive` on their
// own, so `Connection` appearing on the wire says nothing about the caller.
// Only a value the caller chose — a forged Host, a forged Content-Length, the
// proxy credential sentinel, or an injected X-* field — proves the header
// escaped the sanitizer.
func assertNoSmuggledHeaders(t *testing.T, got []http.Header) {
	t.Helper()
	for _, h := range got {
		for _, banned := range []string{"X-Injected", "X-Smuggled", "X-Second"} {
			if v := h.Get(banned); v != "" {
				t.Errorf("request carried injected header %s: %q — interior CRLF reached the wire", banned, v)
			}
		}
		if host := h.Get("Host"); host != "" &&
			!strings.Contains(host, "127.0.0.1") && !strings.Contains(host, "localhost") {
			t.Errorf("request Host = %q, want the server the player opened", host)
		}
		// A GET carries no body, so any Content-Length was forged by the source.
		if v := h.Get("Content-Length"); v != "" && v != "0" {
			t.Errorf("GET request carries forged Content-Length %q", v)
		}
		if v := h.Get("Proxy-Authorization"); strings.Contains(v, hopByHopSentinel) {
			t.Errorf("request carries the caller's Proxy-Authorization: %q", v)
		}
		// No header at all may carry a sentinel the caller planted.
		for name, values := range h {
			for _, v := range values {
				if strings.Contains(v, hopByHopSentinel) || strings.Contains(v, "X-Injected:") ||
					strings.Contains(v, "X-Smuggled:") {
					t.Errorf("header %s carries smuggled text: %q", name, v)
				}
			}
		}
	}
}

// hopByHopSentinel is a value no legitimate transport would ever send, so its
// presence on the wire proves the caller's header reached the request.
const hopByHopSentinel = "secfix11-framing-sentinel"

// TestCRLFHeaderInjectionRejected is the P0-1 / P1-1 regression: a Referer,
// User-Agent or arbitrary header whose value embeds CRLF must never reach
// FFmpeg's request head or AVURLAssetHTTPHeaderFieldsKey. The whole value is
// refused, so the injected field and the truncated original both stay off the
// wire.
func TestCRLFHeaderInjectionRejected(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the player is macOS-only")
	}

	for _, engine := range []string{"ksplayer", "avplayer"} {
		t.Run(engine, func(t *testing.T) {
			rec := &headerRecorder{}
			server := httptest.NewServer(rec)
			defer server.Close()

			p, err := NewPlayer()
			if err != nil {
				t.Fatalf("NewPlayer: %v", err)
			}
			defer func() { _ = p.Close() }()

			if err := p.Open(OpenRequest{
				URL:    server.URL + "/stream.m3u8",
				Engine: engine,
				// Each value smuggles a second header line.
				Referer:   "https://example.com/\r\nX-Injected: evil",
				UserAgent: "TestAgent/1.0\r\nX-Smuggled: yes",
				Headers: map[string]string{
					"X-Second": "value\r\nX-Injected: evil2",
				},
				AutoPlay:   true,
				TimeoutSec: 5,
			}); err != nil {
				t.Fatalf("Open: %v", err)
			}

			// The open must fail (404) but must still have made a request, which
			// is what lets us inspect the wire.
			rec.waitForRequest(t)
			waitFor(t, 10*time.Second, "a terminal state", func() bool {
				s := p.Snapshot().State
				return s == "failed" || s == "ended" || s == "playing"
			})

			got := rec.snapshot()
			t.Logf("%s: %d request(s) recorded", engine, len(got))
			assertNoSmuggledHeaders(t, got)
		})
	}
}

// TestNULInHeaderValueRejected covers the NUL half of P0-1: a value carrying
// a NUL byte truncates the C string FFmpeg builds the request from, which both
// drops the attacker's tail and can split one header into two.
func TestNULInHeaderValueRejected(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the player is macOS-only")
	}

	rec := &headerRecorder{}
	server := httptest.NewServer(rec)
	defer server.Close()

	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	defer func() { _ = p.Close() }()

	if err := p.Open(OpenRequest{
		URL:      server.URL + "/stream.ts",
		Engine:   "ksplayer",
		Referer:  "https://example.com/\x00X-Injected: evil",
		AutoPlay: true,
		Headers:  map[string]string{"X-Smuggled": "a\x00b"},
	}); err != nil {
		t.Fatalf("Open: %v", err)
	}

	rec.waitForRequest(t)
	waitFor(t, 10*time.Second, "a terminal state", func() bool {
		s := p.Snapshot().State
		return s == "failed" || s == "ended" || s == "playing"
	})

	got := rec.snapshot()
	assertNoSmuggledHeaders(t, got)
	for _, h := range got {
		for name, values := range h {
			for _, v := range values {
				if strings.ContainsRune(v, 0) {
					t.Errorf("header %s reached the wire with a NUL byte: %q", name, v)
				}
			}
		}
	}
}

// TestHopByHopHeaderDropped is the framing half of P1-1: a source must not be
// able to set Content-Length, Transfer-Encoding, Connection, Host or the
// proxy-* family, because each one changes what the request means rather than
// what it asks for.
func TestHopByHopHeaderDropped(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the player is macOS-only")
	}

	rec := &headerRecorder{}
	server := httptest.NewServer(rec)
	defer server.Close()

	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	defer func() { _ = p.Close() }()

	if err := p.Open(OpenRequest{
		URL:    server.URL + "/stream.ts",
		Engine: "ksplayer",
		Headers: map[string]string{
			// Every value carries the sentinel: if any of these fields survived
			// the filter, the sentinel shows up on the wire.
			"Content-Length":      hopByHopSentinel,
			"Transfer-Encoding":   hopByHopSentinel,
			"Connection":          hopByHopSentinel,
			"Host":                hopByHopSentinel + ".example",
			"Proxy-Authorization": "Basic " + hopByHopSentinel,
			"TE":                  hopByHopSentinel,
			"Trailer":             hopByHopSentinel,
			"Upgrade":             hopByHopSentinel,
			"X-Allowed":           "kept",
		},
		AutoPlay: true,
	}); err != nil {
		t.Fatalf("Open: %v", err)
	}

	rec.waitForRequest(t)
	waitFor(t, 10*time.Second, "a terminal state", func() bool {
		s := p.Snapshot().State
		return s == "failed" || s == "ended" || s == "playing"
	})

	got := rec.snapshot()
	assertNoSmuggledHeaders(t, got)
	// A benign custom header must still be forwarded: the filter drops the
	// dangerous names, it does not disable custom headers wholesale.
	var sawAllowed bool
	for _, h := range got {
		if h.Get("X-Allowed") == "kept" {
			sawAllowed = true
		}
	}
	if !sawAllowed {
		t.Error("X-Allowed did not reach the wire")
	}
}

// TestInvalidHeaderNameDropped covers the field-name half of P1-1: a name with
// a space, colon or control byte would let one dictionary entry become two
// header lines.
func TestInvalidHeaderNameDropped(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the player is macOS-only")
	}

	rec := &headerRecorder{}
	server := httptest.NewServer(rec)
	defer server.Close()

	p, err := NewPlayer()
	if err != nil {
		t.Fatalf("NewPlayer: %v", err)
	}
	defer func() { _ = p.Close() }()

	if err := p.Open(OpenRequest{
		URL:    server.URL + "/stream.ts",
		Engine: "ksplayer",
		Headers: map[string]string{
			"X-Injected : evil":  "1",
			"X-Injected: evil":   "2",
			"X-Injected\r\nEvil": "3",
		},
		AutoPlay: true,
	}); err != nil {
		t.Fatalf("Open: %v", err)
	}

	rec.waitForRequest(t)
	waitFor(t, 10*time.Second, "a terminal state", func() bool {
		s := p.Snapshot().State
		return s == "failed" || s == "ended" || s == "playing"
	})

	got := rec.snapshot()
	for _, h := range got {
		for name := range h {
			if strings.ContainsAny(name, " \r\n\x00:") && name != "Host" {
				t.Errorf("header name %q reached the wire, want it dropped", name)
			}
		}
	}
	assertNoSmuggledHeaders(t, got)
}

// TestPlaybackHeadersForwarded checks that both native engines preserve valid
// caller headers across the bridge and apply the same whitespace handling.
func TestPlaybackHeadersForwarded(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the player is macOS-only")
	}

	for _, engine := range []string{"ksplayer", "avplayer"} {
		t.Run(engine, func(t *testing.T) {
			rec := &headerRecorder{}
			server := httptest.NewServer(rec)
			defer server.Close()

			p, err := NewPlayer()
			if err != nil {
				t.Fatalf("NewPlayer: %v", err)
			}
			defer func() { _ = p.Close() }()

			if err := p.Open(OpenRequest{
				URL:       server.URL + "/stream.m3u8",
				Engine:    engine,
				Referer:   " https://example.test/watch ",
				UserAgent: " TestAgent/1.0 ",
				Headers:   map[string]string{"X-Allowed": " kept "},
				AutoPlay:  true,
			}); err != nil {
				t.Fatalf("Open: %v", err)
			}

			rec.waitForRequest(t)
			first := rec.snapshot()[0]
			for name, want := range map[string]string{
				"Referer":    "https://example.test/watch",
				"User-Agent": "TestAgent/1.0",
				"X-Allowed":  "kept",
			} {
				if got := first.Get(name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
		})
	}
}

// TestLocalFileStillPlays proves the P2-1 whitelist is not so strict that it
// breaks the app's own use case: an explicitly opened local file must still
// load through the file protocol.
func TestLocalFileStillPlays(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the player is macOS-only")
	}
	if testing.Short() {
		t.Skip("needs an ffmpeg-generated fixture")
	}
	// The fixture is generated the same way TestNonFiniteSeekAndPausedSeek does;
	// reuse ffmpeg when present and skip when it is not, so the suite stays
	// offline and non-flaky.
	path := writeMP4Fixture(t)

	for _, engine := range []string{"ksplayer", "avplayer"} {
		t.Run(engine, func(t *testing.T) {
			p, err := NewPlayer()
			if err != nil {
				t.Fatalf("NewPlayer: %v", err)
			}
			defer func() { _ = p.Close() }()

			if err := p.Open(OpenRequest{
				URL:      path,
				Engine:   engine,
				AutoPlay: true,
				Volume:   0,
				Muted:    true,
			}); err != nil {
				t.Fatalf("Open(%s): %v", path, err)
			}
			var snap PlayerSnapshot
			waitFor(t, 10*time.Second, "local file playback", func() bool {
				snap = p.Snapshot()
				return snap.State == "playing" || snap.State == "ended" || snap.State == "failed"
			})
			if snap.State == "failed" {
				t.Fatalf("local file failed on %s: %s — the file whitelist must admit an opened file",
					engine, snap.Error)
			}
		})
	}
}
