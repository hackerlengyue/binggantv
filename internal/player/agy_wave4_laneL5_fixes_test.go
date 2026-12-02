package player

import (
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// AGY Wave-4 Lane L5 re-review finding 1: on Windows, Win32 unifies '/' and
// '\' before opening a path. A file URL whose decoded text is
// `//?/C:/../Videos/clip.mp4` climbs through the device namespace and must be
// rejected, but converting it to the literal `\\?\C:\..\...` spelling first
// made the guard treat it as a verbatim path that skips normalization. The
// forward-slash spelling must be judged before conversion, and the canonical
// spelling after it, so every way of spelling the same target agrees.
func TestAGYWave4LaneL5ReviewWindowsFileURLSeparatorSpelling(t *testing.T) {
	for _, raw := range []string{
		`//?/C:/../Videos/clip.mp4`,
		`file:////?/C:/../Videos/clip.mp4`,
		`file:///?/C:/../Videos/clip.mp4`,
	} {
		if got, err := resolveMediaInput(raw, true); err == nil {
			t.Errorf("resolveMediaInput(%q) = %q, want rejection", raw, got)
		}
		if got, err := ResolveMediaInputForOS(raw, "windows"); err == nil {
			t.Errorf("ResolveMediaInputForOS(%q) = %q, want rejection", raw, got)
		}
		if LocalPlaybackTargetAllowed(raw, "windows") {
			t.Errorf("LocalPlaybackTargetAllowed(%q) = true, want false", raw)
		}
		if target, isLocal, err := prepareExternalTarget(raw, "windows"); err == nil {
			t.Errorf("prepareExternalTarget(%q) = (%q, local=%t), want rejection", raw, target, isLocal)
		}
	}

	// Legitimate Windows file URLs keep their current resolution and stay
	// accepted; the separator guard must not become a blanket rejection.
	for raw, want := range map[string]string{
		`file:///C:/Videos/clip.mp4`:       `C:\Videos\clip.mp4`,
		`file:///?/C:/Videos/clip.mp4`:     `\\?\C:\Videos\clip.mp4`,
		`file://nas/share/clip.mp4`:        `\\nas\share\clip.mp4`,
		`file:///?/UNC/nas/share/clip.mp4`: `\\?\UNC\nas\share\clip.mp4`,
	} {
		got, err := resolveMediaInput(raw, true)
		if err != nil || got != want {
			t.Errorf("resolveMediaInput(%q) = (%q, %v), want %q", raw, got, err, want)
		}
		if !LocalPlaybackTargetAllowed(raw, "windows") {
			t.Errorf("LocalPlaybackTargetAllowed(%q) = false, want true", raw)
		}
	}

	// POSIX never applies the Windows share/namespace rules: the same file URL
	// text is not rejected there, even though Windows refuses it.
	if _, err := resolveMediaInput(`file:////?/C:/../Videos/clip.mp4`, false); err != nil {
		t.Errorf("POSIX resolveMediaInput rejected the path: %v", err)
	}
}

// AGY Wave-4 Lane L5 re-review finding 2: an inconclusive entry sniff must not
// escalate an ordinary MP4 to FFmpeg. A `/clip.mp4` endpoint that answers the
// first GET with 503 and then serves a tail-moov H.264 MP4 without byte-range
// support used to enter the full media probe, which classified it as a cached
// FFmpeg input. Only a confirmed #EXTM3U body prefix may trigger the probe.
func TestAGYWave4LaneL5ReviewInconclusivePrefixKeepsProxyFastPath(t *testing.T) {
	body := laneL5TestH264MP4()
	var mu sync.Mutex
	requests := 0
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		first := requests == 1
		mu.Unlock()
		if first {
			// The entry sniff is the first GET; a transient failure must be
			// inconclusive rather than evidence of HLS.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Accept-Ranges", "none")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method == http.MethodHead {
			return
		}
		_, _ = w.Write(body)
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartSession(t.Context(), StreamOptions{
		URL:                origin.URL + "/clip.mp4",
		HLSPreselect:       true,
		DisableSystemProxy: true,
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()
	if sess.RelayMode != "hls-proxy" {
		t.Fatalf("RelayMode = %q, want hls-proxy after an inconclusive sniff", sess.RelayMode)
	}
	if sess.entryIsPlaylist {
		t.Fatal("inconclusive sniff classified the plain MP4 entry as a playlist")
	}
	if !strings.Contains(sess.LocalURL, "stream.mp4") {
		t.Fatalf("LocalURL = %q, want the native .mp4 proxy fast path", sess.LocalURL)
	}

	// The fast path still serves the MP4 the origin eventually returned.
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(sess.LocalURL)
	if err != nil {
		t.Fatalf("GET %s: %v", sess.LocalURL, err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = HTTP %d, %v", sess.LocalURL, resp.StatusCode, err)
	}
	if string(got) != string(body) {
		t.Fatalf("proxied MP4 body length = %d, want %d", len(got), len(body))
	}
}

// AGY Wave-4 Lane L5 re-review finding 3: the entry-prefix sniff must send the
// exact same effective headers as the full media probe. An origin that serves
// its HLS master only when the dedicated StreamOptions.Referer is present was
// sniffed without that Referer, so it answered with an MP4 and preselection
// never triggered. A `Connection: Referer` nomination must still suppress the
// dedicated field on those requests.
func TestAGYWave4LaneL5ReviewPrefixProbeHonorsDedicatedReferer(t *testing.T) {
	const master = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=1280x720\nch1_720p.m3u8\n"
	const media = "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg1.ts\n"
	const wantReferer = "https://portal.example/watch"
	mp4 := laneL5TestH264MP4()

	var mu sync.Mutex
	var referers []string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		referers = append(referers, r.Header.Get("Referer"))
		mu.Unlock()
		switch r.URL.Path {
		case "/live/ch1.mp4":
			if r.Header.Get("Referer") == wantReferer {
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = io.WriteString(w, master)
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", strconv.Itoa(len(mp4)))
			if r.Method != http.MethodHead {
				_, _ = w.Write(mp4)
			}
		case "/live/ch1_720p.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, media)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer origin.Close()

	newRelay := func(t *testing.T) *RelayServer {
		t.Helper()
		relay := NewRelayServer(false)
		t.Cleanup(func() { _ = relay.Close() })
		return relay
	}

	// With the dedicated Referer, the sniff sees #EXTM3U and preselection runs.
	relay := newRelay(t)
	sess, err := relay.StartSession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/ch1.mp4",
		HLSPreselect:       true,
		Referer:            wantReferer,
		DisableSystemProxy: true,
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()
	if !sess.entryIsPlaylist {
		t.Fatal("dedicated Referer did not reach the entry sniff; HLS preselection did not trigger")
	}
	if !strings.Contains(sess.OriginalURL, "ch1_720p.m3u8") {
		t.Fatalf("OriginalURL = %q, want the preselected variant", sess.OriginalURL)
	}

	// A `Connection: Referer` nomination is hop-by-hop and must win over the
	// dedicated field on the sniff request too.
	mu.Lock()
	referers = nil
	mu.Unlock()
	relayNominated := newRelay(t)
	sessNominated, err := relayNominated.StartSession(t.Context(), StreamOptions{
		URL:                origin.URL + "/live/ch1.mp4",
		HLSPreselect:       true,
		Referer:            wantReferer,
		DisableSystemProxy: true,
		Headers:            map[string]string{"Connection": "Referer"},
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartSession (nominated Referer): %v", err)
	}
	defer sessNominated.Stop()
	mu.Lock()
	sent := append([]string(nil), referers...)
	mu.Unlock()
	if len(sent) == 0 {
		t.Fatal("entry sniff issued no request")
	}
	for _, ref := range sent {
		if ref != "" {
			t.Errorf("nominated Referer reached the origin: %q", ref)
		}
	}
	if sessNominated.entryIsPlaylist {
		t.Fatal("origin served HLS, so the nominated Referer was sent")
	}
}

// AGY Wave-4 Lane L5 re-review finding 4: after an RTSP redirect, the origin's
// Connection nomination is captured outside the header map because the strip
// removes the Connection field itself. The HLS preselection request builder
// recomputed the nomination from the stripped map, so a nominated User-Agent
// was restored as the fallback agent on the first HTTP GET.
func TestAGYWave4LaneL5ReviewRTSPPreselectDropsNominatedUserAgent(t *testing.T) {
	const configuredUA = "Kankan-Secret/1.0"
	const master = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=1280x720\nch1_720p.m3u8\n"

	var mu sync.Mutex
	var seen []http.Header
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, master)
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.startSession(t.Context(), StreamOptions{
		URL:          "rtsp://127.0.0.1/live",
		RTSPRedirect: true,
		HLSPreselect: true,
		UserAgent:    configuredUA,
		Headers: map[string]string{
			"Connection": "User-Agent",
		},
		Timeout: 5 * time.Second,
	}, func(context.Context, string, string) (string, error) {
		return origin.URL + "/live.m3u8", nil
	})
	if err != nil {
		t.Fatalf("startSession: %v", err)
	}
	defer sess.Stop()

	mu.Lock()
	headers := append([]http.Header(nil), seen...)
	mu.Unlock()
	if len(headers) == 0 {
		t.Fatal("HLS preselection sent no HTTP request")
	}
	for _, h := range headers {
		if ua := h.Get("User-Agent"); ua != "" {
			t.Errorf("preselection request carried User-Agent %q, want none", ua)
		}
	}
}

// AGY Wave-4 Lane L5 re-review finding 5: ResolveHLSPreselect is exported and
// used directly, so its redirect policy must honor a Connection nomination on
// same-origin hops too. Go re-adds Referer itself on a 302; without the
// nomination-aware hook the redirected request leaked it.
func TestAGYWave4LaneL5ReviewDirectPreselectRedirectDropsNominatedReferer(t *testing.T) {
	const master = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\nv.m3u8\n"

	var mu sync.Mutex
	var next []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start.m3u8":
			http.Redirect(w, r, "/next.m3u8", http.StatusFound)
		case "/next.m3u8":
			mu.Lock()
			next = append(next, r.Header.Clone())
			mu.Unlock()
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, master)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	resolve := func(t *testing.T, headers map[string]string) http.Header {
		t.Helper()
		res, err := ResolveHLSPreselect(t.Context(), srv.Client(), srv.URL+"/start.m3u8", DPIMain, headers, "")
		if err != nil {
			t.Fatalf("ResolveHLSPreselect: %v", err)
		}
		if res == nil {
			t.Fatal("ResolveHLSPreselect returned no resolution")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(next) == 0 {
			t.Fatal("redirect was not followed")
		}
		h := next[len(next)-1]
		next = next[:len(next)-1]
		return h
	}

	if h := resolve(t, map[string]string{"Connection": "Referer"}); h.Get("Referer") != "" {
		t.Errorf("nominated Referer survived the same-origin redirect: %q", h.Get("Referer"))
	}
	// Control: without the nomination Go's automatic Referer is present, so
	// the assertion above proves the nomination hook removed it.
	if h := resolve(t, nil); h.Get("Referer") == "" {
		t.Error("control redirect carried no Referer; the auto-Referer path was not exercised")
	}
}

// laneL5TestMP4Box builds an ISO BMFF box with a 32-bit size field.
func laneL5TestMP4Box(kind string, payload []byte) []byte {
	box := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(box[:4], uint32(len(box)))
	copy(box[4:8], kind)
	copy(box[8:], payload)
	return box
}

// laneL5TestH264MP4 builds a small structurally valid MP4 with a tail moov
// describing one H.264 video track. Served without byte ranges it is exactly
// the kind of ordinary MP4 that the full media probe escalates to FFmpeg.
func laneL5TestH264MP4() []byte {
	hdlr := make([]byte, 24)
	copy(hdlr[8:12], "vide")
	stsd := make([]byte, 8)
	binary.BigEndian.PutUint32(stsd[4:8], 1) // one sample description entry
	stsd = append(stsd, laneL5TestMP4Box("avc1", make([]byte, 8))...)
	mdia := append(laneL5TestMP4Box("hdlr", hdlr),
		laneL5TestMP4Box("minf", laneL5TestMP4Box("stbl", laneL5TestMP4Box("stsd", stsd)))...)
	moov := laneL5TestMP4Box("moov", laneL5TestMP4Box("trak", laneL5TestMP4Box("mdia", mdia)))

	var out []byte
	out = append(out, laneL5TestMP4Box("ftyp", []byte("isomisom"))...)
	out = append(out, laneL5TestMP4Box("mdat", make([]byte, 2048))...)
	out = append(out, moov...)
	return out
}
