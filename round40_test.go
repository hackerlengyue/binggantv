package main

import (
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/model"
)

func TestRound40StoppingDLNAReceiverPreservesOrdinaryBookmark(t *testing.T) {
	const media = "http://127.0.0.1/demo-a.mp4"
	const bookmark = 35 * time.Second
	for _, tc := range []struct {
		name string
		seek time.Duration
	}{
		{"periodic save and pause", 20 * time.Second},
		{"close near the beginning", time.Second},
		{"restart before closing", 20 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, control, work := round26Receiver(t)
			a.store = openMemoryStore(t)
			a.settings.recordPlaybackProgress = true
			a.settings.clearVideoOnSwitch = true
			ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: media}
			openOrdinary := func() { a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0) }

			openOrdinary()
			round35AttachVideo(t, a, media)
			a.seekPlayerTo(bookmark, round36Duration)
			a.setPlayerPlaying(false)
			id, _ := a.currentPlaybackProgressID()
			saved, exists, err := a.store.GetPlaybackProgress(id)
			if err != nil || !exists || saved.PositionSec != bookmark.Seconds() {
				t.Fatalf("ordinary bookmark = %+v, present=%t, error=%v", saved, exists, err)
			}
			a.closePlayerSession()
			saved, exists, err = a.store.GetPlaybackProgress(id)
			if err != nil || !exists || saved.PositionSec != bookmark.Seconds() {
				t.Fatalf("saved bookmark = %+v, present=%t, error=%v", saved, exists, err)
			}
			assertBookmark := func() {
				t.Helper()
				got, exists, err := a.store.GetPlaybackProgress(id)
				if err != nil || !exists || got.PositionSec != saved.PositionSec || !got.UpdatedAt.Equal(saved.UpdatedAt) {
					t.Fatalf("ordinary bookmark = %+v, present=%t, error=%v, want %+v", got, exists, err, saved)
				}
			}

			client := dlna.NewClient(nil)
			ctx := t.Context()
			round35RunSOAP(t, work, client.SetAVTransportURI(ctx, control, media, "demo-a"))
			round35RunSOAP(t, work, client.Play(ctx, control))
			round35AttachVideo(t, a, media)
			round36AssertResume(t, a, 0)
			round35RunSOAP(t, work, client.Seek(ctx, control, tc.seek))
			vp := a.player.video
			if got := vp.Position(); got != tc.seek {
				t.Fatalf("decoder seek position = %s, want %s", got, tc.seek)
			}

			a.stopDLNAReceiver() // Same action as disabling reception in Settings.
			if a.dlnaRecvRunning || a.player.isDLNAReceived || a.player.video != vp || !a.hasCurrentAttachedVideo() {
				t.Fatal("disabling reception should leave the received decoder attached")
			}
			switch tc.name {
			case "periodic save and pause":
				a.player.lastSavedProgAt = time.Time{}
				view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)
				view.Frame()
				if a.player.lastSavedProgAt.IsZero() {
					t.Fatal("player view did not exercise periodic playback progress saving")
				}
				assertBookmark()
				a.togglePlayerPlayPause()
				if a.player.playing {
					t.Fatal("player did not pause")
				}
				assertBookmark()
			case "restart before closing":
				a.restartPlayerPlayback()
				round36AssertResume(t, a, 0)
				assertBookmark()
			}
			a.closePlayerSession()
			assertBookmark()

			openOrdinary()
			round36AssertAttachedResume(t, a, media, bookmark)
		})
	}
}
