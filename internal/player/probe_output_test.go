package player

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The child emits controlled stdout and exits successfully just like ffprobe.
func TestBoundedFFprobeRequiresCompleteJSON(t *testing.T) {
	if mode := os.Getenv("KANKAN_PROBE_TEST_OUTPUT"); mode != "" {
		switch mode {
		case "valid":
			io.WriteString(os.Stdout, `{"streams":[]}`)
		case "malformed":
			io.WriteString(os.Stdout, `{"streams":[{"codec_type":"audio"}`)
		case "oversize":
			io.WriteString(os.Stdout, `{"streams":[]}`)
			os.Stdout.Write(bytes.Repeat([]byte(" "), ffprobeOutputLimit))
		}
		os.Exit(0)
	}
	for _, mode := range []string{"valid", "malformed", "oversize"} {
		t.Run(mode, func(t *testing.T) {
			cmd := newFFmpegCommand(t.Context(), os.Args[0], "-test.run=^TestBoundedFFprobeRequiresCompleteJSON$")
			cmd.Env = append(os.Environ(), "KANKAN_PROBE_TEST_OUTPUT="+mode)
			out, err := runBoundedFFprobe(cmd)
			if mode == "valid" {
				if err != nil || string(out) != `{"streams":[]}` {
					t.Fatalf("valid probe output = %q, %v", out, err)
				}
			} else if err == nil || len(out) != 0 {
				t.Fatalf("accepted %d bytes of %s probe output, error %v", len(out), mode, err)
			}
		})
	}
}

func TestFusionHLSUsesMappedAudioCodec(t *testing.T) {
	ff, fp := FindFFmpeg(""), FindFFprobe("")
	if ff == "" || fp == "" {
		t.Skip("requires ffmpeg and ffprobe")
	}
	dir := t.TempDir()
	gen := exec.CommandContext(t.Context(), ff, "-v", "error", "-f", "lavfi", "-i", "color=size=64x48:duration=1",
		"-f", "lavfi", "-i", "sine=duration=1", "-map", "0:v", "-map", "1:a", "-c:v", "libx264", "-c:a", "aac",
		filepath.Join(dir, "primary.flv"), "-map", "1:a", "-c:a", "pcm_s16le", filepath.Join(dir, "audio.wav"))
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate test media: %v, %s", err, out)
	}
	origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer origin.Close()
	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartSession(t.Context(), StreamOptions{
		URL: origin.URL + "/primary.flv", FusionAudioURL: origin.URL + "/audio.wav", IsFinite: true,
		ForceTransmux: true, FFmpegPath: ff, FFprobePath: fp, DisableSystemProxy: true, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()
	out, err := exec.CommandContext(t.Context(), fp, "-v", "error", "-select_streams", "a:0",
		"-show_entries", "stream=codec_name", "-of", "csv=p=0", sess.LocalURL).Output()
	if err != nil || !strings.Contains(string(out), "aac") {
		t.Fatalf("HLS audio codec = %q, %v, want AAC", out, err)
	}
}

func TestFLVProbeRequiresVideoProfileEvidence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		tag      []byte
		eightBit bool
	}{
		{"enhanced high", []byte{0x90, 'a', 'v', 'c', '1', 1, 100}, true},
		{"enhanced high ten", []byte{0x90, 'a', 'v', 'c', '1', 1, 110}, false},
		{"enhanced coded frame", []byte{0x91, 'a', 'v', 'c', '1', 1, 100}, false},
		{"legacy main", []byte{0x17, 0, 0, 0, 0, 1, 77}, true},
		{"legacy 444 intra", []byte{0x17, 0, 0, 0, 0, 1, 44}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var media flvMedia
			inspectFLVVideoPayload(tc.tag, &media)
			if media.videoCodec != "h264" || media.h264EightBit != tc.eightBit {
				t.Errorf("H.264 codec %q, eight-bit %t, want %t", media.videoCodec, media.h264EightBit, tc.eightBit)
			}
		})
	}
}

func TestFLVAudioBeforeVideoProbeLimit(t *testing.T) {
	// Seventeen AAC tags precede the AVC sequence header. The probe samples sixteen.
	var body bytes.Buffer
	body.Write([]byte{'F', 'L', 'V', 1, 5, 0, 0, 0, 9, 0, 0, 0, 0})
	tag := func(kind byte, data []byte) {
		body.Write([]byte{kind, 0, 0, byte(len(data)), 0, 0, 0, 0, 0, 0, 0})
		body.Write(data)
		body.Write([]byte{0, 0, 0, byte(11 + len(data))})
	}
	for range 17 {
		tag(8, []byte{0xaf, 1, 0})
	}
	tag(9, []byte{0x17, 0, 0, 0, 0, 1, 100})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "video/x-flv")
		http.ServeContent(w, req, "late.flv", time.Time{}, bytes.NewReader(body.Bytes()))
	}))
	defer origin.Close()
	if p := probeHTTPMedia(t.Context(), StreamOptions{URL: origin.URL + "/late.flv"}); !p.isFLV || p.audioOnly {
		t.Errorf("declared A/V stream with late video probed as %+v", p)
	}
}

func TestFFmpegStderrKeepsLatestBytes(t *testing.T) {
	var stderr ffmpegStderr
	var want []byte
	for _, size := range []int{0, 1, ffmpegStderrLimit - 3, 10, ffmpegStderrLimit / 2, ffmpegStderrLimit - 1, ffmpegStderrLimit, ffmpegStderrLimit + 9, 23} {
		p := make([]byte, size)
		for i := range p {
			p[i] = byte(i + len(want))
		}
		want = append(want, p...)
		if n, err := stderr.Write(p); n != size || err != nil {
			t.Fatalf("Write(%d) = %d, %v", size, n, err)
		}
		if got := stderr.String(); got != string(want[max(0, len(want)-ffmpegStderrLimit):]) {
			t.Fatalf("lost log ordering after %d-byte write; retained %d bytes", size, len(got))
		}
	}
}

func BenchmarkFFmpegStderrTail(b *testing.B) {
	for _, size := range []int{256, 32 << 10} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			var stderr ffmpegStderr
			stderr.Write(make([]byte, ffmpegStderrLimit))
			p := make([]byte, size)
			b.ReportAllocs()
			b.SetBytes(int64(size))
			for b.Loop() {
				stderr.Write(p)
			}
		})
	}
}

func TestRelayAudioFileWithAttachedCover(t *testing.T) {
	ff, fp := FindFFmpeg(""), FindFFprobe("")
	if ff == "" || fp == "" {
		t.Skip("requires ffmpeg and ffprobe")
	}
	path := filepath.Join(t.TempDir(), "radio.m4a")
	gen := exec.CommandContext(t.Context(), ff, "-v", "error", "-f", "lavfi", "-i", "sine=duration=1",
		"-f", "lavfi", "-i", "color=size=64x48", "-map", "0:a", "-map", "1:v", "-c:a", "aac",
		"-c:v", "mjpeg", "-frames:v", "1", "-disposition:v:0", "attached_pic", path)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate audio with cover: %v: %s", err, out)
	}
	info, err := ProbeStreamInfo(t.Context(), fp, path, "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if info.Width != 0 || info.VideoCodec != "" || info.AudioCodec != "aac" {
		t.Errorf("audio file reported as %s %dx%d, audio %s", info.VideoCodec, info.Width, info.Height, info.AudioCodec)
	}
	relay := NewRelayServer(false)
	defer relay.Close()
	sess, err := relay.StartSession(t.Context(), StreamOptions{URL: path, AllowLocalFile: true, ForceTransmux: true,
		FFmpegPath: ff, FFprobePath: fp, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Stop()
	out, err := exec.CommandContext(t.Context(), fp, "-v", "error", "-show_entries", "stream=codec_type", "-of", "csv=p=0", sess.LocalURL).Output()
	if !sess.AudioOnly || err != nil || strings.Contains(string(out), "video") || !strings.Contains(string(out), "audio") {
		t.Errorf("HLS audio-only=%t, streams=%q, error=%v", sess.AudioOnly, out, err)
	}
}
