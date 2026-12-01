package subtitle

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestWave11SubtitleFFmpegRejectsNetworkAndDevicePaths(t *testing.T) {
	for _, path := range []string{
		"file://fixture.invalid/share/movie.mkv", "file://localhost:445/share/movie.mkv",
		"file:////fixture.invalid/share/movie.mkv", "file://localhost/%5C%5Cfixture.invalid/share/movie.mkv",
		"file:///movie%00.mkv", "file://localhost/movie%0A.mkv", "file:///movie%7F.mkv",
		"file:///%5C%5C.%5Cpipe%5Cmedia", "file:///%5C%5C%3F%5CC:%5Cmedia.mkv",
		`\\fixture.invalid\share\movie.mkv`, "//fixture.invalid/share/movie.mkv",
		`\\?\UNC\fixture.invalid\share\movie.mkv`, `\\?\C:\media\movie.mkv`, `\\.\pipe\media`,
		"//?/C:/media/movie.mkv", "//./pipe/media",
	} {
		if got, err := validatedFFmpegMediaInput(path); err == nil {
			t.Errorf("accepted %q as %q", path, got)
		}
	}
	for _, path := range []string{
		"file:///C:/media/movie%20title.mkv", "file://LOCALHOST/tmp/movie.mkv", "file:/tmp/movie.mkv",
		`C:\media\movie.mkv`, "clips/movie.mkv",
	} {
		if got, err := validatedFFmpegMediaInput(path); err != nil || got == "" {
			t.Errorf("local input %q produced %q (%v)", path, got, err)
		}
	}
}

func TestWave11ASRBinaryOverrideValidation(t *testing.T) {
	for _, tc := range []struct {
		goos, path string
		want       bool
	}{
		{"windows", `C:\tools\WHISPER.EXE`, true},
		{"windows", `c:/tools/whisper-cli.exe`, true},
		{"windows", `C:\tools\whisper`, false},
		{"windows", `C:\tools\whisper.cmd`, false},
		{"windows", `.\whisper.exe`, false},
		{"windows", `C:tools\whisper.exe`, false},
		{"windows", `C:\tools\..\whisper.exe`, false},
		{"windows", `C:/tools/../whisper.exe`, false},
		{"windows", `\\fixture.invalid\share\ffmpeg.exe`, false},
		{"windows", `//fixture.invalid/share/ffmpeg.exe`, false},
		{"windows", `\\?\C:\tools\ffmpeg.exe`, false},
		{runtime.GOOS, filepath.Join(t.TempDir(), "tool.exe"), true},
		{runtime.GOOS, "./tools/whisper.exe", false},
		{runtime.GOOS, "//fixture.invalid/share/ffmpeg.exe", false},
	} {
		if got := isASRBinaryOverridePath(tc.path, tc.goos); got != tc.want {
			t.Errorf("%s override %q accepted = %t, want %t", tc.goos, tc.path, got, tc.want)
		}
	}
	dir := t.TempDir()
	t.Chdir(dir)
	local := writeBinaryFixture(t, dir, "wave11-helper.exe")
	if got, err := lookPathOrDirs(local, nil, runtime.GOOS); err != nil || got != local {
		t.Fatalf("absolute override resolved to %q (%v)", got, err)
	}
	if got, err := lookPathOrDirs("./wave11-helper.exe", nil, runtime.GOOS); err == nil || got != "" {
		t.Fatalf("relative override resolved to %q (%v)", got, err)
	}
}

func TestWave11ASRWindowsPATHIgnoresCWDAndPATHEXT(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires Windows PATH lookup")
	}
	cwd, shims, install := t.TempDir(), t.TempDir(), t.TempDir()
	t.Chdir(cwd)
	const name = "wave11-whisper"
	writeBinaryFixture(t, cwd, name+".exe")
	writeBinaryFixture(t, shims, name+".cmd")
	want := writeBinaryFixture(t, install, name+".exe")
	t.Setenv("PATHEXT", ".CMD;.EXE")
	t.Setenv("PATH", strings.Join([]string{cwd, shims, install}, ";"))
	if got, err := lookPathOrDirs(name, nil, "windows"); err != nil || got != want {
		t.Fatalf("bare name resolved to %q (%v), want %q", got, err, want)
	}
}

func TestWave11ASRLoopbackRedirectStaysOnLoopback(t *testing.T) {
	const initial = "http://127.0.0.1/model"
	for _, tc := range []struct {
		target  string
		wantErr bool
	}{
		{"https://models.example.test/model", true},
		{"http://127.0.0.2/model", false},
		{"https://localhost/model", false},
	} {
		t.Run(tc.target, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: asrModelTestTransport(func(req *http.Request) (*http.Response, error) {
				calls++
				resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: req}
				if calls == 1 {
					resp.StatusCode = http.StatusFound
					resp.Header.Set("Location", tc.target)
				}
				return resp, nil
			})}
			clientForURL, cleanup, err := asrDownloadClient(client)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, initial, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := clientForURL(req.URL).Do(req)
			if tc.wantErr {
				if !errors.Is(err, asrDownloadLoopbackRedirectError) || calls != 1 {
					t.Fatalf("loopback escape produced %v after %d requests", err, calls)
				}
			} else {
				if err != nil || calls != 2 {
					t.Fatalf("loopback redirect produced %v after %d requests", err, calls)
				}
				resp.Body.Close()
			}
		})
	}
}

func TestWave11ASRDownloadBoundsAggregateStagingBytes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		contentLength int64
	}{
		{"declared Content-Length", 6},
		{"streaming without Content-Length", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			client := &http.Client{Transport: asrModelTestTransport(func(req *http.Request) (*http.Response, error) {
				requests = append(requests, req.URL.Path)
				return &http.Response{
					StatusCode: http.StatusOK, ContentLength: tc.contentLength,
					Body: io.NopCloser(strings.NewReader("123456")), Request: req,
				}, nil
			})}
			spec := ASRModelSpec{ID: "custom", Files: []ASRDownloadFile{
				{URL: "https://models.example/first", RelativePath: "first.txt"},
				{URL: "https://models.example/second", RelativePath: "second.txt"},
				{URL: "https://models.example/third", RelativePath: "third.txt"},
			}}
			const limit = 10
			root := t.TempDir()
			_, err := downloadASRModelFilesWithLimit(t.Context(), client, spec, root, limit, func(progress ASRDownloadProgress) {
				if progress.BytesDone > limit {
					t.Errorf("download exceeded budget: %+v", progress)
				}
			})
			if err == nil || !strings.Contains(err.Error(), "超出大小限制") {
				t.Fatalf("download over total budget returned %v", err)
			}
			if !slices.Equal(requests, []string{"/first", "/second"}) {
				t.Errorf("requests = %v, want to stop at second file", requests)
			}
			if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
				t.Errorf("failed install left %v in model directory: %v", entries, err)
			}
		})
	}
}

func TestWave11MediaDownloadErrorsRedactURLs(t *testing.T) {
	const (
		password = "fixture-password"
		token    = "fixture-token"
		modelURL = "https://reader:" + password + "@models.example/model.tar.bz2?token=" + token
	)
	sentinel := errors.New("fixture transport error")
	client := &http.Client{Transport: asrModelTestTransport(func(*http.Request) (*http.Response, error) {
		return nil, sentinel
	})}
	for _, tc := range []struct {
		name string
		run  func(*testing.T) error
	}{
		{"archive", func(t *testing.T) error {
			_, err := DownloadASRModel(t.Context(), client, ASRModelSpec{ID: "english", DownloadURL: modelURL}, t.TempDir())
			return err
		}},
		{"manifest", func(t *testing.T) error {
			_, err := DownloadASRModel(t.Context(), client, ASRModelSpec{Files: []ASRDownloadFile{
				{URL: modelURL, RelativePath: "model.onnx"},
			}}, t.TempDir())
			return err
		}},
		{"subtitles", func(t *testing.T) error {
			_, err := FetchSubtitleFromURL(t.Context(), client, "https://source.example/captions.srt?token="+token, nil)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run(t)
			var urlErr *url.Error
			if !errors.Is(err, sentinel) || !errors.As(err, &urlErr) {
				t.Fatalf("download error lost its cause: %v", err)
			}
			for _, secret := range []string{password, token, "reader@"} {
				if strings.Contains(err.Error(), secret) || strings.Contains(urlErr.URL, secret) {
					t.Errorf("download error contains a credential: %v", err)
				}
			}
		})
	}
}
