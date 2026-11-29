package preview

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound12PreviewCredentialScoping(t *testing.T) {
	var mu sync.Mutex
	var targetBHeaders []http.Header
	targetB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targetBHeaders = append(targetBHeaders, r.Header.Clone())
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	defer targetB.Close()

	var originAHits atomic.Int32
	originA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originAHits.Add(1)
		http.Redirect(w, r, targetB.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	defer originA.Close()

	creds := map[string]string{
		"Authorization":       "Bearer preview-secret",
		"Proxy-Authorization": "Basic cHJldmlldw==",
		"Cookie":              "session=preview-cookie",
	}

	// 1. ProbeStreamLatency strips credentials across cross-port redirect.
	entry := ProbeStreamLatency(context.Background(), originA.Client(), originA.URL+"/live.ts", "TestUA", creds)
	if !entry.Reachable {
		t.Fatalf("expected ProbeStreamLatency to reach redirected endpoint")
	}
	mu.Lock()
	if len(targetBHeaders) == 0 {
		mu.Unlock()
		t.Fatal("targetB received 0 requests from ProbeStreamLatency")
	}
	for _, h := range targetBHeaders {
		for _, k := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
			if got := h.Get(k); got != "" {
				mu.Unlock()
				t.Fatalf("ProbeStreamLatency leaked %s=%q across cross-port redirect", k, got)
			}
		}
	}
	targetBHeaders = nil
	mu.Unlock()

	// 2. grabFrameSync fails closed on invalid proxy URL when credential headers are present.
	if FindFFmpeg("") != "" {
		mgr := NewManager(t.TempDir(), "", 1, 5*time.Second)
		originAHits.Store(0)
		_, _, err := mgr.grabFrameSync(context.Background(), "", ThumbnailRequest{
			Key:       "k-failclosed",
			StreamURL: originA.URL + "/live.ts",
			Headers:   creds,
			ProxyURL:  "://bad-proxy",
		})
		if err == nil {
			t.Fatal("expected grabFrameSync to fail closed on invalid proxy URL")
		}
		if originAHits.Load() != 0 {
			t.Fatalf("expected 0 requests to originA when proxy setup failed, got %d", originAHits.Load())
		}

		// 3. grabFrameSync with valid proxy/direct routes through same-origin proxy and strips credentials on redirect.
		_, _, _ = mgr.grabFrameSync(context.Background(), "", ThumbnailRequest{
			Key:       "k-redir",
			StreamURL: originA.URL + "/live.ts",
			Headers:   creds,
		})
		mu.Lock()
		if len(targetBHeaders) == 0 {
			mu.Unlock()
			t.Fatal("expected grabFrameSync to follow redirect to targetB")
		}
		for _, h := range targetBHeaders {
			for _, k := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
				if got := h.Get(k); got != "" {
					mu.Unlock()
					t.Fatalf("grabFrameSync leaked %s=%q across cross-port redirect", k, got)
				}
			}
		}
		mu.Unlock()
	}
}

func TestRound12CancelAllAndClearCachePreventStaleDiskRepopulation(t *testing.T) {
	makeJPEG := func(t *testing.T) []byte {
		t.Helper()
		img := image.NewRGBA(image.Rect(0, 0, 8, 8))
		for y := 0; y < 8; y++ {
			for x := 0; x < 8; x++ {
				img.SetRGBA(x, y, color.RGBA{R: 120, G: 180, B: 240, A: 255})
			}
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, nil); err != nil {
			t.Fatalf("jpeg encode: %v", err)
		}
		return buf.Bytes()
	}

	jpgBytes := makeJPEG(t)
	for _, op := range []string{"ClearCache", "CancelAll"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			mgr := NewManager(dir, "", 1, 5*time.Second)
			const key = "ch-stale-disk"
			if err := os.WriteFile(mgr.diskPath(key), jpgBytes, 0o644); err != nil {
				t.Fatalf("write disk thumb: %v", err)
			}
			registerDiskThumbForTest(t, mgr, key)

			entered := make(chan struct{})
			release := make(chan struct{})
			mgr.testBeforeDiskCommit = func() {
				close(entered)
				<-release
			}

			type res struct {
				img image.Image
				ok  bool
			}
			done := make(chan res, 1)
			go func() {
				img, ok := mgr.GetThumbnail(key)
				done <- res{img: img, ok: ok}
			}()

			<-entered
			if op == "ClearCache" {
				if err := mgr.ClearCache(); err != nil {
					t.Fatalf("ClearCache failed: %v", err)
				}
			} else {
				mgr.CancelAll()
			}
			close(release)

			got := <-done
			if got.ok || got.img != nil {
				t.Fatalf("%s: expected GetThumbnail to reject stale disk commit, got ok=%v img!=nil=%v", op, got.ok, got.img != nil)
			}
			mgr.mu.Lock()
			_, inMem := mgr.thumbs[key]
			mgr.mu.Unlock()
			if inMem {
				t.Fatalf("%s: stale GetThumbnail repopulated in-memory thumbs cache", op)
			}
		})
	}
}
