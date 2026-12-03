package main

import (
	"bytes"
	"encoding/xml"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
)

func TestWave6LaneCAppWideProgressSyncsWhenWindowReopens(t *testing.T) {
	oldApplier, oldPlatform := windowProgressApplier, appWideProgressPlatform
	t.Cleanup(func() {
		windowProgressApplier, appWideProgressPlatform = oldApplier, oldPlatform
	})
	appWideProgressPlatform = func() bool { return true }
	type update struct {
		window *mygo.Window
		bar    mygo.ProgressBar
	}
	var updates []update
	windowProgressApplier = func(w *mygo.Window, pb mygo.ProgressBar) {
		updates = append(updates, update{w, pb})
	}
	win, reopened := &mygo.Window{}, &mygo.Window{}
	m := &windowManager{mainWin: win}
	m.setWindowProgress(winScopeScan, 0.75, mygo.ProgressNormal)
	m.mainWin = nil
	m.setWindowProgress(winScopeScan, 0, mygo.ProgressNone)
	if !m.progressPendingSync || !slices.Equal(updates, []update{{win, mygo.ProgressBar{State: mygo.ProgressNormal, Value: 0.75}}}) {
		t.Fatalf("expected a pending clear after the last window closed, updates=%+v", updates)
	}

	m.syncWindowProgressTo(nil)
	if !m.progressPendingSync {
		t.Fatal("an unavailable window consumed the pending progress")
	}
	m.mainWin = reopened
	m.syncWindowProgressTo(reopened)
	m.syncWindowProgressTo(reopened)
	if m.progressPendingSync || len(updates) != 2 || updates[1] != (update{reopened, mygo.ProgressBar{State: mygo.ProgressNone}}) {
		t.Fatalf("reopened window did not clear progress exactly once: %+v", updates)
	}

	m.mainWin = nil
	m.setWindowProgress(winScopeScan, 0.2, mygo.ProgressNormal)
	m.setWindowProgress(winScopeSettings, 0.8, mygo.ProgressPaused)
	m.setWindowProgress(winScopeSettings, 0, mygo.ProgressNone)
	m.mainWin = reopened
	m.syncWindowProgressTo(reopened)
	want := update{reopened, mygo.ProgressBar{State: mygo.ProgressNormal, Value: 0.2}}
	if m.progressPendingSync || len(updates) != 3 || updates[2] != want {
		t.Fatalf("reopened window did not restore the other active task: %+v", updates)
	}
}

func TestWave6LaneCFileDropNormalizesPathsAndLocalizesVideos(t *testing.T) {
	oldVideo, oldPlaylist, oldSubtitle, oldMain := droppedLocalVideoOpener, droppedPlaylistImporter, droppedSubtitleLoader, droppedMainWindowOpener
	t.Cleanup(func() {
		droppedLocalVideoOpener, droppedPlaylistImporter, droppedSubtitleLoader, droppedMainWindowOpener = oldVideo, oldPlaylist, oldSubtitle, oldMain
	})
	dir := t.TempDir()
	directory := filepath.Join(dir, "Movie.mkv")
	subtitleDir := filepath.Join(dir, "Captions.srt")
	aliasDir := filepath.Join(dir, "alias")
	for _, path := range []string{directory, subtitleDir, aliasDir} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	video := filepath.Join(dir, "first.mkv")
	virtual := filepath.Join(dir, "virtual.mp4")
	playlist := filepath.Join(dir, "channels.m3u8")
	subtitle := filepath.Join(dir, "captions.vtt")
	if err := os.WriteFile(video, nil, 0600); err != nil {
		t.Fatal(err)
	}
	alias := func(name string) string {
		sep := string(os.PathSeparator)
		return aliasDir + sep + ".." + sep + name
	}
	event := &mygo.FileDropEvent{Paths: []string{
		directory + string(os.PathSeparator), directory, subtitleDir,
		video, alias("first.mkv"), playlist, alias("channels.m3u8"),
		virtual, subtitle, alias("captions.vtt"),
	}}

	for _, tc := range []struct {
		name, lang, group string
		drop              func(*windowManager, *mygo.FileDropEvent)
		importPlaylist    bool
		loadSubtitle      bool
	}{
		{"main", "en", "Local Videos", func(m *windowManager, e *mygo.FileDropEvent) { m.handleMainWindowFileDrop(e, 1) }, true, false},
		{"player", "ja", "ローカル動画", (*windowManager).handlePlayerWindowFileDrop, true, true},
		{"quick play", "de", "Lokale Videos", (*windowManager).handleQuickPlayWindowFileDrop, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			a.settings.language = tc.lang
			m := &windowManager{app: a}
			var videos []model.Channel
			var imports, subtitles []string
			droppedLocalVideoOpener = func(a *app, channel model.Channel, channels []model.Channel, idx int) {
				if videos != nil || idx != 0 || channel.URL() != filePathToURL(video) {
					t.Errorf("playback started with index %d, channel %v", idx, channel)
				}
				videos = channels
				a.player.channel = channel
				a.player.loadReqID++
			}
			droppedPlaylistImporter = func(_ *app, path string, _ uint64) { imports = append(imports, path) }
			droppedSubtitleLoader = func(_ *app, path string, _ uint64) { subtitles = append(subtitles, path) }
			droppedMainWindowOpener = func(*windowManager) {}

			tc.drop(m, event)
			var urls []string
			for _, ch := range videos {
				urls = append(urls, ch.URL())
				if group := ch[model.KeyGroupTitle]; group != tc.group {
					t.Errorf("video group = %q, want %q", group, tc.group)
				}
			}
			if want := []string{filePathToURL(video), filePathToURL(virtual)}; !slices.Equal(urls, want) {
				t.Errorf("video URLs = %v, want %v", urls, want)
			}
			var wantImports, wantSubtitles []string
			if tc.importPlaylist {
				wantImports = []string{playlist}
			}
			if tc.loadSubtitle {
				wantSubtitles = []string{subtitle}
			}
			if !slices.Equal(imports, wantImports) || !slices.Equal(subtitles, wantSubtitles) {
				t.Errorf("playlist imports = %v, want %v; subtitle loads = %v, want %v", imports, wantImports, subtitles, wantSubtitles)
			}
		})
	}
}

func TestWave6LaneCQuickPlayNetworkFieldsFitNarrowWindow(t *testing.T) {
	const width = 480
	a := newApp()
	a.settings.language = "ja"
	a.quickPlayUA = strings.Repeat("Mozilla/5.0 ", 36)
	a.quickPlayReferer = "https://example.test/" + strings.Repeat("long-path/", 40)
	a.quickPlayHTTPProxy = strings.Repeat("proxy-host.", 36) + "test:8080"
	a.quickPlaySOCKS5Proxy = strings.Repeat("socks-host.", 36) + "test:1080"
	for _, tc := range []struct {
		name      string
		textScale float32
		zoom      float32
		minWidth  float32
	}{
		{"standard", 1, 1, 100},
		{"large text", 3, 3, 24},
	} {
		t.Run(tc.name, func(t *testing.T) {
			view := ui.NewTesterWith(a.localizedWindowView(a.quickPlayWindowView), width, 2100, ui.TesterOptions{
				Preferences: ui.Preferences{TextScale: tc.textScale},
			})
			view.SetZoom(tc.zoom)
			for _, pair := range [][2]struct{ label, value string }{
				{{"User-Agent", a.quickPlayUA}, {"Referer", a.quickPlayReferer}},
				{{"HTTP プロキシ", a.quickPlayHTTPProxy}, {"SOCKS5 プロキシ", a.quickPlaySOCKS5Proxy}},
			} {
				var bounds [2]ui.Rect
				for i, input := range pair {
					field, ok := view.AccessByRole(ui.RoleTextField, input.label)
					if !ok || field.Value != input.value || field.Offscreen {
						t.Fatalf("missing input %q with its full value", input.label)
					}
					bounds[i] = field.Bounds
					label, ok := view.Find(input.label)
					if !ok || label.X < 0 || label.W <= 0 || label.X+label.W > width {
						t.Errorf("label %q falls outside the window: %+v", input.label, label)
					}
				}
				left, right := bounds[0], bounds[1]
				if left.X < 0 || left.W < tc.minWidth || right.W < tc.minWidth || right.X+right.W > width ||
					left.X+left.W >= right.X || left.W-right.W > 1 || right.W-left.W > 1 {
					t.Errorf("%s and %s are not fully visible in equal columns: %+v", pair[0].label, pair[1].label, bounds)
				}
			}
		})
	}
}

func wave6LaneCLinuxPackager(t *testing.T, dir, commands string, args ...string) ([]byte, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	raw, err := os.ReadFile("scripts/package_linux.sh")
	if err != nil {
		t.Fatal(err)
	}
	body, ok := strings.CutSuffix(string(raw), "main \"$@\"\n")
	if !ok {
		t.Fatal("could not isolate the Linux packager functions")
	}
	path := filepath.Join(dir, "package.sh")
	if err := os.WriteFile(path, []byte(body+"\n"+commands+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return exec.Command("bash", append([]string{path, dir}, args...)...).CombinedOutput()
}

func TestWave6LaneCLinuxDebianMetadata(t *testing.T) {
	for _, tc := range []struct{ version, debVersion string }{
		{"0.1.2", "0.1.2"},
		{"0.1.2-rc1", "0.1.2-rc1"},
		{"0.1.2_rc1", "0.1.2-rc1"},
		{"nightly_2026", "0+nightly-2026"},
		{"0.1.2_", "0.1.2-0"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			dir := t.TempDir()
			output, err := wave6LaneCLinuxPackager(t, dir, `
ROOT="$1"
WORK_DIR="$1/work"
DIST_DIR="$1/dist"
APP_DISPLAY_NAME="Manifest TV & player"
VERSION="$2"
ARCH=amd64
mkdir -p "$WORK_DIR" "$DIST_DIR"
touch "$WORK_DIR/binggantv"
dpkg-deb() {
    local stage="${@: -2:1}" out="${@: -1}"
    cp "$stage/DEBIAN/control" "$out"
    cp "$stage/usr/share/applications/binggantv.desktop" "$DIST_DIR/desktop"
}
create_deb
`, tc.version)
			if err != nil {
				t.Fatalf("generate Debian package metadata: %v\n%s", err, output)
			}
			path := filepath.Join(dir, "dist", "binggantv-"+tc.version+"-linux-amd64.deb")
			control, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(control), "\nVersion: "+tc.debVersion+"\n") {
				t.Errorf("control Version should be %q: %v\n%s", tc.debVersion, err, control)
			}
			desktop, err := os.ReadFile(filepath.Join(dir, "dist", "desktop"))
			if err != nil || !strings.Contains(string(desktop), "\nName=Manifest TV & player\n") {
				t.Errorf("desktop entry should use APP_DISPLAY_NAME: %v\n%s", err, desktop)
			}
		})
	}
}

func TestWave6LaneCLinuxFailedBuildRemovesStaleArtifacts(t *testing.T) {
	for _, failingStage := range []string{"binary", "tar", "deb"} {
		t.Run(failingStage, func(t *testing.T) {
			dir := t.TempDir()
			output, err := wave6LaneCLinuxPackager(t, dir, `
ROOT="$1"
OUTPUT_DIR="$1/dist"
VERSION=0.1.2
APP_DISPLAY_NAME="Fixture"
ARCH=amd64
failure="$2"
load_manifest() { :; }
resolve_ffmpeg_sources() { :; }
resolve_libmpv_source() { :; }
build_binary() { [[ "$failure" != binary ]] && touch "$1"; }
stage_appdir() { :; }
check_bundle_closure() { :; }
command() {
    if [[ "$*" == '-v appimagetool' ]]; then return 1; fi
    builtin command "$@"
}
tar() {
    [[ "$failure" != tar ]] && touch "$4"
}
dpkg-deb() { return 1; }
mkdir -p "$OUTPUT_DIR"
stem="$OUTPUT_DIR/binggantv-$VERSION-linux-$ARCH"
for suffix in .tar.gz .tar.gz.sha256 .deb .deb.sha256; do
    printf 'stale\n' > "$stem$suffix"
done
main
`, failingStage)
			if err == nil {
				t.Fatalf("packaging succeeded despite the %s failure:\n%s", failingStage, output)
			}
			for _, suffix := range []string{".tar.gz", ".tar.gz.sha256", ".deb", ".deb.sha256"} {
				if failingStage == "deb" && suffix == ".tar.gz" {
					continue
				}
				path := filepath.Join(dir, "dist", "binggantv-0.1.2-linux-amd64"+suffix)
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("failed build left %s: %v\n%s", suffix, err, output)
				}
			}
		})
	}
}

func TestWave6LaneCLinuxPortableInstallRefreshesDesktopCaches(t *testing.T) {
	dir := t.TempDir()
	output, err := wave6LaneCLinuxPackager(t, dir, `
APP_DISPLAY_NAME="Portable Fixture"
write_desktop_file "$1/binggantv.desktop"
write_install_script "$1/install.sh"
touch "$1/binggantv" "$1/binggantv.png"
`)
	if err != nil {
		t.Fatalf("generate portable installer: %v\n%s", err, output)
	}
	tools := filepath.Join(dir, "tools")
	if err := os.Mkdir(tools, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []struct{ name, directory, installedFile string }{
		{"update-desktop-database", "share/applications", "binggantv.desktop"},
		{"gtk-update-icon-cache", "share/icons/hicolor", "256x256/apps/binggantv.png"},
	} {
		stub := "#!/bin/sh\nlast=''\nfor arg do last=\"$arg\"; done\n" +
			"test \"$last\" = \"$PREFIX/" + tool.directory + "\" || exit 1\n" +
			"test -f \"$last/" + tool.installedFile + "\" || exit 1\n" +
			"printf '%s\\n' " + tool.name + " >> \"$REFRESH_LOG\"\n" +
			"echo refresh-noise; echo refresh-noise >&2; exit 1\n"
		if err := os.WriteFile(filepath.Join(tools, tool.name), []byte(stub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	logPath := filepath.Join(dir, "refresh.log")
	cmd := exec.Command("sh", filepath.Join(dir, "install.sh"))
	cmd.Env = append(os.Environ(), "PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"),
		"PREFIX="+filepath.Join(dir, "prefix with spaces"), "REFRESH_LOG="+logPath)
	if output, err := cmd.CombinedOutput(); err != nil || bytes.Contains(output, []byte("refresh-noise")) {
		t.Fatalf("cache refresh should be silent and nonfatal: %v\n%s", err, output)
	}
	log, err := os.ReadFile(logPath)
	if err != nil || string(log) != "update-desktop-database\ngtk-update-icon-cache\n" {
		t.Fatalf("cache refresh after installation: %v\n%s", err, log)
	}
}

func TestWave6LaneCReleaseRequiresVersionTagWithVPrefix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	content, err := os.ReadFile(".github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	_, step, ok := strings.Cut(string(content), "- name: Validate release tag\n")
	if !ok {
		t.Fatal("release tag validation step is missing")
	}
	_, script, ok := strings.Cut(step, "        run: |\n")
	if !ok {
		t.Fatal("release tag validation shell is missing")
	}
	script, _, _ = strings.Cut(script, "\n\n  test:")
	script = strings.TrimPrefix(strings.ReplaceAll(script, "\n          ", "\n"), "          ")
	const sha = "0123456789abcdef0123456789abcdef01234567"
	script = `
git() {
    case "$1" in
        rev-parse) printf '%s\n' "` + sha + `" ;;
        -c) ;;
        *) command git "$@" ;;
    esac
}
` + script
	dir := t.TempDir()
	const version = "1.2.3-rc1"
	for _, tc := range []struct {
		name, manifestVersion, input string
		pass                         bool
	}{
		{"default", version, "", true},
		{"prefixed", version, "v" + version, true},
		{"bare", version, version, false},
		{"wrong version", version, "v1.2.3", false},
		{"invalid ref", "1..2", "v1..2", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, "mygo.json"), []byte(`{"version":"`+tc.manifestVersion+`"}`), 0600); err != nil {
				t.Fatal(err)
			}
			outputFile := filepath.Join(t.TempDir(), "output")
			cmd := exec.Command("bash", "-eo", "pipefail", "-c", script)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "INPUT_TAG="+tc.input, "REF_TYPE=branch", "EVENT_NAME=workflow_dispatch", "GITHUB_OUTPUT="+outputFile)
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.pass {
				t.Fatalf("release validation success = %v, want %v\n%s", err == nil, tc.pass, out)
			}
			if tc.pass {
				written, err := os.ReadFile(outputFile)
				if err != nil || string(written) != "tag=v"+version+"\nsha="+sha+"\n" {
					t.Fatalf("unexpected GitHub outputs: %v\n%s", err, written)
				}
			} else if !bytes.Contains(out, []byte("Invalid release tag")) {
				t.Fatalf("tag rejected for an unexpected reason: %s", out)
			}
		})
	}
}

func TestWave6LaneCWindowsWiXManifestMetadata(t *testing.T) {
	raw, err := os.ReadFile("scripts/package_windows.ps1")
	if err != nil {
		t.Fatal(err)
	}
	bom := []byte{0xef, 0xbb, 0xbf}
	if !bytes.HasPrefix(raw, bom) {
		t.Fatal("Windows PowerShell 5.1 requires a UTF-8 BOM")
	}
	source := string(raw[len(bom):])
	_, metadata, ok := strings.Cut(source, "# --- Manifest ")
	if !ok {
		t.Fatal("missing Windows script manifest block")
	}
	metadata = metadata[strings.IndexByte(metadata, '\n')+1:]
	metadata, _, ok = strings.Cut(metadata, "# The build tags mirror")
	if !ok {
		t.Fatal("missing Windows script build flags block")
	}
	_, wix, ok := strings.Cut(source, "# --- WiX manifest ")
	if !ok {
		t.Fatal("missing WiX generator")
	}
	wix = wix[strings.IndexByte(wix, '\n')+1:]
	wix, _, ok = strings.Cut(wix, "# --- MSI ")
	if !ok {
		t.Fatal("missing MSI section")
	}
	if strings.Contains(wix, "饼干TV") || strings.Contains(wix, `Key="Software\Classes\aptv"`) ||
		strings.Contains(wix, `Key="Software\Classes\kankan"`) || !strings.Contains(metadata, "$manifest.urlSchemes") ||
		!strings.Contains(wix, "Escape($DisplayName)") {
		t.Fatal("WiX display name and protocol keys must come from the manifest")
	}

	shell := "pwsh"
	if runtime.GOOS == "windows" {
		shell = "powershell.exe"
	}
	if _, err := exec.LookPath(shell); err != nil {
		t.Log("PowerShell unavailable; verified BOM and manifest source")
		return
	}
	const name = `本地 TV & "Cinema"`
	const fixture = `{"name":"本地 TV & \"Cinema\"","version":"1.2.3","identifier":"example.test","urlSchemes":["custom+tv","local.player"],"fileAssociations":[]}`
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "mygo.json"), []byte(fixture), 0600); err != nil {
		t.Fatal(err)
	}
	prelude := `
Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$Root = $PSScriptRoot
$WixDir = Join-Path $Root 'wix'
$WxsPath = Join-Path $WixDir 'fixture.wxs'
$Version = ''
$MsiVersion = '1.2.3'
$UrlHandlerExe = 'fixture-handler.exe'
$hasFFmpeg = $hasFFprobe = $hasLibmpv = $false
function Write-Step([string]$Message) {}
`
	script := filepath.Join(dir, "render.ps1")
	if err := os.WriteFile(script, append(bom, []byte(prelude+metadata+wix)...), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(shell, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "RemoteSigned", "-File", script).CombinedOutput(); err != nil {
		t.Fatalf("render WiX: %v\n%s", err, out)
	}
	rendered, err := os.ReadFile(filepath.Join(dir, "wix", "fixture.wxs"))
	if err != nil {
		t.Fatal(err)
	}
	type registryValue struct {
		Name    string `xml:"Name,attr"`
		Value   string `xml:"Value,attr"`
		KeyPath string `xml:"KeyPath,attr"`
	}
	var doc struct {
		Package struct {
			Name string `xml:"Name,attr"`
		} `xml:"Package"`
		Groups []struct {
			Components []struct {
				ID       string `xml:"Id,attr"`
				GUID     string `xml:"Guid,attr"`
				Shortcut struct {
					Name string `xml:"Name,attr"`
				} `xml:"Shortcut"`
				Keys []struct {
					Key    string          `xml:"Key,attr"`
					Values []registryValue `xml:"RegistryValue"`
				} `xml:"RegistryKey"`
			} `xml:"Component"`
		} `xml:"Fragment>ComponentGroup"`
	}
	if err := xml.Unmarshal(rendered, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Package.Name != name {
		t.Errorf("package name = %q, want %q", doc.Package.Name, name)
	}
	values := make(map[string][]registryValue)
	var shortcut string
	for _, group := range doc.Groups {
		for _, component := range group.Components {
			if component.ID == "StartMenuShortcut" {
				shortcut = component.Shortcut.Name
			}
			if strings.HasPrefix(component.ID, "UrlProtocol_") {
				if component.GUID != "*" || len(component.Keys) != 3 {
					t.Errorf("unexpected protocol component: %+v", component)
				}
				for _, key := range component.Keys {
					values[key.Key] = key.Values
				}
			}
		}
	}
	if shortcut != name || len(values) != 6 {
		t.Fatalf("shortcut = %q, protocol keys = %v", shortcut, values)
	}
	for _, scheme := range []string{"custom+tv", "local.player"} {
		key := `Software\Classes\` + scheme
		want := []registryValue{{Value: "URL:" + scheme + " Protocol", KeyPath: "yes"}, {Name: "URL Protocol"}}
		if !slices.Equal(values[key], want) ||
			!slices.Equal(values[key+`\DefaultIcon`], []registryValue{{Value: `"[#BingganTVExe]",0`}}) ||
			!slices.Equal(values[key+`\shell\open\command`], []registryValue{{Value: `"[INSTALLFOLDER]binggantv.exe" "%1"`}}) {
			t.Errorf("unexpected protocol registration for %s: %v", scheme, values)
		}
	}
}
