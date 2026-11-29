package player

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kankan/internal/model"
)

// TestRound58AuditRelayCloseReleasesBlockedDownstream proves RelayServer.Close
// cannot hang on (or leak) a handler that is blocked writing to a client which
// stopped reading: after the graceful Shutdown window it must force-close the
// server so the stuck write fails and the connection is released.
func TestRound58AuditRelayCloseReleasesBlockedDownstream(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp2t")
		chunk := bytes.Repeat([]byte{0x47}, 32<<10)
		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			default:
			}
		}
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	sess, err := relay.StartHTTPProxySession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live.ts",
		HTTPClient:         origin.Client(),
		DisableSystemProxy: true,
		Timeout:            5 * time.Second,
	})
	if err != nil || sess == nil {
		t.Fatalf("StartHTTPProxySession: sess=%v err=%v", sess != nil, err)
	}
	local, err := url.Parse(sess.LocalURL)
	if err != nil {
		t.Fatalf("parse local url: %v", err)
	}

	conn, err := net.Dial("tcp", local.Host)
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", local.RequestURI(), local.Host); err != nil {
		t.Fatalf("write request: %v", err)
	}
	// Never read from conn: the relay handler must block on its downstream write.

	closed := make(chan error, 1)
	started := time.Now()
	go func() { closed <- relay.Close() }()
	select {
	case closeErr := <-closed:
		// A stalled handler makes Shutdown report its grace-period timeout; that
		// error is expected and the force-close still has to release the conn.
		_ = closeErr
	case <-time.After(8 * time.Second):
		t.Fatal("RelayServer.Close blocked on a stalled downstream connection")
	}
	if elapsed := time.Since(started); elapsed > 8*time.Second {
		t.Fatalf("RelayServer.Close took %s", elapsed)
	}

	// The force-closed connection must reach the client promptly. A timeout here
	// means the connection was leaked instead of closed.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 32<<10)
	for drained := 0; ; {
		n, rErr := conn.Read(buf)
		drained += n
		if rErr != nil {
			if nerr, ok := rErr.(net.Error); ok && nerr.Timeout() {
				t.Fatal("relay left a blocked downstream connection open after Close")
			}
			break
		}
		if drained > 64<<20 {
			t.Fatal("relay kept streaming to a closed session")
		}
	}
}

// TestRound58AuditFusionRapidStepsDoNotHardSeek covers the premature hard-seek
// regression: repeated Step calls from UI rebuilds inside one 2s micro-rate
// window must not be counted as failed corrections, while completed windows
// that genuinely fail to narrow drift still escalate.
func TestRound58AuditFusionRapidStepsDoNotHardSeek(t *testing.T) {
	video, audio, engine, clock := round55NewScheduledFusion()
	target := engine.TargetAudioPosition(video.curPos())
	seekBaseline := len(audio.seekCalls())

	// Ten ticks inside the same 2s window, 1ms apart, with a constant 400ms gap.
	audio.setPos(target + 400*time.Millisecond)
	for tick := 0; tick < 10; tick++ {
		clock.Advance(time.Millisecond)
		audio.setPos(target + 400*time.Millisecond)
		drift, corrected := engine.Step()
		if !corrected || drift != 400 {
			t.Fatalf("tick %d: drift=%g corrected=%t, want 400/true", tick, drift, corrected)
		}
	}
	if got := audio.seekCalls(); len(got) != seekBaseline {
		t.Fatalf("rapid Step calls performed a hard seek: %v", got)
	}
	if engine.ineffectiveCorrectionCount != 0 {
		t.Fatalf("rapid Step calls counted as failed corrections: %d", engine.ineffectiveCorrectionCount)
	}
	if audio.curRate() != 0.95 {
		t.Fatalf("audio rate after rapid ticks = %g, want 0.95", audio.curRate())
	}

	// Two genuinely completed windows that fail to narrow drift must not seek yet.
	for attempt := 1; attempt <= 2; attempt++ {
		clock.Advance(2 * time.Second)
		audio.setPos(target + 400*time.Millisecond)
		if drift, corrected := engine.Step(); !corrected || drift != 400 {
			t.Fatalf("completed window %d: drift=%g corrected=%t, want 400/true", attempt, drift, corrected)
		}
		if got := audio.seekCalls(); len(got) != seekBaseline {
			t.Fatalf("hard seek after only %d completed windows: %v", attempt, got)
		}
	}
	if engine.ineffectiveCorrectionCount != 2 {
		t.Fatalf("ineffective count after two windows = %d, want 2", engine.ineffectiveCorrectionCount)
	}

	// The third completed window escalates to a hard seek on the calibrated target.
	clock.Advance(2 * time.Second)
	audio.setPos(target + 400*time.Millisecond)
	if _, corrected := engine.Step(); !corrected {
		t.Fatal("expected the third ineffective window to escalate")
	}
	if got := audio.seekCalls(); len(got) != seekBaseline+1 {
		t.Fatalf("seeks after three completed windows = %v, want one escalation seek", got)
	}
	if audio.curPos() != target || audio.curRate() != 1.0 {
		t.Fatalf("escalation left audio=%s rate=%g, want %s at 1.0", audio.curPos(), audio.curRate(), target)
	}
}

// TestRound58AuditFusionExtremeDriftSeeksImmediately keeps the one case that
// must bypass the 2s window: drift beyond 1.5s.
func TestRound58AuditFusionExtremeDriftSeeksImmediately(t *testing.T) {
	video, audio, engine, _ := round55NewScheduledFusion()
	target := engine.TargetAudioPosition(video.curPos())

	audio.setPos(target + 300*time.Millisecond)
	if _, corrected := engine.Step(); !corrected {
		t.Fatal("expected a micro-rate correction to open a window")
	}
	audio.setPos(target + 1600*time.Millisecond)
	drift, corrected := engine.Step()
	if !corrected || drift != 1600 {
		t.Fatalf("extreme drift step: drift=%g corrected=%t, want 1600/true", drift, corrected)
	}
	if audio.curPos() != target {
		t.Fatalf("extreme drift did not hard seek: audio=%s, want %s", audio.curPos(), target)
	}
	if engine.correctingRole != "" || engine.ineffectiveCorrectionCount != 0 {
		t.Fatalf("post-seek state: role=%q count=%d, want empty/0", engine.correctingRole, engine.ineffectiveCorrectionCount)
	}
}

// TestRound58AuditCatchupFiniteness verifies that only completed past archives
// count as finite: live-following catchup and open/ongoing shift windows must
// keep rolling HLS segments instead of retaining every segment forever.
func TestRound58AuditCatchupFiniteness(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	pastStart := now.Add(-2 * time.Hour)
	pastEnd := now.Add(-time.Hour)
	futureEnd := now.Add(time.Hour)

	shiftCh := model.Channel{model.KeyURL: "http://example.test/live/index.m3u8", model.KeyCatchup: "shift"}
	plainCh := model.Channel{model.KeyURL: "http://example.test/live/index.m3u8"}

	for _, tc := range []struct {
		name        string
		ch          model.Channel
		start, end  time.Time
		followsLive bool
		want        bool
	}{
		{"live-following shift", shiftCh, pastStart, futureEnd, true, false},
		{"shift without an end", shiftCh, pastStart, time.Time{}, true, false},
		{"shift end still airing", shiftCh, pastStart, futureEnd, false, false},
		{"shift end exactly now", shiftCh, pastStart, now, false, false},
		{"shift completed archive", shiftCh, pastStart, pastEnd, false, true},
		{"programme completed archive", plainCh, pastStart, pastEnd, false, true},
		{"programme without an end", plainCh, pastStart, time.Time{}, false, false},
		{"programme still airing", plainCh, pastStart, futureEnd, false, false},
		{"malformed window", plainCh, pastEnd, pastStart, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsFiniteCatchup(tc.ch, "", "", tc.start, tc.end, now, tc.followsLive); got != tc.want {
				t.Fatalf("IsFiniteCatchup = %t, want %t", got, tc.want)
			}
			sess := &LookBackSession{
				ProgramStart:        tc.start,
				ProgramEnd:          tc.end,
				IsShift:             tc.ch[model.KeyCatchup] == "shift",
				FollowsLiveTimeline: tc.followsLive,
			}
			if got := sess.IsFinite(now); got != tc.want {
				t.Fatalf("LookBackSession.IsFinite = %t, want %t", got, tc.want)
			}
		})
	}

	if (*LookBackSession)(nil).IsFinite(now) {
		t.Fatal("nil LookBackSession must not be finite")
	}
	// A config-level shift default behaves like the channel-level rule.
	if IsFiniteCatchup(plainCh, "shift", "", pastStart, pastEnd, now, false) != true {
		t.Fatal("config-level shift archive should be finite")
	}
	if IsFiniteCatchup(plainCh, "shift", "", pastStart, now.Add(time.Minute), now, false) {
		t.Fatal("config-level shift with a future end must stay live")
	}
}

// TestRound58AuditCatchupHLSRetention asserts the FFmpeg muxer keeps bounded
// rolling segments unless the stream is a confirmed finite archive.
func TestRound58AuditCatchupHLSRetention(t *testing.T) {
	live := StreamOptions{URL: "http://example.test/live/index.m3u8"}
	args := strings.Join(BuildFFmpegHLSArgs(live, live.URL, "seg_%05d.ts", "index.m3u8", false), "\n")
	if strings.Contains(args, "-hls_list_size\n0\n") || strings.Contains(args, "-hls_playlist_type\nevent") {
		t.Fatalf("live-following stream kept an EVENT playlist:\n%s", args)
	}
	if !strings.Contains(args, "delete_segments") {
		t.Fatalf("live-following stream does not delete segments:\n%s", args)
	}

	finite := StreamOptions{URL: "http://example.test/archive.mp4", IsFinite: true}
	args = strings.Join(BuildFFmpegHLSArgs(finite, finite.URL, "seg_%05d.ts", "index.m3u8", false), "\n")
	if !strings.Contains(args, "-hls_list_size\n0\n") || !strings.Contains(args, "-hls_playlist_type\nevent") {
		t.Fatalf("finite archive lost its EVENT playlist:\n%s", args)
	}
	if strings.Contains(args, "delete_segments") {
		t.Fatalf("finite archive unexpectedly deletes segments:\n%s", args)
	}
}

// TestRound58AuditFFmpegHeaderInjectionBlocked ensures CRLF/control-byte
// payloads can never forge extra HTTP header lines in FFmpeg arguments.
func TestRound58AuditFFmpegHeaderInjectionBlocked(t *testing.T) {
	const payload = "\r\nX-Injected: evil"
	opts := StreamOptions{
		URL:       "http://example.test/live/index.m3u8",
		UserAgent: "Kankan/1.0" + payload,
		Referer:   "http://portal.example/" + payload,
		Headers: map[string]string{
			"X-Good":              "ok",
			"X-Bad" + payload:     "value",
			"X-Control\x01Value":  "v",
			"X-Invalid\x01Header": "v",
			"X-BadValue":          "value\x01",
		},
	}
	args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)

	var uaValue, headerValue string
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "-user_agent":
			uaValue = args[i+1]
		case "-headers":
			headerValue = args[i+1]
		}
	}
	if uaValue == "" {
		t.Fatal("missing -user_agent argument")
	}
	if strings.ContainsAny(uaValue, "\r\n\x00") {
		t.Fatalf("user agent still carries line terminators: %q", uaValue)
	}
	if headerValue == "" {
		t.Fatal("missing -headers argument")
	}
	if !strings.HasSuffix(headerValue, "\r\n") {
		t.Fatalf("header block not line terminated: %q", headerValue)
	}
	lines := strings.Split(strings.TrimSuffix(headerValue, "\r\n"), "\r\n")
	if len(lines) != 2 { // Referer + X-Good only
		t.Fatalf("header block gained forged lines: %q", lines)
	}
	for _, line := range lines {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "x-injected") {
			t.Fatalf("injected header line survived: %q", line)
		}
		if strings.ContainsAny(line, "\x00") {
			t.Fatalf("header line carries NUL: %q", line)
		}
	}
	if lines[0] != "Referer: http://portal.example/X-Injected: evil" || lines[1] != "X-Good: ok" {
		t.Fatalf("sanitized headers = %q", lines)
	}

	if _, ok := sanitizeHeaderValue("bad\x01value"); ok {
		t.Fatal("control byte accepted as a header value")
	}
	if _, ok := sanitizeHeaderName("Bad Header"); ok {
		t.Fatal("invalid header name accepted")
	}
	if got, ok := sanitizeHeaderValue("a\r\nb\x00c"); !ok || got != "abc" {
		t.Fatalf("sanitizeHeaderValue = %q/%t, want abc/true", got, ok)
	}
	if got := sanitizedUserAgent(" \x01 "); got != "" {
		t.Fatalf("control-only user agent = %q, want empty fallback", got)
	}
}

// TestRound58AuditDetectRTSPRedirectSanitizesUserAgent checks the raw RTSP
// DESCRIBE wire request cannot be split by an injected user agent.
func TestRound58AuditDetectRTSPRedirectSanitizesUserAgent(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	requests := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 4096)
		n, _ := c.Read(buf)
		requests <- string(buf[:n])
		_, _ = io.WriteString(c, "RTSP/1.0 200 OK\r\nCSeq: 1\r\n\r\n")
	}()

	redir, err := DetectRTSPRedirect(context.Background(), "rtsp://"+ln.Addr().String()+"/stream", "Evil\r\nX-Injected: 1")
	if err != nil || redir != "" {
		t.Fatalf("DetectRTSPRedirect = %q/%v, want empty/nil", redir, err)
	}
	select {
	case req := <-requests:
		if strings.Contains(req, "\r\nX-Injected:") {
			t.Fatalf("raw RTSP request contains an injected header:\n%s", req)
		}
		if !strings.Contains(req, "User-Agent: ") {
			t.Fatalf("raw RTSP request lost its user agent:\n%s", req)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fake RTSP server never received the DESCRIBE request")
	}
}

// TestRound58AuditDetectRTSPRedirectBounds ensures hostile servers cannot make
// the redirect probe read unbounded data or header lines.
func TestRound58AuditDetectRTSPRedirectBounds(t *testing.T) {
	run := func(t *testing.T, respond func(c net.Conn)) {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			buf := make([]byte, 1024)
			_, _ = c.Read(buf)
			respond(c)
		}()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		started := time.Now()
		redir, err := DetectRTSPRedirect(ctx, "rtsp://"+ln.Addr().String()+"/stream", "Kankan/1.0")
		if err != nil {
			t.Fatalf("DetectRTSPRedirect error: %v", err)
		}
		if redir != "" {
			t.Fatalf("oversized redirect response accepted: %q", redir)
		}
		if elapsed := time.Since(started); elapsed > 3*time.Second {
			t.Fatalf("bounded probe took %s", elapsed)
		}
	}

	t.Run("endless header block", func(t *testing.T) {
		run(t, func(c net.Conn) {
			_, _ = io.WriteString(c, "RTSP/1.0 302 Moved\r\n")
			line := "X-Pad: " + strings.Repeat("p", 400) + "\r\n"
			for range 200 {
				if _, err := io.WriteString(c, line); err != nil {
					return
				}
			}
		})
	})

	t.Run("oversized status line", func(t *testing.T) {
		run(t, func(c net.Conn) {
			_, _ = io.WriteString(c, "RTSP/1.0 302 "+strings.Repeat("x", 64<<10))
		})
	})

	t.Run("location past the header cap is ignored", func(t *testing.T) {
		run(t, func(c net.Conn) {
			_, _ = io.WriteString(c, "RTSP/1.0 302 Moved\r\n")
			for i := 0; i < rtspProbeHeaderLimit+8; i++ {
				_, _ = io.WriteString(c, "X-Pad: p\r\n")
			}
			_, _ = io.WriteString(c, "Location: rtsp://evil.example/stream\r\n\r\n")
		})
	})

	t.Run("location inside the header cap is followed", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			buf := make([]byte, 1024)
			_, _ = c.Read(buf)
			_, _ = io.WriteString(c, "RTSP/1.0 302 Moved\r\nCSeq: 1\r\nLocation: rtsp://edge.example:554/stream2\r\n\r\n")
		}()
		redir, err := DetectRTSPRedirect(context.Background(), "rtsp://"+ln.Addr().String()+"/stream", "Kankan/1.0")
		if err != nil || redir != "rtsp://edge.example:554/stream2" {
			t.Fatalf("DetectRTSPRedirect = %q/%v", redir, err)
		}
	})
}

// TestRound58AuditBoundedFFprobeOutput verifies the probe stdout cap keeps the
// first 4 MiB and never fails the child for writing more.
func TestRound58AuditBoundedFFprobeOutput(t *testing.T) {
	w := &boundedOutputWriter{limit: 8}
	n, err := w.Write([]byte("0123456789"))
	if n != 10 || err != nil {
		t.Fatalf("Write = %d/%v, want 10/nil", n, err)
	}
	if string(w.buf) != "01234567" {
		t.Fatalf("bounded buffer = %q, want first 8 bytes", w.buf)
	}
	if n, err := w.Write([]byte("more")); n != 4 || err != nil {
		t.Fatalf("second Write = %d/%v, want 4/nil", n, err)
	}
	if string(w.buf) != "01234567" {
		t.Fatalf("bounded buffer grew past its limit: %q", w.buf)
	}
}

// TestRound58AuditLocalHLSSegmentsStreamFromDisk covers handleLocalHLS serving
// media segments through ServeContent (range support) instead of os.ReadFile.
func TestRound58AuditLocalHLSSegmentsStreamFromDisk(t *testing.T) {
	dir := t.TempDir()
	segment := bytes.Repeat([]byte("ts"), 4096)
	if err := os.WriteFile(filepath.Join(dir, "seg_00000.ts"), segment, 0o600); err != nil {
		t.Fatal(err)
	}
	relay := NewRelayServer(false)
	sess := &Session{tempDir: dir}
	relay.sessions["demo-a"] = sess

	req := httptest.NewRequest(http.MethodGet, "/hls/demo-a/seg_00000.ts", nil)
	req.Header.Set("Range", "bytes=4-11")
	rr := httptest.NewRecorder()
	relay.handleLocalHLS(rr, req)

	if rr.Code != http.StatusPartialContent {
		t.Fatalf("ranged segment status = %d, want 206\n%s", rr.Code, rr.Body.String())
	}
	if got := rr.Body.String(); got != string(segment[4:12]) {
		t.Fatalf("ranged segment body = %q, want %q", got, segment[4:12])
	}
	if ct := rr.Header().Get("Content-Type"); ct != "video/mp2t" {
		t.Fatalf("segment content type = %q, want video/mp2t", ct)
	}
	// Only the 8 body bytes actually written for the ranged response count
	// toward the session's transferred bytes, not the full segment size.
	if sess.TotalBytes() != 8 {
		t.Fatalf("recorded bytes after ranged response = %d, want 8", sess.TotalBytes())
	}

	full := httptest.NewRecorder()
	relay.handleLocalHLS(full, httptest.NewRequest(http.MethodGet, "/hls/demo-a/seg_00000.ts", nil))
	if full.Code != http.StatusOK || !bytes.Equal(full.Body.Bytes(), segment) {
		t.Fatalf("full segment status=%d len=%d, want 200/%d", full.Code, full.Body.Len(), len(segment))
	}
	if want := int64(8 + len(segment)); sess.TotalBytes() != want {
		t.Fatalf("recorded bytes after full response = %d, want %d", sess.TotalBytes(), want)
	}
}

// TestRound58AuditPlaylistWritesStillSucceed checks the write-deadline wrapper
// left the FFmpeg playlist marker path untouched.
func TestRound58AuditPlaylistWritesStillSucceed(t *testing.T) {
	dir := t.TempDir()
	playlist := "#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:2,\nseg_00000.ts\n"
	if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte(playlist), 0o600); err != nil {
		t.Fatal(err)
	}
	relay := NewRelayServer(false)
	relay.sessions["demo-b"] = &Session{tempDir: dir}
	rr := httptest.NewRecorder()
	relay.handleLocalHLS(rr, httptest.NewRequest(http.MethodGet, "/hls/demo-b/index.m3u8", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("playlist status = %d", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "#EXT-X-APP APTV") || !strings.Contains(body, "#EXT-X-APTV-TYPE live") {
		t.Fatalf("live playlist markers missing:\n%s", body)
	}
	if !strings.Contains(rr.Header().Get("Content-Type"), "mpegurl") {
		t.Fatalf("playlist content type = %q", rr.Header().Get("Content-Type"))
	}
}
