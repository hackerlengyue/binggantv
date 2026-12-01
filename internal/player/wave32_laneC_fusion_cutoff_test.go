package player

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestFusionVideoEOFCutoffArgs(t *testing.T) {
	for _, tc := range []struct {
		name                                        string
		audio                                       string
		finiteVideo, proxied, finiteAudio, shortest bool
	}{
		{"finite video and live HTTP audio", "http://127.0.0.1/audio", true, true, false, true},
		{"finite video and finite HTTP audio", "http://127.0.0.1/audio", true, true, true, false},
		{"live video and live HTTP audio", "http://127.0.0.1/audio", false, true, false, false},
		{"finite video and RTSP audio", "rtsp://origin.example/radio", true, false, false, true},
		{"finite video and local audio", "short.wav", true, false, false, false},
		{"finite video without companion", "", true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := StreamOptions{URL: "https://origin.example/video", IsFinite: tc.finiteVideo,
				FusionAudioURL: tc.audio, fusionAudioProxied: tc.proxied, fusionAudioFinite: tc.finiteAudio}
			args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", true)
			i := slices.Index(args, "-shortest")
			if (i >= 0) != tc.shortest || (i >= 0 && i < slices.Index(args, tc.audio)) {
				t.Errorf("want output -shortest=%t, got %v", tc.shortest, args)
			}
		})
	}
}

func TestFusionVideoEOFCutoffHLS(t *testing.T) {
	ff, fp := FindFFmpeg(""), FindFFprobe("")
	if ff == "" || fp == "" {
		t.Skip("requires ffmpeg and ffprobe")
	}

	dir := t.TempDir()
	video := filepath.Join(dir, "video.mp4")
	gen := exec.CommandContext(t.Context(), ff, "-v", "error", "-f", "lavfi", "-i", "color=size=64x48:duration=1",
		"-f", "lavfi", "-i", "sine=duration=4", "-map", "0:v", "-c:v", "libx264", video,
		"-map", "1:a", "-c:a", "aac", filepath.Join(dir, "long.aac"),
		"-map", "1:a", "-t", "0.3", "-c:a", "aac", filepath.Join(dir, "short.aac"))
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate inputs: %v: %s", err, out)
	}
	longAudio, err := os.ReadFile(filepath.Join(dir, "long.aac"))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/radio", func(w http.ResponseWriter, r *http.Request) {
		// A chunked response models a radio stream with no advertised duration.
		w.Header().Set("Content-Type", "audio/aac")
		w.(http.Flusher).Flush()
		if r.Method != http.MethodHead {
			_, _ = w.Write(longAudio)
		}
	})
	mux.Handle("/", http.FileServer(http.Dir(dir)))
	origin := httptest.NewServer(mux)
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()

	for _, tc := range []struct {
		path   string
		offset int
	}{
		{"/radio", 250},
		{"/short.aac", 0},
	} {
		t.Run(strings.TrimPrefix(tc.path, "/"), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			sess, err := relay.StartSession(ctx, StreamOptions{
				URL: video, AllowLocalFile: true, FusionAudioURL: origin.URL + tc.path, FusionAudioOffsetMs: tc.offset,
				ForceTransmux: true, FFmpegPath: ff, FFprobePath: fp, DisableSystemProxy: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Stop()
			select {
			case <-sess.cmdDone:
			case <-ctx.Done():
				t.Fatal("FFmpeg did not finish")
			}
			if sess.exitErr != nil || !sess.endListWritten {
				t.Fatalf("FFmpeg exit=%v, ENDLIST=%t", sess.exitErr, sess.endListWritten)
			}
			// Probe the TS itself: the playlist EXTINF can describe just the
			// video even when the segment contains seconds of trailing audio.
			out, err := exec.CommandContext(ctx, fp, "-v", "error", "-show_entries", "format=duration",
				"-of", "csv=p=0", filepath.Join(sess.tempDir, "seg_00000.ts")).CombinedOutput()
			if err != nil {
				t.Fatalf("probe segment: %v: %s", err, out)
			}
			seconds, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
			if err != nil || !(seconds >= 0.95 && seconds <= 1.15) {
				t.Fatalf("segment duration = %q, want approximately 1 second", out)
			}
		})
	}
}
