package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/parser/m3u"
	"binggantv/internal/scan"
	"binggantv/internal/store"
)

func TestWave5LaneCDeletedProxyScrubsSplitRoutes(t *testing.T) {
	const deleted, retained = "deleted", "retained"
	a := &app{userProxies: []model.UserProxy{{ID: deleted}, {ID: retained}}}
	t.Cleanup(func() { splitStates.Delete(a) })
	primary := model.Channel{model.KeyName: "Live", model.KeyURL: "https://example.test/main", model.KeySourceProxyID: deleted}
	alternate := model.Channel{model.KeyURL: "https://example.test/backup", model.KeySourceProxyID: " " + deleted + " "}
	alternate.SetSubChannels([]model.Channel{{model.KeyURL: "https://example.test/backup-2", model.KeySourceProxyID: deleted}})
	primary.SetSubChannels([]model.Channel{alternate, {model.KeyURL: "https://example.test/other", model.KeySourceProxyID: retained}})

	s := a.splitState()
	slot := &s.slots[0]
	a.setSplitSlotChannel(slot, "local", primary, 1)
	a.player.channel = primary
	_ = a.currentPlayerRoutes()
	a.deleteUserProxy(deleted)

	for label, ch := range map[string]model.Channel{
		"slot channel":            *slot.channel,
		"slot primary":            slot.routes[0],
		"slot active alternate":   slot.routeChannel(),
		"slot child alternate":    slot.channel.SubChannels()[0],
		"slot nested alternate":   slot.routeChannel().SubChannels()[0],
		"player cached alternate": a.currentPlayerRoutes()[1],
	} {
		if got := ch[model.KeySourceProxyID]; got != "" {
			t.Errorf("%s kept proxy ID %q", label, got)
		}
	}
	if got := slot.routes[2][model.KeySourceProxyID]; got != retained {
		t.Errorf("unrelated route proxy ID = %q", got)
	}
	if _, err := a.resolveProxyURLForChannel(nil, slot.routeChannel()); err != nil {
		t.Errorf("alternate route cannot resolve proxy after deletion: %v", err)
	}
	if got := primary[model.KeySourceProxyID]; got != deleted {
		t.Errorf("scrubbing mutated the caller's channel: %q", got)
	}
}

func wave5LaneCRefreshApp(t *testing.T, target *model.Config) (*app, <-chan func()) {
	t.Helper()
	st := openMemoryStore(t)
	for _, cfg := range []*model.Config{
		{ID: "first", Title: "First", Type: model.ConfigTypeBlank},
		{ID: "second", Title: "Second", Type: model.ConfigTypeBlank},
		target,
	} {
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
	}
	a := newAppWithStore(st)
	t.Cleanup(func() { pagesExtraByApp.Delete(a) })
	a.settings.showPreview, a.settings.showDelay = false, false
	if err := a.selectConfig("first"); err != nil {
		t.Fatal(err)
	}
	if err := a.ensureConfigChannelsLoadedErr("second"); err != nil {
		t.Fatal(err)
	}
	if a.activeConfigID != "first" || a.channelsLoaded[target.ID] {
		t.Fatal("fixture requires first to be selected and the target to be lazy")
	}
	return a, laneCDispatchQueue(a)
}

func TestWave5LaneCLocalRefreshSurvivesSelectionChange(t *testing.T) {
	target := performanceTestConfig("target", 1)
	target.Type = model.ConfigTypeLocal
	a, jobs := wave5LaneCRefreshApp(t, target)
	listed := a.findConfigByID(target.ID)
	a.refreshLocalConfigAssets(listed)
	if err := a.selectConfig("second"); err != nil {
		t.Fatal(err)
	}
	laneCNextDispatch(t, jobs)()
	if a.activeConfigID != "second" || listed.Selected ||
		!a.channelsLoaded[target.ID] || len(listed.Channels) != 1 {
		t.Fatalf("switching to %q interrupted target hydration: %+v", a.activeConfigID, listed)
	}
	if got := round70LastScopedNotice(a, winScopeMain); got != a.locText("已在设置中关闭预览图") {
		t.Errorf("target refresh completion notice = %q", got)
	}
}

func TestWave5LaneCRemoteRefreshSurvivesSelectionChange(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXTINF:-1,Refreshed\nhttps://example.test/refreshed.m3u8\n")
	}))
	defer server.Close()
	target := performanceTestConfig("target", 1)
	target.Type, target.RemoteURL = model.ConfigTypeRemote, server.URL
	a, jobs := wave5LaneCRefreshApp(t, target)
	a.settings.useSystemHTTPProxy = false
	listed := a.findConfigByID(target.ID)
	a.refreshConfigInScopeAsync(listed, configLoadForTarget)
	if err := a.selectConfig("second"); err != nil {
		t.Fatal(err)
	}
	laneCNextDispatch(t, jobs)()
	if a.busyMessage == "" {
		t.Fatal("remote refresh did not continue after channel hydration")
	}
	laneCNextDispatch(t, jobs)()
	if a.activeConfigID != "second" || listed.Selected || a.busyMessage != "" ||
		len(listed.Channels) != 1 || listed.Channels[0].Name() != "Refreshed" {
		t.Fatalf("remote refresh did not publish for its original target: %+v, busy %q", listed, a.busyMessage)
	}
	persisted, err := a.store.GetConfig(target.ID)
	if err != nil || len(persisted.Channels) != 1 || persisted.Channels[0].Name() != "Refreshed" {
		t.Fatalf("remote refresh did not persist: %+v, %v", persisted, err)
	}
}

func TestWave5LaneCTargetRefreshRejectsStaleHydration(t *testing.T) {
	for _, change := range []string{"deleted", "edited", "backup replaced"} {
		t.Run(change, func(t *testing.T) {
			target := performanceTestConfig("target", 1)
			target.Type = model.ConfigTypeLocal
			a, jobs := wave5LaneCRefreshApp(t, target)
			listed := a.findConfigByID(target.ID)
			a.refreshLocalConfigAssets(listed)
			complete := laneCNextDispatch(t, jobs)
			switch change {
			case "deleted":
				if err := a.deleteConfig(target.ID); err != nil {
					t.Fatal(err)
				}
			case "edited":
				listed.Title = "Edited while loading"
				a.bumpConfigRev(target.ID)
			case "backup replaced":
				backup, err := a.store.ExportBackup()
				if err != nil {
					t.Fatal(err)
				}
				// The replacement is committed before its own UI completion runs.
				if _, err := a.restoreBackup(a.store, backup, store.BackupRestoreReplace); err != nil {
					t.Fatal(err)
				}
			}
			a.previewPaused = true
			complete()
			if a.channelsLoaded[target.ID] || len(listed.Channels) != 0 || !a.previewPaused {
				t.Fatalf("stale hydration published after the config was %s", change)
			}
		})
	}
}

func TestWave5LaneCRemoteFusionURLFeedback(t *testing.T) {
	const (
		video       = "https://example.test/video"
		audio       = "https://example.test/audio"
		invalid     = "请填写有效的视频流地址与音频流地址"
		localDenied = "远程直播源不允许访问本地文件路径"
	)
	for _, tc := range []struct{ name, video, audio, want string }{
		{"blank audio", video, "   ", invalid},
		{"garbled video", "abc", audio, invalid},
		{"unsupported protocol", video, "ftp://example.test/audio", invalid},
		{"absolute path", "/tmp/video.mp4", audio, localDenied},
		{"file URL", video, " FILE:///tmp/audio.aac ", localDenied},
		{"Windows drive path", "C:\\Movies\\video.mp4", audio, localDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := model.Channel{
				model.KeyName: "Fusion", model.KeyURL: video, model.KeyIsFusion: "1",
				model.KeyFusionVideo: video, model.KeyFusionAudio: audio,
			}
			cfg := &model.Config{ID: "remote", Type: model.ConfigTypeRemote, Channels: []model.Channel{ch}}
			a := &app{}
			a.settings.language = "简体中文"
			a.setConfigs([]*model.Config{cfg})
			a.openEditChannelModal(cfg.ID, ch, false)
			t.Cleanup(a.clearEditChannelModalGen)
			a.editChFusionVideo, a.editChFusionAudio = tc.video, tc.audio
			a.saveEditedChannel()
			if a.editChError != tc.want || !a.editChModalOpen {
				t.Fatalf("save feedback = %q, editor open = %v, want %q", a.editChError, a.editChModalOpen, tc.want)
			}
		})
	}
}

func TestWave5LaneCScanFallbackKeepsUserAgentTemplate(t *testing.T) {
	const template = "Scan/RANDOM(16)"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nsegment.ts\n")
	}))
	defer server.Close()
	a := newApp()
	a.settings.useSystemHTTPProxy = false
	a.scanTemplate, a.scanCustomUA = server.URL+"/(1-2)", "  "+template+"  "
	withoutUA := scan.Result{Candidate: scan.Candidate{URL: server.URL, Name: "Found"}}
	if got := a.scanResultChannel(withoutUA)[model.KeyHTTPUserAgent]; got != template {
		t.Errorf("uncaptured fallback = %q, want %q", got, template)
	}
	jobs := laneCDispatchQueue(a)
	a.startScanTool()
	drainDispatchUntil(t, jobs, 5*time.Second, func() bool { return !a.snapshotScanState().running })
	snap := a.snapshotScanState()
	if len(snap.results) != 2 || snap.err != "" {
		t.Fatalf("fixture scan did not find both results: %+v", snap)
	}
	a.scanCustomUA = "Edited-UA"
	if got := a.scanResultChannel(withoutUA)[model.KeyHTTPUserAgent]; got != template {
		t.Errorf("captured fallback = %q, want %q", got, template)
	}
	scanStateMu.Lock()
	for i := range a.scanResults {
		a.scanResults[i].UserAgent = ""
	}
	scanStateMu.Unlock()
	channels := a.scanResultChannels(0)
	if len(channels) != 2 {
		t.Fatalf("scan export returned %d channels", len(channels))
	}
	for _, ch := range channels {
		if got := ch[model.KeyHTTPUserAgent]; got != template {
			t.Errorf("scan export fallback = %q, want %q", got, template)
		}
	}
}

func TestWave5LaneCM3UExportKeepsInheritedUserAgentTemplate(t *testing.T) {
	const template = "Export/RANDOM(16)"
	a := newApp()
	cfg := &model.Config{Type: model.ConfigTypeRemote, Headers: map[string]string{" user-agent ": " " + template + " "}}
	ch := model.Channel{model.KeyName: "Main", model.KeyURL: "https://example.test/main"}
	ch.SetSubChannels([]model.Channel{
		{model.KeyURL: "https://example.test/backup"},
		{model.KeyURL: "https://example.test/other", model.KeyHTTPUserAgent: "Route-UA"},
	})
	content, exported, skipped, err := a.buildExportM3U(context.Background(), cfg, []model.Channel{ch}, nil, nil)
	if err != nil || exported != 3 || skipped != 0 {
		t.Fatalf("exported %d, skipped %d: %v\n%s", exported, skipped, err, content)
	}
	reloaded, err := m3u.ParseString(content)
	if err != nil || len(reloaded.Channels) != 1 {
		t.Fatalf("could not reimport exported playlist: %v\n%s", err, content)
	}
	main := reloaded.Channels[0]
	subs := main.SubChannels()
	if main[model.KeyHTTPUserAgent] != template || len(subs) != 2 ||
		subs[0][model.KeyHTTPUserAgent] != template || subs[1][model.KeyHTTPUserAgent] != "Route-UA" {
		t.Errorf("reimport lost inherited template or route override:\n%s", content)
	}
}

func wave5LaneCMacPackager(t *testing.T, body string) *exec.Cmd {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash and Unix filesystem semantics")
	}
	packager, err := os.ReadFile("scripts/package_macos.sh")
	if err != nil {
		t.Fatal(err)
	}
	functions, ok := strings.CutSuffix(string(packager), "main \"$@\"\n")
	if !ok {
		t.Fatal("could not isolate the macOS packager functions")
	}
	root := t.TempDir()
	scripts := filepath.Join(root, "scripts")
	if err := os.Mkdir(scripts, 0700); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(scripts, "package_macos.sh")
	if err := os.WriteFile(fixture, []byte(functions+body), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", fixture)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	return cmd
}

func TestWave5LaneCMacPackagingSkipsNestedCodeSymlinks(t *testing.T) {
	cmd := wave5LaneCMacPackager(t, `
frameworks="$ROOT/Fixture.app/Contents/Frameworks"
mkdir -p "$frameworks/Real.framework/Versions/A"
touch "$frameworks/Real.framework/Versions/A/libfoo.1.dylib"
ln -s libfoo.1.dylib "$frameworks/Real.framework/Versions/A/libfoo.dylib"
ln -s Real.framework "$frameworks/Alias.framework"
ln -s Missing.framework "$frameworks/Broken.framework"
while IFS= read -r -d '' item; do
	printf '%s\n' "${item#"$frameworks/"}"
done < <(nested_code_paths "$ROOT/Fixture.app")
`)
	output, err := cmd.Output()
	want := []string{"Real.framework/Versions/A/libfoo.1.dylib", "Real.framework"}
	if err != nil || !slices.Equal(strings.Fields(string(output)), want) {
		var stderr []byte
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = ee.Stderr
		}
		t.Fatalf("expected only real nested code, deepest first: %v\nstdout:\n%s\nstderr:\n%s", err, output, stderr)
	}
}

func TestWave5LaneCMacPackagingCleansStaleAndIncompleteArtifacts(t *testing.T) {
	for _, tc := range []struct {
		mode string
		code int
	}{
		{"zip", 0},
		{"build-fails", 37},
		{"notarization-fails", 38},
		{"checksum-fails", 39},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			cmd := wave5LaneCMacPackager(t, `
mode="$1"
OUTPUT_DIR="$ROOT/dist folder"
VERSION=1.2.3
ARCH=arm64
load_manifest() { :; }
resolve_arch() { :; }
resolve_ffmpeg_sources() { :; }
detect_mygo() { :; }
build_app() {
	[[ "$mode" != build-fails ]] || return 37
}
command() {
	if [[ "$*" == '-v hdiutil' ]]; then
		[[ "$mode" == notarization-fails ]]
		return
	fi
	builtin command "$@"
}
notarization_enabled() { [[ "$mode" == notarization-fails ]]; }
staple_app() { touch "$WORK_DIR/$APP_NAME-notarize.zip"; }
create_dmg() {
	mkdir -p "$WORK_DIR/dmg-stage"
	printf partial > "$2"
}
notarize_dmg() { return 38; }
create_zip() { printf fresh > "$2"; }
if [[ "$mode" == checksum-fails ]]; then
	write_checksum() {
		printf partial > "$1.sha256"
		return 39
	}
fi
main
`)
			cmd.Args = append(cmd.Args, tc.mode)
			root := cmd.Dir
			dist := filepath.Join(root, "dist folder")
			if err := os.Mkdir(dist, 0700); err != nil {
				t.Fatal(err)
			}
			stem := filepath.Join(dist, "binggantv-1.2.3-macos-arm64")
			suffixes := []string{".dmg", ".dmg.sha256", ".zip", ".zip.sha256"}
			for _, suffix := range suffixes {
				if err := os.WriteFile(stem+suffix, []byte("stale"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			output, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if tc.code == 0 && err != nil || tc.code != 0 && (!errors.As(err, &exitErr) || exitErr.ExitCode() != tc.code) {
				t.Fatalf("packager exit = %v, want %d\n%s", err, tc.code, output)
			}
			for _, suffix := range suffixes {
				path := stem + suffix
				if tc.code == 0 && strings.HasPrefix(suffix, ".zip") {
					data, err := os.ReadFile(path)
					expected := "fresh"
					if suffix == ".zip.sha256" {
						expected = fmt.Sprintf("%x  %s.zip\n", sha256.Sum256([]byte("fresh")), filepath.Base(stem))
					}
					if err != nil || string(data) != expected {
						t.Errorf("artifact %s = %q, %v", suffix, data, err)
					}
				} else if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Errorf("stale or incomplete artifact %s remains: %v", suffix, err)
				}
			}
			for _, name := range []string{"binggantv-notarize.zip", "dmg-stage"} {
				if _, err := os.Lstat(filepath.Join(root, "build", "package-macos-arm64", name)); !os.IsNotExist(err) {
					t.Errorf("temporary package file %s remains: %v", name, err)
				}
			}
		})
	}
}
