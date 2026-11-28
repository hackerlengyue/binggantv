package player

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"kankan/internal/preview"
)

func TestRound54WindowsRelayPaths(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`file:///C:/Media/a%20%5B1%5D.ts`, `C:\Media\a [1].ts`},
		{`file://C:/Media/a%2B1.ts`, `C:\Media\a+1.ts`},
		{`file://server/share/a%20b.ts`, `\\server\share\a b.ts`},
		{`file:////server/share/a.ts`, `\\server\share\a.ts`},
		{`file:///C%3A/Media/a.ts`, `C:\Media\a.ts`},
		{`file://localhost/C:/Media/a.ts`, `C:\Media\a.ts`},
		{`file:///%5C%5C%3F%5CC:%5CMedia%5Ca.ts`, `\\?\C:\Media\a.ts`},
		{`file:////?/UNC/server/share/a.ts`, `\\?\UNC\server\share\a.ts`},
		{`file://\\?\C:\Media\a.ts`, `\\?\C:\Media\a.ts`},
	} {
		path, err := fileURIPath(tc.raw, true)
		if err != nil || path != tc.want {
			t.Errorf("fileURIPath(%q) = %q, %v, want %q", tc.raw, path, err, tc.want)
		}
		if !NeedsFFmpegTransmux(StreamOptions{URL: tc.raw}) {
			t.Errorf("expected transmux for %q", tc.raw)
		}
	}
	for _, raw := range []string{
		`C:\Media\a [1].mkv`, `C:/Media/a [1].avi`, `C://Media/a.webm`,
		`\\server\share\a.flv`, `\\?\C:\Media\a.ts`,
	} {
		if path, err := normalizeFFmpegInput(raw); err != nil || path != raw {
			t.Errorf("normalizeFFmpegInput(%q) = %q, %v", raw, path, err)
		}
		if !NeedsFFmpegTransmux(StreamOptions{URL: raw}) || canonicalOrigin(raw) != "" {
			t.Errorf("misclassified Windows path %q", raw)
		}
		if err := validateRelayInput(raw, "", false); err == nil {
			t.Errorf("accepted local file %q without permission", raw)
		}
	}
	if NeedsFFmpegTransmux(StreamOptions{URL: `C:\media.ts\a.mp4`}) {
		t.Error("a .ts directory should not trigger transmuxing an MP4")
	}
}

func TestRound54EncodedFileURIPlaysAndProbes(t *testing.T) {
	ffmpeg, ffprobe := preview.FindFFmpeg(""), FindFFprobe("")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("FFmpeg and FFprobe required")
	}
	data := round51Generate(t, ffmpeg, "sample.mp4", "-f", "lavfi", "-i", "testsrc2=s=128x96:r=12:d=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-c:v", "libx264", "-c:a", "aac")
	input := filepath.Join(t.TempDir(), "sample [1]+#.mp4")
	if err := os.WriteFile(input, data, 0o600); err != nil {
		t.Fatal(err)
	}
	uriPath := filepath.ToSlash(input)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	rawURL := (&url.URL{Scheme: "file", Path: uriPath}).String()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	metrics, err := ProbeStreamInfo(ctx, ffprobe, rawURL, "", nil, false)
	if err != nil || metrics.VideoCodec != "h264" {
		t.Fatalf("FFprobe on %q: metrics=%+v, err=%v", rawURL, metrics, err)
	}
	opts := StreamOptions{
		URL: rawURL, FusionAudioURL: rawURL, AllowLocalFile: true, FFmpegPath: ffmpeg,
		FFprobePath: ffprobe, DisableSystemProxy: true, Timeout: 4 * time.Second,
	}
	if localVideoNeedsTranscode(ctx, opts) {
		t.Fatal("local codec probe did not detect the input's H.264 video")
	}
	sess := round51Relay(t, ctx, opts)
	select {
	case <-sess.cmdDone:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	segment := strings.TrimSuffix(sess.LocalURL, "index.m3u8") + "seg_00000.ts"
	output, err := ProbeStreamInfo(ctx, ffprobe, segment, "", nil, false)
	if err != nil || output.VideoCodec != "h264" || output.AudioCodec != "aac" {
		t.Fatalf("transmuxed stream: metrics=%+v, err=%v", output, err)
	}
}

func TestRound54MiniMasterPreservesSessionKeys(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = io.WriteString(w, `#EXTM3U
#EXT-X-VERSION:11
#EXT-X-DEFINE:QUERYPARAM="token"
#EXT-X-SESSION-KEY:METHOD=SAMPLE-AES,URI="skd://license/%2f",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-SESSION-KEY:METHOD=AES-128,X-ASSET-URI="key.bin" URI="key.bin?token={$token}"
#EXT-X-STREAM-INF:BANDWIDTH=120000
video.m3u8?token={$token}
`)
	}))
	t.Cleanup(origin.Close)
	resolved, err := ResolveHLSPreselect(t.Context(), origin.Client(), origin.URL+"/live/master.m3u8?token="+"ab+cd%2Fef%3D", DPIMain, nil, "")
	if err != nil || resolved == nil || !resolved.IsMiniMaster {
		t.Fatalf("preselection = %+v, %v", resolved, err)
	}
	for _, want := range []string{
		`#EXT-X-DEFINE:NAME="token",VALUE="ab+cd/ef="`,
		`#EXT-X-SESSION-KEY:METHOD=SAMPLE-AES,URI="skd://license/%2f",KEYFORMAT="com.apple.streamingkeydelivery"`,
		`#EXT-X-SESSION-KEY:METHOD=AES-128,X-ASSET-URI="key.bin" URI="` + origin.URL + `/live/key.bin?token=ab+cd/ef="`,
		origin.URL + `/live/video.m3u8?token=ab+cd/ef=`,
	} {
		if !strings.Contains(resolved.MiniMasterBody, want) {
			t.Errorf("missing %q in mini-master:\n%s", want, resolved.MiniMasterBody)
		}
	}
}

func TestRound54FFmpegStderrKeepsBoundedTail(t *testing.T) {
	var stderr ffmpegStderr
	for _, chunk := range []string{strings.Repeat("a", ffmpegStderrLimit+73), "diagnostic", strings.Repeat("b", 170)} {
		if n, err := io.WriteString(&stderr, chunk); n != len(chunk) || err != nil {
			t.Fatalf("write returned %d, %v for %d bytes", n, err, len(chunk))
		}
	}
	want := strings.Repeat("a", ffmpegStderrLimit-180) + "diagnostic" + strings.Repeat("b", 170)
	if stderr.String() != want || cap(stderr.tail) != ffmpegStderrLimit {
		t.Fatalf("incorrect diagnostic tail or buffer size: len=%d cap=%d", len(stderr.tail), cap(stderr.tail))
	}
}

func TestRound54FFmpegCancelReleasesSubprocessGroup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix process group test")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cmd := newFFmpegCommand(ctx, "/bin/sh", "-c", `sleep 8 & printf '%s\n' "$!"; wait`)
	if cmd.WaitDelay != 3*time.Second {
		t.Fatalf("FFmpeg WaitDelay = %v", cmd.WaitDelay)
	}
	var stderr ffmpegStderr
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, readErr := bufio.NewReader(stdout).ReadString('\n')
	pid, pidErr := strconv.Atoi(strings.TrimSpace(line))
	cancel()
	start := time.Now()
	waitErr := cmd.Wait()
	if readErr != nil || pidErr != nil || pid <= 0 {
		t.Fatalf("child PID = %q, read error %v, parse error %v", line, readErr, pidErr)
	}
	if waitErr == nil || time.Since(start) >= 2*time.Second {
		// A surviving child holds the inherited stderr pipe open until WaitDelay.
		if child, err := os.FindProcess(pid); err == nil {
			_ = child.Kill()
		}
		t.Fatalf("process group did not stop promptly: duration=%v err=%v", time.Since(start), waitErr)
	}
}
