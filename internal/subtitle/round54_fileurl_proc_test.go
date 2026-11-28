package subtitle

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRound54NormalizeMediaInput(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		goos string
		want string
	}{
		{
			name: "unix_simple",
			raw:  "file:///path/to/video.mp4",
			goos: "linux",
			want: "/path/to/video.mp4",
		},
		{
			name: "unix_encoded_spaces_and_specials",
			raw:  "file:///Users/alice/Movies/clip%20%231%3Fv=2.mp4",
			goos: "darwin",
			want: "/Users/alice/Movies/clip #1?v=2.mp4",
		},
		{
			name: "unix_localhost_host",
			raw:  "file://localhost/path/to/a%20b.mp4",
			goos: "linux",
			want: "/path/to/a b.mp4",
		},
		{
			name: "unix_trailing_space_encoded",
			raw:  "file:///tmp/clip.mp4%20",
			goos: "darwin",
			want: "/tmp/clip.mp4 ",
		},
		{
			name: "unix_trailing_space_literal",
			raw:  "file:///tmp/clip.mp4 ",
			goos: "linux",
			want: "/tmp/clip.mp4 ",
		},
		{
			name: "raw_path_trailing_space_preserved",
			raw:  "/tmp/clip.mp4 ",
			goos: "darwin",
			want: "/tmp/clip.mp4 ",
		},
		{
			name: "windows_three_slash_drive",
			raw:  "file:///C:/path/video.mp4",
			goos: "windows",
			want: `C:\path\video.mp4`,
		},
		{
			name: "windows_three_slash_spaces_and_trailing_space",
			raw:  "file:///C:/Users/Alice/my%20video.mp4%20",
			goos: "windows",
			want: `C:\Users\Alice\my video.mp4 `,
		},
		{
			name: "windows_two_slash_drive",
			raw:  "file://C:/path/video.mp4",
			goos: "windows",
			want: `C:\path\video.mp4`,
		},
		{
			name: "windows_two_slash_drive_backslashes",
			raw:  `file://C:\path\my%20video.mp4`,
			goos: "windows",
			want: `C:\path\my video.mp4`,
		},
		{
			name: "unix_two_slash_drive",
			raw:  "file://C:/path/video.mp4",
			goos: "linux",
			want: "C:/path/video.mp4",
		},
		{
			name: "windows_unc",
			raw:  "file://host/share/video.mp4",
			goos: "windows",
			want: `\\host\share\video.mp4`,
		},
		{
			name: "windows_unc_spaces_and_trailing_space",
			raw:  "file://nas/media/demo%20clip.mkv%20",
			goos: "windows",
			want: `\\nas\media\demo clip.mkv `,
		},
		{
			name: "unix_unc",
			raw:  "file://host/share/video.mp4",
			goos: "darwin",
			want: "//host/share/video.mp4",
		},
		{
			name: "windows_raw_extended_drive",
			raw:  `\\?\C:\path\video.mp4`,
			goos: "windows",
			want: `C:\path\video.mp4`,
		},
		{
			name: "windows_raw_extended_drive_trailing_space",
			raw:  `\\?\C:\path\clip.mp4 `,
			goos: "windows",
			want: `C:\path\clip.mp4 `,
		},
		{
			name: "windows_raw_extended_unc",
			raw:  `\\?\UNC\server\share\video.mp4`,
			goos: "windows",
			want: `\\server\share\video.mp4`,
		},
		{
			name: "windows_fileurl_extended_backslash_drive",
			raw:  `file:///\\?\C:\path\my%20video.mp4%20`,
			goos: "windows",
			want: `C:\path\my video.mp4 `,
		},
		{
			name: "windows_fileurl_extended_slash_q_drive",
			raw:  "file:///?/C:/path/video.mp4",
			goos: "windows",
			want: `C:\path\video.mp4`,
		},
		{
			name: "windows_fileurl_extended_encoded_q_drive",
			raw:  "file://%3F/C:/path/video.mp4",
			goos: "windows",
			want: `C:\path\video.mp4`,
		},
		{
			name: "windows_fileurl_extended_unc",
			raw:  "file:///?/UNC/server/share/my%20video.mp4",
			goos: "windows",
			want: `\\server\share\my video.mp4`,
		},
		{
			name: "http_passthrough",
			raw:  "http://example.com/live/a%20b.m3u8?token=1",
			goos: "linux",
			want: "http://example.com/live/a%20b.m3u8?token=1",
		},
		{
			name: "https_passthrough",
			raw:  "https://cdn.example.com/video.mp4",
			goos: "windows",
			want: "https://cdn.example.com/video.mp4",
		},
		{
			name: "rtsp_passthrough",
			raw:  "rtsp://127.0.0.1:554/stream",
			goos: "darwin",
			want: "rtsp://127.0.0.1:554/stream",
		},
		{
			name: "raw_windows_drive_passthrough",
			raw:  `C:\foo\bar.mp4`,
			goos: "windows",
			want: `C:\foo\bar.mp4`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeMediaInputForOS(tc.raw, tc.goos); got != tc.want {
				t.Fatalf("normalizeMediaInputForOS(%q, %q) = %q, want %q", tc.raw, tc.goos, got, tc.want)
			}
		})
	}
}

func TestRound54LocalDetectionAndASRCaptureArgs(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  bool
	}{
		{`C:\foo\bar.mp4`, true},
		{`c:/foo/bar.mp4`, true},
		{`\\server\share\video.mp4`, true},
		{`\\?\C:\foo\bar.mp4`, true},
		{"file:///path/to/video.mp4", true},
		{"file:///C:/path/video.mp4", true},
		{"file://C:/path/video.mp4", true},
		{"/tmp/video.mp4 ", true},
		{"http://example.com/live.m3u8", false},
		{"https://example.com/live.m3u8", false},
		{"rtsp://127.0.0.1:554/live", false},
		{"a://example.com/stream", false},
		{"", false},
	} {
		if got := isLocalMediaInput(tc.input); got != tc.want {
			t.Errorf("isLocalMediaInput(%q) = %v, want %v", tc.input, got, tc.want)
		}
		if got := isLocalASRInput(tc.input); got != tc.want {
			t.Errorf("isLocalASRInput(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}

	// ASR audioCaptureArgs must decode file:// URLs (preserving trailing space) and keep -re pacing.
	sess := NewLiveASRSession(LiveASRConfig{StreamURL: "file:///tmp/my%20audio.wav%20"}, nil)
	args, err := sess.audioCaptureArgs()
	if err != nil {
		t.Fatal(err)
	}
	idx := slices.Index(args, "-i")
	wantPath := normalizeMediaInput("file:///tmp/my%20audio.wav%20")
	if idx < 1 || idx+1 >= len(args) || args[idx-1] != "-re" || args[idx+1] != wantPath {
		t.Fatalf("audioCaptureArgs(file URL) = %q, want -re -i %q", args, wantPath)
	}

	// Windows drive path must be treated as local/finite and passed directly to -i.
	winSess := NewLiveASRSession(LiveASRConfig{StreamURL: `C:\Users\Alice\audio.mp4`}, nil)
	winArgs, err := winSess.audioCaptureArgs()
	if err != nil {
		t.Fatal(err)
	}
	idx = slices.Index(winArgs, "-i")
	if idx < 1 || idx+1 >= len(winArgs) || winArgs[idx-1] != "-re" || winArgs[idx+1] != `C:\Users\Alice\audio.mp4` {
		t.Fatalf("audioCaptureArgs(Windows drive) = %q, want -re -i C:\\Users\\Alice\\audio.mp4", winArgs)
	}

	// HTTP URL passes through unchanged without -re when IsFinite is false.
	httpSess := NewLiveASRSession(LiveASRConfig{StreamURL: "http://example.com/live%201.ts"}, nil)
	httpArgs, err := httpSess.audioCaptureArgs()
	if err != nil {
		t.Fatal(err)
	}
	idx = slices.Index(httpArgs, "-i")
	if idx < 0 || idx+1 >= len(httpArgs) || slices.Contains(httpArgs, "-re") || httpArgs[idx+1] != "http://example.com/live%201.ts" {
		t.Fatalf("audioCaptureArgs(HTTP) = %q, want no -re and passthrough URL", httpArgs)
	}
}

func TestRound54StreamEmbeddedSubtitlesNormalizesFileURLAndWindowsDrive(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixture")
	}
	dir := t.TempDir()
	capturedInputFile := filepath.Join(dir, "captured-input")
	fakeFF := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" +
		"prev=\"\"\n" +
		"for arg in \"$@\"; do\n" +
		"  if [ \"$prev\" = \"-i\" ]; then\n" +
		"    printf '%s' \"$arg\" > \"" + capturedInputFile + "\"\n" +
		"  fi\n" +
		"  prev=\"$arg\"\n" +
		"done\n" +
		"printf 'WEBVTT\\n\\n00:00:00.000 --> 00:00:01.000\\nhello\\n'\n"
	if err := os.WriteFile(fakeFF, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. file:// URL with spaces & trailing space arrives decoded at -i.
	var cues []Cue
	err := StreamEmbeddedSubtitlesWithOptions(
		context.Background(),
		fakeFF,
		"file:///tmp/my%20sub.mkv%20",
		"",
		nil,
		"http://127.0.0.1:8080",
		true,
		0,
		func(c Cue) { cues = append(cues, c) },
	)
	if err != nil {
		t.Fatalf("StreamEmbeddedSubtitlesWithOptions(file URL): %v", err)
	}
	if len(cues) != 1 || cues[0].Text != "hello" {
		t.Fatalf("cues = %+v, want one hello cue", cues)
	}
	gotInput, err := os.ReadFile(capturedInputFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotInput) != "/tmp/my sub.mkv " {
		t.Fatalf("ffmpeg -i = %q, want %q", string(gotInput), "/tmp/my sub.mkv ")
	}

	// 2. Windows drive path is treated as local even when ProxyURL is set.
	err = StreamEmbeddedSubtitlesWithOptions(
		context.Background(),
		fakeFF,
		`C:\Users\Alice\movie.mkv`,
		"",
		nil,
		"http://127.0.0.1:8080",
		true,
		0,
		nil,
	)
	if err != nil {
		t.Fatalf("StreamEmbeddedSubtitlesWithOptions(Windows drive): %v", err)
	}
	gotInput, err = os.ReadFile(capturedInputFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotInput) != `C:\Users\Alice\movie.mkv` {
		t.Fatalf("ffmpeg -i = %q, want %q", string(gotInput), `C:\Users\Alice\movie.mkv`)
	}
}

func TestRound54ConfigureSubprocess(t *testing.T) {
	// Must be safe on nil.
	configureSubprocess(nil)

	cmd := exec.CommandContext(context.Background(), "ffmpeg", "-version")
	configureSubprocess(cmd)

	if cmd.WaitDelay != 3*time.Second {
		t.Fatalf("cmd.WaitDelay = %v, want %v", cmd.WaitDelay, 3*time.Second)
	}
	if cmd.SysProcAttr == nil {
		t.Fatal("cmd.SysProcAttr is nil")
	}

	attrVal := reflect.ValueOf(cmd.SysProcAttr).Elem()
	if runtime.GOOS == "windows" {
		f := attrVal.FieldByName("HideWindow")
		if !f.IsValid() || !f.Bool() {
			t.Fatalf("expected SysProcAttr.HideWindow == true on windows, got valid=%v val=%v", f.IsValid(), f)
		}
		return
	}

	f := attrVal.FieldByName("Setpgid")
	if !f.IsValid() || !f.Bool() {
		t.Fatalf("expected SysProcAttr.Setpgid == true on %s, got valid=%v val=%v", runtime.GOOS, f.IsValid(), f)
	}
	if cmd.Cancel == nil {
		t.Fatal("expected cmd.Cancel to be configured on unix")
	}

	// Verify cancelling a configured subprocess kills the entire process group (including grandchildren).
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	proc := exec.CommandContext(ctx, "/bin/sh", "-c", `sleep 30 & echo $! > "$1"; wait`, "sh", pidFile)
	configureSubprocess(proc)
	if err := proc.Start(); err != nil {
		t.Fatalf("start shell: %v", err)
	}

	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(pidFile)
		if err == nil {
			if n, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && n > 0 {
				childPID = n
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if childPID == 0 {
		cancel()
		_ = proc.Wait()
		t.Fatal("timed out waiting for grandchild pid")
	}

	startCancel := time.Now()
	cancel()
	_ = proc.Wait()
	if elapsed := time.Since(startCancel); elapsed > 2*time.Second {
		t.Fatalf("subprocess cancel took %v, expected prompt process-group kill", elapsed)
	}

	alive := true
	checkDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(checkDeadline) {
		if err := exec.Command("kill", "-0", strconv.Itoa(childPID)).Run(); err != nil {
			alive = false
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if alive {
		_ = exec.Command("kill", "-9", strconv.Itoa(childPID)).Run()
		t.Fatalf("grandchild pid %d survived process-group cancel", childPID)
	}
}
