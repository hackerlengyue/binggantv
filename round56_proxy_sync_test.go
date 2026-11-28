package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/epg"
	"kankan/internal/model"
	"kankan/internal/store"
)

// Round 56 (Audit R4 #2): a named proxy deleted in Settings while a config form
// stayed open must never be resurrected by that form's Save.
//
// Round 56 (Reviewer 9 P1 / P2, Audit Q): the same must hold for the async Add Config
// commits, an open form's proxy picker must not go blank, and the Settings EPG cache
// listing must not hit the disk on every frame.

func TestRound56ProxySyncEditFormDoesNotResurrectDeletedProxy(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	t.Cleanup(func() { a.shutdown() })

	if _, err := st.SaveUserProxy(model.UserProxy{
		ID:   "px-r56",
		Name: "香港线路",
		Type: "HTTP",
		Host: "127.0.0.1",
		Port: "7890",
	}); err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}

	if err := a.saveAndActivateConfig(&model.Config{
		ID:      "cfg-r56",
		Title:   "代理配置",
		Type:    model.ConfigTypeLocal,
		ProxyID: "px-r56",
	}, true); err != nil {
		t.Fatalf("saveAndActivateConfig: %v", err)
	}
	a.reloadFromStore()

	// 1. Open the edit form: it captures the named proxy the config is bound to.
	a.openEditConfigModal(a.findConfigByID("cfg-r56"))
	if !a.editCfgModalOpen {
		t.Fatalf("edit form did not open: %q", a.editCfgError)
	}
	if a.editCfgProxyID != "px-r56" {
		t.Fatalf("edit form proxy choice = %q, want px-r56", a.editCfgProxyID)
	}

	// 2. Delete that proxy in Settings while the form stays open.
	a.requestDeleteUserProxy("px-r56")
	if a.settingsSubSheet != pendingProxyDeletePrefix+"px-r56" {
		t.Fatalf("delete confirmation not pending, got %q", a.settingsSubSheet)
	}
	a.deleteUserProxy("px-r56")
	if _, ok := a.userProxyByID("px-r56"); ok {
		t.Fatal("named proxy still present after Settings delete")
	}
	if got := a.findConfigByID("cfg-r56"); got == nil || got.ProxyID != "" {
		t.Fatalf("Settings delete should already unbind the live config, got %+v", got)
	}

	// 3. Save the still-open form: it must not write the dangling ProxyID back.
	a.saveEditedConfig()
	if a.editCfgModalOpen {
		t.Fatalf("save failed: %q", a.editCfgError)
	}
	got := a.findConfigByID("cfg-r56")
	if got == nil {
		t.Fatal("config disappeared after save")
	}
	if got.ProxyID != "" {
		t.Fatalf("deleted proxy was resurrected in memory: ProxyID = %q", got.ProxyID)
	}
	if got.DirectProxy() {
		t.Fatal("cleared binding must follow the global proxy, not become direct")
	}
	row, err := st.GetConfig("cfg-r56")
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if row.ProxyID != "" {
		t.Fatalf("deleted proxy was resurrected in SQLite: ProxyID = %q", row.ProxyID)
	}
	if row.DirectProxy() {
		t.Fatal("persisted binding must follow the global proxy, not become direct")
	}
}

func TestRound56ProxySyncAddFormDropsDeletedProxyChoice(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	t.Cleanup(func() { a.shutdown() })

	if _, err := st.SaveUserProxy(model.UserProxy{
		ID:   "px-live",
		Name: "广州线路",
		Type: "SOCKS5",
		Host: "127.0.0.1",
		Port: "1080",
	}); err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}
	a.reloadFromStore()

	// An existing named proxy choice is preserved verbatim.
	a.formProxyChoice = "px-live"
	draft := &model.Config{Type: model.ConfigTypeLocal}
	a.applyFormOptionsToConfig(draft, true)
	if draft.ProxyID != "px-live" || draft.DirectProxy() {
		t.Fatalf("live proxy choice mangled: ProxyID=%q direct=%v", draft.ProxyID, draft.DirectProxy())
	}

	// A choice whose proxy was deleted while the Add form was open falls back to global.
	a.formProxyChoice = "px-gone"
	draft = &model.Config{Type: model.ConfigTypeLocal}
	a.applyFormOptionsToConfig(draft, true)
	if draft.ProxyID != "" {
		t.Fatalf("deleted proxy choice leaked into draft: ProxyID = %q", draft.ProxyID)
	}
	if draft.DirectProxy() {
		t.Fatalf("deleted proxy choice must follow the global proxy, not become direct")
	}

	// Explicit direct stays direct and never consults the proxy list.
	a.formProxyChoice = proxyChoiceDirect
	draft = &model.Config{Type: model.ConfigTypeLocal}
	a.applyFormOptionsToConfig(draft, true)
	if draft.ProxyID != "" || !draft.DirectProxy() {
		t.Fatalf("direct choice mangled: ProxyID=%q direct=%v", draft.ProxyID, draft.DirectProxy())
	}
}

func TestRound56ProxySyncInvalidatesOtherWindowsOnProxySaveAndDelete(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)
	t.Cleanup(func() { a.shutdown() })

	invalidations := 0
	a.invalidateAllFn = func() { invalidations++ }

	// Saving a named proxy must refresh every other open window's proxy picker.
	a.proxyFormName = "上海线路"
	a.proxyFormType = "HTTP"
	a.proxyFormHost = "127.0.0.1"
	a.proxyFormPort = "8080"
	a.saveUserProxyForm()
	if a.proxyFormErr != "" {
		t.Fatalf("saveUserProxyForm: %q", a.proxyFormErr)
	}
	if len(a.userProxies) != 1 {
		t.Fatalf("expected one saved proxy, got %+v", a.userProxies)
	}
	proxyID := a.userProxies[0].ID
	if invalidations != 1 {
		t.Fatalf("proxy save invalidated other windows %d times, want 1", invalidations)
	}

	// A rejected save must not touch other windows.
	a.proxyFormName = ""
	a.proxyFormHost = ""
	a.proxyFormPort = "0"
	a.saveUserProxyForm()
	if a.proxyFormErr == "" {
		t.Fatal("invalid proxy form should report an error")
	}
	if invalidations != 1 {
		t.Fatalf("rejected proxy save invalidated other windows (%d), want still 1", invalidations)
	}

	// Deleting the proxy must drop it from every other open window immediately.
	a.deleteUserProxy(proxyID)
	if _, ok := a.userProxyByID(proxyID); ok {
		t.Fatal("proxy still present after delete")
	}
	if invalidations != 2 {
		t.Fatalf("proxy delete invalidated other windows %d times, want 2", invalidations)
	}
}

// round56GatedProxy starts an HTTP proxy that also answers as the origin for plain-http
// targets, so a config bound to it as its named proxy talks to this server alone. Every
// request is reported on started and then held until release is called, which keeps an Add
// Config fetch in flight while the test deletes that proxy in Settings.
func round56GatedProxy(t *testing.T, respond http.HandlerFunc) (proxy model.UserProxy, started <-chan struct{}, release func()) {
	t.Helper()
	arrived := make(chan struct{}, 32)
	gate := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case arrived <- struct{}{}:
		default:
		}
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		respond(w, r)
	}))
	t.Cleanup(srv.Close)
	host, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("proxy address: %v", err)
	}
	return model.UserProxy{ID: "px-r56-inflight", Name: "在途线路", Type: "HTTP", Host: host, Port: port}, arrived, release
}

// TestRound56ProxySyncAsyncAddDoesNotResurrectDeletedProxy (Reviewer 9 P1) drives the real
// Remote / Xtream / Stalker Add Config flows with the fetch held in flight, deletes the named
// proxy the new config is bound to, then lets the fetch finish. The committed config must
// follow the global proxy in SQLite and in a.configs, never the deleted proxy.
func TestRound56ProxySyncAsyncAddDoesNotResurrectDeletedProxy(t *testing.T) {
	flavors := []struct {
		name     string
		tab      int
		wantType model.ConfigType
		fill     func(a *app)
		submit   func(a *app)
		respond  http.HandlerFunc
	}{
		{
			name: "Remote", tab: 0, wantType: model.ConfigTypeRemote,
			fill: func(a *app) {
				a.formTitle = "在途订阅"
				a.formURL = "http://m3u.invalid/list.m3u"
			},
			submit: (*app).submitRemoteConfig,
			respond: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "#EXTM3U\n#EXTINF:-1,CCTV-1\nhttp://live.example/1.m3u8\n")
			},
		},
		{
			name: "Xtream", tab: 4, wantType: model.ConfigTypeXtream,
			fill: func(a *app) {
				a.formURL = "http://xtream.invalid"
				a.formUsername = "user"
				a.formPassword = "pass"
			},
			submit: (*app).submitXtreamConfig,
			respond: func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("action") {
				case "get_live_categories":
					_, _ = io.WriteString(w, `[{"category_id":"1","category_name":"News"}]`)
				case "get_live_streams":
					_, _ = io.WriteString(w, `[{"stream_id":99,"name":"NewsHD","category_id":"1"}]`)
				default:
					_, _ = io.WriteString(w, `{"user_info":{"auth":1,"status":"Active"}}`)
				}
			},
		},
		{
			name: "Stalker", tab: 5, wantType: model.ConfigTypeStalker,
			fill: func(a *app) {
				a.formURL = "http://stalker.invalid/c/"
				a.formMAC = "00:1A:79:11:22:33"
			},
			submit: (*app).submitStalkerConfig,
			respond: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/server/load.php" {
					http.NotFound(w, r)
					return
				}
				switch r.URL.Query().Get("action") {
				case "handshake":
					_, _ = io.WriteString(w, `{"js":{"token":"tok-r56"}}`)
				case "get_profile":
					_, _ = io.WriteString(w, `{"js":{"id":"1"}}`)
				case "get_main_info":
					_, _ = io.WriteString(w, `{"js":{"phone":"2028-01-01"}}`)
				case "get_genres":
					_, _ = io.WriteString(w, `{"js":[{"id":"1","title":"News"}]}`)
				case "get_all_channels":
					_, _ = io.WriteString(w, `{"js":{"data":[{"id":"9","name":"HBO HD","tv_genre_id":"1","cmd":"ffmpeg http://portal.invalid/ch/9","logo":""}]}}`)
				default:
					_, _ = io.WriteString(w, `{"js":{}}`)
				}
			},
		},
	}

	for _, fl := range flavors {
		t.Run(fl.name, func(t *testing.T) {
			proxy, started, release := round56GatedProxy(t, fl.respond)
			defer release()

			st := openMemoryStore(t)
			if _, err := st.SaveUserProxy(proxy); err != nil {
				t.Fatalf("SaveUserProxy: %v", err)
			}
			a := newAppWithStore(st)
			t.Cleanup(func() { a.shutdown() })
			a.appCtx = t.Context()
			// The test goroutine is the UI thread: worker callbacks wait in work until run.
			work := make(chan func(), 16)
			a.dispatchFn = func(fn func()) {
				select {
				case work <- fn:
				case <-a.appCtx.Done():
				}
			}

			a.openAddConfigModal(fl.tab)
			fl.fill(a)
			a.formProxyChoice = proxy.ID
			fl.submit(a)
			if a.formError != "" {
				t.Fatalf("submit rejected: %q", a.formError)
			}

			// The fetch is in flight, routed through the named proxy, and nothing is committed.
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for the fetch to reach the named proxy (err=%q)", a.formError)
			}
			if len(a.configs) != 0 {
				t.Fatalf("config committed before the fetch finished: %+v", a.configs)
			}

			// Settings deletes that proxy while the Add Config window is still busy.
			a.deleteUserProxy(proxy.ID)
			if _, ok := a.userProxyByID(proxy.ID); ok {
				t.Fatal("named proxy still present after Settings delete")
			}
			release()

			// Two UI callbacks: the fetch result starts the commit, the commit applies it.
			for a.addModalOpen || a.addModalBusy {
				select {
				case fn := <-work:
					fn()
					if a.formError != "" {
						t.Fatalf("Add Config failed after the proxy was deleted: %q", a.formError)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("Add Config never committed: open=%v busy=%v err=%q", a.addModalOpen, a.addModalBusy, a.formError)
				}
			}

			rows, err := st.ListConfigs()
			if err != nil || len(rows) != 1 {
				t.Fatalf("ListConfigs: len=%d err=%v", len(rows), err)
			}
			row := rows[0]
			if row.Type != fl.wantType || len(row.Channels) == 0 {
				t.Fatalf("unexpected committed config: type=%q channels=%d", row.Type, len(row.Channels))
			}
			if row.ProxyID != "" || row.DirectProxy() {
				t.Fatalf("deleted proxy resurrected in SQLite: proxy_id=%q direct=%v", row.ProxyID, row.DirectProxy())
			}
			if len(a.configs) != 1 {
				t.Fatalf("expected exactly one config in memory, got %d", len(a.configs))
			}
			if mem := a.configs[0]; mem.ProxyID != "" || mem.DirectProxy() {
				t.Fatalf("deleted proxy resurrected in a.configs: ProxyID=%q direct=%v", mem.ProxyID, mem.DirectProxy())
			}
			if a.formProxyChoice != "" {
				t.Fatalf("Add form still selects the deleted proxy: formProxyChoice=%q", a.formProxyChoice)
			}
		})
	}
}

// TestRound56ProxySyncCommitClearsProxyDeletedAfterUIResolve targets the window the UI-thread
// re-resolve cannot see: the proxy is still in the app's list when the commit starts, but its
// row is gone by the time the save transaction opens. Only the store's in-transaction guard
// can catch that. The in-memory fallback (no store) has no such window.
func TestRound56ProxySyncCommitClearsProxyDeletedAfterUIResolve(t *testing.T) {
	t.Run("store guard", func(t *testing.T) {
		st := openMemoryStore(t)
		a := newAppWithStore(st)
		t.Cleanup(func() { a.shutdown() })
		if _, err := st.SaveUserProxy(model.UserProxy{
			ID: "px-window", Name: "窗口期线路", Type: "HTTP", Host: "127.0.0.1", Port: "7890",
		}); err != nil {
			t.Fatalf("SaveUserProxy: %v", err)
		}
		a.reloadFromStore()

		// The fetch finished while the proxy existed, so this snapshot is still bound to it.
		prepared := &store.PreparedConfigSave{Config: &model.Config{
			ID: "cfg-window", Title: "窗口期导入", Type: model.ConfigTypeLocal, ProxyID: "px-window",
		}}
		// The Settings delete lands in SQLite before the save goroutine opens its transaction.
		if _, err := st.DeleteUserProxyWithRevs("px-window"); err != nil {
			t.Fatalf("DeleteUserProxyWithRevs: %v", err)
		}

		work := make(chan func(), 4)
		a.dispatchFn = func(fn func()) { work <- fn }
		var saved *model.Config
		a.commitPreparedNewConfigAsync(prepared, func(c *model.Config) { saved = c },
			func(err error) { t.Errorf("commit failed: %v", err) })
		select {
		case fn := <-work:
			fn()
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for the commit callback")
		}
		if saved == nil {
			t.Fatal("commit never reported success")
		}
		if saved.ProxyID != "" || saved.DirectProxy() {
			t.Fatalf("commit handed back the deleted proxy: ProxyID=%q direct=%v", saved.ProxyID, saved.DirectProxy())
		}
		if got := a.findConfigByID("cfg-window"); got == nil || got.ProxyID != "" {
			t.Fatalf("a.configs bound to the deleted proxy: %+v", got)
		}
		row, err := st.GetConfig("cfg-window")
		if err != nil {
			t.Fatalf("GetConfig: %v", err)
		}
		if row.ProxyID != "" {
			t.Fatalf("SQLite bound to the deleted proxy: proxy_id=%q", row.ProxyID)
		}
	})

	t.Run("in-memory fallback", func(t *testing.T) {
		a := newApp()
		t.Cleanup(func() { a.shutdown() })

		prepared := &store.PreparedConfigSave{Config: &model.Config{
			ID: "cfg-mem-gone", Title: "内存回退", Type: model.ConfigTypeLocal, ProxyID: "px-mem-gone",
		}}
		var saved *model.Config
		a.commitPreparedNewConfigAsync(prepared, func(c *model.Config) { saved = c },
			func(err error) { t.Fatalf("commit failed: %v", err) })
		if saved == nil || saved.ProxyID != "" || saved.DirectProxy() {
			t.Fatalf("in-memory commit kept the deleted proxy: %+v", saved)
		}
		if got := a.findConfigByID("cfg-mem-gone"); got == nil || got.ProxyID != "" {
			t.Fatalf("in-memory config bound to the deleted proxy: %+v", got)
		}

		// A named proxy that does exist is still bound.
		a.userProxies = []model.UserProxy{{ID: "px-mem-live", Name: "内存在用", Type: "HTTP", Host: "127.0.0.1", Port: "7890"}}
		prepared = &store.PreparedConfigSave{Config: &model.Config{
			ID: "cfg-mem-live", Title: "内存在用", Type: model.ConfigTypeLocal, ProxyID: "px-mem-live",
		}}
		a.commitPreparedNewConfigAsync(prepared, func(c *model.Config) { saved = c }, nil)
		if saved == nil || saved.ProxyID != "px-mem-live" || saved.DirectProxy() {
			t.Fatalf("in-memory commit lost a live proxy binding: %+v", saved)
		}
	})
}

// TestRound56ProxySyncDeleteResetsOpenConfigFormProxyChoice (Reviewer 9 P2): deleting the
// proxy an open Add or Edit Config form has selected must reset that choice, and the rebuilt
// picker must read "跟随全局代理" rather than render blank.
func TestRound56ProxySyncDeleteResetsOpenConfigFormProxyChoice(t *testing.T) {
	const followGlobal = "跟随全局代理"
	newProxyApp := func(t *testing.T) *app {
		t.Helper()
		st := openMemoryStore(t)
		for _, p := range []model.UserProxy{
			{ID: "px-open", Name: "深圳线路", Type: "HTTP", Host: "127.0.0.1", Port: "7890"},
			{ID: "px-other", Name: "备用线路", Type: "SOCKS5", Host: "127.0.0.1", Port: "1080"},
		} {
			if _, err := st.SaveUserProxy(p); err != nil {
				t.Fatalf("SaveUserProxy(%s): %v", p.ID, err)
			}
		}
		a := newAppWithStore(st)
		t.Cleanup(func() { a.shutdown() })
		return a
	}
	addFormView := func(a *app) *ui.Tester {
		a.openAddConfigModal(0)
		a.formAdvancedOpen = true
		return ui.NewTester(func(c *ui.Context) { a.renderAddRemoteForm(c, 500) }, 720, 680)
	}

	t.Run("add form", func(t *testing.T) {
		a := newProxyApp(t)
		tt := addFormView(a)
		a.formProxyChoice = "px-open"
		tt.Frame()
		if !tt.HasText("深圳线路") {
			t.Fatalf("precondition: picker should show the chosen proxy, texts=%q", tt.Texts())
		}

		a.deleteUserProxy("px-open")
		if a.formProxyChoice != "" {
			t.Fatalf("Add form still holds the deleted proxy: formProxyChoice=%q", a.formProxyChoice)
		}
		tt.Frame()
		if !tt.HasText(followGlobal) || tt.HasText("深圳线路") {
			t.Fatalf("proxy picker did not fall back to %q: formProxyChoice=%q texts=%q", followGlobal, a.formProxyChoice, tt.Texts())
		}
	})

	t.Run("edit form", func(t *testing.T) {
		a := newProxyApp(t)
		st := a.store
		if err := a.saveAndActivateConfig(&model.Config{
			ID: "cfg-open", Title: "绑定代理的配置", Type: model.ConfigTypeLocal, ProxyID: "px-open",
		}, true); err != nil {
			t.Fatalf("saveAndActivateConfig: %v", err)
		}
		a.reloadFromStore()
		a.openEditConfigModal(a.findConfigByID("cfg-open"))
		if a.editCfgProxyID != "px-open" {
			t.Fatalf("precondition: edit form proxy choice = %q, want px-open", a.editCfgProxyID)
		}
		tt := ui.NewTester(func(c *ui.Context) { a.renderEditConfigFormBody(c, 500) }, 720, 680)
		tt.Frame()
		if !tt.HasText("深圳线路") {
			t.Fatalf("precondition: picker should show the config's proxy, texts=%q", tt.Texts())
		}

		a.deleteUserProxy("px-open")
		if a.editCfgProxyID != "" {
			t.Fatalf("Edit form still holds the deleted proxy: editCfgProxyID=%q", a.editCfgProxyID)
		}
		tt.Frame()
		if !tt.HasText(followGlobal) || tt.HasText("深圳线路") {
			t.Fatalf("proxy picker did not fall back to %q: editCfgProxyID=%q texts=%q", followGlobal, a.editCfgProxyID, tt.Texts())
		}

		// Saving the still-open form keeps the global binding, in memory and in SQLite.
		a.saveEditedConfig()
		if a.editCfgModalOpen || a.editCfgError != "" {
			t.Fatalf("saveEditedConfig failed: %q", a.editCfgError)
		}
		if got := a.findConfigByID("cfg-open"); got == nil || got.ProxyID != "" || got.DirectProxy() {
			t.Fatalf("save re-bound the deleted proxy in memory: %+v", got)
		}
		row, err := st.GetConfig("cfg-open")
		if err != nil {
			t.Fatalf("GetConfig: %v", err)
		}
		if row.ProxyID != "" || row.DirectProxy() {
			t.Fatalf("save re-bound the deleted proxy in SQLite: proxy_id=%q direct=%v", row.ProxyID, row.DirectProxy())
		}
	})

	t.Run("picker never renders an unknown choice", func(t *testing.T) {
		// A choice can also dangle without going through deleteUserProxy, as after a
		// replace-mode backup restore swapped the proxy list under an open form.
		a := newProxyApp(t)
		tt := addFormView(a)
		a.formProxyChoice = "px-vanished"
		tt.Frame()
		if a.formProxyChoice != "" {
			t.Fatalf("picker kept the unknown choice: formProxyChoice=%q", a.formProxyChoice)
		}
		if !tt.HasText(followGlobal) {
			t.Fatalf("picker rendered blank for an unknown choice: texts=%q", tt.Texts())
		}
	})

	t.Run("live and direct choices are kept", func(t *testing.T) {
		a := newProxyApp(t)
		tt := addFormView(a)

		// Deleting some other proxy must not disturb this form's live choice.
		a.formProxyChoice = "px-other"
		a.deleteUserProxy("px-open")
		if a.formProxyChoice != "px-other" {
			t.Fatalf("deleting px-open changed the choice to %q, want px-other", a.formProxyChoice)
		}
		tt.Frame()
		if !tt.HasText("备用线路") || tt.HasText(followGlobal) {
			t.Fatalf("live proxy choice not shown: texts=%q", tt.Texts())
		}

		a.formProxyChoice = proxyChoiceDirect
		tt.Frame()
		if a.formProxyChoice != proxyChoiceDirect || !tt.HasText("直连（不使用代理）") {
			t.Fatalf("direct choice mangled: formProxyChoice=%q texts=%q", a.formProxyChoice, tt.Texts())
		}
	})
}

// round56SeedEPGCache writes one committed XMLTV cache file with its .url sidecar, the way
// the EPG manager caches a downloaded guide, and returns the cache key.
func round56SeedEPGCache(t *testing.T, dir, id, sourceURL string, mod time.Time) string {
	t.Helper()
	name := "epg-" + strings.Repeat(id, 64) + ".xmltv"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("<tv></tv>"), 0o600); err != nil {
		t.Fatalf("seed EPG cache %s: %v", id, err)
	}
	if err := os.WriteFile(path+".url", []byte(sourceURL), 0o600); err != nil {
		t.Fatalf("seed EPG cache url %s: %v", id, err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatalf("Chtimes %s: %v", id, err)
	}
	return name
}

// TestRound56ProxySyncSettingsEPGCacheEntriesMemoized (Audit Q): the per-source EPG cache
// listing is memoized with the stats for one settingsProbeTTL, and refreshes at once after
// an invalidation or a manager swap. The clock is injected, so the TTL edges are exact.
func TestRound56ProxySyncSettingsEPGCacheEntriesMemoized(t *testing.T) {
	origTTL := settingsProbeTTL
	t.Cleanup(func() { settingsProbeTTL = origTTL })
	settingsProbeTTL = 5 * time.Second
	resetSettingsProbeStats()

	dir := t.TempDir()
	em := epg.NewManager(dir, time.Hour)
	base := time.Unix(1_700_000_000, 0)
	round56SeedEPGCache(t, dir, "a", "http://epg.example/a.xml", base)
	round56SeedEPGCache(t, dir, "b", "http://epg.example/b.xml", base.Add(time.Hour))

	p := &settingsProbeCache{}
	// What one Settings build on the cache page asks for: the totals, then the rows.
	frame := func(at time.Time, m *epg.Manager) epgCacheEntries {
		p.cacheStats(at, nil, m)
		return p.epgCacheEntries(at, m)
	}
	t0 := base.Add(24 * time.Hour)

	first := frame(t0, em)
	if first.Len() != 2 || first.At(0).SourceURL != "http://epg.example/b.xml" || first.At(1).SourceURL != "http://epg.example/a.xml" {
		t.Fatalf("first listing = %+v, want b then a (newest first)", first)
	}
	if p.epgFiles != 2 {
		t.Fatalf("totals = %d files, want 2", p.epgFiles)
	}
	if n := settingsProbeEPGEntriesCount(); n != 1 {
		t.Fatalf("first build listed the directory %d times, want 1", n)
	}

	// Every further Settings build within the TTL is served from memory.
	for i := range 4 {
		if got := frame(t0.Add(time.Duration(i+1)*time.Second), em); got.Len() != 2 {
			t.Fatalf("memoized listing changed inside the TTL: %+v", got)
		}
	}
	if n := settingsProbeEPGEntriesCount(); n != 1 {
		t.Fatalf("Settings builds within the TTL listed the directory %d times, want 1", n)
	}

	// A source cached in the background is not seen until the TTL expires, then the rows and
	// the totals refresh together.
	round56SeedEPGCache(t, dir, "c", "http://epg.example/c.xml", base.Add(2*time.Hour))
	expired := frame(t0.Add(settingsProbeTTL), em)
	if expired.Len() != 3 || expired.At(0).SourceURL != "http://epg.example/c.xml" || p.epgFiles != 3 {
		t.Fatalf("expired TTL did not refresh listing and totals together: len=%d files=%d", expired.Len(), p.epgFiles)
	}
	if n := settingsProbeEPGEntriesCount(); n != 2 {
		t.Fatalf("expired TTL listed the directory %d times in total, want 2", n)
	}

	// invalidateEPGStats is what delete and clear call: the very next build re-lists, long
	// before the TTL would have expired.
	p.invalidateEPGStats()
	if got := frame(t0.Add(settingsProbeTTL+time.Second), em); got.Len() != 3 {
		t.Fatalf("listing after invalidateEPGStats = %+v", got)
	}
	if n := settingsProbeEPGEntriesCount(); n != 3 {
		t.Fatalf("invalidateEPGStats should force exactly one re-list, got %d in total", n)
	}
	p.invalidateAll()
	frame(t0.Add(settingsProbeTTL+2*time.Second), em)
	if n := settingsProbeEPGEntriesCount(); n != 4 {
		t.Fatalf("invalidateAll should also drop the EPG listing, got %d re-lists in total", n)
	}

	// A swapped manager is never served the previous manager's listing, nor is a missing one.
	other := epg.NewManager(t.TempDir(), time.Hour)
	if got := frame(t0.Add(settingsProbeTTL+3*time.Second), other); got.Len() != 0 {
		t.Fatalf("new manager inherited a stale listing: %+v", got)
	}
	if got := frame(t0.Add(settingsProbeTTL+4*time.Second), nil); got.Len() != 0 || p.epgMgr != nil {
		t.Fatalf("nil manager should yield an empty listing, got %+v (mgr=%v)", got, p.epgMgr)
	}
	back := frame(t0.Add(settingsProbeTTL+5*time.Second), em)
	if back.Len() != 3 {
		t.Fatalf("returning to the manager should re-list it, got %+v", back)
	}
	if n := settingsProbeEPGEntriesCount(); n != 6 {
		t.Fatalf("manager swap and return should each re-list once (total 6), got %d", n)
	}

	// The view is read-only: a frame only ever gets copies of the memoized rows.
	ent := back.At(1)
	want := ent.SourceURL
	ent.SourceURL = "mutated"
	if got := back.At(1).SourceURL; got != want {
		t.Fatalf("mutating a returned row changed the memoized listing: %q, want %q", got, want)
	}
}

// TestRound56ProxySyncSettingsEPGCacheDeleteAndClearRefreshListing drives the real Settings
// view. The TTL is set to an hour, so inside it the rows must come from the memoized listing
// (no directory read), and any refresh must come from the invalidation the delete and clear
// handlers perform.
func TestRound56ProxySyncSettingsEPGCacheDeleteAndClearRefreshListing(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))
	t.Cleanup(func() { a.shutdown() })
	dir := t.TempDir()
	a.epgMgr = epg.NewManager(dir, time.Hour)
	base := time.Unix(1_700_000_000, 0)
	round56SeedEPGCache(t, dir, "a", "http://epg.example/a.xml", base)
	round56SeedEPGCache(t, dir, "b", "http://epg.example/b.xml", base.Add(time.Hour))

	origTTL := settingsProbeTTL
	t.Cleanup(func() { settingsProbeTTL = origTTL })
	settingsProbeTTL = time.Hour
	resetSettingsProbeStats()

	a.settingsCategoryID = "cache"
	tt := ui.NewTester(a.settingsWindowView, 820, 660)
	tt.Frame()
	if !tt.HasText("http://epg.example/a.xml") || !tt.HasText("http://epg.example/b.xml") || !tt.HasText("2 份") {
		t.Fatalf("both EPG cache sources should be listed with their total, texts=%q", tt.Texts())
	}
	if n := settingsProbeEPGEntriesCount(); n != 1 {
		t.Fatalf("first Settings build listed the directory %d times, want 1", n)
	}

	// A source cached meanwhile, written straight to the directory as a download does, stays
	// invisible to the next Settings builds: inside the TTL they reuse the memoized listing
	// instead of re-reading the directory on every frame.
	round56SeedEPGCache(t, dir, "c", "http://epg.example/c.xml", base.Add(2*time.Hour))
	tt.Frame()
	tt.Frame()
	if tt.HasText("http://epg.example/c.xml") {
		t.Fatalf("Settings builds re-read the EPG cache directory within the TTL, texts=%q", tt.Texts())
	}
	if n := settingsProbeEPGEntriesCount(); n != 1 {
		t.Fatalf("Settings builds within the TTL listed the directory %d times, want 1", n)
	}

	// Deleting one source through its row button re-lists on the next frame, long before the
	// TTL, so the listing is current again: b is gone and c, cached meanwhile, shows up.
	// Rows are listed newest first, so the first 删除 is b's.
	if err := tt.Click("删除"); err != nil {
		t.Fatalf("click 删除: %v", err)
	}
	tt.Frame()
	if n := settingsProbeEPGEntriesCount(); n != 2 {
		t.Fatalf("deleting an EPG cache entry should re-list exactly once, got %d in total", n)
	}
	if tt.HasText("http://epg.example/b.xml") || !tt.HasText("http://epg.example/a.xml") ||
		!tt.HasText("http://epg.example/c.xml") || !tt.HasText("2 份") {
		t.Fatalf("listing not refreshed after deleting an EPG cache entry, texts=%q", tt.Texts())
	}

	// Clearing everything re-lists to an empty listing.
	if err := tt.Click("清除 EPG 缓存"); err != nil {
		t.Fatalf("click 清除 EPG 缓存: %v", err)
	}
	tt.Frame()
	if n := settingsProbeEPGEntriesCount(); n != 3 {
		t.Fatalf("clearing the EPG cache should re-list exactly once, got %d in total", n)
	}
	if tt.HasText("http://epg.example/a.xml") || tt.HasText("http://epg.example/c.xml") || !tt.HasText("0 份") {
		t.Fatalf("EPG sources still listed after clearing, texts=%q", tt.Texts())
	}
}
