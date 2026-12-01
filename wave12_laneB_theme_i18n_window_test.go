package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/lucide"

	"binggantv/internal/browser"
	"binggantv/internal/i18n"
	"binggantv/internal/model"
	"binggantv/internal/source"
)

func TestWave12LaneBDisabledActionIcon(t *testing.T) {
	disabled, active, clicks := true, false, 0
	view := ui.NewTester(func(c *ui.Context) {
		applyAPTVTheme(c, false, "浅色")
		ui.Column(c).Padding(12).Children(func() {
			if lobeActionIcon(c.Key("action"), lucide.Plus(), "Add", active, disabled) {
				clicks++
			}
		})
	}, 120, 90)
	view.Advance(200 * time.Millisecond)
	rest := view.Image()
	active = true
	view.Frame()
	rect, ok := view.Find("Add")
	if !ok {
		t.Fatal("action icon missing")
	}
	x, y := rect.X+rect.W/2, rect.Y+rect.H/2
	view.Move(x, y)
	view.Press(x, y)
	view.Advance(200 * time.Millisecond)
	if view.Cursor() != ui.CursorDefault || !lobeUIImageEqual(rest, view.Image()) {
		t.Fatalf("disabled action icon changed cursor or rendered a highlight (cursor %v)", view.Cursor())
	}
	view.Release(x, y)
	if clicks != 0 {
		t.Fatalf("disabled action triggered %d clicks", clicks)
	}

	disabled, active = false, false
	view.Frame()
	view.Move(x, y)
	view.Advance(200 * time.Millisecond)
	if view.Cursor() != ui.CursorPointer || lobeUIImageEqual(rest, view.Image()) {
		t.Fatal("enabled action icon lost its pointer or hover styling")
	}
	view.ClickAt(x, y)
	if clicks != 1 {
		t.Fatalf("enabled action triggered %d clicks, want 1", clicks)
	}
}

func TestWave12LaneBBrowserAddConfigNotice(t *testing.T) {
	for _, tt := range []struct {
		lang, want string
	}{
		{"ja", "構成「My Config」に追加しました"},
		{"de", "Zur Konfiguration „My Config“ hinzugefügt"},
		{"en", `Added to config "My Config"`},
	} {
		t.Run(tt.lang, func(t *testing.T) {
			a := newTestAppWithStore(t)
			if err := a.saveAndActivateConfig(&model.Config{ID: "test-config", Title: "My Config", Type: model.ConfigTypeBlank}, true); err != nil {
				t.Fatal(err)
			}
			a.settings.language = tt.lang
			a.pendingToasts = nil
			err := a.browserAddStreamToConfig(browser.SniffedStream{
				URL: "https://example.test/live.m3u8", Kind: browser.StreamPrimary,
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(a.pendingToasts) != 1 || a.pendingToasts[0].Title != tt.want {
				t.Fatalf("add notice = %+v, want %q", a.pendingToasts, tt.want)
			}
		})
	}
}

func TestWave12LaneBWebView2Errors(t *testing.T) {
	keys := map[int]string{
		1: "网站的安全证书与其地址不匹配", 2: "网站的安全证书已过期", 3: "客户端证书无效",
		4: "网站的安全证书已被吊销", 5: "网站的安全证书无效", 6: "无法访问服务器",
		7: "连接超时", 8: "服务器返回了无效的 HTTP 响应", 9: "网络连接已断开",
		10: "服务器重置了连接", 11: "网络连接已断开", 12: "无法连接到服务器",
		13: "无法解析网站地址", 15: "无法重定向页面", 16: "浏览器发生意外错误",
		17: "网站要求登录", 18: "代理服务器需要身份验证",
	}
	for _, lang := range i18n.SupportedLanguages() {
		t.Run(string(lang.Code), func(t *testing.T) {
			for code, key := range keys {
				e := &mygo.LoadError{Code: code, Description: "COREWEBVIEW2_WEB_ERROR_STATUS"}
				if got, want := browserLoadErrorDescription(lang.SettingValue, e), i18n.TForLang(lang.Code, key); got != want {
					t.Errorf("WebView2 code %d = %q, want %q", code, got, want)
				}
			}
		})
	}
}

func TestWave12LaneBQuickPlayProbeImportsExplicitHeaders(t *testing.T) {
	for _, ua := range []string{"", "Viewer/2"} {
		t.Run(fmt.Sprintf("UA=%q", ua), func(t *testing.T) {
			const globalUA = "Global/1"
			requestHeaders := make(chan http.Header, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case requestHeaders <- r.Header.Clone():
				default:
				}
				w.Header().Set("Content-Type", "audio/x-mpegurl")
				fmt.Fprint(w, "#EXTM3U\n#EXTINF:-1,Station\nhttps://example.test/station.m3u8\n")
			}))
			t.Cleanup(server.Close)
			a := newApp()
			t.Cleanup(a.shutdown)
			a.settings.useSystemHTTPProxy = false
			a.settings.customUserAgent = globalUA
			a.settings.customHTTPHeaders = "X-Global: inherited"
			a.settings.addConfigAdvancedExpanded = false
			a.quickPlayURL = server.URL + "/list"
			a.quickPlayUA = ua
			jobs := make(chan func(), 4)
			a.setWindowHooks(windowHooks{dispatch: func(fn func()) { jobs <- fn }})

			a.submitQuickPlayNetwork()
			drainDispatchUntil(t, jobs, 3*time.Second, func() bool { return !a.quickLinkProbeSnapshot().checking })
			probe := a.quickLinkProbeSnapshot()
			if probe.kind != source.SniffOutcomePlaylist {
				t.Fatalf("probe = %+v, error = %q", probe, a.quickPlayError)
			}
			if probe.headers["User-Agent"] != ua || probe.headers["X-Global"] != "" {
				t.Fatalf("playlist import inherited request defaults: %v", probe.headers)
			}
			wantRequestUA := ua
			if ua == "" {
				wantRequestUA = globalUA
			}
			select {
			case headers := <-requestHeaders:
				if headers.Get("User-Agent") != wantRequestUA || headers.Get("X-Global") != "inherited" {
					t.Fatalf("probe request headers = %v, want UA %q and inherited header", headers, wantRequestUA)
				}
			default:
				t.Fatal("no playlist request received")
			}

			a.importQuickPlayPlaylist(a.quickPlayURL)
			hasExplicitHeaders := ua != ""
			if a.formURL != a.quickPlayURL || a.formUA != ua || a.formHeaders != "" ||
				a.formFetchWithHeaders != hasExplicitHeaders || a.formAdvancedOpen != hasExplicitHeaders {
				t.Fatalf("draft URL=%q UA=%q headers=%q fetchWithHeaders=%v advanced=%v",
					a.formURL, a.formUA, a.formHeaders, a.formFetchWithHeaders, a.formAdvancedOpen)
			}
		})
	}
}

func TestWave12LaneBPlayerTitleUpdatesWithLanguage(t *testing.T) {
	a := newApp()
	a.player.sessionActive = true
	a.player.channel = model.Channel{model.KeyName: "News — Cookie TV"}
	win := &mygo.Window{}
	manager := windowManager{app: a, playerWin: win}
	oldApply := windowTitleApplier
	t.Cleanup(func() { windowTitleApplier = oldApply })
	var title string
	windowTitleApplier = func(w *mygo.Window, s string) {
		if w == win {
			title = s
		}
	}
	a.settings.language = "en"
	manager.retitleOpenWindows()
	if want := "News — Cookie TV — Cookie TV"; title != want {
		t.Fatalf("playing title = %q, want %q", title, want)
	}
	a.settings.language = "zh-Hant"
	manager.retitleOpenWindows()
	if want := "News — Cookie TV — 餅乾TV"; title != want {
		t.Fatalf("playing title after language switch = %q, want %q", title, want)
	}
	if got := playerWindowTitle("zh-Hans", title); got != "News — Cookie TV — 饼干TV" {
		t.Errorf("title with an already-localized suffix = %q", got)
	}
	a.player.sessionActive, a.player.channel = false, nil
	manager.retitleOpenWindows()
	if want := i18n.T("zh-Hant", "饼干TV 播放器"); title != want {
		t.Errorf("idle title = %q, want %q", title, want)
	}
}

func TestWave12LaneBSubtitleDropRequiresPlayingChannel(t *testing.T) {
	a := newApp()
	manager := windowManager{app: a}
	path := filepath.Join(t.TempDir(), "captions.srt")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	oldLoader := droppedSubtitleLoader
	t.Cleanup(func() { droppedSubtitleLoader = oldLoader })
	calls := 0
	droppedSubtitleLoader = func(_ *app, gotPath string, reqID uint64) {
		calls++
		if gotPath != path || reqID != 42 {
			t.Errorf("loaded subtitle %q for request %d", gotPath, reqID)
		}
	}
	for _, tt := range []struct {
		name          string
		sessionActive bool
		channel       model.Channel
		wantCalls     int
	}{
		{name: "idle"},
		{name: "stopped", channel: model.Channel{model.KeyName: "News"}},
		{name: "no channel", sessionActive: true},
		{name: "playing", sessionActive: true, channel: model.Channel{model.KeyName: "News"}, wantCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls = 0
			a.player.sessionActive, a.player.channel, a.player.loadReqID = tt.sessionActive, tt.channel, 42
			manager.handlePlayerWindowFileDrop(&mygo.FileDropEvent{Paths: []string{path}})
			if calls != tt.wantCalls {
				t.Fatalf("subtitle loader called %d times, want %d", calls, tt.wantCalls)
			}
		})
	}
}

func TestWave12LaneBFindEscapeRestoresPageFocus(t *testing.T) {
	a := &app{}
	wv := &mygo.WebView{}
	tab := &browserTab{id: "current", url: "https://example.test", webView: wv}
	st := &browserWindowState{
		tabs: []*browserTab{tab}, activeTabID: tab.id,
		findOpen: true, findQuery: "match", findActive: 1, findMatches: 3, findSearched: true,
	}
	focusedView := (*mygo.WebView)(nil)
	cleared := make(chan *mygo.WebView, 1)
	oldFocus, oldStop := browserFocusView, browserStopFindInPage
	t.Cleanup(func() { browserFocusView, browserStopFindInPage = oldFocus, oldStop })
	browserFocusView = func(w *mygo.WebView) { focusedView = w }
	browserStopFindInPage = func(w *mygo.WebView) { cleared <- w }
	view := ui.NewTester(func(c *ui.Context) {
		a.renderBrowserFindBar(c, st, tab, lobeTokens(c), i18n.Translator("en"))
	}, 600, 100)
	if err := view.Click(i18n.T("en", "页面内查找")); err != nil {
		t.Fatal(err)
	}
	view.Key(0, ui.KeyEscape)
	st.mu.Lock()
	stillOpen := st.findOpen || st.findSearched || st.findMatches != 0
	st.mu.Unlock()
	if stillOpen || focusedView != wv {
		t.Fatalf("Esc left find state active (%v) or failed to focus its WebView (%p)", stillOpen, focusedView)
	}
	select {
	case got := <-cleared:
		if got != wv {
			t.Fatalf("stop-find WebView = %p, want %p", got, wv)
		}
	case <-time.After(time.Second):
		t.Fatal("Esc did not clear page highlights")
	}
}
