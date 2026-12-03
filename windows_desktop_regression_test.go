package main

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
)

func TestWindowsEmbeddedTZDataAvailable(t *testing.T) {
	for _, zone := range []string{"Asia/Shanghai", "America/New_York", "Pacific/Apia", "UTC"} {
		loc, err := time.LoadLocation(zone)
		if err != nil || loc == nil {
			t.Fatalf("time.LoadLocation(%q) failed: %v", zone, err)
		}
	}
}

func TestWindowsLaunchEchoPathNormalization(t *testing.T) {
	a := launchEchoFileTargetForOS(`C:\Users\Test\Playlist.M3U`, "windows")
	b := launchEchoFileTargetForOS(`c:\users\test\playlist.m3u`, "windows")
	if a != b {
		t.Fatalf("windows launch echo should be case-insensitive: %q vs %q", a, b)
	}
	p1 := launchEchoFileTargetForOS("/tmp/List.m3u", "linux")
	p2 := launchEchoFileTargetForOS("/tmp/list.m3u", "linux")
	if p1 == p2 {
		t.Fatalf("posix launch echo should stay case-sensitive: %q vs %q", p1, p2)
	}
}

func TestDesktopLaunchArgsDecodesFileURL(t *testing.T) {
	a := newTestAppWithStore(t)
	dir := t.TempDir()
	playlistPath := filepath.Join(dir, "list #1.m3u")
	if err := os.WriteFile(playlistPath, []byte("#EXTM3U\n#EXTINF:-1,CCTV1\nhttp://example.test/1.m3u8\n"), 0o600); err != nil {
		t.Fatalf("write playlist: %v", err)
	}

	prevImport := droppedPlaylistImporter
	prevRecent := nativeAddRecentDocument
	t.Cleanup(func() {
		droppedPlaylistImporter = prevImport
		nativeAddRecentDocument = prevRecent
	})
	nativeAddRecentDocument = func(string) {}
	var imported string
	droppedPlaylistImporter = func(_ *app, path string, _ uint64) {
		imported = path
	}

	fileURL := filePathToURL(playlistPath)
	inputs := []string{fileURL}
	if strings.HasPrefix(fileURL, "file:///") {
		inputs = append(inputs, "file://localhost"+strings.TrimPrefix(fileURL, "file://"))
	}
	if runtime.GOOS == "windows" {
		inputs = append(inputs, strings.TrimPrefix(playlistPath, filepath.VolumeName(playlistPath)))
	}
	for _, input := range inputs {
		imported = ""
		opened := a.handleDesktopLaunchArgs([]string{input}, filepath.Join(dir, "sender"), func() *mygo.Window { return nil })
		if len(opened) != 1 || opened[0] != playlistPath || imported != playlistPath {
			t.Errorf("launch %q: opened %q, imported %q, want %q", input, opened, imported, playlistPath)
		}
	}
}

func TestWebView2LoadErrorNilAndProxyAuthHandling(t *testing.T) {
	if isWebView2LoadError(nil) {
		t.Fatal("isWebView2LoadError(nil) = true, want false")
	}
	if got := browserLoadErrorDescription("English", nil); got != "" {
		t.Fatalf("browserLoadErrorDescription(nil) = %q, want empty", got)
	}
	proxyErr := &mygo.LoadError{
		Code:        18,
		Description: "COREWEBVIEW2_WEB_ERROR_STATUS_VALID_PROXY_AUTHENTICATION_REQUIRED",
	}
	if got := browserLoadErrorDescription("English", proxyErr); got != "The proxy server requires authentication" {
		t.Fatalf("WebView2 code 18 description = %q", got)
	}
	for code, benign := range map[int]bool{9: false, 13: false, 14: true} {
		e := &mygo.LoadError{Code: code, Description: "COREWEBVIEW2_WEB_ERROR_STATUS"}
		if isBenignBrowserLoadError(e) != benign {
			t.Errorf("WebView2 code %d: expected benign=%t", code, benign)
		}
	}
}

func TestImportSidecarSubtitlePassesPlayerWindowParent(t *testing.T) {
	a := newTestAppWithStore(t)
	fakeWin := &mygo.Window{}
	a.setWindowHooks(windowHooks{
		dispatch:  func(fn func()) { fn() },
		playerWin: func() *mygo.Window { return fakeWin },
	})

	prevDialog := playerSubtitleOpenDialog
	t.Cleanup(func() { playerSubtitleOpenDialog = prevDialog })
	gotOpts := make(chan mygo.OpenDialogOptions, 1)
	playerSubtitleOpenDialog = func(opts mygo.OpenDialogOptions) ([]string, error) {
		gotOpts <- opts
		return nil, nil
	}

	a.importSidecarSubtitleAsync()
	select {
	case opts := <-gotOpts:
		if opts.Parent != fakeWin {
			t.Fatalf("subtitle open dialog Parent = %p, want player window %p", opts.Parent, fakeWin)
		}
		if opts.Title == "" || len(opts.Filters) == 0 {
			t.Fatalf("subtitle open dialog missing title/filters: %+v", opts)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for subtitle open dialog call")
	}
}

func TestPlayerF11ShortcutTogglesFullscreen(t *testing.T) {
	a := newTestAppWithStore(t)
	a.player.sessionActive = true
	a.player.channel = model.Channel{
		model.KeyName: "CCTV-1",
		model.KeyURL:  "https://example.test/live.m3u8",
	}
	toggled := 0
	a.togglePlayerFullScreenFn = func() { toggled++ }

	view := ui.NewTester(func(c *ui.Context) {
		a.playerView(c, nil)
	}, 960, 540)
	view.Frame()
	view.Key(0, ui.KeyF11)
	if toggled != 1 {
		t.Fatalf("F11 fullscreen toggle count = %d, want 1", toggled)
	}
}

func TestWindowsPackagerBOMAndWiXManifestValid(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("scripts", "package_windows.ps1"))
	if err != nil {
		t.Fatalf("read scripts/package_windows.ps1: %v", err)
	}
	if !bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		t.Fatalf("scripts/package_windows.ps1 must begin with UTF-8 BOM (EF BB BF) for Windows PowerShell 5.1")
	}

	// Build a small Go executable in an isolated checkout, including optional
	// payloads. Inspect what PowerShell actually writes into the ZIP and WiX.
	shell := "pwsh"
	if runtime.GOOS == "windows" {
		shell = "powershell.exe" // Validate the 5.1 shell shipped with Windows.
	}
	if _, err := exec.LookPath(shell); err != nil {
		if runtime.GOOS == "windows" {
			t.Fatal(err)
		}
		t.Skip("PowerShell is unavailable")
	}
	dir := filepath.Join(t.TempDir(), "package [test] & TV")
	scripts := filepath.Join(dir, "scripts")
	if err := os.MkdirAll(scripts, 0700); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile("mygo.json")
	if err != nil {
		t.Fatal(err)
	}
	var appManifest struct {
		URLSchemes       []string
		FileAssociations []struct{ Ext []string }
	}
	if err := json.Unmarshal(manifest, &appManifest); err != nil {
		t.Fatal(err)
	}
	dll := make([]byte, 80)
	copy(dll, "MZ")
	binary.LittleEndian.PutUint32(dll[0x3c:], 64)
	copy(dll[64:], "PE\x00\x00")
	binary.LittleEndian.PutUint16(dll[68:], 0x8664)
	script := filepath.Join(scripts, "package_windows.ps1")
	// Capture the generated manifest before the packager removes its private work directory.
	raw = bytes.Replace(raw, []byte(`Write-Step "Wrote WiX manifest: $WxsPath"`),
		[]byte(`Copy-Item -LiteralPath $WxsPath -Destination (Join-Path $Root 'fixture.wxs')`), 1)
	for name, data := range map[string][]byte{
		script:                             raw,
		filepath.Join(dir, "mygo.json"):    manifest,
		filepath.Join(dir, "go.mod"):       []byte("module example.org/fixture\n\ngo 1.23\n"),
		filepath.Join(dir, "main.go"):      []byte("package main\nfunc main() {}\n"),
		filepath.Join(dir, "libmpv-2.dll"): dll,
		filepath.Join(dir, "ffmpeg.exe"):   dll,
		filepath.Join(dir, "ffprobe.exe"):  dll,
	} {
		if err := os.WriteFile(name, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{filepath.Join("scripts", "gen_winres_syso.go"), filepath.Join("resources", "icon.png")} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(shell, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "RemoteSigned", "-File", script,
		"-OutputDir", "dist [portable]", "-Version", "1.2.3-rc.1", "-FFmpegBin", "ffmpeg.exe", "-LibmpvDll", "libmpv-2.dll")
	cmd.Dir = filepath.Dir(dir) // .NET and PowerShell have different current-directory rules.
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "MYGO_LDFLAGS=", "BUNDLE_FFMPEG=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("package fixture: %v\n%s", err, output)
	}
	dist := filepath.Join(dir, "dist [portable]")
	archive, err := zip.OpenReader(filepath.Join(dist, "binggantv-1.2.3-rc.1-windows-amd64.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	for _, file := range archive.File {
		if strings.Contains(file.Name, `\`) {
			t.Errorf("ZIP entry uses a Windows path separator: %q", file.Name)
		}
	}
	for _, name := range []string{"binggantv.exe", "libmpv-2.dll", "bin/ffmpeg.exe", "bin/ffprobe.exe"} {
		if _, err := fs.Stat(archive, name); err != nil {
			t.Errorf("ZIP payload %s: %v", name, err)
		}
	}
	wxs, err := os.ReadFile(filepath.Join(dir, "fixture.wxs"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		XMLName xml.Name `xml:"http://wixtoolset.org/schemas/v4/wxs Wix"`
		Package struct {
			Version     string `xml:"Version,attr"`
			UpgradeCode string `xml:"UpgradeCode,attr"`
		}
	}
	if err := xml.Unmarshal(wxs, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Package.Version != "1.2.3" || doc.Package.UpgradeCode != "{7F1D3C2A-9B44-4E6B-8C1D-5A2F0E9D7B31}" {
		t.Fatalf("unexpected MSI upgrade identity: %+v", doc.Package)
	}
	rendered := string(wxs)
	for _, group := range appManifest.FileAssociations {
		for _, ext := range group.Ext {
			key := `Key="Software\Classes\.` + ext
			if !strings.Contains(rendered, key+`\OpenWithProgids"`) || strings.Contains(rendered, key+`"`) ||
				!strings.Contains(rendered, `Key="Software\Classes\binggantv.`+ext+`\shell\open\command"`) {
				t.Errorf("missing Open With registration or default overwritten for .%s", ext)
			}
		}
	}
	for _, scheme := range appManifest.URLSchemes {
		if !strings.Contains(rendered, `Key="Software\Classes\`+scheme+`\shell\open\command"`) {
			t.Errorf("missing protocol registration for %s", scheme)
		}
	}
	for _, want := range []string{`AllowSameVersionUpgrades="yes"`, `File Id="LibmpvDll"`, `File Id="FFmpegExe"`, `File Id="FFprobeExe"`, `Shortcut Id="StartMenuShortcutEntry"`} {
		if !strings.Contains(rendered, want) {
			t.Errorf("WiX manifest missing %s", want)
		}
	}
}

func TestWriteFileAtomicOverwritesExistingFile(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "export.m3u")
	if err := writeFileAtomic(dst, []byte("#EXTM3U\nfirst\n"), 0o644); err != nil {
		t.Fatalf("first writeFileAtomic: %v", err)
	}
	if err := writeFileAtomic(dst, []byte("#EXTM3U\nsecond\n"), 0o600); err != nil {
		t.Fatalf("overwrite writeFileAtomic: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read overwritten file: %v", err)
	}
	if string(got) != "#EXTM3U\nsecond\n" {
		t.Fatalf("overwritten content = %q, want %q", string(got), "#EXTM3U\nsecond\n")
	}
}
