package main

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/browser"
	"binggantv/internal/dlna"
	"binggantv/internal/store"
)

func TestWave16LaneCCastMuteLightMode(t *testing.T) {
	a := &app{dlnaCtrl: dlna.NewController(nil)}
	t.Cleanup(a.dlnaCtrl.Close)
	a.settings.language = "English"
	a.player.dlnaStatus.State = dlna.CastCasting
	tt := ui.NewTester(func(c *ui.Context) {
		applyAPTVTheme(c, false, "浅色")
		c.Root().Background(lobeTokens(c).BgContainer)
		ui.Column(c).Fill().Children(func() {
			a.renderPlayerDLNABody(c, false, 0, true)
		})
	}, 660, 480)

	mute, ok := tt.AccessByRole(ui.RoleButton, "Mute")
	if !ok || mute.Disabled {
		t.Fatalf("mute button is unavailable: %+v", mute)
	}
	bounds := mute.Bounds
	frame := tt.Image()
	dark, light := false, false
	for y := int(bounds.Y + 4); y < int(bounds.Y+bounds.H-4); y++ {
		for x := int(bounds.X + 5); x < int(bounds.X+bounds.W-5); x++ {
			pixel := frame.RGBAAt(x, y)
			luma := (299*int(pixel.R) + 587*int(pixel.G) + 114*int(pixel.B)) / 1000
			dark = dark || luma < 100
			light = light || luma > 220
		}
	}
	if !dark || !light {
		t.Error("light-mode mute label should paint dark text on a light button")
	}
	if err := tt.Click("Mute"); err != nil {
		t.Fatal(err)
	}
	if !a.player.dlnaMuted || !tt.HasText("Unmute") {
		t.Fatal("clicking the enabled control did not mute the cast")
	}
	if err := tt.Click("Unmute"); err != nil || a.player.dlnaMuted {
		t.Fatalf("clicking Unmute left muted=%t, error=%v", a.player.dlnaMuted, err)
	}

	x, y := bounds.X+bounds.W/2, bounds.Y+bounds.H/2
	tt.Press(x, y)
	// The prior frame accepted the press, but cast transport is no longer ready.
	a.player.dlnaStatus.State = dlna.CastConnecting
	tt.Release(x, y)
	if a.player.dlnaMuted {
		t.Fatal("releasing a click as the cast became unavailable muted it")
	}
	mute, ok = tt.AccessByRole(ui.RoleButton, "Mute")
	if !ok || !mute.Disabled {
		t.Fatalf("mute button should be disabled while connecting: %+v", mute)
	}
	tt.ClickAt(x, y)
	if a.player.dlnaMuted {
		t.Fatal("clicking the disabled mute button changed state")
	}
}

func TestWave16LaneCDisabledCinemaPillCursor(t *testing.T) {
	disabled := false
	tt := ui.NewTester(func(c *ui.Context) {
		playerCinemaBluePill(c.Key("pill"), "Cinema action", false, disabled)
	}, 200, 80)
	pill, ok := tt.AccessByRole(ui.RoleButton, "Cinema action")
	if !ok {
		t.Fatal("cinema pill did not render")
	}
	x, y := pill.Bounds.X+pill.Bounds.W/2, pill.Bounds.Y+pill.Bounds.H/2
	tt.Move(x, y)
	if got := tt.Cursor(); got != ui.CursorPointer {
		t.Fatalf("enabled cinema pill cursor = %v, want pointer", got)
	}
	disabled = true
	tt.Frame()
	tt.Move(x+1, y)
	if got := tt.Cursor(); got != ui.CursorDefault {
		t.Fatalf("disabled cinema pill cursor = %v, want default", got)
	}
}

func TestWave16LaneCHistoryWriteWaitsForRestore(t *testing.T) {
	for _, tc := range []struct {
		name    string
		restore bool
	}{
		{name: "current epoch"},
		{name: "stale epoch", restore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openMemoryStore(t)
			a := &app{store: st}
			const persisted = `[{"id":"backup","url":"https://example.test/backup.m3u8"}]`
			if err := st.SetSetting(kvKeyQuickPlayHist, persisted); err != nil {
				t.Fatal(err)
			}
			backup, err := st.ExportBackup()
			if err != nil {
				t.Fatal(err)
			}
			next := []quickPlayRecord{{ID: "queued", URL: "https://example.test/queued.m3u8"}}
			nextJSON, err := json.Marshal(next)
			if err != nil {
				t.Fatal(err)
			}
			want := string(nextJSON)
			func() {
				a.storeRestoreMu.Lock()
				defer a.storeRestoreMu.Unlock()
				if err := a.queueQuickPlayHistory(kvKeyQuickPlayHist, next, ""); err != nil {
					t.Fatal(err)
				}
				select {
				case <-wave16LaneCStoreWritesDone(a):
					t.Error("history write completed while restore held the write lock")
				case <-time.After(30 * time.Millisecond):
				}
				if tc.restore {
					if _, err := st.ImportBackup(backup, store.BackupRestoreReplace); err != nil {
						t.Fatal(err)
					}
					a.storeEpoch.Add(1)
					want = persisted
				}
			}()
			wave16LaneCReceive(t, wave16LaneCStoreWritesDone(a))
			if got, found, err := st.GetSetting(kvKeyQuickPlayHist); err != nil || !found || got != want {
				t.Fatalf("history = %q, found = %t, err = %v, want %q", got, found, err, want)
			}
		})
	}
}

func TestWave16LaneCHistoryWriteFailureReconciles(t *testing.T) {
	a, jobs := wave16LaneCFailingHistoryStore(t)
	network := []quickPlayRecord{{ID: "saved", URL: "https://example.test/saved.m3u8"}}
	local := []localVideoRecord{{Name: "Saved", Path: filepath.Join(t.TempDir(), "saved.mp4"), LastPlaybackPosition: 12}}
	wave16LaneCSetHistory(t, a.store, kvKeyQuickPlayHist, network)
	wave16LaneCSetHistory(t, a.store, kvKeyLocalVideoHist, local)

	a.quickPlayHistory = []quickPlayRecord{{ID: "reject-me", URL: "https://example.test/unsaved.m3u8"}}
	a.localVideoHistory = []localVideoRecord{{Name: "reject-me", Path: local[0].Path, LastPlaybackPosition: 20}}
	if err := a.saveQuickPlayHistory("History write failed: "); err != nil {
		t.Fatal(err)
	}
	if err := a.saveLocalVideoHistory(""); err != nil {
		t.Fatal(err)
	}
	wave16LaneCReceive(t, wave16LaneCStoreWritesDone(a))
	if got := len(jobs); got != 2 {
		t.Fatalf("failed writes queued %d history reloads, want 2", got)
	}
	(<-jobs)()
	(<-jobs)()
	if !slices.Equal(a.quickPlayHistory, network) || !slices.Equal(a.localVideoHistory, local) {
		t.Fatalf("reconciled history = %v / %v, want %v / %v", a.quickPlayHistory, a.localVideoHistory, network, local)
	}
}

func TestWave16LaneCHistoryFailureDoesNotReplaceNewerState(t *testing.T) {
	for _, source := range []string{"newer write", "restored epoch"} {
		t.Run(source, func(t *testing.T) {
			a, jobs := wave16LaneCFailingHistoryStore(t)
			saved := []quickPlayRecord{{ID: "saved", URL: "https://example.test/saved.m3u8"}}
			newer := []quickPlayRecord{{ID: "newer", URL: "https://example.test/newer.m3u8"}}
			wave16LaneCSetHistory(t, a.store, kvKeyQuickPlayHist, saved)
			a.quickPlayHistory = []quickPlayRecord{{ID: "reject-me", URL: "https://example.test/unsaved.m3u8"}}
			if err := a.saveQuickPlayHistory("History write failed: "); err != nil {
				t.Fatal(err)
			}
			reconcile := wave16LaneCReceive(t, jobs)
			a.quickPlayHistory = newer
			if source == "newer write" {
				if err := a.saveQuickPlayHistory(""); err != nil {
					t.Fatal(err)
				}
			} else {
				a.storeRestoreMu.Lock()
				a.storeEpoch.Add(1)
				a.storeRestoreMu.Unlock()
			}
			wave16LaneCReceive(t, wave16LaneCStoreWritesDone(a))
			reconcile()
			if !slices.Equal(a.quickPlayHistory, newer) {
				t.Fatalf("obsolete completion replaced %s: got %v, want %v", source, a.quickPlayHistory, newer)
			}
		})
	}
}

func wave16LaneCFailingHistoryStore(t *testing.T) (*app, <-chan func()) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "history.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TRIGGER fail_history_write BEFORE INSERT ON kv_settings
		WHEN NEW.v LIKE '%reject-me%'
		BEGIN SELECT RAISE(ABORT, 'history write rejected by test'); END;
	`); err != nil {
		t.Fatal(err)
	}
	a := &app{store: st}
	t.Cleanup(func() { a.storeWriteWG.Wait() })
	jobs := make(chan func(), 4)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	return a, jobs
}

func wave16LaneCSetHistory(t *testing.T, st *store.Store, key string, history any) {
	t.Helper()
	data, err := json.Marshal(history)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(key, string(data)); err != nil {
		t.Fatal(err)
	}
}

func wave16LaneCStoreWritesDone(a *app) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		a.storeWriteWG.Wait()
		close(done)
	}()
	return done
}

func wave16LaneCReceive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the history worker")
		var zero T
		return zero
	}
}

func TestWave16LaneCSnifferRowsWithSharedURL(t *testing.T) {
	a := &app{}
	tab := newBrowserTab()
	const sharedURL = "https://example.test/shared.m3u8"
	tab.collector.Add(browser.SniffedStream{URL: sharedURL, Kind: browser.StreamPrimary, Format: "hls"})
	tab.collector.Add(browser.SniffedStream{URL: "https://example.test/backup.mp4", Kind: browser.StreamBackup, Format: "mp4"})
	st := &browserWindowState{snifferFilter: "all"}
	cards := tab.snifferDrawerEntries(st.snifferFilter)
	if len(cards) != 2 {
		t.Fatalf("drawer fixture has %d cards, want 2", len(cards))
	}
	// The collector currently merges duplicate URLs, so give the drawer a
	// cached snapshot of two distinct capture kinds sharing the same URL.
	seen := make(map[string]int)
	for i := range cards {
		cards[i].stream.URL = sharedURL
		cards[i].key = "bw-stream-" + browserStreamCardKey(cards[i].stream, seen)
	}
	tt := ui.NewTester(func(c *ui.Context) {
		ui.Row(c).Fill().Children(func() {
			a.renderBrowserSnifferDrawer(c, st, tab, lobeTokens(c), func(s string) string { return s })
		})
	}, 440, 560)
	rows := 0
	for _, node := range tt.AccessAll() {
		if node.Role == ui.RoleListItem && !node.Offscreen {
			rows++
		}
	}
	if rows != 2 || !tt.HasText("HLS") || !tt.HasText("MP4") {
		t.Fatalf("expected both capture rows, got %d rows and texts %v", rows, tt.Texts())
	}
}

func TestWave16LaneCHomeAllBookmarksClosesSniffer(t *testing.T) {
	a := &app{}
	tab := newBrowserTab()
	st := &browserWindowState{}
	st.setShowSniffer(true)
	tt := ui.NewTester(func(c *ui.Context) {
		a.renderBrowserHome(c, st, tab, lobeTokens(c), func(s string) string { return s })
	}, 1060, 780)
	if err := tt.Click("全部"); err != nil {
		t.Fatal(err)
	}
	if !st.showBookmarks || st.showSniffer || st.snifferDrawerOpen.Load() {
		t.Fatalf("after opening bookmarks: bookmarks=%t sniffer=%t poller=%t",
			st.showBookmarks, st.showSniffer, st.snifferDrawerOpen.Load())
	}
}
