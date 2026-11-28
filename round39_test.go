package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/dlna"
	"kankan/internal/epg"
	"kankan/internal/model"
)

func TestRound39StalkerExportIsolatesSessions(t *testing.T) {
	for _, tc := range []struct {
		name            string
		tokens, headers [2]string
		handshakes      int32
	}{
		{"different tokens and headers", [2]string{"demo-a", "demo-b"}, [2]string{"sample-header-a", "sample-header-b"}, 0},
		{"different tokens only", [2]string{"demo-a", "demo-b"}, [2]string{"sample-header", "sample-header"}, 0},
		{"different handshake headers", [2]string{}, [2]string{"sample-header-a", "sample-header-b"}, 2},
		{"equivalent header names", [2]string{}, [2]string{"sample-header", "sample-header"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var handshakes, links atomic.Int32
			var channels []model.Channel
			var configIDs []string
			a := &app{}
			portal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				header := r.Header.Get("X-Demo")
				if r.Header.Get("X-Sample") != "sample-header" {
					t.Errorf("missing secondary header for %s", q.Get("action"))
				}
				switch q.Get("action") {
				case "handshake":
					handshakes.Add(1)
					_, _ = fmt.Fprintf(w, `{"js":{"token":%q}}`, header)
				case "get_profile":
					_, _ = fmt.Fprintf(w, `{"js":{"token":%q}}`, header)
				case "create_link":
					links.Add(1)
					cmd, token := q.Get("cmd"), q.Get("token")
					i := 0
					if strings.HasPrefix(cmd, "demo-b-") {
						i = 1
					}
					wantToken := tc.tokens[i]
					if wantToken == "" {
						wantToken = tc.headers[i]
					}
					if token != wantToken || r.Header.Get("Authorization") != "Bearer "+wantToken || header != tc.headers[i] {
						t.Errorf("create_link for %s sent token=%q authorization=%q X-Demo=%q", cmd, token, r.Header.Get("Authorization"), header)
					}
					_, _ = fmt.Fprintf(w, `{"js":{"cmd":"ffmpeg http://127.0.0.1/%s/%s/%s.ts"}}`, token, header, cmd)
				default:
					http.NotFound(w, r)
				}
			}))
			defer portal.Close()

			for i, id := range []string{"demo-a", "demo-b"} {
				headerName := []string{"X-Demo", "x-demo"}[i]
				a.configs = append(a.configs, &model.Config{
					ID: id, Type: model.ConfigTypeStalker, RemoteURL: portal.URL + "/portal.php", Password: "02:00:00:00:00:01",
					MetaData: map[string]string{"endpoint": portal.URL + "/portal.php", "token": tc.tokens[i]},
					Headers:  map[string]string{headerName: tc.headers[i], "X-Sample": "sample-header"},
				})
				for j := 1; j <= 2; j++ {
					cmd := id + "-" + strconv.Itoa(j)
					channels = append(channels, model.Channel{model.KeyName: cmd, model.KeyStalkerCmd: cmd})
					configIDs = append(configIDs, id)
				}
			}
			m3u, exported, skipped, err := a.buildExportM3U(t.Context(), nil, channels, configIDs, nil)
			if err != nil || exported != len(channels) || skipped != 0 {
				t.Fatalf("exported=%d skipped=%d error=%v\n%s", exported, skipped, err, m3u)
			}
			for i, ch := range channels {
				token := tc.tokens[i/2]
				if token == "" {
					token = tc.headers[i/2]
				}
				want := "http://127.0.0.1/" + token + "/" + tc.headers[i/2] + "/" + ch.Name() + ".ts"
				if !strings.Contains(m3u, ","+ch.Name()+"\n"+want+"\n") {
					t.Errorf("channel %s did not export %q\n%s", ch.Name(), want, m3u)
				}
			}
			if links.Load() != int32(len(channels)) || handshakes.Load() != tc.handshakes {
				t.Errorf("create_link requests=%d handshakes=%d, want %d and %d", links.Load(), handshakes.Load(), len(channels), tc.handshakes)
			}
		})
	}
}

func TestRound39OnlyShiftMigratesOtherLegacyURLs(t *testing.T) {
	const live = "http://127.0.0.1/demo-a.ts"
	const checkpoint = 35 * time.Second
	start := time.Unix(1795860000, 0)
	prog := epg.Programme{Title: "demo-a", Start: start, Stop: start.Add(time.Hour)}
	base := "catchup:" + live + "?utc=" + strconv.FormatInt(start.Unix(), 10) + "&lutc="
	for _, tc := range []struct {
		name, mode, template string
		isShift              bool
	}{
		{"append", "append", "?utc={utc}&lutc=2", false},
		{"default", "default", live + "?utc={utc}&lutc=2", false},
		{"shift with explicit template", "shift", live + "?utc={utc}&lutc=2", false},
		{"generated shift", "shift", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &app{store: openMemoryStore(t), disableVideoOpen: true}
			t.Cleanup(a.closePlayerSession)
			a.settings.recordPlaybackProgress = true
			ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: live, model.KeyCatchup: tc.mode, model.KeyCatchupSource: tc.template}
			otherID := base + "1"
			round36SaveCheckpoint(t, a, otherID, "catchup", checkpoint)
			a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
			a.startCatchupPlayback(prog)
			lb := a.player.lookback
			if lb == nil || lb.IsShift != tc.isShift {
				t.Fatalf("lookback = %+v, want IsShift=%t", lb, tc.isShift)
			}
			saved, exists, err := a.store.GetPlaybackProgress(otherID)
			if err != nil || exists == tc.isShift || (exists && saved.PositionSec != checkpoint.Seconds()) {
				t.Fatalf("other URL checkpoint = %+v, present=%t, error=%v", saved, exists, err)
			}
			if tc.isShift {
				round36AssertAttachedResume(t, a, lb.CatchupURL, checkpoint)
				return
			}
			round36AssertResume(t, a, 0)
			if _, exists, err := a.store.GetPlaybackProgress(lb.ProgressID); exists || err != nil {
				t.Fatalf("unexpected migrated checkpoint: present=%t, error=%v", exists, err)
			}
			round36SaveCheckpoint(t, a, base+"2", "catchup", 20*time.Second)
			a.startPlayerPlayback()
			round36AssertAttachedResume(t, a, lb.CatchupURL, 20*time.Second)
			if saved, exists, err := a.store.GetPlaybackProgress(otherID); err != nil || !exists || saved.PositionSec != 35 {
				t.Fatalf("exact migration changed the other checkpoint: %+v, present=%t, error=%v", saved, exists, err)
			}
		})
	}
}

func TestRound39DLNAPlayUsesReceiverPosition(t *testing.T) {
	const media = "http://127.0.0.1/demo-a.mp4"
	for _, bookmark := range []bool{false, true} {
		name := "without ordinary bookmark"
		if bookmark {
			name = "with ordinary bookmark"
		}
		t.Run(name, func(t *testing.T) {
			a, control, work := round26Receiver(t)
			a.store = openMemoryStore(t)
			a.settings.recordPlaybackProgress = true
			a.settings.clearVideoOnSwitch = true
			ch := model.Channel{model.KeyName: "demo-a", model.KeyURL: media}
			a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
			id, kind := a.currentPlaybackProgressID()
			a.closePlayerSession()
			var original model.PlaybackProgress
			if bookmark {
				round36SaveCheckpoint(t, a, id, kind, 35*time.Second)
				var err error
				original, _, err = a.store.GetPlaybackProgress(id)
				if err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(a.closePlayerSession)
			assertBookmark := func() {
				t.Helper()
				got, exists, err := a.store.GetPlaybackProgress(id)
				if err != nil || exists != bookmark || (exists && (got.PositionSec != original.PositionSec || !got.UpdatedAt.Equal(original.UpdatedAt))) {
					t.Fatalf("ordinary checkpoint = %+v, present=%t, error=%v, want %+v, present=%t", got, exists, err, original, bookmark)
				}
			}
			client := dlna.NewClient(nil)
			ctx := t.Context()
			apply := func(err error) {
				t.Helper()
				round35RunSOAP(t, work, err)
			}
			assertSOAP := func(want time.Duration) {
				t.Helper()
				info, err := client.GetPositionInfo(ctx, control)
				if err != nil || info.RelTime != want {
					t.Fatalf("GetPositionInfo = %+v, error=%v, want %s", info, err, want)
				}
			}
			attachAndRender := func(want time.Duration) {
				t.Helper()
				round35AttachVideo(t, a, media)
				a.player.video.Pause()
				view := ui.NewTester(func(c *ui.Context) { a.playerView(c, nil) }, 720, 480)
				view.Frame()
				view.Frame()
				if got := a.player.video.Position(); got != want {
					t.Fatalf("rendered decoder position = %s, want %s", got, want)
				}
				assertSOAP(want)
			}

			apply(client.SetAVTransportURI(ctx, control, media, "demo-a"))
			apply(client.Play(ctx, control))
			attachAndRender(0)
			a.saveActivePlaybackProgress() // Zero must not delete the ordinary bookmark.
			assertBookmark()
			apply(client.Seek(ctx, control, 35*time.Second))
			assertSOAP(35 * time.Second)
			if got := a.player.video.Position(); got != 35*time.Second {
				t.Fatalf("decoder position after Seek = %s", got)
			}
			a.saveActivePlaybackProgress() // The ordinary bookmark must not be updated by this seek.
			assertBookmark()
			apply(client.Stop(ctx, control))
			assertSOAP(0)
			assertBookmark()
			apply(client.Play(ctx, control))
			attachAndRender(0)

			apply(client.Stop(ctx, control))
			assertSOAP(0)
			apply(client.Seek(ctx, control, 20*time.Second))
			apply(client.Play(ctx, control))
			attachAndRender(20 * time.Second)
			apply(client.Stop(ctx, control))
			assertBookmark()
			a.openChannelInPlayerFromConfig("", ch, []model.Channel{ch}, 0)
			want := time.Duration(0)
			if bookmark {
				want = 35 * time.Second
			}
			round36AssertResume(t, a, want)
		})
	}
}
