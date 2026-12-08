package subtitle

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"
)

// TestASRProxyConnectHeaderLimitFailsClosed pins AGY P1: the CONNECT response
// header used to be parsed with an unbounded bufio.Reader, so a proxy could
// stream header bytes forever during tunnel setup. The bounded header limiter
// must reject the oversized head promptly.
func TestASRProxyConnectHeaderLimitFailsClosed(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	oversized := "HTTP/1.1 200 Connection Established\r\nX-Fill: " +
		strings.Repeat("a", asrProxyConnectHeaderLimit) + "\r\n\r\n"
	go func() {
		_, _ = io.WriteString(server, oversized)
		_, _ = io.Copy(io.Discard, server)
	}()

	done := make(chan error, 1)
	go func() {
		_, err := asrReadProxyConnectResponse(client)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("oversized CONNECT response header was accepted")
		}
		if !errors.Is(err, errASRProxyConnectHeaderTooLarge) {
			t.Fatalf("oversized CONNECT header error = %v, want the header-limit sentinel", err)
		}
		if !strings.Contains(err.Error(), "64 KiB") {
			t.Fatalf("oversized CONNECT header error = %v, want a clear 64 KiB limit message", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("oversized CONNECT response header did not fail closed")
	}
}

// TestASRProxyConnectInterimResponses pins AGY P2: a proxy answering CONNECT
// with a 1xx interim response (for example "100 Continue") used to be rejected
// as a non-2xx failure. Interim responses must be skipped, but a proxy that
// streams them forever must still fail closed.
func TestASRProxyConnectInterimResponses(t *testing.T) {
	interims := func(count int) string {
		var b strings.Builder
		for range count {
			b.WriteString("HTTP/1.1 100 Continue\r\n\r\n")
		}
		return b.String()
	}
	run := func(t *testing.T, stdout string) error {
		t.Helper()
		client, server := net.Pipe()
		defer client.Close()
		defer server.Close()
		go func() {
			_, _ = io.WriteString(server, stdout)
			_, _ = io.Copy(io.Discard, server)
		}()
		done := make(chan error, 1)
		go func() { done <- asrProxyConnectResponse(bufio.NewReader(client)) }()
		select {
		case err := <-done:
			return err
		case <-time.After(2 * time.Second):
			t.Fatal("CONNECT response parsing stalled")
			return nil
		}
	}

	if err := run(t, interims(1)+"HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		t.Fatalf("100 Continue before 200 CONNECT failed: %v", err)
	}
	if err := run(t, interims(asrProxyConnectInterimLimit)+"HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		t.Fatalf("%d interim responses before 200 CONNECT failed: %v", asrProxyConnectInterimLimit, err)
	}
	err := run(t, interims(asrProxyConnectInterimLimit+1)+"HTTP/1.1 200 Connection Established\r\n\r\n")
	if err == nil || !strings.Contains(err.Error(), "1xx") {
		t.Fatalf("more than %d interim responses = %v, want an interim-limit error", asrProxyConnectInterimLimit, err)
	}
	// 101 is not interim for CONNECT and must stay rejected.
	if err := run(t, "HTTP/1.1 101 Switching Protocols\r\n\r\n"); err == nil || !strings.Contains(err.Error(), "HTTP 101") {
		t.Fatalf("101 CONNECT response = %v, want a non-2xx rejection", err)
	}
}

// TestASRProxyConnectHeaderLimiterSwitchesToPassThrough pins the second half of
// AGY P1: after the final response head is accepted, the limiter must become
// pass-through, or origin TLS handshake bytes buffered behind the head would be
// cut off at the header cap.
func TestASRProxyConnectHeaderLimiterSwitchesToPassThrough(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	payload := bytes.Repeat([]byte{0x5a}, 128<<10)
	blob := append([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"), payload...)
	go func() {
		_, _ = server.Write(blob)
		_, _ = io.Copy(io.Discard, server)
	}()

	reader, err := asrReadProxyConnectResponse(client)
	if err != nil {
		t.Fatalf("CONNECT 200 failed: %v", err)
	}
	if reader.Buffered() == 0 {
		t.Fatal("expected tunnel bytes buffered behind the CONNECT head")
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(reader, got); err != nil {
		t.Fatalf("read tunnel payload through the CONNECT reader: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("tunnel payload was altered after the CONNECT head")
	}
}

// providerTranslationTunnelFixture points a provider guard at a local raw TCP
// proxy so the translator CONNECT path is driven without DNS or TLS.
func providerTranslationTunnelFixture(t *testing.T, listener net.Listener) (*providerMetadataGuardTransport, *url.URL) {
	t.Helper()
	rawURL := "http://" + listener.Addr().String()
	proxy, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return newProviderTranslationTestTransport(t, rawURL, "203.0.113.10"), proxy
}

// TestProviderTranslationConnectHeaderLimitFailsClosed pins the same CONNECT
// head budget on the translator tunnel path: dialPinnedTunnel used an uncapped
// bufio.Reader for the proxy's CONNECT answer while the ASR download tunnel was
// already bounded to 64 KiB, so a proxy could stream head bytes forever.
func TestProviderTranslationConnectHeaderLimitFailsClosed(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	oversized := "HTTP/1.1 200 Connection Established\r\nX-Fill: " +
		strings.Repeat("a", asrProxyConnectHeaderLimit) + "\r\n\r\n"
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, oversized)
		_, _ = io.Copy(io.Discard, conn)
	}()

	guard, proxy := providerTranslationTunnelFixture(t, listener)
	_, err = guard.dialPinnedTunnel(t.Context(), proxy, "provider.example.test", netip.MustParseAddr("203.0.113.10"), "443", false)
	if !errors.Is(err, errASRProxyConnectHeaderTooLarge) {
		t.Fatalf("translator CONNECT with an oversized response head = %v, want the 64 KiB CONNECT head limit", err)
	}
}

// TestProviderTranslationConnectAllowsLargeTunnelPayload pins the other half:
// once the 2xx CONNECT head is accepted the limiter must become pass-through,
// or the origin TLS handshake and tunnel payload buffered behind the head
// would be cut off at the 64 KiB header cap.
func TestProviderTranslationConnectAllowsLargeTunnelPayload(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	payload := bytes.Repeat([]byte{0x5a}, 128<<10)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		blob := append([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"), payload...)
		if _, err := conn.Write(blob); err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, conn)
	}()

	guard, proxy := providerTranslationTunnelFixture(t, listener)
	conn, err := guard.dialPinnedTunnel(t.Context(), proxy, "provider.example.test", netip.MustParseAddr("203.0.113.10"), "443", false)
	if err != nil {
		t.Fatalf("translator CONNECT failed: %v", err)
	}
	defer conn.Close()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("reading a 128 KiB tunnel payload after the 2xx CONNECT head = %v; the 64 KiB head cap must turn pass-through", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("tunnel payload was altered after the CONNECT head")
	}
}

// TestASRSOCKS5AuthRejectsWrongVersion pins AGY P1: RFC 1929 §2 requires
// VER=0x01 in the authentication reply. Checking only the status byte accepted
// a non-conforming "0x00 0x00" reply and proceeded to CONNECT.
func TestASRSOCKS5AuthRejectsWrongVersion(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	proxy := &url.URL{
		Scheme: "socks5",
		User:   url.UserPassword("alice", "pw"),
		Host:   "127.0.0.1:1080",
	}
	go func() {
		var greeting [4]byte
		if _, err := io.ReadFull(server, greeting[:]); err != nil {
			return
		}
		// Select the username/password method this test offered.
		if _, err := server.Write([]byte{0x05, 0x02}); err != nil {
			return
		}
		auth := make([]byte, 2+len("alice")+1+len("pw"))
		if _, err := io.ReadFull(server, auth); err != nil {
			return
		}
		// Non-conforming RFC 1929 reply: success status, but VER is 0x00.
		if _, err := server.Write([]byte{0x00, 0x00}); err != nil {
			return
		}
		// A client without the version check proceeds to CONNECT; answer it so
		// that omission fails the assertion instead of timing out.
		var request [10]byte // VER, CMD, RSV, ATYP, IPv4 address, PORT
		if _, err := io.ReadFull(server, request[:]); err != nil {
			return
		}
		_, _ = server.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
	}()

	done := make(chan error, 1)
	go func() {
		done <- asrSOCKS5Tunnel(client, proxy, netip.MustParseAddr("8.8.8.8"), "443")
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "认证应答版本") {
			t.Fatalf("SOCKS5 auth reply with VER=0x00 = %v, want a version error", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SOCKS5 auth reply with VER=0x00 did not fail closed")
	}
}

// TestExtractEmbeddedSubtitlesCueMemoryLimit pins AGY P1: the extracting
// accumulator kept every cue until EOF, so a hostile or unbounded live track
// could exhaust memory. It must stop once the retained payload exceeds the
// in-memory cap and report a descriptive error.
func TestExtractEmbeddedSubtitlesCueMemoryLimit(t *testing.T) {
	ffmpeg := executableFixture(t, "ffmpeg")
	t.Setenv("KANKAN_TEST_OVERSIZE_SUBTITLES", "1")
	media := filepath.Join(t.TempDir(), "media.mkv")
	if err := os.WriteFile(media, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}

	type result struct {
		cues []Cue
		err  error
	}
	done := make(chan result, 1)
	go func() {
		cues, err := ExtractEmbeddedSubtitles(t.Context(), ffmpeg, media, 0)
		done <- result{cues, err}
	}()
	select {
	case got := <-done:
		if got.err == nil || !strings.Contains(got.err.Error(), "内存上限") {
			t.Fatalf("oversized extraction error = %v, want the in-memory cue cap error", got.err)
		}
		if len(got.cues) != 0 {
			t.Fatalf("oversized extraction retained %d cues, want none", len(got.cues))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("ExtractEmbeddedSubtitles did not stop at the in-memory cue cap")
	}
}

// liveHeapAfterCollect returns the live Go heap after a full collection and
// sweep, so a retention assertion measures reachable bytes instead of floating
// garbage or dead spans the concurrent sweeper has not reclaimed yet.
func liveHeapAfterCollect() uint64 {
	debug.FreeOSMemory()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}

// TestExtractEmbeddedSubtitlesCueCountCap pins the XHigh finding: the fixed
// 128-byte per-cue charge tripped the 32 MiB byte budget at 260,111 one-byte
// cues, so a track the cue cap allows was rejected early. Exactly
// maxEmbeddedSubtitleCues one-byte cues must be accepted at ~12.8 MiB, and one
// more must be rejected by the cue-count cap while the child is canceled and
// reaped.
func TestExtractEmbeddedSubtitlesCueCountCap(t *testing.T) {
	ffmpeg := executableFixture(t, "ffmpeg")
	media := filepath.Join(t.TempDir(), "media.mkv")
	if err := os.WriteFile(media, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	extract := func(t *testing.T, cueCount int) ([]Cue, error) {
		t.Helper()
		t.Setenv("KANKAN_TEST_TINY_SUBTITLES", strconv.Itoa(cueCount))
		type result struct {
			cues []Cue
			err  error
		}
		done := make(chan result, 1)
		go func() {
			cues, err := ExtractEmbeddedSubtitles(t.Context(), ffmpeg, media, 0)
			done <- result{cues, err}
		}()
		select {
		case got := <-done:
			return got.cues, got.err
		case <-time.After(60 * time.Second):
			t.Fatal("ExtractEmbeddedSubtitles did not finish at the cue-count boundary")
			return nil, nil
		}
	}

	cues, err := extract(t, maxEmbeddedSubtitleCues)
	if err != nil {
		t.Fatalf("extracting %d one-byte cues = %v, want acceptance under the cue cap", maxEmbeddedSubtitleCues, err)
	}
	if len(cues) != maxEmbeddedSubtitleCues {
		t.Fatalf("extracted %d one-byte cues, want %d", len(cues), maxEmbeddedSubtitleCues)
	}
	if cues[0].Text != "x" || cues[len(cues)-1].Text != "x" {
		t.Fatalf("boundary cue texts = %q..%q, want one-byte cues", cues[0].Text, cues[len(cues)-1].Text)
	}

	cues, err = extract(t, maxEmbeddedSubtitleCues+1)
	if err == nil || !strings.Contains(err.Error(), "条字幕") {
		t.Fatalf("extracting %d one-byte cues = %v, want the cue-count cap error", maxEmbeddedSubtitleCues+1, err)
	}
	if len(cues) != 0 {
		t.Fatalf("over-cap extraction returned %d cues, want none", len(cues))
	}
}

// TestExtractEmbeddedSubtitlesRetainedHeap pins the second XHigh finding:
// 1,019 cues of 32,769-byte texts retained 39.86 MiB because Go rounds each
// per-cue string allocation up to a 40 KiB object. Packing the text into one
// contiguous buffer must keep the retained live heap within the 32 MiB budget,
// while one more such cue must be rejected mid-stream.
func TestExtractEmbeddedSubtitlesRetainedHeap(t *testing.T) {
	const (
		fitCues  = 1019
		overCues = 1024
	)
	ffmpeg := executableFixture(t, "ffmpeg")
	media := filepath.Join(t.TempDir(), "media.mkv")
	if err := os.WriteFile(media, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Allocate the comparison text before the baseline so it does not count as
	// extraction retention.
	cueText := strings.Repeat("x", wideSubtitleCueBytes)

	t.Setenv("KANKAN_TEST_WIDE_SUBTITLES", strconv.Itoa(fitCues))
	baseline := liveHeapAfterCollect()
	cues, err := ExtractEmbeddedSubtitles(t.Context(), ffmpeg, media, 0)
	if err != nil {
		t.Fatalf("extracting %d cues of %d bytes = %v", fitCues, wideSubtitleCueBytes, err)
	}
	if len(cues) != fitCues {
		runtime.KeepAlive(cues)
		t.Fatalf("extracted %d wide cues, want %d", len(cues), fitCues)
	}
	for i, cue := range cues {
		if cue.Text != cueText {
			runtime.KeepAlive(cues)
			t.Fatalf("cue %d text = %d bytes, want %d bytes of %q", i, len(cue.Text), wideSubtitleCueBytes, "x")
		}
	}
	retained := int64(liveHeapAfterCollect()) - int64(baseline)
	// Keep the extracted cues reachable through the measurement; otherwise a
	// dead local lets the GC reclaim their text and hides the retention.
	runtime.KeepAlive(cues)
	t.Logf("retained live heap after GC = %d KiB (budget %d KiB)", retained>>10, int64(maxEmbeddedSubtitleBytes)>>10)
	if retained > maxEmbeddedSubtitleBytes {
		t.Fatalf("extracting %d cues of %d bytes retained %d KiB after GC (budget %d KiB); cue text still pays per-string allocator rounding",
			fitCues, wideSubtitleCueBytes, retained>>10, int64(maxEmbeddedSubtitleBytes)>>10)
	}

	t.Setenv("KANKAN_TEST_WIDE_SUBTITLES", strconv.Itoa(overCues))
	cues, err = ExtractEmbeddedSubtitles(t.Context(), ffmpeg, media, 0)
	if err == nil || !strings.Contains(err.Error(), "内存上限") {
		t.Fatalf("extracting %d cues of %d bytes = %v, want the 32 MiB budget error", overCues, wideSubtitleCueBytes, err)
	}
	if len(cues) != 0 {
		t.Fatalf("over-budget extraction returned %d cues, want none", len(cues))
	}
}

// TestExtractEmbeddedSubtitlesExactPageBoundary pins the final XHigh finding:
// 1,024 cues of 32,719 bytes plus one of 976 bytes total exactly 32 MiB
// unrounded, but Go rounds the finalized []Cue and text string allocations up
// to 8 KiB heap pages, so accepting them retains 8,192 bytes over budget. The
// exact-boundary track must be rejected mid-stream, and the largest track whose
// page-rounded allocations fit the cap must be accepted with the retained live
// heap within 32 MiB.
func TestExtractEmbeddedSubtitlesExactPageBoundary(t *testing.T) {
	// Create the test context before the heap baseline so its one-time
	// allocation cannot masquerade as extraction retention.
	ctx := t.Context()
	ffmpeg := executableFixture(t, "ffmpeg")
	media := filepath.Join(t.TempDir(), "media.mkv")
	if err := os.WriteFile(media, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The 1,024-cue prefix page-rounds to exactly 32 MiB and must be accepted.
	t.Setenv("KANKAN_TEST_EDGE_SUBTITLES", "accept")
	cues, err := ExtractEmbeddedSubtitles(ctx, ffmpeg, media, 0)
	if err != nil {
		runtime.KeepAlive(cues)
		t.Fatalf("extracting the page-aligned 32 MiB boundary track = %v, want acceptance at the cap", err)
	}
	if len(cues) != 1024 {
		runtime.KeepAlive(cues)
		t.Fatalf("extracted %d page-boundary cues, want 1024", len(cues))
	}
	for _, idx := range []int{0, len(cues) - 1} {
		if got := len(cues[idx].Text); got != edgeSubtitleCueBytes {
			runtime.KeepAlive(cues)
			t.Fatalf("cue %d text = %d bytes, want %d", idx, got, edgeSubtitleCueBytes)
		}
	}
	// Measure the heap while the cues are reachable, then drop them and measure
	// again: the difference is precisely what the finalized cues retain, and
	// unrelated test-harness heap drift cancels out of both readings.
	live := liveHeapAfterCollect()
	runtime.KeepAlive(cues)
	cues = nil
	retained := int64(live) - int64(liveHeapAfterCollect())
	t.Logf("page-boundary retained live heap after GC = %d bytes (budget %d bytes)", retained, int64(maxEmbeddedSubtitleBytes))
	if retained > maxEmbeddedSubtitleBytes {
		t.Fatalf("page-aligned 32 MiB boundary retained %d bytes after GC (budget %d bytes); the budget must charge page-rounded allocations",
			retained, int64(maxEmbeddedSubtitleBytes))
	}

	t.Setenv("KANKAN_TEST_EDGE_SUBTITLES", "reject")
	cues, err = ExtractEmbeddedSubtitles(ctx, ffmpeg, media, 0)
	if err == nil || !strings.Contains(err.Error(), "内存上限") {
		runtime.KeepAlive(cues)
		t.Fatalf("extracting the exact 32 MiB page-boundary track = %v, want the 32 MiB budget error", err)
	}
	if len(cues) != 0 {
		t.Fatalf("over-budget boundary extraction returned %d cues, want none", len(cues))
	}
}

// TestCueTextDetachesTrimmedBacking pins the parser-level half of the XHigh
// finding: strings.TrimSpace returns a substring of the padded input, so a
// retained cue used to pin the entire untrimmed backing array. The stored text
// must live outside the input's allocation.
func TestCueTextDetachesTrimmedBacking(t *testing.T) {
	padding := strings.Repeat(" ", 1<<20)
	raw := padding + "visible cue text" + padding
	cues := appendCueAt(nil, 0, time.Second, raw)
	if len(cues) != 1 || cues[0].Text != "visible cue text" {
		t.Fatalf("appendCueAt over %d padded bytes = %+v, want one trimmed cue", len(raw), cues)
	}
	start := uintptr(unsafe.Pointer(unsafe.StringData(raw)))
	end := start + uintptr(len(raw))
	if got := uintptr(unsafe.Pointer(unsafe.StringData(cues[0].Text))); got >= start && got < end {
		t.Fatalf("cue text still aliases the %d-byte padded input; trimming pinned its backing array", len(raw))
	}
}

// TestParseWebVTTDoesNotRetainCuePadding pins the end-to-end parser half:
// with one visible byte behind kilobytes of whitespace per cue, dropping the
// parsed input must leave only the trimmed texts live.
func TestParseWebVTTDoesNotRetainCuePadding(t *testing.T) {
	baseline := liveHeapAfterCollect()
	cues := func() []Cue { return ParseWebVTT(buildPaddedWebVTT()) }()
	if len(cues) != paddedSubtitleCueCount {
		t.Fatalf("ParseWebVTT returned %d cues, want %d", len(cues), paddedSubtitleCueCount)
	}
	for i, cue := range cues {
		if cue.Text != "x" {
			t.Fatalf("cue %d text = %q, want %q", i, cue.Text, "x")
		}
	}
	const maxRetained = 4 << 20
	retained := int64(liveHeapAfterCollect()) - int64(baseline)
	// The cues must stay reachable through the measurement; otherwise the
	// compiler is free to treat them as dead and the GC reclaims their text,
	// hiding the retention this test exists to detect.
	runtime.KeepAlive(cues)
	if retained > maxRetained {
		t.Fatalf("parsing %d padded cues retained %d KiB after GC (budget %d KiB); the trimmed text still pins its padded block",
			paddedSubtitleCueCount, retained>>10, maxRetained>>10)
	}
}

// TestExtractEmbeddedSubtitlesDoesNotRetainCuePadding pins the exact XHigh
// repro at the extraction level: FFmpeg emits one-byte cues padded with
// whitespace, and the accumulator charged only the trimmed byte while
// retaining the whole padded block. Live heap after GC must track the budget.
func TestExtractEmbeddedSubtitlesDoesNotRetainCuePadding(t *testing.T) {
	ffmpeg := executableFixture(t, "ffmpeg")
	t.Setenv("KANKAN_TEST_PADDED_SUBTITLES", "1")
	media := filepath.Join(t.TempDir(), "media.mkv")
	if err := os.WriteFile(media, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}

	baseline := liveHeapAfterCollect()
	cues, err := ExtractEmbeddedSubtitles(t.Context(), ffmpeg, media, 0)
	if err != nil {
		t.Fatalf("ExtractEmbeddedSubtitles = %v", err)
	}
	if len(cues) != paddedSubtitleCueCount {
		t.Fatalf("extracted %d cues, want %d", len(cues), paddedSubtitleCueCount)
	}
	if cues[0].Text != "x" {
		t.Fatalf("first extracted cue text = %q, want %q", cues[0].Text, "x")
	}
	const maxRetained = 4 << 20
	retained := int64(liveHeapAfterCollect()) - int64(baseline)
	// Keep the extracted cues reachable through the measurement; otherwise a
	// dead local lets the GC reclaim the pinned blocks and the test misses the
	// retention it is checking for.
	runtime.KeepAlive(cues)
	if retained > maxRetained {
		t.Fatalf("extracting %d padded cues retained %d KiB after GC (budget %d KiB); trimmed cue text still pins the padded stream",
			paddedSubtitleCueCount, retained>>10, maxRetained>>10)
	}
}

// TestPunctuationRestorerRefreshesStaleCachedModel pins AGY P2: a cached model
// path that was deleted or queued for deferred cleanup used to make
// restoreWithCLI fall back for a full punctuationResolveTTL after the model was
// reinstalled or upgraded into a new directory.
func TestPunctuationRestorerRefreshesStaleCachedModel(t *testing.T) {
	oldNow, oldTTL := punctuationNowFn, punctuationResolveTTL
	t.Cleanup(func() { punctuationNowFn, punctuationResolveTTL = oldNow, oldTTL })
	frozen := time.Now()
	punctuationNowFn = func() time.Time { return frozen }
	punctuationResolveTTL = 30 * time.Second

	// runRestore warms the cache, breaks the cached path with sabotage, installs
	// a fresh ".v2" model within the TTL, and requires the helper to run with it.
	runRestore := func(t *testing.T, sabotage func(t *testing.T, modelDir, cachedModel string) func()) {
		t.Helper()
		modelDir := t.TempDir()
		modelFixture(t, modelDir, punctuationModelDirectory, "model.int8.onnx", "tokens.json")
		marker := filepath.Join(t.TempDir(), "punctuation-ran")
		t.Setenv("KANKAN_SEC_PUNCT_RAN", marker)
		cli := executableFixture(t, punctuationCLIName)

		restorer := NewPunctuationRestorer(modelDir, cli)
		warm := restorer.invocation()
		if warm.bin == "" || warm.model == "" {
			t.Fatalf("initial invocation = %+v, want a resolved helper and model", warm)
		}
		if cleanup := sabotage(t, modelDir, warm.model); cleanup != nil {
			t.Cleanup(cleanup)
		}
		newDir := modelFixture(t, modelDir, punctuationModelDirectory+".v2", "model.int8.onnx", "tokens.json")

		if got := restorer.Restore(t.Context(), "hello world", true); got != "Hello world." {
			t.Fatalf("Restore after reinstall = %q", got)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("helper did not run with the freshly installed model: %v", err)
		}
		restorer.cliMu.Lock()
		cachedModel := restorer.cache.model
		restorer.cliMu.Unlock()
		if want := canonicalPath(filepath.Join(newDir, "model.int8.onnx")); cachedModel != want {
			t.Fatalf("cached model = %q, want %q", cachedModel, want)
		}
	}

	t.Run("deleted cached model", func(t *testing.T) {
		runRestore(t, func(t *testing.T, _, cachedModel string) func() {
			if err := os.RemoveAll(filepath.Dir(cachedModel)); err != nil {
				t.Fatal(err)
			}
			return nil
		})
	})

	t.Run("pending deferred cleanup", func(t *testing.T) {
		runRestore(t, func(t *testing.T, modelDir, cachedModel string) func() {
			asrDirMu.Lock()
			pinID := pinASRPathWithIDLocked(cachedModel)
			asrDirMu.Unlock()
			// Queue the pinned model for deletion; the on-disk tombstone makes
			// discovery skip it until the pin is released.
			if err := DeletePunctuationModelIn(modelDir); err != nil {
				unpinASRPathByID(pinID)
				t.Fatalf("delete pinned punctuation model: %v", err)
			}
			asrDirMu.RLock()
			deferred := isDeferredCleanupPathLocked(cachedModel)
			asrDirMu.RUnlock()
			if !deferred {
				unpinASRPathByID(pinID)
				t.Fatal("pinned model was not queued for deferred cleanup")
			}
			return func() { unpinASRPathByID(pinID) }
		})
	})
}
