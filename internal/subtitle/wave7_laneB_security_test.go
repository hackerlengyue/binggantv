package subtitle

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"binggantv/internal/source"
)

func TestSubtitleFFmpegHTTPInputUsesGuardedProxy(t *testing.T) {
	ffmpeg := executableFixture(t, "ffmpeg")
	whisper := executableFixture(t, asrWhisperCLI)
	modelDir := t.TempDir()
	modelFixture(t, modelDir, "english", "model.bin")
	for _, tc := range []struct {
		name, input string
		wantProxy   bool
	}{
		{"public", "https://media.example.test/live.m3u8", true},
		{"loopback-with-userinfo", "http://test-user@127.0.0.1:12345/live.m3u8", true},
		{"loopback", "http://127.0.0.1:12345/live.m3u8", false},
		{"lan", "http://192.168.1.20/live.m3u8", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertInput := func(t *testing.T, run func() error) {
				t.Helper()
				argsFile := filepath.Join(t.TempDir(), "args")
				t.Setenv("KANKAN_TEST_ARGS", argsFile)
				if err := run(); err != nil {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(argsFile)
				if err != nil {
					t.Fatal(err)
				}
				args := strings.Split(string(raw), "\x00")
				i := slices.Index(args, "-i")
				if i < 0 || i+1 >= len(args) {
					t.Fatal("FFmpeg input argument is missing")
				}
				input := args[i+1]
				if !tc.wantProxy {
					if input != tc.input {
						t.Errorf("FFmpeg input = %q, want direct input %q", input, tc.input)
					}
					return
				}
				u, err := url.Parse(input)
				if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" ||
					u.User != nil || !strings.HasPrefix(u.Path, "/p/") {
					t.Error("FFmpeg did not receive the credential-free loopback proxy URL")
				}
			}
			t.Run("asr", func(t *testing.T) {
				session := NewLiveASRSession(LiveASRConfig{
					StreamURL: tc.input, ModelDir: modelDir, ModelID: "english",
					FFmpegPath: ffmpeg, WhisperBinPath: whisper, DisableSystemProxy: true,
				}, nil)
				assertInput(t, func() error { return session.Run(t.Context()) })
			})
			t.Run("embedded", func(t *testing.T) {
				assertInput(t, func() error {
					return StreamEmbeddedSubtitlesWithOptions(t.Context(), ffmpeg, tc.input, "", nil, "", true, 0, nil)
				})
			})
		})
	}
}

type asrModelTestTransport func(*http.Request) (*http.Response, error)

func (fn asrModelTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestASRModelDownloadRejectsRestrictedRedirects(t *testing.T) {
	const public = "https://models.example.test/model.tar.bz2"
	for _, target := range []string{
		"https://10.0.0.1/model.tar.bz2",
		"https://169.254.169.254/model.tar.bz2",
		"https://metadata.google.internal/model.tar.bz2",
		"https://127.0.0.1/model.tar.bz2",
		"http://127.0.0.1/model.tar.bz2",
	} {
		t.Run(target, func(t *testing.T) {
			client := &http.Client{Transport: asrModelTestTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() != public {
					t.Errorf("transport received unexpected destination %s", req.URL.Redacted())
					return nil, errors.New("unexpected redirect")
				}
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {target}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			})}
			for _, download := range []struct {
				name string
				spec ASRModelSpec
			}{
				{"archive", ASRModelSpec{ID: builtinASRModels[0].id, Name: builtinASRModels[0].name, DownloadURL: public}},
				{"manifest", ASRModelSpec{Files: []ASRDownloadFile{{RelativePath: "model.bin", URL: public}}}},
			} {
				t.Run(download.name, func(t *testing.T) {
					if _, err := DownloadASRModelWithProgress(t.Context(), client, download.spec, t.TempDir(), nil); !errors.Is(err, asrDownloadRestrictedError) {
						t.Errorf("download returned %v, want restricted host error", err)
					}
				})
			}
		})
	}
}

func TestASRModelDownloadSelectsDialGuard(t *testing.T) {
	clientForURL, cleanup, err := asrDownloadClient(&http.Client{Transport: &http.Transport{}})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for _, tc := range []struct {
		rawURL      string
		wantGuarded bool
	}{
		{"https://models.example.test/model.tar.bz2", true},
		{"http://127.0.0.1/model.tar.bz2", false},
		{"https://127.0.0.1/model.tar.bz2", false},
	} {
		if err := checkASRDownloadURL(tc.rawURL); err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(tc.rawURL)
		if err != nil {
			t.Fatal(err)
		}
		if got := source.IsRestrictedDialGuarded(clientForURL(u)); got != tc.wantGuarded {
			t.Errorf("dial guard for %s = %t, want %t", tc.rawURL, got, tc.wantGuarded)
		}
	}
	for _, host := range []string{"10.0.0.1", "169.254.169.254"} {
		if err := checkASRDownloadURL("https://" + host + "/model.tar.bz2"); !errors.Is(err, asrDownloadRestrictedError) {
			t.Errorf("initial download to %s returned %v, want restricted host error", host, err)
		}
	}
}
