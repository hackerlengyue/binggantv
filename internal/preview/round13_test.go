package preview

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func encodeSolidJPEG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("jpeg encode: %v", err)
	}
	return buf.Bytes()
}

func TestRound13PreviewGrabFailsClosedOnInvalidProxyWithoutCredentials(t *testing.T) {
	if FindFFmpeg("") == "" {
		t.Skip("ffmpeg unavailable")
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	mgr := NewManager(t.TempDir(), "", 1, 5*time.Second)
	_, _, err := mgr.grabFrameSync(context.Background(), "", ThumbnailRequest{
		Key:       "bad-px",
		StreamURL: srv.URL + "/live.ts",
		ProxyURL:  "://malformed-proxy",
	})
	if err == nil {
		t.Fatal("expected grabFrameSync to fail closed on malformed proxy without credentials")
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 upstream hits on malformed proxy, got %d", hits.Load())
	}
}

func TestRound13PreviewCacheRaces(t *testing.T) {
	redBytes := encodeSolidJPEG(t, color.RGBA{R: 220, G: 20, B: 20, A: 255})
	blueImg := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			blueImg.SetRGBA(x, y, color.RGBA{R: 20, G: 20, B: 220, A: 255})
		}
	}

	// Race 1: Paused old disk read must NOT overwrite a fresh thumbnail committed while paused.
	t.Run("old_disk_read_cannot_overwrite_fresh_thumb", func(t *testing.T) {
		mgr := NewManager(t.TempDir(), "", 1, 5*time.Second)
		const key = "race-fresh"
		if err := os.WriteFile(mgr.diskPath(key), redBytes, 0o644); err != nil {
			t.Fatalf("write old jpg: %v", err)
		}
		registerDiskThumbForTest(t, mgr, key)

		paused := make(chan struct{})
		release := make(chan struct{})
		mgr.testBeforeDiskCommit = func() {
			close(paused)
			<-release
		}

		done := make(chan bool, 1)
		go func() {
			_, ok := mgr.GetThumbnail(key)
			done <- ok
		}()

		<-paused
		// Commit fresh blue thumbnail under the same manager generation.
		mgr.storeMemThumb(key, blueImg, "")
		close(release)

		if ok := <-done; ok {
			t.Fatal("expected stale disk read to be rejected after fresh thumbnail commit")
		}
		got, ok := mgr.GetThumbnail(key)
		if !ok || got == nil {
			t.Fatal("expected fresh blue thumbnail to remain cached")
		}
		r, _, b, _ := got.At(4, 4).RGBA()
		if b <= r {
			t.Fatalf("old red JPEG overwrote fresh blue thumbnail (r=%d b=%d)", r, b)
		}
	})

	// Race 2: Disk read starting after ClearCache increments gen and before os.Remove must NOT resurrect cleared JPEG.
	t.Run("disk_read_during_clear_cannot_resurrect_cleared_jpg", func(t *testing.T) {
		mgr := NewManager(t.TempDir(), "", 1, 5*time.Second)
		const key = "race-clear"
		if err := os.WriteFile(mgr.diskPath(key), redBytes, 0o644); err != nil {
			t.Fatalf("write old jpg: %v", err)
		}
		registerDiskThumbForTest(t, mgr, key)

		clearEntered := make(chan struct{})
		releaseClear := make(chan struct{})
		mgr.testAfterClearGen = func() {
			close(clearEntered)
			<-releaseClear
		}

		clearDone := make(chan error, 1)
		go func() {
			clearDone <- mgr.ClearCache()
		}()

		<-clearEntered
		// Launch GetThumbnail AFTER ClearCache incremented gen and BEFORE ClearCache deleted the file.
		getDone := make(chan bool, 1)
		go func() {
			_, ok := mgr.GetThumbnail(key)
			getDone <- ok
		}()

		// Give GetThumbnail a brief moment to contend on diskMu, then let ClearCache finish deletion.
		time.Sleep(30 * time.Millisecond)
		close(releaseClear)

		if err := <-clearDone; err != nil {
			t.Fatalf("ClearCache: %v", err)
		}
		if ok := <-getDone; ok {
			t.Fatal("GetThumbnail resurrected cleared JPEG during ClearCache")
		}
		mgr.mu.Lock()
		_, inMem := mgr.thumbs[key]
		mgr.mu.Unlock()
		if inMem {
			t.Fatal("cleared JPEG survived in memory cache")
		}
	})
}
