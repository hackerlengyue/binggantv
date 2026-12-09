package player

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
)

func TestParseVideoProbeOutputMPEGTSPrograms(t *testing.T) {
	t.Run("multi-programme selects highest-resolution video programme", func(t *testing.T) {
		raw := `{
			"format": {"format_name": "mpegts"},
			"programs": [
				{
					"program_id": 101,
					"streams": [
						{"index": 0, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 640, "height": 360, "disposition": {"attached_pic": 0}},
						{"index": 1, "codec_type": "audio", "codec_name": "aac", "disposition": {"attached_pic": 0}}
					]
				},
				{
					"program_id": 202,
					"streams": [
						{"index": 2, "codec_type": "video", "codec_name": "vp9", "pix_fmt": "yuv420p", "width": 320, "height": 180, "disposition": {"attached_pic": 0}},
						{"index": 3, "codec_type": "audio", "codec_name": "aac", "disposition": {"attached_pic": 0}}
					]
				}
			],
			"streams": [
				{"index": 0, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 640, "height": 360},
				{"index": 1, "codec_type": "audio", "codec_name": "aac"},
				{"index": 2, "codec_type": "video", "codec_name": "vp9", "pix_fmt": "yuv420p", "width": 320, "height": 180},
				{"index": 3, "codec_type": "audio", "codec_name": "aac"}
			]
		}`
		codec, transcode, hasVideo, incomplete, hasAudio, prog := parseVideoProbeOutput([]byte(raw), true)
		wantProg := mpegtsProgramSelection{set: true, id: 101, videoPos: 0}
		if prog != wantProg {
			t.Fatalf("mpegtsProgram = %+v, want %+v", prog, wantProg)
		}
		if codec != "h264" || transcode || !hasVideo || incomplete || !hasAudio {
			t.Fatalf("got codec=%q transcode=%v hasVideo=%v incomplete=%v hasAudio=%v", codec, transcode, hasVideo, incomplete, hasAudio)
		}
	})

	t.Run("multi-programme selects second programme when higher resolution", func(t *testing.T) {
		raw := `{
			"format": {"format_name": "mpegts"},
			"programs": [
				{
					"program_id": 101,
					"streams": [
						{"index": 0, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 640, "height": 360},
						{"index": 1, "codec_type": "audio", "codec_name": "aac"}
					]
				},
				{
					"program_id": 202,
					"streams": [
						{"index": 2, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 1920, "height": 1080},
						{"index": 3, "codec_type": "audio", "codec_name": "aac"}
					]
				}
			]
		}`
		_, _, hasVideo, _, _, prog := parseVideoProbeOutput([]byte(raw), true)
		wantProg := mpegtsProgramSelection{set: true, id: 202, videoPos: 0}
		if prog != wantProg || !hasVideo {
			t.Fatalf("mpegtsProgram = %+v, hasVideo = %v, want %+v, true", prog, hasVideo, wantProg)
		}
	})

	t.Run("multi-programme equal resolution tie-breaks by lowest stream index", func(t *testing.T) {
		raw := `{
			"format": {"format_name": "mpegts"},
			"programs": [
				{
					"program_id": 202,
					"streams": [
						{"index": 4, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 1280, "height": 720}
					]
				},
				{
					"program_id": 101,
					"streams": [
						{"index": 0, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 1280, "height": 720}
					]
				}
			]
		}`
		_, _, _, _, _, prog := parseVideoProbeOutput([]byte(raw), true)
		wantProg := mpegtsProgramSelection{set: true, id: 101, videoPos: 0}
		if prog != wantProg {
			t.Fatalf("mpegtsProgram = %+v, want %+v", prog, wantProg)
		}
	})

	t.Run("multi-video programme records exact winning video position and evaluates its codec", func(t *testing.T) {
		raw := `{
			"format": {"format_name": "mpegts"},
			"programs": [
				{
					"program_id": 0,
					"streams": [
						{"index": 0, "codec_type": "video", "codec_name": "mpeg4", "pix_fmt": "yuv420p", "width": 160, "height": 120},
						{"index": 1, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 640, "height": 360},
						{"index": 2, "codec_type": "audio", "codec_name": "aac"}
					]
				},
				{
					"program_id": 202,
					"streams": [
						{"index": 3, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 320, "height": 180},
						{"index": 4, "codec_type": "audio", "codec_name": "aac"}
					]
				}
			]
		}`
		codec, transcode, hasVideo, _, hasAudio, prog := parseVideoProbeOutput([]byte(raw), true)
		wantProg := mpegtsProgramSelection{set: true, id: 0, videoPos: 1}
		if prog != wantProg {
			t.Fatalf("mpegtsProgram = %+v, want %+v", prog, wantProg)
		}
		if codec != "h264" || transcode || !hasVideo || !hasAudio {
			t.Fatalf("got codec=%q transcode=%v hasVideo=%v hasAudio=%v, want h264, false, true, true", codec, transcode, hasVideo, hasAudio)
		}
	})

	t.Run("explicit audio or fusion evaluates 0:v:0 instead of highest-ranked programme", func(t *testing.T) {
		raw := `{
			"format": {"format_name": "mpegts"},
			"programs": [
				{
					"program_id": 101,
					"streams": [
						{"index": 0, "codec_type": "video", "codec_name": "mpeg4", "pix_fmt": "yuv420p", "width": 320, "height": 180},
						{"index": 1, "codec_type": "audio", "codec_name": "aac"}
					]
				},
				{
					"program_id": 202,
					"streams": [
						{"index": 2, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 1280, "height": 720},
						{"index": 3, "codec_type": "audio", "codec_name": "aac"}
					]
				}
			],
			"streams": [
				{"index": 0, "codec_type": "video", "codec_name": "mpeg4", "pix_fmt": "yuv420p", "width": 320, "height": 180},
				{"index": 1, "codec_type": "audio", "codec_name": "aac"},
				{"index": 2, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 1280, "height": 720},
				{"index": 3, "codec_type": "audio", "codec_name": "aac"}
			]
		}`
		codec, transcode, hasVideo, _, hasAudio, prog := parseVideoProbeOutput([]byte(raw), false)
		if prog.set {
			t.Fatalf("expected unset mpegtsProgram when allowProgramMap=false, got %+v", prog)
		}
		if codec != "mpeg4" || !transcode || !hasVideo || !hasAudio {
			t.Fatalf("got codec=%q transcode=%v hasVideo=%v hasAudio=%v, want mpeg4, true, true, true", codec, transcode, hasVideo, hasAudio)
		}
	})

	t.Run("single-programme TS falls back to default selection", func(t *testing.T) {
		raw := `{
			"format": {"format_name": "mpegts"},
			"programs": [
				{
					"program_id": 1,
					"streams": [
						{"index": 0, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 1280, "height": 720},
						{"index": 1, "codec_type": "audio", "codec_name": "aac"}
					]
				}
			],
			"streams": [
				{"index": 0, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 1280, "height": 720},
				{"index": 1, "codec_type": "audio", "codec_name": "aac"}
			]
		}`
		codec, _, hasVideo, _, hasAudio, prog := parseVideoProbeOutput([]byte(raw), true)
		if prog.set || codec != "h264" || !hasVideo || !hasAudio {
			t.Fatalf("got prog=%+v codec=%q hasVideo=%v hasAudio=%v", prog, codec, hasVideo, hasAudio)
		}
	})

	t.Run("non-TS format ignores programs", func(t *testing.T) {
		raw := `{
			"format": {"format_name": "mov,mp4,m4a,3gp,3g2,mj2"},
			"programs": [
				{"program_id": 1, "streams": [{"index": 0, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 1280, "height": 720}]},
				{"program_id": 2, "streams": [{"index": 1, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 640, "height": 360}]}
			],
			"streams": [
				{"index": 0, "codec_type": "video", "codec_name": "h264", "pix_fmt": "yuv420p", "width": 1280, "height": 720}
			]
		}`
		_, _, hasVideo, _, _, prog := parseVideoProbeOutput([]byte(raw), true)
		if prog.set || !hasVideo {
			t.Fatalf("got prog=%+v hasVideo=%v, want unset prog and hasVideo=true", prog, hasVideo)
		}
	})

	t.Run("audio-only multi-programme TS falls back cleanly", func(t *testing.T) {
		raw := `{
			"format": {"format_name": "mpegts"},
			"programs": [
				{"program_id": 101, "streams": [{"index": 0, "codec_type": "audio", "codec_name": "aac"}]},
				{"program_id": 202, "streams": [{"index": 1, "codec_type": "audio", "codec_name": "aac"}]}
			],
			"streams": [
				{"index": 0, "codec_type": "audio", "codec_name": "aac"},
				{"index": 1, "codec_type": "audio", "codec_name": "aac"}
			]
		}`
		_, _, hasVideo, _, hasAudio, prog := parseVideoProbeOutput([]byte(raw), true)
		if prog.set || hasVideo || !hasAudio {
			t.Fatalf("got prog=%+v hasVideo=%v hasAudio=%v, want unset prog, false, true", prog, hasVideo, hasAudio)
		}
	})
}

func TestBuildFFmpegHLSArgsMPEGTSProgramMapping(t *testing.T) {
	hasPair := func(args []string, flag, value string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == flag && args[i+1] == value {
				return true
			}
		}
		return false
	}

	t.Run("multi-programme maps exact video position and optional audio from same programme", func(t *testing.T) {
		opts := StreamOptions{
			URL:           "http://example.test/live.ts",
			mpegtsProgram: mpegtsProgramSelection{set: true, id: 101, videoPos: 1},
		}
		args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)
		if !hasPair(args, "-map", "0:p:101:v:1") || !hasPair(args, "-map", "0:p:101:a:0?") {
			t.Fatalf("expected programme-scoped -map args, got %v", args)
		}
	})

	t.Run("programme ID 0 maps cleanly", func(t *testing.T) {
		opts := StreamOptions{
			URL:           "http://example.test/live.ts",
			mpegtsProgram: mpegtsProgramSelection{set: true, id: 0, videoPos: 0},
		}
		args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)
		if !hasPair(args, "-map", "0:p:0:v:0") || !hasPair(args, "-map", "0:p:0:a:0?") {
			t.Fatalf("expected programme 0 -map args, got %v", args)
		}
	})

	t.Run("unset programme omits -map", func(t *testing.T) {
		opts := StreamOptions{URL: "http://example.test/live.ts"}
		args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)
		if slices.Contains(args, "-map") {
			t.Fatalf("expected no -map when mpegtsProgram is unset, got %v", args)
		}
	})

	t.Run("explicit audio track overrides programme mapping", func(t *testing.T) {
		opts := StreamOptions{
			URL:                "http://example.test/live.ts",
			ExplicitAudioTrack: true,
			AudioTrackIndex:    0,
			mpegtsProgram:      mpegtsProgramSelection{set: true, id: 101, videoPos: 0},
		}
		args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)
		if !hasPair(args, "-map", "0:v:0?") || !hasPair(args, "-map", "0:a:0?") {
			t.Fatalf("expected explicit audio track mapping, got %v", args)
		}
		if hasPair(args, "-map", "0:p:101:v:0") {
			t.Fatalf("unexpected programme mapping when ExplicitAudioTrack is set: %v", args)
		}
	})

	t.Run("non-zero audio track index overrides programme mapping", func(t *testing.T) {
		opts := StreamOptions{
			URL:             "http://example.test/live.ts",
			AudioTrackIndex: 1,
			mpegtsProgram:   mpegtsProgramSelection{set: true, id: 101, videoPos: 0},
		}
		args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)
		if !hasPair(args, "-map", "0:v:0?") || !hasPair(args, "-map", "0:a:1?") {
			t.Fatalf("expected AudioTrackIndex mapping, got %v", args)
		}
		if hasPair(args, "-map", "0:p:101:v:0") {
			t.Fatalf("unexpected programme mapping when AudioTrackIndex > 0: %v", args)
		}
	})

	t.Run("fusion dual-stream mapping overrides programme mapping", func(t *testing.T) {
		opts := StreamOptions{
			URL:            "http://example.test/live.ts",
			FusionAudioURL: "http://example.test/audio.aac",
			mpegtsProgram:  mpegtsProgramSelection{set: true, id: 101, videoPos: 0},
		}
		args := BuildFFmpegHLSArgs(opts, opts.URL, "seg_%05d.ts", "index.m3u8", false)
		if !hasPair(args, "-map", "0:v:0") || !hasPair(args, "-map", "1:a:0?") {
			t.Fatalf("expected fusion mapping, got %v", args)
		}
		if hasPair(args, "-map", "0:p:101:v:0") {
			t.Fatalf("unexpected programme mapping when FusionAudioURL is set: %v", args)
		}
	})
}

func TestProbeVideoOutputStrategyTimeoutFallback(t *testing.T) {
	if os.Getenv("KANKAN_FAKE_SLOW_FFPROBE") == "1" {
		time.Sleep(5 * time.Second)
		os.Exit(0)
	}
	dir := t.TempDir()
	fakeProbe := filepath.Join(dir, "ffprobe")
	script := "#!/bin/sh\nsleep 5\n"
	if err := os.WriteFile(fakeProbe, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	useFMP4, copyCodec, transcode, hasVideo, audioOnly, needsFull, prog := probeVideoOutputStrategy(t.Context(), StreamOptions{
		URL:         "http://127.0.0.1:1/live.ts",
		FFprobePath: fakeProbe,
		SecondOpen:  true,
		Timeout:     150 * time.Millisecond,
	})
	if useFMP4 || copyCodec != "" || !transcode || hasVideo || audioOnly || needsFull || prog.set {
		t.Fatalf("timeout fallback = (%v, %q, %v, %v, %v, %v, %+v), want (false, \"\", true, false, false, false, unset)",
			useFMP4, copyCodec, transcode, hasVideo, audioOnly, needsFull, prog)
	}
}

func TestMPEGTSMultiProgrammeRelayMapsSameProgramme(t *testing.T) {
	ff, fp := FindFFmpeg(""), FindFFprobe("")
	if ff == "" || fp == "" {
		t.Skip("requires ffmpeg and ffprobe")
	}
	dir := t.TempDir()

	// Program 101: 640x360 video + mono (1ch) audio.
	// Program 202: 320x180 video + stereo (2ch) audio.
	// Without programme-scoped -map, FFmpeg selects 640x360 (prog 101) + stereo (prog 202).
	multiTS := filepath.Join(dir, "multi.ts")
	genMulti := exec.CommandContext(t.Context(), ff, "-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=640x360:rate=25:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
		"-f", "lavfi", "-i", "testsrc=size=320x180:rate=25:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=2",
		"-map", "0:v", "-map", "1:a", "-map", "2:v", "-map", "3:a",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a:0", "aac", "-ac:a:0", "1", "-b:a:0", "64k",
		"-c:a:1", "aac", "-ac:a:1", "2", "-b:a:1", "192k",
		"-program", "program_num=101:st=0:st=1",
		"-program", "program_num=202:st=2:st=3",
		"-f", "mpegts", multiTS,
	)
	if out, err := genMulti.CombinedOutput(); err != nil {
		t.Fatalf("generate multi-programme TS: %v, %s", err, out)
	}

	// Program 101: two video streams (160x120 first, 640x360 second) + mono audio.
	// Program 202: 320x180 video + stereo audio.
	multiVideoProgTS := filepath.Join(dir, "multi_video_prog.ts")
	genMultiVideoProg := exec.CommandContext(t.Context(), ff, "-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=160x120:rate=25:duration=2",
		"-f", "lavfi", "-i", "testsrc=size=640x360:rate=25:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
		"-f", "lavfi", "-i", "testsrc=size=320x180:rate=25:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=2",
		"-map", "0:v", "-map", "1:v", "-map", "2:a", "-map", "3:v", "-map", "4:a",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a:0", "aac", "-ac:a:0", "1", "-b:a:0", "64k",
		"-c:a:1", "aac", "-ac:a:1", "2", "-b:a:1", "192k",
		"-program", "program_num=101:st=0:st=1:st=2",
		"-program", "program_num=202:st=3:st=4",
		"-f", "mpegts", multiVideoProgTS,
	)
	if out, err := genMultiVideoProg.CombinedOutput(); err != nil {
		t.Fatalf("generate multi-video-programme TS: %v, %s", err, out)
	}

	// Program 101 (stream 0): MPEG-4 video 320x180 + mono audio.
	// Program 202 (stream 2): H.264 video 640x360 + stereo audio.
	// With ExplicitAudioTrack or Fusion, FFmpeg maps 0:v:0 (MPEG-4), so the relay
	// MUST transcode video instead of stream-copying MPEG-4.
	mixedCodecTS := filepath.Join(dir, "mixed_codec.ts")
	genMixedCodec := exec.CommandContext(t.Context(), ff, "-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x180:rate=25:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
		"-f", "lavfi", "-i", "testsrc=size=640x360:rate=25:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=2",
		"-map", "0:v", "-map", "1:a", "-map", "2:v", "-map", "3:a",
		"-c:v:0", "mpeg4", "-q:v:0", "5",
		"-c:v:1", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a:0", "aac", "-ac:a:0", "1", "-b:a:0", "64k",
		"-c:a:1", "aac", "-ac:a:1", "2", "-b:a:1", "192k",
		"-program", "program_num=101:st=0:st=1",
		"-program", "program_num=202:st=2:st=3",
		"-f", "mpegts", mixedCodecTS,
	)
	if out, err := genMixedCodec.CombinedOutput(); err != nil {
		t.Fatalf("generate mixed-codec multi-programme TS: %v, %s", err, out)
	}

	fusionAudio := filepath.Join(dir, "fusion_audio.ts")
	genFusionAudio := exec.CommandContext(t.Context(), ff, "-y", "-v", "error",
		"-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000:duration=2",
		"-c:a", "aac", "-ac", "2", "-b:a", "128k",
		"-f", "mpegts", fusionAudio,
	)
	if out, err := genFusionAudio.CombinedOutput(); err != nil {
		t.Fatalf("generate fusion audio: %v, %s", err, out)
	}

	singleTS := filepath.Join(dir, "single.ts")
	genSingle := exec.CommandContext(t.Context(), ff, "-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=size=320x180:rate=25:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
		"-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-ac", "2", "-b:a", "128k",
		"-f", "mpegts", singleTS,
	)
	if out, err := genSingle.CombinedOutput(); err != nil {
		t.Fatalf("generate single-programme TS: %v, %s", err, out)
	}

	origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer origin.Close()

	relay := NewRelayServer(false)
	defer relay.Close()

	probeStreams := func(t *testing.T, localURL string) (videoCodec string, videoW, videoH, audioCh int64, raw []byte) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), fp, "-v", "error",
			"-show_entries", "stream=codec_type,codec_name,width,height,channels",
			"-of", "json", localURL).Output()
		if err != nil {
			t.Fatalf("ffprobe relay output: %v", err)
		}
		for _, s := range ojson.ParseBytes(out).Get("streams").Array() {
			switch strings.ToLower(s.Get("codec_type").String()) {
			case "video":
				videoCodec = strings.ToLower(s.Get("codec_name").String())
				videoW = s.Get("width").Int()
				videoH = s.Get("height").Int()
			case "audio":
				audioCh = s.Get("channels").Int()
			}
		}
		return videoCodec, videoW, videoH, audioCh, out
	}

	t.Run("two-programme TS locks video and audio to programme 101", func(t *testing.T) {
		sess, err := relay.StartSession(t.Context(), StreamOptions{
			URL:                origin.URL + "/multi.ts",
			IsFinite:           true,
			ForceTransmux:      true,
			FFmpegPath:         ff,
			FFprobePath:        fp,
			DisableSystemProxy: true,
			Timeout:            8 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()

		_, videoW, videoH, audioCh, out := probeStreams(t, sess.LocalURL)
		if videoW != 640 || videoH != 360 {
			t.Fatalf("relay video = %dx%d, want 640x360 (programme 101); raw=%s", videoW, videoH, out)
		}
		if audioCh != 1 {
			t.Fatalf("relay audio channels = %d, want 1 (programme 101, not programme 202 stereo); raw=%s", audioCh, out)
		}
	})

	t.Run("two-programme TS with TranscodeVideo=true still locks audio to programme 101", func(t *testing.T) {
		sess, err := relay.StartSession(t.Context(), StreamOptions{
			URL:                origin.URL + "/multi.ts",
			IsFinite:           true,
			ForceTransmux:      true,
			TranscodeVideo:     true,
			FFmpegPath:         ff,
			FFprobePath:        fp,
			DisableSystemProxy: true,
			Timeout:            10 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()

		if !sess.TranscodesVideo {
			t.Fatalf("expected TranscodesVideo=true when TranscodeVideo is requested")
		}
		_, videoW, videoH, audioCh, out := probeStreams(t, sess.LocalURL)
		if videoW != 640 || videoH != 360 || audioCh != 1 {
			t.Fatalf("TranscodeVideo=true got %dx%d audio=%dch, want 640x360 1ch; raw=%s", videoW, videoH, audioCh, out)
		}
	})

	t.Run("two-programme TS with QualityEnhance=true still locks audio to programme 101", func(t *testing.T) {
		sess, err := relay.StartSession(t.Context(), StreamOptions{
			URL:                origin.URL + "/multi.ts",
			IsFinite:           true,
			ForceTransmux:      true,
			QualityEnhance:     true,
			FFmpegPath:         ff,
			FFprobePath:        fp,
			DisableSystemProxy: true,
			Timeout:            10 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()

		if !sess.TranscodesVideo {
			t.Fatalf("expected TranscodesVideo=true when QualityEnhance is enabled")
		}
		_, videoW, videoH, audioCh, out := probeStreams(t, sess.LocalURL)
		if videoW != 640 || videoH != 360 || audioCh != 1 {
			t.Fatalf("QualityEnhance=true got %dx%d audio=%dch, want 640x360 1ch; raw=%s", videoW, videoH, audioCh, out)
		}
	})

	t.Run("multi-video programme maps winning 640x360 video and matching mono audio", func(t *testing.T) {
		sess, err := relay.StartSession(t.Context(), StreamOptions{
			URL:                origin.URL + "/multi_video_prog.ts",
			IsFinite:           true,
			ForceTransmux:      true,
			FFmpegPath:         ff,
			FFprobePath:        fp,
			DisableSystemProxy: true,
			Timeout:            8 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()

		_, videoW, videoH, audioCh, out := probeStreams(t, sess.LocalURL)
		if videoW != 640 || videoH != 360 {
			t.Fatalf("multi-video programme video = %dx%d, want 640x360 (not 160x120); raw=%s", videoW, videoH, out)
		}
		if audioCh != 1 {
			t.Fatalf("multi-video programme audio = %dch, want 1ch (programme 101); raw=%s", audioCh, out)
		}
	})

	t.Run("ExplicitAudioTrack on mixed-codec multi-programme TS transcodes 0:v:0 MPEG-4", func(t *testing.T) {
		sess, err := relay.StartSession(t.Context(), StreamOptions{
			URL:                origin.URL + "/mixed_codec.ts",
			IsFinite:           true,
			ForceTransmux:      true,
			ExplicitAudioTrack: true,
			AudioTrackIndex:    0,
			FFmpegPath:         ff,
			FFprobePath:        fp,
			DisableSystemProxy: true,
			Timeout:            10 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()

		if !sess.TranscodesVideo {
			t.Fatalf("expected TranscodesVideo=true when 0:v:0 is MPEG-4")
		}
		videoCodec, videoW, videoH, _, out := probeStreams(t, sess.LocalURL)
		if videoCodec != "h264" || videoW != 320 || videoH != 180 {
			t.Fatalf("ExplicitAudioTrack got codec=%q %dx%d, want h264 320x180; raw=%s", videoCodec, videoW, videoH, out)
		}
	})

	t.Run("Fusion on mixed-codec multi-programme TS transcodes 0:v:0 MPEG-4", func(t *testing.T) {
		sess, err := relay.StartSession(t.Context(), StreamOptions{
			URL:                origin.URL + "/mixed_codec.ts",
			FusionAudioURL:     origin.URL + "/fusion_audio.ts",
			IsFinite:           true,
			ForceTransmux:      true,
			FFmpegPath:         ff,
			FFprobePath:        fp,
			DisableSystemProxy: true,
			Timeout:            10 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()

		if !sess.TranscodesVideo {
			t.Fatalf("expected TranscodesVideo=true when Fusion maps 0:v:0 MPEG-4")
		}
		videoCodec, videoW, videoH, audioCh, out := probeStreams(t, sess.LocalURL)
		if videoCodec != "h264" || videoW != 320 || videoH != 180 || audioCh != 2 {
			t.Fatalf("Fusion got codec=%q %dx%d audio=%dch, want h264 320x180 2ch; raw=%s", videoCodec, videoW, videoH, audioCh, out)
		}
	})

	t.Run("UDP MPEG-TS with TranscodeVideo and QualityEnhance maps same programme", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			transcodeVideo bool
			qualityEnhance bool
		}{
			{name: "transcode", transcodeVideo: true},
			{name: "quality_enhance", qualityEnhance: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				udpAddr := pc.LocalAddr().String()
				_ = pc.Close()

				senderCtx, stopSender := context.WithCancel(t.Context())
				defer stopSender()
				sender := exec.CommandContext(senderCtx, ff, "-v", "error", "-re",
					"-stream_loop", "-1", "-i", multiTS,
					"-map", "0:p:101", "-map", "0:p:202",
					"-program", "program_num=101:st=0:st=1",
					"-program", "program_num=202:st=2:st=3",
					"-c", "copy",
					"-f", "mpegts", "udp://"+udpAddr+"?pkt_size=1316",
				)
				if err := sender.Start(); err != nil {
					t.Fatalf("start udp sender: %v", err)
				}
				defer func() {
					stopSender()
					_ = sender.Wait()
				}()

				sess, err := relay.StartSession(t.Context(), StreamOptions{
					URL:                "udp://" + udpAddr + "?reuse=1",
					TranscodeVideo:     tc.transcodeVideo,
					QualityEnhance:     tc.qualityEnhance,
					FFmpegPath:         ff,
					FFprobePath:        fp,
					DisableSystemProxy: true,
					Timeout:            10 * time.Second,
				})
				if err != nil {
					t.Fatal(err)
				}
				defer sess.Stop()

				_, videoW, videoH, audioCh, out := probeStreams(t, sess.LocalURL)
				if videoW != 640 || videoH != 360 {
					t.Fatalf("udp %s video = %dx%d, want 640x360; raw=%s", tc.name, videoW, videoH, out)
				}
				if audioCh != 1 {
					t.Fatalf("udp %s audio = %dch, want 1ch (programme 101, not programme 202 stereo); raw=%s", tc.name, audioCh, out)
				}
			})
		}
	})

	t.Run("single-programme TS continues to work cleanly", func(t *testing.T) {
		sess, err := relay.StartSession(t.Context(), StreamOptions{
			URL:                origin.URL + "/single.ts",
			IsFinite:           true,
			ForceTransmux:      true,
			FFmpegPath:         ff,
			FFprobePath:        fp,
			DisableSystemProxy: true,
			Timeout:            8 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()

		_, videoW, videoH, audioCh, out := probeStreams(t, sess.LocalURL)
		if videoW != 320 || videoH != 180 || audioCh != 2 {
			t.Fatalf("single-programme TS output mismatch: %dx%d audio=%dch raw=%s", videoW, videoH, audioCh, out)
		}
	})
}
