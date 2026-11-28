package main

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/epg"
	"kankan/internal/model"
)

func TestRound38MigratesLegacyShiftProgressAcrossWallClockSeconds(t *testing.T) {
	const checkpoint = 35 * time.Second
	start := time.Unix(1795860000, 0)
	prog := epg.Programme{Title: "demo-a", Start: start, Stop: start.Add(time.Hour)}
	now := time.Now()
	params := "utc=" + strconv.FormatInt(start.Unix(), 10) + "&lutc="
	for _, tc := range []struct {
		name, live, legacy, suffix string
	}{
		{"no query", "/demo-a.ts", "/demo-a.ts?" + params, ""},
		{"literal query and fragment", "/demo-a.ts?demo_b=%25#demo-c",
			"/demo-a.ts?demo_b=%25&" + params, "#demo-c"},
		{"parameters from old fragment builder", "/demo-a.ts#demo-c?ignored=1",
			"/demo-a.ts#demo-c?ignored=1&" + params, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const origin = "http://127.0.0.1"
			a := &app{store: openMemoryStore(t), disableVideoOpen: true}
			t.Cleanup(a.closePlayerSession)
			a.settings.recordPlaybackProgress = true
			ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: origin + tc.live, model.KeyCatchup: "shift"}
			prefix := "catchup:" + origin + tc.legacy
			legacyID := func(secondsAgo int64) string {
				return prefix + strconv.FormatInt(now.Unix()-secondsAgo, 10) + tc.suffix
			}
			seed := func(id, kind string, position time.Duration, updated time.Time) {
				t.Helper()
				if err := a.store.SavePlaybackProgress(model.PlaybackProgress{
					ID: id, Kind: kind, PositionSec: position.Seconds(),
					DurationSec: round36Duration.Seconds(), UpdatedAt: updated,
				}); err != nil {
					t.Fatal(err)
				}
			}
			seed(legacyID(10), "catchup", checkpoint, now.Add(-time.Second))
			seed(legacyID(5), "catchup", 20*time.Second, now.Add(-2*time.Second))
			seed(legacyID(4), "network", 90*time.Second, now)
			untouched := []string{legacyID(4), prefix + tc.suffix, prefix + "１２" + tc.suffix,
				prefix + "123&demo-b=1" + tc.suffix, prefix + "123#demo-d",
				strings.Replace(legacyID(10), "utc=1795860000", "utc=1795860001", 1)}
			if strings.Contains(prefix, "demo_b=%25") {
				untouched = append(untouched, strings.Replace(legacyID(10), "demo_b=%25", "demoXb=demo25", 1))
			}
			for _, id := range untouched[1:] {
				seed(id, "catchup", 95*time.Second, now)
			}

			a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
			a.startCatchupPlayback(prog)
			lb := a.player.lookback
			if lb == nil || lb.ProgressID == "" || "catchup:"+lb.CatchupURL == legacyID(10) {
				t.Fatalf("invalid migration fixture: %+v", lb)
			}
			round36AssertAttachedResume(t, a, lb.CatchupURL, checkpoint)
			if saved, ok, err := a.store.GetPlaybackProgress(lb.ProgressID); err != nil || !ok || saved.PositionSec != 35 {
				t.Fatalf("stable checkpoint = %+v, present=%t, error=%v", saved, ok, err)
			}
			for _, id := range []string{legacyID(10), legacyID(5)} {
				if _, ok, err := a.store.GetPlaybackProgress(id); err != nil || ok {
					t.Errorf("legacy ID %q remains: present=%t, error=%v", id, ok, err)
				}
			}
			for _, id := range untouched {
				if _, ok, err := a.store.GetPlaybackProgress(id); err != nil || !ok {
					t.Errorf("unrelated ID %q was removed: present=%t, error=%v", id, ok, err)
				}
			}
		})
	}
}

func TestRound38ClosingBeforeResumePreservesCheckpointAtAnyPosition(t *testing.T) {
	a := &app{store: openMemoryStore(t), disableVideoOpen: true}
	t.Cleanup(a.closePlayerSession)
	a.settings.recordPlaybackProgress = true
	a.settings.clearVideoOnSwitch = true
	ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: filePathToURL(filepath.Join(t.TempDir(), "demo-a.mp4"))}
	open := func() { a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0) }
	open()
	id, kind := a.currentPlaybackProgressID()
	const checkpoint = 35 * time.Second
	round36SaveCheckpoint(t, a, id, kind, checkpoint)
	a.closePlayerSession()

	for _, pos := range []time.Duration{0, 2250 * time.Millisecond, 5 * time.Second} {
		open()
		round36AssertResume(t, a, checkpoint)
		round35AttachVideo(t, a, ch.URL())
		vp := a.player.video
		vp.Pause()
		vp.Seek(pos) // Move the decoder before any view frame or app seek.
		if !vp.Ready() || a.player.appliedResume || a.player.pendingSeek != nil || a.currentPlayerPosition() != pos {
			t.Fatalf("could not set decoder position to %v without applying resume", pos)
		}
		a.closePlayerSession()
	}

	open()
	round36AssertAttachedResume(t, a, ch.URL(), checkpoint)
	a.player.video.Seek(45 * time.Second)
	a.closePlayerSession()
	open()
	round36AssertResume(t, a, 45*time.Second)

	round35AttachVideo(t, a, ch.URL())
	a.player.video.Pause()
	a.seekPlayerTo(0, round36Duration)
	a.closePlayerSession()
	open()
	round36AssertResume(t, a, 0)
}

func TestRound38ResumeTooCloseToEndAllowsSavingAndDeletion(t *testing.T) {
	for _, pos := range []time.Duration{8 * time.Second, time.Second} {
		t.Run(pos.String(), func(t *testing.T) {
			a := &app{store: openMemoryStore(t), disableVideoOpen: true}
			t.Cleanup(a.closePlayerSession)
			a.settings.recordPlaybackProgress = true
			ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: filePathToURL(filepath.Join(t.TempDir(), "demo-a.mp4"))}
			open := func() { a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0) }
			open()
			id, kind := a.currentPlaybackProgressID()
			const checkpoint = round36Duration - 5*time.Second
			if err := a.store.SavePlaybackProgress(model.PlaybackProgress{
				ID: id, Kind: kind, PositionSec: checkpoint.Seconds(), DurationSec: (3 * time.Minute).Seconds(),
			}); err != nil {
				t.Fatal(err)
			}
			a.closePlayerSession()
			open()
			round36AssertResume(t, a, checkpoint)
			round35AttachVideo(t, a, ch.URL())
			a.player.video.Pause()
			a.player.video.Seek(pos)
			view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)
			view.Frame()
			view.Frame()
			if !a.player.appliedResume || a.player.pendingSeek != nil || a.currentPlayerPosition() != pos {
				t.Fatalf("near-end checkpoint altered position %v or did not release the save guard", pos)
			}
			a.closePlayerSession()
			open()
			if pos <= 2*time.Second {
				pos = 0
			}
			round36AssertResume(t, a, pos)
		})
	}
}
