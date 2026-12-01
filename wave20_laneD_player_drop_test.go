package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo"

	"binggantv/internal/epg"
	"binggantv/internal/model"
	"binggantv/internal/player"
)

func TestWave20LaneDCatchupAdvancePreservesDIYPDay(t *testing.T) {
	now := time.Now()
	day := playerEPGDayFromKey(now.AddDate(0, 0, -1).Format(time.DateOnly))
	dayKey, todayKey := day.Format(time.DateOnly), now.Format(time.DateOnly)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("date") == dayKey {
			fmt.Fprint(w, `{"epg_data":[{"start":"09:00","end":"10:00","title":"First archive"},{"start":"10:00","end":"11:00","title":"Next archive"}]}`)
			return
		}
		fmt.Fprint(w, `{"epg_data":[{"start":"09:00","end":"10:00","title":"Today's guide"}]}`)
	}))
	defer server.Close()

	a := &app{disableVideoOpen: true, enableAutoProbes: true, epgMgr: epg.NewManager("", time.Hour)}
	a.settings.enableEPG = true
	a.settings.epgDefaultURL = server.URL + "/diyp"
	a.player.channel = model.Channel{
		model.KeyName:          "News",
		model.KeyURL:           "https://example.test/live",
		model.KeyCatchup:       "default",
		model.KeyCatchupSource: "https://example.test/archive?start={utc}&end={utcend}",
	}
	queued := make(chan func(), 1)
	a.dispatchFn = func(fn func()) { queued <- fn }
	applyEPG := func() {
		t.Helper()
		select {
		case fn := <-queued:
			fn()
		case <-time.After(5 * time.Second):
			t.Fatal("EPG lookup did not deliver its result")
		}
	}

	a.selectPlayerEPGDay(dayKey, todayKey, false, true)
	applyEPG()
	pastGuide := a.player.epgResult
	if pastGuide == nil || !pastGuide.UsedDIYP || len(pastGuide.Programs) != 2 {
		t.Fatalf("historical DIYP guide = %+v", pastGuide)
	}
	first, next := pastGuide.Programs[0], pastGuide.Programs[1]
	a.player.lookback = &player.LookBackSession{
		ProgramTitle: first.Title,
		ProgramStart: first.Start,
		ProgramEnd:   first.Stop,
		FollowingPrograms: []player.LookBackProgram{
			{Title: next.Title, Start: next.Start, End: next.Stop},
		},
	}

	a.handleCatchupPlaybackEnded()
	if lb := a.player.lookback; lb == nil || lb.ProgramTitle != next.Title || !lb.ProgramStart.Equal(next.Start) {
		t.Fatalf("catchup did not advance to %q: %+v", next.Title, lb)
	}
	applyEPG()
	ex := a.playerExtra()
	if live := ex.liveEPGResult; live == nil || len(live.Programs) != 1 || live.Programs[0].Title != "Today's guide" {
		t.Fatalf("live guide did not refresh on catchup advance: %+v", live)
	}
	if !ex.epgSelectedDate.Equal(day) || ex.epgFetchedDay != dayKey || a.player.epgSelectedDay != dayKey || a.player.epgResult != pastGuide {
		t.Fatalf("catchup advance replaced the selected historical guide: selected date=%v, selected day=%q, fetched day=%q, guide=%+v",
			ex.epgSelectedDate, a.player.epgSelectedDay, ex.epgFetchedDay, a.player.epgResult)
	}
}

var wave20DropHandlers = []struct {
	name  string
	scope windowScope
	drop  func(*windowManager, *mygo.FileDropEvent)
}{
	{"main", winScopeMain, func(m *windowManager, e *mygo.FileDropEvent) { m.handleMainWindowFileDrop(e, 1) }},
	{"player", winScopePlayer, (*windowManager).handlePlayerWindowFileDrop},
	{"quick play", winScopeQuick, (*windowManager).handleQuickPlayWindowFileDrop},
}

func TestWave20LaneDFileDropIgnoresShutdown(t *testing.T) {
	oldPlaylist, oldVideo := droppedPlaylistImporter, droppedLocalVideoOpener
	oldSubtitle, oldMain := droppedSubtitleLoader, droppedMainWindowOpener
	t.Cleanup(func() {
		droppedPlaylistImporter, droppedLocalVideoOpener = oldPlaylist, oldVideo
		droppedSubtitleLoader, droppedMainWindowOpener = oldSubtitle, oldMain
	})

	for _, tc := range wave20DropHandlers {
		t.Run(tc.name, func(t *testing.T) {
			droppedPlaylistImporter = func(*app, string, uint64) { t.Error("imported a playlist during shutdown") }
			droppedLocalVideoOpener = func(*app, model.Channel, []model.Channel, int) { t.Error("opened a video during shutdown") }
			droppedSubtitleLoader = func(*app, string, uint64) { t.Error("loaded a subtitle during shutdown") }
			droppedMainWindowOpener = func(*windowManager) { t.Error("opened the main window during shutdown") }
			a := &app{}
			a.player.sessionActive = true
			a.player.channel = model.Channel{model.KeyURL: "https://example.test/live"}
			a.markShuttingDown()
			m := &windowManager{app: a}
			for _, path := range []string{"channels.m3u", "movie.mp4", "captions.srt"} {
				tc.drop(m, &mygo.FileDropEvent{Paths: []string{path}})
			}
			if len(m.dropCancel) != 0 {
				t.Fatal("created drop work during shutdown")
			}
		})
	}
}

func TestWave20LaneDFileDropRejectsNetworkPaths(t *testing.T) {
	local := filepath.Join(t.TempDir(), "local.mp4")
	paths := []string{
		`\\offline.example.test\share\movie.mp4`,
		"//offline.example.test/share/channels.m3u",
		`\\?\UNC\offline.example.test\share\captions.srt`,
		local,
	}
	statCalls := 0
	files := filterDroppedFiles(t.Context(), paths, func(path string) (os.FileInfo, error) {
		statCalls++
		if path != local {
			t.Errorf("drop filtering tried to stat %q", path)
		}
		return nil, os.ErrNotExist
	})
	if statCalls != 1 {
		t.Errorf("stat calls = %d, want one local path", statCalls)
	}
	if len(files) != 1 || files[0].path != local {
		t.Fatalf("filtered drop = %+v, want only %q", files, local)
	}
}

func TestWave20LaneDFileDropFiltersBeforeScopedDispatch(t *testing.T) {
	for _, tc := range wave20DropHandlers {
		t.Run(tc.name, func(t *testing.T) {
			for _, shutdown := range []bool{false, true} {
				name := "routes files"
				if shutdown {
					name = "ignores queued drop during shutdown"
				}
				t.Run(name, func(t *testing.T) {
					testWave20ScopedDrop(t, tc.scope, tc.drop, shutdown)
				})
			}
		})
	}
}

func testWave20ScopedDrop(t *testing.T, scope windowScope, drop func(*windowManager, *mygo.FileDropEvent), shutdown bool) {
	t.Helper()
	dir := t.TempDir()
	video := filepath.Join(dir, "movie.mp4")
	directory := filepath.Join(dir, "directory.mp4")
	for _, path := range []string{video, directory} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	oldVideo := droppedLocalVideoOpener
	t.Cleanup(func() { droppedLocalVideoOpener = oldVideo })
	var videos []model.Channel
	droppedLocalVideoOpener = func(_ *app, _ model.Channel, list []model.Channel, _ int) {
		videos = append(videos, list...)
	}

	type completion struct {
		scope windowScope
		fn    func()
	}
	queued := make(chan completion, 2)
	a := &app{}
	a.dispatchFn = func(fn func()) { queued <- completion{winScopeAll, fn} }
	a.dispatchScopedFn = func(scope windowScope, fn func()) { queued <- completion{scope, fn} }
	m := &windowManager{app: a}

	// Hold all metadata workers. The window handler must return while the
	// dropped path is still a directory, then the worker must see the file.
	for range cap(fileMetadataSlots) {
		fileMetadataSlots <- struct{}{}
	}
	release := sync.OnceFunc(func() {
		for range cap(fileMetadataSlots) {
			<-fileMetadataSlots
		}
	})
	defer release()
	event := &mygo.FileDropEvent{Paths: []string{video, directory}}
	drop(m, event)
	if len(videos) != 0 || len(queued) != 0 {
		t.Fatal("drop completed while metadata workers were occupied")
	}
	event.Paths[0] = filepath.Join(dir, "reused-event.mp4")
	if err := os.Remove(video); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(video, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	release()

	select {
	case job := <-queued:
		if job.scope != scope {
			t.Fatalf("drop completion scope = %v, want %v", job.scope, scope)
		}
		if shutdown {
			a.markShuttingDown()
		}
		job.fn()
	case <-time.After(5 * time.Second):
		t.Fatal("filtered drop did not dispatch a completion")
	}
	if shutdown {
		if len(videos) != 0 {
			t.Fatalf("queued drop opened videos during shutdown: %v", videos)
		}
	} else if len(videos) != 1 || videos[0].URL() != filePathToURL(video) {
		t.Fatalf("drop opened %v, want only %q", videos, video)
	}
}

func TestWave20LaneDSubtitleDropKeepsOriginalRequest(t *testing.T) {
	oldSubtitle := droppedSubtitleLoader
	t.Cleanup(func() { droppedSubtitleLoader = oldSubtitle })
	for _, tc := range []struct {
		name     string
		switchTo uint64
		wantReq  uint64
	}{
		{"same playback", 1, 1},
		{"new playback", 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subtitle := filepath.Join(t.TempDir(), "captions.srt")
			var loadedReq uint64
			droppedSubtitleLoader = func(_ *app, _ string, req uint64) { loadedReq = req }
			queued := make(chan func(), 1)
			a := &app{dispatchFn: func(fn func()) { queued <- fn }}
			a.player.sessionActive = true
			a.player.channel = model.Channel{model.KeyURL: "https://example.test/live"}
			a.player.loadReqID = 1
			m := &windowManager{app: a}
			m.handlePlayerWindowFileDrop(&mygo.FileDropEvent{Paths: []string{subtitle}})
			select {
			case fn := <-queued:
				a.player.loadReqID = tc.switchTo
				fn()
			case <-time.After(5 * time.Second):
				t.Fatal("subtitle drop did not dispatch a completion")
			}
			if loadedReq != tc.wantReq {
				t.Fatalf("subtitle loaded into request %d, want %d (zero means skipped)", loadedReq, tc.wantReq)
			}
		})
	}
}
