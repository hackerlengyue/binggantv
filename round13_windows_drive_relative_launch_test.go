package main

import (
	"io/fs"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"binggantv/internal/model"

	"github.com/egoist/mygo"
)

type stubRegularFileInfo struct {
	name string
}

func (s stubRegularFileInfo) Name() string       { return s.name }
func (s stubRegularFileInfo) Size() int64        { return 1024 }
func (s stubRegularFileInfo) Mode() fs.FileMode  { return 0o644 }
func (s stubRegularFileInfo) ModTime() time.Time { return time.Time{} }
func (s stubRegularFileInfo) IsDir() bool        { return false }
func (s stubRegularFileInfo) Sys() any           { return nil }

func TestWindowsDriveRelativePathDetectionExcludesURLSchemes(t *testing.T) {
	cases := []struct {
		input string
		want  bool
	}{
		{`C:clip.mp4`, true},
		{`d:sub\video.mkv`, true},
		{`D:sub/clip.mp4`, true},
		{`C:`, true},
		{`C:.`, true},
		{`C:\clip.mp4`, false},
		{`C:/clip.mp4`, false},
		{`\\server\share\clip.mp4`, false},
		{`http://example.com/clip.mp4`, false},
		{`https://example.com/clip.mp4`, false},
		{`file:///C:/Media/clip.mp4`, false},
		{`binggantv://play?url=https%3A%2F%2Fexample.test%2Flive.m3u8`, false},
		{`rtsp://192.168.1.10/stream.ts`, false},
		{`kankan:play?url=https://example.test/live.m3u8`, false},
		{`a://scheme/clip.mp4`, false},
		{`clip.mp4`, false},
		{`1:clip.mp4`, false},
		{``, false},
	}
	for _, tc := range cases {
		if got := isWindowsDriveRelativePath(tc.input); got != tc.want {
			t.Errorf("isWindowsDriveRelativePath(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}
}

func TestWindowsDriveRelativeColdStartLaunch(t *testing.T) {
	oldGOOS := desktopLaunchGOOS
	oldLookup := desktopLaunchDriveDirLookup
	oldStat := desktopLaunchFileStat
	oldOpener := droppedLocalVideoOpener
	t.Cleanup(func() {
		desktopLaunchGOOS = oldGOOS
		desktopLaunchDriveDirLookup = oldLookup
		desktopLaunchFileStat = oldStat
		droppedLocalVideoOpener = oldOpener
	})

	desktopLaunchGOOS = "windows"
	desktopLaunchDriveDirLookup = func(drive string) string {
		if drive == "D:" {
			return `D:\Videos`
		}
		return ""
	}

	wantPaths := []string{`C:\Media\clip.mp4`, `D:\Videos\sub\clip.mp4`}
	var mu sync.Mutex
	var probed []string
	var openedURLs []string

	desktopLaunchFileStat = func(path string) (os.FileInfo, error) {
		mu.Lock()
		probed = append(probed, path)
		mu.Unlock()
		if slices.Contains(wantPaths, path) {
			return stubRegularFileInfo{name: localVideoDisplayName(path)}, nil
		}
		return nil, os.ErrNotExist
	}
	droppedLocalVideoOpener = func(_ *app, _ model.Channel, playlist []model.Channel, _ int) {
		mu.Lock()
		defer mu.Unlock()
		for _, ch := range playlist {
			openedURLs = append(openedURLs, ch.URL())
		}
	}

	a := newApp()
	coord := newDesktopLaunchCoordinator(a, func() *mygo.Window { return nil }, nil)
	coord.markReadyAndDrain()

	rawArgs := []string{
		`C:clip.mp4`,
		`D:sub\clip.mp4`,
		`https://example.test/not-local.mp4`,
		`rtsp://example.test/live.ts`,
	}
	coord.claimStartupIntent(rawArgs, `C:\Media`)
	coord.handleStartupArgs("windows", rawArgs, `C:\Media`, nil)

	mu.Lock()
	gotProbed := slices.Clone(probed)
	gotOpened := slices.Clone(openedURLs)
	mu.Unlock()

	if !slices.Equal(gotProbed, wantPaths) {
		t.Fatalf("cold-start probed paths = %q, want %q", gotProbed, wantPaths)
	}
	wantURLs := []string{filePathToURL(wantPaths[0]), filePathToURL(wantPaths[1])}
	if !slices.Equal(gotOpened, wantURLs) {
		t.Fatalf("cold-start opened video URLs = %q, want %q", gotOpened, wantURLs)
	}
	// Original file args were cleared from MyGo's replay slice while non-file URLs stayed untouched.
	if rawArgs[0] != "" || rawArgs[1] != "" {
		t.Fatalf("expected file args cleared from replay slice, got %q", rawArgs)
	}
}

func TestWindowsDriveRelativeSecondInstanceForwarding(t *testing.T) {
	oldGOOS := desktopLaunchGOOS
	oldLookup := desktopLaunchDriveDirLookup
	oldStat := desktopLaunchFileStat
	oldOpener := droppedLocalVideoOpener
	t.Cleanup(func() {
		desktopLaunchGOOS = oldGOOS
		desktopLaunchDriveDirLookup = oldLookup
		desktopLaunchFileStat = oldStat
		droppedLocalVideoOpener = oldOpener
	})

	// Simulate the launching (second) process at C:\Media with D:'s per-drive CWD
	// at D:\Videos resolving its drive-relative arguments BEFORE RequestSingleInstanceLock.
	senderArgs := []string{
		`C:clip.mp4`,
		`D:sub\clip.mp4`,
		`https://example.test/ignored.mp4`,
		`file:///C:/Media/from-url.mp4`,
		`binggantv://blank?title=KeepScheme`,
		`rtsp://example.test/live.ts`,
	}
	resolveWindowsDriveRelativeLaunchArgs("windows", senderArgs, `C:\Media`, func(drive string) string {
		if drive == "D:" {
			return `D:\Videos`
		}
		return ""
	})
	if senderArgs[0] != `C:\Media\clip.mp4` {
		t.Fatalf("sender C:clip.mp4 resolved to %q, want %q", senderArgs[0], `C:\Media\clip.mp4`)
	}
	if senderArgs[1] != `D:\Videos\sub\clip.mp4` {
		t.Fatalf("sender D:sub\\clip.mp4 resolved to %q, want %q", senderArgs[1], `D:\Videos\sub\clip.mp4`)
	}
	if senderArgs[2] != `https://example.test/ignored.mp4` ||
		senderArgs[3] != `file:///C:/Media/from-url.mp4` ||
		senderArgs[4] != `binggantv://blank?title=KeepScheme` ||
		senderArgs[5] != `rtsp://example.test/live.ts` {
		t.Fatalf("URL arguments must remain untouched by drive-relative resolution: %q", senderArgs[2:])
	}

	// Now simulate the running (first) instance with a completely different D: CWD
	// receiving the forwarded arguments in onSecondInstance.
	desktopLaunchGOOS = "windows"
	desktopLaunchDriveDirLookup = func(drive string) string {
		if drive == "D:" {
			return `D:\PrimaryInstanceUnrelatedDir`
		}
		return ""
	}

	wantPaths := []string{`C:\Media\clip.mp4`, `D:\Videos\sub\clip.mp4`, `C:\Media\from-url.mp4`}
	var mu sync.Mutex
	var probed []string
	var openedURLs []string

	desktopLaunchFileStat = func(path string) (os.FileInfo, error) {
		mu.Lock()
		probed = append(probed, path)
		mu.Unlock()
		if slices.Contains(wantPaths, path) {
			return stubRegularFileInfo{name: localVideoDisplayName(path)}, nil
		}
		return nil, os.ErrNotExist
	}
	droppedLocalVideoOpener = func(_ *app, _ model.Channel, playlist []model.Channel, _ int) {
		mu.Lock()
		defer mu.Unlock()
		for _, ch := range playlist {
			openedURLs = append(openedURLs, ch.URL())
		}
	}

	a := newApp()
	coord := newDesktopLaunchCoordinator(a, func() *mygo.Window { return nil }, nil)
	coord.markReadyAndDrain()

	forwarded := slices.Clone(senderArgs)
	coord.onSecondInstance(forwarded, `C:\Media`)

	mu.Lock()
	gotProbed := slices.Clone(probed)
	gotOpened := slices.Clone(openedURLs)
	mu.Unlock()

	if !slices.Equal(gotProbed, wantPaths) {
		t.Fatalf("second-instance probed paths = %q, want %q", gotProbed, wantPaths)
	}
	wantURLs := []string{
		filePathToURL(wantPaths[0]),
		filePathToURL(wantPaths[1]),
		filePathToURL(wantPaths[2]),
	}
	if !slices.Equal(gotOpened, wantURLs) {
		t.Fatalf("second-instance opened video URLs = %q, want %q", gotOpened, wantURLs)
	}

	// Also verify direct same-drive drive-relative delivery to onSecondInstance
	// resolves C:clip.mp4 against workingDir (never C:\Media\C:clip.mp4).
	mu.Lock()
	probed = nil
	openedURLs = nil
	mu.Unlock()
	coord.onSecondInstance([]string{`C:clip.mp4`}, `C:\Media`)

	mu.Lock()
	gotSameDriveProbed := slices.Clone(probed)
	gotSameDriveOpened := slices.Clone(openedURLs)
	mu.Unlock()

	if !slices.Equal(gotSameDriveProbed, []string{`C:\Media\clip.mp4`}) {
		t.Fatalf("direct same-drive second-instance probed = %q, want [%q]", gotSameDriveProbed, `C:\Media\clip.mp4`)
	}
	if !slices.Equal(gotSameDriveOpened, []string{filePathToURL(`C:\Media\clip.mp4`)}) {
		t.Fatalf("direct same-drive second-instance opened = %q, want [%q]", gotSameDriveOpened, filePathToURL(`C:\Media\clip.mp4`))
	}
}
