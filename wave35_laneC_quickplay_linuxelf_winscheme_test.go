package main

import (
	"crypto/rand"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"binggantv/internal/model"
	"binggantv/internal/source"
)

func TestWave35LaneCQuickPlayPlaylistProxy(t *testing.T) {
	for _, ext := range []string{".m3u", ".txt"} {
		for _, kind := range []string{"HTTP", "SOCKS5"} {
			t.Run(ext+"/"+kind, func(t *testing.T) {
				a := newApp()
				a.quickPlayURL = "https://station.test/list" + ext
				a.quickPlayHTTPProxy = "proxy.test:8080"
				if kind == "SOCKS5" {
					a.quickPlaySOCKS5Proxy = "proxy.test:1080"
				}
				a.submitQuickPlayNetwork()
				// An .m3u/.txt path is ambiguous (an .m3u can be a playable HLS
				// playlist), so submission starts a classification probe instead
				// of deciding synchronously. The import assertions below only need
				// the playlist verdict, so stop the in-flight request and install
				// the result it would deliver, carrying the explicit route.
				if probe := a.quickLinkProbeSnapshot(); !probe.checking || probe.url != a.quickPlayURL {
					t.Fatalf("submission did not start a classification probe: %v", a.quickPlayError)
				}
				a.nextQuickProbeSeq()
				a.setQuickLinkProbe(modalLinkProbe{
					kind:        source.SniffOutcomePlaylist,
					url:         a.quickPlayURL,
					httpProxy:   a.quickPlayHTTPProxy,
					socks5Proxy: a.quickPlaySOCKS5Proxy,
				})
				probe := a.quickLinkProbeSnapshot()
				if probe.kind != source.SniffOutcomePlaylist || probe.url != a.quickPlayURL {
					t.Fatalf("missing playlist verdict after submission: %v", a.quickPlayError)
				}
				a.importQuickPlayPlaylist(a.quickPlayURL)
				if a.addModalOpen || a.quickPlayError == "" {
					t.Fatal("unmatched proxy should prevent direct import and report an error")
				}
				a.userProxies = []model.UserProxy{
					{ID: "HTTP", Type: "HTTP", Host: "proxy.test", Port: "8080"},
					{ID: "SOCKS5", Type: "SOCKS5", Host: "proxy.test", Port: "1080"},
				}
				a.importQuickPlayPlaylist(a.quickPlayURL)
				if !a.addModalOpen || a.formURL != a.quickPlayURL || a.formProxyChoice != kind || a.quickPlayError != "" {
					t.Fatalf("expected %s proxy on import, got %q, error %q", kind, a.formProxyChoice, a.quickPlayError)
				}
			})
		}
	}
}

func TestWave35LaneCLinuxHelperArch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Bash")
	}
	dir := t.TempDir()
	raw, err := os.ReadFile("scripts/package_linux.sh")
	if err != nil {
		t.Fatal(err)
	}
	definitions, ok := strings.CutSuffix(string(raw), "main \"$@\"\n")
	if !ok {
		t.Fatal("missing packager entry point")
	}
	script := filepath.Join(dir, "packager.sh")
	if err := os.WriteFile(script, []byte(definitions), 0600); err != nil {
		t.Fatal(err)
	}
	elf := func(class, data byte, machine uint16) []byte {
		header := make([]byte, 64)
		copy(header, "\x7fELF")
		header[4], header[5] = class, data
		binary.LittleEndian.PutUint16(header[18:], machine)
		return header
	}
	x86, arm := elf(2, 1, 62), elf(2, 1, 183)
	for _, tc := range []struct {
		name, arch          string
		ffmpeg, ffprobe     []byte
		badHelper, detected string
	}{
		{"native-x86", "amd64", x86, x86, "", ""},
		{"native-arm", "arm64", arm, arm, "", ""},
		{"host-ffmpeg", "arm64", x86, arm, "ffmpeg", "amd64"},
		{"host-ffprobe", "amd64", x86, arm, "ffprobe", "arm64"},
		{"script", "arm64", []byte("#!/bin/sh\n"), arm, "ffmpeg", "non-ELF"},
		{"elf32", "amd64", elf(1, 1, 62), x86, "ffmpeg", "class=01"},
		{"big-endian", "amd64", elf(2, 2, 62), x86, "ffmpeg", "data=02"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			for name, header := range map[string][]byte{"ffmpeg": tc.ffmpeg, "ffprobe": tc.ffprobe} {
				if err := os.WriteFile(filepath.Join(bin, name), header, 0700); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("bash", "-c", `source "$1"; resolve_ffmpeg_sources`, "bash", script)
			cmd.Env = append(os.Environ(), "ARCH="+tc.arch, "BUNDLE_FFMPEG=1", "REQUIRE_PORTABLE_BUNDLE=0",
				"FFMPEG_BIN=", "FFPROBE_BIN=", "PATH="+bin+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if tc.badHelper == "" {
				if err != nil {
					t.Fatalf("valid helpers rejected: %v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(string(out), tc.badHelper) ||
				!strings.Contains(string(out), tc.detected) || !strings.Contains(string(out), "ARCH="+tc.arch) {
				t.Fatalf("unexpected validation result: %v\n%s", err, out)
			}
		})
	}
}

func TestWave35LaneCWindowsSchemeStartup(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires the Windows registry")
	}
	claimed := "binggantv-test-" + strings.ToLower(rand.Text())
	unclaimed := claimed + "-unclaimed"
	key := `HKCU\Software\Classes\` + claimed
	if out, err := exec.Command("reg.exe", "add", key+`\shell\open\command`, "/ve", "/d", `"C:\Other App\other.exe" "%1"`, "/f").CombinedOutput(); err != nil {
		t.Fatalf("create test handler: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("reg.exe", "delete", key, "/f").CombinedOutput(); err != nil {
			t.Errorf("remove test handler: %v\n%s", err, out)
		}
	})
	oldSchemes, oldRegister := desktopURLSchemes, nativeRegisterURLScheme
	defer func() { desktopURLSchemes, nativeRegisterURLScheme = oldSchemes, oldRegister }()
	desktopURLSchemes = []string{claimed, unclaimed}
	var attempts []string
	nativeRegisterURLScheme = func(s string) error { attempts = append(attempts, s); return nil }
	m := windowManager{app: newApp()}
	m.ensureWindowsURLSchemes()
	if !slices.Equal(attempts, []string{unclaimed}) {
		t.Fatalf("attempted registration for %v, want only %s", attempts, unclaimed)
	}
}
