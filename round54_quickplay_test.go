package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
)

// round54ClickNthButton finds all accessible buttons with the exact label in
// top-to-bottom visual order and clicks the center of the index-th button.
func round54ClickNthButton(t *testing.T, qt *ui.Tester, label string, index int) {
	t.Helper()
	qt.Frame()
	var matches []ui.AccessInfo
	for _, info := range qt.AccessAll() {
		if info.Role == ui.RoleButton && info.Name == label && info.Bounds.W > 0 && info.Bounds.H > 0 {
			matches = append(matches, info)
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Bounds.Y != matches[j].Bounds.Y {
			return matches[i].Bounds.Y < matches[j].Bounds.Y
		}
		return matches[i].Bounds.X < matches[j].Bounds.X
	})
	if index < 0 || index >= len(matches) {
		t.Fatalf("button %q index %d out of range (found %d)", label, index, len(matches))
	}
	b := matches[index].Bounds
	qt.ClickAt(b.X+b.W/2, b.Y+b.H/2)
	qt.Frame()
}

func TestRound54QuickPlayNetworkCustomHeadersAndFill(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	// Pin Simplified Chinese so button-label clicks never flake under LANG=en_US.UTF-8.
	a.settings.language = "简体中文"
	a.disableVideoOpen = true
	playerOpened := 0
	a.setWindowHooks(windowHooks{
		openPlayer: func() { playerOpened++ },
	})
	t.Cleanup(a.closePlayerSession)

	qt := ui.NewTester(a.quickPlayWindowView, 640, 760)
	qt.Frame()
	if !qt.HasText("HTTP 请求头") {
		t.Fatalf("expected Quick Play Network form to render HTTP 请求头 field")
	}

	const wantHeaders = "Authorization: Bearer token-123\nX-Custom-Tag: kankan-test"
	a.quickPlayURL = "http://live.example/hdr.m3u8"
	a.quickPlayName = "带请求头频道"
	a.quickPlayUA = "CustomUA/2.0"
	a.quickPlayReferer = "https://ref.example/"
	a.quickPlayHeaders = "  " + wantHeaders + "  \n"
	qt.Frame()

	if err := qt.Click("立即播放"); err != nil {
		t.Fatalf("click 立即播放: %v", err)
	}
	qt.Frame()

	if playerOpened != 1 {
		t.Fatalf("playerOpened = %d, want 1", playerOpened)
	}
	if got := a.player.channel[model.KeyHTTPHeader]; got != wantHeaders {
		t.Fatalf("player channel http-header = %q, want %q", got, wantHeaders)
	}
	if len(a.quickPlayHistory) != 1 || a.quickPlayHistory[0].Headers != wantHeaders {
		t.Fatalf("quickPlayHistory = %+v, want 1 entry with Headers=%q", a.quickPlayHistory, wantHeaders)
	}

	// Verify persistence across app reload.
	reloaded := newAppWithStore(st)
	if len(reloaded.quickPlayHistory) != 1 || reloaded.quickPlayHistory[0].Headers != wantHeaders {
		t.Fatalf("reloaded quickPlayHistory = %+v, want Headers=%q", reloaded.quickPlayHistory, wantHeaders)
	}

	// Pollute form fields and click "填入" to verify quickPlayHeaders is restored.
	a.quickPlayURL = "http://other.example/stale.m3u8"
	a.quickPlayHeaders = "X-Stale: polluted"
	qt.Frame()
	round54ClickNthButton(t, qt, "填入", 0)
	if a.quickPlayURL != "http://live.example/hdr.m3u8" || a.quickPlayHeaders != wantHeaders {
		t.Fatalf("after 填入: url=%q headers=%q, want headers=%q", a.quickPlayURL, a.quickPlayHeaders, wantHeaders)
	}

	// Add a second record with empty headers, pollute headers, and verify "填入" clears stale headers.
	a.quickPlayURL = "http://live.example/plain.m3u8"
	a.quickPlayName = "无请求头频道"
	a.quickPlayHeaders = ""
	a.submitQuickPlayNetwork()
	if len(a.quickPlayHistory) != 2 {
		t.Fatalf("expected 2 history entries, got %d", len(a.quickPlayHistory))
	}
	a.quickPlayHeaders = "X-Stale: should-be-cleared"
	qt.Frame()
	round54ClickNthButton(t, qt, "填入", 0)
	if a.quickPlayHeaders != "" {
		t.Fatalf("expected 填入 on empty-header record to clear quickPlayHeaders, got %q", a.quickPlayHeaders)
	}
}

func TestRound54QuickPlayDeleteSingleNetworkHistory(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	// Pin Simplified Chinese so button-label clicks never flake under LANG=en_US.UTF-8.
	a.settings.language = "简体中文"
	a.quickPlayHistory = []quickPlayRecord{
		{ID: "qp-1", Name: "频道一", URL: "http://live.example/1.m3u8"},
		{ID: "qp-2", Name: "频道二", URL: "http://live.example/2.m3u8"},
		{ID: "qp-3", Name: "频道三", URL: "http://live.example/3.m3u8"},
	}
	if err := a.persistQuickPlayHistory(); err != nil {
		t.Fatalf("seed persistQuickPlayHistory: %v", err)
	}

	qt := ui.NewTester(a.quickPlayWindowView, 640, 820)
	// Delete only the middle record (index 1: "频道二").
	round54ClickNthButton(t, qt, "删除记录", 1)

	if len(a.quickPlayHistory) != 2 || a.quickPlayHistory[0].ID != "qp-1" || a.quickPlayHistory[1].ID != "qp-3" {
		t.Fatalf("after single delete: quickPlayHistory = %+v, want [qp-1, qp-3]", a.quickPlayHistory)
	}
	reloaded := newAppWithStore(st)
	if len(reloaded.quickPlayHistory) != 2 || reloaded.quickPlayHistory[0].ID != "qp-1" || reloaded.quickPlayHistory[1].ID != "qp-3" {
		t.Fatalf("persisted quickPlayHistory = %+v, want [qp-1, qp-3]", reloaded.quickPlayHistory)
	}

	// Verify rollback and error notice when persistence fails.
	if err := st.Close(); err != nil {
		t.Fatalf("close memory store: %v", err)
	}
	a.pendingToasts = nil
	round54ClickNthButton(t, qt, "删除记录", 0)
	if len(a.quickPlayHistory) != 2 || a.quickPlayHistory[0].ID != "qp-1" || a.quickPlayHistory[1].ID != "qp-3" {
		t.Fatalf("expected rollback on persist failure, got %+v", a.quickPlayHistory)
	}
	if !qt.HasText("删除播放历史失败") {
		t.Fatalf("expected error notice toast on persist failure, texts=%v", qt.Texts())
	}
}

func TestRound54QuickPlayDeleteSingleLocalVideo(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	// Pin Simplified Chinese so button-label clicks never flake under LANG=en_US.UTF-8.
	a.settings.language = "简体中文"
	a.quickPlayTab = 1

	dir := t.TempDir()
	pathSmall := filepath.Join(dir, "small.mp4")
	pathMedium := filepath.Join(dir, "medium.mp4")
	pathMissing := filepath.Join(dir, "moved-away.mp4")

	if err := os.WriteFile(pathSmall, make([]byte, 2048), 0o600); err != nil {
		t.Fatalf("write small.mp4: %v", err)
	}
	if err := os.WriteFile(pathMedium, make([]byte, 1572864), 0o600); err != nil { // 1.5 MB
		t.Fatalf("write medium.mp4: %v", err)
	}

	a.localVideoHistory = []localVideoRecord{
		{Name: "small.mp4", Path: pathSmall},
		{Name: "medium.mp4", Path: pathMedium},
		{Name: "moved-away.mp4", Path: pathMissing},
	}
	if err := a.persistLocalVideoHistory(); err != nil {
		t.Fatalf("seed persistLocalVideoHistory: %v", err)
	}

	qt := ui.NewTester(a.quickPlayWindowView, 680, 620)
	qt.Frame()

	// Verify file size formatting is shown for existing files and safely omitted for missing files.
	if !qt.HasText("2.0 KB") || !qt.HasText("1.5 MB") {
		t.Fatalf("expected formatted file sizes 2.0 KB and 1.5 MB in local tab, texts=%v", qt.Texts())
	}

	// Delete only the middle local video entry (index 1: "medium.mp4").
	round54ClickNthButton(t, qt, "移除视频", 1)

	if len(a.localVideoHistory) != 2 || a.localVideoHistory[0].Path != pathSmall || a.localVideoHistory[1].Path != pathMissing {
		t.Fatalf("after single local delete: localVideoHistory = %+v, want [small, moved-away]", a.localVideoHistory)
	}
	reloaded := newAppWithStore(st)
	if len(reloaded.localVideoHistory) != 2 || reloaded.localVideoHistory[0].Path != pathSmall || reloaded.localVideoHistory[1].Path != pathMissing {
		t.Fatalf("persisted localVideoHistory = %+v, want [small, moved-away]", reloaded.localVideoHistory)
	}

	// Verify rollback and error notice when persistence fails.
	if err := st.Close(); err != nil {
		t.Fatalf("close memory store: %v", err)
	}
	a.pendingToasts = nil
	round54ClickNthButton(t, qt, "移除视频", 0)
	if len(a.localVideoHistory) != 2 || a.localVideoHistory[0].Path != pathSmall || a.localVideoHistory[1].Path != pathMissing {
		t.Fatalf("expected rollback on persist failure, got %+v", a.localVideoHistory)
	}
	if !qt.HasText("移除视频失败") {
		t.Fatalf("expected error notice toast on persist failure, texts=%v", qt.Texts())
	}
}

func TestRound54QuickPlayLocalPlaylistQueue(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	// Pin Simplified Chinese so button-label clicks never flake under LANG=en_US.UTF-8.
	a.settings.language = "简体中文"
	a.disableVideoOpen = true
	a.quickPlayTab = 1
	playerOpened := 0
	a.setWindowHooks(windowHooks{
		openPlayer: func() { playerOpened++ },
	})
	t.Cleanup(a.closePlayerSession)

	dir := t.TempDir()
	path1 := filepath.Join(dir, "video-one.mp4")
	path2 := filepath.Join(dir, "video-two.mp4")
	if err := os.WriteFile(path1, []byte("one"), 0o600); err != nil {
		t.Fatalf("write video-one.mp4: %v", err)
	}
	if err := os.WriteFile(path2, []byte("two-bytes"), 0o600); err != nil {
		t.Fatalf("write video-two.mp4: %v", err)
	}

	a.localVideoHistory = []localVideoRecord{
		{Name: "video-one.mp4", Path: path1},
		{Name: "video-two.mp4", Path: path2},
	}

	qt := ui.NewTester(a.quickPlayWindowView, 680, 560)
	// Click "播放" on item 1 (second video: "video-two.mp4").
	round54ClickNthButton(t, qt, "播放", 1)

	if playerOpened != 1 {
		t.Fatalf("playerOpened = %d, want 1", playerOpened)
	}
	if len(a.player.playlist) != 2 {
		t.Fatalf("len(a.player.playlist) = %d, want 2", len(a.player.playlist))
	}
	if a.player.playlistIdx != 1 {
		t.Fatalf("a.player.playlistIdx = %d, want 1", a.player.playlistIdx)
	}
	if a.player.channel.Name() != "video-two.mp4" {
		t.Fatalf("a.player.channel.Name() = %q, want %q", a.player.channel.Name(), "video-two.mp4")
	}
	if a.player.playlist[0].URL() != filePathToURL(path1) || a.player.playlist[1].URL() != filePathToURL(path2) {
		t.Fatalf("playlist URLs = [%q, %q], want [%q, %q]",
			a.player.playlist[0].URL(), a.player.playlist[1].URL(), filePathToURL(path1), filePathToURL(path2))
	}
}

// round54FakeFileInfo is a minimal fs.FileInfo fake for stat injection.
type round54FakeFileInfo struct{ size int64 }

func (round54FakeFileInfo) Name() string       { return "round54.mp4" }
func (round54FakeFileInfo) Mode() fs.FileMode  { return 0o644 }
func (round54FakeFileInfo) ModTime() time.Time { return time.Time{} }
func (round54FakeFileInfo) IsDir() bool        { return false }
func (round54FakeFileInfo) Sys() any           { return nil }
func (f round54FakeFileInfo) Size() int64      { return f.size }

func round54CachedSizeLabel(path string) (string, bool) {
	localVideoSizeMu.Lock()
	defer localVideoSizeMu.Unlock()
	e, ok := localVideoSizeCache[strings.TrimSpace(path)]
	return e.label, ok
}

// TestRound54QuickPlayLocalVideoSizeStatCache verifies the local-video size
// label memoization: repeated UI rebuilds re-stat nothing, and UNC network
// shares are probed only from a background goroutine so an offline share can
// never stall the UI thread on a render pass.
func TestRound54QuickPlayLocalVideoSizeStatCache(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	a.settings.language = "简体中文"
	a.quickPlayTab = 1

	dir := t.TempDir()
	pathLocal := filepath.Join(dir, "round54-local.mp4")
	if err := os.WriteFile(pathLocal, make([]byte, 2048), 0o600); err != nil {
		t.Fatalf("write round54-local.mp4: %v", err)
	}
	// Unique per run so a leaked cache entry can never satisfy a later run.
	pathUNC := `\\round54-nas\share\movie-` + filepath.Base(dir) + `.mp4` // fake stat reports 12345 B → "12.1 KB"

	a.localVideoHistory = []localVideoRecord{
		{Name: "round54-local.mp4", Path: pathLocal},
		{Name: "movie.mp4", Path: pathUNC},
	}

	// The fake UNC stat parks until the test releases it, so the label can
	// only ever arrive via the background goroutine — a synchronous stat on
	// the UI thread would park the frame itself and surface below.
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(release) }) }

	var localStats, networkStats int32
	origStat := localVideoStatFn
	localVideoStatFn = func(name string) (fs.FileInfo, error) {
		if isNetworkSharePath(name) {
			atomic.AddInt32(&networkStats, 1)
			select {
			case <-release:
			case <-time.After(2 * time.Second): // unblock even a buggy sync stat
			}
			return round54FakeFileInfo{size: 12345}, nil
		}
		atomic.AddInt32(&localStats, 1)
		return os.Stat(name)
	}
	t.Cleanup(func() {
		releaseProbe()
		localVideoStatFn = origStat
		resetLocalVideoSizeCache()
	})

	qt := ui.NewTester(a.quickPlayWindowView, 680, 620)
	qt.Frame()

	// The first frame must stat the local path exactly once (label ready
	// immediately) while the UNC row stays blank: the background probe is
	// parked, so a synchronous UNC stat would have rendered "12.1 KB" into
	// this very frame.
	if !qt.HasText("2.0 KB") {
		t.Fatalf("expected local file size 2.0 KB on first frame, texts=%v", qt.Texts())
	}
	if qt.HasText("12.1 KB") {
		t.Fatalf("UNC size label rendered synchronously in the first frame; network shares must never stat on the UI thread")
	}

	// Rebuilds (hover, mouse move, timer ticks) must not stat anything again.
	for i := 0; i < 4; i++ {
		qt.Frame()
	}
	if got := atomic.LoadInt32(&localStats); got != 1 {
		t.Fatalf("local path stat calls after 5 frames = %d, want 1", got)
	}

	// Exactly one background probe started and is parked inside the fake.
	deadline := time.Now().Add(3 * time.Second)
	for atomic.LoadInt32(&networkStats) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("background UNC probe never started, networkStats = %d", atomic.LoadInt32(&networkStats))
		}
		time.Sleep(2 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&networkStats); got != 1 {
		t.Fatalf("UNC stat calls after 5 frames = %d, want at most 1 in-flight background probe", got)
	}

	// Releasing the probe resolves the label on a later frame.
	releaseProbe()
	for !qt.HasText("12.1 KB") {
		if time.Now().After(deadline) {
			t.Fatalf("UNC size label never resolved from the background probe, texts=%v", qt.Texts())
		}
		qt.Frame()
		time.Sleep(2 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&networkStats); got != 1 {
		t.Fatalf("UNC stat calls = %d, want exactly 1", got)
	}

	// Removing a video evicts its cached label: growing the file and re-adding
	// the same path must show the fresh size, not a stale one.
	a.deleteLocalVideoRecord(pathLocal)
	if err := os.WriteFile(pathLocal, make([]byte, 4096), 0o600); err != nil {
		t.Fatalf("grow round54-local.mp4: %v", err)
	}
	a.localVideoHistory = append([]localVideoRecord{{Name: "round54-local.mp4", Path: pathLocal}}, a.localVideoHistory...)
	qt.Frame()
	if !qt.HasText("4.0 KB") || qt.HasText("2.0 KB") {
		t.Fatalf("expected re-added video to show fresh size 4.0 KB (not stale 2.0 KB), texts=%v", qt.Texts())
	}
	if got := atomic.LoadInt32(&localStats); got != 2 {
		t.Fatalf("local path stat calls after delete + re-add = %d, want 2", got)
	}

	// Clearing the list leaves no memoized labels behind.
	if err := qt.Click("清空"); err != nil {
		t.Fatalf("click 清空: %v", err)
	}
	qt.Frame()
	for _, p := range []string{pathLocal, pathUNC} {
		if label, ok := round54CachedSizeLabel(p); ok {
			t.Fatalf("cache still holds %q → %q after 清空", p, label)
		}
	}
}
