package preview

import (
	"bytes"
	"image"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"binggantv/internal/source"
)

// zeroAreaGIFFramePayload builds a GIF whose logical screen descriptor declares
// a positive 1x1 canvas while its first (and only) frame is 0x0. image.Decode
// accepts it and returns an empty image, which is exactly the header/decode
// mismatch the decoded-bounds checks exist to reject.
func zeroAreaGIFFramePayload(t *testing.T) []byte {
	t.Helper()
	return []byte{
		'G', 'I', 'F', '8', '9', 'a',
		1, 0, 1, 0, // logical screen: 1x1
		0x80, 0, 0, // global color table, 2 entries; background 0; aspect 0
		0, 0, 0, 0xFF, 0xFF, 0xFF, // 2-entry global color table
		0x2C,       // image descriptor separator
		0, 0, 0, 0, // frame left, top
		0, 0, 0, 0, // frame width, height = 0x0
		0,    // no local color table, no interlace
		0x02, // LZW minimum code size
		0x00, // empty data sub-block
		0x3B, // trailer
	}
}

func TestWave5ZeroAreaGIFFrameRejected(t *testing.T) {
	raw := zeroAreaGIFFramePayload(t)

	// Establish that this payload really is the attack: the header is sane and
	// image.Decode succeeds, but the decoded frame has no area.
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || format != "gif" || cfg.Width <= 0 || cfg.Height <= 0 {
		t.Fatalf("DecodeConfig = %dx%d %q, %v; want a positive GIF canvas", cfg.Width, cfg.Height, format, err)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("image.Decode = %v; the payload must reproduce the empty-frame attack", err)
	}
	if b := img.Bounds(); b.Dx() != 0 || b.Dy() != 0 {
		t.Fatalf("decoded frame bounds = %v, want zero area", b)
	}

	if img, err := decodeBoundedThumb(raw); err == nil {
		t.Fatalf("decodeBoundedThumb(empty frame) = %v, want a dimension-bound rejection", img.Bounds())
	} else if !strings.Contains(err.Error(), "超出限制") {
		t.Fatalf("decodeBoundedThumb(empty frame) = %v, want a dimension-bound rejection", err)
	}

	path := filepath.Join(t.TempDir(), "zero-area.gif")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if img, ok := decodeLogoAsset(path); ok || img != nil {
		t.Fatalf("decodeLogoAsset(empty frame) = %v, %v; want rejection", img, ok)
	}
}

func TestWave5SplitPreviewRefererHeadersDeterministic(t *testing.T) {
	for _, tc := range []struct {
		name        string
		headers     map[string]string
		wantReferer string
		wantHeaders map[string]string
	}{
		{
			name: "duplicate spellings resolve in sorted order",
			headers: map[string]string{
				"Referer": "https://first.example/",
				"REFERER": "https://second.example/",
				"X-Token": "abc",
			},
			// "REFERER" sorts before "Referer", so the latter wins.
			wantReferer: "https://first.example/",
			wantHeaders: map[string]string{"X-Token": "abc"},
		},
		{
			name:        "OWS around name and value is trimmed",
			headers:     map[string]string{"Referer": "https://first.example/", "Referer ": " \thttps://second.example/\t "},
			wantReferer: "https://second.example/",
			wantHeaders: nil,
		},
		{
			name: "a later valid empty spelling clears the value",
			headers: map[string]string{
				"Referer": "https://first.example/",
				"referer": "",
			},
			wantReferer: "",
			wantHeaders: nil,
		},
		{
			name: "a malformed spelling cannot erase a usable value",
			headers: map[string]string{
				"Referer":   "https://kept.example/",
				"Referer\n": "https://evil.example/",
			},
			wantReferer: "https://kept.example/",
			wantHeaders: nil,
		},
		{
			name: "a malformed name is dropped from the header map",
			headers: map[string]string{
				"Bad\nName": "x",
				"X-Keep":    "y",
			},
			wantReferer: "",
			wantHeaders: map[string]string{"X-Keep": "y"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Repeated runs pin the deterministic resolution: map iteration
			// order must never change the winner.
			for range 50 {
				referer, headers, _, _ := splitPreviewRefererHeaders(tc.headers)
				if referer != tc.wantReferer {
					t.Fatalf("referer = %q, want %q", referer, tc.wantReferer)
				}
				if len(headers) != len(tc.wantHeaders) {
					t.Fatalf("headers = %v, want %v", headers, tc.wantHeaders)
				}
				for name, want := range tc.wantHeaders {
					if got := headers[name]; got != want {
						t.Fatalf("header %q = %q, want %q", name, got, want)
					}
				}
			}
		})
	}
}

// TestWave5ConnectionNominationsAcrossEverySpelling pins the RFC 9110 §7.6.1
// gap this lane fixed: nominations were read from a single normalized
// "Connection" entry, so distinct spellings of the field overwrote each other
// and a nominated Referer (or any other hop-by-hop field) could survive into
// the refresh request. Every spelling must be collected before the map is
// normalized, and the dedicated Referer/User-Agent fields must not resurrect a
// nominated field afterwards.
func TestWave5ConnectionNominationsAcrossEverySpelling(t *testing.T) {
	headers := map[string]string{
		"Connection":  "Referer",
		"CONNECTION":  "X-Hop",
		"Connection ": " \tUser-Agent\t ",
		"Referer":     "https://leak.example/",
		"User-Agent":  "LeakUA/1.0",
		"X-Hop":       "hop-secret",
		"X-Keep":      "kept",
	}
	nominated := []string{"referer", "user-agent", "x-hop", "connection"}
	referer, out, suppressReferer, suppressUserAgent := splitPreviewRefererHeaders(headers)
	if referer != "" {
		t.Fatalf("nominated Referer = %q, want it cleared", referer)
	}
	if !suppressReferer || !suppressUserAgent {
		t.Fatalf("suppression = referer %t, user-agent %t; want both", suppressReferer, suppressUserAgent)
	}
	for name := range out {
		lower := strings.ToLower(name)
		for _, banned := range nominated {
			if lower == banned {
				t.Fatalf("header %q survived although a Connection spelling nominated it", name)
			}
		}
	}
	if out["X-Keep"] != "kept" {
		t.Fatalf("X-Keep = %q, want the un-nominated header preserved", out["X-Keep"])
	}

	// The same map through RequestRefresh: the dedicated fields built from the
	// request must not reintroduce what the nomination removed, and the grab
	// itself must not send a User-Agent even though RequestRefresh still receives
	// the channel's configured agent.
	m := NewManager("", "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.activeCount = 1
	m.RequestRefresh("channel", "http://example.test/stream", "DedicatedUA/1.0", headers, nil, "", false, false, nil)
	m.mu.Lock()
	if len(m.pending) != 1 {
		m.mu.Unlock()
		t.Fatalf("queued %d captures, want one", len(m.pending))
	}
	req := m.pending[0].req
	m.mu.Unlock()

	if req.Referer != "" {
		t.Fatalf("refresh Referer = %q, want it cleared by the nomination", req.Referer)
	}
	if !req.SuppressReferer || !req.SuppressUserAgent {
		t.Fatalf("refresh suppression = referer %t, user-agent %t; want both", req.SuppressReferer, req.SuppressUserAgent)
	}
	for name := range req.Headers {
		lower := strings.ToLower(name)
		for _, banned := range nominated {
			if lower == banned {
				t.Fatalf("refresh header %q survived although a Connection spelling nominated it", name)
			}
		}
	}
	if req.Headers["X-Keep"] != "kept" {
		t.Fatalf("refresh X-Keep = %q, want preserved", req.Headers["X-Keep"])
	}

	// The proxy retry derives its options from the same request after the
	// Connection entries are gone, so the flags themselves must keep both
	// nominated fields off the upstream request.
	proxy := previewProxyOptions(source.SameOriginProxyOptions{
		UserAgent:       "DedicatedUA/1.0",
		Referer:         "https://leak.example/",
		Headers:         map[string]string{"X-Keep": "kept"},
		SuppressReferer: true, SuppressUserAgent: true,
	})
	if proxy.Referer != "" || !proxy.SuppressReferer {
		t.Fatalf("proxy Referer = %q (suppressed %t), want it cleared and suppressed", proxy.Referer, proxy.SuppressReferer)
	}
	if proxy.UserAgent != "" || !proxy.SuppressUserAgent {
		t.Fatalf("proxy User-Agent = %q (suppressed %t), want it cleared and suppressed", proxy.UserAgent, proxy.SuppressUserAgent)
	}
	if _, ok := proxy.Headers["User-Agent"]; ok {
		t.Fatal("proxy reattached a nominated User-Agent")
	}

	// The direct FFmpeg argv path has to honour the flag too: the Connection
	// entry that caused the nomination is no longer in the map by the time the
	// grab runs, so previewUserAgent alone would hand the agent back.
	args, err := captureGrabArgv(t, ThumbnailRequest{
		StreamURL:          directLANThumbnailURL,
		UserAgent:          "DedicatedUA/1.0",
		Headers:            map[string]string{"X-Keep": "kept"},
		SuppressUserAgent:  true,
		DisableSystemProxy: true,
	})
	if err != nil {
		t.Fatalf("direct LAN grab failed: %v", err)
	}
	if ua, ok := previewArgValue(args, "-user_agent"); ok || ua != "" {
		t.Fatalf("-user_agent = %q (present %t), want the argument omitted; argv %q", ua, ok, args)
	}
}

func TestWave5RequestRefreshUsesSanitizedReferer(t *testing.T) {
	m := NewManager("", "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	// Hold the only worker slot so the refresh job stays queued and its request
	// can be inspected without running FFmpeg.
	m.activeCount = 1
	headers := map[string]string{
		"Referer":   "https://first.example/",
		"Referer ":  " \thttps://second.example/\t ",
		"X-Channel": "one",
	}
	m.RequestRefresh("channel", "http://example.test/stream", "", headers, nil, "", false, false, nil)
	m.mu.Lock()
	if len(m.pending) != 1 {
		m.mu.Unlock()
		t.Fatalf("queued %d captures, want one", len(m.pending))
	}
	req := m.pending[0].req
	m.mu.Unlock()

	if req.Referer != "https://second.example/" {
		t.Fatalf("Referer = %q, want the sorted last usable spelling, trimmed", req.Referer)
	}
	for _, name := range []string{"Referer", "Referer "} {
		if _, ok := req.Headers[name]; ok {
			t.Fatalf("Referer spelling %q also stayed in the header map", name)
		}
	}
	if req.Headers["X-Channel"] != "one" {
		t.Fatalf("X-Channel = %q, want preserved", req.Headers["X-Channel"])
	}
}

func TestWave5CommitReplacesReadOnlyDestination(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	m.mu.Lock()
	gen := m.gen
	m.mu.Unlock()

	dest := m.diskPath("station")
	if err := os.WriteFile(dest, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dest, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dest, 0o600) })

	temp := filepath.Join(dir, ".tmp-station.jpg")
	if err := os.WriteFile(temp, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	path, ok := m.commitDiskThumbIfGen("station", image.NewRGBA(image.Rect(0, 0, 2, 2)), temp, 2, 2, gen)
	if !ok || path != dest {
		t.Fatalf("commit over read-only destination = %q, %v", path, ok)
	}
	if data, err := os.ReadFile(dest); err != nil || string(data) != "new" {
		t.Fatalf("published data = %q, %v", data, err)
	}
	if _, ok := m.GetMemoryThumbnail("station"); !ok {
		t.Fatal("published frame missing from the memory cache")
	}
}

func TestWave5CommitSupersededDuringPublishRemovesDest(t *testing.T) {
	setTestDirectorySyncSupport(t, true)
	dir := t.TempDir()
	m := NewManager(dir, "", 1, time.Second)
	t.Cleanup(m.CancelAll)
	m.WaitDiskIndexReady()

	m.mu.Lock()
	gen := m.gen
	m.mu.Unlock()

	temp := filepath.Join(dir, ".tmp-wave5.jpg")
	if err := os.WriteFile(temp, []byte("frame"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Land a generation bump in the window between the replace and the commit's
	// final verification, while no manager locks are held by the caller.
	m.diskMu.Lock()
	m.testAfterThumbPublish = func() {
		m.mu.Lock()
		m.gen++
		m.mu.Unlock()
	}
	m.diskMu.Unlock()

	path, ok := m.commitDiskThumbIfGen("wave5", image.NewRGBA(image.Rect(0, 0, 2, 2)), temp, 2, 2, gen)
	if ok || path != "" {
		t.Fatalf("superseded commit = %q, %v; want rejection", path, ok)
	}
	if _, err := os.Stat(m.diskPath("wave5")); !os.IsNotExist(err) {
		t.Fatalf("superseded publish survived on disk: %v", err)
	}
	if _, err := os.Stat(temp); !os.IsNotExist(err) {
		t.Fatalf("staged file survived the superseded publish: %v", err)
	}
	if img, ok := m.GetMemoryThumbnail("wave5"); ok {
		t.Fatalf("superseded frame reached the memory cache: %v", img.Bounds())
	}
	if meta, ok := m.GetStreamMeta("wave5"); ok {
		t.Fatalf("superseded frame published metadata %+v", meta)
	}
	m.mu.Lock()
	_, tracked := m.diskKeys[thumbDiskName("wave5")]
	m.mu.Unlock()
	if tracked {
		t.Fatal("superseded publish was indexed in diskKeys")
	}
}

func TestWave5DeleteCustomChannelLogoRemovesReadOnlyFile(t *testing.T) {
	dir := t.TempDir()
	key := NormalizeLogoKey("Read Only Channel")
	path := filepath.Join(dir, customLogoStem(key)+".png")
	if err := os.WriteFile(path, []byte("logo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := DeleteCustomChannelLogo("Read Only Channel", dir); err != nil {
		t.Fatalf("delete read-only logo: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("read-only logo survived deletion: %v", err)
	}
}
