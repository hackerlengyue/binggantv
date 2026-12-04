package main

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/store"

	"github.com/egoist/mygo"
)

func TestDesktopLaunchTargetsHaveMediaClassification(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name    string
		targets []string
		want    bool
	}{
		{
			name:    "m3u playlist only",
			targets: []string{filepath.Join(dir, "channels.m3u")},
			want:    false,
		},
		{
			name:    "m3u8 and txt playlists only",
			targets: []string{filepath.Join(dir, "live.m3u8"), filepath.Join(dir, "list.txt")},
			want:    false,
		},
		{
			name:    "flags and non-play or rejected play links",
			targets: []string{"--settings", "binggantv://blank?title=Guide", "binggantv://play?url=file:///etc/passwd"},
			want:    false,
		},
		{
			name:    "local video file",
			targets: []string{filepath.Join(dir, "movie.mp4")},
			want:    true,
		},
		{
			name:    "mixed playlist and video",
			targets: []string{filepath.Join(dir, "channels.m3u"), filepath.Join(dir, "episode.mkv")},
			want:    true,
		},
		{
			name:    "accepted play deep link",
			targets: []string{"binggantv://play?url=https://example.test/live.m3u8"},
			want:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := desktopLaunchTargetsHaveMedia(tc.targets); got != tc.want {
				t.Fatalf("desktopLaunchTargetsHaveMedia(%v) = %v, want %v", tc.targets, got, tc.want)
			}
		})
	}
}

func TestSecondInstancePlaylistDoesNotCancelPendingVideo(t *testing.T) {
	dir := t.TempDir()
	videoPath := filepath.Join(dir, "movie.mp4")
	playlistPath := filepath.Join(dir, "channels.m3u")
	for _, p := range []string{videoPath, playlistPath} {
		if err := os.WriteFile(p, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	a := newApp()
	jobs := make(chan func(), 32)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})

	oldVideo, oldPlaylist, oldStat := droppedLocalVideoOpener, droppedPlaylistImporter, desktopLaunchFileStat
	t.Cleanup(func() {
		droppedLocalVideoOpener = oldVideo
		droppedPlaylistImporter = oldPlaylist
		desktopLaunchFileStat = oldStat
	})

	var mu sync.Mutex
	var importedPlaylists []string
	var openedVideos []string
	droppedPlaylistImporter = func(_ *app, path string, _ uint64) {
		mu.Lock()
		importedPlaylists = append(importedPlaylists, path)
		mu.Unlock()
	}
	droppedLocalVideoOpener = func(_ *app, ch model.Channel, _ []model.Channel, _ int) {
		mu.Lock()
		openedVideos = append(openedVideos, ch.Name())
		mu.Unlock()
	}

	videoProbeStarted := make(chan struct{}, 1)
	releaseVideoProbe := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseVideoProbe) }) })

	desktopLaunchFileStat = func(path string) (os.FileInfo, error) {
		if path == videoPath {
			select {
			case videoProbeStarted <- struct{}{}:
			default:
			}
			<-releaseVideoProbe
		}
		return os.Stat(path)
	}

	coord := newDesktopLaunchCoordinator(a, func() *mygo.Window { return nil }, nil)
	coord.markReadyAndDrain()

	// 1. Start a video open whose background metadata probe blocks.
	coord.onSecondInstance([]string{videoPath}, dir)
	select {
	case <-videoProbeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("pending video probe did not start")
	}
	genAfterVideo := a.playbackIntentGen.Load()
	if genAfterVideo == 0 {
		t.Fatal("video launch did not claim playbackIntentGen")
	}

	// 2. Deliver a playlist-only second-instance request while the video probe is in flight.
	coord.onSecondInstance([]string{playlistPath}, dir)
	if got := a.playbackIntentGen.Load(); got != genAfterVideo {
		t.Fatalf("playlist-only second instance bumped playbackIntentGen: got %d, want %d", got, genAfterVideo)
	}

	// 3. The playlist imports immediately without waiting for or cancelling the video.
	drainDispatchUntil(t, jobs, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(importedPlaylists) == 1
	})

	// 4. Release the blocked video probe and verify the video still opens intact.
	releaseOnce.Do(func() { close(releaseVideoProbe) })
	drainDispatchUntil(t, jobs, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(openedVideos) == 1
	})

	mu.Lock()
	defer mu.Unlock()
	if len(importedPlaylists) != 1 || importedPlaylists[0] != playlistPath {
		t.Fatalf("importedPlaylists = %v, want [%s]", importedPlaylists, playlistPath)
	}
	if len(openedVideos) != 1 || openedVideos[0] != "movie.mp4" {
		t.Fatalf("openedVideos = %v, want [movie.mp4]", openedVideos)
	}
}

func TestSecondInstanceMixedBatchAndSupersede(t *testing.T) {
	setup := func(t *testing.T) (dir, playlistPath, video1Path, video2Path string, a *app, jobs chan func(), imported *[]string, opened *[]string, mu *sync.Mutex) {
		t.Helper()
		dir = t.TempDir()
		playlistPath = filepath.Join(dir, "channels.m3u8")
		video1Path = filepath.Join(dir, "first.mp4")
		video2Path = filepath.Join(dir, "second.mp4")
		for _, p := range []string{playlistPath, video1Path, video2Path} {
			if err := os.WriteFile(p, []byte("fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		a = newApp()
		jobs = make(chan func(), 32)
		a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
		oldVideo, oldPlaylist, oldStat := droppedLocalVideoOpener, droppedPlaylistImporter, desktopLaunchFileStat
		t.Cleanup(func() {
			droppedLocalVideoOpener = oldVideo
			droppedPlaylistImporter = oldPlaylist
			desktopLaunchFileStat = oldStat
		})
		mu = &sync.Mutex{}
		imported = &[]string{}
		opened = &[]string{}
		droppedPlaylistImporter = func(_ *app, path string, _ uint64) {
			mu.Lock()
			*imported = append(*imported, path)
			mu.Unlock()
		}
		droppedLocalVideoOpener = func(_ *app, ch model.Channel, _ []model.Channel, _ int) {
			mu.Lock()
			*opened = append(*opened, ch.Name())
			mu.Unlock()
		}
		return
	}

	t.Run("mixed_batch_imports_playlist_and_opens_video", func(t *testing.T) {
		dir, playlistPath, video1Path, _, a, jobs, imported, opened, mu := setup(t)
		coord := newDesktopLaunchCoordinator(a, func() *mygo.Window { return nil }, nil)
		coord.markReadyAndDrain()

		coord.onSecondInstance([]string{playlistPath, video1Path}, dir)
		drainDispatchUntil(t, jobs, 3*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(*imported) == 1 && len(*opened) == 1
		})
		mu.Lock()
		defer mu.Unlock()
		if (*imported)[0] != playlistPath || (*opened)[0] != "first.mp4" {
			t.Fatalf("imported=%v opened=%v, want [%s] and [first.mp4]", *imported, *opened, playlistPath)
		}
	})

	t.Run("mixed_batch_playlist_survives_superseded_video_probe", func(t *testing.T) {
		dir, playlistPath, video1Path, video2Path, a, jobs, imported, opened, mu := setup(t)
		video1Started := make(chan struct{}, 1)
		playlistStarted := make(chan struct{}, 1)
		releaseBatch1 := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseBatch1) }) })

		desktopLaunchFileStat = func(path string) (os.FileInfo, error) {
			switch path {
			case video1Path:
				select {
				case video1Started <- struct{}{}:
				default:
				}
				<-releaseBatch1
			case playlistPath:
				select {
				case playlistStarted <- struct{}{}:
				default:
				}
				<-releaseBatch1
			}
			return os.Stat(path)
		}

		coord := newDesktopLaunchCoordinator(a, func() *mygo.Window { return nil }, nil)
		coord.markReadyAndDrain()

		// Start mixed batch [channels.m3u8, first.mp4] and block both probes.
		coord.onSecondInstance([]string{playlistPath, video1Path}, dir)
		for _, ch := range []chan struct{}{video1Started, playlistStarted} {
			select {
			case <-ch:
			case <-time.After(3 * time.Second):
				t.Fatal("mixed batch probe did not start")
			}
		}

		// Second video supersedes first.mp4 while batch 1 is still probing.
		coord.onSecondInstance([]string{video2Path}, dir)
		drainDispatchUntil(t, jobs, 3*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(*opened) == 1
		})

		// Release batch 1 probes: playlist must still import, while first.mp4 must stay cancelled.
		releaseOnce.Do(func() { close(releaseBatch1) })
		drainDispatchUntil(t, jobs, 3*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(*imported) == 1
		})
		// Drain any extra queued dispatches to confirm first.mp4 never opens.
		time.Sleep(30 * time.Millisecond)
		for {
			select {
			case fn := <-jobs:
				fn()
			default:
				goto checked
			}
		}
	checked:
		mu.Lock()
		defer mu.Unlock()
		if len(*imported) != 1 || (*imported)[0] != playlistPath {
			t.Fatalf("imported=%v, want [%s]", *imported, playlistPath)
		}
		if len(*opened) != 1 || (*opened)[0] != "second.mp4" {
			t.Fatalf("opened=%v, want only [second.mp4]", *opened)
		}
	})

	t.Run("mixed_batch_playlist_survives_pre_ready_supersede", func(t *testing.T) {
		dir, playlistPath, video1Path, video2Path, a, jobs, imported, opened, mu := setup(t)
		coord := newDesktopLaunchCoordinator(a, func() *mygo.Window { return nil }, nil)

		// Queue mixed batch before readiness, then supersede its video with video2.
		coord.onSecondInstance([]string{playlistPath, video1Path}, dir)
		coord.onSecondInstance([]string{video2Path}, dir)
		coord.markReadyAndDrain()

		drainDispatchUntil(t, jobs, 3*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(*imported) == 1 && len(*opened) == 1
		})
		time.Sleep(30 * time.Millisecond)
		for {
			select {
			case fn := <-jobs:
				fn()
			default:
				goto checked
			}
		}
	checked:
		mu.Lock()
		defer mu.Unlock()
		if len(*imported) != 1 || (*imported)[0] != playlistPath {
			t.Fatalf("imported=%v, want [%s]", *imported, playlistPath)
		}
		if len(*opened) != 1 || (*opened)[0] != "second.mp4" {
			t.Fatalf("opened=%v, want only [second.mp4]", *opened)
		}
	})

	t.Run("second_video_supersedes_pending_video", func(t *testing.T) {
		dir, _, video1Path, video2Path, a, jobs, _, opened, mu := setup(t)
		video1Started := make(chan struct{}, 1)
		releaseVideo1 := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseVideo1) }) })

		desktopLaunchFileStat = func(path string) (os.FileInfo, error) {
			if path == video1Path {
				select {
				case video1Started <- struct{}{}:
				default:
				}
				<-releaseVideo1
			}
			return os.Stat(path)
		}

		coord := newDesktopLaunchCoordinator(a, func() *mygo.Window { return nil }, nil)
		coord.markReadyAndDrain()

		coord.onSecondInstance([]string{video1Path}, dir)
		select {
		case <-video1Started:
		case <-time.After(3 * time.Second):
			t.Fatal("first video probe did not start")
		}
		gen1 := a.playbackIntentGen.Load()

		coord.onSecondInstance([]string{video2Path}, dir)
		if got := a.playbackIntentGen.Load(); got <= gen1 {
			t.Fatalf("second video did not advance playbackIntentGen: before=%d after=%d", gen1, got)
		}
		drainDispatchUntil(t, jobs, 3*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(*opened) == 1
		})

		releaseOnce.Do(func() { close(releaseVideo1) })
		time.Sleep(30 * time.Millisecond)
		for {
			select {
			case fn := <-jobs:
				fn()
			default:
				goto checked
			}
		}
	checked:
		mu.Lock()
		defer mu.Unlock()
		if len(*opened) != 1 || (*opened)[0] != "second.mp4" {
			t.Fatalf("opened=%v, want only [second.mp4]", *opened)
		}
	})

	t.Run("mixed_batch_video_opens_immediately_and_slow_playlist_does_not_raise_main", func(t *testing.T) {
		dir, playlistPath, video1Path, _, a, jobs, imported, opened, mu := setup(t)
		var mainFocused int
		openMain := func() *mygo.Window {
			mu.Lock()
			mainFocused++
			mu.Unlock()
			return nil
		}

		playlistStarted := make(chan struct{}, 1)
		releasePlaylist := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releasePlaylist) }) })
		desktopLaunchFileStat = func(path string) (os.FileInfo, error) {
			if path == playlistPath {
				select {
				case playlistStarted <- struct{}{}:
				default:
				}
				<-releasePlaylist
			}
			return os.Stat(path)
		}

		coord := newDesktopLaunchCoordinator(a, openMain, nil)
		coord.markReadyAndDrain()

		coord.onSecondInstance([]string{playlistPath, video1Path}, dir)
		select {
		case <-playlistStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("playlist probe did not start")
		}
		// Video MUST open immediately while the slow playlist probe is still blocked.
		drainDispatchUntil(t, jobs, 3*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(*opened) == 1
		})
		mu.Lock()
		if (*opened)[0] != "first.mp4" {
			mu.Unlock()
			t.Fatalf("opened=%v, want [first.mp4]", *opened)
		}
		mu.Unlock()

		// Releasing the slow playlist imports it WITHOUT raising/focusing Main over the player.
		releaseOnce.Do(func() { close(releasePlaylist) })
		drainDispatchUntil(t, jobs, 3*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(*imported) == 1
		})
		mu.Lock()
		defer mu.Unlock()
		if (*imported)[0] != playlistPath {
			t.Fatalf("imported=%v, want [%s]", *imported, playlistPath)
		}
		if mainFocused != 0 {
			t.Fatalf("openMainWindow called %d times after video already opened, want 0", mainFocused)
		}
	})

	t.Run("superseded_mixed_batch_playlist_imports_without_focusing_main", func(t *testing.T) {
		dir, playlistPath, video1Path, video2Path, a, jobs, imported, opened, mu := setup(t)
		var mainFocused int
		openMain := func() *mygo.Window {
			mu.Lock()
			mainFocused++
			mu.Unlock()
			return nil
		}

		playlistStarted := make(chan struct{}, 1)
		video1Started := make(chan struct{}, 1)
		releaseBatch1 := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseBatch1) }) })
		desktopLaunchFileStat = func(path string) (os.FileInfo, error) {
			switch path {
			case playlistPath:
				select {
				case playlistStarted <- struct{}{}:
				default:
				}
				<-releaseBatch1
			case video1Path:
				select {
				case video1Started <- struct{}{}:
				default:
				}
				<-releaseBatch1
			}
			return os.Stat(path)
		}

		coord := newDesktopLaunchCoordinator(a, openMain, nil)
		coord.markReadyAndDrain()

		coord.onSecondInstance([]string{playlistPath, video1Path}, dir)
		for _, ch := range []chan struct{}{playlistStarted, video1Started} {
			select {
			case <-ch:
			case <-time.After(3 * time.Second):
				t.Fatal("mixed batch probe did not start")
			}
		}

		// Newer video supersedes first.mp4 while batch 1's playlist probe is still blocked.
		coord.onSecondInstance([]string{video2Path}, dir)
		drainDispatchUntil(t, jobs, 3*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(*opened) == 1
		})

		// Release batch 1: playlist imports, first.mp4 stays dropped, Main receives NO focus request.
		releaseOnce.Do(func() { close(releaseBatch1) })
		drainDispatchUntil(t, jobs, 3*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(*imported) == 1
		})
		mu.Lock()
		defer mu.Unlock()
		if len(*opened) != 1 || (*opened)[0] != "second.mp4" {
			t.Fatalf("opened=%v, want [second.mp4]", *opened)
		}
		if mainFocused != 0 {
			t.Fatalf("openMainWindow called %d times on superseded mixed batch, want 0", mainFocused)
		}
	})

	t.Run("background_playlist_import_survives_main_window_opening_mid_parse", func(t *testing.T) {
		dir := t.TempDir()
		playlistPath := filepath.Join(dir, "live.m3u")
		if err := os.WriteFile(playlistPath, []byte("#EXTM3U\n#EXTINF:-1,CCTV-1\nhttps://example.test/cctv1.m3u8\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		a := newAppWithStore(st)
		jobs := make(chan func(), 32)
		var winGen atomic.Uint64
		a.setWindowHooks(windowHooks{
			dispatch:   func(fn func()) { jobs <- fn },
			mainWinGen: func() uint64 { return winGen.Load() },
		})

		// Start a real (unstubbed) background playlist import while Main is closed (openMainWindow == nil -> winGen == 0).
		if !a.openDesktopFile(playlistPath, nil) {
			t.Fatal("openDesktopFile(playlist, nil) returned false")
		}
		// Simulate the user opening Main before the background parse finishes, advancing mainWinGen.
		winGen.Add(1)

		drainDispatchUntil(t, jobs, 3*time.Second, func() bool {
			cfgs, err := st.ListConfigs()
			return err == nil && len(cfgs) == 1
		})
		cfgs, err := st.ListConfigs()
		if err != nil || len(cfgs) != 1 || cfgs[0].ChannelCount != 1 {
			t.Fatalf("imported configs = %+v, err=%v; want 1 config with 1 channel", cfgs, err)
		}
	})

	t.Run("mixed_batch_with_play_link_and_missing_video_does_not_raise_main", func(t *testing.T) {
		dir, playlistPath, _, _, a, jobs, imported, _, mu := setup(t)
		var mainFocused int
		openMain := func() *mygo.Window {
			mu.Lock()
			mainFocused++
			mu.Unlock()
			return nil
		}

		playlistStarted := make(chan struct{}, 1)
		releasePlaylist := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releasePlaylist) }) })
		desktopLaunchFileStat = func(path string) (os.FileInfo, error) {
			if path == playlistPath {
				select {
				case playlistStarted <- struct{}{}:
				default:
				}
				<-releasePlaylist
			}
			return os.Stat(path)
		}

		missingVideo := filepath.Join(dir, "missing.mp4")
		coord := newDesktopLaunchCoordinator(a, openMain, nil)
		coord.markReadyAndDrain()

		coord.onSecondInstance([]string{"kankan://play?url=https%3A%2F%2Fexample.test%2Flive.m3u8", missingVideo, playlistPath}, dir)
		select {
		case <-playlistStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("playlist probe did not start")
		}
		releaseOnce.Do(func() { close(releasePlaylist) })
		drainDispatchUntil(t, jobs, 3*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(*imported) == 1
		})
		mu.Lock()
		defer mu.Unlock()
		if mainFocused != 0 {
			t.Fatalf("openMainWindow called %d times after play deep link started, want 0", mainFocused)
		}
	})
}
