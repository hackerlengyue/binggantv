package preview

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func makePNGBytes(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, makeRound54SolidImage(w, h, c)); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

func TestDiskCachePersistsStreamMetaAcrossRestart(t *testing.T) {
	cases := []struct {
		name  string
		bytes func(t *testing.T) []byte
	}{
		{
			name: "jpeg",
			bytes: func(t *testing.T) []byte {
				return makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 30, G: 120, B: 210, A: 255})
			},
		},
		{
			name: "png",
			bytes: func(t *testing.T) []byte {
				return makePNGBytes(t, 360, 202, color.RGBA{R: 40, G: 160, B: 90, A: 255})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cacheDir := t.TempDir()
			mgr1 := NewManager(cacheDir, "", 1, time.Second)
			t.Cleanup(mgr1.CancelAll)
			if !mgr1.waitStartupRecovery() {
				t.Fatal("mgr1 startup recovery failed")
			}

			keyWarm := "channel-warm-" + tc.name
			keyGet := "channel-get-" + tc.name
			raw := tc.bytes(t)
			img, _, err := image.Decode(bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("decode sample: %v", err)
			}

			for _, key := range []string{keyWarm, keyGet} {
				tmp := filepath.Join(cacheDir, ".tmp-"+key+".jpg")
				if err := os.WriteFile(tmp, raw, 0o600); err != nil {
					t.Fatalf("write temp: %v", err)
				}
				mgr1.mu.Lock()
				gen := mgr1.gen
				mgr1.mu.Unlock()
				path, ok := mgr1.commitDiskThumbMetaIfGen(key, img, tmp, StreamMeta{Width: 1920, Height: 1080, FPS: 50}, gen, nil)
				if !ok || path == "" {
					t.Fatalf("commitDiskThumbMetaIfGen(%q) failed: path=%q ok=%v", key, path, ok)
				}
				// Verify persisted file remains a standard decodable image.
				diskBytes, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("read persisted file: %v", err)
				}
				if _, err := decodeBoundedThumb(diskBytes); err != nil {
					t.Fatalf("persisted file failed standard decode: %v", err)
				}
			}

			// Simulate process restart with a fresh Manager on the same cache directory.
			mgr2 := NewManager(cacheDir, "", 1, time.Second)
			t.Cleanup(mgr2.CancelAll)
			if !mgr2.waitStartupRecovery() {
				t.Fatal("mgr2 startup recovery failed")
			}

			// Path 1: background warmup.
			warmDone := make(chan struct{}, 1)
			if !mgr2.RequestDiskWarmup(keyWarm, func() {
				select {
				case warmDone <- struct{}{}:
				default:
				}
			}) {
				t.Fatal("RequestDiskWarmup did not schedule warmup")
			}
			select {
			case <-warmDone:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for disk warmup")
			}
			if _, ok := mgr2.GetMemoryThumbnail(keyWarm); !ok {
				t.Fatal("warmed thumbnail missing from memory")
			}
			meta, ok := mgr2.GetStreamMeta(keyWarm)
			if !ok || meta.Width != 1920 || meta.Height != 1080 || meta.FPS != 50 {
				t.Fatalf("warmed StreamMeta = (%+v, %v), want 1920x1080@50", meta, ok)
			}
			if res, ok := mgr2.GetResolution(keyWarm); !ok || res != "1080P" {
				t.Fatalf("warmed Resolution = (%q, %v), want 1080P", res, ok)
			}
			if mgr2.NeedsMetadataProbe(keyWarm) {
				t.Fatal("warmed thumbnail with persisted dimensions should not need metadata probe")
			}

			// Path 2: synchronous GetThumbnail.
			if gotImg, ok := mgr2.GetThumbnail(keyGet); !ok || gotImg == nil {
				t.Fatal("GetThumbnail missed persisted entry")
			}
			meta, ok = mgr2.GetStreamMeta(keyGet)
			if !ok || meta.Width != 1920 || meta.Height != 1080 || meta.FPS != 50 {
				t.Fatalf("GetThumbnail StreamMeta = (%+v, %v), want 1920x1080@50", meta, ok)
			}
			if mgr2.NeedsMetadataProbe(keyGet) {
				t.Fatal("GetThumbnail with persisted dimensions should not need metadata probe")
			}
		})
	}
}

func TestDiskCacheLegacyThumbNeedsMetadataProbeOnce(t *testing.T) {
	cacheDir := t.TempDir()
	key := "legacy-channel"
	legacyRaw := makeRound54JPEGBytes(t, 360, 202, color.RGBA{R: 180, G: 90, B: 40, A: 255})
	if err := os.WriteFile(filepath.Join(cacheDir, thumbDiskName(key)), legacyRaw, 0o600); err != nil {
		t.Fatalf("write legacy cache file: %v", err)
	}

	mgr := NewManager(cacheDir, "", 1, time.Second)
	t.Cleanup(mgr.CancelAll)
	if !mgr.waitStartupRecovery() {
		t.Fatal("startup recovery failed")
	}

	if _, ok := mgr.GetThumbnail(key); !ok {
		t.Fatal("legacy cached thumbnail did not load")
	}
	if _, ok := mgr.GetStreamMeta(key); ok {
		t.Fatal("legacy cached thumbnail should have no initial stream metadata")
	}
	if !mgr.NeedsMetadataProbe(key) {
		t.Fatal("legacy disk-warmed thumbnail without dimensions should require a metadata probe")
	}

	// Simulate a completed live capture that legitimately returned no dimensions.
	img, err := decodeBoundedThumb(legacyRaw)
	if err != nil {
		t.Fatalf("decode legacy: %v", err)
	}
	tmp := filepath.Join(cacheDir, ".tmp-legacy-rescan.jpg")
	if err := os.WriteFile(tmp, legacyRaw, 0o600); err != nil {
		t.Fatalf("write temp: %v", err)
	}
	mgr.mu.Lock()
	gen := mgr.gen
	mgr.mu.Unlock()
	if _, ok := mgr.commitDiskThumbMetaIfGen(key, img, tmp, StreamMeta{}, gen, nil); !ok {
		t.Fatal("commit of dimension-less capture failed")
	}
	if mgr.NeedsMetadataProbe(key) {
		t.Fatal("already-probed stream without dimensions must not trigger repeated probes")
	}

	// Even if evicted from memory and re-warmed from disk in the same session,
	// it must remain marked probed so the HD filter never loops.
	mgr.mu.Lock()
	mgr.clearMemThumbsLocked()
	mgr.mu.Unlock()
	if _, ok := mgr.GetThumbnail(key); !ok {
		t.Fatal("re-warming after eviction failed")
	}
	if mgr.NeedsMetadataProbe(key) {
		t.Fatal("re-warmed thumbnail must stay marked probed for the session")
	}
}

func TestExtractThumbStreamMetaRejectsInvalidPayloads(t *testing.T) {
	baseJPEG := makeRound54JPEGBytes(t, 64, 36, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	basePNG := makePNGBytes(t, 64, 36, color.RGBA{R: 10, G: 20, B: 30, A: 255})

	injectJPEGComment := func(comment string) []byte {
		segLen := 2 + len(comment)
		out := make([]byte, 0, len(baseJPEG)+2+segLen)
		out = append(out, baseJPEG[:2]...)
		out = append(out, 0xFF, 0xFE, byte(segLen>>8), byte(segLen))
		out = append(out, comment...)
		out = append(out, baseJPEG[2:]...)
		return out
	}

	badPayloads := []string{
		thumbMetaJPEGPrefix + "v2 w=1920 h=1080",
		thumbMetaJPEGPrefix + "v1 w=999999 h=1080",
		thumbMetaJPEGPrefix + "v1 w=1920",
		thumbMetaJPEGPrefix + "v1 w=0 h=1080",
		thumbMetaJPEGPrefix + "v1 w=-1920 h=1080",
		thumbMetaJPEGPrefix + "v1 fps=99999",
		thumbMetaJPEGPrefix + "v1 w=1920 h=1080 w=1280",
	}
	for _, comment := range badPayloads {
		raw := injectJPEGComment(comment)
		if _, ok := extractThumbStreamMeta(raw); ok {
			t.Fatalf("expected invalid JPEG metadata %q to be rejected", comment)
		}
		if _, err := decodeBoundedThumb(raw); err != nil {
			t.Fatalf("invalid metadata comment %q broke image decode: %v", comment, err)
		}
	}

	// Corrupt CRC in PNG tEXt chunk must be rejected.
	embeddedPNG, ok := embedThumbStreamMetaBytes(basePNG, StreamMeta{Width: 1920, Height: 1080})
	if !ok {
		t.Fatal("embedThumbStreamMetaBytes failed on PNG")
	}
	ihdrLen := binary.BigEndian.Uint32(embeddedPNG[8:12])
	textStart := 20 + int(ihdrLen)
	textLen := binary.BigEndian.Uint32(embeddedPNG[textStart : textStart+4])
	crcPos := textStart + 8 + int(textLen)
	embeddedPNG[crcPos] ^= 0xFF
	if _, ok := extractThumbStreamMeta(embeddedPNG); ok {
		t.Fatal("corrupt PNG tEXt CRC must be rejected")
	}
}

func TestFinishDiskThumbLoadDoesNotOverwriteFreshLiveStreamMeta(t *testing.T) {
	t.Run("fresh_live_capture_with_1080p_meta_not_overwritten_by_stale_480p_disk_read", func(t *testing.T) {
		cacheDir := t.TempDir()
		mgr := NewManager(cacheDir, "", 1, time.Second)
		t.Cleanup(mgr.CancelAll)
		if !mgr.waitStartupRecovery() {
			t.Fatal("startup recovery failed")
		}

		key := "live-overtakes-disk"
		diskImg := makeRound54SolidImage(64, 36, color.RGBA{R: 20, G: 20, B: 20, A: 255})
		liveImg := makeRound54SolidImage(64, 36, color.RGBA{R: 220, G: 220, B: 220, A: 255})

		mgr.mu.Lock()
		snap := mgr.diskSnapshotLocked(thumbDiskName(key))
		// Fresh live capture populates memory (fromDisk=false) and 1080p metadata
		// while an older disk read is still in flight.
		mgr.storeMemThumbLocked(key, liveImg, time.Now(), false)
		mgr.storeStreamMetaLocked(key, StreamMeta{Width: 1920, Height: 1080, FPS: 60})
		mgr.mu.Unlock()

		gotImg, ok := mgr.finishDiskThumbLoadMetaLocked(
			key,
			diskImg,
			StreamMeta{Width: 640, Height: 480, FPS: 25},
			mgr.diskPath(key),
			time.Now().Add(-time.Hour),
			snap,
		)
		if !ok || gotImg != liveImg {
			t.Fatalf("finishDiskThumbLoadMetaLocked = (%v, %v), want live image", gotImg, ok)
		}
		meta, ok := mgr.GetStreamMeta(key)
		if !ok || meta.Width != 1920 || meta.Height != 1080 || meta.FPS != 60 {
			t.Fatalf("StreamMeta = (%+v, %v), want preserved 1920x1080@60", meta, ok)
		}
		if res, ok := mgr.GetResolution(key); !ok || res != "1080P" {
			t.Fatalf("Resolution = (%q, %v), want 1080P", res, ok)
		}
	})

	t.Run("fresh_live_capture_without_meta_not_tainted_by_stale_disk_meta", func(t *testing.T) {
		cacheDir := t.TempDir()
		mgr := NewManager(cacheDir, "", 1, time.Second)
		t.Cleanup(mgr.CancelAll)
		if !mgr.waitStartupRecovery() {
			t.Fatal("startup recovery failed")
		}

		key := "live-no-meta-overtakes-disk"
		diskImg := makeRound54SolidImage(64, 36, color.RGBA{R: 10, G: 10, B: 10, A: 255})
		liveImg := makeRound54SolidImage(64, 36, color.RGBA{R: 200, G: 200, B: 200, A: 255})

		mgr.mu.Lock()
		snap := mgr.diskSnapshotLocked(thumbDiskName(key))
		mgr.storeMemThumbLocked(key, liveImg, time.Now(), false)
		mgr.mu.Unlock()

		gotImg, ok := mgr.finishDiskThumbLoadMetaLocked(
			key,
			diskImg,
			StreamMeta{Width: 640, Height: 480, FPS: 25},
			mgr.diskPath(key),
			time.Now().Add(-time.Hour),
			snap,
		)
		if !ok || gotImg != liveImg {
			t.Fatalf("finishDiskThumbLoadMetaLocked = (%v, %v), want live image", gotImg, ok)
		}
		if meta, ok := mgr.GetStreamMeta(key); ok {
			t.Fatalf("stale disk meta polluted live capture without dimensions: %+v", meta)
		}
	})

	t.Run("disk_backed_thumb_with_existing_dimensions_not_overwritten", func(t *testing.T) {
		cacheDir := t.TempDir()
		mgr := NewManager(cacheDir, "", 1, time.Second)
		t.Cleanup(mgr.CancelAll)
		if !mgr.waitStartupRecovery() {
			t.Fatal("startup recovery failed")
		}

		key := "disk-backed-with-meta"
		diskImg := makeRound54SolidImage(64, 36, color.RGBA{R: 50, G: 50, B: 50, A: 255})

		mgr.mu.Lock()
		snap := mgr.diskSnapshotLocked(thumbDiskName(key))
		mgr.storeMemThumbLocked(key, diskImg, time.Now(), true)
		mgr.storeStreamMetaLocked(key, StreamMeta{Width: 1920, Height: 1080, FPS: 50})
		mgr.mu.Unlock()

		gotImg, ok := mgr.finishDiskThumbLoadMetaLocked(
			key,
			diskImg,
			StreamMeta{Width: 640, Height: 480, FPS: 25},
			mgr.diskPath(key),
			time.Now().Add(-time.Hour),
			snap,
		)
		if !ok || gotImg != diskImg {
			t.Fatalf("finishDiskThumbLoadMetaLocked = (%v, %v), want cached disk image", gotImg, ok)
		}
		meta, ok := mgr.GetStreamMeta(key)
		if !ok || meta.Width != 1920 || meta.Height != 1080 || meta.FPS != 50 {
			t.Fatalf("StreamMeta = (%+v, %v), want preserved 1920x1080@50", meta, ok)
		}
	})

	t.Run("existing_fps_preserved_when_disk_fills_missing_dimensions", func(t *testing.T) {
		cacheDir := t.TempDir()
		mgr := NewManager(cacheDir, "", 1, time.Second)
		t.Cleanup(mgr.CancelAll)
		if !mgr.waitStartupRecovery() {
			t.Fatal("startup recovery failed")
		}

		key := "fps-only-before-disk-dims"
		diskImg := makeRound54SolidImage(64, 36, color.RGBA{R: 70, G: 70, B: 70, A: 255})

		mgr.mu.Lock()
		snap := mgr.diskSnapshotLocked(thumbDiskName(key))
		mgr.storeStreamMetaLocked(key, StreamMeta{FPS: 60})
		mgr.mu.Unlock()

		gotImg, ok := mgr.finishDiskThumbLoadMetaLocked(
			key,
			diskImg,
			StreamMeta{Width: 1920, Height: 1080, FPS: 25},
			mgr.diskPath(key),
			time.Now().Add(-time.Hour),
			snap,
		)
		if !ok || gotImg != diskImg {
			t.Fatalf("finishDiskThumbLoadMetaLocked = (%v, %v), want disk image", gotImg, ok)
		}
		meta, ok := mgr.GetStreamMeta(key)
		if !ok || meta.Width != 1920 || meta.Height != 1080 || meta.FPS != 60 {
			t.Fatalf("StreamMeta = (%+v, %v), want 1920x1080@60 (existing FPS preserved)", meta, ok)
		}
		if res, ok := mgr.GetResolution(key); !ok || res != "1080P" {
			t.Fatalf("Resolution = (%q, %v), want 1080P", res, ok)
		}
	})
}
