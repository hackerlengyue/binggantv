package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/scan"
	"binggantv/internal/source"
	"github.com/egoist/mygo"
)

func TestWave34LaneAPrivateM3U(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix file permissions")
	}
	const stream = "https://station.test/play?token=private"
	for _, kind := range []string{"playlist", "scan"} {
		for _, overwrite := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/overwrite=%t", kind, overwrite), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "stations.m3u")
				if overwrite {
					if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				a := newApp()
				jobs := make(chan func(), 4)
				a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
				if kind == "scan" {
					a.scanResults = []scan.Result{{Reachable: true, Candidate: scan.Candidate{Name: "Station", URL: stream}}}
					a.testSaveM3UDialog = func(mygo.SaveDialogOptions) (string, error) { return path, nil }
					a.exportScanResultsM3UAsync()
				} else {
					a.writeM3UExport(path, "#EXTM3U\n"+stream+"\n", 1, 0, nil)
				}
				select {
				case fn := <-jobs:
					fn()
				case <-time.After(3 * time.Second):
					t.Fatal("export timed out")
				}
				data, err := os.ReadFile(path)
				if err != nil || !bytes.Contains(data, []byte(stream)) {
					t.Fatalf("export contents %q, err %v", data, err)
				}
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if got := info.Mode().Perm(); got != 0600 {
					t.Fatalf("export permissions %o, want 600", got)
				}
			})
		}
	}
}

func TestWave34LaneAQuickPlayProxyImport(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "stream.example" {
			t.Errorf("request did not reach explicit proxy for stream.example: %v", r.URL)
		}
		w.Header().Set("Content-Type", "audio/x-mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXTINF:-1,Station\nhttps://station.example/live.m3u8\n")
	}))
	defer proxy.Close()
	u, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	a := newApp()
	a.quickPlayURL = "http://stream.example/list"
	a.quickPlayHTTPProxy = u.Host
	a.settings.useSystemHTTPProxy = false
	jobs := make(chan func(), 4)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	a.submitQuickPlayNetwork()
	drainDispatchUntil(t, jobs, 3*time.Second, func() bool { return !a.quickLinkProbeSnapshot().checking })
	if a.quickLinkProbeSnapshot().kind != source.SniffOutcomePlaylist {
		t.Fatalf("probe error %q", a.quickPlayError)
	}
	a.importQuickPlayPlaylist(a.quickPlayURL)
	if a.addModalOpen || a.quickPlayError == "" {
		t.Fatal("unmatched explicit proxy allowed import or failed to explain how to proceed")
	}
	a.userProxies = []model.UserProxy{{ID: "http", Type: "HTTP", Host: u.Hostname(), Port: u.Port()}}
	a.importQuickPlayPlaylist(a.quickPlayURL)
	if !a.addModalOpen || !a.formAdvancedOpen || a.formProxyChoice != "http" || a.quickPlayError != "" {
		t.Fatal("import failed to bind matching HTTP proxy")
	}
	a.closeAddConfigModal()
	a.setQuickLinkProbe(modalLinkProbe{})
	a.quickPlaySOCKS5Proxy = "socks5://user:secret@PROXY.test:1080"
	a.userProxies = append(a.userProxies, model.UserProxy{ID: "socks", Type: "SOCKS5", Host: "proxy.test", Port: "1080", Username: "user", Password: "different"})
	a.importQuickPlayPlaylist(a.quickPlayURL)
	if a.addModalOpen || a.quickPlayError == "" || strings.Contains(a.quickPlayError, "secret") {
		t.Fatal("SOCKS credentials mismatch allowed import or exposed credentials")
	}
	a.userProxies[1].Password = "secret"
	a.importQuickPlayPlaylist(a.quickPlayURL)
	if !a.addModalOpen || a.formProxyChoice != "socks" {
		t.Fatal("SOCKS5 route did not take precedence")
	}
}

func TestWave34LaneAQuickPlayAfterExternalHandoff(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nsegment.ts\n")
	}))
	defer server.Close()
	a := newTestAppWithStore(t)
	jobs := make(chan func(), 8)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	a.quickPlayURL = server.URL + "/stream"
	a.submitQuickPlayNetwork()
	if !a.quickLinkProbeSnapshot().checking {
		t.Fatal("probe did not start")
	}
	a.playerExtra().externalHandoffSeq++
	drainDispatchUntil(t, jobs, 3*time.Second, func() bool { return !a.quickLinkProbeSnapshot().checking })
	if len(a.quickPlayHistory) != 0 || a.player.channel != nil || a.quickPlayError != "" {
		t.Fatal("stale probe played or failed instead of yielding to external handoff")
	}
}

func TestWave34LaneALinuxFailedRebuild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	raw, err := os.ReadFile("scripts/package_linux.sh")
	if err != nil {
		t.Fatal(err)
	}
	script, ok := strings.CutSuffix(string(raw), "main \"$@\"\n")
	if !ok {
		t.Fatal("missing packager entry point")
	}
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "binggantv-1.2.3-linux-amd64.AppImage"), filepath.Join(dir, "binggantv-1.2.3-linux-amd64.AppImage.sha256")}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte("stale"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	script += `
ROOT="$1"
OUTPUT_DIR="$1"
ARCH=amd64
VERSION=1.2.3
load_manifest() { :; }
resolve_ffmpeg_sources() { :; }
resolve_libmpv_source() { :; }
build_binary() { exit 42; }
main
`
	fixture := filepath.Join(dir, "fixture.sh")
	if err := os.WriteFile(fixture, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", fixture, dir)
	if out, err := cmd.CombinedOutput(); err == nil || cmd.ProcessState.ExitCode() != 42 {
		t.Fatalf("did not reach build failure: %v\n%s", err, out)
	}
	for _, path := range paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("stale artifact %s, stat %v", path, err)
		}
	}
}

// Two sections with distinct file offsets and RVAs hold descriptors and names.
func wave34PE(dlls ...string) []byte {
	b := make([]byte, 0x600)
	u16 := func(at int, v uint16) { binary.LittleEndian.PutUint16(b[at:], v) }
	u32 := func(at int, v int) { binary.LittleEndian.PutUint32(b[at:], uint32(v)) }
	copy(b, "MZ")
	u32(0x3c, 0x40)
	copy(b[0x40:], "PE\x00\x00")
	u16(0x44, 0x8664)
	if len(dlls) == 0 {
		return b[:80]
	}
	u16(0x46, 2)
	u16(0x54, 240)
	opt := 0x58
	u16(opt, 0x20b)
	u32(opt+60, 0x200)
	u32(opt+108, 16)
	u32(opt+120, 0x1000)
	u32(opt+124, (len(dlls)+1)*20)
	for i := range 2 {
		section := opt + 240 + 40*i
		u32(section+8, 0x200)
		u32(section+12, (i+1)*0x1000)
		u32(section+16, 0x200)
		u32(section+20, (i+1)*0x200)
	}
	offset := 0
	for i, dll := range dlls {
		u32(0x200+20*i+12, 0x2000+offset)
		copy(b[0x400+offset:], dll)
		offset += len(dll) + 1
	}
	return b
}

func TestWave34LaneAWindowsHelperImports(t *testing.T) {
	script := "scripts/package_windows.ps1"
	raw, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw, []byte{0xef, 0xbb, 0xbf}) {
		t.Fatal("Windows packager lost UTF-8 BOM")
	}
	shell := "pwsh"
	if runtime.GOOS == "windows" {
		shell = "powershell.exe"
	}
	if _, err := exec.LookPath(shell); err != nil {
		t.Skip("PowerShell unavailable")
	}
	for _, tc := range []struct {
		name           string
		mpeg, probe    []string
		badBin, badDLL string
	}{
		{"system", []string{"KERNEL32.dll", "API-ms-win-core-file-l1-1-0.dll", "EXT-ms-win-test.dll"}, nil, "", ""},
		{"shared-ffmpeg", []string{"user32.dll", "avcodec-61.dll"}, nil, "ffmpeg.exe", "avcodec-61.dll"},
		{"shared-ffprobe", nil, []string{"libwinpthread-1.dll"}, "ffprobe.exe", "libwinpthread-1.dll"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, dlls := range map[string][]string{"ffmpeg.exe": tc.mpeg, "ffprobe.exe": tc.probe} {
				if err := os.WriteFile(filepath.Join(dir, name), wave34PE(dlls...), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command(shell, "-NoProfile", "-NonInteractive", "-File", script, "-Arch", "amd64", "-DryRun", "-FFmpegBin", filepath.Join(dir, "ffmpeg.exe"))
			cmd.Env = append(os.Environ(), "BUNDLE_FFMPEG=", "LIBMPV_DLL=", "NO_COLOR=1", "TERM=dumb")
			out, err := cmd.CombinedOutput()
			if tc.badDLL == "" {
				if err != nil {
					t.Fatalf("system/empty import table rejected: %v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(string(out), tc.badBin) || !strings.Contains(string(out), tc.badDLL) || !strings.Contains(string(out), "static build") {
				t.Fatalf("unexpected packager result: %v\n%s", err, out)
			}
		})
	}
}
