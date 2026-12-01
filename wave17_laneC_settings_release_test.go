package main

import (
	"os"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/dlna"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
)

func TestWave17LaneCResetSettingsStoreGuards(t *testing.T) {
	for _, state := range []string{"ready", "restoring", "shutting down", "writes closed"} {
		t.Run(state, func(t *testing.T) {
			st := openMemoryStore(t)
			a := newAppWithStore(st)
			a.settings.language = "English"
			const saved = `{"language":"English"}`
			if err := st.SetSetting(kvKeyUIState, saved); err != nil {
				t.Fatal(err)
			}
			pending := a.toPersistedSettings()
			a.sidebarPersistDTO = &pending
			generation := a.uiPersistGen
			wave17LaneCGuardStore(t, a, state)

			a.performResetSettings()

			got, found, err := st.GetSetting(kvKeyUIState)
			if state == "ready" {
				if err != nil || found || a.settings.language != defaultUISettings().language || a.sidebarPersistDTO != nil {
					t.Fatalf("reset left saved settings or a queued write: value=%q found=%t err=%v language=%q pending=%v",
						got, found, err, a.settings.language, a.sidebarPersistDTO != nil)
				}
				return
			}
			if err != nil || !found || got != saved || a.settings.language != "English" {
				t.Fatalf("blocked reset changed settings: value=%q found=%t err=%v language=%q", got, found, err, a.settings.language)
			}
			if a.sidebarPersistDTO != &pending || a.uiPersistGen != generation {
				t.Error("blocked reset canceled the pending settings snapshot")
			}
			if state == "restoring" {
				wave17LaneCCheckToast(t, a, "Failed to restore default settings: Importing...", "error")
			}
		})
	}
}

func TestWave17LaneCClearRecentlyPlayedStoreGuards(t *testing.T) {
	for _, state := range []string{"ready", "restoring", "shutting down", "writes closed"} {
		t.Run(state, func(t *testing.T) {
			st := openMemoryStore(t)
			ch := model.Channel{model.KeyName: "Fixture", model.KeyURL: "https://example.test/live.m3u8"}
			if err := st.RecordRecentlyPlayed("fixture", ch, 10); err != nil {
				t.Fatal(err)
			}
			a := newAppWithStore(st)
			a.settings.language = "English"
			invalidations := 0
			a.invalidateAllFn = func() {
				invalidations++
				if len(a.recentPlayed) != 0 {
					t.Error("other windows were invalidated before the recent history was cleared")
				}
			}
			view := ui.NewTester(func(c *ui.Context) {
				a.renderRecentlyPlayedStrip(c, lobeTokens(c))
			}, 640, 64)
			if !view.HasText(ch.Name()) {
				t.Fatal("the recent history fixture is missing from the strip")
			}
			wave17LaneCGuardStore(t, a, state)

			if err := view.Click(a.locText("清空")); err != nil {
				t.Fatal(err)
			}

			rows, err := st.ListRecentlyPlayed(10)
			if err != nil {
				t.Fatal(err)
			}
			wantCount, wantInvalidations := 1, 0
			if state == "ready" {
				wantCount, wantInvalidations = 0, 1
			}
			if len(rows) != wantCount || len(a.recentPlayed) != wantCount || invalidations != wantInvalidations {
				t.Fatalf("recent history rows in store=%d in app=%d, invalidations=%d; want %d in both and %d invalidations",
					len(rows), len(a.recentPlayed), invalidations, wantCount, wantInvalidations)
			}
			if state == "restoring" {
				wave17LaneCCheckToast(t, a, "Failed to clear recent history: Importing...", "error")
			}
		})
	}
}

func wave17LaneCGuardStore(t *testing.T, a *app, state string) {
	t.Helper()
	switch state {
	case "restoring":
		a.storeRestoreMu.Lock()
		t.Cleanup(a.storeRestoreMu.Unlock)
	case "shutting down":
		a.markShuttingDown()
	case "writes closed":
		if !a.waitStoreWrites(0) {
			t.Fatal("could not close the store write gate")
		}
	}
}

func TestWave17LaneCWindowsFFmpegPins(t *testing.T) {
	raw, err := os.ReadFile(".github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	workflow := strings.ReplaceAll(string(raw), "\r\n", "\n")
	_, inputs, _ := strings.Cut(workflow, "      bundle_ffmpeg:\n")
	inputs, _, _ = strings.Cut(inputs, "\n        required:")
	if !strings.Contains(inputs, "Windows") {
		t.Error("bundle_ffmpeg description must include Windows")
	}
	_, windows, found := strings.Cut(workflow, "\n  package-windows:\n")
	if !found {
		t.Fatal("missing Windows package job")
	}
	windows, _, _ = strings.Cut(windows, "\n  release:\n")
	_, fetch, found := strings.Cut(windows, "      - name: Install ffmpeg\n")
	if !found {
		t.Fatal("missing Windows ffmpeg fetch step")
	}
	fetch, _, _ = strings.Cut(fetch, "\n      - name: ")
	for _, fragment := range []string{
		"if: env.BUNDLE_FFMPEG == '1'",
		"FFMPEG_URL: ${{ vars.WINDOWS_FFMPEG_AMD64_URL }}",
		"FFMPEG_SHA256: ${{ vars.WINDOWS_FFMPEG_AMD64_SHA256 }}",
		"$url.Scheme -ne [uri]::UriSchemeHttps",
		`$env:FFMPEG_SHA256 -notmatch '\A[0-9a-fA-F]{64}\z'`,
		"::error::Bundling ffmpeg requires WINDOWS_FFMPEG_AMD64_URL",
		"curl.exe --proto '=https' --proto-redir '=https'",
		"Get-FileHash -LiteralPath $archive -Algorithm SHA256",
		"if ($actual -ne $env:FFMPEG_SHA256)",
		"::error::Windows ffmpeg archive SHA-256 verification failed.",
		"} finally {\n            if (Test-Path -LiteralPath $archive) {\n              Remove-Item -LiteralPath $archive -Force",
	} {
		if !strings.Contains(fetch, fragment) {
			t.Errorf("missing ffmpeg fetch check %q", fragment)
		}
	}
	download, verify, unpack := strings.Index(fetch, "curl.exe "), strings.Index(fetch, "Get-FileHash "), strings.Index(fetch, "Expand-Archive ")
	if download < 0 || download >= verify || verify >= unpack || strings.Contains(fetch, "ffmpeg-release-essentials.zip") {
		t.Error("Windows ffmpeg must be downloaded from the configured URL and verified before extraction")
	}
	_, build, _ := strings.Cut(windows, "      - name: Build package\n")
	build, _, _ = strings.Cut(build, "\n      - name: ")
	if !strings.Contains(build, "if ($env:BUNDLE_FFMPEG -eq '1')") ||
		!strings.Contains(build, "if (-not $env:FFMPEG_BIN -or -not $env:FFPROBE_BIN)") ||
		!strings.Contains(build, "$params.FFmpegBin = $env:FFMPEG_BIN") ||
		!strings.Contains(build, "$params.FFprobeBin = $env:FFPROBE_BIN") {
		t.Error("Windows bundling must pass both verified binaries to the packager")
	}
}

func TestWave17LaneCDLNAReceiveNoticeClosingQuotes(t *testing.T) {
	const title = "Fixture"
	for _, tc := range []struct{ lang, quote string }{
		{"English", "”"},
		{"Español", "»"},
		{"日本語", "」"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			const gen = 1
			a := newApp()
			a.settings.language = tc.lang
			a.dlnaRecvRunning = true
			a.dlnaRecvGen = gen
			a.dlnaRecvActiveGen = gen
			a.dlnaReceiverOnReceive(gen)(dlna.ReceivedMedia{
				Action: "SetAVTransportURI", MediaGen: 1, Title: title, URL: "https://example.test/video.mp4",
			})
			want := i18n.T(tc.lang, "已接收投屏：「") + title + tc.quote
			wave17LaneCCheckToast(t, a, want, "success")
		})
	}
}

func wave17LaneCCheckToast(t *testing.T, a *app, title, typ string) {
	t.Helper()
	for _, toast := range a.pendingToasts {
		if toast.Title == title && toast.Type == typ {
			return
		}
	}
	t.Fatalf("want %s toast %q, got %+v", typ, title, a.pendingToasts)
}
