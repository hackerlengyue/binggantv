package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/model"
	"binggantv/internal/source"
	"binggantv/internal/store"
)

const (
	legacyFusionVideo    = "https://old.example/v.m3u8"
	legacyFusionAudio    = "https://old.example/a.m3u8"
	legacyFusionNewVideo = "https://new.example/v.m3u8"
	legacyFusionOther    = "https://other.example/v.m3u8"
)

func mustStoredConfig(t *testing.T, st *store.Store, id string) *model.Config {
	t.Helper()
	cfg, err := st.GetConfig(id)
	if err != nil {
		t.Fatalf("read config %q: %v", id, err)
	}
	return cfg
}

// newLegacyFusionConfig persists a fusion channel that predates KeyFusionVideo: its video
// stream lives only in KeyURL while KeyIsFusion and KeyFusionAudio are already set.
func newLegacyFusionConfig(t *testing.T, a *app) (cfg *model.Config, ch model.Channel) {
	t.Helper()
	src := &model.Config{
		ID: "cfg-legacy-fusion", Type: model.ConfigTypeBlank, Title: "Local",
		Channels: []model.Channel{{
			model.KeyName:        "Legacy Fusion",
			model.KeyURL:         legacyFusionVideo,
			model.KeyIsFusion:    "1",
			model.KeyFusionAudio: legacyFusionAudio,
		}},
	}
	if err := a.saveAndActivateConfig(src, true); err != nil {
		t.Fatalf("save legacy fusion config: %v", err)
	}
	cfg = a.findConfigByID(src.ID)
	if cfg == nil || len(cfg.Channels) != 1 {
		t.Fatalf("legacy fusion config missing after save: %+v", cfg)
	}
	ch = cfg.Channels[0]
	if got := ch[model.KeyFusionVideo]; got != "" {
		t.Fatalf("fixture must start without KeyFusionVideo, got %q", got)
	}
	return cfg, ch
}

func channelByEntryID(t *testing.T, cfg *model.Config, entryID string) model.Channel {
	t.Helper()
	for _, ch := range cfg.Channels {
		if ch.EntryID() == entryID {
			return ch
		}
	}
	t.Fatalf("channel %q missing from config %q", entryID, cfg.ID)
	return nil
}

// legacyFusionSnapshot mirrors what saveEditedChannelAsync captures for openEditChannelModal:
// the modal pre-fills an empty fusion video with the channel URL.
func legacyFusionSnapshot(cfg *model.Config, ch model.Channel) channelEditSnapshot {
	return editChannelSnapshotFor(cfg, ch)
}

// editChannelSnapshotFor reproduces the snapshot saveEditedChannelAsync captures for the
// values openEditChannelModal loaded into the form.
func editChannelSnapshotFor(cfg *model.Config, ch model.Channel) channelEditSnapshot {
	fusion := channelEditFusionActive(ch)
	fusionVideo := ch[model.KeyFusionVideo]
	if fusion && strings.TrimSpace(fusionVideo) == "" {
		fusionVideo = ch.URL()
	}
	return channelEditSnapshot{
		cfgID:       cfg.ID,
		entryID:     ch.EntryID(),
		selected:    cfg.Selected,
		origName:    ch.Name(),
		origGroup:   ch.Group(),
		origTvgID:   ch[model.KeyTvgID],
		origLogo:    ch[model.KeyTvgLogo],
		origSnap:    ch.Clone(),
		newTvgShift: ch[model.KeyTvgShift],
		isFusion:    fusion,
		fusionVideo: fusionVideo,
		fusionAudio: ch[model.KeyFusionAudio],
		videoDelay:  ch[model.KeyVideoDelay],
		audioDelay:  ch[model.KeyAudioDelay],
		msgs: channelEditMessages{
			readFailed:    "read failed",
			targetMissing: "target missing",
			channelGone:   "channel gone",
			changedDuring: "changed during",
			remoteLocal:   "remote local",
			saveFailed:    "save failed: ",
			busyRetry:     "busy retry",
			updatedPrefix: "updated ",
		},
	}
}

// updateStoredChannel applies a concurrent writer's change directly in SQLite, leaving the
// app's in-memory config stale exactly like a refresh landing while the editor is open.
func updateStoredChannel(t *testing.T, st *store.Store, cfgID, entryID string, mutate func(model.Channel)) model.Channel {
	t.Helper()
	cfg, err := st.GetConfig(cfgID)
	if err != nil {
		t.Fatalf("read config %q: %v", cfgID, err)
	}
	for _, ch := range cfg.Channels {
		if ch.EntryID() != entryID {
			continue
		}
		mutate(ch)
		if err := st.SaveConfig(cfg); err != nil {
			t.Fatalf("apply concurrent edit: %v", err)
		}
		return ch
	}
	t.Fatalf("channel %q missing from config %q", entryID, cfgID)
	return nil
}

// newCanonicalFusionConfig persists a fusion channel that carries both copies of its video.
func newCanonicalFusionConfig(t *testing.T, a *app) (*model.Config, model.Channel) {
	t.Helper()
	src := &model.Config{
		ID: "cfg-fusion", Type: model.ConfigTypeBlank, Title: "Local",
		Channels: []model.Channel{{
			model.KeyName:        "Fusion",
			model.KeyURL:         legacyFusionVideo,
			model.KeyIsFusion:    "1",
			model.KeyFusionVideo: legacyFusionVideo,
			model.KeyFusionAudio: legacyFusionAudio,
			model.KeyVideoDelay:  "0",
			model.KeyAudioDelay:  "0",
		}},
	}
	if err := a.saveAndActivateConfig(src, true); err != nil {
		t.Fatalf("save canonical fusion config: %v", err)
	}
	cfg := a.findConfigByID(src.ID)
	if cfg == nil || len(cfg.Channels) != 1 {
		t.Fatalf("canonical fusion config missing after save: %+v", cfg)
	}
	return cfg, cfg.Channels[0]
}

// newWhitespaceFusionConfig persists the Codex finding-1 row: a fusion channel whose
// KeyFusionVideo is only whitespace while KeyURL holds the real video.
func newWhitespaceFusionConfig(t *testing.T, a *app) (*model.Config, model.Channel) {
	t.Helper()
	src := &model.Config{
		ID: "cfg-ws-fusion", Type: model.ConfigTypeBlank, Title: "Local",
		Channels: []model.Channel{{
			model.KeyName:        "Whitespace Fusion",
			model.KeyURL:         legacyFusionVideo,
			model.KeyIsFusion:    "1",
			model.KeyFusionVideo: "   ",
			model.KeyFusionAudio: legacyFusionAudio,
		}},
	}
	if err := a.saveAndActivateConfig(src, true); err != nil {
		t.Fatalf("save whitespace fusion config: %v", err)
	}
	cfg := a.findConfigByID(src.ID)
	if cfg == nil || len(cfg.Channels) != 1 {
		t.Fatalf("whitespace fusion config missing after save: %+v", cfg)
	}
	return cfg, cfg.Channels[0]
}

func assertFusionVideoCopies(t *testing.T, label string, ch model.Channel, want string) {
	t.Helper()
	if got := strings.TrimSpace(ch[model.KeyURL]); got != want {
		t.Fatalf("%s: KeyURL = %q, want %q", label, got, want)
	}
	if got := strings.TrimSpace(ch[model.KeyFusionVideo]); got != want {
		t.Fatalf("%s: KeyFusionVideo = %q, want %q (copies out of sync)", label, got, want)
	}
}

func assertFusionFieldsCleared(t *testing.T, label string, ch model.Channel) {
	t.Helper()
	for _, key := range []string{model.KeyIsFusion, model.KeyFusionVideo, model.KeyFusionAudio, model.KeyVideoDelay, model.KeyAudioDelay} {
		if got, ok := ch[key]; ok {
			t.Fatalf("%s: stale %s = %q, want key removed", label, key, got)
		}
	}
}

func assertCanonicalFusionVideo(t *testing.T, label string, ch model.Channel, wantVideo string) {
	t.Helper()
	if got := ch[model.KeyURL]; got != wantVideo {
		t.Fatalf("%s: KeyURL = %q, want %q", label, got, wantVideo)
	}
	if got := ch[model.KeyFusionVideo]; got != wantVideo {
		t.Fatalf("%s: KeyFusionVideo = %q, want %q (legacy fusion video was not materialized)", label, got, wantVideo)
	}
	if got := ch[model.KeyFusionAudio]; got != legacyFusionAudio {
		t.Fatalf("%s: KeyFusionAudio = %q, want %q", label, got, legacyFusionAudio)
	}
	if got := ch[model.KeyIsFusion]; got != "1" {
		t.Fatalf("%s: KeyIsFusion = %q, want \"1\"", label, got)
	}
	if identity := ch.FusionIdentity(); identity != "fusion:"+wantVideo+"\x00"+legacyFusionAudio {
		t.Fatalf("%s: FusionIdentity = %q", label, identity)
	}
}

func TestSaveEditedChannelLegacyFusionMaterializesVideo(t *testing.T) {
	t.Run("video edit", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newLegacyFusionConfig(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		a.editChFusionVideo = legacyFusionNewVideo
		a.saveEditedChannel()
		if a.editChModalOpen || a.editChError != "" {
			t.Fatalf("legacy fusion video edit failed: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		assertCanonicalFusionVideo(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0], legacyFusionNewVideo)
	})
	t.Run("name only", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newLegacyFusionConfig(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		a.editChName = "Legacy Renamed"
		a.saveEditedChannel()
		if a.editChModalOpen || a.editChError != "" {
			t.Fatalf("legacy fusion rename failed: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
		if saved.Name() != "Legacy Renamed" {
			t.Fatalf("rename not persisted: %q", saved.Name())
		}
		assertCanonicalFusionVideo(t, "stored", saved, legacyFusionVideo)
	})
}

func TestEditChannelWriteLegacyFusionMaterializesVideo(t *testing.T) {
	newWrite := func(t *testing.T) (*app, *model.Config, model.Channel, channelEditSnapshot) {
		t.Helper()
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newLegacyFusionConfig(t, a)
		return a, cfg, ch, legacyFusionSnapshot(cfg, ch)
	}

	t.Run("video edit", func(t *testing.T) {
		a, cfg, ch, w := newWrite(t)
		w.fusionVideo = legacyFusionNewVideo
		form := channelEditForm{name: ch.Name(), rawURL: legacyFusionNewVideo, group: ch.Group()}
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err != nil {
			t.Fatalf("legacy fusion video edit failed: %v", err)
		}
		if next == nil {
			t.Fatal("worker returned no committed config")
		}
		assertCanonicalFusionVideo(t, "returned", channelByEntryID(t, next, ch.EntryID()), legacyFusionNewVideo)
		assertCanonicalFusionVideo(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0], legacyFusionNewVideo)
	})
	t.Run("name only", func(t *testing.T) {
		a, cfg, ch, w := newWrite(t)
		form := channelEditForm{name: "Legacy Renamed", rawURL: ch.URL(), group: ch.Group()}
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err != nil {
			t.Fatalf("legacy fusion rename failed: %v", err)
		}
		if next == nil {
			t.Fatal("worker returned no committed config")
		}
		assertCanonicalFusionVideo(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0], legacyFusionVideo)
	})
}

func TestEditChannelWriteLegacyFusionConcurrentChange(t *testing.T) {
	t.Run("concurrent URL edit conflicts", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newLegacyFusionConfig(t, a)
		w := legacyFusionSnapshot(cfg, ch)
		// Another writer moves KeyURL while KeyFusionVideo is still absent.
		concurrent := cloneConfig(mustStoredConfig(t, a.store, cfg.ID))
		concurrent.Channels[0][model.KeyURL] = legacyFusionOther
		if err := a.store.SaveConfig(concurrent); err != nil {
			t.Fatalf("apply concurrent edit: %v", err)
		}
		w.fusionVideo = legacyFusionNewVideo
		form := channelEditForm{name: ch.Name(), rawURL: legacyFusionNewVideo, group: ch.Group()}
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err == nil || next != nil {
			t.Fatalf("concurrent URL change was not reported: next=%+v err=%v", next, err)
		}
		saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
		if got := saved[model.KeyURL]; got != legacyFusionOther {
			t.Fatalf("concurrent KeyURL clobbered: %q, want %q", got, legacyFusionOther)
		}
		if got := strings.TrimSpace(saved[model.KeyFusionVideo]); got != "" {
			t.Fatalf("conflict wrote KeyFusionVideo = %q", got)
		}
	})
	t.Run("concurrent fusion video edit conflicts", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newLegacyFusionConfig(t, a)
		w := legacyFusionSnapshot(cfg, ch)
		// Another writer materializes KeyFusionVideo without touching KeyURL.
		concurrent := cloneConfig(mustStoredConfig(t, a.store, cfg.ID))
		concurrent.Channels[0][model.KeyFusionVideo] = legacyFusionOther
		if err := a.store.SaveConfig(concurrent); err != nil {
			t.Fatalf("apply concurrent edit: %v", err)
		}
		w.fusionVideo = legacyFusionNewVideo
		form := channelEditForm{name: ch.Name(), rawURL: legacyFusionNewVideo, group: ch.Group()}
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err == nil || next != nil {
			t.Fatalf("concurrent fusion video change was not reported: next=%+v err=%v", next, err)
		}
		saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
		if got := saved[model.KeyURL]; got != legacyFusionVideo {
			t.Fatalf("conflict partially wrote KeyURL = %q, want %q", got, legacyFusionVideo)
		}
		if got := saved[model.KeyFusionVideo]; got != legacyFusionOther {
			t.Fatalf("concurrent KeyFusionVideo clobbered: %q, want %q", got, legacyFusionOther)
		}
	})
}

// Finding 1: a whitespace-only KeyFusionVideo must not pin the video to the value the row
// held before a concurrent KeyURL update; the accepted video must land in BOTH copies.
func TestEditChannelWhitespaceFusionVideoFollowsConcurrentURL(t *testing.T) {
	t.Run("sync", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newWhitespaceFusionConfig(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		a.editChName = "Whitespace Renamed"
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), func(stored model.Channel) {
			stored[model.KeyURL] = legacyFusionOther
		})
		a.saveEditedChannel()
		if a.editChModalOpen || a.editChError != "" {
			t.Fatalf("rename failed: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
		if saved.Name() != "Whitespace Renamed" {
			t.Fatalf("rename not persisted: %q", saved.Name())
		}
		assertFusionVideoCopies(t, "stored", saved, legacyFusionOther)
		if got := strings.TrimSpace(saved[model.KeyFusionAudio]); got != legacyFusionAudio {
			t.Fatalf("fusion audio = %q, want %q", got, legacyFusionAudio)
		}
	})
	t.Run("async worker", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newWhitespaceFusionConfig(t, a)
		w := editChannelSnapshotFor(cfg, ch)
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), func(stored model.Channel) {
			stored[model.KeyURL] = legacyFusionOther
		})
		form := channelEditForm{name: "Whitespace Renamed", rawURL: ch.URL(), group: ch.Group()}
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err != nil {
			t.Fatalf("rename failed: %v", err)
		}
		if next == nil {
			t.Fatal("worker returned no committed config")
		}
		assertFusionVideoCopies(t, "returned", channelByEntryID(t, next, ch.EntryID()), legacyFusionOther)
		assertFusionVideoCopies(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0], legacyFusionOther)
	})
}

// Finding 2: a concurrent writer that touched only KeyFusionVideo must leave KeyURL and
// KeyFusionVideo holding the same accepted video instead of splitting the pair.
func TestEditChannelConcurrentFusionVideoOnlyUpdateStaysInSync(t *testing.T) {
	t.Run("sync", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newLegacyFusionConfig(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		a.editChName = "Legacy Renamed"
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), func(stored model.Channel) {
			stored[model.KeyFusionVideo] = legacyFusionOther
		})
		a.saveEditedChannel()
		if a.editChModalOpen || a.editChError != "" {
			t.Fatalf("rename failed: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
		assertFusionVideoCopies(t, "stored", saved, legacyFusionOther)
		if got := strings.TrimSpace(saved[model.KeyFusionAudio]); got != legacyFusionAudio {
			t.Fatalf("fusion audio = %q, want %q", got, legacyFusionAudio)
		}
	})
	t.Run("async worker", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newLegacyFusionConfig(t, a)
		w := editChannelSnapshotFor(cfg, ch)
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), func(stored model.Channel) {
			stored[model.KeyFusionVideo] = legacyFusionOther
		})
		form := channelEditForm{name: "Legacy Renamed", rawURL: ch.URL(), group: ch.Group()}
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err != nil {
			t.Fatalf("rename failed: %v", err)
		}
		if next == nil {
			t.Fatal("worker returned no committed config")
		}
		assertFusionVideoCopies(t, "returned", channelByEntryID(t, next, ch.EntryID()), legacyFusionOther)
		assertFusionVideoCopies(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0], legacyFusionOther)
	})
}

// Finding 2 (ambiguity): when both video copies moved to unrelated values, a rename cannot
// tell which one is the concurrent writer's video and must be rejected.
func TestEditChannelAmbiguousConcurrentFusionVideoConflicts(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stored  func(model.Channel)
		editVid string
	}{
		{
			name: "rename only",
			stored: func(ch model.Channel) {
				ch[model.KeyURL] = legacyFusionOther
				ch[model.KeyFusionVideo] = legacyFusionNewVideo
			},
		},
		{
			name: "third video edit",
			stored: func(ch model.Channel) {
				ch[model.KeyURL] = legacyFusionOther
				ch[model.KeyFusionVideo] = legacyFusionNewVideo
			},
			editVid: "https://third.example/v.m3u8",
		},
	} {
		tc := tc
		t.Run(tc.name+"/sync", func(t *testing.T) {
			a := newAppWithStore(openMemoryStore(t))
			cfg, ch := newLegacyFusionConfig(t, a)
			a.openEditChannelModal(cfg.ID, ch, false)
			a.editChName = "Legacy Renamed"
			if tc.editVid != "" {
				a.editChFusionVideo = tc.editVid
			}
			updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), tc.stored)
			a.saveEditedChannel()
			if !a.editChModalOpen || a.editChError == "" {
				t.Fatalf("ambiguous video change was not reported: open=%t err=%q", a.editChModalOpen, a.editChError)
			}
			saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
			if got := saved[model.KeyURL]; got != legacyFusionOther {
				t.Fatalf("conflict clobbered KeyURL = %q, want %q", got, legacyFusionOther)
			}
			if got := saved[model.KeyFusionVideo]; got != legacyFusionNewVideo {
				t.Fatalf("conflict clobbered KeyFusionVideo = %q, want %q", got, legacyFusionNewVideo)
			}
		})
		t.Run(tc.name+"/async worker", func(t *testing.T) {
			a := newAppWithStore(openMemoryStore(t))
			cfg, ch := newLegacyFusionConfig(t, a)
			w := editChannelSnapshotFor(cfg, ch)
			form := channelEditForm{name: "Legacy Renamed", rawURL: ch.URL(), group: ch.Group()}
			if tc.editVid != "" {
				w.fusionVideo = tc.editVid
				form.rawURL = tc.editVid
			}
			updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), tc.stored)
			next, _, err := runChannelEditWrite(a.store, w, form)
			if err == nil || next != nil {
				t.Fatalf("ambiguous video change was not reported: next=%+v err=%v", next, err)
			}
		})
	}
}

// Finding 3: the fusion toggle is part of the 3-way merge, so a concurrent disable is kept
// when the user only renamed, and conflicts when the user edited a fusion-only field. A real
// disable clears every fusion field, exactly like mergeEditedFusionFields does; clearing only
// is-fusion would leave an audio-only legacy fusion row that is still fusion.
func TestEditChannelConcurrentFusionDisable(t *testing.T) {
	clearFusionFields := func(stored model.Channel) {
		delete(stored, model.KeyIsFusion)
		delete(stored, model.KeyFusionVideo)
		delete(stored, model.KeyFusionAudio)
		delete(stored, model.KeyVideoDelay)
		delete(stored, model.KeyAudioDelay)
	}
	t.Run("rename preserves disable/sync", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newCanonicalFusionConfig(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		a.editChName = "Disabled Renamed"
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), clearFusionFields)
		a.saveEditedChannel()
		if a.editChModalOpen || a.editChError != "" {
			t.Fatalf("rename failed: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
		if saved.Name() != "Disabled Renamed" {
			t.Fatalf("rename not persisted: %q", saved.Name())
		}
		assertFusionFieldsCleared(t, "stored", saved)
		if got := saved.URL(); got != legacyFusionVideo {
			t.Fatalf("KeyURL = %q, want %q", got, legacyFusionVideo)
		}
	})
	t.Run("rename preserves disable/async worker", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newCanonicalFusionConfig(t, a)
		w := editChannelSnapshotFor(cfg, ch)
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), clearFusionFields)
		form := channelEditForm{name: "Disabled Renamed", rawURL: ch.URL(), group: ch.Group()}
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err != nil {
			t.Fatalf("rename failed: %v", err)
		}
		if next == nil {
			t.Fatal("worker returned no committed config")
		}
		assertFusionFieldsCleared(t, "returned", channelByEntryID(t, next, ch.EntryID()))
		saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
		assertFusionFieldsCleared(t, "stored", saved)
		if got := saved.URL(); got != legacyFusionVideo {
			t.Fatalf("KeyURL = %q, want %q", got, legacyFusionVideo)
		}
	})
	t.Run("fusion audio edit conflicts/sync", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newCanonicalFusionConfig(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		a.editChName = "Disabled Renamed"
		a.editChFusionAudio = "https://other.example/audio.m3u8"
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), clearFusionFields)
		a.saveEditedChannel()
		if !a.editChModalOpen || a.editChError == "" {
			t.Fatalf("concurrent disable vs fusion audio edit was accepted: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
		if got := strings.TrimSpace(saved[model.KeyFusionAudio]); got != "" {
			t.Fatalf("conflict wrote fusion audio = %q, want the concurrently cleared row", got)
		}
		if _, ok := saved[model.KeyIsFusion]; ok {
			t.Fatal("conflict restored the concurrently cleared is-fusion flag")
		}
	})
	t.Run("fusion audio edit conflicts/async worker", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newCanonicalFusionConfig(t, a)
		w := editChannelSnapshotFor(cfg, ch)
		w.fusionAudio = "https://other.example/audio.m3u8"
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), clearFusionFields)
		form := channelEditForm{name: "Disabled Renamed", rawURL: ch.URL(), group: ch.Group()}
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err == nil || next != nil {
			t.Fatalf("concurrent disable vs fusion audio edit was accepted: next=%+v err=%v", next, err)
		}
		saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
		if got := strings.TrimSpace(saved[model.KeyFusionAudio]); got != "" {
			t.Fatalf("conflict wrote fusion audio = %q, want the concurrently cleared row", got)
		}
		if _, ok := saved[model.KeyIsFusion]; ok {
			t.Fatal("conflict restored the concurrently cleared is-fusion flag")
		}
	})
}

// Finding 3: submitting with fusion off must clear every fusion-only field, in both config
// save paths and in the favorites extras path.
func TestEditChannelSubmittingFusionOffClearsFusionFields(t *testing.T) {
	t.Run("sync", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newCanonicalFusionConfig(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		a.editChIsFusion = false
		a.editChName = "Fusion Off"
		a.saveEditedChannel()
		if a.editChModalOpen || a.editChError != "" {
			t.Fatalf("fusion-off save failed: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
		assertFusionFieldsCleared(t, "stored", saved)
		if got := saved.URL(); got != legacyFusionVideo {
			t.Fatalf("KeyURL = %q, want %q", got, legacyFusionVideo)
		}
	})
	t.Run("async worker", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newCanonicalFusionConfig(t, a)
		w := editChannelSnapshotFor(cfg, ch)
		w.isFusion = false
		form := channelEditForm{name: "Fusion Off", rawURL: ch.URL(), group: ch.Group()}
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err != nil {
			t.Fatalf("fusion-off save failed: %v", err)
		}
		if next == nil {
			t.Fatal("worker returned no committed config")
		}
		assertFusionFieldsCleared(t, "returned", channelByEntryID(t, next, ch.EntryID()))
		saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
		assertFusionFieldsCleared(t, "stored", saved)
		if got := saved.URL(); got != legacyFusionVideo {
			t.Fatalf("KeyURL = %q, want %q", got, legacyFusionVideo)
		}
	})
	t.Run("favorites extras", func(t *testing.T) {
		a := newApp()
		ch := model.Channel{
			model.KeyName:        "Fusion",
			model.KeyURL:         legacyFusionVideo,
			model.KeyIsFusion:    "1",
			model.KeyFusionVideo: legacyFusionVideo,
			model.KeyFusionAudio: legacyFusionAudio,
			model.KeyVideoDelay:  "0",
			model.KeyAudioDelay:  "0",
		}
		a.editChIsFusion = false
		a.editChFusionVideo = legacyFusionVideo
		a.editChFusionAudio = legacyFusionAudio
		a.editChVideoDelay = "0"
		a.editChAudioDelay = "0"
		a.applyEditedChannelExtras(ch)
		assertFusionFieldsCleared(t, "favorite", ch)
	})
	t.Run("favorites extras keep plain channel", func(t *testing.T) {
		a := newApp()
		ch := model.Channel{model.KeyName: "Plain", model.KeyURL: legacyFusionVideo}
		a.editChIsFusion = false
		a.editChTvgName = "Plain Tvg"
		a.applyEditedChannelExtras(ch)
		if got := ch[model.KeyTvgName]; got != "Plain Tvg" {
			t.Fatalf("plain favorite extras not applied: tvg-name = %q", got)
		}
		assertFusionFieldsCleared(t, "plain favorite", ch)
	})
}

// newAudioOnlyLegacyFusionConfig persists a fusion row that predates KeyIsFusion: only
// KeyFusionAudio marks it as fusion, and its video lives in KeyURL.
func newAudioOnlyLegacyFusionConfig(t *testing.T, a *app) (*model.Config, model.Channel) {
	t.Helper()
	src := &model.Config{
		ID: "cfg-audio-only-fusion", Type: model.ConfigTypeBlank, Title: "Local",
		Channels: []model.Channel{{
			model.KeyName:        "Audio Only Fusion",
			model.KeyURL:         legacyFusionVideo,
			model.KeyFusionAudio: legacyFusionAudio,
		}},
	}
	if err := a.saveAndActivateConfig(src, true); err != nil {
		t.Fatalf("save audio-only fusion config: %v", err)
	}
	cfg := a.findConfigByID(src.ID)
	if cfg == nil || len(cfg.Channels) != 1 {
		t.Fatalf("audio-only fusion config missing after save: %+v", cfg)
	}
	ch := cfg.Channels[0]
	if _, ok := ch[model.KeyIsFusion]; ok {
		t.Fatalf("fixture must start without KeyIsFusion, got %q", ch[model.KeyIsFusion])
	}
	return cfg, ch
}

// newPlainChannelConfig persists a single plain channel.
func newPlainChannelConfig(t *testing.T, a *app) (*model.Config, model.Channel) {
	t.Helper()
	src := &model.Config{
		ID: "cfg-plain", Type: model.ConfigTypeBlank, Title: "Local",
		Channels: []model.Channel{{model.KeyName: "Plain", model.KeyURL: legacyFusionVideo}},
	}
	if err := a.saveAndActivateConfig(src, true); err != nil {
		t.Fatalf("save plain config: %v", err)
	}
	cfg := a.findConfigByID(src.ID)
	if cfg == nil || len(cfg.Channels) != 1 {
		t.Fatalf("plain config missing after save: %+v", cfg)
	}
	return cfg, cfg.Channels[0]
}

// newSplitFusionConfig persists a fusion channel whose KeyURL and KeyFusionVideo hold
// different videos, the split layout an older build could leave behind.
func newSplitFusionConfig(t *testing.T, a *app) (*model.Config, model.Channel) {
	t.Helper()
	src := &model.Config{
		ID: "cfg-split-fusion", Type: model.ConfigTypeBlank, Title: "Local",
		Channels: []model.Channel{{
			model.KeyName:        "Split Fusion",
			model.KeyURL:         legacyFusionVideo,
			model.KeyIsFusion:    "1",
			model.KeyFusionVideo: legacyFusionOther,
			model.KeyFusionAudio: legacyFusionAudio,
		}},
	}
	if err := a.saveAndActivateConfig(src, true); err != nil {
		t.Fatalf("save split fusion config: %v", err)
	}
	cfg := a.findConfigByID(src.ID)
	if cfg == nil || len(cfg.Channels) != 1 {
		t.Fatalf("split fusion config missing after save: %+v", cfg)
	}
	ch := cfg.Channels[0]
	if got := strings.TrimSpace(ch[model.KeyURL]); got != legacyFusionVideo {
		t.Fatalf("fixture KeyURL = %q, want %q", got, legacyFusionVideo)
	}
	if got := strings.TrimSpace(ch[model.KeyFusionVideo]); got != legacyFusionOther {
		t.Fatalf("fixture KeyFusionVideo = %q, want %q", got, legacyFusionOther)
	}
	return cfg, ch
}

// newPlainStaleFusionConfig persists a plain channel that still carries a leftover
// KeyFusionVideo from an earlier fusion arrangement.
func newPlainStaleFusionConfig(t *testing.T, a *app) (*model.Config, model.Channel) {
	t.Helper()
	src := &model.Config{
		ID: "cfg-plain-stale-fusion", Type: model.ConfigTypeBlank, Title: "Local",
		Channels: []model.Channel{{
			model.KeyName:        "Plain Stale Fusion",
			model.KeyURL:         legacyFusionVideo,
			model.KeyFusionVideo: legacyFusionOther,
		}},
	}
	if err := a.saveAndActivateConfig(src, true); err != nil {
		t.Fatalf("save plain stale fusion config: %v", err)
	}
	cfg := a.findConfigByID(src.ID)
	if cfg == nil || len(cfg.Channels) != 1 {
		t.Fatalf("plain stale fusion config missing after save: %+v", cfg)
	}
	ch := cfg.Channels[0]
	if got := strings.TrimSpace(ch[model.KeyFusionVideo]); got != legacyFusionOther {
		t.Fatalf("fixture must keep the stale KeyFusionVideo, got %q", got)
	}
	if channelEditFusionActive(ch) {
		t.Fatal("fixture must present as a plain channel")
	}
	return cfg, ch
}

// Codex Re-Review #2 finding 1: a legacy audio-only fusion row (KeyFusionAudio set, is-fusion
// absent) is fusion for the editor, so a rename must keep its pairing and materialize the
// canonical is-fusion flag plus both video copies.
func TestEditChannelLegacyAudioOnlyFusionSurvivesRename(t *testing.T) {
	check := func(t *testing.T, label string, saved model.Channel) {
		t.Helper()
		if saved.Name() != "Audio Only Renamed" {
			t.Fatalf("%s: rename not persisted: %q", label, saved.Name())
		}
		assertCanonicalFusionVideo(t, label, saved, legacyFusionVideo)
	}
	t.Run("sync", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newAudioOnlyLegacyFusionConfig(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		if !a.editChIsFusion {
			t.Fatal("modal did not classify the legacy audio-only row as fusion")
		}
		a.editChName = "Audio Only Renamed"
		a.saveEditedChannel()
		if a.editChModalOpen || a.editChError != "" {
			t.Fatalf("rename failed: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		check(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0])
	})
	t.Run("async worker", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newAudioOnlyLegacyFusionConfig(t, a)
		w := editChannelSnapshotFor(cfg, ch)
		if !w.isFusion {
			t.Fatal("snapshot did not classify the legacy audio-only row as fusion")
		}
		form := channelEditForm{name: "Audio Only Renamed", rawURL: ch.URL(), group: ch.Group()}
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err != nil {
			t.Fatalf("rename failed: %v", err)
		}
		if next == nil {
			t.Fatal("worker returned no committed config")
		}
		check(t, "returned", channelByEntryID(t, next, ch.EntryID()))
		check(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0])
	})
}

// Codex Re-Review #2 finding 1: an audio-only legacy enable (KeyFusionAudio written without
// is-fusion) that lands on disk while a plain-channel rename is open must be recognized as
// fusion and materialized instead of dropped.
func TestEditChannelConcurrentAudioOnlyLegacyEnable(t *testing.T) {
	enable := func(stored model.Channel) {
		stored[model.KeyFusionAudio] = legacyFusionAudio
	}
	check := func(t *testing.T, label string, saved model.Channel) {
		t.Helper()
		if saved.Name() != "Concurrent Enable Renamed" {
			t.Fatalf("%s: rename not persisted: %q", label, saved.Name())
		}
		assertCanonicalFusionVideo(t, label, saved, legacyFusionVideo)
	}
	t.Run("sync", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newPlainChannelConfig(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		if a.editChIsFusion {
			t.Fatal("modal classified a plain row as fusion")
		}
		a.editChName = "Concurrent Enable Renamed"
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), enable)
		a.saveEditedChannel()
		if a.editChModalOpen || a.editChError != "" {
			t.Fatalf("rename failed: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		check(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0])
	})
	t.Run("async worker", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newPlainChannelConfig(t, a)
		w := editChannelSnapshotFor(cfg, ch)
		if w.isFusion {
			t.Fatal("snapshot classified a plain row as fusion")
		}
		form := channelEditForm{name: "Concurrent Enable Renamed", rawURL: ch.URL(), group: ch.Group()}
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), enable)
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err != nil {
			t.Fatalf("rename failed: %v", err)
		}
		if next == nil {
			t.Fatal("worker returned no committed config")
		}
		check(t, "returned", channelByEntryID(t, next, ch.EntryID()))
		check(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0])
	})
}

// Codex Re-Review #2 finding 2: a concurrent refresh that moved only KeyFusionVideo owns the
// logical video. Submitting the row's untouched KeyURL must conflict instead of clobbering the
// refresh, while a rename must adopt the refreshed video in both copies.
func TestEditChannelConcurrentFusionVideoRefresh(t *testing.T) {
	moveFusionVideo := func(stored model.Channel) {
		stored[model.KeyFusionVideo] = legacyFusionNewVideo
	}
	t.Run("submitted old URL conflicts/sync", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newSplitFusionConfig(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		a.editChFusionVideo = legacyFusionVideo
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), moveFusionVideo)
		a.saveEditedChannel()
		if !a.editChModalOpen || a.editChError == "" {
			t.Fatalf("competing video edit was not reported: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
		if got := strings.TrimSpace(saved[model.KeyURL]); got != legacyFusionVideo {
			t.Fatalf("conflict clobbered KeyURL = %q, want %q", got, legacyFusionVideo)
		}
		if got := strings.TrimSpace(saved[model.KeyFusionVideo]); got != legacyFusionNewVideo {
			t.Fatalf("conflict clobbered KeyFusionVideo = %q, want %q", got, legacyFusionNewVideo)
		}
	})
	t.Run("submitted old URL conflicts/async worker", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newSplitFusionConfig(t, a)
		w := editChannelSnapshotFor(cfg, ch)
		w.fusionVideo = legacyFusionVideo
		form := channelEditForm{name: ch.Name(), rawURL: legacyFusionVideo, group: ch.Group()}
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), moveFusionVideo)
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err == nil || next != nil {
			t.Fatalf("competing video edit was not reported: next=%+v err=%v", next, err)
		}
		saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
		if got := strings.TrimSpace(saved[model.KeyURL]); got != legacyFusionVideo {
			t.Fatalf("conflict clobbered KeyURL = %q, want %q", got, legacyFusionVideo)
		}
		if got := strings.TrimSpace(saved[model.KeyFusionVideo]); got != legacyFusionNewVideo {
			t.Fatalf("conflict clobbered KeyFusionVideo = %q, want %q", got, legacyFusionNewVideo)
		}
	})
	t.Run("rename adopts refreshed video/sync", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newSplitFusionConfig(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		a.editChName = "Video Refresh Renamed"
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), moveFusionVideo)
		a.saveEditedChannel()
		if a.editChModalOpen || a.editChError != "" {
			t.Fatalf("rename failed: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		saved := mustStoredConfig(t, a.store, cfg.ID).Channels[0]
		if saved.Name() != "Video Refresh Renamed" {
			t.Fatalf("rename not persisted: %q", saved.Name())
		}
		assertFusionVideoCopies(t, "stored", saved, legacyFusionNewVideo)
	})
	t.Run("rename adopts refreshed video/async worker", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newSplitFusionConfig(t, a)
		w := editChannelSnapshotFor(cfg, ch)
		form := channelEditForm{name: "Video Refresh Renamed", rawURL: ch[model.KeyFusionVideo], group: ch.Group()}
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), moveFusionVideo)
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err != nil {
			t.Fatalf("rename failed: %v", err)
		}
		if next == nil {
			t.Fatal("worker returned no committed config")
		}
		assertFusionVideoCopies(t, "returned", channelByEntryID(t, next, ch.EntryID()), legacyFusionNewVideo)
		assertFusionVideoCopies(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0], legacyFusionNewVideo)
	})
}

// Codex Re-Review #2 finding 2: when a concurrent refresh rewrote both video copies to
// unrelated values, no submitted video can resolve which one is the stream, so every submit
// must conflict before it is compared against the form.
func TestEditChannelAmbiguousConcurrentVideoRefreshRejects(t *testing.T) {
	ambiguous := func(stored model.Channel) {
		stored[model.KeyURL] = legacyFusionOther
		stored[model.KeyFusionVideo] = legacyFusionNewVideo
	}
	checkUntouched := func(t *testing.T, saved model.Channel) {
		t.Helper()
		if got := strings.TrimSpace(saved[model.KeyURL]); got != legacyFusionOther {
			t.Fatalf("ambiguous refresh was clobbered: KeyURL = %q, want %q", got, legacyFusionOther)
		}
		if got := strings.TrimSpace(saved[model.KeyFusionVideo]); got != legacyFusionNewVideo {
			t.Fatalf("ambiguous refresh was clobbered: KeyFusionVideo = %q, want %q", got, legacyFusionNewVideo)
		}
	}
	for _, tc := range []struct {
		name  string
		video string
	}{
		{name: "submit refreshed URL", video: legacyFusionOther},
		{name: "submit refreshed fusion video", video: legacyFusionNewVideo},
		{name: "rename only", video: ""},
	} {
		tc := tc
		t.Run(tc.name+"/sync", func(t *testing.T) {
			a := newAppWithStore(openMemoryStore(t))
			cfg, ch := newCanonicalFusionConfig(t, a)
			a.openEditChannelModal(cfg.ID, ch, false)
			a.editChName = "Ambiguous Renamed"
			if tc.video != "" {
				a.editChFusionVideo = tc.video
			}
			updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), ambiguous)
			a.saveEditedChannel()
			if !a.editChModalOpen || a.editChError == "" {
				t.Fatalf("ambiguous refresh was not reported: open=%t err=%q", a.editChModalOpen, a.editChError)
			}
			checkUntouched(t, mustStoredConfig(t, a.store, cfg.ID).Channels[0])
		})
		t.Run(tc.name+"/async worker", func(t *testing.T) {
			a := newAppWithStore(openMemoryStore(t))
			cfg, ch := newCanonicalFusionConfig(t, a)
			w := editChannelSnapshotFor(cfg, ch)
			form := channelEditForm{name: "Ambiguous Renamed", rawURL: ch.URL(), group: ch.Group()}
			if tc.video != "" {
				w.fusionVideo = tc.video
				form.rawURL = tc.video
			}
			updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), ambiguous)
			next, _, err := runChannelEditWrite(a.store, w, form)
			if err == nil || next != nil {
				t.Fatalf("ambiguous refresh was not reported: next=%+v err=%v", next, err)
			}
			checkUntouched(t, mustStoredConfig(t, a.store, cfg.ID).Channels[0])
		})
	}
}

// Codex Re-Review #2 finding 3: a concurrently disabled fusion row keeps its plain KeyURL. A
// rename must preserve that URL instead of copying the fusion form's video into it.
func TestEditChannelRenameAfterConcurrentFusionDisablePreservesPlainURL(t *testing.T) {
	disable := func(stored model.Channel) {
		delete(stored, model.KeyIsFusion)
		delete(stored, model.KeyFusionVideo)
		delete(stored, model.KeyFusionAudio)
		delete(stored, model.KeyVideoDelay)
		delete(stored, model.KeyAudioDelay)
	}
	check := func(t *testing.T, label string, saved model.Channel) {
		t.Helper()
		if saved.Name() != "Disabled Renamed" {
			t.Fatalf("%s: rename not persisted: %q", label, saved.Name())
		}
		if got := strings.TrimSpace(saved[model.KeyURL]); got != legacyFusionVideo {
			t.Fatalf("%s: KeyURL = %q, want the refreshed plain URL %q (fusion form video leaked)", label, got, legacyFusionVideo)
		}
		assertFusionFieldsCleared(t, label, saved)
	}
	t.Run("sync", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newSplitFusionConfig(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		a.editChName = "Disabled Renamed"
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), disable)
		a.saveEditedChannel()
		if a.editChModalOpen || a.editChError != "" {
			t.Fatalf("rename failed: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		check(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0])
	})
	t.Run("async worker", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newSplitFusionConfig(t, a)
		w := editChannelSnapshotFor(cfg, ch)
		form := channelEditForm{name: "Disabled Renamed", rawURL: ch[model.KeyFusionVideo], group: ch.Group()}
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), disable)
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err != nil {
			t.Fatalf("rename failed: %v", err)
		}
		if next == nil {
			t.Fatal("worker returned no committed config")
		}
		check(t, "returned", channelByEntryID(t, next, ch.EntryID()))
		check(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0])
	})
}

// Codex Re-Review #2 finding 4: a plain row's leftover KeyFusionVideo is not the rename's video
// baseline. A concurrent refresh that enables fusion must keep its (C, C) pair plus audio when
// the user only renamed.
func TestEditChannelRenameAfterConcurrentFusionEnableKeepsRefreshedVideo(t *testing.T) {
	enable := func(stored model.Channel) {
		stored[model.KeyIsFusion] = "1"
		stored[model.KeyURL] = legacyFusionNewVideo
		stored[model.KeyFusionVideo] = legacyFusionNewVideo
		stored[model.KeyFusionAudio] = legacyFusionAudio
	}
	check := func(t *testing.T, label string, saved model.Channel) {
		t.Helper()
		if saved.Name() != "Enabled Renamed" {
			t.Fatalf("%s: rename not persisted: %q", label, saved.Name())
		}
		assertCanonicalFusionVideo(t, label, saved, legacyFusionNewVideo)
	}
	t.Run("sync", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newPlainStaleFusionConfig(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		if a.editChIsFusion {
			t.Fatal("modal classified the plain row as fusion")
		}
		a.editChName = "Enabled Renamed"
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), enable)
		a.saveEditedChannel()
		if a.editChModalOpen || a.editChError != "" {
			t.Fatalf("rename failed: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		check(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0])
	})
	t.Run("async worker", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newPlainStaleFusionConfig(t, a)
		w := editChannelSnapshotFor(cfg, ch)
		if w.isFusion {
			t.Fatal("snapshot classified the plain row as fusion")
		}
		form := channelEditForm{name: "Enabled Renamed", rawURL: ch.URL(), group: ch.Group()}
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), enable)
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err != nil {
			t.Fatalf("rename failed: %v", err)
		}
		if next == nil {
			t.Fatal("worker returned no committed config")
		}
		check(t, "returned", channelByEntryID(t, next, ch.EntryID()))
		check(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0])
	})
}

// Codex Re-Review #2 finding 4 baseline: a plain row's leftover KeyFusionVideo is not the merge
// baseline. A concurrent enable that leaves the row split (new KeyURL, old stale fusion video)
// moved both copies to unrelated values, so the rename must conflict instead of accepting one.
func TestEditChannelPlainStaleFusionVideoIsNotTheBaseline(t *testing.T) {
	splitEnable := func(stored model.Channel) {
		stored[model.KeyIsFusion] = "1"
		stored[model.KeyURL] = legacyFusionNewVideo
		stored[model.KeyFusionAudio] = legacyFusionAudio
	}
	check := func(t *testing.T, saved model.Channel) {
		t.Helper()
		if got := strings.TrimSpace(saved[model.KeyURL]); got != legacyFusionNewVideo {
			t.Fatalf("split refresh was clobbered: KeyURL = %q, want %q", got, legacyFusionNewVideo)
		}
		if got := strings.TrimSpace(saved[model.KeyFusionVideo]); got != legacyFusionOther {
			t.Fatalf("split refresh was clobbered: KeyFusionVideo = %q, want %q", got, legacyFusionOther)
		}
	}
	t.Run("sync", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newPlainStaleFusionConfig(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		a.editChName = "Split Enable Renamed"
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), splitEnable)
		a.saveEditedChannel()
		if !a.editChModalOpen || a.editChError == "" {
			t.Fatalf("split concurrent enable was not reported: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		check(t, mustStoredConfig(t, a.store, cfg.ID).Channels[0])
	})
	t.Run("async worker", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newPlainStaleFusionConfig(t, a)
		w := editChannelSnapshotFor(cfg, ch)
		form := channelEditForm{name: "Split Enable Renamed", rawURL: ch.URL(), group: ch.Group()}
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), splitEnable)
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err == nil || next != nil {
			t.Fatalf("split concurrent enable was not reported: next=%+v err=%v", next, err)
		}
		check(t, mustStoredConfig(t, a.store, cfg.ID).Channels[0])
	})
}

// Codex Re-Review #3 finding: opening a plain channel (KeyURL=A, no fusion fields) and
// concurrently refreshing it to a legacy fusion enable (KeyURL=C, KeyFusionAudio set,
// KeyFusionVideo absent) must let a rename succeed, preserving the audio, setting
// KeyIsFusion="1", and writing C to both video keys.
func TestEditChannelConcurrentLegacyFusionEnableWithNewURLSurvivesRename(t *testing.T) {
	newPlain := func(t *testing.T, a *app) (*model.Config, model.Channel) {
		t.Helper()
		src := &model.Config{
			ID: "cfg-plain-legacy-enable", Type: model.ConfigTypeBlank, Title: "Local",
			Channels: []model.Channel{{
				model.KeyName: "Plain Channel",
				model.KeyURL:  legacyFusionVideo,
			}},
		}
		if err := a.saveAndActivateConfig(src, true); err != nil {
			t.Fatalf("save plain config: %v", err)
		}
		cfg := a.findConfigByID(src.ID)
		if cfg == nil || len(cfg.Channels) != 1 {
			t.Fatalf("plain config missing after save: %+v", cfg)
		}
		return cfg, cfg.Channels[0]
	}
	legacyEnable := func(stored model.Channel) {
		stored[model.KeyURL] = legacyFusionNewVideo
		stored[model.KeyFusionAudio] = legacyFusionAudio
		delete(stored, model.KeyFusionVideo)
		delete(stored, model.KeyIsFusion)
	}
	check := func(t *testing.T, label string, saved model.Channel) {
		t.Helper()
		if saved.Name() != "Plain Renamed" {
			t.Fatalf("%s: rename not persisted: %q", label, saved.Name())
		}
		assertCanonicalFusionVideo(t, label, saved, legacyFusionNewVideo)
	}
	t.Run("sync", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newPlain(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		a.editChName = "Plain Renamed"
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), legacyEnable)
		a.saveEditedChannel()
		if a.editChModalOpen || a.editChError != "" {
			t.Fatalf("rename failed after concurrent legacy enable: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		check(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0])
	})
	t.Run("async worker", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newPlain(t, a)
		w := editChannelSnapshotFor(cfg, ch)
		form := channelEditForm{name: "Plain Renamed", rawURL: ch.URL(), group: ch.Group()}
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), legacyEnable)
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err != nil {
			t.Fatalf("rename failed after concurrent legacy enable: %v", err)
		}
		if next == nil {
			t.Fatal("worker returned no committed config")
		}
		check(t, "returned", channelByEntryID(t, next, ch.EntryID()))
		check(t, "stored", mustStoredConfig(t, a.store, cfg.ID).Channels[0])
	})
}

// Codex Re-Review #4 finding: opening a plain channel (KeyURL=A, no KeyFusionVideo) and
// concurrently refreshing it to enable fusion with conflicting KeyURL=C and explicit
// KeyFusionVideo=A (plus KeyFusionAudio) must conflict and leave the stored row untouched
// in both save paths instead of treating A as a pre-existing fusion video baseline.
func TestEditChannelConcurrentFusionEnableWithConflictingExplicitVideoRejects(t *testing.T) {
	newPlain := func(t *testing.T, a *app) (*model.Config, model.Channel) {
		t.Helper()
		src := &model.Config{
			ID: "cfg-plain-conflict-explicit-video", Type: model.ConfigTypeBlank, Title: "Local",
			Channels: []model.Channel{{
				model.KeyName: "Plain Channel",
				model.KeyURL:  legacyFusionVideo,
			}},
		}
		if err := a.saveAndActivateConfig(src, true); err != nil {
			t.Fatalf("save plain config: %v", err)
		}
		cfg := a.findConfigByID(src.ID)
		if cfg == nil || len(cfg.Channels) != 1 {
			t.Fatalf("plain config missing after save: %+v", cfg)
		}
		return cfg, cfg.Channels[0]
	}
	conflictingEnable := func(stored model.Channel) {
		stored[model.KeyIsFusion] = "1"
		stored[model.KeyURL] = legacyFusionNewVideo
		stored[model.KeyFusionVideo] = legacyFusionVideo
		stored[model.KeyFusionAudio] = legacyFusionAudio
	}
	checkUntouched := func(t *testing.T, saved model.Channel) {
		t.Helper()
		if saved.Name() != "Plain Channel" {
			t.Fatalf("conflicting refresh was overwritten: Name = %q, want %q", saved.Name(), "Plain Channel")
		}
		if got := strings.TrimSpace(saved[model.KeyURL]); got != legacyFusionNewVideo {
			t.Fatalf("conflicting refresh was overwritten: KeyURL = %q, want %q", got, legacyFusionNewVideo)
		}
		if got := strings.TrimSpace(saved[model.KeyFusionVideo]); got != legacyFusionVideo {
			t.Fatalf("conflicting refresh was overwritten: KeyFusionVideo = %q, want %q", got, legacyFusionVideo)
		}
		if got := strings.TrimSpace(saved[model.KeyFusionAudio]); got != legacyFusionAudio {
			t.Fatalf("conflicting refresh was overwritten: KeyFusionAudio = %q, want %q", got, legacyFusionAudio)
		}
	}
	t.Run("sync", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newPlain(t, a)
		a.openEditChannelModal(cfg.ID, ch, false)
		a.editChName = "Plain Renamed"
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), conflictingEnable)
		a.saveEditedChannel()
		if !a.editChModalOpen || a.editChError == "" {
			t.Fatalf("conflicting concurrent fusion enable was not rejected: open=%t err=%q", a.editChModalOpen, a.editChError)
		}
		checkUntouched(t, mustStoredConfig(t, a.store, cfg.ID).Channels[0])
	})
	t.Run("async worker", func(t *testing.T) {
		a := newAppWithStore(openMemoryStore(t))
		cfg, ch := newPlain(t, a)
		w := editChannelSnapshotFor(cfg, ch)
		form := channelEditForm{name: "Plain Renamed", rawURL: ch.URL(), group: ch.Group()}
		updateStoredChannel(t, a.store, cfg.ID, ch.EntryID(), conflictingEnable)
		next, _, err := runChannelEditWrite(a.store, w, form)
		if err == nil || next != nil {
			t.Fatalf("conflicting concurrent fusion enable was not rejected: next=%+v err=%v", next, err)
		}
		checkUntouched(t, mustStoredConfig(t, a.store, cfg.ID).Channels[0])
	})
}

func TestIsHLSSingleStreamSnippet(t *testing.T) {
	hlsMedia := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nseg.ts\n#EXT-X-ENDLIST\n"
	if !isHLSSingleStreamSnippet(hlsMedia) {
		t.Fatal("HLS media playlist should be rejected as a channel list")
	}
	hlsMaster := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\nlow/index.m3u8\n"
	if !isHLSSingleStreamSnippet(hlsMaster) {
		t.Fatal("HLS master playlist should be rejected as a channel list")
	}
	iptv := "#EXTM3U\n#EXTINF:-1 tvg-id=\"c1\" group-title=\"News\",Channel 1\nhttp://example.com/live.m3u8\n"
	if isHLSSingleStreamSnippet(iptv) {
		t.Fatal("IPTV channel list must stay accepted")
	}
	if isHLSSingleStreamSnippet("http://example.com/live.m3u8") {
		t.Fatal("a bare URL must stay accepted")
	}
}

func TestEPGSourceStateDetectsDirectProxyToggle(t *testing.T) {
	cfg := &model.Config{
		ID:        "epg-direct-toggle",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://example.com/list.m3u",
		EPGURL:    "https://example.com/epg.xml",
		ProxyID:   "",
	}
	before := captureEPGSourceState(cfg)
	cfg.SetDirectProxy(true)
	afterDirect := captureEPGSourceState(cfg)
	if before.sameAs(afterDirect) {
		t.Fatal("epgSourceState failed to detect default proxy -> Direct switch (ProxyID remained empty)")
	}
	cfg.SetDirectProxy(false)
	afterDefault := captureEPGSourceState(cfg)
	if !before.sameAs(afterDefault) {
		t.Fatal("epgSourceState should match again after switching Direct -> default proxy")
	}
}

func TestLANUploadCommitPublishesAfterModalClosed(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	a := newAppWithStore(st)
	dispatchCh := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { dispatchCh <- fn }

	cfg := &model.Config{
		ID:       "lan-committed-after-close",
		Type:     model.ConfigTypeLocal,
		Title:    "LAN Upload",
		Channels: []model.Channel{{model.KeyName: "CCTV-1", model.KeyURL: "http://example.com/1.m3u8"}},
	}
	prepared, err := store.PrepareConfigSaveNormalized(cfg)
	if err != nil {
		t.Fatalf("prepare config: %v", err)
	}

	a.lanSessionID = 7
	a.lanModalOpen = true
	a.lanPendingQueue = []lanPendingUpload{{session: 7, title: cfg.Title, prepared: prepared}}
	a.syncLANPendingHead()

	writeStarted := make(chan struct{})
	allowCommit := make(chan struct{})
	a.testBeforeStoreWrite = func() {
		close(writeStarted)
		<-allowCommit
	}

	a.confirmPendingLANUpload()
	<-writeStarted
	// Close the LAN modal while the SQLite commit is in flight.
	a.stopLANUploadServer()
	a.lanStatus = "reopened-clean"
	close(allowCommit)

	drainDispatchUntil(t, dispatchCh, 2*time.Second, func() bool {
		return a.findConfigByID(cfg.ID) != nil
	})
	if a.lanStatus != "reopened-clean" {
		t.Fatalf("closed modal UI state was mutated: lanStatus = %q, want %q", a.lanStatus, "reopened-clean")
	}
}

func TestConfigAndChannelModalErrorBannersStayOutsideScrollArea(t *testing.T) {
	const errMsg = "提交失败：测试错误横幅必须固定可见"
	cases := []struct {
		name      string
		footerLbl string
		render    func(a *app)
	}{
		{
			name:      "add-remote",
			footerLbl: "保存",
			render: func(a *app) {
				a.addModalOpen = true
				a.addTabIndex = 0
				a.formError = errMsg
				a.renderAddConfigModal()
			},
		},
		{
			name:      "add-blank",
			footerLbl: "创建",
			render: func(a *app) {
				a.addModalOpen = true
				a.addTabIndex = 2
				a.formError = errMsg
				a.renderAddConfigModal()
			},
		},
		{
			name:      "add-merge",
			footerLbl: "保存",
			render: func(a *app) {
				a.addModalOpen = true
				a.addTabIndex = 3
				a.formError = errMsg
				a.renderAddConfigModal()
			},
		},
		{
			name:      "add-xtream",
			footerLbl: "保存",
			render: func(a *app) {
				a.addModalOpen = true
				a.addTabIndex = 4
				a.formError = errMsg
				a.renderAddConfigModal()
			},
		},
		{
			name:      "add-stalker",
			footerLbl: "保存",
			render: func(a *app) {
				a.addModalOpen = true
				a.addTabIndex = 5
				a.formError = errMsg
				a.renderAddConfigModal()
			},
		},
		{
			name:      "edit-config",
			footerLbl: "保存修改",
			render: func(a *app) {
				a.editCfgModalOpen = true
				a.editCfgType = model.ConfigTypeRemote
				a.editCfgTitle = "Demo"
				a.editCfgURL = "https://example.com/list.m3u"
				a.editCfgError = errMsg
				a.renderEditConfigModal()
			},
		},
		{
			name:      "add-channel-single",
			footerLbl: "保存频道",
			render: func(a *app) {
				a.channelModalOpen = true
				a.channelModalCfgID = a.activeConfigID
				a.channelModalTab = 0
				a.channelFormError = errMsg
				a.renderAddChannelModal()
			},
		},
		{
			name:      "add-channel-fusion",
			footerLbl: "保存融合频道",
			render: func(a *app) {
				a.channelModalOpen = true
				a.channelModalCfgID = a.activeConfigID
				a.channelModalTab = 2
				a.channelFormError = errMsg
				a.renderAddChannelModal()
			},
		},
		{
			name:      "edit-channel",
			footerLbl: "保存修改",
			render: func(a *app) {
				a.editChModalOpen = true
				a.editChCfgID = a.activeConfigID
				a.editChName = "CCTV-1"
				a.editChURL = "http://example.com/live.m3u8"
				a.editChError = errMsg
				a.renderEditChannelModal()
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			tt := newUITester(t, func() {
				tc.render(a)
			}, 720, 380)
			tt.Frame()
			// Scroll aggressively down in the modal body; pinned alert and footer must remain visible.
			tt.Scroll(ui.Point{X: 360, Y: 200}, 0, -1200)
			tt.Frame()
			if !tt.HasText(errMsg) {
				t.Fatalf("%s: error alert %q not visible after scrolling", tc.name, errMsg)
			}
			if !tt.HasText(tc.footerLbl) {
				t.Fatalf("%s: footer button %q not visible after scrolling", tc.name, tc.footerLbl)
			}
			alertRect, ok := tt.Find(errMsg)
			if !ok || alertRect.Y < 0 || alertRect.Y+alertRect.H > 380 {
				t.Fatalf("%s: error alert bounds %+v clipped outside short viewport (h=380)", tc.name, alertRect)
			}
			footerRect, ok := tt.Find(tc.footerLbl)
			if !ok || footerRect.Y < 0 || footerRect.Y+footerRect.H > 380 {
				t.Fatalf("%s: footer bounds %+v clipped outside short viewport (h=380)", tc.name, footerRect)
			}
		})
	}
}

func TestLANUploadCommitPublishesWhileRestoreIsPending(t *testing.T) {
	a := newTestAppWithStore(t)
	jobs := make(chan func(), 8)
	a.dispatchFn = func(fn func()) { jobs <- fn }
	cfg := &model.Config{ID: "lan-before-failed-restore", Type: model.ConfigTypeLocal, Title: "LAN Upload"}
	prepared, err := store.PrepareConfigSaveNormalized(cfg)
	if err != nil {
		t.Fatal(err)
	}
	a.lanSessionID = 1
	a.lanModalOpen = true
	a.lanPendingQueue = []lanPendingUpload{{session: 1, prepared: prepared}}
	a.confirmPendingLANUpload()
	publish := takeUICompletion(t, jobs)
	a.storeRestorePending.Store(true)
	publish()
	if _, err := a.restoreBackup(a.store, []byte("invalid backup"), store.BackupRestoreMerge); err == nil {
		t.Fatal("expected fixture restore to fail")
	}
	a.storeRestorePending.Store(false)
	if a.findConfigByID(cfg.ID) == nil || a.lanConfirmBusy || len(a.lanPendingQueue) != 0 {
		t.Fatal("the already committed upload did not finish publishing")
	}
}

func TestEditChannelTVGShiftValidationAndPersistence(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"", true},
		{"  ", true},
		{"0", true},
		{"+0", true},
		{"-0", true},
		{"+8", true},
		{"-1", true},
		{"0.5", true},
		{"-0.5", true},
		{"+24", true},
		{"-24", true},
		{"+01:30", true},
		{"-02:15", true},
		{"24:00", true},
		{"+25", true},
		{"-25", true},
		{"24:01", true},
		{"+168:00", true},
		{"-168", true},
		{"168:01", false},
		{"-168.5", false},
		{"307445734561825861:00", false},
		{"12:60", false},
		{"abc", false},
		{"NaN", false},
		{"Inf", false},
		{"++1", false},
		{"1_0", false},
		{"+", false},
		{"-", false},
	} {
		if got := validateTVGShiftInput(tc.raw); got != tc.want {
			t.Errorf("validateTVGShiftInput(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	st := openMemoryStore(t)
	a := newAppWithStore(st)
	defer a.shutdown()
	a.settings.language = "简体中文"

	ch := model.Channel{
		model.KeyEntryID:    "ch-epg-shift",
		model.KeyName:       "CCTV-1",
		model.KeyGroupTitle: "央视",
		model.KeyURL:        "http://example.test/cctv1.m3u8",
		model.KeyTvgShift:   "+2",
	}
	ch.EnsureKey()
	cfg := &model.Config{
		ID:       "cfg-tvg-shift",
		Title:    "Shift Config",
		Type:     model.ConfigTypeLocal,
		Channels: []model.Channel{ch},
	}
	cfg.NormalizeDefaults()
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	a.setConfigs([]*model.Config{cfg})
	a.activeConfigID = cfg.ID

	// Opening the editor loads KeyTvgShift cleanly.
	a.openEditChannelModal(cfg.ID, cfg.Channels[0], false)
	if a.editChTvgShift != "+2" {
		t.Fatalf("editChTvgShift = %q, want +2", a.editChTvgShift)
	}

	// Render modal and confirm the EPG 时区偏移 (tvg-shift) field is present.
	tt := newUITester(t, a.view, fallbackWindowWidth, fallbackWindowHeight)
	tt.Frame()
	if _, ok := tt.Find("EPG 时区偏移 (tvg-shift)"); !ok {
		t.Fatalf("missing EPG 时区偏移 (tvg-shift) field in modal; texts=%q", tt.Texts())
	}

	// Invalid offset is rejected and keeps modal open.
	a.editChTvgShift = "307445734561825861:00"
	a.saveEditedChannel()
	if !a.editChModalOpen || a.editChError == "" {
		t.Fatalf("expected invalid tvg-shift to fail validation; open=%v err=%q", a.editChModalOpen, a.editChError)
	}

	// Valid offset persists through sync save.
	a.editChTvgShift = "-1.5"
	a.saveEditedChannel()
	if a.editChModalOpen || a.editChError != "" {
		t.Fatalf("saveEditedChannel failed: open=%v err=%q", a.editChModalOpen, a.editChError)
	}
	saved := mustStoredConfig(t, st, cfg.ID).Channels[0]
	if got := saved[model.KeyTvgShift]; got != "-1.5" {
		t.Fatalf("saved KeyTvgShift = %q, want -1.5", got)
	}

	// Async worker path preserves/updates KeyTvgShift via 3-way merge.
	w := editChannelSnapshotFor(mustStoredConfig(t, st, cfg.ID), saved)
	w.newTvgShift = "+0.5"
	next, _, err := runChannelEditWrite(st, w, channelEditForm{name: saved.Name(), rawURL: saved.URL(), group: saved.Group()})
	if err != nil || next == nil {
		t.Fatalf("runChannelEditWrite failed: next=%v err=%v", next, err)
	}
	if got := next.Channels[0][model.KeyTvgShift]; got != "+0.5" {
		t.Fatalf("async saved KeyTvgShift = %q, want +0.5", got)
	}
	*a.findConfigByID(cfg.ID) = *next
	a.bumpConfigRev(cfg.ID)

	// Clearing tvg-shift deletes the attribute from the channel.
	a.openEditChannelModal(cfg.ID, next.Channels[0], false)
	a.editChTvgShift = "  "
	a.saveEditedChannel()
	if a.editChModalOpen || a.editChError != "" {
		t.Fatalf("clear tvg-shift failed: open=%v err=%q", a.editChModalOpen, a.editChError)
	}
	cleared := mustStoredConfig(t, st, cfg.ID).Channels[0]
	if _, exists := cleared[model.KeyTvgShift]; exists {
		t.Fatalf("expected cleared KeyTvgShift to be removed, got %q", cleared[model.KeyTvgShift])
	}

	// Favorite edit path also persists KeyTvgShift.
	favCh := cleared.Clone()
	favKey := favCh.RecomputeKey()
	favCh[model.KeyEntryID] = favKey
	fav := model.Favorite{Key: favKey, Channel: favCh}
	if err := st.UpsertFavorite(fav); err != nil {
		t.Fatalf("UpsertFavorite: %v", err)
	}
	_ = a.reloadFavoritesFromStore()
	a.openEditChannelModal("", a.favorites[0].Channel, true)
	a.editChTvgShift = "+8"
	a.saveEditedChannel()
	if a.editChModalOpen || a.editChError != "" {
		t.Fatalf("favorite tvg-shift save failed: open=%v err=%q", a.editChModalOpen, a.editChError)
	}
	if got := a.favorites[0].Channel[model.KeyTvgShift]; got != "+8" {
		t.Fatalf("favorite KeyTvgShift = %q, want +8", got)
	}
}

func TestEditedRemoteEPGBindingSurvivesRefreshAndBackup(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	defer a.shutdown()
	provider := model.Channel{
		model.KeyName: "Provider", model.KeyURL: "https://example.test/live",
		model.KeyTvgID: "provider-id", model.KeyTvgShift: "+1",
	}
	other := model.Channel{
		model.KeyName: "Provider", model.KeyURL: "https://example.test/live",
		model.KeyTvgID: "other-id", model.KeyTvgShift: "+2",
	}
	cfg := &model.Config{
		ID: "epg-remote", Type: model.ConfigTypeRemote, RemoteURL: "https://example.test/list.m3u",
		Channels: []model.Channel{provider.Clone(), other.Clone()},
	}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatal(err)
	}
	cfg = a.findConfigByID(cfg.ID)
	entryID := cfg.Channels[0].EntryID()
	a.openEditChannelModal(cfg.ID, cfg.Channels[0], false)
	a.editChName, a.editChTvgID, a.editChTvgShift = "Renamed", "manual-id", "-5"
	a.saveEditedChannel()
	if a.editChModalOpen {
		t.Fatalf("edit failed: %q", a.editChError)
	}
	makeRefreshed := func() *model.Config {
		result := &model.Config{Channels: []model.Channel{other.Clone(), provider.Clone()}}
		result.Channels[0][model.KeyTvgShift] = "+4"
		result.Channels[1][model.KeyTvgShift] = "+7"
		return result
	}
	check := func(channels []model.Channel, wantID, wantShift string) {
		t.Helper()
		if len(channels) != 2 {
			t.Fatalf("expected two refreshed channels, got %d", len(channels))
		}
		if ch := channels[0]; ch[model.KeyTvgID] != "other-id" || ch[model.KeyTvgShift] != "+4" {
			t.Fatalf("provider-owned values were overridden on a different channel: %v", ch)
		}
		ch := channels[1]
		if ch.EntryID() != entryID || ch[model.KeyTvgID] != wantID || ch[model.KeyTvgShift] != wantShift {
			t.Fatalf("edit lost after refresh: %v", ch)
		}
	}
	if applied, err := a.applyRefreshResult(cfg.ID, a.configRevs[cfg.ID], nil, makeRefreshed(), nil); !applied || err != nil {
		t.Fatalf("apply refresh: applied=%v, error=%v", applied, err)
	}
	check(mustStoredConfig(t, st, cfg.ID).Channels, "manual-id", "-5")

	// Clear both overrides through the asynchronous worker's CAS path.
	base := mustStoredConfig(t, st, cfg.ID)
	w := editChannelSnapshotFor(base, base.Channels[1])
	w.newTvgID, w.newTvgShift = "", ""
	next, _, err := runChannelEditWrite(st, w, channelEditForm{
		name: base.Channels[1].Name(), rawURL: base.Channels[1].URL(), group: base.Channels[1].Group(),
	})
	if next == nil || err != nil {
		t.Fatalf("write cleared overrides: %v", err)
	}
	data, err := st.ExportBackup()
	if err != nil {
		t.Fatalf("export edited channels in v2 backup: %v", err)
	}
	restored := openMemoryStore(t)
	if _, err := restored.ImportBackup(data, store.BackupRestoreReplace); err != nil {
		t.Fatal(err)
	}
	base = mustStoredConfig(t, restored, cfg.ID)
	prep, err := a.prepareRefreshedConfig(restored, a.storeEpoch.Load(), base, makeRefreshed(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restored.SavePreparedConfigCAS(prep, base.Rev); err != nil {
		t.Fatal(err)
	}
	check(mustStoredConfig(t, restored, cfg.ID).Channels, "", "")
}

func TestChannelEditPreservesImportedShiftAndUpdatesPlayingEPG(t *testing.T) {
	start := time.Now().Add(-26 * time.Hour).Truncate(time.Second)
	stop := start.Add(2 * time.Hour)
	guide := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const dateFormat = "20060102150405 -0700"
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<tv><channel id="new-id"><display-name>New guide</display-name></channel>
			<programme channel="new-id" start="%s" stop="%s"><title>Updated guide</title></programme></tv>`,
			start.Format(dateFormat), stop.Format(dateFormat))
	}))
	defer guide.Close()
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	defer a.shutdown()
	cfg := &model.Config{ID: "playing-epg", Type: model.ConfigTypeLocal, EPGURL: guide.URL + "/guide.xml", Channels: []model.Channel{{
		model.KeyName: "News", model.KeyURL: "https://example.test/live",
		model.KeyTvgID: "old-id", model.KeyTvgName: "Old name", model.KeyTvgShift: "+999",
	}}}
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatal(err)
	}
	cfg = a.findConfigByID(cfg.ID)
	a.player.configID = cfg.ID
	a.player.sessionActive = true
	a.player.channel = cfg.Channels[0].Clone()
	a.player.playlist = cfg.Channels
	a.settings.enableEPG = false
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.player.epgCancel = cancel

	a.openEditChannelModal(cfg.ID, cfg.Channels[0], false)
	a.editChName = "Renamed news"
	a.saveEditedChannel()
	if a.editChModalOpen || cfg.Channels[0][model.KeyTvgShift] != "+999" {
		t.Fatalf("name-only edit rejected or changed the imported shift: %q", a.editChError)
	}
	if ctx.Err() != nil {
		t.Fatal("unrelated edit canceled the guide lookup")
	}

	a.settings.enableEPG = true
	updates := make(chan func(), 16)
	a.dispatchFn = func(fn func()) { updates <- fn }
	a.openEditChannelModal(cfg.ID, cfg.Channels[0], false)
	a.editChTvgID, a.editChTvgName, a.editChTvgShift = "new-id", "", "+25"
	a.saveEditedChannel()
	if a.editChModalOpen || ctx.Err() != context.Canceled {
		t.Fatalf("EPG edit did not cancel the old lookup: form=%q, context=%v", a.editChError, ctx.Err())
	}
	for _, ch := range []model.Channel{a.activeRouteChannel(), a.player.playlist[0]} {
		if ch[model.KeyTvgID] != "new-id" || ch[model.KeyTvgName] != "" || ch[model.KeyTvgShift] != "+25" {
			t.Fatalf("playback snapshot still has stale guide metadata: %v", ch)
		}
	}
	drainDispatchUntil(t, updates, 5*time.Second, func() bool { return !a.player.epgLoading })
	res := a.player.epgResult
	if res == nil || len(res.Programs) != 1 || res.Programs[0].Title != "Updated guide" ||
		!res.Programs[0].Start.Equal(start.Add(25*time.Hour)) {
		t.Fatalf("live reload did not use the new EPG binding and shift: %+v", res)
	}
}

func TestValidCustomHeaderLinesHostPort(t *testing.T) {
	for _, tc := range []struct {
		raw         string
		allowEquals bool
		want        bool
	}{
		{"Host: virtual.example.test:080", true, true},
		{"Host: virtual.example.test:00443", true, true},
		{"Host: [::1]:08080", true, true},
		{"Host=virtual.example.test:080", true, true},
		{"Host=[::1]:08080", true, true},
		{"Host: virtual.example.test:080", false, true},
		{"Host:", false, true},
		{"Host:", true, false},
		{"Host: virtual.example.test:", true, false},
		{"Host: virtual.example.test:0", true, false},
		{"Host: virtual.example.test:65536", true, false},
		{"Host: user@virtual.example.test", true, false},
		{"Host: virtual.example.test/path", true, false},
	} {
		if got := validCustomHeaderLines(tc.raw, tc.allowEquals); got != tc.want {
			t.Errorf("validCustomHeaderLines(%q, allowEquals=%v) = %v, want %v", tc.raw, tc.allowEquals, got, tc.want)
		}
	}
}

func BenchmarkProjectModalSignals_AllClosed(b *testing.B) {
	a := newApp()
	cfgs := make([]*model.Config, 64)
	for i := range cfgs {
		c := &model.Config{
			ID:           fmt.Sprintf("cfg-%03d", i),
			Title:        fmt.Sprintf("Subscription %03d", i),
			Type:         model.ConfigTypeRemote,
			RemoteURL:    fmt.Sprintf("https://example.test/sub-%03d.m3u", i),
			ChannelCount: 200,
			Selected:     i == 0,
		}
		c.NormalizeDefaults()
		cfgs[i] = c
	}
	a.setConfigs(cfgs)
	favs := make([]model.Favorite, 120)
	for i := range favs {
		ch := model.Channel{
			model.KeyName: fmt.Sprintf("Fav %03d", i),
			model.KeyURL:  fmt.Sprintf("https://example.test/live/%03d.m3u8", i),
		}
		favs[i] = model.Favorite{Key: ch.Key(), Channel: ch}
	}
	a.favorites = favs
	a.userProxies = []model.UserProxy{
		{ID: "proxy-1", Name: "HK", Type: "SOCKS5", Host: "127.0.0.1", Port: "1080"},
	}

	var ws *windowSignals
	var fs *modalFormSignals
	tt := newUITester(b, a.mountWindowUI(windowMain, func(w *windowSignals) {
		a.ensureModalSignals(w)
		ws = w
		fs = newModalFormSignals()
		a.watchModalSignals(w, fs)
	}), 1024, 768)
	tt.Frame()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		a.projectModalSignals(ws, fs)
	}
}

func BenchmarkMergeSourcePickerRender(b *testing.B) {
	a := newApp()
	cfgs := make([]*model.Config, 160)
	selected := make([]string, 0, 50)
	for i := range cfgs {
		id := fmt.Sprintf("cfg-%03d", i)
		c := &model.Config{
			ID:           id,
			Title:        fmt.Sprintf("Source %03d", i),
			Type:         model.ConfigTypeRemote,
			RemoteURL:    fmt.Sprintf("https://example.test/%03d.m3u", i),
			ChannelCount: 100 + i,
			Selected:     i == 0,
		}
		c.NormalizeDefaults()
		cfgs[i] = c
		if i%3 == 0 && len(selected) < 50 {
			selected = append(selected, id)
		}
	}
	a.setConfigs(cfgs)
	a.addModalOpen = true
	a.addTabIndex = 5 // Merge tab
	a.mergeSelectedIDs = slices.Clone(selected)

	var fs *modalFormSignals
	tt := newUITester(b, a.mountWindowUI(windowMain, func(w *windowSignals) {
		applyAPTVTheme(w, false)
		a.ensureModalSignals(w)
		fs = newModalFormSignals()
		a.watchModalSignals(w, fs)
		a.renderMergeSourcePicker(w, fs, "bench-merge", "聚合来源", nil, func() bool { return false })
	}), 1024, 900)
	tt.Frame()

	selA := slices.Clone(selected)
	selB := slices.Clone(selected)
	selB[0], selB[len(selB)-1] = selB[len(selB)-1], selB[0]

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%2 == 0 {
			fs.mergeSelected.Set(selB)
		} else {
			fs.mergeSelected.Set(selA)
		}
		tt.Frame()
	}
}

func BenchmarkSnapshotFavoriteForEdit_5k(b *testing.B) {
	a := newApp()
	const n = 5000
	favs := make([]model.Favorite, n)
	for i := range favs {
		ch := model.Channel{
			model.KeyName:          fmt.Sprintf("Fav Channel %04d", i),
			model.KeyURL:           fmt.Sprintf("https://example.test/live/%04d.m3u8", i),
			model.KeyGroupTitle:    fmt.Sprintf("Group %02d", i%25),
			model.KeyTvgID:         fmt.Sprintf("epg-%04d", i),
			model.KeyTvgLogo:       fmt.Sprintf("https://img.example.test/%04d.png", i),
			model.KeyHTTPUserAgent: "KankanPlayer/1.0",
		}
		key := ch.RecomputeKey()
		ch[model.KeyEntryID] = key
		favs[i] = model.Favorite{Key: key, Channel: ch, Seq: i}
	}
	a.favorites = favs
	targetKey := favs[n/2].Key

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		a.snapshotFavoriteForEdit(targetKey)
	}
}

var benchProbeKeySink string

func BenchmarkChannelProbeCacheKeyForURL(b *testing.B) {
	a := newApp()
	cfg := &model.Config{
		ID:        "cfg-probe-bench",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://example.test/list.m3u",
	}
	cfg.NormalizeDefaults()
	chDefault := model.Channel{
		model.KeyName: "CCTV-1",
		model.KeyURL:  "https://stream.example.test/cctv1/index.m3u8",
	}
	chCustom := model.Channel{
		model.KeyName:          "CCTV-5+",
		model.KeyURL:           "rtsp://stream.example.test/cctv5p/live",
		model.KeyHTTPReferrer:  "https://origin.example.test/",
		model.KeyHTTPUserAgent: "CustomPlayer/2.0",
		model.KeyHTTPHeader:    "X-Token: abc123\nX-Region: hk",
	}
	a.settings.rtspOverTCP = true

	b.Run("DefaultInPass", func(b *testing.B) {
		for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
			b.Setenv(k, "")
		}
		endPass := a.beginRemoteLogoRenderPass()
		defer endPass()
		url := chDefault.URL()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			benchProbeKeySink = a.channelProbeCacheKeyForURL(cfg, chDefault, url)
		}
	})

	b.Run("CustomHeadersRTSP", func(b *testing.B) {
		endPass := a.beginRemoteLogoRenderPass()
		defer endPass()
		url := chCustom.URL()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			benchProbeKeySink = a.channelProbeCacheKeyForURL(cfg, chCustom, url)
		}
	})

	b.Run("RemoteLogoSysProxyScope_WithEnv", func(b *testing.B) {
		b.Setenv("HTTP_PROXY", "http://127.0.0.1:7890")
		b.Setenv("HTTPS_PROXY", "http://127.0.0.1:7890")
		b.Setenv("NO_PROXY", "localhost,127.0.0.1,.local")
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			benchProbeKeySink = remoteLogoSysProxyScope()
		}
	})
}

func TestMergeConfigPickerEscapeClearsThenCloses(t *testing.T) {
	cases := []struct {
		name   string
		render func(a *app)
	}{
		{
			name:   "fallback-sheet",
			render: func(a *app) { a.renderAddConfigModal() },
		},
		{
			name:   "independent-window",
			render: func(a *app) { a.configFormWindowView() },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newApp()
			a.configs = []*model.Config{
				{ID: "src-1", Title: "CCTV 源", Type: model.ConfigTypeLocal},
				{ID: "src-2", Title: "卫视频道", Type: model.ConfigTypeLocal},
			}
			a.addModalOpen = true
			a.addTabIndex = 3

			tt := newUITester(t, func() {
				tc.render(a)
			}, 760, 560)
			tt.Frame()

			if err := tt.Click("选择要聚合的配置（按选择顺序优先）"); err != nil {
				t.Fatalf("%s: click merge source search bar: %v", tc.name, err)
			}
			tt.Type("CCTV")
			tt.Frame()

			if a.mergeSearchQuery != "CCTV" {
				t.Fatalf("%s: mergeSearchQuery = %q, want %q", tc.name, a.mergeSearchQuery, "CCTV")
			}
			if !a.addModalOpen {
				t.Fatalf("%s: modal closed unexpectedly while typing", tc.name)
			}

			// First Escape clears the non-empty query without closing the modal.
			tt.Key(0, ui.KeyEscape)
			tt.Frame()
			if a.mergeSearchQuery != "" {
				t.Fatalf("%s: first Escape left mergeSearchQuery = %q, want empty", tc.name, a.mergeSearchQuery)
			}
			if !a.addModalOpen {
				t.Fatalf("%s: first Escape closed modal instead of clearing query", tc.name)
			}

			// Second Escape with an empty query bubbles up and closes the modal.
			tt.Key(0, ui.KeyEscape)
			tt.Frame()
			if a.addModalOpen {
				t.Fatalf("%s: second Escape failed to close modal while search bar was empty", tc.name)
			}
		})
	}
}

func TestAddConfigBusyGuardsEscapeAndBackdrop(t *testing.T) {
	t.Run("independent-window-escape", func(t *testing.T) {
		a := newApp()
		a.addModalOpen = true
		a.addModalBusy = true
		a.addTabIndex = 0

		tt := newUITester(t, func() {
			a.configFormWindowView()
		}, 760, 560)
		tt.Frame()

		tt.Key(0, ui.KeyEscape)
		tt.Frame()
		if !a.addModalOpen || !a.addModalBusy {
			t.Fatalf("Escape dismissed busy Add Config window: open=%v busy=%v", a.addModalOpen, a.addModalBusy)
		}

		// Explicit Cancel button still cancels and closes while busy.
		if err := tt.Click("取消"); err != nil {
			t.Fatalf("Cancel button click failed: %v", err)
		}
		tt.Frame()
		if a.addModalOpen || a.addModalBusy {
			t.Fatalf("Cancel button did not close busy Add Config window: open=%v busy=%v", a.addModalOpen, a.addModalBusy)
		}

		// Once reopened and idle, Escape closes cleanly.
		a.addModalOpen = true
		a.addModalBusy = false
		a.publishUI(changeModal)
		tt.Frame()

		tt.Key(0, ui.KeyEscape)
		tt.Frame()
		if a.addModalOpen {
			t.Fatal("Escape did not close idle Add Config window")
		}
	})

	t.Run("fallback-sheet-escape-and-backdrop", func(t *testing.T) {
		a := newApp()
		a.addModalOpen = true
		a.addModalBusy = true
		a.addTabIndex = 0
		a.formAdvancedOpen = true

		tt := newUITester(t, func() {
			a.renderAddConfigModal()
		}, 800, 440)
		tt.Frame()

		// Scroll the busy fallback sheet and verify a scrolled control moved.
		findY := func(label string) float32 {
			r, ok := tt.Find(label)
			if !ok {
				t.Fatalf("find %q failed", label)
			}
			return r.Y
		}
		yBeforeScroll := findY("订阅地址 *")
		for range 8 {
			tt.Scroll(ui.Point{X: 400, Y: 220}, 0, -120)
			tt.Frame()
		}
		yAfterScroll := findY("订阅地址 *")
		if yAfterScroll >= yBeforeScroll {
			// Fall back to positive delta if platform scroll convention is inverted.
			for range 12 {
				tt.Scroll(ui.Point{X: 400, Y: 220}, 0, 120)
				tt.Frame()
			}
			yAfterScroll = findY("订阅地址 *")
		}
		if yAfterScroll == yBeforeScroll {
			t.Fatalf("failed to scroll busy fallback Add Config sheet: y stayed %v", yBeforeScroll)
		}

		// Escape must not dismiss or reset scroll while busy.
		tt.Key(0, ui.KeyEscape)
		tt.Frame()
		if !a.addModalOpen || !a.addModalBusy {
			t.Fatalf("Escape dismissed busy fallback Add Config sheet: open=%v busy=%v", a.addModalOpen, a.addModalBusy)
		}
		if !tt.HasText("取消") {
			t.Fatal("busy fallback Add Config sheet disappeared after Escape")
		}
		if got := findY("订阅地址 *"); got != yAfterScroll {
			t.Fatalf("Escape reset busy fallback Add Config sheet scroll: y=%v, want %v (before=%v)", got, yAfterScroll, yBeforeScroll)
		}

		// Clicking the backdrop outside the modal must not dismiss or reset scroll while busy.
		tt.ClickAt(ui.Point{X: 8, Y: 8})
		tt.Frame()
		if !a.addModalOpen || !a.addModalBusy {
			t.Fatalf("backdrop click dismissed busy fallback Add Config sheet: open=%v busy=%v", a.addModalOpen, a.addModalBusy)
		}
		if !tt.HasText("取消") {
			t.Fatal("busy fallback Add Config sheet disappeared after backdrop click")
		}
		if got := findY("订阅地址 *"); got != yAfterScroll {
			t.Fatalf("backdrop click reset busy fallback Add Config sheet scroll: y=%v, want %v (before=%v)", got, yAfterScroll, yBeforeScroll)
		}

		// Once idle, backdrop click dismisses cleanly.
		a.addModalBusy = false
		a.publishUI(changeModal)
		tt.Frame()

		tt.ClickAt(ui.Point{X: 8, Y: 8})
		tt.Frame()
		if a.addModalOpen {
			t.Fatal("backdrop click did not dismiss idle fallback Add Config sheet")
		}
	})
}

func TestEditChannelBusyDisablesHeadersAndCatchup(t *testing.T) {
	a := newApp()
	a.editChModalOpen = true
	a.editChCfgID = "cfg-1"
	a.editChName = "CCTV-1"
	a.editChURL = "http://example.com/live.m3u8"
	a.editChHeaders = "X-Initial: 1"
	a.editChCatchup = "default"

	editGen := a.editChannelModalGen()
	if !a.beginModalWrite(modalWriteEditChannel, editGen) {
		t.Fatal("failed to mark edit channel write in flight")
	}
	t.Cleanup(func() {
		a.endModalWrite(modalWriteEditChannel, editGen)
	})

	tt := newUITester(t, func() {
		a.renderEditChannelModal()
	}, 760, 720)
	tt.Frame()

	// Scroll the 310px modal body down so both custom headers and catchup select are in view.
	for range 4 {
		tt.Scroll(ui.Point{X: 380, Y: 320}, 0, 140)
		tt.Frame()
	}

	// While edit save is in flight, both custom headers and catchup select must be disabled.
	_ = tt.Click("自定义请求头 (每行 Key: Value)")
	tt.Type("\nX-Mutated: 2")
	tt.Frame()
	if a.editChHeaders != "X-Initial: 1" {
		t.Fatalf("editChHeaders mutated while busy: got %q, want %q", a.editChHeaders, "X-Initial: 1")
	}

	_ = tt.Click("default")
	tt.Frame()
	if tt.HasText("append") {
		t.Fatal("catchup select opened dropdown while edit channel save was busy")
	}
	if a.editChCatchup != "default" {
		t.Fatalf("editChCatchup mutated while busy: got %q, want %q", a.editChCatchup, "default")
	}

	// Once the write completes, headers and catchup become interactive again.
	a.endModalWrite(modalWriteEditChannel, editGen)
	a.publishUI(changeModal)
	tt.Frame()

	if err := tt.Click("自定义请求头 (每行 Key: Value)"); err != nil {
		t.Fatalf("click custom headers after busy cleared: %v", err)
	}
	tt.Type("2")
	tt.Frame()
	if a.editChHeaders == "X-Initial: 1" {
		t.Fatal("editChHeaders remained disabled after edit channel save finished")
	}
	if err := tt.Click("default"); err != nil {
		t.Fatalf("click catchup select after busy cleared: %v", err)
	}
	tt.Frame()
	if !tt.HasText("append") {
		t.Fatal("catchup select did not open dropdown after edit channel save finished")
	}
	if err := tt.Click("append"); err != nil {
		t.Fatalf("select catchup option after busy cleared: %v", err)
	}
	tt.Frame()
	if a.editChCatchup != "append" {
		t.Fatalf("editChCatchup = %q, want %q after selecting option", a.editChCatchup, "append")
	}
}

func TestLocalizationWiringSniffDetailAndBatchHLSError(t *testing.T) {
	// 1. SniffOutcomeRejected detail is translated via i18n.TranslateSniffDetail.
	a := newApp()
	a.settings.language = "en"
	a.formURL = "http://example.com/live"
	a.applyRemoteLinkOutcome(a.formURL, source.SniffOutcome{
		Kind:       source.SniffOutcomeRejected,
		StatusCode: 404,
		Detail:     "服务器返回异常状态码 HTTP 404",
	}, "Failed: ")
	if got, want := a.formError, "Failed: Server returned unexpected status code HTTP 404"; got != want {
		t.Fatalf("applyRemoteLinkOutcome formError = %q, want %q", got, want)
	}

	// 2. Batch add HLS single-stream error uses localized catalog string.
	aBatch := newApp()
	aBatch.settings.language = "en"
	localCfg := &model.Config{ID: "local-1", Title: "Local", Type: model.ConfigTypeLocal}
	aBatch.configs = []*model.Config{localCfg}
	aBatch.configsByID = map[string]*model.Config{"local-1": localCfg}
	aBatch.channelModalOpen = true
	aBatch.channelModalCfgID = "local-1"
	aBatch.chFormBatchText = "#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:6.0,\nseg0.ts\n"
	aBatch.submitBatchChannelsAsync()
	if got, want := aBatch.channelFormError, "Input is a single HLS stream, not a channel list"; got != want {
		t.Fatalf("submitBatchChannelsAsync HLS error = %q, want %q", got, want)
	}
}

func TestCommitAddModalPreparedConfigAutoActivatesOnlyWhenNoActiveConfig(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "kankan.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	a := newAppWithStore(st)
	defer a.shutdown()
	jobs := make(chan func(), 16)
	a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})
	drain := func() {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for len(jobs) == 0 {
			select {
			case fn := <-jobs:
				fn()
				return
			case <-deadline:
				t.Fatal("timed out waiting for commit completion")
			}
		}
		for len(jobs) > 0 {
			(<-jobs)()
		}
	}

	// 1. With no active config, adding the first config activates it immediately.
	first := &model.Config{
		ID:       "cfg-first",
		Title:    "First Sub",
		Type:     model.ConfigTypeRemote,
		Channels: []model.Channel{{model.KeyName: "Ch 1", model.KeyURL: "http://127.0.0.1/1.ts"}},
	}
	prep1, err := store.PrepareConfigSaveNormalized(first)
	if err != nil {
		t.Fatalf("PrepareConfigSaveNormalized(first): %v", err)
	}
	seq1 := a.beginAddConfigSubmit()
	a.commitAddModalPreparedConfig(a.storeEpoch.Load(), a.addModalGen, seq1, prep1, nil, false, "", func(saved *model.Config) string {
		return "added " + saved.Title
	})
	drain()
	a.waitStoreWrites(2 * time.Second)
	if a.activeConfigID != "cfg-first" {
		t.Fatalf("after first config add: activeConfigID = %q, want %q", a.activeConfigID, "cfg-first")
	}

	// 2. With an active config already selected, adding a second config preserves it.
	second := &model.Config{
		ID:       "cfg-second",
		Title:    "Second Sub",
		Type:     model.ConfigTypeRemote,
		Channels: []model.Channel{{model.KeyName: "Ch 2", model.KeyURL: "http://127.0.0.1/2.ts"}},
	}
	prep2, err := store.PrepareConfigSaveNormalized(second)
	if err != nil {
		t.Fatalf("PrepareConfigSaveNormalized(second): %v", err)
	}
	seq2 := a.beginAddConfigSubmit()
	a.commitAddModalPreparedConfig(a.storeEpoch.Load(), a.addModalGen, seq2, prep2, nil, false, "", func(saved *model.Config) string {
		return "added " + saved.Title
	})
	drain()
	a.waitStoreWrites(2 * time.Second)
	if a.activeConfigID != "cfg-first" {
		t.Fatalf("after second config add: activeConfigID = %q, want preserved %q", a.activeConfigID, "cfg-first")
	}
}

func TestSnapshotFavoriteForEditDestinationLookupAndConflict(t *testing.T) {
	a := newTestAppWithStore(t)
	a.settings.language = "简体中文"

	for i := range 40 {
		ch := model.Channel{
			model.KeyName:       fmt.Sprintf("Fav-%02d", i),
			model.KeyURL:        fmt.Sprintf("http://127.0.0.1/fav-%02d.ts", i),
			model.KeyGroupTitle: "News",
		}
		if _, err := a.store.ToggleFavorite(ch); err != nil {
			t.Fatalf("ToggleFavorite(%d): %v", i, err)
		}
	}
	if err := a.reloadFavoritesFromStore(); err != nil {
		t.Fatalf("reloadFavoritesFromStore: %v", err)
	}
	if len(a.favorites) != 40 {
		t.Fatalf("favorites len = %d, want 40", len(a.favorites))
	}

	srcOrig := a.favorites[5]
	dstOrig := a.favorites[25]
	a.snapshotFavoriteForEdit(srcOrig.Key)

	// Source snapshot is cloned & isolated from live channel map.
	gotSrc, ok := a.favoriteEditSnapshot()
	if !ok || gotSrc.Key != srcOrig.Key {
		t.Fatalf("favoriteEditSnapshot() = (%+v, %v), want key %q", gotSrc, ok, srcOrig.Key)
	}
	gotSrc.Channel[model.KeyName] = "MutatedCopy"
	if a.favorites[5].Channel.Name() == "MutatedCopy" {
		t.Fatal("favoriteEditSnapshot shared Channel map with live favorite")
	}

	// Destination snapshot resolves lazily in O(1), clones only the requested row, and handles missing & self keys.
	if got := a.favoriteEditDestinationSnapshot("does-not-exist"); got != nil {
		t.Fatalf("missing key returned %+v, want nil", got)
	}
	selfSnap := a.favoriteEditDestinationSnapshot(srcOrig.Key)
	if selfSnap == nil || selfSnap.Key != srcOrig.Key {
		t.Fatalf("self destination snapshot = %+v, want %q", selfSnap, srcOrig.Key)
	}
	dstSnap := a.favoriteEditDestinationSnapshot(dstOrig.Key)
	if dstSnap == nil || dstSnap.Key != dstOrig.Key || dstSnap.Channel.Name() != dstOrig.Channel.Name() {
		t.Fatalf("destination snapshot = %+v, want %+v", dstSnap, dstOrig)
	}
	dstSnap.Channel[model.KeyGroupTitle] = "MutatedDest"
	if a.favorites[25].Channel.Group() == "MutatedDest" {
		t.Fatal("favoriteEditDestinationSnapshot shared Channel map with live favorite")
	}

	// Concurrent modification of the destination row in SQLite must still be caught as ErrFavoriteConflict.
	dstMutated := dstOrig.Channel.Clone()
	dstMutated[model.KeyTvgLogo] = "http://127.0.0.1/concurrent-logo.png"
	if _, err := a.store.MergeOrUpdateFavoriteChecked(dstOrig.Key, dstOrig, model.Favorite{
		Key: dstOrig.Key, Channel: dstMutated, Seq: dstOrig.Seq, CreatedAt: dstOrig.CreatedAt,
	}, nil); err != nil {
		t.Fatalf("concurrent destination update failed: %v", err)
	}

	expected, _ := a.favoriteEditSnapshot()
	updatedCh := dstOrig.Channel.Clone()
	updatedCh[model.KeyEntryID] = dstOrig.Key
	updatedFav := model.Favorite{Key: dstOrig.Key, Channel: updatedCh, Seq: expected.Seq, CreatedAt: expected.CreatedAt}
	if err := a.saveFavoriteChecked(srcOrig.Key, expected, updatedFav); !errors.Is(err, store.ErrFavoriteConflict) {
		t.Fatalf("saveFavoriteChecked with mutated destination: err = %v, want store.ErrFavoriteConflict", err)
	}

	// Merging onto an unmodified destination succeeds cleanly.
	cleanDst := a.favorites[30]
	updatedCleanCh := cleanDst.Channel.Clone()
	updatedCleanCh[model.KeyEntryID] = cleanDst.Key
	updatedCleanFav := model.Favorite{Key: cleanDst.Key, Channel: updatedCleanCh, Seq: expected.Seq, CreatedAt: expected.CreatedAt}
	if err := a.saveFavoriteChecked(srcOrig.Key, expected, updatedCleanFav); err != nil {
		t.Fatalf("saveFavoriteChecked onto clean destination: unexpected err = %v", err)
	}
}
