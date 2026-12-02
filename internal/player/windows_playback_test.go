package player

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"binggantv/internal/testmedia"
)

func TestWindowsMediaInput(t *testing.T) {
	const drive = `D:\片 库\A&B+100%#1.mkv`
	const share = `\\nas\片 库\A&B+100%#1.mkv`
	const leaf = "片%20库/A%26B+100%25%231.mkv"
	for _, tc := range []struct{ input, want string }{
		{drive, drive}, {share, share},
		{"file:///D:/" + leaf, drive},
		{"file://localhost/D:/" + leaf, drive},
		{"file://D%3A/" + leaf, drive},
		{`file://D:\` + leaf, drive},
		{"file://nas/" + leaf, share},
		{"file:////nas/" + leaf, share},
		{"file:///%5C%5Cnas%5C" + leaf, share},
		{"file://%5C%5Cnas%5C" + leaf, share},
		{`file:///\\nas\` + leaf, share},
		{"file:////?/UNC/nas/" + leaf, `\\?\UNC\` + share[2:]},
		{"file://localhost/%3F/D:/" + leaf, `\\?\` + drive},
		{"file:///D:/%2520.ts", `D:\%20.ts`},
		{"https://iptv.test/a%2Fb?x=1&y=2", "https://iptv.test/a%2Fb?x=1&y=2"},
	} {
		got, err := resolveMediaInput(tc.input, true)
		if err != nil || got != tc.want {
			t.Errorf("resolveMediaInput(%q) = %q, %v; want %q", tc.input, got, err, tc.want)
		}
		external, _, err := prepareExternalTarget(tc.input, "windows")
		if err != nil || external != tc.want {
			t.Errorf("external target for %q = %q, %v; want %q", tc.input, external, err, tc.want)
		}
	}
	if path, _, err := prepareExternalTarget("file:///D:/片%20库/100%.ts", "windows"); err != nil || path != `D:\片 库\100%.ts` {
		t.Errorf("legacy external path = %q, %v", path, err)
	}
	// The literal-percent repair is shared by the external launcher, the relay
	// and the built-in guard, so a legacy malformed escape resolves to the
	// same literal file name everywhere instead of splitting the decision.
	if got, err := resolveMediaInput("file:///D:/invalid%xx", true); err != nil || got != `D:\invalid%xx` {
		t.Errorf("resolveMediaInput(invalid escape) = %q, %v; want the literal file name", got, err)
	}
	for _, input := range []string{"file:///C:/clip%00.ts", "file:////?/UNC/media.example/share/x.mp4"} {
		if _, err := resolveMediaInput(input, true); err == nil {
			t.Errorf("accepted invalid input %q", input)
		}
	}
}

func TestWindowsLocalAppDataMPVLaunchArguments(t *testing.T) {
	env := setupExternalTestEnv(t, "windows")
	env.envMap["LOCALAPPDATA"] = `D:\用户 目录\Local`
	const playerPath = `D:\用户 目录\Local\Programs\mpv\mpv.exe`
	env.statSet[playerPath] = true
	const target = `https://iptv.test/片%20名?x=a&y=%22b%22`
	if err := LaunchExternalPlayer(ExternalMPV, target); err != nil {
		t.Fatal(err)
	}
	if len(env.ran) != 1 || env.ran[0].name != playerPath || !slices.Equal(env.ran[0].args, []string{"--", target}) {
		t.Fatalf("launched %+v", env.ran)
	}
}

func TestLocalHLSUsesLiteralTempDirectoryAndRelativeFusionInputs(t *testing.T) {
	ffmpeg := FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("ffmpeg is unavailable")
	}
	root := t.TempDir()
	t.Chdir(root)
	const media = "片 名 & 100%.ts"
	if err := os.WriteFile(media, testmedia.MakeSegment(t, ffmpeg, "mpegts"), 0600); err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(root, "临时 %v %05d")
	if err := os.Mkdir(temp, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(name, temp)
	}

	for _, fmp4 := range []bool{false, true} {
		opts := StreamOptions{URL: media, FusionAudioURL: media, AllowLocalFile: true, IsFinite: true, UseFMP4HLS: fmp4, TranscodeVideo: true}
		sess, err := startFFmpegHLSAttempt(t.Context(), "127.0.0.1:1", ffmpeg, opts, media, false, false, false, true)
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Stop()
		manifest, err := readRelayFile(filepath.Join(sess.tempDir, "index.m3u8"))
		if err != nil {
			t.Fatal(err)
		}
		if !hasReadyHLSSegment(sess.tempDir, manifest, fmp4) || strings.Contains(string(manifest), root) {
			t.Fatalf("invalid local playlist for fMP4=%v: %s", fmp4, manifest)
		}
		sess.Stop()
		if _, err := os.Stat(sess.tempDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("session directory after stop: %v", err)
		}
	}
}

func TestStopClosesServingSegment(t *testing.T) {
	s := &Session{tempDir: t.TempDir()}
	path := filepath.Join(s.tempDir, "seg_00001.ts")
	if err := os.WriteFile(path, []byte("segment"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := s.openSegment(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.closeSegment(f)
	s.Stop()
	var buf [1]byte
	if _, err := f.Read(buf[:]); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("serving handle after Stop: %v", err)
	}
	if _, err := os.Stat(s.tempDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("segment directory after Stop: %v", err)
	}
}

func TestLocalHLSAcceptsOnlySingleFileNames(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "seg.ts"), []byte("segment"), 0600); err != nil {
		t.Fatal(err)
	}
	r := NewRelayServer(false)
	r.sessions["session"] = &Session{tempDir: dir}
	defer r.Close()
	for _, name := range []string{`folder\seg.ts`, `C:seg.ts`, `seg.ts:old`} {
		if runtime.GOOS != "windows" {
			// These are legal Unix filenames. A plain open would return HTTP 200.
			if err := os.WriteFile(filepath.Join(dir, name), []byte("other"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(http.MethodGet, "/hls/session/"+url.PathEscape(name), nil)
		rec := httptest.NewRecorder()
		r.handleLocalHLS(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: HTTP %d", name, rec.Code)
		}
	}
}

func TestWindowsBundledMediaToolDiscovery(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "电视 Player")
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	r56Swap(t, &bundledBinaryGOOS, "windows")
	r56Swap(t, &bundledExecutablePathFn, func() (string, error) { return filepath.Join(dir, "binggantv.exe"), nil })
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		path := filepath.Join(dir, "bin", name+".exe")
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if got := FindBundledBinary(name); got != path {
			t.Errorf("bundled %s = %q, want %q", name, got, path)
		}
		if got := FindBundledBinary(name + ":other"); got != "" {
			t.Errorf("accepted stream name %q", got)
		}
	}
	if runtime.GOOS == "windows" {
		t.Setenv("PATH", "")
		if got := FindFFmpeg(""); got != filepath.Join(dir, "bin", "ffmpeg.exe") {
			t.Errorf("FindFFmpeg = %q", got)
		}
		if got := FindFFprobe(""); got != filepath.Join(dir, "bin", "ffprobe.exe") {
			t.Errorf("FindFFprobe = %q", got)
		}
	}
}

func TestCancelFFmpegStartupRemovesSessionDirectory(t *testing.T) {
	ffmpeg := FindFFmpeg("")
	if ffmpeg == "" {
		t.Skip("ffmpeg is unavailable")
	}
	temp := t.TempDir()
	for _, name := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(name, temp)
	}
	started := make(chan struct{}, 1)
	unblock := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-req.Context().Done():
		case <-unblock:
		}
	}))
	defer origin.Close()
	var worker sync.WaitGroup
	defer worker.Wait()
	defer close(unblock)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	opts := StreamOptions{URL: origin.URL + "/live", DisableSystemProxy: true}
	finished := make(chan error, 1)
	worker.Go(func() {
		s, err := startFFmpegHLSAttempt(ctx, "127.0.0.1:1", ffmpeg, opts, opts.URL, false, false, false, false)
		s.Stop()
		finished <- err
	})
	select {
	case <-started:
		cancel()
	case err := <-finished:
		t.Fatalf("FFmpeg exited before connecting: %v", err)
	case <-ctx.Done():
		t.Fatal("FFmpeg did not connect")
	}
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled startup: %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("canceled startup did not reap FFmpeg")
	}
	if dirs, err := filepath.Glob(filepath.Join(temp, "kankan-hls-*")); err != nil || len(dirs) != 0 {
		t.Fatalf("after cancel, directories=%q, err=%v", dirs, err)
	}
}
