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

// AGY Wave-4 Lane L4 re-review finding 1: the external launcher judged the
// original spelling of a Windows path before defuseLeadingOption rewrote it,
// while the shared resolver judged only the rewritten spelling. `//?/C:/../`
// normalizes (Win32) to a path that climbs above the volume root and reaches
// the device namespace, but the literal `\\?\C:\..\` spelling skips
// normalization; the two spellings must not disagree. Every entry point must
// return the exact same decision through resolveMediaInput.
func TestAGYWave4LaneL4ReviewWindowsSpellingDecidedIdentically(t *testing.T) {
	const rejected = `//?/C:/../Videos/clip.mp4`
	if target, isLocal, err := prepareExternalTarget(rejected, "windows"); err == nil {
		t.Errorf("prepareExternalTarget(%q) = (%q, local=%t), want rejection", rejected, target, isLocal)
	}
	if target, err := resolveMediaInput(rejected, true); err == nil {
		t.Errorf("resolveMediaInput(%q) = %q, want rejection", rejected, target)
	}
	if target, err := ResolveMediaInputForOS(rejected, "windows"); err == nil {
		t.Errorf("ResolveMediaInputForOS(%q) = %q, want rejection", rejected, target)
	}
	if LocalPlaybackTargetAllowed(rejected, "windows") {
		t.Errorf("LocalPlaybackTargetAllowed(%q) = true, want false", rejected)
	}

	// A normalized device path that stays on the local volume is accepted by
	// every entry point, and the launcher hands off the resolver's canonical
	// spelling, so the shared decision is not a blanket rejection.
	const allowed = `//?/C:/Videos/clip.mp4`
	const canonical = `\\?\C:\Videos\clip.mp4`
	if target, isLocal, err := prepareExternalTarget(allowed, "windows"); err != nil || !isLocal || target != canonical {
		t.Errorf("prepareExternalTarget(%q) = (%q, local=%t, %v), want %q", allowed, target, isLocal, err, canonical)
	}
	if target, err := resolveMediaInput(allowed, true); err != nil || target != canonical {
		t.Errorf("resolveMediaInput(%q) = (%q, %v), want the canonical spelling", allowed, target, err)
	}
	if !LocalPlaybackTargetAllowed(allowed, "windows") {
		t.Errorf("LocalPlaybackTargetAllowed(%q) = false, want true", allowed)
	}
}

// AGY Wave-4 Lane L4 re-review finding 2: on POSIX a backslash in a file://
// path is an ordinary file-name character. Only Windows resolves it as a
// separator, so the POSIX decoder must never turn it into '/'.
func TestAGYWave4LaneL4ReviewPosixFileURLKeepsLiteralBackslashes(t *testing.T) {
	const raw = `file:///\\archive.example/clip.mp4`
	const want = `/\\archive.example/clip.mp4`
	for _, goos := range []string{"darwin", "linux"} {
		if got, err := resolveMediaInput(raw, false); err != nil || got != want {
			t.Errorf("%s resolveMediaInput(%q) = (%q, %v), want %q", goos, raw, got, err, want)
		}
		if got, err := ResolveMediaInputForOS(raw, goos); err != nil || got != want {
			t.Errorf("%s ResolveMediaInputForOS(%q) = (%q, %v), want %q", goos, raw, got, err, want)
		}
		if got, isLocal, err := prepareExternalTarget(raw, goos); err != nil || !isLocal || got != want {
			t.Errorf("%s prepareExternalTarget(%q) = (%q, local=%t, %v), want %q", goos, raw, got, isLocal, err, want)
		}
		if !LocalPlaybackTargetAllowed(raw, goos) {
			t.Errorf("%s LocalPlaybackTargetAllowed(%q) = false, want true", goos, raw)
		}
	}
}

// AGY Wave-4 Lane L4 re-review finding 4: HLSPreselect must not change the
// playback mode of an ordinary MP4. A valid H.264 MP4 served without
// byte-range support is not HLS, so the native proxy fast path stays; only a
// bounded prefix check may trigger the full probe that detects an actual
// playlist at an .mp4 URL.
func TestAGYWave4LaneL4ReviewPreselectKeepsProxyForMP4WithoutRanges(t *testing.T) {
	body := laneL4TestH264MP4()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		URL:                origin.URL + "/live/clip.mp4?utc=1&lutc=2",
		HLSPreselect:       true,
		DisableSystemProxy: true,
		Timeout:            5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Stop()
	if sess.RelayMode != "hls-proxy" {
		t.Fatalf("RelayMode = %q, want hls-proxy for an ordinary MP4", sess.RelayMode)
	}
	if sess.entryIsPlaylist {
		t.Fatal("ordinary MP4 was classified as an HLS playlist")
	}
	if !strings.Contains(sess.LocalURL, "stream.mp4") {
		t.Fatalf("LocalURL = %q, want the native .mp4 proxy fast path", sess.LocalURL)
	}
}

// laneL4TestMP4Box builds an ISO BMFF box with a 32-bit size field.
func laneL4TestMP4Box(kind string, payload []byte) []byte {
	box := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(box[:4], uint32(len(box)))
	copy(box[4:8], kind)
	copy(box[8:], payload)
	return box
}

// laneL4TestH264MP4 builds a small but structurally valid MP4: an ftyp box,
// an mdat payload, and a tail moov describing one H.264 video track. A tail
// moov served without Range support is exactly what the full media probe used
// to escalate to FFmpeg when HLSPreselect was requested.
func laneL4TestH264MP4() []byte {
	hdlr := make([]byte, 24)
	copy(hdlr[8:12], "vide")
	stsd := make([]byte, 8)
	binary.BigEndian.PutUint32(stsd[4:8], 1) // one sample description entry
	stsd = append(stsd, laneL4TestMP4Box("avc1", make([]byte, 8))...)
	mdia := append(laneL4TestMP4Box("hdlr", hdlr),
		laneL4TestMP4Box("minf", laneL4TestMP4Box("stbl", laneL4TestMP4Box("stsd", stsd)))...)
	moov := laneL4TestMP4Box("moov", laneL4TestMP4Box("trak", laneL4TestMP4Box("mdia", mdia)))

	var out []byte
	out = append(out, laneL4TestMP4Box("ftyp", []byte("isomisom"))...)
	out = append(out, laneL4TestMP4Box("mdat", make([]byte, 2048))...)
	out = append(out, moov...)
	return out
}

// AGY Wave-4 Lane L4 re-review finding 5a: a cross-origin RTSP redirect drops
// the origin-scoped credentials, but the dedicated UserAgent field lives
// outside the header map. When the origin's Connection header nominates
// User-Agent, the configured agent must not be restored on the redirected
// request.
func TestAGYWave4LaneL4ReviewRTSPRedirectDropsNominatedUserAgent(t *testing.T) {
	const configuredUA = "Kankan-Secret/1.0"
	const playlist = "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg1.ts\n"

	var mu sync.Mutex
	var seen []http.Header
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, playlist)
	}))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()
	// The origin is spelled as a restricted host so the redirected loopback
	// test server is a permitted destination; scheme and port still differ,
	// which keeps the redirect cross-origin and on the credential-strip path.
	sess, err := relay.startSession(t.Context(), StreamOptions{
		URL:          "rtsp://127.0.0.1/live",
		RTSPRedirect: true,
		UserAgent:    configuredUA,
		Headers: map[string]string{
			"Connection": "User-Agent",
		},
		Timeout: 5 * time.Second,
	}, func(context.Context, string, string) (string, error) {
		return origin.URL + "/live", nil
	})
	if err != nil {
		t.Fatalf("startSession: %v", err)
	}
	defer sess.Stop()

	mu.Lock()
	headers := append([]http.Header(nil), seen...)
	mu.Unlock()
	if len(headers) == 0 {
		t.Fatal("redirected origin received no request")
	}
	for _, h := range headers {
		if got := h.Get("User-Agent"); got == configuredUA {
			t.Errorf("redirected request restored nominated User-Agent %q", got)
		}
	}
}

// AGY Wave-4 Lane L4 re-review finding 6: Go's HTTP client re-adds Referer
// itself on a redirect hop. A Connection nomination captured before the
// header strip must be applied on every hop, or a nominated Referer reappears
// on a same-origin 302.
func TestAGYWave4LaneL4ReviewRedirectHopDropsNominatedReferer(t *testing.T) {
	var mu sync.Mutex
	var next []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/next", http.StatusFound)
		case "/next":
			mu.Lock()
			next = append(next, r.Header.Clone())
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	do := func(t *testing.T, nominated map[string]struct{}) http.Header {
		t.Helper()
		client := wrapRelayScopedClientNominated(srv.Client(), nil, srv.URL+"/start", true, nominated)
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/start", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Referer", "https://portal.example/")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("redirect request: %v", err)
		}
		_ = resp.Body.Close()
		mu.Lock()
		defer mu.Unlock()
		if len(next) == 0 {
			t.Fatal("redirect hop did not reach /next")
		}
		h := next[len(next)-1]
		next = next[:len(next)-1]
		return h
	}

	if h := do(t, map[string]struct{}{"referer": {}}); h.Get("Referer") != "" {
		t.Errorf("nominated Referer survived the redirect hop: %q", h.Get("Referer"))
	}
	// Control: without the nomination Go's automatic Referer is present, so
	// the assertion above proves the nomination hook removed it.
	if h := do(t, nil); h.Get("Referer") == "" {
		t.Error("control redirect hop had no Referer; the client did not exercise the auto-Referer path")
	}
}

// AGY Wave-4 Lane L4 re-review finding 7: only a strict RFC 4122 GUID names a
// local volume root. `Volume{media}` or `Volume{1234}` are arbitrary
// object-manager names and must not be allowlisted.
func TestAGYWave4LaneL4ReviewVolumeGUIDRequiresStrictFormat(t *testing.T) {
	blocked := []string{
		`\\?\Volume{media}\clip.mp4`,
		`\\?\Volume{1234}\clip.mp4`,
		`\\.\Volume{media}\clip.mp4`,
		`\\?\Volume{12345678-1234-1234-1234-1234567890a}\clip.mp4`,
		`\\?\Volume{12345678-1234-1234-1234-1234567890abc}\clip.mp4`,
		`\\?\Volume{12345678123412341234567890abcdef}\clip.mp4`,
		`\\?\Volume{12345678-1234-1234-1234-1234567890ag}\clip.mp4`,
	}
	for _, path := range blocked {
		if !RemoteShareLocalPath(path) {
			t.Errorf("RemoteShareLocalPath(%q) = false, want true", path)
		}
		if _, err := resolveMediaInput(path, true); err == nil {
			t.Errorf("resolveMediaInput(%q) accepted a malformed volume name", path)
		}
	}

	const allowed = `\\?\Volume{11111111-2222-3333-4444-555555555555}\clip.mp4`
	if RemoteShareLocalPath(allowed) {
		t.Errorf("RemoteShareLocalPath(%q) = true, want false", allowed)
	}
	if got, err := resolveMediaInput(allowed, true); err != nil || got != allowed {
		t.Errorf("resolveMediaInput(%q) = (%q, %v), want the verbatim path", allowed, got, err)
	}
	if target, isLocal, err := prepareExternalTarget(allowed, "windows"); err != nil || !isLocal || target != allowed {
		t.Errorf("prepareExternalTarget(%q) = (%q, local=%t, %v), want verbatim local", allowed, target, isLocal, err)
	}
}
