package subtitle

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBundledSubtitleBinaryDiscovery(t *testing.T) {
	originalExecutablePath := executablePathFn
	t.Cleanup(func() { executablePathFn = originalExecutablePath })
	t.Setenv("PATH", t.TempDir())

	for _, goos := range []string{"darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			if goos == "darwin" && runtime.GOOS == "windows" {
				t.Skip("POSIX execute bits are not represented on Windows NTFS")
			}
			if goos == "windows" && runtime.GOOS != "windows" {
				t.Skip("Windows executable discovery requires a drive-rooted filesystem")
			}
			exeDir := t.TempDir()
			ext := ".exe"
			if goos == "darwin" {
				exeDir = filepath.Join(exeDir, "Kankan.app", "Contents", "MacOS")
				ext = ""
			}
			executablePathFn = func() (string, error) { return filepath.Join(exeDir, "Kankan"+ext), nil }
			resources := filepath.Join(exeDir, "..", "Resources")
			systemDir := t.TempDir()
			for i, name := range []string{"ffmpeg", asrSherpa, asrSherpaOffline, punctuationCLIName, asrWhisperCLI} {
				dir := filepath.Join(exeDir, "bin")
				if i == 1 {
					dir = exeDir
				}
				if goos == "darwin" && i%2 == 0 {
					dir = filepath.Join(resources, "bin")
				} else if goos == "darwin" && i == 3 {
					dir = resources
				}
				want := writeBinaryFixture(t, dir, name+ext)
				writeBinaryFixture(t, systemDir, name+ext)
				writeBinaryFixture(t, os.Getenv("PATH"), name+ext)
				got, err := lookPathOrDirs(name, []string{systemDir}, goos)
				if err != nil || got != want {
					t.Errorf("%s: resolved %q (%v), want %q", name, got, err, want)
				}
			}
		})
	}
}

func writeBinaryFixture(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("fixture"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWindowsDottedBinaryNamesAndWhisperShims(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows executable discovery requires a drive-rooted filesystem")
	}
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	for _, name := range []string{"whisper.cpp", "sherpa-onnx-1.10"} {
		exe := writeBinaryFixture(t, dir, name+".exe")
		equal(t, name, findBinaryInDirs([]string{dir}, "windows", name), exe)
		got, err := lookPathOrDirs(exe, nil, "windows")
		if err != nil || got != exe {
			t.Errorf("explicit %s: resolved %q (%v), want %q", name, got, err, exe)
		}
		if got, err := lookPathOrDirs(filepath.Join(dir, name), nil, "windows"); got != "" || err == nil {
			t.Errorf("extensionless override %s resolved to %q (%v)", name, got, err)
		}
	}
	for _, ext := range []string{".cmd", ".bat"} {
		shimDir := t.TempDir()
		shim := writeBinaryFixture(t, shimDir, "whisper"+ext)
		equal(t, ext, findBinaryInDirs([]string{shimDir}, "windows", "whisper"), "")
		got, err := lookPathOrDirs(shim, nil, "windows")
		if got != "" || err == nil {
			t.Errorf("explicit %s resolved to %q (%v)", ext, got, err)
		}
	}
}

// TestASRWindowsDevicePathPrefix pins Wave-6 W6-4C P3-3: a slash-spelled
// device path such as "//./C:/models/model.onnx" was not recognized as a
// device path, so windows.FullPath canonicalized it to "\\\\.\\C:\\..." and the
// UNC branch rewrote it to "\\?\UNC\.\C:\...". Both separator spellings must be
// recognized before and after expansion; a real UNC share must still look like
// one.
func TestASRWindowsDevicePathPrefix(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{`\\.\C:\models\model.onnx`, true},
		{`\\?\C:\models\model.onnx`, true},
		{`\??\C:\models\model.onnx`, true},
		{`\\?\UNC\server\share\model.onnx`, true},
		{`//./C:/models/model.onnx`, true},
		{`//?/C:/models/model.onnx`, true},
		{`//??/C:/models/model.onnx`, true},
		{`/??/C:/models/model.onnx`, true},
		{`\\server\share\models\model.onnx`, false},
		{`//server/share/models/model.onnx`, false},
		{`C:\models\model.onnx`, false},
		{`C:/models/model.onnx`, false},
		{`models/model.onnx`, false},
		{`\\`, false},
		{`//`, false},
		{`.`, false},
	} {
		if got := asrWindowsPathHasDevicePrefix(tc.path); got != tc.want {
			t.Errorf("asrWindowsPathHasDevicePrefix(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestSherpaTranscribesJSONFromEitherStream(t *testing.T) {
	for _, kind := range []string{asrSherpa, asrSherpaOffline} {
		t.Run(kind, func(t *testing.T) {
			for _, stderr := range []bool{false, true} {
				backend := localASR{kind: kind, bin: sherpaFixture(t, kind, "hello world", stderr)}
				got, err := backend.transcribe(t.Context(), filepath.Join(t.TempDir(), "chunk.wav"))
				if err != nil || got != "hello world" {
					t.Errorf("stderr=%t: transcribe = %q, %v", stderr, got, err)
				}
			}
		})
	}
}

func TestPunctuationDeletionDefersPinnedVersion(t *testing.T) {
	dir := t.TempDir()
	version := punctuationModelDirectory + ".v2"
	installed := modelFixture(t, dir, version, "model.int8.onnx")
	modelPath := canonicalPath(filepath.Join(installed, "model.int8.onnx"))
	pointer := filepath.Join(dir, punctuationModelDirectory+".active")
	if err := os.WriteFile(pointer, []byte(version), 0o600); err != nil {
		t.Fatal(err)
	}
	restorer := NewPunctuationRestorer(dir, "")
	if !restorer.ModelInstalled() {
		t.Fatal("expected the active model to be installed")
	}
	asrDirMu.Lock()
	pinASRPathLocked(modelPath)
	asrDirMu.Unlock()
	t.Cleanup(func() { unpinASRModelDir(modelPath) })

	if err := DeletePunctuationModelIn(dir); err != nil {
		t.Fatal(err)
	}
	if !regularModelFile(modelPath) || !hasDeletePendingMarker(installed) {
		t.Fatal("expected the pinned model and a deletion marker to remain")
	}
	if restorer.ModelInstalled() {
		t.Fatal("a tombstoned punctuation model must be hidden")
	}
	unpinASRModelDir(modelPath)
	if pathExistsLstat(installed) || pathExistsLstat(pointer) {
		t.Fatal("deferred model and its active pointer should be gone")
	}
}

func TestPunctuationDeletionTombstonesLockedModel(t *testing.T) {
	for _, tc := range []struct{ name, modelDir string }{
		{"directory install", punctuationModelDirectory},
		{"flat install", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			root := filepath.Join(dir, tc.modelDir)
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			modelPath := filepath.Join(root, "model.int8.onnx")
			if err := os.WriteFile(modelPath, []byte("model"), 0o600); err != nil {
				t.Fatal(err)
			}
			restorer := NewPunctuationRestorer(dir, "")
			if !restorer.ModelInstalled() {
				t.Fatal("expected the fixture to be installed before deletion")
			}
			oldRename, oldRemove, oldRemoveAll := asrRenameFn, asrRemoveFn, asrRemoveAllFn
			restoreHooks := func() { asrRenameFn, asrRemoveFn, asrRemoveAllFn = oldRename, oldRemove, oldRemoveAll }
			t.Cleanup(restoreHooks)
			locked := errors.New("mock sharing violation")
			asrRenameFn = func(string, string) error { return locked }
			asrRemoveFn = func(string) error { return locked }
			asrRemoveAllFn = func(string) error { return locked }

			if err := DeletePunctuationModelIn(dir); !errors.Is(err, locked) {
				t.Fatalf("deletion error = %v, want sharing violation", err)
			}
			if !hasDeletePendingMarker(modelPath) || restorer.ModelInstalled() {
				t.Fatal("a locked punctuation model must be tombstoned and hidden")
			}
			restoreHooks()
			CleanupStaleASRTempDirs(dir)
			if pathExistsLstat(modelPath) {
				t.Fatal("cleanup should remove the model once it is unlocked")
			}
		})
	}
}

type providerTestTransport func(*http.Request) (*http.Response, error)

func (f providerTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestBuiltinTranslationIgnoresStaleCustomSettings(t *testing.T) {
	originalClient := translationHTTPClient
	t.Cleanup(func() { translationHTTPClient = originalClient })
	config := TranslatorConfig{
		DeepLAuthKey: "configured-deepl-key", DeepLEndpoint: "https://custom.example/deepl",
		MTranServerAPIKey: "configured-mtran-key", MTranServerBaseURL: "https://custom.example/mtran",
		EndpointOverride: "https://override.example", TargetLang: "en",
	}
	for _, tc := range []struct {
		name, endpoint, response string
		request                  func() (string, error)
	}{
		{"DeepL", deeplWebJSONRPCURL, `{"result":{"texts":[{"text":"hello"}]}}`,
			func() (string, error) { return requestDeepL(t.Context(), config, "你好") }},
		{"MTranServer", defaultMTranServerBaseURL + "/translate", `{"result":"hello"}`,
			func() (string, error) { return requestMTranServer(t.Context(), config, "你好") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			translationHTTPClient = &http.Client{Transport: providerTestTransport(func(req *http.Request) (*http.Response, error) {
				equal(t, "endpoint", req.URL.String(), tc.endpoint)
				equal(t, "Authorization", req.Header.Get("Authorization"), "")
				equal(t, "X-API-Key", req.Header.Get("X-API-Key"), "")
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tc.response))}, nil
			})}
			got, err := tc.request()
			if err != nil || got != "hello" {
				t.Errorf("translation = %q, %v", got, err)
			}
		})
	}
}

func TestASRDirectoryCaseSensitivityClassification(t *testing.T) {
	// A completed query with the case-sensitive bit is sensitive; a completed
	// query without it is insensitive; a failed query must be unknown so the
	// identity fallback runs instead of merging case-only spellings.
	cases := []struct {
		name    string
		flags   uint32
		queryOK bool
		want    asrDirCaseSensitivity
	}{
		{"sensitive", asrDirCaseSensitiveFlag, true, asrCaseSensitive},
		{"insensitive", 0, true, asrCaseInsensitive},
		{"other flags do not imply sensitivity", 0xfffffffe, true, asrCaseInsensitive},
		{"failed query is unknown", asrDirCaseSensitiveFlag, false, asrCaseUnknown},
		{"failed query with zero flags is unknown", 0, false, asrCaseUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := asrCaseSensitivityFromDirFlags(tc.flags, tc.queryOK); got != tc.want {
				t.Fatalf("asrCaseSensitivityFromDirFlags(%#x, %v) = %v, want %v", tc.flags, tc.queryOK, got, tc.want)
			}
		})
	}

	// sameASRSlotBase treats unknown conservatively: two missing spellings stay
	// pinned together rather than being declared distinct. (The one-existing /
	// one-missing branch cannot be exercised portably: on a case-insensitive
	// filesystem the "missing" spelling resolves to the same file.)
	dir := t.TempDir()
	unknown := func(string) asrDirCaseSensitivity { return asrCaseUnknown }
	if !sameASRSlotBase(dir, "missing.mp4", "MISSING.mp4", unknown) {
		t.Fatal("unknown case sensitivity must keep two missing spellings pinned")
	}
}
