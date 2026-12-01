package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"binggantv/internal/model"
	"github.com/egoist/mygo"
)

func TestWave32LaneELaunchFileMetadata(t *testing.T) {
	a := newApp()
	a.settings.language = "en"
	a.appCtx, a.appCancel = context.WithCancel(t.Context())
	defer a.appCancel()
	ui := make(chan func(), 4)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { ui <- fn }})
	next := func() func() {
		t.Helper()
		select {
		case fn := <-ui:
			return fn
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for metadata delivery")
			return nil
		}
	}

	old := droppedLocalVideoOpener
	t.Cleanup(func() { droppedLocalVideoOpener = old })
	var played []string
	droppedLocalVideoOpener = func(_ *app, _ model.Channel, channels []model.Channel, _ int) {
		for _, ch := range channels {
			if ch.Group() != "Local Videos" {
				t.Errorf("launch group = %q", ch.Group())
			}
			played = append(played, ch.Name())
		}
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "folder.mp4"), 0700); err != nil {
		t.Fatal(err)
	}

	// Occupy the bounded metadata pool. Files created AFTER the UI handler
	// returns can only be accepted if their stat actually ran on the worker.
	held := 0
	release := func() {
		for held > 0 {
			<-fileMetadataSlots
			held--
		}
	}
	defer release()
	for held < cap(fileMetadataSlots) {
		fileMetadataSlots <- struct{}{}
		held++
	}
	replay := []string{"B.mp4", "absent.mp4", "folder.mp4", "ignored.exe", "A.mp4", "B.mp4"}
	var echoes launchEchoes
	a.handleDesktopLaunchArgs(takeDesktopLaunchArgs(replay), dir, nil, func(targets []string) {
		echoes = newLaunchEchoes(targets, func(func()) {})
	})
	key := launchEchoKeyFor(filepath.Join(dir, "B.mp4"))
	if !a.launchIntentHandled.Load() || !echoes.consume(key) || !echoes.consume(key) || echoes.consume(key) {
		t.Fatal("launch intent and counted replay identities must exist before metadata delivery")
	}
	if replay[0] != "" || replay[5] != "" {
		t.Fatalf("MyGo would stat the file arguments on the UI thread: %q", replay)
	}
	for _, name := range []string{"A.mp4", "B.mp4", "ignored.exe"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	release()
	deliver := next()
	if len(played) != 0 {
		t.Fatal("worker touched player before UI dispatch")
	}
	deliver()
	if !slices.Equal(played, []string{"B.mp4", "A.mp4", "B.mp4"}) {
		t.Fatalf("accepted launch playlist = %q", played)
	}

	played = nil
	a.handleDesktopLaunchArgs([]string{"B.mp4"}, dir, nil)
	stale := next()
	a.handleDesktopLaunchArgs([]string{"A.mp4"}, dir, nil)
	stale()
	next()()
	if !slices.Equal(played, []string{"A.mp4"}) {
		t.Fatalf("superseded launch delivered: %q", played)
	}
	a.handleDesktopLaunchArgs([]string{"B.mp4"}, dir, nil)
	stale = next()
	a.noteLaunchIntent() // Another user playback request.
	stale()
	if len(played) != 1 {
		t.Fatal("stale metadata replaced user playback")
	}
	opened := 0
	a.handleDesktopLaunchArgs([]string{"absent.mp4"}, dir, func() *mygo.Window { opened++; return nil })
	next()()
	if opened != 1 {
		t.Fatalf("second-instance fallback opened %d windows", opened)
	}

	a.handleDesktopLaunchArgs([]string{"B.mp4"}, dir, nil)
	stale = next()
	a.appCancel()
	stale()
	if len(played) != 1 {
		t.Fatal("metadata completion reopened playback after app cancellation")
	}
}

func TestWave32LaneEFinderGroup(t *testing.T) {
	a := newApp()
	a.settings.language = "en"
	old := droppedLocalVideoOpener
	t.Cleanup(func() { droppedLocalVideoOpener = old })
	group := ""
	droppedLocalVideoOpener = func(_ *app, ch model.Channel, _ []model.Channel, _ int) { group = ch.Group() }
	open := a.desktopOpenFileHandler(nil, func(fn func()) { fn() })
	open("video.mp4")
	if group != "Local Videos" {
		t.Fatalf("Finder group = %q", group)
	}
}

func TestWave32LaneEWindowsPackageHelperMachines(t *testing.T) {
	script := filepath.Join("scripts", "package_windows.ps1")
	raw, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw, []byte{0xef, 0xbb, 0xbf}) {
		t.Fatal("Windows PowerShell needs a UTF-8 BOM")
	}
	// Assert discovery, validation and staging order even on hosts without PowerShell.
	code := strings.ReplaceAll(string(raw), "\r\n", "\n")
	for _, part := range []string{
		"$hasFFprobe = [bool]$FFprobeBin",
		"$expectedMachine = if ($Arch -eq 'amd64') { 0x8664 } else { 0xAA64 }",
		"foreach ($binary in @($FFmpegBin, $FFprobeBin, $LibmpvDll)) {",
		"$machine = Get-PeMachine $binary",
		"if ($null -eq $machine) {\n        throw",
		"if ($machine -ne $expectedMachine) {\n        throw",
		"[System.IO.File]::Copy($FFmpegBin,",
		"[System.IO.File]::Copy($FFprobeBin,",
	} {
		_, rest, ok := strings.Cut(code, part)
		if !ok {
			t.Fatalf("missing or out of order in packager: %s", part)
		}
		code = rest
	}
	if pwsh, err := exec.LookPath("pwsh"); err == nil {
		check := "$errors = $null; [void][System.Management.Automation.Language.Parser]::ParseFile((Resolve-Path 'scripts/package_windows.ps1').Path, [ref]$null, [ref]$errors); if ($errors) { throw ($errors -join [Environment]::NewLine) }"
		if out, err := exec.Command(pwsh, "-NoProfile", "-NonInteractive", "-Command", check).CombinedOutput(); err != nil {
			t.Fatalf("PowerShell syntax: %v\n%s", err, out)
		}
	}
}
