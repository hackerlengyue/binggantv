package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"kankan/internal/model"
	"kankan/internal/source"
	"kankan/internal/store"
)

func TestRound54ModalsAddAndEditChannelHeadersCatchupAndFavNotice(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	cfg := source.NewBlankConfig("自建频道", nil)
	cfg.ID = "cfg-r54-blank"
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save blank config: %v", err)
	}

	// 1. Add Single Channel modal renders custom headers textarea, catchup select, and "从收藏添加" tab.
	a.openAddChannelModal(cfg.ID)
	addView := ui.NewTester(a.renderAddChannelModal, 720, 680)
	if !addView.HasText("自定义请求头 (每行 Key: Value)") {
		t.Fatal("expected Add Single Channel modal to render custom headers field")
	}
	if !addView.HasText("回看模式 (catchup)") {
		t.Fatal("expected Add Single Channel modal to render catchup mode selector")
	}
	if !addView.HasText("从收藏添加") {
		t.Fatal("expected Add Channel modal to include 从收藏添加 tab")
	}

	a.chFormURL = "http://live.example/cctv1.m3u8"
	a.chFormName = "CCTV-1"
	a.chFormGroup = "央视"
	a.chFormHeaders = "X-Token: abc\nX-App: kankan"
	a.chFormCatchup = "append"
	a.chFormCatchupSource = "?playseek={utc}-{utcend}"
	addView.Frame()
	if err := addView.Click("保存频道"); err != nil {
		t.Fatalf("click 保存频道: %v", err)
	}
	if a.channelModalOpen || a.channelFormError != "" {
		t.Fatalf("expected add channel modal closed cleanly, open=%v err=%q", a.channelModalOpen, a.channelFormError)
	}

	reloaded, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	if len(reloaded.Channels) != 1 {
		t.Fatalf("expected 1 channel persisted, got %d", len(reloaded.Channels))
	}
	ch0 := reloaded.Channels[0]
	if ch0[model.KeyHTTPHeader] != "X-Token: abc\nX-App: kankan" {
		t.Fatalf("persisted http-header = %q, want %q", ch0[model.KeyHTTPHeader], "X-Token: abc\nX-App: kankan")
	}
	if ch0[model.KeyCatchup] != "append" || ch0[model.KeyCatchupSource] != "?playseek={utc}-{utcend}" {
		t.Fatalf("persisted catchup = (%q, %q), want (append, ?playseek={utc}-{utcend})",
			ch0[model.KeyCatchup], ch0[model.KeyCatchupSource])
	}

	// 2. Catchup mode without catchup-source (e.g. shift) persists cleanly.
	a.openAddChannelModal(cfg.ID)
	a.chFormURL = "http://live.example/cctv2.m3u8"
	a.chFormName = "CCTV-2"
	a.chFormCatchup = "shift"
	a.submitSingleChannel()
	if a.channelFormError != "" {
		t.Fatalf("submitSingleChannel shift err=%q", a.channelFormError)
	}
	reloaded, err = st.GetConfig(cfg.ID)
	if err != nil || len(reloaded.Channels) != 2 {
		t.Fatalf("expected 2 channels persisted, len=%d err=%v", len(reloaded.Channels), err)
	}
	if reloaded.Channels[1][model.KeyCatchup] != "shift" {
		t.Fatalf("expected catchup=shift persisted, got %q", reloaded.Channels[1][model.KeyCatchup])
	}

	// 3. Edit Channel modal (config channel): renders headers & catchup, hides favorites notice, persists changes.
	a.openEditChannelModal(cfg.ID, a.findConfigByID(cfg.ID).Channels[0], false)
	editView := ui.NewTester(a.renderEditChannelModal, 720, 680)
	if !editView.HasText("自定义请求头 (每行 Key: Value)") {
		t.Fatal("expected Edit Channel modal to render custom headers field")
	}
	if !editView.HasText("回看模式 (catchup)") {
		t.Fatal("expected Edit Channel modal to render catchup mode selector")
	}
	const favNotice = "修改仅保存到收藏，不影响来源配置中的频道"
	if editView.HasText(favNotice) {
		t.Fatal("did not expect favorites-only notice when editing a config channel")
	}

	a.editChHeaders = "X-Token: updated"
	a.editChCatchup = "flussonic"
	editView.Frame()
	if err := editView.Click("保存修改"); err != nil {
		t.Fatalf("click 保存修改 (config): %v", err)
	}
	if a.editChModalOpen || a.editChError != "" {
		t.Fatalf("expected edit channel modal closed cleanly, open=%v err=%q", a.editChModalOpen, a.editChError)
	}
	reloaded, err = st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig after edit: %v", err)
	}
	if reloaded.Channels[0][model.KeyHTTPHeader] != "X-Token: updated" ||
		reloaded.Channels[0][model.KeyCatchup] != "flussonic" {
		t.Fatalf("edited channel mismatch: header=%q catchup=%q",
			reloaded.Channels[0][model.KeyHTTPHeader], reloaded.Channels[0][model.KeyCatchup])
	}

	// 4. Edit Favorite modal: displays favorites-only notice and persists without mutating config channel.
	favCh := reloaded.Channels[0].Clone()
	favCh.EnsureKey()
	if err := st.UpsertFavorite(model.Favorite{Key: favCh.Key(), Channel: favCh}); err != nil {
		t.Fatalf("UpsertFavorite: %v", err)
	}
	a.reloadFromStore()
	if len(a.favorites) != 1 {
		t.Fatalf("expected 1 favorite loaded, got %d", len(a.favorites))
	}

	a.openEditChannelModal("", a.favorites[0].Channel, true)
	favEditView := ui.NewTester(a.renderEditChannelModal, 720, 680)
	if !favEditView.HasText(favNotice) {
		t.Fatalf("expected favorites edit notice %q to render when editChIsFav=true", favNotice)
	}
	a.editChHeaders = "X-Fav-Only: 1"
	a.editChCatchup = "shift"
	favEditView.Frame()
	if err := favEditView.Click("保存修改"); err != nil {
		t.Fatalf("click 保存修改 (favorite): %v", err)
	}
	if a.editChModalOpen || a.editChError != "" {
		t.Fatalf("expected favorite edit modal closed cleanly, open=%v err=%q", a.editChModalOpen, a.editChError)
	}
	favs, err := st.ListFavorites()
	if err != nil || len(favs) != 1 {
		t.Fatalf("ListFavorites: len=%d err=%v", len(favs), err)
	}
	if favs[0].Channel[model.KeyHTTPHeader] != "X-Fav-Only: 1" || favs[0].Channel[model.KeyCatchup] != "shift" {
		t.Fatalf("favorite edit not persisted: header=%q catchup=%q",
			favs[0].Channel[model.KeyHTTPHeader], favs[0].Channel[model.KeyCatchup])
	}
	reloaded, err = st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig after fav edit: %v", err)
	}
	if reloaded.Channels[0][model.KeyHTTPHeader] != "X-Token: updated" ||
		reloaded.Channels[0][model.KeyCatchup] != "flussonic" {
		t.Fatalf("editing favorite mutated source config channel: header=%q catchup=%q",
			reloaded.Channels[0][model.KeyHTTPHeader], reloaded.Channels[0][model.KeyCatchup])
	}
}

func TestRound54ModalsAddChannelFromFavorites(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	localCfg := &model.Config{
		ID:    "cfg-r54-local",
		Title: "本地列表",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{{
			model.KeyName:       "已有频道",
			model.KeyURL:        "http://live.example/init.m3u8",
			model.KeyGroupTitle: "默认",
		}},
	}
	localCfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(localCfg, true); err != nil {
		t.Fatalf("save localCfg: %v", err)
	}

	remoteCfg := &model.Config{
		ID:        "cfg-r54-remote",
		Title:     "远程订阅",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://example.com/sub.m3u",
	}
	remoteCfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(remoteCfg, false); err != nil {
		t.Fatalf("save remoteCfg: %v", err)
	}

	favCh := model.Channel{
		model.KeyName:       "收藏频道 CCTV-5",
		model.KeyURL:        "http://live.example/cctv5.m3u8",
		model.KeyGroupTitle: "体育",
		model.KeyTvgID:      "cctv5",
		model.KeyHTTPHeader: "X-Sport: hd",
		model.KeyCatchup:    "flussonic",
	}
	favCh.EnsureKey()
	if err := st.UpsertFavorite(model.Favorite{Key: favCh.Key(), Channel: favCh}); err != nil {
		t.Fatalf("UpsertFavorite: %v", err)
	}
	a.reloadFromStore()

	// Open Add Channel modal directly on tab 3 ("从收藏添加") and add via UI click.
	a.openAddChannelModalTab(localCfg.ID, 3)
	view := ui.NewTester(a.renderAddChannelModal, 720, 680)
	if !view.HasText("收藏频道 CCTV-5") {
		t.Fatal("expected favorite channel name rendered in 从收藏添加 tab")
	}
	if err := view.Click("添加"); err != nil {
		t.Fatalf("click 添加 on favorite row: %v", err)
	}
	if a.channelModalOpen || a.channelFormError != "" {
		t.Fatalf("expected add-from-favorite to succeed and close modal, open=%v err=%q",
			a.channelModalOpen, a.channelFormError)
	}

	reloaded, err := st.GetConfig(localCfg.ID)
	if err != nil {
		t.Fatalf("GetConfig localCfg: %v", err)
	}
	if len(reloaded.Channels) != 2 {
		t.Fatalf("expected 2 channels in localCfg after adding favorite, got %d", len(reloaded.Channels))
	}
	added := reloaded.Channels[1]
	if added.Name() != "收藏频道 CCTV-5" || added.URL() != "http://live.example/cctv5.m3u8" ||
		added[model.KeyHTTPHeader] != "X-Sport: hd" || added[model.KeyCatchup] != "flussonic" ||
		added[model.KeyTvgID] != "cctv5" {
		t.Fatalf("added favorite channel metadata mismatch: %+v", added)
	}

	// Non-writable remote config must reject adding from favorites.
	a.openAddChannelModalTab(remoteCfg.ID, 3)
	a.submitFavoriteChannel(a.favorites[0].Channel)
	if a.channelFormError == "" || !a.channelModalOpen {
		t.Fatalf("expected remote config rejection, open=%v err=%q", a.channelModalOpen, a.channelFormError)
	}
}

func TestRound54ModalsStalkerAdvancedSettings(t *testing.T) {
	st := openMemoryStore(t)

	var (
		mu         sync.Mutex
		proxyHits  int
		gotUA      string
		gotReferer string
		gotCustom  string
	)
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proxyHits++
		if r.URL.Query().Get("action") == "handshake" {
			gotUA = r.Header.Get("User-Agent")
			gotReferer = r.Header.Get("Referer")
			gotCustom = r.Header.Get("X-Stalker-Auth")
		}
		mu.Unlock()

		if r.URL.Path != "/server/load.php" {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Query().Get("action") {
		case "handshake":
			_, _ = io.WriteString(w, `{"js":{"token":"tok-r54"}}`)
		case "get_profile":
			_, _ = io.WriteString(w, `{"js":{"id":"1"}}`)
		case "get_main_info":
			_, _ = io.WriteString(w, `{"js":{"phone":"2028-01-01"}}`)
		case "get_genres":
			_, _ = io.WriteString(w, `{"js":[{"id":"1","title":"电影"}]}`)
		case "get_all_channels":
			_, _ = io.WriteString(w, `{"js":{"data":[{"id":"9","name":"HBO HD","tv_genre_id":"1","xmltv_id":"hbo.us","cmd":"ffmpeg http://portal.local/ch/9","logo":""}]}}`)
		default:
			_, _ = io.WriteString(w, `{"js":{}}`)
		}
	}))
	defer proxySrv.Close()

	proxyHost, proxyPort, err := net.SplitHostPort(proxySrv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	if _, err := st.SaveUserProxy(model.UserProxy{
		ID:   "px-r54-stalker",
		Name: "Stalker Local Proxy",
		Type: "HTTP",
		Host: proxyHost,
		Port: proxyPort,
	}); err != nil {
		t.Fatalf("SaveUserProxy: %v", err)
	}

	work := make(chan func(), 64)
	a := newAppWithStore(st)
	a.appCtx = t.Context()
	a.dispatchFn = func(fn func()) {
		select {
		case work <- fn:
		case <-a.appCtx.Done():
		}
	}

	a.openAddConfigModal(5)
	a.formAdvancedOpen = true
	stalkerView := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Fill().Gap(12).Children(func() {
			a.renderAddStalkerForm(c, 500)
		})
	}, 720, 680)
	for _, want := range []string{"高级设置", "User-Agent", "Referer", "自定义 Header", "专属 EPG 地址", "配置专属代理"} {
		if !stalkerView.HasText(want) {
			t.Fatalf("expected Stalker add form to render %q", want)
		}
	}

	a.formTitle = "My Stalker"
	a.formURL = "http://stalker.invalid/c/"
	a.formMAC = "00:1A:79:11:22:33"
	a.formUA = "MAG254-Custom"
	a.formReferer = "http://stalker.invalid/c/"
	a.formHeaders = "X-Stalker-Auth: secret-42"
	a.formEPGURL = "https://epg.example/stalker.xml"
	a.formProxyChoice = "px-r54-stalker"
	a.formFetchWithHeaders = true

	a.submitStalkerConfig()
	drainDispatchUntil(t, work, 5*time.Second, func() bool {
		return !a.addModalOpen && !a.addModalBusy
	})
	if a.formError != "" {
		t.Fatalf("submitStalkerConfig error: %q", a.formError)
	}

	mu.Lock()
	hits, ua, ref, custom := proxyHits, gotUA, gotReferer, gotCustom
	mu.Unlock()
	if hits == 0 {
		t.Fatal("expected Stalker handshake/refresh to route through configured proxy")
	}
	if ua != "MAG254-Custom" || ref != "http://stalker.invalid/c/" || custom != "secret-42" {
		t.Fatalf("Stalker request headers mismatch: ua=%q ref=%q custom=%q", ua, ref, custom)
	}

	configs, err := st.ListConfigs()
	if err != nil || len(configs) != 1 {
		t.Fatalf("ListConfigs: len=%d err=%v", len(configs), err)
	}
	saved := configs[0]
	if saved.Type != model.ConfigTypeStalker {
		t.Fatalf("saved.Type = %q, want stalker", saved.Type)
	}
	if saved.ProxyID != "px-r54-stalker" || saved.DirectProxy() {
		t.Fatalf("saved proxy mismatch: proxyID=%q direct=%v", saved.ProxyID, saved.DirectProxy())
	}
	if saved.EPGURL != "https://epg.example/stalker.xml" {
		t.Fatalf("saved EPGURL = %q, want https://epg.example/stalker.xml", saved.EPGURL)
	}
	if saved.Headers["User-Agent"] != "MAG254-Custom" ||
		saved.Headers["Referer"] != "http://stalker.invalid/c/" ||
		saved.Headers["X-Stalker-Auth"] != "secret-42" {
		t.Fatalf("saved explicit Stalker Headers lost across RefreshConfig: %+v", saved.Headers)
	}
}

func TestRound54ModalsHandleDeepLinkPrefillsAdvancedAcrossAllTypes(t *testing.T) {
	a := newAppWithStore(openMemoryStore(t))

	cases := []struct {
		name      string
		rawURL    string
		wantTab   int
		wantTitle string
		wantURL   string
		wantEPG   string
		wantUA    string
		wantRef   string
		wantHdrs  string
		wantAdv   bool
	}{
		{
			name:      "remote with advanced fields",
			rawURL:    "aptv://add?url=https%3A%2F%2Fexample.com%2Flive.m3u&title=MyRemote&epg=https%3A%2F%2Fexample.com%2Fepg.xml&ua=RemoteUA&referer=https%3A%2F%2Fref.remote&headers=X-Rem%3A+1",
			wantTab:   0,
			wantTitle: "MyRemote",
			wantURL:   "https://example.com/live.m3u",
			wantEPG:   "https://example.com/epg.xml",
			wantUA:    "RemoteUA",
			wantRef:   "https://ref.remote",
			wantHdrs:  "X-Rem: 1",
			wantAdv:   true,
		},
		{
			name:      "xtream with advanced fields",
			rawURL:    "aptv://xtream?url=http%3A%2F%2Fxt.example%3A8080&username=alice&password=pw&title=MyXT&epg=https%3A%2F%2Fxt.example%2Fepg.xml&ua=XtUA&referer=https%3A%2F%2Fref.xt&headers=X-XT%3A+2",
			wantTab:   4,
			wantTitle: "MyXT",
			wantURL:   "http://xt.example:8080",
			wantEPG:   "https://xt.example/epg.xml",
			wantUA:    "XtUA",
			wantRef:   "https://ref.xt",
			wantHdrs:  "X-XT: 2",
			wantAdv:   true,
		},
		{
			name:      "stalker with advanced fields",
			rawURL:    "kankan://stalker?url=http%3A%2F%2Fsp.example%2Fc%2F&mac=00%3A1A%3A79%3A11%3A22%3A33&title=MySP&epg=https%3A%2F%2Fsp.example%2Fepg.xml&ua=SpUA&referer=https%3A%2F%2Fref.sp&headers=X-SP%3A+3",
			wantTab:   5,
			wantTitle: "MySP",
			wantURL:   "http://sp.example/c/",
			wantEPG:   "https://sp.example/epg.xml",
			wantUA:    "SpUA",
			wantRef:   "https://ref.sp",
			wantHdrs:  "X-SP: 3",
			wantAdv:   true,
		},
		{
			name:      "remote without advanced fields keeps advanced collapsed",
			rawURL:    "aptv://add?url=https%3A%2F%2Fexample.com%2Fplain.m3u&title=Plain",
			wantTab:   0,
			wantTitle: "Plain",
			wantURL:   "https://example.com/plain.m3u",
			wantAdv:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a.handleDeepLink(tc.rawURL)
			if !a.addModalOpen {
				t.Fatal("expected addModalOpen=true")
			}
			if a.addTabIndex != tc.wantTab {
				t.Fatalf("addTabIndex = %d, want %d", a.addTabIndex, tc.wantTab)
			}
			if a.formTitle != tc.wantTitle || a.formURL != tc.wantURL {
				t.Fatalf("title/url = (%q, %q), want (%q, %q)", a.formTitle, a.formURL, tc.wantTitle, tc.wantURL)
			}
			if a.formEPGURL != tc.wantEPG || a.formUA != tc.wantUA ||
				a.formReferer != tc.wantRef || a.formHeaders != tc.wantHdrs {
				t.Fatalf("advanced fields = (epg=%q ua=%q ref=%q hdr=%q), want (%q, %q, %q, %q)",
					a.formEPGURL, a.formUA, a.formReferer, a.formHeaders,
					tc.wantEPG, tc.wantUA, tc.wantRef, tc.wantHdrs)
			}
			if a.formAdvancedOpen != tc.wantAdv {
				t.Fatalf("formAdvancedOpen = %v, want %v", a.formAdvancedOpen, tc.wantAdv)
			}
		})
	}
}

func TestRound54ModalsMoveChannelOrderInConfig(t *testing.T) {
	st := openMemoryStore(t)
	a := newAppWithStore(st)

	cfg := &model.Config{
		ID:    "cfg-r54-order",
		Title: "排序测试",
		Type:  model.ConfigTypeLocal,
		Channels: []model.Channel{
			{model.KeyName: "Ch-A", model.KeyURL: "http://live.example/a.m3u8", model.KeyGroupTitle: "G1"},
			{model.KeyName: "Ch-B", model.KeyURL: "http://live.example/b.m3u8", model.KeyGroupTitle: "G1"},
			{model.KeyName: "Ch-C", model.KeyURL: "http://live.example/c.m3u8", model.KeyGroupTitle: "G1"},
		},
	}
	cfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(cfg, true); err != nil {
		t.Fatalf("save local config: %v", err)
	}

	names := func(chs []model.Channel) string {
		parts := make([]string, len(chs))
		for i, ch := range chs {
			parts[i] = ch.Name()
		}
		return strings.Join(parts, ",")
	}

	cur := a.findConfigByID(cfg.ID)
	entryA := cur.Channels[0].EntryID()
	entryB := cur.Channels[1].EntryID()
	entryC := cur.Channels[2].EntryID()

	// Move B up (-1) -> B, A, C.
	if err := a.moveChannelOrderInConfig(cfg.ID, entryB, -1); err != nil {
		t.Fatalf("move B up: %v", err)
	}
	if got := names(cur.Channels); got != "Ch-B,Ch-A,Ch-C" {
		t.Fatalf("in-memory order after move up = %q, want Ch-B,Ch-A,Ch-C", got)
	}
	reloaded, err := st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig after move up: %v", err)
	}
	if got := names(reloaded.Channels); got != "Ch-B,Ch-A,Ch-C" {
		t.Fatalf("SQLite order after move up = %q, want Ch-B,Ch-A,Ch-C", got)
	}

	// Move B down (+1) -> A, B, C.
	if err := a.moveChannelOrderInConfig(cfg.ID, entryB, +1); err != nil {
		t.Fatalf("move B down: %v", err)
	}
	reloaded, err = st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig after move down: %v", err)
	}
	if got := names(reloaded.Channels); got != "Ch-A,Ch-B,Ch-C" {
		t.Fatalf("SQLite order after move down = %q, want Ch-A,Ch-B,Ch-C", got)
	}

	// Out-of-bounds swaps are no-ops.
	if err := a.moveChannelOrderInConfig(cfg.ID, entryA, -1); err != nil {
		t.Fatalf("out-of-bounds up: %v", err)
	}
	if err := a.moveChannelOrderInConfig(cfg.ID, entryC, +1); err != nil {
		t.Fatalf("out-of-bounds down: %v", err)
	}
	if got := names(cur.Channels); got != "Ch-A,Ch-B,Ch-C" {
		t.Fatalf("order changed on out-of-bounds move: %q", got)
	}

	// Concurrent SQLite CAS bump recovers on retry and commits swap.
	concurrentCopy := cloneConfig(cur)
	concurrentCopy.Title = "并发修改后的标题"
	prep, err := store.PrepareConfigSaveNormalized(concurrentCopy)
	if err != nil {
		t.Fatalf("PrepareConfigSaveNormalized: %v", err)
	}
	if _, err := st.SavePreparedConfigCAS(prep, cur.Rev); err != nil {
		t.Fatalf("concurrent SavePreparedConfigCAS: %v", err)
	}
	if err := a.moveChannelOrderInConfig(cfg.ID, entryC, -1); err != nil {
		t.Fatalf("move C up after CAS conflict: %v", err)
	}
	reloaded, err = st.GetConfig(cfg.ID)
	if err != nil {
		t.Fatalf("GetConfig after CAS retry: %v", err)
	}
	if got := names(reloaded.Channels); got != "Ch-A,Ch-C,Ch-B" || reloaded.Title != "并发修改后的标题" {
		t.Fatalf("CAS retry result mismatch: order=%q title=%q", got, reloaded.Title)
	}

	// Non-writable Remote config must return an error.
	remoteCfg := &model.Config{
		ID:        "cfg-r54-order-remote",
		Title:     "只读远程",
		Type:      model.ConfigTypeRemote,
		RemoteURL: "https://example.com/ro.m3u",
		Channels: []model.Channel{
			{model.KeyName: "R1", model.KeyURL: "http://live.example/r1.m3u8"},
			{model.KeyName: "R2", model.KeyURL: "http://live.example/r2.m3u8"},
		},
	}
	remoteCfg.NormalizeDefaults()
	if err := a.saveAndActivateConfig(remoteCfg, false); err != nil {
		t.Fatalf("save remoteCfg: %v", err)
	}
	if err := a.moveChannelOrderInConfig(remoteCfg.ID, remoteCfg.Channels[1].EntryID(), -1); err == nil {
		t.Fatal("expected error when reordering channels in non-writable remote config")
	}
}
