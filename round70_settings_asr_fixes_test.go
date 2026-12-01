package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/subtitle"
)

// round70ASRTestApp builds a headless app whose dispatch hook is bound, so
// deleteASRModelAsync takes its asynchronous path exactly like the live UI.
// queued holds every callback the delete goroutine hands to the UI thread.
type round70ASRTestApp struct {
	app    *app
	mu     sync.Mutex
	queued chan func()
	scopes []windowScope
}

func newRound70ASRTestApp(t *testing.T) *round70ASRTestApp {
	t.Helper()
	a := &app{
		settings: uiSettings{language: "简体中文"},
		store:    openMemoryStore(t),
		configs:  []*model.Config{{ID: "source", Title: "Test Playlist"}},
	}
	a.player.channel = model.Channel{
		model.KeyName:       "Channel",
		model.KeyGroupTitle: "News",
		model.KeyURL:        "https://example.test/live.m3u8",
	}
	a.player.configID = "source"
	a.player.sessionActive = true
	t.Cleanup(a.clearPlayerExtra)

	ta := &round70ASRTestApp{app: a, queued: make(chan func(), 8)}
	a.dispatchFn = func(fn func()) {
		ta.queued <- fn
	}
	a.dispatchScopedFn = func(scope windowScope, fn func()) {
		ta.mu.Lock()
		ta.scopes = append(ta.scopes, scope)
		ta.mu.Unlock()
		ta.queued <- fn
	}
	a.invalidateScopeFn = func(scope windowScope) {
		ta.mu.Lock()
		ta.scopes = append(ta.scopes, scope)
		ta.mu.Unlock()
	}
	return ta
}

func (ta *round70ASRTestApp) completeDelete(t *testing.T) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for ta.app.asrDeleteRunning() {
		select {
		case fn := <-ta.queued:
			fn()
		case <-timeout:
			t.Fatal("the delete goroutine never dispatched its completion")
		}
	}
}

func (ta *round70ASRTestApp) tookScopes() []windowScope {
	ta.mu.Lock()
	defer ta.mu.Unlock()
	return append([]windowScope(nil), ta.scopes...)
}

func (ta *round70ASRTestApp) sawScope(want windowScope) bool {
	for _, scope := range ta.tookScopes() {
		if scope&want == want {
			return true
		}
	}
	return false
}

// installASRFiles puts an installed model for spec.ID under a temp
// KANKAN_ASR_MODEL_DIR so the real DeleteASRModel succeeds.
func installASRFiles(t *testing.T, id string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("KANKAN_ASR_MODEL_DIR", dir)
	catalog := subtitle.BuiltinASRModels()
	var spec subtitle.ASRModelSpec
	for _, m := range catalog {
		if m.ID == id {
			spec = m
		}
	}
	if spec.ID == "" {
		t.Fatalf("ASR model %q not in catalog", id)
	}
	staged := filepath.Join(dir, spec.ID+".v1")
	if err := os.MkdirAll(staged, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "tokens.txt"), []byte("token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The delete path resolves the model's own directory name; stage that too.
	if err := os.MkdirAll(filepath.Join(dir, spec.ID), 0o700); err != nil {
		t.Fatal(err)
	}
}

func round70ASRSpec(t *testing.T, id string) subtitle.ASRModelSpec {
	t.Helper()
	for _, m := range subtitle.BuiltinASRModels() {
		if m.ID == id {
			return m
		}
	}
	t.Fatalf("ASR model %q not in catalog", id)
	return subtitle.ASRModelSpec{}
}

// persistedASRModelName reads the ASR model back from kv_settings, which is what
// the next launch restores.
func persistedASRModelName(t *testing.T, a *app) string {
	t.Helper()
	raw, ok, err := a.store.GetSetting(kvKeyUIState)
	if err != nil {
		t.Fatalf("GetSetting: %v", err)
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return ""
	}
	var dto persistedSettingsDTO
	if err := json.Unmarshal([]byte(raw), &dto); err != nil {
		t.Fatalf("decode persisted settings: %v", err)
	}
	return dto.ASRModelName
}

// TestRound70DeleteASRModelAsyncRefreshesSelectionState pins BUG-172: the async delete
// completion used to assign a.settings.asrModelName outside settingsWindowView's
// prevSettings diff, so the deleted model stayed in kv_settings, the translator
// kept its stale source language, a live subtitle session kept capturing against
// deleted files, and the Player/Split windows were never repainted.
func TestRound70DeleteASRModelAsyncRefreshesSelectionState(t *testing.T) {
	installASRFiles(t, "mandarin")
	ta := newRound70ASRTestApp(t)
	a := ta.app
	a.settings.asrModelName = "中文流式"
	if err := a.persistUIState(); err != nil {
		t.Fatalf("seed persistUIState: %v", err)
	}
	if got := persistedASRModelName(t, a); got != "中文流式" {
		t.Fatalf("seeded persisted ASR model = %q, want 中文流式", got)
	}

	// A live subtitle session is running with translation enabled: both the
	// session restart and the translator resync must fire.
	a.player.subtitleMode = 3
	a.player.subSession = subtitle.NewLiveASRSession(subtitle.LiveASRConfig{
		ModelID:   "mandarin",
		StreamURL: "https://example.test/live.m3u8",
	}, nil)
	oldSession := a.player.subSession
	captureCtx, cancelCapture := context.WithCancel(context.Background())
	t.Cleanup(cancelCapture)
	a.player.subASRCancel = cancelCapture
	before := a.player.subTransGen

	a.deleteASRModelAsync(round70ASRSpec(t, "mandarin"), "中文流式")
	ta.completeDelete(t)

	if a.settings.asrModelName != "未选择" {
		t.Errorf("in-memory asrModelName = %q, want 未选择", a.settings.asrModelName)
	}
	if got := persistedASRModelName(t, a); got != "未选择" {
		t.Errorf("persisted asrModelName = %q, want 未选择 (BUG-172: the delete never saved)", got)
	}
	if a.player.subTransGen == before {
		t.Error("syncSubtitleTranslator did not run: subTransGen unchanged")
	}
	// startCurrentLiveSubtitleSession tears the old session down and leaves an
	// inert handle, because no ASR model is selected any more.
	if captureCtx.Err() != context.Canceled || a.player.subASRCancel != nil {
		t.Error("live ASR capture still armed after the selected model was deleted")
	}
	if a.player.subSession == oldSession {
		t.Error("live subtitle session still points to the deleted model")
	}
	if !ta.sawScope(winScopeSettings | winScopePlayer | winScopeSplit) {
		t.Errorf("invalidated scopes = %v, want Settings, Player and Split together", ta.tookScopes())
	}
}

// TestRound70DeleteASRModelAsyncLeavesOtherSelectionAlone keeps the fix narrow: deleting
// a model that is not the active one must not clear the selection, touch the
// translator or rewrite the persisted settings.
func TestRound70DeleteASRModelAsyncLeavesOtherSelectionAlone(t *testing.T) {
	installASRFiles(t, "mandarin")
	ta := newRound70ASRTestApp(t)
	a := ta.app
	a.settings.asrModelName = "英语流式"
	a.player.subtitleMode = 2
	before := a.player.subTransGen

	a.deleteASRModelAsync(round70ASRSpec(t, "mandarin"), "中文流式")
	ta.completeDelete(t)

	if a.settings.asrModelName != "英语流式" {
		t.Errorf("asrModelName = %q, want the untouched 英语流式", a.settings.asrModelName)
	}
	if a.player.subTransGen != before {
		t.Error("deleting an unrelated model resynced the translator")
	}
}

// TestRound70ApplyDeletedASRModelSelectionPersistenceFailure checks the error branch the
// async path shares with the settings diff: a failing store write must surface as
// a Settings-scoped notice instead of being swallowed.
func TestRound70ApplyDeletedASRModelSelectionPersistenceFailure(t *testing.T) {
	a := &app{settings: uiSettings{language: "简体中文", asrModelName: "中文流式"}}
	a.dispatchFn = func(fn func()) { fn() }
	a.dispatchScopedFn = func(_ windowScope, fn func()) { fn() }
	store := openMemoryStore(t)
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	a.store = store

	a.applyDeletedASRModelSelection("中文流式")

	if a.settings.asrModelName != "未选择" {
		t.Errorf("asrModelName = %q, want 未选择", a.settings.asrModelName)
	}
	found := false
	for _, n := range a.scopedNotices {
		if n.scope == winScopeSettings && strings.Contains(n.toast.Title, "保存设置失败") {
			found = true
		}
	}
	if !found {
		t.Errorf("scopedNotices = %+v, want a Settings-scoped 保存设置失败 notice", a.scopedNotices)
	}
}
