package player

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFusionVideoEOFCutoffArgs(t *testing.T) {
	for _, tc := range []struct {
		name                                      string
		audio                                     string
		finiteVideo, proxied, finiteAudio, padded bool
	}{
		{"finite video and live HTTP audio", "http://127.0.0.1/audio", true, true, false, true},
		{"finite video and finite HTTP audio", "http://127.0.0.1/audio", true, true, true, true},
		{"live video and live HTTP audio", "http://127.0.0.1/audio", false, true, false, false},
		{"finite video and RTSP audio", "rtsp://origin.example/radio", true, false, false, true},
		{"finite video and local audio", "short.wav", true, false, false, true},
		{"finite video without companion", "", true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := StreamOptions{URL: "https://origin.example/video", IsFinite: tc.finiteVideo,
				FusionAudioURL: tc.audio, fusionAudioProxied: tc.proxied, fusionAudioFinite: tc.finiteAudio}
			args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", true)
			if slices.Contains(args, "-shortest") != tc.padded || slices.Contains(args, "apad") != tc.padded {
				t.Errorf("want video-controlled cutoff=%t, got %v", tc.padded, args)
			}
			if tc.proxied {
				videoInput, audioInput := slices.Index(args, opts.URL), slices.Index(args, tc.audio)
				wantReconnect := !tc.finiteVideo && !tc.finiteAudio
				if got := slices.Contains(args[videoInput+1:audioInput], "-reconnect"); got != wantReconnect {
					t.Errorf("companion reconnect=%t, want %t", got, wantReconnect)
				}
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
	shortAudio, err := os.ReadFile(filepath.Join(dir, "short.aac"))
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
	// Some providers expose AAC behind a playlist-shaped URL. The proxy sees
	// neither an advertised length nor an ENDLIST, and FFmpeg can hit real EOF.
	mux.HandleFunc("/short.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/aac")
		w.(http.Flusher).Flush()
		if r.Method != http.MethodHead {
			_, _ = w.Write(shortAudio)
		}
	})
	// Unknown-length chunked AAC whose server stalls on any reconnect attempt.
	// Finite video must finish via apad without reconnecting the companion audio.
	var stallAudioFetches atomic.Int32
	mux.HandleFunc("/short-stall-on-reconnect", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/aac")
		w.(http.Flusher).Flush()
		if r.Method == http.MethodHead {
			return
		}
		// Allow probeHTTPMedia's ranged probe, then serve the chunked audio once
		// to FFmpeg and stall on any reconnect attempt.
		if r.Header.Get("Range") == "bytes=0-511" || stallAudioFetches.Add(1) == 1 {
			_, _ = w.Write(shortAudio)
			return
		}
		// Stall until the client disconnects (would hang FFmpeg if reconnect ran).
		<-r.Context().Done()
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
		{"/long.aac", 0},
		{"/short.m3u8", 0},
		{"/short-stall-on-reconnect", 0},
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
			if tc.path == "/short-stall-on-reconnect" {
				if got := stallAudioFetches.Load(); got != 1 {
					t.Fatalf("FFmpeg audio fetches = %d, want 1", got)
				}
			}
			// Probe both streams in the TS to check that early audio EOF is
			// padded and long audio is cut at video EOF.
			out, err := exec.CommandContext(ctx, fp, "-v", "error", "-show_entries",
				"stream=index,codec_type,start_time,duration:packet=stream_index,pts_time,duration_time",
				"-of", "json", filepath.Join(sess.tempDir, "seg_00000.ts")).CombinedOutput()
			if err != nil {
				t.Fatalf("probe segment: %v: %s", err, out)
			}
			type streamTiming struct {
				Index    int     `json:"index"`
				Kind     string  `json:"codec_type"`
				Start    float64 `json:"start_time,string"`
				Duration float64 `json:"duration,string"`
			}
			var probe struct {
				Streams []streamTiming `json:"streams"`
				Packets []struct {
					Stream   int      `json:"stream_index"`
					PTS      *float64 `json:"pts_time,string"`
					Duration float64  `json:"duration_time,string"`
				} `json:"packets"`
			}
			if err := json.Unmarshal(out, &probe); err != nil {
				t.Fatalf("decode segment timing: %v: %s", err, out)
			}
			streams := make(map[string]streamTiming, len(probe.Streams))
			for _, stream := range probe.Streams {
				streams[stream.Kind] = stream
			}
			video, hasVideo := streams["video"]
			audio, hasAudio := streams["audio"]
			if !hasVideo || !hasAudio {
				t.Fatalf("segment must contain audio and video: %+v", probe.Streams)
			}
			if !(video.Duration >= 0.95 && video.Duration <= 1.05) {
				t.Fatalf("video duration = %.3fs, want approximately 1 second", video.Duration)
			}
			// The TS stream duration can omit AAC frames in the last PES packet.
			audioStart, audioEnd := math.Inf(1), math.Inf(-1)
			for _, packet := range probe.Packets {
				if packet.Stream == audio.Index && packet.PTS != nil {
					audioStart = min(audioStart, *packet.PTS)
					audioEnd = max(audioEnd, *packet.PTS+packet.Duration)
				}
			}
			offset := float64(tc.offset) / 1000
			const timingTolerance = 0.10 // AAC priming and MPEG-TS frame boundaries.
			if !(math.Abs(audioStart-video.Start-offset) <= timingTolerance &&
				math.Abs(audioEnd-audioStart-(video.Duration-offset)) <= timingTolerance &&
				math.Abs(audioEnd-video.Start-video.Duration) <= timingTolerance) {
				t.Fatalf("audio packet span=%.3fs–%.3fs, want start near %.3fs and end near video EOF %.3fs",
					audioStart, audioEnd, video.Start+offset, video.Start+video.Duration)
			}
		})
	}
}
